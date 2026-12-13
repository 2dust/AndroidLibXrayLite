package libv2ray

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	corerouter "github.com/xtls/xray-core/app/router"
	corenet "github.com/xtls/xray-core/common/net"
	"github.com/xtls/xray-core/common/serial"
	coresession "github.com/xtls/xray-core/common/session"
	core "github.com/xtls/xray-core/core"
	coredns "github.com/xtls/xray-core/features/dns"
	"github.com/xtls/xray-core/features/dns/localdns"
	coreoutbound "github.com/xtls/xray-core/features/outbound"
	corerouting "github.com/xtls/xray-core/features/routing"
	corestats "github.com/xtls/xray-core/features/stats"
	coreserial "github.com/xtls/xray-core/infra/conf/serial"
)

const delayProbeTimeout = 12 * time.Second

// QueryAllOutboundTrafficStats retrieves and resets all outbound traffic counters.
// Returns a single-line text in format: tag,direction,value;tag,direction,value;
// Returns an empty string if the stats manager is not initialized or no counters exist.
func (x *CoreController) QueryAllOutboundTrafficStats() string {
	x.mu.Lock()
	defer x.mu.Unlock()
	if x.stats == nil {
		return ""
	}

	var b strings.Builder

	x.stats.VisitCounters(func(name string, counter corestats.Counter) bool {
		parts := strings.Split(name, ">>>")
		if len(parts) != 4 || parts[0] != "outbound" || parts[2] != "traffic" {
			return true
		}

		tag := parts[1]
		direct := parts[3]
		value := counter.Set(0)
		if value <= 0 {
			return true
		}

		b.WriteString(tag)
		b.WriteByte(',')
		b.WriteString(direct)
		b.WriteByte(',')
		b.WriteString(strconv.FormatInt(value, 10))
		b.WriteByte(';')
		return true
	})
	return b.String()
}

// beginProbe registers a request before StopLoop can cancel and close its core.
// Each successful call must be paired with x.probes.Done().
func (x *CoreController) beginProbe() (context.Context, *core.Instance, error) {
	x.mu.Lock()
	defer x.mu.Unlock()
	if x.instance == nil {
		return nil, nil, errors.New("core instance is nil")
	}
	x.probes.Add(1)
	return x.probeContext, x.instance, nil
}

// MeasureDelay measures network latency to a specified URL through the current core instance
// Uses a 12-second timeout context and returns the round-trip time in milliseconds
// An error is returned if the connection fails or returns an unexpected status
func (x *CoreController) MeasureDelay(url string) (int64, error) {
	ctx, instance, err := x.beginProbe()
	if err != nil {
		return -1, err
	}
	defer x.probes.Done()
	ctx, cancel := context.WithTimeout(ctx, delayProbeTimeout)
	defer cancel()

	return measureInstDelay(ctx, instance, url)
}

// GetBalancerPrincipleTarget returns the strategy's current first-choice
// outbound. An empty result means the observatory has not produced a viable
// target yet or the running profile has no compatible balancer.
func (x *CoreController) GetBalancerPrincipleTarget(balancerTag string) (string, error) {
	x.mu.Lock()
	defer x.mu.Unlock()

	if x.instance == nil {
		return "", nil
	}
	return firstBalancerPrincipleTarget(x.instance, balancerTag)
}

func firstBalancerPrincipleTarget(inst *core.Instance, balancerTag string) (string, error) {
	if balancerTag == "" {
		return "", nil
	}
	if inst == nil {
		return "", errors.New("core instance is nil")
	}
	principle, ok := inst.GetFeature(corerouting.RouterType()).(corerouting.BalancerPrincipleTarget)
	if !ok {
		return "", errors.New("router does not expose balancer principle targets")
	}
	targets, err := principle.GetPrincipleTarget(balancerTag)
	if err != nil {
		return "", err
	}
	for _, target := range targets {
		if target != "" {
			return target, nil
		}
	}
	return "", nil
}

