package keenetic

import (
	"context"
	"fmt"
	"slices"
	"time"
)

const vpnRoutingScopeState = "horizon-vpn-routing-scope"

type vpnRoutingScopeStore interface {
	LoadJSON(string, any) error
	SaveJSON(string, any) error
}

type savedVPNRoutingScope struct {
	Suspended bool     `json:"suspended"`
	Servers   []string `json:"servers"`
}

// WithVPNRoutingScope serializes the table move with native VPN changes and
// the DNS reconciler. Persist suspended assignments before the first write.
func (b *Backend) WithVPNRoutingScope(ctx context.Context, store vpnRoutingScopeStore, global bool, change func() error) error {
	b.vpnPolicyMu.Lock()
	defer b.vpnPolicyMu.Unlock()
	var saved savedVPNRoutingScope
	if err := store.LoadJSON(vpnRoutingScopeState, &saved); err != nil {
		return err
	}
	if global {
		bindings, err := b.readAllVPNPolicyBindings(ctx)
		if err != nil {
			return err
		}
		if !saved.Suspended {
			saved.Servers = nil
		}
		var native []string
		for _, binding := range bindings {
			if binding.Policy == horizonRoutePolicyID {
				native = append(native, binding.Interface)
			}
		}
		slices.Sort(native)
		native = slices.Compact(native)
		if len(native) != 0 {
			view, err := b.readVPNServers(ctx, true)
			if err != nil {
				return err
			}
			for _, iface := range native {
				found := false
				for _, row := range view.Servers {
					if row.Interface == iface && row.Mode == VPNPolicyHorizon && row.scopeEligible {
						saved.Servers = append(saved.Servers, row.ID)
						found = true
					}
				}
				if !found {
					return fmt.Errorf("К политике Horizon привязан сторонний интерфейс %q. Его назначение сохранено.", iface)
				}
			}
		}
		slices.Sort(saved.Servers)
		saved.Servers = slices.Compact(saved.Servers)
		saved.Suspended = true
		if err := store.SaveJSON(vpnRoutingScopeState, saved); err != nil {
			return err
		}
		for _, iface := range native {
			if err := b.changeVPNRoutingBinding(ctx, iface, false); err != nil {
				return err
			}
		}
	}
	if err := change(); err != nil {
		return err
	}
	if !global && len(saved.Servers) != 0 {
		view, err := b.readVPNServers(ctx, true)
		if err != nil {
			return err
		}
		var restored []string
		for _, row := range view.Servers {
			if !slices.Contains(saved.Servers, row.ID) || !row.scopeEligible || row.Mode != VPNPolicyDirect ||
				slices.Contains(restored, row.Interface) {
				continue
			}
			if err := b.changeVPNRoutingBinding(ctx, row.Interface, true); err != nil {
				return err
			}
			restored = append(restored, row.Interface)
		}
	}
	for attempt := 0; ; attempt++ {
		err := b.refreshVPNDNSLocked(ctx)
		if err == nil {
			break
		}
		if attempt == 3 || ctx.Err() != nil {
			return fmt.Errorf("не удалось подтвердить DNS входящих VPN: %w", err)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(300 * time.Millisecond):
		}
	}
	if err := b.SaveNativeWarpConfiguration(ctx); err != nil {
		return fmt.Errorf("KeeneticOS не сохранил режим маршрутизации: %w", err)
	}
	if !global {
		if err := b.waitForDNSPort53(ctx); err != nil {
			return fmt.Errorf("не удалось подтвердить перехват DNS после переключения режима: %w", err)
		}
	}
	if !global && saved.Suspended {
		if err := store.SaveJSON(vpnRoutingScopeState, savedVPNRoutingScope{}); err != nil {
			return err
		}
	}
	b.vpnGlobalScope = global
	return nil
}

func (b *Backend) changeVPNRoutingBinding(ctx context.Context, iface string, horizon bool) error {
	if !vpnTargetID.MatchString(iface) {
		return fmt.Errorf("неподдерживаемый интерфейс политики Horizon %q", iface)
	}
	cmd := "no ip hotspot policy " + iface
	if horizon {
		cmd = "ip hotspot policy " + iface + " " + horizonRoutePolicyID
	}
	if err := b.post(ctx, map[string]string{"parse": cmd}); err != nil {
		return err
	}
	current, err := b.readVPNPolicyBindings(ctx)
	if err != nil {
		return err
	}
	want := VPNPolicyDirect
	if horizon {
		want = VPNPolicyHorizon
	}
	if vpnMode(current[iface]) != want {
		return fmt.Errorf("KeeneticOS не подтвердил перенос %s", iface)
	}
	return nil
}
