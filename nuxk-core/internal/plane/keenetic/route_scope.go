package keenetic

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"

	"nuxk.dev/horizon/core/internal/plane"
)

const horizonRoutePolicyID = plane.KeeneticHorizonPolicy

var errRouteScopePending = errors.New("Horizon ещё не подтвердил таблицу маршрутизации")

func (b *Backend) AwaitHorizonRouteScope() {
	b.routeMu.Lock()
	defer b.routeMu.Unlock()
	b.horizonRoutePending = true
}

type routeKey struct {
	group string
	iface string
}

func routeIdentity(r plane.Route) routeKey { return routeKey{r.Group, r.Interface} }

func ownedRouteOptions(routes []plane.Route) (map[routeKey]bool, error) {
	owned := make(map[routeKey]bool)
	for _, r := range routes {
		if !plane.Owned(r.Group) {
			continue
		}
		key := routeIdentity(r)
		if _, exists := owned[key]; exists || r.Interface == "" {
			return nil, fmt.Errorf("неоднозначный маршрут Keenetic для %q", r.Group)
		}
		owned[key] = r.Auto
	}
	return owned, nil
}

func (b *Backend) readRoutes(ctx context.Context, scoped bool) ([]plane.Route, error) {
	if !scoped {
		var dp rciDNSProxy
		err := b.get(ctx, "dns-proxy", &dp)
		return dp.Route, err
	}
	var routes []plane.Route
	if err := b.get(ctx, "ip/policy/"+horizonRoutePolicyID+"/dns-proxy/route", &routes); err != nil {
		return nil, fmt.Errorf("маршруты DNS для политики Horizon недоступны на этом KeeneticOS: %w", err)
	}
	if routes == nil {
		return nil, errors.New("KeeneticOS не вернул список маршрутов политики Horizon")
	}
	return routes, nil
}

func (b *Backend) observeRoutes(ctx context.Context) ([]plane.Route, string, error) {
	b.routeMu.Lock()
	defer b.routeMu.Unlock()
	if b.horizonRoutePending {
		return nil, "", errRouteScopePending
	}
	global, err := b.readRoutes(ctx, false)
	if err != nil || !b.horizonRoutePolicy {
		id := ""
		if b.horizonGlobalRoutes {
			id = plane.KeeneticDefaultPolicy
		}
		return global, id, err
	}
	if slices.ContainsFunc(global, func(r plane.Route) bool { return plane.Owned(r.Group) }) {
		return nil, "", errors.New("глобальные маршруты Horizon изменились на Keenetic при активной политике устройств")
	}
	scoped, err := b.readRoutes(ctx, true)
	return append(global, scoped...), horizonRoutePolicyID, err
}

func (b *Backend) postRoute(ctx context.Context, scoped bool, r plane.Route, remove bool) error {
	body := route(r.Group, r.Interface, remove, !r.Auto)
	if scoped {
		body = map[string]any{"ip": map[string]any{
			"policy": map[string]any{horizonRoutePolicyID: body},
		}}
	}
	return b.post(ctx, body)
}

func (b *Backend) applyRoute(ctx context.Context, r plane.Route, remove bool) error {
	if !plane.Owned(r.Group) {
		return fmt.Errorf("refusing to touch %q: not a nuxk object", r.Group)
	}
	b.routeMu.Lock()
	defer b.routeMu.Unlock()
	if !b.horizonRoutePolicy {
		return b.postRoute(ctx, false, r, remove)
	}
	current, err := b.readRoutes(ctx, true)
	if err != nil {
		return err
	}
	var changes []scopedRouteChange
	next := make([]plane.Route, 0, len(current)+1)
	has := false
	for _, entry := range current {
		if routeIdentity(entry) != routeIdentity(r) {
			next = append(next, entry)
			continue
		}
		if !remove && entry.Auto == r.Auto {
			next = append(next, entry)
			has = true
			continue
		}
		changes = append(changes, scopedRouteChange{route: entry, scoped: true, remove: true})
	}
	if !remove && !has {
		next = append(next, r)
		changes = append(changes, scopedRouteChange{route: r, scoped: true})
	}
	return b.applyRouteChanges(ctx, changes, next, func() error {
		return b.verifyRouteChange(ctx, true, r, remove)
	})
}