// GetBalancerOutbound resolves an explicit app-request outbound, honoring an active
// override and the configured group fallback when the strategy has no target.
func (x *CoreController) GetBalancerOutbound(balancerTag string) (string, error) {
	x.mu.Lock()
	defer x.mu.Unlock()

	inst := x.instance
	if inst == nil {
		return "", errors.New("core is not running")
	}
	if router, ok := inst.GetFeature(corerouting.RouterType()).(corerouting.BalancerOverrider); ok {
		target, err := router.GetOverrideTarget(balancerTag)
		if err == nil && target != "" {
			return target, nil
		}
	}
	target, err := firstBalancerPrincipleTarget(inst, balancerTag)
	if err == nil && target != "" {
		return target, nil
	}
	fallback := x.balancerFallbacks[balancerTag]
	if fallback != "" {
		manager, ok := inst.GetFeature(coreoutbound.ManagerType()).(coreoutbound.Manager)
		if ok && manager.GetHandler(fallback) != nil {
			return fallback, nil
		}
	}
	if err != nil {
		return "", err
	}
	return "", fmt.Errorf("balancer %q has no usable outbound", balancerTag)
}

func configuredBalancerFallbacks(config *core.Config) map[string]string {
	fallbacks := make(map[string]string)
	for _, app := range config.App {
		if app.Type != "xray.app.router.Config" {
			continue
		}
		// LoadJSONConfig has already decoded and validated the router configuration.
		instance, err := app.GetInstance()
		router, ok := instance.(*corerouter.Config)
		if err != nil || !ok {
			continue
		}
		for _, balancer := range router.GetBalancingRule() {
			if fallback := balancer.GetFallbackTag(); fallback != "" {
				fallbacks[balancer.GetTag()] = fallback
			}
		}
	}
	return fallbacks
}

const (
	maxCoreTextResponseBytes = 4 << 20
	maxCoreFileResponseBytes = 500 << 20
)

// GetUrlContent retrieves a URL through the requested outbound of the current core instance.
// The response body is limited to 4 MiB.
func (x *CoreController) GetUrlContent(url string, outboundTag string) (string, error) {
	if outboundTag == "" {
		return "", errors.New("outbound tag is empty")
	}
	return x.getURLContent(url, outboundTag, "")
}

// GetRoutedUrlContent uses the running core's routing rules, as MeasureDelay does.
func (x *CoreController) GetRoutedUrlContent(rawURL, headersJSON string) (string, error) {
	content, err := x.getURLContent(rawURL, "", headersJSON)
	var requestError *url.Error
	if errors.As(err, &requestError) {
		return "", requestError.Err
	}
	return content, err
}

func (x *CoreController) getURLContent(url, outboundTag, headersJSON string) (string, error) {
	ctx, _, err := x.beginProbe()
	if err != nil {
		return "", err
	}
	defer x.probes.Done()
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()

	resp, err := x.getURL(ctx, url, outboundTag, headersJSON)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()

	var content strings.Builder
	if err := copyCoreResponseBody(&content, resp, maxCoreTextResponseBytes); err != nil {
		return "", fmt.Errorf("failed to read response body: %w", err)
	}
	return content.String(), nil
}

// DownloadUrlToFile downloads a URL through the requested outbound of the
// current core instance. Headers are supplied as a JSON object.
func (x *CoreController) DownloadUrlToFile(url string, outboundTag string, headersJSON string, filePath string, timeoutMillis int64) error {
	_, err := x.DownloadUrlToFileWithHeaders(url, outboundTag, headersJSON, filePath, timeoutMillis)
	return err
}

// DownloadUrlToFileWithHeaders downloads a URL and returns the final response
// headers as a JSON object of string arrays, only after the file is complete.
// File downloads are limited to 500 MiB and replace the destination only on success.
func (x *CoreController) DownloadUrlToFileWithHeaders(url string, outboundTag string, headersJSON string, filePath string, timeoutMillis int64) (string, error) {
	timeout := time.Duration(timeoutMillis) * time.Millisecond
	if timeout <= 0 {
		timeout = 15 * time.Second
	}

	ctx, _, err := x.beginProbe()
	if err != nil {
		return "", err
	}
	defer x.probes.Done()
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	return x.downloadURLToFile(ctx, url, outboundTag, headersJSON, filePath, nil)
}

