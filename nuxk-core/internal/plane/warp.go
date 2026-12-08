package plane

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
)

const (
	WarpUSQUE = "usque"
	WarpAWG   = "amneziawg"
	AWGDevice = "awg0"
	warpGroup = "nuxk-warp"
)

type WarpRouting interface {
	Check(context.Context) error
	Set(context.Context, []string, bool) error
}

func withAWG(want []Group, iface string) []Group {
	want = slices.Clone(want)
	for i := range want {
		if want[i].Mode == ModeWarp {
			want[i].Interface = iface
		}
	}
	return want
}

func warpNames(groups []Group, conflicts []Conflict) []string {
	blocked := map[string]bool{}
	for _, conflict := range conflicts {
		if conflict.Group == warpGroup {
			blocked[conflict.Domain] = true
		}
	}
	var names []string
	for _, group := range groups {
		if group.Mode == ModeWarp && !group.routeDisabled {
			for _, name := range group.Domains {
				if !blocked[name] {
					names = append(names, name)
				}
			}
		}
	}
	return names
}

func (m *Manager) CheckNativeWarpOwnership(ctx context.Context) error {
	if !m.Cfg.Apply || m.Cfg.WarpNativeIface == "" {
		return errors.New("штатный интерфейс WARP не выделен для Horizon")
	}
	observed, err := m.B.Observe(ctx)
	if err != nil {
		return err
	}
	return m.checkNativeWarpOwnership(observed)
}

func (m *Manager) checkNativeWarpOwnership(observed Observed) error {
	iface := m.Cfg.WarpNativeIface
	if strings.EqualFold(iface, m.Cfg.Ifaces[ModeVless]) || strings.EqualFold(iface, m.Cfg.Ifaces[ModeWarp]) {
		return errors.New("для WARP нужен отдельный интерфейс WireGuard")
	}
	for _, route := range observed.Routes {
		if strings.EqualFold(route.Interface, iface) && route.Group != warpGroup {
			return errors.New("выбранный интерфейс WireGuard используется другим списком Keenetic")
		}
	}
	return nil
}

type WarpTransition func(prepare, bind, restore func(context.Context) error, commit func() error) error

// RunNativeWarpAction keeps standalone lifecycle changes and their save in the
// same critical section as route reconciliation and profile transitions.
func (m *Manager) RunNativeWarpAction(ctx context.Context, action func(context.Context) (bool, error)) error {
	m.edit.Lock()
	defer m.edit.Unlock()
	s, err := m.loadDesiredState()
	if err != nil {
		return err
	}
	save, err := action(ctx)
	if err != nil || !save {
		return err
	}
	s.NativeWarpSave = true
	if err := m.Store.SaveJSON(stateName, s); err != nil {
		return err
	}
	m.Kick()
	return m.saveRouteConfiguration(ctx, &s, false, false)
}

// SwitchWarp serializes a transport transition with edits to plane.json and
// with automatic reconciliation. Only the nuxk-warp route changes here.
func (m *Manager) SwitchWarp(ctx context.Context, target, oldDevice string, transition WarpTransition) error {
	return m.switchWarp(ctx, target, oldDevice, "", false, false, transition)
}

// ReplaceWarpProfile also rebinds the route when the same transport is restarted.
func (m *Manager) ReplaceWarpProfile(ctx context.Context, target, oldDevice string, transition WarpTransition) error {
	return m.switchWarp(ctx, target, oldDevice, "", true, false, transition)
}

// ReplaceNativeWarpProfile saves the profile association in the same commit
// as the routing intent. Provisioning permits the transition to create the
// interface before binding its route.
func (m *Manager) ReplaceNativeWarpProfile(ctx context.Context, oldDevice, profileID string, provision bool, transition WarpTransition) error {
	if m.Cfg.WarpNativeIface == "" || m.AWG != nil {
		return errors.New("штатный интерфейс WARP не выделен для Horizon")
	}
	if profileID == "" {
		return errors.New("не задан профиль штатного WireGuard")
	}
	return m.switchWarp(ctx, WarpAWG, oldDevice, profileID, true, provision, transition)
}

