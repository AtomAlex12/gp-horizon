package keenetic

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"

	"nuxk.dev/horizon/core/internal/plane"
)

const routePermitOwnership = "keenetic-horizon-route-permits"

type horizonRoutePermitStore interface {
	LoadJSON(name string, v any) error
	SaveJSON(name string, v any) error
}

// ConfigureHorizonRoutePermits records only permits created by Horizon.
// manualWireguard is the dedicated WARP interface explicitly configured by the administrator.
func (b *Backend) ConfigureHorizonRoutePermits(store horizonRoutePermitStore, manualWireguard string) {
	b.routeMu.Lock()
	defer b.routeMu.Unlock()
	b.routePermitStore = store
	b.routePermitManualWireguard = manualWireguard
}

func routePermitInterface(name string) (string, bool) {
	switch {
	case strings.EqualFold(name, "OpkgTun0"):
		return "OpkgTun0", true
	case strings.EqualFold(name, "OpkgTun1"):
		return "OpkgTun1", true
	case strings.HasPrefix(strings.ToLower(name), "wireguard"):
		suffix := name[len("Wireguard"):]
		if index, err := strconv.ParseUint(suffix, 10, 16); err == nil && strconv.FormatUint(index, 10) == suffix {
			return "Wireguard" + suffix, true
		}
	}
	return "", false
}

func (b *Backend) checkRoutePermitOwner(ctx context.Context, r plane.Route, name string) error {
	if name == "OpkgTun0" && r.Group == "nuxk-warp" || name == "OpkgTun1" && r.Group == "nuxk-vless" {
		return nil
	}
	if strings.HasPrefix(name, "Wireguard") && r.Group == "nuxk-warp" {
		ifaces, err := b.Interfaces(ctx)
		if err != nil {
			return err
		}
		for _, iface := range ifaces {
			if strings.EqualFold(iface.Name, name) && strings.EqualFold(iface.Type, "Wireguard") &&
				(iface.Label == "Horizon-WARP-Managed" || strings.EqualFold(name, b.routePermitManualWireguard)) {
				return nil
			}
		}
	}
	return fmt.Errorf("Horizon не владеет разрешением интерфейса %q", r.Interface)
}

func (b *Backend) readRoutePermits(ctx context.Context) (map[string]bool, error) {
	var policies map[string]struct {
		Permit []struct {
			Interface string `json:"interface"`
			Enabled   bool   `json:"enabled"`
			No        bool   `json:"no"`
		} `json:"permit"`
	}
	if err := b.get(ctx, "ip/policy", &policies); err != nil {
		return nil, err
	}
	policy, exists := policies[horizonRoutePolicyID]
	if !exists {
		return nil, errors.New("политика Keenetic для маршрутов Horizon не найдена")
	}
	result := make(map[string]bool)
	for _, entry := range policy.Permit {
		if name, ok := routePermitInterface(entry.Interface); ok {
			result[name] = entry.Enabled && !entry.No
		}
	}
	return result, nil
}

func (b *Backend) setRoutePermit(ctx context.Context, name string, allow bool) (bool, error) {
	if canonical, ok := routePermitInterface(name); !ok || canonical != name {
		return false, fmt.Errorf("недопустимый интерфейс политики Horizon %q", name)
	}
	current, err := b.readRoutePermits(ctx)
	if err != nil || current[name] == allow {
		return false, err
	}
	command := "permit"
	if !allow {
		command = "no permit"
	}
	if err := b.post(ctx, map[string]any{"parse": "ip policy " + horizonRoutePolicyID + " " + command + " global " + name}); err != nil {
		if allow && strings.HasPrefix(name, "Wireguard") && strings.Contains(err.Error(), "no such global interface") {
			err = fmt.Errorf("KeeneticOS требует флажок «Использовать для выхода в интернет» для включения %s в политику Horizon: %w", name, err)
		}
		return true, err
	}
	current, err = b.readRoutePermits(ctx)
	if err == nil && current[name] != allow {
		return true, fmt.Errorf("Keenetic не подтвердил разрешение интерфейса %q", name)
	}
	return true, err
}

func (b *Backend) loadRoutePermits() (map[string]bool, error) {
	if b.routePermitStore == nil {
		return maps.Clone(b.routePermits), nil
	}
	var owned map[string]bool
	err := b.routePermitStore.LoadJSON(routePermitOwnership, &owned)
	return owned, err
}

func (b *Backend) saveRoutePermits(owned map[string]bool) error {
	if b.routePermitStore == nil {
		b.routePermits = maps.Clone(owned)
		return nil
	}
	return b.routePermitStore.SaveJSON(routePermitOwnership, owned)
}

type routePermitPlan struct {
	owned, prepared, final map[string]bool
	add, remove            []string
}