func (x *CoreController) downloadURLToFile(ctx context.Context, url, outboundTag, headersJSON, filePath string, progress func()) (string, error) {
	if filePath == "" {
		return "", errors.New("file path is empty")
	}
	if outboundTag == "" {
		return "", errors.New("outbound tag is empty")
	}
	resp, err := x.getURL(ctx, url, outboundTag, headersJSON)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()

	responseHeaders, err := json.Marshal(resp.Header)
	if err != nil {
		return "", fmt.Errorf("failed to encode response headers: %w", err)
	}
	if progress != nil {
		resp.Body = assetProgressReader{ReadCloser: resp.Body, progress: progress}
	}
	if err := saveCoreResponseFile(ctx, resp, filePath, maxCoreFileResponseBytes); err != nil {
		return "", err
	}
	return string(responseHeaders), nil
}

func saveCoreResponseFile(ctx context.Context, resp *http.Response, filePath string, limit int64) error {
	file, err := os.CreateTemp(filepath.Dir(filePath), "."+filepath.Base(filePath)+".*")
	if err != nil {
		return fmt.Errorf("failed to create temporary file: %w", err)
	}
	temporaryPath := file.Name()
	closed := false
	defer func() {
		if !closed {
			_ = file.Close()
		}
		_ = os.Remove(temporaryPath)
	}()

	if err := copyCoreResponseBody(file, resp, limit); err != nil {
		return fmt.Errorf("failed to write response body: %w", err)
	}
	if err = file.Close(); err != nil {
		return fmt.Errorf("failed to close temporary file: %w", err)
	}
	closed = true
	if err := ctx.Err(); err != nil {
		return err
	}
	if err = os.Rename(temporaryPath, filePath); err != nil {
		return fmt.Errorf("failed to replace destination file: %w", err)
	}
	return nil
}

func copyCoreResponseBody(dst io.Writer, resp *http.Response, limit int64) error {
	if resp.ContentLength > limit {
		return fmt.Errorf("response exceeds %d-byte limit", limit)
	}
	written, err := io.Copy(dst, io.LimitReader(resp.Body, limit))
	if err != nil {
		return err
	}
	if written == limit {
		// Check for more data without writing past the limit or truncating a successful response.
		var extra [1]byte
		if _, err := io.ReadFull(resp.Body, extra[:]); err == nil {
			return fmt.Errorf("response exceeds %d-byte limit", limit)
		} else if err != io.EOF {
			return err
		}
	}
	if resp.ContentLength >= 0 && written != resp.ContentLength {
		return fmt.Errorf("response length mismatch: expected %d bytes, got %d", resp.ContentLength, written)
	}
	return nil
}

func (x *CoreController) getURL(ctx context.Context, url, outboundTag, headersJSON string) (*http.Response, error) {
	tr := &http.Transport{
		DisableKeepAlives: true,
		DialContext: func(dialCtx context.Context, network, addr string) (net.Conn, error) {
			// net/http can return while a dial is still resolving a redirect.
			// Hold the core independently and honor the original request's cancellation.
			_, inst, err := x.beginProbe()
			if err != nil {
				return nil, err
			}
			defer x.probes.Done()
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			dest, err := corenet.ParseDestination(fmt.Sprintf("%s:%s", network, addr))
			if err != nil {
				return nil, err
			}
			if dialCtx.Value(publicCoreRedirectKey{}) == true {
				resolver, _ := inst.GetFeature(coredns.ClientType()).(coredns.Client)
				dest.Address, err = resolvePublicCoreRedirect(dest.Address, resolver)
				if err != nil {
					return nil, err
				}
				if err := ctx.Err(); err != nil {
					return nil, err
				}
			}
			// Xray consumes the forced tag. Give each hop its own session.
			if outboundTag != "" {
				return core.Dial(coresession.SetForcedOutboundTagToContext(ctx, outboundTag), inst, dest)
			}
			return core.Dial(ctx, inst, dest)
		},
	}
	if _, bounded := ctx.Deadline(); bounded {
		tr.TLSHandshakeTimeout = 5 * time.Second
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, fmt.Errorf("failed to create request: %w", err)
	}
	if headersJSON != "" {
		headers := make(map[string]string)
		if err := json.Unmarshal([]byte(headersJSON), &headers); err != nil {
			return nil, fmt.Errorf("failed to parse request headers: %w", err)
		}
		applyRequestHeaders(req, headers)
	}

	client := &http.Client{
		Transport:     tr,
		CheckRedirect: checkCoreRequestRedirect,
	}
	resp, err := client.Do(req)
	if err != nil {
		// net/http wraps policy errors with the potentially sensitive redirect URL.
		for _, policyError := range []error{errInsecureCoreRedirect, errPrivateCoreRedirect, errUnresolvedCoreRedirect} {
			if errors.Is(err, policyError) {
				return nil, policyError
			}
		}
		return nil, err
	}

	if resp.StatusCode < http.StatusOK ||
		resp.StatusCode >= http.StatusMultipleChoices ||
		resp.StatusCode == http.StatusPartialContent {
		resp.Body.Close()
		return nil, fmt.Errorf("invalid status: %s", resp.Status)
	}

	return resp, nil
}

