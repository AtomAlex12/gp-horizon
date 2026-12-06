package plane

import (
	"context"
	"errors"
	"slices"
	"testing"
)

type warpSyncBackend struct {
	warpTestBackend
	writes      []Op
	failOp      OpKind
	onRead      func() (Observed, error)
	saves       []WarpRouteStatus
	vlessAtSave [][]string
	failSave    bool
}

func (b *warpSyncBackend) SaveNativeWarpConfiguration(context.Context) error {
	b.saves = append(b.saves, WarpRouteStatus{})
	if b.failSave {
		return errors.New("router save failed")
	}
	return nil
}

func (b *warpSyncBackend) SaveWarpConfiguration(context.Context) error {
	snapshot := observeWarp(b.obs)
	if snapshot == nil {
		b.saves = append(b.saves, WarpRouteStatus{})
		return errors.New("unscoped router save")
	}
	b.saves = append(b.saves, *snapshot)
	b.vlessAtSave = append(b.vlessAtSave, slices.Clone(b.obs.Groups["nuxk-vless"]))
	if b.failSave {
		return errors.New("router save failed")
	}
	return nil
}

func (b *warpSyncBackend) Observe(ctx context.Context) (Observed, error) {
	if b.onRead != nil {
		return b.onRead()
	}
	return b.warpTestBackend.Observe(ctx)
}

func (b *warpSyncBackend) Apply(ctx context.Context, op Op) error {
	if op.Kind != OpEnsureV6Deny {
		b.writes = append(b.writes, op)
	}
	if op.Kind == b.failOp {
		return errors.New("router write failed")
	}
	if op.Group == "nuxk-vless" && (op.Kind == OpAddRoute || op.Kind == OpDelRoute) {
		b.obs.Routes = slices.DeleteFunc(b.obs.Routes, func(r Route) bool {
			return r.Group == op.Group && r.Interface == op.Interface
		})
		if op.Kind == OpAddRoute {
			b.obs.Routes = append(b.obs.Routes, Route{Group: op.Group, Interface: op.Interface, Auto: !op.Block})
		}
		return nil
	}
	if (op.Group == warpGroup || op.Group == "nuxk-vless") && b.writeErr == nil {
		switch op.Kind {
		case OpCreateGroup, OpAddDomains:
			b.obs.Groups[op.Group] = Normalize(append(b.obs.Groups[op.Group], op.Domains...))
			return nil
		case OpDelDomains:
			b.obs.Groups[op.Group] = slices.DeleteFunc(b.obs.Groups[op.Group], func(name string) bool { return slices.Contains(op.Domains, name) })
			return nil
		case OpDeleteGroup:
			delete(b.obs.Groups, op.Group)
			return nil
		}
	}
	return b.warpTestBackend.Apply(ctx, op)
}

func warpSyncFixture(t *testing.T) (*Manager, *warpSyncBackend, *jsonStore) {
	t.Helper()
	store := &jsonStore{}
	b := &warpSyncBackend{warpTestBackend: warpTestBackend{obs: Observed{
		WarpPolicy: "PolicyNuxk",
		Groups: map[string][]string{
			warpGroup:    {"before.example"},
			"nuxk-vless": {"vless.example"},
		},
		Interfaces: map[string]bool{"OpkgTun0": true, "OpkgTun1": true, "Wireguard0": true},
		Routes: []Route{
			{Group: warpGroup, Interface: "OpkgTun0", Auto: true},
			{Group: "nuxk-vless", Interface: "OpkgTun1", Auto: true},
		},
	}}}
	m := NewManager(b, store, Config{Apply: true, WarpNativeIface: "Wireguard0", Ifaces: map[Mode]string{
		ModeWarp: "OpkgTun0", ModeVless: "OpkgTun1",
	}})
	if err := m.SetDesired(Desired{Lists: []List{
		{Name: "WARP", Mode: ModeWarp, Domains: []string{"before.example"}},
		{Name: "VLESS", Mode: ModeVless, Domains: []string{"vless.example"}},
	}}); err != nil {
		t.Fatal(err)
	}
	return m, b, store
}