func (m *Manager) switchWarp(ctx context.Context, target, oldDevice, nativeProfileID string, replace, provision bool, transition WarpTransition) error {
	m.edit.Lock()
	defer m.edit.Unlock()
	if !m.Cfg.Apply || (m.AWG == nil && m.Cfg.WarpNativeIface == "") || m.Cfg.Ifaces[ModeWarp] == "" {
		return errors.New("переключение WARP требует активной маршрутизации Keenetic и настроенного интерфейса")
	}
	if target != WarpAWG && target != WarpUSQUE {
		return errors.New("неизвестный транспорт WARP")
	}
	s, err := m.loadDesiredState()
	if err != nil {
		return err
	}
	previous := s.WarpTransport
	if previous == "" {
		previous = WarpUSQUE
	}
	if previous == target && !replace {
		return nil
	}
	if target == WarpAWG && s.OnDown == OnDownBlock {
		return ErrAWGBlockUnsupported
	}
	if previous == WarpAWG && s.WarpNativeIface != m.Cfg.WarpNativeIface {
		return errors.New("восстановите прежний интерфейс WARP перед переключением")
	}
	obs, err := m.B.Observe(ctx)
	if err != nil {
		return err
	}
	oldIface := m.warpInterface(previous)
	oldIntent := desiredWarpIntent(s.Desired, oldIface)
	oldObserved := observeWarp(obs)
	scoped := obs.WarpPolicy != "" || s.WarpSync != nil
	recreate := provision && previous == WarpAWG && obs.Interfaces != nil && !obs.Interfaces[oldIface] &&
		!slices.ContainsFunc(obs.Routes, func(r Route) bool { return r.Group == warpGroup })
	if scoped && (oldObserved == nil || (!obs.Interfaces[oldIface] && !recreate)) {
		return errors.New("KeeneticOS не подтвердил текущий маршрут WARP в политике Horizon")
	}
	if scoped && !recreate && s.drifted(oldIntent, oldObserved) {
		fresh, err := m.B.Observe(ctx)
		if err != nil {
			return err
		}
		verified := observeWarp(fresh)
		if !oldObserved.equal(verified) || !fresh.Interfaces[oldIface] {
			return errors.New("маршрут WARP изменился во время чтения KeeneticOS")
		}
		obs, oldObserved = fresh, verified
		s.adoptWarp(oldIntent, oldObserved)
		if err := m.Store.SaveJSON(stateName, s); err != nil {
			return err
		}
		oldIntent = s.WarpSync.Intent
	}
	if scoped && s.WarpSync != nil && s.WarpSync.PreserveRoute {
		return errors.New("для переключения транспорта сначала привяжите маршрут WARP к Horizon или отключите его")
	}
	want := Build(s.Desired, m.Cfg.Ifaces)
	previousWant := s.withObservedWarp(withAWG(slices.Clone(want), oldIface), oldIntent, oldObserved)
	if previous == target {
		want = previousWant
	}
	if recreate {
		// Deletion also removed the old route. A failed import must restore
		// the observed DNS group without routing it to a nonexistent tunnel.
		previousWant = nil
		if domains, found := obs.Groups[warpGroup]; found {
			previousWant = []Group{{Name: warpGroup, Mode: ModeWarp, Interface: oldIface,
				Domains: slices.Clone(domains), routeDisabled: true}}
		}
	}
	if m.Cfg.WarpNativeIface != "" {
		if err := m.checkNativeWarpOwnership(obs); err != nil {
			return err
		}
	}
	_, conflicts := Plan(want, obs, false)
	names := warpNames(want, conflicts)
	block := s.OnDown == OnDownBlock
	var latestWarp *WarpRouteStatus
	set := func(ctx context.Context, transport string, groups []Group, requireIface bool) error {
		if transport == WarpAWG && m.AWG != nil {
			if err := m.AWG.Set(ctx, names, block); err != nil {
				return err
			}
		}
		final, err := m.setFirmwareWarp(ctx, transport, groups)
		if err != nil {
			return err
		}
		latestWarp = observeWarp(final)
		if scoped && (latestWarp == nil || latestWarp.Policy != oldObserved.Policy || (requireIface && !final.Interfaces[m.warpInterface(transport)])) {
			return errors.New("KeeneticOS не подтвердил маршрут после переключения транспорта WARP")
		}
		if transport == WarpUSQUE && m.AWG != nil {
			return m.AWG.Set(ctx, nil, false)
		}
		return nil
	}
	prepare := func(ctx context.Context) error {
		if check, ok := m.B.(interface{ CheckPost(context.Context) error }); ok {
			if err := check.CheckPost(ctx); err != nil {
				return err
			}
		}
		if target == WarpAWG {
			if m.AWG != nil {
				if err := m.AWG.Check(ctx); err != nil {
					return err
				}
			} else if !(provision && (previous == WarpUSQUE || recreate)) && obs.Interfaces != nil && !obs.Interfaces[m.Cfg.WarpNativeIface] {
				return errors.New("интерфейс WireGuard не найден в KeeneticOS")
			}
			if previous != target {
				legacy := m.Cfg.Ifaces[ModeWarp]
				if !strings.EqualFold(oldDevice, legacy) || strings.EqualFold(m.Cfg.Ifaces[ModeVless], legacy) {
					return errors.New("не удалось подтвердить принадлежность интерфейса действующему WARP")
				}
				for _, r := range obs.Routes {
					if r.Interface == legacy && r.Group != warpGroup {
						return errors.New("интерфейс USQUE используется другим списком Keenetic")
					}
				}
			}
		}
		// Verify write access by applying the exact current route first.
		// A write-only 403 leaves the running engine and route in place.
		for _, r := range obs.Routes {
			if r.Group == warpGroup {
				if err := m.B.Apply(ctx, Op{Kind: OpAddRoute, Group: warpGroup, Interface: r.Interface, Block: !r.Auto}); err != nil {
					return err
				}
			}
		}
		if scoped {
			if s.WarpSync == nil {
				s.WarpSync = &warpSyncState{}
			}
			s.WarpSync.Pending = true
			if err := m.Store.SaveJSON(stateName, s); err != nil {
				return err
			}
		}
		return nil
	}
	err = transition(prepare, func(ctx context.Context) error {
		if provision {
			actual, err := m.B.Observe(ctx)
			if err != nil {
				return err
			}
			if !actual.Interfaces[m.Cfg.WarpNativeIface] {
				return errors.New("созданный интерфейс WireGuard не найден в KeeneticOS")
			}
			if err := m.checkNativeWarpOwnership(actual); err != nil {
				return err
			}
		}
		return set(ctx, target, want, true)
	}, func(ctx context.Context) error {
		return set(ctx, previous, previousWant, !recreate)
	}, func() error {
		if previous != target || nativeProfileID != "" {
			s.WarpTransport = target
			s.WarpNativeIface = ""
			if target == WarpAWG {
				s.WarpNativeIface = m.Cfg.WarpNativeIface
			}
		}
		if nativeProfileID != "" {
			s.WarpNativeProfile = &NativeWarpProfile{Interface: m.Cfg.WarpNativeIface, ID: nativeProfileID}
		}
		interfaceChanged := previous != target || nativeProfileID != ""
		if scoped {
			if latestWarp == nil {
				return errors.New("KeeneticOS не подтвердил состояние маршрута WARP")
			}
			if previous != target {
				s.WarpSync.Auto = nil
			}
			// A transport switch or profile import also changes the router's
			// interface configuration, even without any WARP DNS route.
			if _, saver := m.B.(warpConfigurationSaver); saver && (interfaceChanged || !oldObserved.equal(latestWarp)) {
				s.WarpSync.SaveRequired = true
			}
			s.WarpSync.Pending = false
			s.WarpSync.Intent = desiredWarpIntent(s.Desired, m.warpInterface(target))
			s.WarpSync.Observed = *latestWarp
		} else if _, saver := m.B.(nativeWarpConfigurationSaver); saver && interfaceChanged && m.Cfg.WarpNativeIface != "" {
			s.NativeWarpSave = true
		}
		if err := m.Store.SaveJSON(stateName, s); err != nil {
			return err
		}
		return nil
	})
	if err != nil {
		return err
	}
	if err := m.saveRouteConfiguration(ctx, &s, true, false); err != nil {
		// The engine and routing intent are committed. The reconciler can
		// retry a failed router save without replaying the transport switch.
		m.mu.Lock()
		m.st.LastError = err.Error()
		m.mu.Unlock()
	}
	m.Kick()
	return nil
}

