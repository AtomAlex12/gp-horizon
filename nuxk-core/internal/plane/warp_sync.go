package plane

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
)

// WarpRouteStatus is the last verified observation of WARP in the Horizon
// policy. Routes shows rule configuration, independent of tunnel health.
type WarpRouteStatus struct {
	Policy       string   `json:"policy"`
	GroupPresent bool     `json:"group_present"`
	Domains      []string `json:"domains"`
	Routes       []Route  `json:"routes"`
}

type desiredState struct {
	Desired
	WarpSync *warpSyncState `json:"warp_sync,omitempty"`
	// NativeWarpSave is independent of route scope and records only verified
	// lifecycle changes. It survives a failed firmware save.
	NativeWarpSave bool            `json:"native_warp_save,omitempty"`
	VlessSave      *vlessSaveState `json:"vless_save,omitempty"`
	VlessSync      *vlessSyncState `json:"vless_sync,omitempty"`
}

func (s desiredState) hasPendingConfigurationSave() bool {
	return s.NativeWarpSave || s.WarpSync != nil && s.WarpSync.SaveRequired ||
		s.VlessSave != nil && s.VlessSave.Policy != ""
}

// A VLESS edit made in Horizon is pending until reconciliation checks its
// scope. Policy is recorded before the first firmware write, so a failed
// save can be retried even when there are no remaining routing changes.
type vlessSaveState struct {
	Policy   string `json:"policy,omitempty"`
	Verified bool   `json:"verified,omitempty"`
}

const vlessGroup = GroupPrefix + string(ModeVless)

const (
	KeeneticHorizonPolicy = "PolicyNuxk"
	KeeneticDefaultPolicy = "default"
)

type warpSyncState struct {
	Intent   warpIntent      `json:"intent"`
	Observed WarpRouteStatus `json:"observed"`
	Pending  bool            `json:"pending,omitempty"`
	// SaveRequired records a scoped write until Keenetic saves running
	// configuration. Pending distinguishes unfinished writes from a
	// verified running configuration that only needs to be saved.
	SaveRequired bool `json:"save_required,omitempty"`
	// Auto overrides the shared fallback setting for the route in PolicyNuxk.
	Auto *bool `json:"auto,omitempty"`
	// Preserve a route to an interface outside the selected WARP transport.
	PreserveRoute bool `json:"preserve_route,omitempty"`
}

type warpIntent struct {
	Interface string   `json:"interface"`
	Domains   []string `json:"domains"`
	Block     bool     `json:"block"`
	Disabled  bool     `json:"disabled"`
}

func desiredDomains(d Desired, mode Mode) []string {
	var domains []string
	for _, l := range d.Lists {
		if l.Mode == mode {
			domains = append(domains, l.Domains...)
		}
	}
	return Normalize(domains)
}

func desiredWarpIntent(d Desired, iface string) warpIntent {
	return warpIntent{
		Interface: iface,
		Domains:   desiredDomains(d, ModeWarp),
		Block:     d.OnDown == OnDownBlock,
		Disabled:  d.WarpRouteEnabled != nil && !*d.WarpRouteEnabled,
	}
}

func (i warpIntent) equal(other warpIntent) bool {
	return i.Interface == other.Interface && i.Block == other.Block &&
		i.Disabled == other.Disabled && slices.Equal(i.Domains, other.Domains)
}

func observeWarp(obs Observed) *WarpRouteStatus {
	if obs.WarpPolicy == "" || obs.Groups == nil || obs.Interfaces == nil {
		return nil
	}
	domains, present := obs.Groups[warpGroup]
	st := &WarpRouteStatus{
		Policy: obs.WarpPolicy, GroupPresent: present,
		Domains: append([]string{}, Normalize(domains)...),
		Routes:  []Route{},
	}
	for _, r := range obs.Routes {
		if r.Group == warpGroup {
			if r.Interface == "" || !present {
				return nil
			}
			st.Routes = append(st.Routes, r)
		}
	}
	slices.SortFunc(st.Routes, func(a, b Route) int {
		return strings.Compare(a.Interface, b.Interface)
	})
	return st
}

func sameWarpRoute(a, b Route) bool {
	return strings.EqualFold(a.Interface, b.Interface) && a.Auto == b.Auto
}