func TestWarpReconcileKeepsNativeRouteChanges(t *testing.T) {
	ctx := context.Background()
	m, b, store := warpSyncFixture(t)
	m.Reconcile(ctx)
	b.obs.Routes[0].Auto = false
	m = NewManager(b, store, m.Cfg)
	m.Reconcile(ctx)
	st := m.Status()
	if st.WarpRoute == nil || len(st.WarpRoute.Routes) != 1 || st.WarpRoute.Routes[0].Auto || st.OnDown != OnDownDirect ||
		!b.obs.Routes[1].Auto || len(b.writes) != 0 {
		t.Fatalf("native auto setting was not scoped to WARP: %+v, router=%+v, writes=%+v", st, b.obs.Routes, b.writes)
	}
	b.obs.Routes[0].Interface = "Unmanaged"
	b.obs.Interfaces["Unmanaged"] = true
	m.Reconcile(ctx)
	m.Reconcile(ctx)
	d, err := m.Desired()
	if err != nil || m.Status().WarpRoute.Routes[0].Interface != "Unmanaged" || d.WarpTransport != "" || len(b.writes) != 0 {
		t.Fatalf("native target changed transport or got overwritten: %+v, routes=%+v, writes=%+v, err=%v",
			d, m.Status().WarpRoute, b.writes, err)
	}
	b.obs.Routes = b.obs.Routes[1:]
	m.Reconcile(ctx)
	d, err = m.Desired()
	if err != nil || d.WarpRouteEnabled == nil || *d.WarpRouteEnabled ||
		len(m.Status().WarpRoute.Routes) != 0 || !slices.Equal(d.Lists[0].Domains, []string{"before.example"}) {
		t.Fatalf("native route removal and membership do not match: %+v, status=%+v, err=%v", d, m.Status(), err)
	}
	// A regular list save does not restore a native removal. An explicit
	// write of the enable setting rebinds to the configured transport.
	d.WarpRouteEnabled = nil
	if err := m.SetDesired(d); err != nil {
		t.Fatal(err)
	}
	m.Reconcile(ctx)
	if len(b.writes) != 0 {
		t.Fatalf("ordinary edit overrode native route removal: %+v", b.writes)
	}
	enabled := true
	d.WarpRouteEnabled = &enabled
	if err := m.SetDesired(d); err != nil {
		t.Fatal(err)
	}
	m.Reconcile(ctx)
	route := m.Status().WarpRoute
	if route == nil || len(route.Routes) != 1 || route.Routes[0].Interface != "OpkgTun0" || !route.Routes[0].Auto {
		t.Fatalf("explicit route enable was not applied: status=%+v, writes=%+v", m.Status(), b.writes)
	}
}

func TestWarpReconcileSavesOneVerifiedScopedChangeAndRetriesWithoutReapplying(t *testing.T) {
	ctx := context.Background()
	m, b, store := warpSyncFixture(t)
	m.Reconcile(ctx)
	d, err := m.Desired()
	if err != nil {
		t.Fatal(err)
	}
	d.Lists[0].Domains = []string{"horizon.example"}
	if err := m.SetDesired(d); err != nil {
		t.Fatal(err)
	}
	b.failSave = true
	m.Reconcile(ctx)
	if len(b.saves) != 1 || !slices.Equal(b.saves[0].Domains, []string{"horizon.example"}) || m.Status().LastError == "" {
		t.Fatalf("configuration save did not follow verified operations: status=%+v, saves=%+v", m.Status(), b.saves)
	}
	writes := len(b.writes)
	b.failSave = false
	m = NewManager(b, store, m.Cfg)
	m.Reconcile(ctx)
	m.Reconcile(ctx)
	if len(b.saves) != 2 || len(b.writes) != writes || m.Status().LastError != "" {
		t.Fatalf("retry rewrote routes or repeated a successful save: status=%+v, saves=%d, writes=%+v", m.Status(), len(b.saves), b.writes)
	}
	b.obs.Groups[warpGroup] = []string{"native.example"}
	m.Reconcile(ctx)
	d, err = m.Desired()
	if err != nil || len(b.saves) != 2 || !slices.Equal(d.Lists[0].Domains, []string{"native.example"}) {
		t.Fatalf("native edit caused a flash save or was lost: lists=%+v, saves=%d, err=%v", d.Lists, len(b.saves), err)
	}
}

