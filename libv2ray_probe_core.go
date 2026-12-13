package libv2ray

import (
	"context"
	"errors"
	"fmt"
	"sync"

	"github.com/xtls/xray-core/app/outbound"
	"github.com/xtls/xray-core/common"
	"github.com/xtls/xray-core/common/buf"
	core "github.com/xtls/xray-core/core"
	"github.com/xtls/xray-core/infra/conf"
)

// Only one controller may own a temporary core, including during retries.
var probeCoreGate = make(chan struct{}, 1)

type probeCore struct {
	ctx      context.Context
	cancel   context.CancelFunc
	inst     *core.Instance
	handlers outbound.Manager
	active   sync.RWMutex
}

func startProbe(parent context.Context, config *conf.Config, results *probeResults) (*probeCore, error) {
	select {
	case probeCoreGate <- struct{}{}:
	case <-parent.Done():
		return nil, parent.Err()
	}
	p := new(probeCore)
	p.ctx, p.cancel = context.WithCancel(parent)
	// Close on errors and panics, even if startup only partially succeeded.
	ready := false
	defer func() {
		if !ready {
			p.close()
		}
	}()

	coreInitMu.Lock()
	defer coreInitMu.Unlock()
	if err := p.ctx.Err(); err != nil {
		return nil, err
	}
	if len(config.OutboundConfigs) == 0 {
		return nil, errors.New("probe requires an outbound")
	}
	// Build only probe settings. API and metrics can shadow a target by
	// tag, and Config.Build applies env overrides to the whole process.
	settings := &conf.Config{LogConfig: config.LogConfig, DNSConfig: config.DNSConfig, Policy: config.Policy}
	balanced := results != nil && config.RouterConfig != nil && len(config.RouterConfig.Balancers) > 0
	cfg, err := settings.Build()
	if err != nil {
		return nil, err
	}
	p.inst, err = core.NewWithContext(p.ctx, cfg)
	if err != nil {
		return nil, err
	}
	p.handlers = p.inst.OutboundManager()
	if err := p.addOutbounds(config.OutboundConfigs); err != nil {
		return nil, err
	}
	if balanced {
		if err := results.init(p.ctx, p.inst, config.RouterConfig); err != nil {
			return nil, err
		}
	}
	if err := p.ctx.Err(); err != nil {
		return nil, err
	}
	if err := p.inst.Start(); err != nil {
		return nil, fmt.Errorf("probe startup failed: %w", err)
	}
	ready = true
	return p, nil
}

func (p *probeCore) addOutbounds(configs []conf.OutboundDetourConfig) error {
	for _, outboundConfig := range configs {
		if err := p.ctx.Err(); err != nil {
			return err
		}
		out, err := outboundConfig.Build()
		if err != nil {
			return err
		}
		// AddOutboundHandler creates the handler with this instance's private dependencies.
		tag := out.Tag
		if tag == "" {
			out.Tag = "probe-default"
			for p.handlers.GetHandler(out.Tag) != nil {
				out.Tag += "_"
			}
		}
		if err := core.AddOutboundHandler(p.inst, out); err != nil {
			return err
		}
		handler := p.handlers.GetHandler(out.Tag)
		if err := p.handlers.RemoveHandler(p.ctx, out.Tag); err != nil {
			return err
		}
		h := &probeOutbound{Handler: handler, tag: tag, owner: p}
		if err := p.handlers.AddHandler(p.ctx, h); err != nil {
			h.Close()
			return err
		}
	}
	return nil
}

func (p *probeCore) close() {
	defer func() { <-probeCoreGate }()
	p.cancel()
	// Xray dispatches asynchronously. Drain dial retries before the next
	// core can replace the process-wide DNS client and outbound manager.
	p.active.Lock()
	defer p.active.Unlock()
	if p.inst != nil {
		p.inst.Close()
	}
}

type probeOutbound struct {
	outbound.Handler
	tag   string
	owner *probeCore
}

func (h *probeOutbound) Tag() string { return h.tag }

func (h *probeOutbound) Dispatch(ctx context.Context, link *buf.Link) {
	// A chained dial can arrive while close waits for its parent.
	locked := h.owner.active.TryRLock()
	if locked {
		defer h.owner.active.RUnlock()
	}
	if !locked || h.owner.ctx.Err() != nil || ctx.Err() != nil {
		common.Interrupt(link.Reader)
		common.Interrupt(link.Writer)
		return
	}
	// dialerProxy detaches cancellation when dispatching the next hop.
	if ctx.Done() == nil {
		var cancel context.CancelFunc
		ctx, cancel = context.WithCancel(ctx)
		defer cancel()
		stop := context.AfterFunc(h.owner.ctx, cancel)
		defer stop()
	}
	h.Handler.Dispatch(ctx, link)
}
