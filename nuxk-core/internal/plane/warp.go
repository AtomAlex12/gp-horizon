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
		if group.Mode == ModeWarp {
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
	m.run.Lock()
	defer m.run.Unlock()
	if !m.Cfg.Apply || (m.AWG == nil && m.Cfg.WarpNativeIface == "") || m.Cfg.Ifaces[ModeWarp] == "" {
		return errors.New("переключение WARP требует активной маршрутизации Keenetic и настроенного интерфейса")
	}
	if target != WarpAWG && target != WarpUSQUE {
		return errors.New("неизвестный транспорт WARP")
	}
	d, err := m.Desired()
	if err != nil {
		return err
	}
	previous := d.WarpTransport
	if previous == "" {
		previous = WarpUSQUE
	}
	if previous == target && !replace {
		return nil
	}
	if target == WarpAWG && d.OnDown == OnDownBlock {
		return ErrAWGBlockUnsupported
	}
	if previous == WarpAWG && d.WarpNativeIface != m.Cfg.WarpNativeIface {
		return errors.New("восстановите прежний интерфейс WARP перед переключением")
	}
	want := Build(d, m.Cfg.Ifaces)
	obs, err := m.B.Observe(ctx)
	if err != nil {
		return err
	}
	if m.Cfg.WarpNativeIface != "" {
		if err := m.checkNativeWarpOwnership(obs); err != nil {
			return err
		}
	}
	_, conflicts := Plan(want, obs, false)
	names := warpNames(want, conflicts)
	block := d.OnDown == OnDownBlock
	set := func(ctx context.Context, transport string) error {
		if transport == WarpAWG && m.AWG != nil {
			if err := m.AWG.Set(ctx, names, block); err != nil {
				return err
			}
		}
		if err := m.setFirmwareWarp(ctx, transport, want); err != nil {
			return err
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
			} else if !(provision && previous == WarpUSQUE) && obs.Interfaces != nil && !obs.Interfaces[m.Cfg.WarpNativeIface] {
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
		return nil
	}
	return transition(prepare, func(ctx context.Context) error {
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
		return set(ctx, target)
	}, func(ctx context.Context) error {
		return set(ctx, previous)
	}, func() error {
		if previous == target && nativeProfileID == "" {
			m.Kick()
			return nil
		}
		d.WarpTransport = target
		d.WarpNativeIface = ""
		if target == WarpAWG {
			d.WarpNativeIface = m.Cfg.WarpNativeIface
		}
		if nativeProfileID != "" {
			d.WarpNativeProfile = &NativeWarpProfile{Interface: m.Cfg.WarpNativeIface, ID: nativeProfileID}
		}
		if err := m.Store.SaveJSON(stateName, d); err != nil {
			return err
		}
		m.Kick()
		return nil
	})
}

func (m *Manager) setFirmwareWarp(ctx context.Context, transport string, want []Group) error {
	obs, err := m.B.Observe(ctx)
	if err != nil {
		return err
	}
	if transport == WarpAWG {
		iface := m.Cfg.WarpNativeIface
		if iface == "" {
			iface = AWGDevice
		}
		want = withAWG(want, iface)
	}
	ops, _ := Plan(want, obs, false)
	for _, op := range ops {
		if op.Group != warpGroup || (op.Kind == OpAddRoute && op.Interface == AWGDevice) {
			continue
		}
		if err := m.applyWarpOp(ctx, op); err != nil {
			return err
		}
	}
	final, err := m.B.Observe(ctx)
	if err != nil {
		return err
	}
	if transport == WarpAWG && m.Cfg.WarpNativeIface == "" {
		for _, route := range final.Routes {
			if route.Group == warpGroup {
				return fmt.Errorf("старый маршрут WARP на %s остался в RCI", route.Interface)
			}
		}
	}
	if m.Cfg.WarpNativeIface != "" {
		ops, _ := Plan(want, final, false)
		for _, op := range ops {
			if op.Group == warpGroup {
				return errors.New("KeeneticOS не подтвердил привязку списка WARP")
			}
		}
	}
	return nil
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
	m.run.Lock()
	defer m.run.Unlock()
	iface := m.Cfg.WarpNativeIface
	if !m.Cfg.Apply || iface == "" || strings.EqualFold(iface, m.Cfg.Ifaces[ModeWarp]) ||
		strings.EqualFold(iface, m.Cfg.Ifaces[ModeVless]) {
		return errors.New("для перехода на штатный WARP нужен отдельный интерфейс WireGuard")
	}
	d, err := m.Desired()
	if err != nil {
		return err
	}
	if d.WarpTransport != WarpAWG || d.WarpNativeIface != "" {
		return errors.New("сохранённый транспорт WARP изменился")
	}
	if err := m.checkNativeWarpRoute(ctx, d); err != nil {
		return err
	}
	if err := verify(ctx); err != nil {
		return err
	}
	if err := cleanup(ctx); err != nil {
		return err
	}
	if err := m.checkNativeWarpRoute(ctx, d); err != nil {
		return err
	}
	d.WarpNativeIface = iface
	if err := m.Store.SaveJSON(stateName, d); err != nil {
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