func TestWarpReconcileDoesNotSaveNativeEditAfterPendingRouterCommit(t *testing.T) {
	ctx := context.Background()
	m, b, store := warpSyncFixture(t)
	m.Reconcile(ctx)
	d, err := m.Desired()
	if err != nil {
		t.Fatal(err)
	}
	d.Lists[0].Domains = []string{"horizon.example"}
	if err := m.SetDesired(d); err != nil {
		t.Fatal(err)
	}
	b.failSave = true
	m.Reconcile(ctx)
	b.failSave = false
	b.obs.Groups[warpGroup] = []string{"native.example"}
	m = NewManager(b, store, m.Cfg)
	m.Reconcile(ctx)
	d, err = m.Desired()
	if err != nil || len(b.saves) != 1 || !slices.Equal(d.Lists[0].Domains, []string{"native.example"}) {
		t.Fatalf("native edit was reverted or saved again: lists=%+v, saves=%d, err=%v", d.Lists, len(b.saves), err)
	}
}
func TestWarpReconcileSharedOnDownCanOverrideManualWarpAuto(t *testing.T) {
	ctx := context.Background()
	m, b, _ := warpSyncFixture(t)
	m.Reconcile(ctx)
	b.obs.Routes[0].Auto = false
	m.Reconcile(ctx)
	d, err := m.Desired()
	if err != nil {
		t.Fatal(err)
	}
	for _, mode := range []OnDown{OnDownBlock, OnDownDirect} {
		d.OnDown = mode
		if err := m.SetDesired(d); err != nil {
			t.Fatal(err)
		}
		m.Reconcile(ctx)
		if !slices.ContainsFunc(b.obs.Routes, func(r Route) bool { return r.Group == warpGroup && r.Auto == (mode == OnDownDirect) }) ||
			!slices.ContainsFunc(b.obs.Routes, func(r Route) bool { return r.Group == "nuxk-vless" && r.Auto == (mode == OnDownDirect) }) {
			t.Fatalf("explicit Horizon fallback was not applied: mode=%s, routes=%+v", mode, b.obs.Routes)
		}
	}
}

func TestWarpReconcileDoesNotSaveUnscopedWARP(t *testing.T) {
	ctx := context.Background()
	m, b, _ := warpSyncFixture(t)
	b.obs.WarpPolicy = ""
	b.obs.Groups[warpGroup] = []string{"old.example"}
	m.Reconcile(ctx)
	if !slices.Equal(b.obs.Groups[warpGroup], []string{"before.example"}) || len(b.saves) != 0 {
		t.Fatalf("legacy reconciliation changed persistence behavior: groups=%+v, saves=%+v", b.obs.Groups, b.saves)
	}
}

func TestWarpReconcilePreservesDomainsHeldBackByForeignRoute(t *testing.T) {
	ctx := context.Background()
	m, b, _ := warpSyncFixture(t)
	b.obs.Groups["other"] = []string{"held.example"}
	b.obs.Routes = append(b.obs.Routes, Route{Group: "other", Interface: "ISP", Auto: true})
	d, err := m.Desired()
	if err != nil {
		t.Fatal(err)
	}
	d.Lists[0].Domains = append(d.Lists[0].Domains, "held.example")
	if err := m.SetDesired(d); err != nil {
		t.Fatal(err)
	}
	m.Reconcile(ctx)
	b.obs.Groups[warpGroup] = []string{"native.example"}
	m.Reconcile(ctx)
	d, err = m.Desired()
	if err != nil || !slices.Equal(d.Lists[0].Domains, []string{"held.example", "native.example"}) || len(b.writes) != 0 {
		t.Fatalf("native edit changed hidden assignments: %+v, writes=%+v, err=%v", d, b.writes, err)
	}
}

