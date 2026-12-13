package libv2ray

import (
	"context"
	"fmt"
	"log"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"

	coreapplog "github.com/xtls/xray-core/app/log"
	corestats "github.com/xtls/xray-core/app/stats"
	corecommlog "github.com/xtls/xray-core/common/log"
	core "github.com/xtls/xray-core/core"
	coreserial "github.com/xtls/xray-core/infra/conf/serial"
	_ "github.com/xtls/xray-core/main/distro/all"
	"github.com/xtls/xray-core/proxy"
	browser_dialer "github.com/xtls/xray-core/transport/internet/browser_dialer"
	"google.golang.org/protobuf/proto"
)

// Constants for environment variables
const (
	coreAsset            = "xray.location.asset"
	coreCert             = "xray.location.cert"
	xudpBaseKey          = "xray.xudp.basekey"
	tunFdKey             = "xray.tun.fd"
	browserDialerAddress = "xray.browser.dialer"
	libVersion           = 40 // Library version, update here only
)

// CoreController represents a controller for managing Xray core instance lifecycle
type CoreController struct {
	mu            sync.Mutex
	callback      CoreCallbackHandler
	instance      *core.Instance
	stats         *atomic.Pointer[corestats.Instance]
	probeContext  context.Context
	cancelProbes  context.CancelFunc
	probes        sync.WaitGroup
	notifications []lifecycleNotification
	notifying     bool

	balancerFallbacks map[string]string
}

type lifecycleNotification struct {
	callback CoreCallbackHandler
	running  bool
}

// Xray reads process-wide environment settings during instance initialization.
var coreInitMu sync.Mutex

// CoreCallbackHandler defines interface for receiving callbacks and notifications from the core service
type CoreCallbackHandler interface {
	Startup() int
	Shutdown() int
	OnEmitStatus(int, string) int
}

// consoleLogWriter implements a log writer without datetime stamps
// as Android system already adds timestamps to each log line
type consoleLogWriter struct {
	logger *log.Logger // Standard logger
}

// setEnvVariable safely sets an environment variable and logs any errors encountered.
func setEnvVariable(key, value string) {
	if err := os.Setenv(key, value); err != nil {
		log.Printf("Failed to set environment variable %s: %v. Please check your configuration.", key, err)
	}
}

// InitCoreEnv initializes environment variables and file system handlers for the core
// It sets up asset path, certificate path, XUDP base key and customizes the file reader
// to support Android asset system
func InitCoreEnv(envPath string, key string) {
	coreInitMu.Lock()
	defer coreInitMu.Unlock()

	// Set asset/cert paths
	if len(envPath) > 0 {
		setEnvVariable(coreAsset, envPath)
		setEnvVariable(coreCert, envPath)
	}

	// Set XUDP encryption key
	if len(key) > 0 {
		setEnvVariable(xudpBaseKey, key)
	}

	mobileAssetsEnabled.Store(true)
}

type statsKey struct{}

func init() {
	coreapplog.HandlerCreators[coreapplog.LogType_Console] = func(lt coreapplog.LogType, options coreapplog.HandlerCreatorOptions) (corecommlog.Handler, error) {
		return corecommlog.NewLogger(createStdoutLogWriter()), nil
	}

	// Xray exposes the instance's stats manager only to its constructors.
	// Wrap the factories once, before any handlers exist. Keep the pointer
	// local to each run, including outbounds added later through the API.
	for name, creator := range core.ProxyOutbounds {
		build := creator.Build
		creator.Build = func(ctx context.Context, cfg proto.Message, deps proxy.Dependencies) (proxy.Outbound, error) {
			if stats, ok := ctx.Value(statsKey{}).(*atomic.Pointer[corestats.Instance]); ok {
				stats.Store(deps.Stats)
			}
			return build(ctx, cfg, deps)
		}
		core.ProxyOutbounds[name] = creator
	}
}

// NewCoreController initializes and returns a new controller.
func NewCoreController(s CoreCallbackHandler) *CoreController {
	return &CoreController{callback: s}
}

// GetCallbackHandler returns the handler for future lifecycle notifications.
func (x *CoreController) GetCallbackHandler() CoreCallbackHandler {
	x.mu.Lock()
	defer x.mu.Unlock()
	return x.callback
}

// SetCallbackHandler replaces the handler for future lifecycle notifications.
func (x *CoreController) SetCallbackHandler(callback CoreCallbackHandler) {
	x.mu.Lock()
	defer x.mu.Unlock()
	x.callback = callback
}

// GetIsRunning reports whether the controller has a started core.
func (x *CoreController) GetIsRunning() bool {
	x.mu.Lock()
	defer x.mu.Unlock()
	return x.instance != nil
}

