package warp

import (
	"context"
	"errors"
	"net/netip"
	"sync"
	"time"

	"nuxk.dev/horizon/core/internal/engine"
	"nuxk.dev/horizon/core/internal/plane"
)

var ErrTunnelCheckBusy = errors.New("Дождитесь завершения операции с WARP и повторите проверку")

type TunnelState string

const (
	TunnelNotConfigured TunnelState = "not_configured"
	TunnelUnavailable   TunnelState = "unavailable"
	TunnelDown          TunnelState = "down"
	TunnelProbeFailed   TunnelState = "probe_failed"
	TunnelWorking       TunnelState = "working"
)

type TunnelCheck struct {
	State     TunnelState `json:"state"`
	Interface string      `json:"interface,omitempty"`
	EgressIP  string      `json:"egress_ip,omitempty"`
}

type TunnelChecks struct {
	Selected string      `json:"selected"`
	USQUE    TunnelCheck `json:"usque"`
	Keenetic TunnelCheck `json:"keenetic"`
}

// CheckTunnels observes both adapters without changing a transport or its routes.
func (m *Mux) CheckTunnels(ctx context.Context) (TunnelChecks, error) {
	checks := TunnelChecks{
		Selected: plane.WarpUSQUE,
		USQUE:    TunnelCheck{State: TunnelNotConfigured},
		Keenetic: TunnelCheck{State: TunnelNotConfigured},
	}
	if m == nil {
		return checks, nil
	}
	if !m.action.TryLock() {
		return TunnelChecks{}, ErrTunnelCheckBusy
	}
	defer m.action.Unlock()
	m.mu.RLock()
	checks.Selected = m.state.Transport
	pending := m.state.Pending
	m.mu.RUnlock()
	if pending {
		return TunnelChecks{}, ErrTunnelCheckBusy
	}

	// Leave room for the script runner's wait delay within the HTTP deadline.
	ctx, cancel := context.WithTimeout(ctx, 17*time.Second)
	defer cancel()
	var joined sync.WaitGroup
	if m.usque != nil {
		joined.Add(1)
		go func() {
			defer joined.Done()
			checks.USQUE = checkTunnel(ctx, m.usque, "")
		}()
	}
	if native, ok := m.awg.(interface{ NativeInterface() string }); ok {
		if iface := native.NativeInterface(); iface != "" {
			checks.Keenetic = checkTunnel(ctx, m.awg, iface)
		}
	}
	joined.Wait()

	// Queue can set Pending while it waits for action. A pending switch makes
	// the just-observed snapshot unsuitable for display as the current state.
	m.mu.RLock()
	pending = m.state.Pending
	m.mu.RUnlock()
	if pending {
		return TunnelChecks{}, ErrTunnelCheckBusy
	}
	return checks, nil
}

func checkTunnel(ctx context.Context, adapter engine.Engine, iface string) TunnelCheck {
	check := TunnelCheck{State: TunnelUnavailable, Interface: iface}
	info, err := adapter.Info(ctx)
	if err != nil {
		return check
	}
	if check.Interface == "" {
		check.Interface = info.Iface
	}
	if !info.Running {
		check.State = TunnelDown
		return check
	}
	probe, err := adapter.Probe(ctx, nil)
	ip, parseErr := netip.ParseAddr(probe.EgressIP)
	warp := probe.Detail["warp"]
	if err != nil || !probe.OK || parseErr != nil || ip.Zone() != "" || (warp != "on" && warp != "plus") {
		check.State = TunnelProbeFailed
		return check
	}
	check.State = TunnelWorking
	check.EgressIP = ip.String()
	return check
}