func TestWarpReconcileRetriesPartialHorizonWriteBeforeAcceptingNativeEdits(t *testing.T) {
	ctx := context.Background()
	m, b, store := warpSyncFixture(t)
	// An upgrade has no baseline. The first mismatch is therefore applied
	// from Horizon even if Keenetic has a valid older group.
	b.obs.Groups[warpGroup] = []string{"prior.example"}
	m.Reconcile(ctx)
	if !slices.Equal(b.obs.Groups[warpGroup], []string{"before.example"}) {
		t.Fatalf("upgrade lost the saved intent: %+v", b.obs.Groups)
	}
	d, err := m.Desired()
	if err != nil {
		t.Fatal(err)
	}
	d.Lists[0].Domains = []string{"horizon.example"}
	if err := m.SetDesired(d); err != nil {
		t.Fatal(err)
	}
	saves := len(b.saves)
	b.failOp = OpDelDomains
	m.Reconcile(ctx)
	if m.Status().LastError == "" || len(b.saves) != saves ||
		!slices.Equal(b.obs.Groups[warpGroup], []string{"before.example", "horizon.example"}) {
		t.Fatalf("expected partial write: status=%+v, router=%+v", m.Status(), b.obs.Groups)
	}
	b.failOp = ""
	m = NewManager(b, store, m.Cfg)
	m.Reconcile(ctx)
	d, err = m.Desired()
	if err != nil || len(b.saves) != saves+1 || !slices.Equal(d.Lists[0].Domains, []string{"horizon.example"}) ||
		!slices.Equal(b.obs.Groups[warpGroup], []string{"horizon.example"}) {
		t.Fatalf("failed write looked like a native edit: desired=%+v, router=%+v, err=%v", d, b.obs.Groups, err)
	}
	b.obs.Groups[warpGroup] = []string{"native.example"}
	m.Reconcile(ctx)
	d, err = m.Desired()
	if err != nil || !slices.Equal(d.Lists[0].Domains, []string{"native.example"}) {
		t.Fatalf("native edit after retry was not adopted: desired=%+v, err=%v", d, err)
	}
}

func TestWarpReconcileRejectsIncompleteOrChangingNativeObservation(t *testing.T) {
	ctx := context.Background()
	m, b, _ := warpSyncFixture(t)
	m.Reconcile(ctx)
	b.obs.Groups[warpGroup] = []string{"native.example"}
	for _, read := range []func() (Observed, error){
		func() (Observed, error) { return Observed{}, errors.New("unavailable") },
		func() (Observed, error) { obs := b.obs; obs.Interfaces = nil; return obs, nil },
		func() (Observed, error) { obs := b.obs; obs.WarpPolicy = ""; return obs, nil },
		func() func() (Observed, error) {
			reads := 0
			return func() (Observed, error) {
				reads++
				if reads == 1 {
					return b.obs, nil
				}
				obs := b.obs
				obs.Groups = map[string][]string{warpGroup: {"newer.example"}}
				return obs, nil
			}
		}(),
	} {
		b.onRead = read
		m.Reconcile(ctx)
		d, err := m.Desired()
		if err != nil || m.Status().WarpRoute != nil || len(b.writes) != 0 || d.Lists[0].Domains[0] != "before.example" {
			t.Fatalf("incomplete read updated state: desired=%+v, status=%+v, writes=%+v, err=%v", d, m.Status(), b.writes, err)
		}
	}
	b.onRead = nil
	m.Reconcile(ctx)
	d, err := m.Desired()
	if err != nil || d.Lists[0].Domains[0] != "native.example" {
		t.Fatalf("valid observation was not adopted after errors: %+v, %v", d, err)
	}
}