// SetIsRunning retains the existing Java binding and has no effect.
//
// Deprecated: Use StartLoop and StopLoop to change the running state.
func (x *CoreController) SetIsRunning(_ bool) {}

// StartLoop starts the core unless it is already running.
func (x *CoreController) StartLoop(configContent string, tunFd int32) error {
	x.mu.Lock()
	defer x.unlockAndNotify()
	if x.instance != nil {
		return nil
	}

	stats := new(atomic.Pointer[corestats.Instance])
	ctx := context.WithValue(context.Background(), statsKey{}, stats)
	instance, err := x.startCore(ctx, configContent, tunFd)
	if err != nil {
		return err
	}
	x.instance = instance
	x.probeContext, x.cancelProbes = context.WithCancel(context.Background())
	x.stats = stats
	x.queueNotification(true)
	return nil
}

// StopLoop shuts down the core and releases its resources.
func (x *CoreController) StopLoop() error {
	x.mu.Lock()
	defer x.unlockAndNotify()
	if x.instance == nil {
		return nil
	}

	// Keep new probes out until the active probes release the instance.
	x.cancelProbes()
	x.probes.Wait()
	x.probeContext, x.cancelProbes = nil, nil

	if err := x.instance.Close(); err != nil {
		log.Printf("core shutdown error: %v", err)
	}
	x.instance, x.stats = nil, nil
	x.balancerFallbacks = nil
	x.queueNotification(false)
	return nil
}

// queueNotification snapshots the handler at the transition, with mu held.
func (x *CoreController) queueNotification(running bool) {
	if x.callback != nil {
		x.notifications = append(x.notifications, lifecycleNotification{
			callback: x.callback,
			running:  running,
		})
	}
}

// unlockAndNotify takes ownership of the queue before releasing mu. Reentrant
// and concurrent transitions can enqueue while the callback is running.
func (x *CoreController) unlockAndNotify() {
	defer x.mu.Unlock()
	if x.notifying {
		return
	}
	x.notifying = true
	defer func() { x.notifying = false }()
	for len(x.notifications) > 0 {
		notification := x.notifications[0]
		x.notifications[0] = lifecycleNotification{}
		x.notifications = x.notifications[1:]
		x.notify(notification)
	}
	x.notifications = nil
}

func (x *CoreController) notify(notification lifecycleNotification) {
	x.mu.Unlock()
	defer x.mu.Lock()
	if notification.running {
		notification.callback.Startup()
		notification.callback.OnEmitStatus(0, "Started successfully, running")
		return
	}
	notification.callback.Shutdown()
	notification.callback.OnEmitStatus(0, "Core stopped")
}

// CheckVersionX returns the library and Xray versions
func CheckVersionX() string {
	return fmt.Sprintf("Lib v%d, Xray-core v%s", libVersion, core.Version())
}

// ReconcileBrowserDialer updates the browser dialer address and reloads its configuration
// If the dialer address is empty, it will disable the browser dialer and close existing connections
func ReconcileBrowserDialer(dialerAddr string) {
	setEnvVariable(browserDialerAddress, dialerAddr)
	browser_dialer.Reload()
}

func (x *CoreController) startCore(ctx context.Context, configContent string, tunFd int32) (*core.Instance, error) {
	coreInitMu.Lock()
	defer coreInitMu.Unlock()

	config, err := coreserial.LoadJSONConfig(strings.NewReader(configContent))
	if err != nil {
		return nil, fmt.Errorf("config error: %w", err)
	}

	// Xray reads this process-wide descriptor when starting its TUN inbound.
	setEnvVariable(tunFdKey, strconv.FormatInt(int64(tunFd), 10))
	instance, err := core.NewWithContext(ctx, config)
	if err != nil {
		return nil, fmt.Errorf("core init failed: %w", err)
	}
	if err := instance.Start(); err != nil {
		if closeErr := instance.Close(); closeErr != nil {
			log.Printf("core startup cleanup error: %v", closeErr)
		}
		return nil, fmt.Errorf("startup failed: %w", err)
	}
	x.balancerFallbacks = configuredBalancerFallbacks(config)
	return instance, nil
}

// Log writer implementation
func (w *consoleLogWriter) Write(s string) error {
	w.logger.Print(s)
	return nil
}

func (w *consoleLogWriter) Close() error {
	return nil
}

// createStdoutLogWriter creates a logger that won't print date/time stamps
func createStdoutLogWriter() corecommlog.WriterCreator {
	return func() corecommlog.Writer {
		return &consoleLogWriter{
			logger: log.New(os.Stdout, "", 0),
		}
	}
}
