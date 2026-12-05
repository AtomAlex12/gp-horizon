package plane

import (
	"slices"
	"strings"
)

// VlessRouteStatus reports the read-back DNS group and rules in PolicyNuxk.
type VlessRouteStatus = WarpRouteStatus

type vlessSyncState struct {
	Observed       VlessRouteStatus `json:"observed"`
	Auto           *bool            `json:"auto,omitempty"`
	PreserveRoutes bool             `json:"preserve_routes,omitempty"`
}

func observeVless(obs Observed) *VlessRouteStatus {
	if obs.WarpPolicy == "" || obs.Groups == nil {
		return nil
	}
	domains, present := obs.Groups[vlessGroup]
	st := &VlessRouteStatus{
		Policy: obs.WarpPolicy, GroupPresent: present,
		Domains: append([]string{}, Normalize(domains)...),
		Routes:  []Route{},
	}
	for _, route := range obs.Routes {
		if route.Group == vlessGroup {
			if !present {
				return nil
			}
			st.Routes = append(st.Routes, route)
		}
	}
	slices.SortFunc(st.Routes, func(a, b Route) int {
		if c := strings.Compare(a.Interface, b.Interface); c != 0 {
			return c
		}
		return strings.Compare(a.Index, b.Index)
	})
	return st
}

func sameVlessObservation(a, b *VlessRouteStatus) bool {
	return a != nil && b != nil && a.Policy == b.Policy && a.GroupPresent == b.GroupPresent &&
		slices.Equal(a.Domains, b.Domains) && slices.Equal(a.Routes, b.Routes)
}

func (s *desiredState) adoptVless(observed *VlessRouteStatus, iface string) {
	sync := s.VlessSync
	before := sync.Observed
	if !slices.Equal(before.Domains, observed.Domains) {
		s.Lists = mergeRouteDomains(slices.Clone(s.Lists), ModeVless, before.Domains, observed.Domains)
	}
	if !slices.EqualFunc(before.Routes, observed.Routes, sameWarpRoute) {
		sync.Auto = nil
		sync.PreserveRoutes = len(observed.Routes) != 1 || !strings.EqualFold(observed.Routes[0].Interface, iface)
		if !sync.PreserveRoutes {
			auto := observed.Routes[0].Auto
			sync.Auto = &auto
		}
	}
	sync.Observed = *observed
}

func (s desiredState) withObservedVless(want []Group, observed *VlessRouteStatus, iface string) []Group {
	sync := s.VlessSync
	if observed == nil || sync == nil || sync.Observed.Policy != observed.Policy {
		return want
	}
	for i := range want {
		if want[i].Name == vlessGroup {
			if sync.Auto != nil {
				want[i].Block = !*sync.Auto
			}
			want[i].preserveRoutes = sync.PreserveRoutes
			return want
		}
	}
	if observed.GroupPresent && (sync.PreserveRoutes || slices.ContainsFunc(s.Lists, func(l List) bool {
		return l.Mode == ModeVless && len(l.Domains) == 0
	})) {
		block := s.OnDown == OnDownBlock
		if sync.Auto != nil {
			block = !*sync.Auto
		}
		want = append(want, Group{
			Name: vlessGroup, Mode: ModeVless, Interface: iface, Block: block,
			Domains:        desiredDomains(s.Desired, ModeVless),
			preserveRoutes: sync.PreserveRoutes,
		})
	}
	return want
}