func TestWarpReconcileKeepsEmptyNativeGroupAndListNames(t *testing.T) {
	ctx := context.Background()
	m, b, _ := warpSyncFixture(t)
	m.Reconcile(ctx)
	b.obs.Groups[warpGroup] = []string{}
	m.Reconcile(ctx)
	d, err := m.Desired()
	if err != nil || len(d.Lists) != 2 || d.Lists[0].Name != "WARP" || len(d.Lists[0].Domains) != 0 || len(b.writes) != 0 {
		t.Fatalf("empty native membership removed a source list or route: lists=%+v, writes=%+v, err=%v", d.Lists, b.writes, err)
	}
	if err := m.SetDesired(d); err != nil {
		t.Fatalf("an existing empty WARP list must allow saving other edits: %v", err)
	}
}

func TestWarpReconcileFallbackPreservesNativeSelection(t *testing.T) {
	ctx := context.Background()
	m, b, store := warpSyncFixture(t)
	s, err := m.loadDesiredState()
	if err != nil {
		t.Fatal(err)
	}
	s.WarpTransport, s.WarpNativeIface = WarpAWG, "Wireguard0"
	s.WarpNativeProfile = &NativeWarpProfile{Interface: "Wireguard0", ID: "chosen"}
	if err := store.SaveJSON(stateName, s); err != nil {
		t.Fatal(err)
	}
	b.obs.Routes[0].Interface = "Wireguard0"
	m.Reconcile(ctx)
	fallback := m.Cfg
	fallback.WarpNativeUnavailable = true
	fallback.WarpNativeIface = ""
	degraded := NewManager(b, store, fallback)
	degraded.Reconcile(ctx)
	d, err := degraded.Desired()
	if err != nil || d.WarpTransport != WarpAWG || d.WarpNativeIface != "Wireguard0" || d.WarpNativeProfile.ID != "chosen" ||
		degraded.Status().WarpRoute == nil || degraded.Status().WarpRoute.Routes[0].Interface != "OpkgTun0" {
		t.Fatalf("fallback damaged intent or failed to route: desired=%+v, status=%+v, err=%v", d, degraded.Status(), err)
	}
	m = NewManager(b, store, m.Cfg)
	m.Reconcile(ctx)
	if m.Status().WarpRoute == nil || m.Status().WarpRoute.Routes[0].Interface != "Wireguard0" {
		t.Fatalf("restored native support did not rebind: %+v", m.Status())
	}
}

func TestWarpReconcileFallbackRetainsNativeRouteOverrides(t *testing.T) {
	for _, mode := range []string{"auto", "auto-before-poll", "foreign-target", "foreign-target-before-poll"} {
		t.Run(mode, func(t *testing.T) {
			ctx := context.Background()
			m, b, store := warpSyncFixture(t)
			s, err := m.loadDesiredState()
			if err != nil {
				t.Fatal(err)
			}
			s.WarpTransport, s.WarpNativeIface = WarpAWG, "Wireguard0"
			if err := store.SaveJSON(stateName, s); err != nil {
				t.Fatal(err)
			}
			b.obs.Routes[0].Interface = "Wireguard0"
			m.Reconcile(ctx)
			b.obs.Routes[0].Auto = false
			target := "Wireguard0"
			foreignTarget := mode == "foreign-target" || mode == "foreign-target-before-poll"
			if foreignTarget {
				target = "Unmanaged"
				b.obs.Interfaces[target] = true
				b.obs.Routes[0].Interface = target
			}
			if mode == "auto" || mode == "foreign-target" {
				m.Reconcile(ctx)
			}
			b.writes = nil
			fallback := m.Cfg
			fallback.WarpNativeUnavailable = true
			fallback.WarpNativeIface = ""
			degraded := NewManager(b, store, fallback)
			for range 2 {
				degraded.Reconcile(ctx)
			}
			degradedRoute := degraded.Status().WarpRoute
			wantDegraded := target
			if !foreignTarget {
				wantDegraded = "OpkgTun0"
			}
			if degradedRoute == nil || len(degradedRoute.Routes) != 1 || degradedRoute.Routes[0].Interface != wantDegraded ||
				degradedRoute.Routes[0].Auto || (foreignTarget && len(b.writes) != 0) {
				t.Fatalf("fallback damaged native route override: status=%+v, writes=%+v", degraded.Status(), b.writes)
			}
			recovered := NewManager(b, store, m.Cfg)
			recovered.Reconcile(ctx)
			route := recovered.Status().WarpRoute
			if route == nil || len(route.Routes) != 1 || route.Routes[0].Interface != target || route.Routes[0].Auto {
				t.Fatalf("native route override did not survive recovery: %+v", recovered.Status())
			}
		})
	}
}