var (
	errInsecureCoreRedirect   = errors.New("HTTPS to HTTP redirect is not allowed")
	errPrivateCoreRedirect    = errors.New("redirect destination is not public")
	errUnresolvedCoreRedirect = errors.New("redirect destination could not be resolved with configured Xray DNS")
)

type publicCoreRedirectKey struct{}

func checkCoreRequestRedirect(req *http.Request, via []*http.Request) error {
	if len(via) >= 10 {
		return errors.New("stopped after 10 redirects")
	}
	if via[len(via)-1].URL.Scheme == "https" && req.URL.Scheme != "https" {
		return errInsecureCoreRedirect
	}

	// Use only the caller's original headers. net/http adds a Referer that can
	// contain subscription tokens and does not recognize arbitrary auth headers.
	original := via[0]
	sameOrigin := sameHTTPOrigin(original.URL, req.URL)
	if sameOrigin {
		req.Header = original.Header.Clone()
		req.Host = original.Host
	} else {
		req.Header = nil
		req.Host = req.URL.Host
		req.URL.User = nil
	}
	// The caller explicitly supplied an IP literal at this origin. Only that
	// exact origin can keep using it without resolving or checking a new target.
	if !sameOrigin || net.ParseIP(original.URL.Hostname()) == nil {
		*req = *req.WithContext(context.WithValue(req.Context(), publicCoreRedirectKey{}, true))
	}
	return nil
}

func resolvePublicCoreRedirect(address corenet.Address, resolver coredns.Client) (corenet.Address, error) {
	if address.Family().IsIP() {
		if !isPublicCoreRedirectIP(address.IP()) {
			return nil, errPrivateCoreRedirect
		}
		return address, nil
	}

	// Do not introduce a system DNS lookup when the core has no DNS configuration.
	if _, implicitLocalDNS := resolver.(*localdns.Client); resolver == nil || implicitLocalDNS {
		return nil, errUnresolvedCoreRedirect
	}
	ips, _, err := resolver.LookupIP(address.Domain(), coredns.IPOption{IPv4Enable: true, IPv6Enable: true})
	if err != nil || len(ips) == 0 {
		return nil, errUnresolvedCoreRedirect
	}
	for _, ip := range ips {
		if isPublicCoreRedirectIP(ip) {
			// Dial this exact IP through Xray while net/http keeps the URL host
			// for TLS verification. Passing the hostname could resolve it again.
			return corenet.IPAddress(ip), nil
		}
	}
	return nil, errPrivateCoreRedirect
}

var nonPublicCoreRedirectPrefixes = [...]netip.Prefix{
	netip.MustParsePrefix("0.0.0.0/8"),
	netip.MustParsePrefix("100.64.0.0/10"), // Shared address space
	netip.MustParsePrefix("198.18.0.0/15"), // Benchmarking and fake DNS
	netip.MustParsePrefix("240.0.0.0/4"),
	netip.MustParsePrefix("::/96"),        // Deprecated IPv4-compatible addresses
	netip.MustParsePrefix("64:ff9b::/96"), // IPv4 translation
	netip.MustParsePrefix("64:ff9b:1::/48"),
	netip.MustParsePrefix("2001::/32"), // Teredo
	netip.MustParsePrefix("2002::/16"), // 6to4
}

func isPublicCoreRedirectIP(ip net.IP) bool {
	addr, ok := netip.AddrFromSlice(ip)
	if !ok {
		return false
	}
	addr = addr.Unmap()
	if !addr.IsGlobalUnicast() || addr.IsPrivate() {
		return false
	}
	for _, prefix := range nonPublicCoreRedirectPrefixes {
		if prefix.Contains(addr) {
			return false
		}
	}
	return true
}