func (m *Manager) warpInterface(transport string) string {
	if transport == WarpAWG {
		return firstNonEmpty(m.Cfg.WarpNativeIface, AWGDevice)
	}
	return m.Cfg.Ifaces[ModeWarp]
}

func (m *Manager) setFirmwareWarp(ctx context.Context, transport string, want []Group) (Observed, error) {
	obs, err := m.B.Observe(ctx)
	if err != nil {
		return obs, err
	}
	if transport == WarpAWG {
		want = withAWG(want, m.warpInterface(transport))
	}
	ops, _ := Plan(want, obs, false)
	for _, op := range ops {
		if op.Group != warpGroup || (op.Kind == OpAddRoute && op.Interface == AWGDevice) {
			continue
		}
		if err := m.applyWarpOp(ctx, op); err != nil {
			return obs, err
		}
	}
	final, err := m.B.Observe(ctx)
	if err != nil {
		return final, err
	}
	if transport == WarpAWG && m.Cfg.WarpNativeIface == "" {
		for _, route := range final.Routes {
			if route.Group == warpGroup {
				return final, fmt.Errorf("старый маршрут WARP на %s остался в RCI", route.Interface)
			}
		}
	}
	if m.Cfg.WarpNativeIface != "" {
		ops, _ := Plan(want, final, false)
		for _, op := range ops {
			if op.Group == warpGroup {
				return final, errors.New("KeeneticOS не подтвердил привязку списка WARP")
			}
		}
	}
	return final, nil
}