func (b *Backend) planRoutePermits(ctx context.Context, scoped []plane.Route, changes []scopedRouteChange) (routePermitPlan, error) {
	var plan routePermitPlan
	owned, err := b.loadRoutePermits()
	if err != nil {
		return plan, err
	}
	if len(owned) == 0 && !slices.ContainsFunc(scoped, func(r plane.Route) bool { return plane.Owned(r.Group) }) {
		return plan, nil
	}
	current, err := b.readRoutePermits(ctx)
	if err != nil {
		return plan, err
	}
	plan.owned, plan.prepared = owned, make(map[string]bool)
	maps.Copy(plan.prepared, owned)
	used := make(map[string]bool)
	for _, r := range scoped {
		binding := slices.ContainsFunc(changes, func(change scopedRouteChange) bool {
			return change.scoped && !change.remove && routeIdentity(change.route) == routeIdentity(r)
		})
		name, ok := routePermitInterface(r.Interface)
		if !ok {
			if plane.Owned(r.Group) && binding {
				return plan, fmt.Errorf("интерфейс маршрута Horizon %q не поддерживает политику", r.Interface)
			}
			continue
		}
		used[name] = true
		if !plane.Owned(r.Group) || current[name] {
			continue
		}
		if r.Group == "nuxk-warp" && !binding && !owned[name] {
			continue
		}
		if !slices.Contains(plan.add, name) {
			if err := b.checkRoutePermitOwner(ctx, r, name); err != nil {
				if binding {
					return plan, err
				}
				// A rule already edited in Keenetic can point at a tunnel
				// outside Horizon. Do not repair its permit or block writes
				// to other rules because the native permit is absent.
				continue
			}
			plan.add = append(plan.add, name)
			plan.prepared[name] = true
		}
	}
	plan.final = maps.Clone(plan.prepared)
	for name := range owned {
		if used[name] {
			continue
		}
		delete(plan.final, name)
		if current[name] {
			plan.remove = append(plan.remove, name)
		}
	}
	slices.Sort(plan.add)
	slices.Sort(plan.remove)
	return plan, nil
}

func (b *Backend) applyRouteChanges(ctx context.Context, changes []scopedRouteChange, finalScoped []plane.Route, verify func() error) error {
	permits, err := b.planRoutePermits(ctx, finalScoped, changes)
	if err != nil {
		return err
	}
	if !maps.Equal(permits.owned, permits.prepared) {
		if err := b.saveRoutePermits(permits.prepared); err != nil {
			return err
		}
	}
	var applied, checkedAdds int
	var added, removed []string
	rollback := func(cause error) error {
		restoreCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 45*time.Second)
		defer cancel()
		var restore error
		for _, name := range removed {
			_, err := b.setRoutePermit(restoreCtx, name, true)
			restore = errors.Join(restore, err)
		}
		for i := applied - 1; i >= 0; i-- {
			restore = errors.Join(restore, b.undoRouteChange(restoreCtx, changes[i]))
		}
		for _, name := range added {
			_, err := b.setRoutePermit(restoreCtx, name, false)
			restore = errors.Join(restore, err)
		}
		if restore == nil && !maps.Equal(permits.owned, permits.prepared) {
			restore = b.saveRoutePermits(permits.owned)
		}
		if restore != nil {
			return errors.Join(cause, fmt.Errorf("восстановление маршрутов Horizon: %w", restore))
		}
		return cause
	}
	enablePermits := func() error {
		for checkedAdds < len(permits.add) {
			name := permits.add[checkedAdds]
			checkedAdds++
			attempted, err := b.setRoutePermit(ctx, name, true)
			if attempted {
				added = append(added, name)
			} else if err == nil && !permits.owned[name] {
				// A native editor enabled the permit after our initial read.
				delete(permits.final, name)
			}
			if err != nil {
				return err
			}
		}
		return nil
	}
	for i, change := range changes {
		// In the migration to Horizon, remove the default routes before
		// permitting tunnels and creating the corresponding scoped routes.
		if change.scoped && !change.remove {
			if err := enablePermits(); err != nil {
				return rollback(err)
			}
		}
		applied = i + 1
		if err := b.postRoute(ctx, change.scoped, change.route, change.remove); err != nil {
			return rollback(err)
		}
	}
	if err := enablePermits(); err != nil {
		return rollback(err)
	}
	if err := verify(); err != nil {
		return rollback(err)
	}
	if len(permits.remove) != 0 {
		actualScoped, err := b.readRoutes(ctx, true)
		if err != nil {
			return rollback(err)
		}
		for _, name := range permits.remove {
			if slices.ContainsFunc(actualScoped, func(r plane.Route) bool { return strings.EqualFold(name, r.Interface) }) {
				permits.final[name] = true
				continue
			}
			attempted, err := b.setRoutePermit(ctx, name, false)
			if attempted {
				removed = append(removed, name)
			}
			if err != nil {
				return rollback(err)
			}
		}
	}
	if !maps.Equal(permits.prepared, permits.final) {
		if err := b.saveRoutePermits(permits.final); err != nil {
			return rollback(err)
		}
	}
	return nil
}