func TestWarpTransportSavesWithoutDomainRoutes(t *testing.T) {
	for _, tc := range []struct {
		name      string
		native    bool
		fail      bool
		unscoped  bool
		wantSaves int
	}{
		{name: "change transport", wantSaves: 1},
		{name: "reapply same native profile", native: true, wantSaves: 1},
		{name: "failed transition", fail: true},
		{name: "default policy", unscoped: true, wantSaves: 1},
		{name: "default policy native profile", native: true, unscoped: true, wantSaves: 1},
		{name: "default policy failed transition", fail: true, unscoped: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			m, b, store := warpSyncFixture(t)
			s, err := m.loadDesiredState()
			if err != nil {
				t.Fatal(err)
			}
			s.Lists = s.Lists[1:]
			delete(b.obs.Groups, warpGroup)
			b.obs.Routes = b.obs.Routes[1:]
			oldIface := "opkgtun0"
			if tc.native {
				s.WarpTransport, s.WarpNativeIface = WarpAWG, "Wireguard0"
				s.WarpNativeProfile = &NativeWarpProfile{Interface: "Wireguard0", ID: "chosen"}
				oldIface = "wireguard0"
			}
			if tc.unscoped {
				b.obs.WarpPolicy = ""
			}
			if err := store.SaveJSON(stateName, s); err != nil {
				t.Fatal(err)
			}
			transition := func(prepare, bind, rollback func(context.Context) error, commit func() error) error {
				if err := prepare(ctx); err != nil {
					return err
				}
				if err := bind(ctx); err != nil {
					return err
				}
				if tc.fail {
					return errors.Join(errors.New("failed transport health check"), rollback(ctx))
				}
				return commit()
			}
			if tc.native {
				err = m.ReplaceNativeWarpProfile(ctx, oldIface, "chosen", false, transition)
			} else {
				err = m.SwitchWarp(ctx, WarpAWG, oldIface, transition)
			}
			if (err != nil) != tc.fail || len(b.saves) != tc.wantSaves {
				t.Fatalf("incorrect transport save: err=%v, saves=%+v", err, b.saves)
			}
			m.Reconcile(ctx)
			if len(b.saves) != tc.wantSaves || len(b.writes) != 0 {
				t.Fatalf("poll or empty route plan repeated transport save: saves=%+v, writes=%+v", b.saves, b.writes)
			}
		})
	}
}

func TestNativeWarpLifecycleSaveRetriesWithoutRepeatingAction(t *testing.T) {
	for _, scoped := range []bool{false, true} {
		m, b, store := warpSyncFixture(t)
		if !scoped {
			b.obs.WarpPolicy = ""
		}
		b.failSave = true
		calls := 0
		err := m.RunNativeWarpAction(t.Context(), func(context.Context) (bool, error) {
			calls++
			return true, nil
		})
		if err == nil || calls != 1 || len(b.saves) != 1 {
			t.Fatalf("scoped=%v: calls=%d, saves=%d, err=%v", scoped, calls, len(b.saves), err)
		}
		b.failSave = false
		restarted := NewManager(b, store, m.Cfg)
		restarted.Reconcile(t.Context())
		restarted.Reconcile(t.Context())
		if calls != 1 || len(b.saves) != 2 || restarted.Status().LastError != "" {
			t.Fatalf("scoped=%v: calls=%d, saves=%d, status=%+v", scoped, calls, len(b.saves), restarted.Status())
		}
	}
}