func (s WarpRouteStatus) equal(other *WarpRouteStatus) bool {
	return other != nil && s.Policy == other.Policy && s.GroupPresent == other.GroupPresent &&
		slices.Equal(s.Domains, other.Domains) && slices.EqualFunc(s.Routes, other.Routes, sameWarpRoute)
}

func (s desiredState) drifted(intent warpIntent, observed *WarpRouteStatus) bool {
	sync := s.WarpSync
	return sync != nil && !sync.Pending && sync.Observed.Policy == observed.Policy &&
		sync.Intent.equal(intent) && !sync.Observed.equal(observed)
}

// A firmware failure can replace Horizon's native binding with USQUE.
// Preserve a route deliberately moved by the user or absent from Keenetic.
func (s desiredState) canFallbackWarp(routes []Route, fallback string) bool {
	if s.WarpSync != nil && s.WarpSync.PreserveRoute {
		return false
	}
	var current string
	for _, route := range routes {
		if route.Group != warpGroup {
			continue
		}
		if current != "" || route.Interface == "" {
			return false
		}
		current = route.Interface
	}
	return strings.EqualFold(current, s.WarpNativeIface) ||
		(s.WarpSync != nil && strings.EqualFold(s.WarpSync.Intent.Interface, fallback) && strings.EqualFold(current, fallback))
}

// adoptWarp compares two verified reads. Only losses actually visible in
// Keenetic can remove local assignments, including when a parent previously
// represented a more specific name. A domain held back by a foreign route
// never appeared in that read and is left in its source list.
func (s *desiredState) adoptWarp(intent warpIntent, observed *WarpRouteStatus) {
	sync := s.WarpSync
	previous := sync.Observed
	domainsChanged := !slices.Equal(previous.Domains, observed.Domains)
	routesChanged := !slices.EqualFunc(previous.Routes, observed.Routes, sameWarpRoute)
	if domainsChanged {
		s.Lists = mergeWarpDomains(s.Lists, previous.Domains, observed.Domains)
	}
	if routesChanged {
		switch {
		case len(observed.Routes) == 0:
			enabled := false
			s.WarpRouteEnabled = &enabled
			sync.PreserveRoute = false
		case len(observed.Routes) == 1 && strings.EqualFold(observed.Routes[0].Interface, intent.Interface):
			auto := observed.Routes[0].Auto
			sync.Auto = &auto
			sync.PreserveRoute = false
		default:
			sync.PreserveRoute = true
		}
		if len(observed.Routes) > 0 && intent.Disabled {
			enabled := true
			s.WarpRouteEnabled = &enabled
		}
	}
	sync.Intent = desiredWarpIntent(s.Desired, intent.Interface)
	sync.Observed = *observed
	sync.SaveRequired = false
}

type warpConfigurationSaver interface {
	SaveWarpConfiguration(context.Context) error
}

type nativeWarpConfigurationSaver interface {
	SaveNativeWarpConfiguration(context.Context) error
}

func (m *Manager) saveRouteConfiguration(ctx context.Context, state *desiredState, warpConfirmed, vlessConfirmed bool) error {
	sync := state.WarpSync
	saveWarp := sync != nil && sync.SaveRequired
	vlessPending := state.VlessSave != nil && state.VlessSave.Policy != ""
	// Keenetic saves the whole running configuration. Leave both obligations
	// for reconciliation if either change has written to the router but has
	// not been verified by this operation.
	if vlessPending && !vlessConfirmed || saveWarp && (sync.Pending || !warpConfirmed) {
		return nil
	}
	if !saveWarp && !vlessConfirmed && !state.NativeWarpSave {
		return nil
	}
	var err error
	if saveWarp || vlessConfirmed {
		if saver, ok := m.B.(warpConfigurationSaver); ok {
			err = saver.SaveWarpConfiguration(ctx)
		}
	} else if saver, ok := m.B.(nativeWarpConfigurationSaver); ok {
		err = saver.SaveNativeWarpConfiguration(ctx)
	}
	if err != nil {
		if !saveWarp && !vlessConfirmed {
			return fmt.Errorf("KeeneticOS применил состояние WireGuard, но не сохранил конфигурацию: %w", err)
		}
		return fmt.Errorf("KeeneticOS применил изменения маршрутизации, но не сохранил конфигурацию: %w", err)
	}
	state.NativeWarpSave = false
	if saveWarp {
		sync.SaveRequired = false
	}
	if vlessConfirmed {
		state.VlessSave = nil
	}
	return m.Store.SaveJSON(stateName, *state)
}

