package libv2ray

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/xtls/xray-core/app/observatory"
	"github.com/xtls/xray-core/app/router"
	core "github.com/xtls/xray-core/core"
	"github.com/xtls/xray-core/features/extension"
	"github.com/xtls/xray-core/features/outbound"
	"github.com/xtls/xray-core/features/routing"
	"github.com/xtls/xray-core/infra/conf"
	coreserial "github.com/xtls/xray-core/infra/conf/serial"
	"google.golang.org/protobuf/proto"
)

// ProbeHandler receives one serialized update per target. Only the last
// update for a group sets completed. A negative delay means no live target.
type ProbeHandler interface {
	OnProbeResult(groupID string, delay int64, completed bool)
}

// ProbeController owns a cancellable sequence of batches and individual retries.
// Xray's dialer is process-wide. Use a separate process from the VPN and legacy
// MeasureOutboundDelay calls. A handler may cancel, but must not start a probe.
type ProbeController struct {
	ctx    context.Context
	cancel context.CancelFunc
}

func NewProbeController() *ProbeController {
	ctx, cancel := context.WithCancel(context.Background())
	return &ProbeController{ctx: ctx, cancel: cancel}
}

// Cancel stops the current probe and prevents further calls on this controller.
func (c *ProbeController) Cancel() {
	c.cancel()
}

const probeTimeout = 5 * time.Second

// Invalid profiles can panic during Xray configuration or startup. Report
// the failure to the caller so it can isolate the profile and retry the rest.
func recoverProbe(err *error) {
	if value := recover(); value != nil {
		*err = fmt.Errorf("probe panicked: %v", value)
	}
}

// MeasureDelay retries an individual profile with one HEAD request.
func (c *ProbeController) MeasureDelay(configContent, url string) (delay int64, err error) {
	defer recoverProbe(&err)
	delay = -1
	if err := c.ctx.Err(); err != nil {
		return -1, err
	}
	ctx, cancel := context.WithTimeout(c.ctx, probeTimeout)
	defer cancel()
	config, err := coreserial.DecodeJSONConfig(strings.NewReader(configContent))
	if err != nil {
		return -1, err
	}
	// Individual retries use the same outbound-only config as the legacy API.
	config.DNSConfig, config.Policy = nil, nil
	probe, err := startProbe(ctx, config, nil)
	if err != nil {
		return -1, err
	}
	defer probe.close()
	d, err := measureHTTPDelay(probe.ctx, probe.inst, "", url, http.MethodHead, 1)
	if err != nil {
		return -1, err
	}
	return max(1, d.Milliseconds()), nil
}

type probeGroup struct {
	GUID         string   `json:"guid"`
	OutboundTags []string `json:"outboundTags"`
	BalancerTag  string   `json:"balancerTag"`
	remaining    int
	delay        int64
	dirty        bool
	status       []*observatory.OutboundStatus
}

type probeTarget struct {
	group *probeGroup
	tag   string
	delay time.Duration
}

// Probe checks each target once through one temporary Xray instance.
// maxConcurrency limits active checks across all groups. Balancer groups must
// list all members of a leastPing or leastLoad balancer without a fallback.
func (c *ProbeController) Probe(
	configContent, groupsJSON string, maxConcurrency int32, handler ProbeHandler,
) (err error) {
	defer recoverProbe(&err)
	if err := c.ctx.Err(); err != nil {
		return err
	}
	var groups []probeGroup
	if err := json.Unmarshal([]byte(groupsJSON), &groups); err != nil {
		return fmt.Errorf("invalid probe groups: %w", err)
	}
	if len(groups) == 0 || handler == nil {
		return errors.New("probe requires groups and a handler")
	}
	config, err := coreserial.DecodeJSONConfigStrict(strings.NewReader(configContent))
	if err != nil {
		return err
	}
	burst := config.BurstObservatory
	if burst == nil || burst.HealthCheck == nil || config.Observatory != nil {
		return errors.New("probe requires burstObservatory.pingConfig and no other observatory")
	}
	ping := burst.HealthCheck
	method := strings.TrimSpace(ping.HttpMethod)
	if method == "" {
		method = http.MethodHead
	}
	if method != http.MethodHead && method != http.MethodGet {
		return errors.New("probe requires HEAD or GET")
	}
	timeout := time.Duration(ping.Timeout)
	if timeout <= 0 {
		timeout = probeTimeout
	}
	url := strings.TrimSpace(ping.Destination)
	if url == "" {
		url = "https://connectivitycheck.gstatic.com/generate_204"
	}
	var results probeResults
	probe, err := startProbe(c.ctx, config, &results)
	if err != nil {
		return err
	}
	defer probe.close()
	targets, err := probeTargets(probe.handlers, config.RouterConfig, groups)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithCancelCause(probe.ctx)
	var workers sync.WaitGroup
	defer workers.Wait()
	defer cancel(nil)
	count := len(targets)
	jobs := make(chan probeTarget, count)
	for _, target := range targets {
		jobs <- target
	}
	close(jobs)
	// A slot per target lets workers finish even if the handler fails.
	completed := make(chan probeTarget, count)
	for range min(max(1, int(maxConcurrency)), count) {
		workers.Go(func() {
			defer func() {
				if value := recover(); value != nil {
					cancel(fmt.Errorf("probe check panicked: %v", value))
				}
			}()
			for target := range jobs {
				if ctx.Err() != nil {
					return
				}
				checkCtx, stop := context.WithTimeout(ctx, timeout)
				target.delay, _ = measureHTTPDelay(checkCtx, probe.inst, target.tag, url, method, 1)
				stop()
				completed <- target
			}
		})
	}
	return results.collect(ctx, handler, completed, count)
}