func (b *Backend) verifyRouteChange(ctx context.Context, scoped bool, r plane.Route, remove bool) error {
	routes, err := b.readRoutes(ctx, scoped)
	if err != nil {
		return err
	}
	options, err := ownedRouteOptions(routes)
	if err != nil {
		return err
	}
	auto, exists := options[routeIdentity(r)]
	if exists == remove || (exists && auto != r.Auto) {
		return fmt.Errorf("Keenetic не подтвердил операцию с маршрутом Horizon %q", r.Group)
	}
	return nil
}

type scopedRouteChange struct {
	route  plane.Route
	scoped bool
	remove bool
}

func (b *Backend) undoRouteChange(ctx context.Context, change scopedRouteChange) error {
	routes, err := b.readRoutes(ctx, change.scoped)
	if err != nil {
		return err
	}
	options, err := ownedRouteOptions(routes)
	if err != nil {
		return err
	}
	auto, exists := options[routeIdentity(change.route)]
	if exists && auto != change.route.Auto {
		return fmt.Errorf("маршрут %q изменён вне Horizon во время операции", change.route.Group)
	}
	if exists == change.remove {
		return nil
	}
	if err := b.postRoute(ctx, change.scoped, change.route, !change.remove); err != nil {
		return err
	}
	return b.verifyRouteChange(ctx, change.scoped, change.route, !change.remove)
}

// CheckHorizonRoutePolicy checks scoped-route support without changing the
// router. KeeneticOS exposes this read endpoint before a policy is created.
func (b *Backend) CheckHorizonRoutePolicy(ctx context.Context) error {
	_, err := b.readRoutes(ctx, true)
	return err
}

// CheckHorizonPolicyRemoval permits the switch only when removing the native
// policy cannot take routes belonging to another application with it.
func (b *Backend) CheckHorizonPolicyRemoval(ctx context.Context) error {
	b.routeMu.Lock()
	defer b.routeMu.Unlock()
	var policies map[string]struct {
		Description string `json:"description"`
	}
	if err := b.get(ctx, "ip/policy", &policies); err != nil {
		return err
	}
	current, exists := policies[horizonRoutePolicyID]
	if !exists {
		return nil
	}
	if current.Description != "Horizon" && current.Description != "nuxk-nfqws2-scope" {
		return errors.New("KeeneticOS не подтвердил, что политика маршрутизации принадлежит Horizon")
	}
	routes, err := b.readRoutes(ctx, true)
	if err != nil {
		return err
	}
	if slices.ContainsFunc(routes, func(r plane.Route) bool { return !plane.Owned(r.Group) }) {
		return errors.New("В политике Horizon есть сторонний DNS-маршрут. Перенос остановлен, чтобы сохранить маршрут.")
	}
	permits, err := b.readRoutePermits(ctx)
	if err != nil {
		return err
	}
	owned, err := b.loadRoutePermits()
	if err != nil {
		return err
	}
	for name, enabled := range permits {
		if !enabled || owned[name] {
			continue
		}
		managed := slices.ContainsFunc(routes, func(r plane.Route) bool {
			return strings.EqualFold(r.Interface, name) && b.checkRoutePermitOwner(ctx, r, name) == nil
		})
		if !managed {
			return fmt.Errorf("В политике Horizon действует стороннее разрешение интерфейса %q. Перенос остановлен.", name)
		}
	}
	return nil
}