func sameHTTPOrigin(a, b *url.URL) bool {
	port := func(u *url.URL) string {
		if p := u.Port(); p != "" {
			return p
		}
		if u.Scheme == "https" {
			return "443"
		}
		return "80"
	}
	return a.Scheme == b.Scheme && strings.EqualFold(a.Hostname(), b.Hostname()) && port(a) == port(b)
}

func applyRequestHeaders(req *http.Request, headers map[string]string) {
	for key, value := range headers {
		if strings.EqualFold(key, "Host") {
			req.Host = value
			continue
		}
		req.Header.Set(key, value)
	}
}

// MeasureOutboundDelay measures the outbound delay for a given configuration and URL
func MeasureOutboundDelay(ConfigureFileContent string, url string) (int64, error) {
	ctx, cancel := context.WithTimeout(context.Background(), delayProbeTimeout)
	inst, err := newProbeInstance(ctx, ConfigureFileContent)
	if err != nil {
		cancel()
		return -1, err
	}
	defer func() {
		cancel()
		inst.Close()
	}()
	if err := ctx.Err(); err != nil {
		return -1, err
	}
	if err := inst.Start(); err != nil {
		return -1, fmt.Errorf("startup failed: %w", err)
	}
	return measureInstDelay(ctx, inst, url)
}

func newProbeInstance(ctx context.Context, configContent string) (*core.Instance, error) {
	coreInitMu.Lock()
	defer coreInitMu.Unlock()

	if err := ctx.Err(); err != nil {
		return nil, err
	}
	config, err := coreserial.LoadJSONConfig(strings.NewReader(configContent))
	if err != nil {
		return nil, fmt.Errorf("config load error: %w", err)
	}

	config.Inbound = nil
	var essentialApp []*serial.TypedMessage
	for _, app := range config.App {
		if app.Type == "xray.app.proxyman.OutboundConfig" ||
			app.Type == "xray.app.dispatcher.Config" ||
			app.Type == "xray.app.log.Config" {
			essentialApp = append(essentialApp, app)
		}
	}
	config.App = essentialApp

	if err := ctx.Err(); err != nil {
		return nil, err
	}
	inst, err := core.NewWithContext(ctx, config)
	if err != nil {
		return nil, fmt.Errorf("instance creation failed: %w", err)
	}
	return inst, nil
}

// measureInstDelay measures the delay for an instance to a given URL
func measureInstDelay(ctx context.Context, inst *core.Instance, url string) (int64, error) {
	if url == "" {
		url = "https://www.google.com/generate_204"
	}

	tr := &http.Transport{
		TLSHandshakeTimeout: 6 * time.Second,
		DisableKeepAlives:   false,
		DialContext: func(_ context.Context, network, addr string) (net.Conn, error) {
			// Dials can outlive individual HTTP requests. Bind Xray's
			// connection to the shared probe context.
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			dest, err := corenet.ParseDestination(fmt.Sprintf("%s:%s", network, addr))
			if err != nil {
				return nil, err
			}
			return core.Dial(ctx, inst, dest)
		},
	}

	client := &http.Client{Transport: tr}

	var minDuration int64 = -1
	success := false
	var lastErr error

	defer tr.CloseIdleConnections()

	const attempts = 2
	for i := 0; i < attempts; i++ {
		if ctx.Err() != nil {
			break
		}

		req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
		if err != nil {
			return -1, fmt.Errorf("failed to create HTTP request: %w", err)
		}

		start := time.Now()
		resp, err := client.Do(req)
		if err != nil {
			lastErr = err
			continue
		}

		if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusNoContent {
			resp.Body.Close()
			lastErr = fmt.Errorf("invalid status: %s", resp.Status)
			continue
		}

		_, err = io.Copy(io.Discard, resp.Body)
		resp.Body.Close()
		if err != nil {
			lastErr = fmt.Errorf("failed to read response body: %w", err)
			continue
		}

		duration := time.Since(start).Milliseconds()
		if !success || duration < minDuration {
			minDuration = duration
		}

		success = true
	}
	if err := ctx.Err(); err != nil && (!success || errors.Is(err, context.Canceled)) {
		return -1, err
	}
	if !success {
		return -1, lastErr
	}
	return minDuration, nil
}