func probeTargets(manager outbound.Manager, router *conf.RouterConfig, groups []probeGroup) ([]probeTarget, error) {
	balancers := make(map[string]*conf.BalancingRule)
	if router != nil {
		for _, rule := range router.Balancers {
			balancers[rule.Tag] = rule
		}
	}
	ids := make(map[string]bool, len(groups))
	tags := make(map[string]*probeGroup)
	var rounds [][]probeTarget
	for i := range groups {
		group := &groups[i]
		group.remaining = len(group.OutboundTags)
		group.delay = -1
		if group.GUID == "" || ids[group.GUID] || group.remaining == 0 {
			return nil, fmt.Errorf("invalid probe group %q", group.GUID)
		}
		ids[group.GUID] = true
		// Take one member from each group before scheduling second members.
		for j, tag := range group.OutboundTags {
			if tag == "" || tags[tag] != nil || manager.GetHandler(tag) == nil {
				return nil, fmt.Errorf("invalid or duplicate probe target %q", tag)
			}
			tags[tag] = group
			if j == len(rounds) {
				rounds = append(rounds, nil)
			}
			rounds[j] = append(rounds[j], probeTarget{group: group, tag: tag})
		}
		if group.BalancerTag == "" {
			if group.remaining != 1 {
				return nil, fmt.Errorf("probe group %q needs a balancer", group.GUID)
			}
			continue
		}
		rule := balancers[group.BalancerTag]
		if rule == nil || rule.FallbackTag != "" || (rule.Strategy.Type != "leastping" && rule.Strategy.Type != "leastload") {
			return nil, fmt.Errorf("unsupported probe balancer %q", group.BalancerTag)
		}
		candidates := manager.(outbound.HandlerSelector).Select(rule.Selectors)
		outsideGroup := func(tag string) bool { return tags[tag] != group }
		if len(candidates) != group.remaining || slices.ContainsFunc(candidates, outsideGroup) {
			return nil, fmt.Errorf("probe targets do not match balancer %q", rule.Tag)
		}
	}
	return slices.Concat(rounds...), nil
}

// The collector owns the samples. Xray reads them synchronously when
// selecting a balancer candidate, without scheduling checks or aging samples.
type probeResults struct {
	router      *router.Router
	observation observatory.ObservationResult
}

func (*probeResults) Type() any    { return extension.ObservatoryType() }
func (*probeResults) Start() error { return nil }
func (*probeResults) Close() error { return nil }
func (r *probeResults) GetObservation(context.Context) (proto.Message, error) {
	return &r.observation, nil
}

func (r *probeResults) init(inst *core.Instance, routingConfig *conf.RouterConfig) error {
	cfg, err := (&conf.RouterConfig{Balancers: routingConfig.Balancers}).Build()
	if err != nil {
		return err
	}
	if err := inst.AddFeature(r); err != nil {
		return err
	}
	r.router = inst.GetFeature(routing.RouterType()).(*router.Router)
	return r.router.ReloadRules(cfg, false)
}

func (g *probeGroup) record(tag string, delay time.Duration) {
	if delay < 0 {
		return
	}
	if g.BalancerTag == "" {
		g.delay = max(1, delay.Milliseconds())
		return
	}
	// Burst uses half the RTT as the deviation for a single sample.
	g.status = append(g.status, &observatory.OutboundStatus{
		OutboundTag: tag, Alive: true, Delay: delay.Milliseconds(),
		HealthPing: &observatory.HealthPingMeasurementResult{
			All: 1, Average: int64(delay), Deviation: int64(delay / 2),
		},
	})
	g.dirty = true
}

func (r *probeResults) selectDelay(group *probeGroup) (int64, error) {
	r.observation.Status = group.status
	tags, err := r.router.GetPrincipleTarget(group.BalancerTag)
	if err != nil || len(tags) == 0 {
		return -1, err
	}
	// leastLoad can return several candidates. Report the first.
	for _, status := range group.status {
		if status.OutboundTag == tags[0] {
			return max(1, status.Delay), nil
		}
	}
	return -1, nil
}

func (r *probeResults) collect(ctx context.Context, handler ProbeHandler, completed <-chan probeTarget, remaining int) error {
	var batch []*probeGroup
	var flush <-chan time.Time
	for remaining > 0 {
		select {
		case <-ctx.Done():
			return context.Cause(ctx)
		case target := <-completed:
			target.group.record(target.tag, target.delay)
			batch = append(batch, target.group)
			remaining--
			if len(batch) == 1 && remaining > 0 {
				flush = time.After(50 * time.Millisecond)
			}
			if remaining > 0 {
				continue
			}
		case <-flush:
		}
		for _, group := range batch {
			if err := context.Cause(ctx); err != nil {
				return err
			}
			if group.dirty {
				delay, err := r.selectDelay(group)
				if err != nil {
					return err
				}
				group.delay = delay
				group.dirty = false
			}
			group.remaining--
			handler.OnProbeResult(group.GUID, group.delay, group.remaining == 0)
		}
		batch = batch[:0]
		flush = nil
	}
	return context.Cause(ctx)
}