// SaveWarpConfiguration persists a confirmed scoped change. The native
// Keenetic web panel also uses the saved configuration to render DNS routes.
func (b *Backend) SaveWarpConfiguration(ctx context.Context) error {
	b.routeMu.Lock()
	defer b.routeMu.Unlock()
	if !b.horizonRoutePolicy && !b.horizonGlobalRoutes {
		return errors.New("режим маршрутизации Horizon не подтверждён")
	}
	return b.saveConfigurationLocked(ctx)
}

// SaveNativeWarpConfiguration persists a confirmed WireGuard interface change.
// The interface's administrative setting is independent of DNS policy scope.
func (b *Backend) SaveNativeWarpConfiguration(ctx context.Context) error {
	b.routeMu.Lock()
	defer b.routeMu.Unlock()
	return b.saveConfigurationLocked(ctx)
}

func (b *Backend) saveConfigurationLocked(ctx context.Context) error {
	return b.post(ctx, map[string]any{"parse": "system configuration save"})
}

// SetHorizonRoutePolicy moves the managed routes between the default table
// and the existing native policy. The caller controls native membership and
// ensures that PolicyNuxk is already present before enabling the scope.
func (b *Backend) SetHorizonRoutePolicy(ctx context.Context, enabled bool) error {
	b.routeMu.Lock()
	defer b.routeMu.Unlock()
	if !enabled {
		var policies map[string]any
		if err := b.get(ctx, "ip/policy", &policies); err != nil {
			return err
		}
		if _, exists := policies[horizonRoutePolicyID]; !exists {
			b.horizonRoutePolicy, b.horizonGlobalRoutes = false, true
			b.horizonRoutePending = false
			return nil
		}
	}
	source, err := b.readRoutes(ctx, !enabled)
	if err != nil {
		return err
	}
	destination, err := b.readRoutes(ctx, enabled)
	if err != nil {
		return err
	}
	sourceOwned, err := ownedRouteOptions(source)
	if err != nil {
		return err
	}
	want, err := ownedRouteOptions(destination)
	if err != nil {
		return err
	}
	for key, auto := range sourceOwned {
		if existing, exists := want[key]; exists && auto != existing {
			return fmt.Errorf("маршрут Horizon %q имеет разные настройки в двух политиках", key.group)
		}
	}

	var changes []scopedRouteChange
	add := make([]plane.Route, 0, len(sourceOwned))
	for _, r := range source {
		if !plane.Owned(r.Group) {
			continue
		}
		key := routeIdentity(r)
		if _, exists := want[key]; !exists {
			add = append(add, r)
			want[key] = r.Auto
		}
		changes = append(changes, scopedRouteChange{route: r, scoped: !enabled, remove: true})
	}
	for _, r := range add {
		changes = append(changes, scopedRouteChange{route: r, scoped: enabled})
	}
	var finalScoped []plane.Route
	if enabled {
		finalScoped = slices.Concat(destination, add)
	} else {
		finalScoped = slices.DeleteFunc(slices.Clone(source), func(r plane.Route) bool { return plane.Owned(r.Group) })
	}
	if err := b.applyRouteChanges(ctx, changes, finalScoped, func() error {
		return b.verifyRouteMove(ctx, enabled, want)
	}); err != nil {
		return err
	}
	b.horizonRoutePolicy = enabled
	b.horizonGlobalRoutes = !enabled
	b.horizonRoutePending = false
	return nil
}

func (b *Backend) verifyRouteMove(ctx context.Context, scoped bool, want map[routeKey]bool) error {
	oldRoutes, err := b.readRoutes(ctx, !scoped)
	if err != nil {
		return err
	}
	if slices.ContainsFunc(oldRoutes, func(r plane.Route) bool { return plane.Owned(r.Group) }) {
		return errors.New("Keenetic оставил маршруты Horizon в прежней политике")
	}
	routes, err := b.readRoutes(ctx, scoped)
	if err != nil {
		return err
	}
	actual, err := ownedRouteOptions(routes)
	if err != nil {
		return err
	}
	if !maps.Equal(actual, want) {
		return errors.New("Keenetic не подтвердил перенос маршрутов Horizon")
	}
	return nil
}