const keeneticWarpSource = "keenetic:nuxk-warp"

func mergeWarpDomains(lists []List, before, after []string) []List {
	return mergeRouteDomains(lists, ModeWarp, before, after)
}

func mergeRouteDomains(lists []List, mode Mode, before, after []string) []List {
	added, _ := diff(after, before)
	var modeLists, removedFrom []int
	source := "keenetic:" + GroupPrefix + string(mode)
	routerList := -1
	for i := range lists {
		l := &lists[i]
		if l.Mode != mode {
			continue
		}
		modeLists = append(modeLists, i)
		if l.Source == source {
			routerList = i
		}
		kept := make([]string, 0, len(l.Domains))
		for _, domain := range l.Domains {
			if listCovers(before, domain) && !listCovers(after, domain) {
				continue
			}
			kept = append(kept, domain)
		}
		if len(kept) != len(l.Domains) {
			removedFrom = append(removedFrom, i)
			l.Domains = kept
		}
	}
	added = slices.DeleteFunc(added, func(domain string) bool {
		return slices.ContainsFunc(modeLists, func(i int) bool {
			return slices.Contains(lists[i].Domains, domain)
		})
	})
	if len(added) == 0 {
		return lists
	}
	switch {
	case len(removedFrom) == 1:
		routerList = removedFrom[0]
	case len(modeLists) == 1:
		routerList = modeLists[0]
	case routerList < 0:
		routerList = len(lists)
		lists = append(lists, List{Name: "Keenetic · " + strings.ToUpper(string(mode)), Mode: mode, Source: source})
	}
	lists[routerList].Domains = Normalize(append(lists[routerList].Domains, added...))
	return lists
}

func (s desiredState) withObservedWarp(want []Group, intent warpIntent, observed *WarpRouteStatus) []Group {
	if observed == nil || s.WarpSync == nil {
		return want
	}
	sync := s.WarpSync
	if sync.Observed.Policy != observed.Policy {
		return want
	}
	for i := range want {
		if want[i].Name == warpGroup {
			if sync.Auto != nil {
				want[i].Block = !*sync.Auto
			}
			want[i].preserveRoutes = sync.PreserveRoute
			return want
		}
	}
	// A user can remove an entire membership while leaving the source list,
	// or point this route outside Horizon's current transport. Keep the
	// group available while no route repair is desired.
	if observed.GroupPresent && (sync.PreserveRoute || slices.ContainsFunc(s.Lists, func(l List) bool {
		return l.Mode == ModeWarp
	})) {
		block := intent.Block
		if sync.Auto != nil {
			block = !*sync.Auto
		}
		want = append(want, Group{
			Name: warpGroup, Mode: ModeWarp, Interface: intent.Interface, Block: block,
			routeDisabled: intent.Disabled, preserveRoutes: sync.PreserveRoute,
		})
	}
	return want
}

// SetHorizonRoutePolicy serializes placement changes with reconciliation and
// transport transitions. A route operation must stay in the policy it read.
func (m *Manager) SetHorizonRoutePolicy(ctx context.Context, enabled bool) error {
	setter, ok := m.B.(interface {
		SetHorizonRoutePolicy(context.Context, bool) error
	})
	if !ok {
		return errors.New("политика маршрутов Horizon недоступна")
	}
	m.edit.Lock()
	defer m.edit.Unlock()
	s, err := m.loadDesiredState()
	if err != nil {
		return err
	}
	if err := setter.SetHorizonRoutePolicy(ctx, enabled); err != nil {
		return err
	}
	policy := KeeneticDefaultPolicy
	if enabled {
		policy = KeeneticHorizonPolicy
	}
	// The contents and route options move with the table. Preserve both the
	// native edit baseline and outstanding confirmed-save obligations.
	changed := false
	if s.WarpSync != nil && s.WarpSync.Observed.Policy != policy {
		s.WarpSync.Observed.Policy, changed = policy, true
	}
	if s.VlessSync != nil && s.VlessSync.Observed.Policy != policy {
		s.VlessSync.Observed.Policy, changed = policy, true
	}
	if s.VlessSave != nil && s.VlessSave.Policy != "" && s.VlessSave.Policy != policy {
		s.VlessSave.Policy, changed = policy, true
	}
	if changed {
		if err := m.Store.SaveJSON(stateName, s); err != nil {
			return err
		}
	}
	m.Kick()
	return nil
}
