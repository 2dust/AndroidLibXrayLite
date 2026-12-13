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
	core "github.com/xtls/xray-core/core"
	"github.com/xtls/xray-core/features/extension"
	"github.com/xtls/xray-core/features/outbound"
	"github.com/xtls/xray-core/features/routing"
	"github.com/xtls/xray-core/infra/conf"
	coreserial "github.com/xtls/xray-core/infra/conf/serial"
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

// Only one controller may own a temporary core, including during retries.
var probeCoreGate = make(chan struct{}, 1)

func acquireProbeCore(ctx context.Context) error {
	select {
	case probeCoreGate <- struct{}{}:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// Invalid profiles can panic during Xray configuration or startup. Report
// the failure to the caller so it can isolate the profile and retry the rest.
func recoverProbe(err *error) {
	if value := recover(); value != nil {
		*err = fmt.Errorf("probe panicked: %v", value)
	}
}

// MeasureDelay retries a single profile with one HEAD request. Like the
// legacy probe, it requires HTTP 200 or 204. Burst reports any HTTP response.
func (c *ProbeController) MeasureDelay(configContent, url string) (delay int64, err error) {
	defer recoverProbe(&err)
	delay = -1
	ctx, cancel := context.WithTimeout(c.ctx, 5*time.Second)
	defer cancel()
	if err := acquireProbeCore(ctx); err != nil {
		return -1, err
	}
	defer func() { <-probeCoreGate }()
	delay, err = measureOutboundDelay(ctx, cancel, configContent, url, http.MethodHead, 1)
	if err == nil {
		delay = max(1, delay)
	}
	return delay, err
}

type probeGroup struct {
	GUID         string   `json:"guid"`
	OutboundTags []string `json:"outboundTags"`
	BalancerTag  string   `json:"balancerTag"`
	remaining    int
}

type probeTarget struct {
	group *probeGroup
	tag   string
}

// Probe checks each target once through one temporary Burst Observatory.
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
	if err := acquireProbeCore(c.ctx); err != nil {
		return err
	}
	defer func() { <-probeCoreGate }()

	config, err := coreserial.DecodeJSONConfigStrict(strings.NewReader(configContent))
	if err != nil {
		return err
	}
	ctx, cancel := context.WithCancelCause(c.ctx)
	var workers sync.WaitGroup
	var inst *core.Instance
	defer func() {
		cancel(nil)
		workers.Wait()
		if inst != nil {
			inst.Close()
		}
	}()
	inst, err = newBatchInstance(ctx, config)
	if err != nil {
		return err
	}

	targets, err := probeTargets(inst, config.RouterConfig, groups)
	if err != nil {
		return err
	}
	burst, ok := inst.GetFeature(extension.ObservatoryType()).(extension.BurstObservatory)
	if !ok {
		return errors.New("burst observatory is unavailable")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := inst.Start(); err != nil {
		return fmt.Errorf("probe startup failed: %w", err)
	}

	router, _ := inst.GetFeature(routing.RouterType()).(routing.BalancerPrincipleTarget)

	count := len(targets)
	jobs := make(chan probeTarget, count)
	for _, target := range targets {
		jobs <- target
	}
	close(jobs)
	// A slot per target lets workers finish even if the handler fails.
	completed := make(chan *probeGroup, count)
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
				burst.Check([]string{target.tag})
				completed <- target.group
			}
		})
	}

	return collectProbeResults(ctx, burst, router, handler, completed, count)
}

func collectProbeResults(
	ctx context.Context, burst extension.BurstObservatory, router routing.BalancerPrincipleTarget,
	handler ProbeHandler, completed <-chan *probeGroup, remaining int,
) error {
	var batch []*probeGroup
	var flush <-chan time.Time
	for remaining > 0 {
		select {
		case <-ctx.Done():
			return context.Cause(ctx)
		case group := <-completed:
			batch = append(batch, group)
			remaining--
			if len(batch) == 1 && remaining > 0 {
				// GetObservation builds a snapshot of all checked outbounds.
				flush = time.After(50 * time.Millisecond)
			}
			if remaining > 0 {
				continue
			}
		case <-flush:
		}
		if err := reportProbeBatch(ctx, burst, router, batch, handler); err != nil {
			return err
		}
		batch = batch[:0]
		flush = nil
	}
	return context.Cause(ctx)
}

func newBatchInstance(ctx context.Context, config *conf.Config) (*core.Instance, error) {
	burst := config.BurstObservatory
	if burst == nil || burst.HealthCheck == nil || config.Observatory != nil {
		return nil, errors.New("probe requires burstObservatory.pingConfig and no other observatory")
	}
	// Check each target once. A selector starts an independent scheduler,
	// and a larger sample count allocates unused history for every target.
	burst.SubjectSelector = nil
	burst.HealthCheck.SamplingCount = 1
	// Ignore inbound listeners and process-wide environment overrides.
	config.InboundConfigs = nil
	config.Env = nil

	coreInitMu.Lock()
	defer coreInitMu.Unlock()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	cfg, err := config.Build()
	if err != nil {
		return nil, fmt.Errorf("invalid probe config: %w", err)
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return core.NewWithContext(ctx, cfg)
}

func probeTargets(inst *core.Instance, router *conf.RouterConfig, groups []probeGroup) ([]probeTarget, error) {
	manager := inst.GetFeature(outbound.ManagerType()).(outbound.Manager)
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
			rounds[j] = append(rounds[j], probeTarget{group, tag})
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

func reportProbeBatch(
	ctx context.Context, burst extension.BurstObservatory, router routing.BalancerPrincipleTarget,
	batch []*probeGroup, handler ProbeHandler,
) error {
	// Query each balancer before reading delays. Its selection can include
	// a target that finished while the workers were still checking others.
	selected := make(map[*probeGroup]string)
	for _, group := range batch {
		if err := context.Cause(ctx); err != nil {
			return err
		}
		if _, ok := selected[group]; ok {
			continue
		}
		if group.BalancerTag == "" {
			selected[group] = group.OutboundTags[0]
			continue
		}
		if router == nil {
			return errors.New("probe balancer is unavailable")
		}
		tags, err := router.GetPrincipleTarget(group.BalancerTag)
		if err != nil {
			return err
		}
		selected[group] = ""
		if len(tags) > 0 {
			// LeastLoad can return several candidates. Report the first.
			selected[group] = tags[0]
		}
	}
	message, err := burst.GetObservation(ctx)
	if err != nil {
		return err
	}
	result, ok := message.(*observatory.ObservationResult)
	if !ok {
		return errors.New("unexpected probe observation")
	}
	statuses := make(map[string]*observatory.OutboundStatus, len(result.GetStatus()))
	for _, status := range result.GetStatus() {
		statuses[status.GetOutboundTag()] = status
	}
	for _, group := range batch {
		if err := context.Cause(ctx); err != nil {
			return err
		}
		delay := int64(-1)
		if status := statuses[selected[group]]; status.GetAlive() {
			// The app reserves zero for untested profiles.
			delay = max(1, status.GetDelay())
		}
		group.remaining--
		handler.OnProbeResult(group.GUID, delay, group.remaining == 0)
	}
	return nil
}