func TestWarpTransportCommitsBaselineBeforeSubsequentNativeEdit(t *testing.T) {
	ctx := context.Background()
	m, b, store := warpSyncFixture(t)
	m.Reconcile(ctx)
	b.obs.Groups[warpGroup] = []string{"edited-before-switch.example"}
	err := m.ReplaceNativeWarpProfile(ctx, "opkgtun0", "new", false,
		func(prepare, bind, _ func(context.Context) error, commit func() error) error {
			if err := prepare(ctx); err != nil {
				return err
			}
			if err := bind(ctx); err != nil {
				return err
			}
			return commit()
		})
	if err != nil || !slices.Equal(b.obs.Groups[warpGroup], []string{"edited-before-switch.example"}) {
		t.Fatalf("switch reverted an edit made before the poll: routes=%+v, err=%v", b.obs, err)
	}
	if len(b.saves) != 1 || len(b.saves[0].Routes) != 1 || b.saves[0].Routes[0].Interface != "Wireguard0" {
		t.Fatalf("switch must save the final route once: %+v", b.saves)
	}
	b.obs.Groups[warpGroup] = []string{"edited-after-switch.example"}
	m = NewManager(b, store, m.Cfg)
	m.Reconcile(ctx)
	d, err := m.Desired()
	if err != nil || len(b.saves) != 1 || d.WarpTransport != WarpAWG || d.WarpNativeProfile.ID != "new" ||
		!slices.Equal(d.Lists[0].Domains, []string{"edited-after-switch.example"}) {
		t.Fatalf("first native edit after switch was overwritten: desired=%+v, err=%v", d, err)
	}
}

func TestWarpReconcileKeepsManualKeeneticMembershipAfterRestart(t *testing.T) {
	ctx := context.Background()
	cfg := Config{Apply: true, Ifaces: map[Mode]string{ModeWarp: "OpkgTun0"}}
	b := &warpSyncBackend{warpTestBackend: warpTestBackend{obs: Observed{
		WarpPolicy: "PolicyNuxk",
		Groups:     map[string][]string{warpGroup: {"before.example", "keep.example"}},
		Interfaces: map[string]bool{"OpkgTun0": true},
		Routes:     []Route{{Group: warpGroup, Interface: "OpkgTun0", Auto: true}},
	}}}
	store := &jsonStore{}
	m := NewManager(b, store, cfg)
	before := []List{
		{Name: "My domains", Mode: ModeWarp, Source: "preset:mine", Domains: []string{"before.example"}},
		{Name: "Other domains", Mode: ModeWarp, Source: "manual", Domains: []string{"keep.example"}},
		{Name: "DPI", Mode: ModeDesync, Source: "manual", Domains: []string{"dpi.example"}},
	}
	if err := m.SetDesired(Desired{Lists: before}); err != nil {
		t.Fatal(err)
	}
	m.Reconcile(ctx)
	b.obs.Groups[warpGroup] = []string{"keep.example", "native.example"}
	m = NewManager(b, store, cfg)
	m.Reconcile(ctx)
	got, err := m.Desired()
	if err != nil || len(got.Lists) != 3 || got.Lists[0].Name != "My domains" || got.Lists[0].Source != "preset:mine" ||
		!slices.Equal(got.Lists[0].Domains, []string{"native.example"}) || !slices.Equal(got.Lists[1].Domains, []string{"keep.example"}) ||
		!slices.Equal(got.Lists[2].Domains, []string{"dpi.example"}) ||
		!slices.Equal(b.obs.Groups[warpGroup], []string{"keep.example", "native.example"}) {
		t.Fatalf("native edit was not preserved: lists=%+v router=%v err=%v", got.Lists, b.obs.Groups[warpGroup], err)
	}
}