// applyWarpOp handles firmware that replaces the previous DNS route as a side
// effect of adding its replacement. An authorization error still fails.
func (m *Manager) applyWarpOp(ctx context.Context, op Op) error {
	err := m.B.Apply(ctx, op)
	if err == nil || op.Group != warpGroup || op.Kind != OpDelRoute ||
		!strings.Contains(err.Error(), "unable to find the DNS route rule with index") {
		return err
	}
	obs, readErr := m.B.Observe(ctx)
	if readErr != nil {
		return errors.Join(err, readErr)
	}
	for _, r := range obs.Routes {
		if r.Group == op.Group && strings.EqualFold(r.Interface, op.Interface) {
			return err
		}
	}
	return nil
}

// AdoptNativeWarp records a native route already selected in KeeneticOS. The
// caller supplies the connectivity and cleanup checks for the old transport.
func (m *Manager) AdoptNativeWarp(ctx context.Context, verify, cleanup func(context.Context) error) error {
	m.edit.Lock()
	defer m.edit.Unlock()
	iface := m.Cfg.WarpNativeIface
	if !m.Cfg.Apply || iface == "" || strings.EqualFold(iface, m.Cfg.Ifaces[ModeWarp]) ||
		strings.EqualFold(iface, m.Cfg.Ifaces[ModeVless]) {
		return errors.New("для перехода на штатный WARP нужен отдельный интерфейс WireGuard")
	}
	s, err := m.loadDesiredState()
	if err != nil {
		return err
	}
	if s.WarpTransport != WarpAWG || s.WarpNativeIface != "" {
		return errors.New("сохранённый транспорт WARP изменился")
	}
	if err := m.checkNativeWarpRoute(ctx, s.Desired); err != nil {
		return err
	}
	if err := verify(ctx); err != nil {
		return err
	}
	if err := cleanup(ctx); err != nil {
		return err
	}
	if err := m.checkNativeWarpRoute(ctx, s.Desired); err != nil {
		return err
	}
	s.WarpNativeIface = iface
	if err := m.Store.SaveJSON(stateName, s); err != nil {
		return err
	}
	m.Kick()
	return nil
}

func (m *Manager) checkNativeWarpRoute(ctx context.Context, d Desired) error {
	iface := m.Cfg.WarpNativeIface
	obs, err := m.B.Observe(ctx)
	if err != nil {
		return err
	}
	routes := 0
	for _, r := range obs.Routes {
		if r.Group == warpGroup {
			if r.Interface != iface || r.Auto != (d.OnDown != OnDownBlock) {
				return errors.New("маршрут nuxk-warp в KeeneticOS не совпадает с настройками Horizon")
			}
			routes++
		} else if strings.EqualFold(r.Interface, iface) {
			return errors.New("выбранный интерфейс WireGuard используется другим списком Keenetic")
		}
	}
	if routes != 1 || len(obs.Groups[warpGroup]) == 0 {
		return errors.New("в KeeneticOS нужен один активный маршрут для списка nuxk-warp")
	}
	ops, _ := Plan(withAWG(Build(d, m.Cfg.Ifaces), iface), obs, false)
	for _, op := range ops {
		// The regular reconcile can add missing domains after the interface is
		// adopted. Refuse to overwrite a hand-edited route or remove domains.
		if op.Group == warpGroup && op.Kind != OpAddDomains {
			return errors.New("содержимое списка nuxk-warp в KeeneticOS не совпадает с настройками Horizon")
		}
	}
	return nil
}
