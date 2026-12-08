package plane

import (
	"context"
	"errors"
	"reflect"
	"slices"
	"testing"
)

type warpTestBackend struct {
	obs      Observed
	writeErr error
}

func (b *warpTestBackend) Name() string { return "test" }
func (b *warpTestBackend) Observe(context.Context) (Observed, error) {
	return b.obs, nil
}
func (b *warpTestBackend) Apply(_ context.Context, op Op) error {
	if op.Kind == OpEnsureV6Deny {
		return nil
	}
	if b.writeErr != nil {
		return b.writeErr
	}
	if op.Kind == OpEnsureV6Deny && len(op.Groups) == 0 {
		return nil
	}
	if op.Group != warpGroup || op.Interface == AWGDevice {
		return errors.New("unexpected RCI write")
	}
	switch op.Kind {
	case OpAddRoute:
		for i, r := range b.obs.Routes {
			if r.Group == op.Group && r.Interface == op.Interface {
				b.obs.Routes[i].Auto = !op.Block
				return nil
			}
		}
		b.obs.Routes = append(b.obs.Routes, Route{Group: op.Group, Interface: op.Interface, Auto: !op.Block})
	case OpDelRoute:
		b.obs.Routes = slices.DeleteFunc(b.obs.Routes, func(r Route) bool {
			return r.Group == op.Group && r.Interface == op.Interface
		})
	}
	return nil
}

type warpTestRoutes struct{ domains []string }

func (*warpTestRoutes) Check(context.Context) error { return nil }
func (r *warpTestRoutes) Set(_ context.Context, domains []string, _ bool) error {
	r.domains = slices.Clone(domains)
	return nil
}

func TestWarpSwitchMovesOneGroupAndPreservesTransportOnListEdit(t *testing.T) {
	ctx := context.Background()
	b := &warpTestBackend{obs: Observed{
		Groups: map[string][]string{warpGroup: {"example.org"}, "nuxk-vless": {"example.net"}},
		Routes: []Route{{Group: warpGroup, Interface: "OpkgTun0", Auto: true}, {Group: "nuxk-vless", Interface: "OpkgTun1", Auto: true}},
	}}
	m := NewManager(b, &jsonStore{}, Config{Apply: true, Ifaces: map[Mode]string{ModeWarp: "OpkgTun0", ModeVless: "OpkgTun1"}})
	r := &warpTestRoutes{}
	m.AWG = r
	lists := []List{{Name: "WARP", Mode: ModeWarp, Domains: []string{"example.org"}}, {Name: "VLESS", Mode: ModeVless, Domains: []string{"example.net"}}}
	if err := m.SetDesired(Desired{Lists: lists}); err != nil {
		t.Fatal(err)
	}
	move := func(prepare, bind, _ func(context.Context) error, commit func() error) error {
		if err := prepare(ctx); err != nil {
			return err
		}
		if err := bind(ctx); err != nil {
			return err
		}
		return commit()
	}
	if err := m.SwitchWarp(ctx, WarpAWG, "opkgtun0", move); err != nil {
		t.Fatal(err)
	}
	d, err := m.Desired()
	if err != nil || d.WarpTransport != WarpAWG || !reflect.DeepEqual(d.Lists, lists) ||
		!reflect.DeepEqual(r.domains, []string{"example.org"}) {
		t.Fatalf("lists or transport changed unexpectedly: %+v %v (%v)", d, r.domains, err)
	}
	if len(b.obs.Routes) != 1 || b.obs.Routes[0].Group != "nuxk-vless" || len(b.obs.Groups) != 2 {
		t.Fatalf("unexpected firmware state after AWG: %+v", b.obs)
	}
	if err := m.SetDesired(Desired{Lists: lists, WarpTransport: WarpUSQUE}); err != nil {
		t.Fatal(err)
	}
	d, _ = m.Desired()
	if d.WarpTransport != WarpAWG {
		t.Fatal("editing lists overwrote the selected transport")
	}
	if err := m.SwitchWarp(ctx, WarpUSQUE, AWGDevice, move); err != nil {
		t.Fatal(err)
	}
	if len(r.domains) != 0 || len(b.obs.Routes) != 2 || b.obs.Routes[1].Interface != "OpkgTun0" {
		t.Fatalf("unexpected firmware state after USQUE: %+v, AWG: %+v", b.obs, r.domains)
	}
}

func TestWarpSwitchRejectsRCIWriteBeforeStoppingUSQUE(t *testing.T) {
	ctx := context.Background()
	forbidden := errors.New("RCI POST: HTTP 403")
	b := &warpTestBackend{obs: Observed{
		Routes: []Route{{Group: warpGroup, Interface: "OpkgTun0", Auto: true}},
	}, writeErr: forbidden}
	m := NewManager(b, &jsonStore{}, Config{Apply: true, Ifaces: map[Mode]string{ModeWarp: "OpkgTun0"}})
	m.AWG = &warpTestRoutes{}
	err := m.SwitchWarp(ctx, WarpAWG, "opkgtun0",
		func(prepare, _, _ func(context.Context) error, _ func() error) error { return prepare(ctx) })
	d, _ := m.Desired()
	if !errors.Is(err, forbidden) || d.WarpTransport != "" || len(b.obs.Routes) != 1 {
		t.Fatalf("403 changed routing or desired state: %v, %+v, %+v", err, d, b.obs)
	}
}

func TestReplacingAWGProfileRebindsRouteBeforeCompleting(t *testing.T) {
	ctx := context.Background()
	b := &warpTestBackend{obs: Observed{Groups: map[string][]string{warpGroup: {"example.org"}}}}
	m := NewManager(b, &jsonStore{}, Config{Apply: true, Ifaces: map[Mode]string{ModeWarp: "OpkgTun0"}})
	routes := &warpTestRoutes{}
	m.AWG = routes
	want := []List{{Name: "WARP", Mode: ModeWarp, Domains: []string{"example.org"}}}
	if err := m.Store.SaveJSON(stateName, Desired{WarpTransport: WarpAWG, Lists: want}); err != nil {
		t.Fatal(err)
	}
	writes := 0
	err := m.ReplaceWarpProfile(ctx, WarpAWG, AWGDevice,
		func(prepare, bind, restore func(context.Context) error, commit func() error) error {
			if err := prepare(ctx); err != nil {
				return err
			}
			if err := bind(ctx); err != nil {
				return err
			}
			writes++
			if !reflect.DeepEqual(routes.domains, []string{"example.org"}) {
				t.Fatalf("route not rebound: %v", routes.domains)
			}
			routes.domains = nil
			return restore(ctx)
		})
	if err != nil || writes != 1 || !reflect.DeepEqual(routes.domains, []string{"example.org"}) {
		t.Fatalf("route not restored during profile rollback: %v, writes %d, %v", routes.domains, writes, err)
	}
}

func TestWarpSwitchRefusesUnverifiedBlockPolicy(t *testing.T) {
	ctx := context.Background()
	m := NewManager(&warpTestBackend{}, &jsonStore{}, Config{Apply: true, Ifaces: map[Mode]string{ModeWarp: "OpkgTun0"}})
	m.AWG = &warpTestRoutes{}
	if err := m.SetDesired(Desired{OnDown: OnDownBlock}); err != nil {
		t.Fatal(err)
	}
	err := m.SwitchWarp(ctx, WarpAWG, "opkgtun0",
		func(_, _, _ func(context.Context) error, _ func() error) error {
			t.Fatal("the original transport should stay running")
			return nil
		})
	if !errors.Is(err, ErrAWGBlockUnsupported) {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestWarpRollbackRestoresFirmwareRouteAfterAWGBind(t *testing.T) {
	ctx := context.Background()
	old := Route{Group: warpGroup, Interface: "OpkgTun0", Auto: true}
	b := &warpTestBackend{obs: Observed{
		Groups: map[string][]string{warpGroup: {"example.org"}},
		Routes: []Route{old},
	}}
	m := NewManager(b, &jsonStore{}, Config{Apply: true, Ifaces: map[Mode]string{ModeWarp: old.Interface}})
	r := &warpTestRoutes{}
	m.AWG = r
	if err := m.SetDesired(Desired{Lists: []List{{Name: "WARP", Mode: ModeWarp, Domains: []string{"example.org"}}}}); err != nil {
		t.Fatal(err)
	}
	if err := m.SwitchWarp(ctx, WarpAWG, "opkgtun0",
		func(prepare, bind, restore func(context.Context) error, _ func() error) error {
			if err := prepare(ctx); err != nil {
				return err
			}
			if err := bind(ctx); err != nil {
				return err
			}
			return restore(ctx)
		}); err != nil {
		t.Fatal(err)
	}
	d, _ := m.Desired()
	if !reflect.DeepEqual(b.obs.Routes, []Route{old}) || len(r.domains) != 0 || d.WarpTransport != "" {
		t.Fatalf("previous routing not restored: %+v, AWG: %v, transport: %q", b.obs.Routes, r.domains, d.WarpTransport)
	}
}

func TestNativeWarpSwitchKeepsSingleFirmwareGroup(t *testing.T) {
	ctx := context.Background()
	b := &warpTestBackend{obs: Observed{
		Groups:     map[string][]string{warpGroup: {"example.org"}},
		Interfaces: map[string]bool{"OpkgTun0": true, "Wireguard0": true},
		Routes:     []Route{{Group: warpGroup, Interface: "OpkgTun0", Auto: true}},
	}}
	m := NewManager(b, &jsonStore{}, Config{Apply: true, WarpNativeIface: "Wireguard0",
		Ifaces: map[Mode]string{ModeWarp: "OpkgTun0", ModeVless: "OpkgTun1"}})
	if err := m.SetDesired(Desired{Lists: []List{{Name: "WARP", Mode: ModeWarp, Domains: []string{"example.org"}}}}); err != nil {
		t.Fatal(err)
	}
	do := func(prep, bind, _ func(context.Context) error, commit func() error) error {
		if err := prep(ctx); err != nil {
			return err
		}
		if err := bind(ctx); err != nil {
			return err
		}
		return commit()
	}
	if err := m.SwitchWarp(ctx, WarpAWG, "opkgtun0", do); err != nil {
		t.Fatal(err)
	}
	d, err := m.Desired()
	if err != nil || d.WarpNativeIface != "Wireguard0" || len(d.Lists) != 1 || len(b.obs.Groups) != 1 ||
		len(b.obs.Routes) != 1 || b.obs.Routes[0].Interface != "Wireguard0" {
		t.Fatalf("desired=%+v routes=%+v err=%v", d, b.obs.Routes, err)
	}
	if err := m.SwitchWarp(ctx, WarpUSQUE, "nwg0", do); err != nil {
		t.Fatal(err)
	}
	d, err = m.Desired()
	if err != nil || d.WarpNativeIface != "" || len(b.obs.Routes) != 1 || b.obs.Routes[0].Interface != "OpkgTun0" {
		t.Fatalf("desired=%+v routes=%+v err=%v", d, b.obs.Routes, err)
	}
}

func TestProvisionNativeWarpRequiresCreatedInterfaceBeforeBinding(t *testing.T) {
	ctx := t.Context()
	b := &warpTestBackend{obs: Observed{
		Groups:     map[string][]string{warpGroup: {"example.org"}},
		Interfaces: map[string]bool{"OpkgTun0": true, "Wireguard1": true},
		Routes:     []Route{{Group: warpGroup, Interface: "OpkgTun0", Auto: true}},
	}}
	m := NewManager(b, &jsonStore{}, Config{Apply: true, WarpNativeIface: "Wireguard0",
		Ifaces: map[Mode]string{ModeWarp: "OpkgTun0"}})
	if err := m.SetDesired(Desired{Lists: []List{{Name: "WARP", Mode: ModeWarp, Domains: []string{"example.org"}}}}); err != nil {
		t.Fatal(err)
	}
	if err := m.ReplaceNativeWarpProfile(ctx, "opkgtun0", "saved", true, func(prepare, bind, _ func(context.Context) error, commit func() error) error {
		if err := prepare(ctx); err != nil {
			return err
		}
		if err := bind(ctx); err == nil || b.obs.Routes[0].Interface != "OpkgTun0" {
			t.Fatalf("bound an absent interface: %v, routes=%+v", err, b.obs.Routes)
		}
		b.obs.Interfaces["Wireguard0"] = true
		if err := bind(ctx); err != nil {
			return err
		}
		return commit()
	}); err != nil {
		t.Fatal(err)
	}
	d, err := m.Desired()
	if err != nil || d.WarpNativeIface != "Wireguard0" || len(b.obs.Routes) != 1 ||
		b.obs.Routes[0].Interface != "Wireguard0" || !b.obs.Interfaces["Wireguard1"] {
		t.Fatalf("desired=%+v routes=%+v err=%v", d, b.obs.Routes, err)
	}
	want := &NativeWarpProfile{Interface: "Wireguard0", ID: "saved"}
	if !reflect.DeepEqual(d.WarpNativeProfile, want) {
		t.Fatalf("first provision saved %+v, want %+v", d.WarpNativeProfile, want)
	}
	if err := m.SwitchWarp(ctx, WarpUSQUE, "nwg0", func(prepare, bind, _ func(context.Context) error, commit func() error) error {
		if err := prepare(ctx); err != nil {
			return err
		}
		if err := bind(ctx); err != nil {
			return err
		}
		return commit()
	}); err != nil {
		t.Fatal(err)
	}
	d.WarpNativeProfile = &NativeWarpProfile{Interface: "Wireguard1", ID: "unrelated"}
	if err := m.SetDesired(d); err != nil {
		t.Fatal(err)
	}
	d, err = m.Desired()
	if err != nil || d.WarpTransport != WarpUSQUE || d.WarpNativeIface != "" ||
		!reflect.DeepEqual(d.WarpNativeProfile, want) {
		t.Fatalf("switch to USQUE and list edit lost profile: %+v, association=%+v, err=%v", d, d.WarpNativeProfile, err)
	}
}

func TestNativeWarpBootRejectsForeignRouting(t *testing.T) {
	b := &warpTestBackend{obs: Observed{Routes: []Route{
		{Group: "domain-list0", Interface: "wireguard0"},
	}}}
	m := NewManager(b, &jsonStore{}, Config{Apply: true, WarpNativeIface: "Wireguard0",
		Ifaces: map[Mode]string{ModeWarp: "OpkgTun0", ModeVless: "OpkgTun1"}})
	if err := m.CheckNativeWarpOwnership(context.Background()); err == nil {
		t.Fatal("accepted native WireGuard owned by another Keenetic list")
	}
	b.obs.Routes = []Route{{Group: warpGroup, Interface: "Wireguard0"}}
	if err := m.CheckNativeWarpOwnership(context.Background()); err != nil {
		t.Fatal(err)
	}
}

func TestReconcileCleansInactiveEntwareRoutingWithNativeSelected(t *testing.T) {
	b := &warpTestBackend{obs: Observed{Interfaces: map[string]bool{"Wireguard0": true}}}
	store := &jsonStore{}
	if err := store.SaveJSON(stateName, Desired{WarpTransport: WarpAWG, WarpNativeIface: "Wireguard0"}); err != nil {
		t.Fatal(err)
	}
	m := NewManager(b, store, Config{Apply: true, WarpNativeIface: "Wireguard0"})
	calls := 0
	m.CleanupInactiveAWG = func(context.Context) error { calls++; return nil }
	m.Reconcile(context.Background())
	if calls != 1 || m.Status().LastError != "" {
		t.Fatalf("cleanup calls=%d, status=%+v", calls, m.Status())
	}
}

type replacingWarpBackend struct {
	warpTestBackend
	deleteErr error
	replaces  bool
}

func (b *replacingWarpBackend) Apply(ctx context.Context, op Op) error {
	if op.Kind == OpDelRoute {
		return b.deleteErr
	}
	if op.Kind == OpAddRoute && b.replaces {
		b.obs.Routes = slices.DeleteFunc(b.obs.Routes, func(r Route) bool {
			return r.Group == op.Group && r.Interface != op.Interface
		})
	}
	return b.warpTestBackend.Apply(ctx, op)
}

func TestNativeSwitchOnlyIgnoresVerifiedMissingRoute(t *testing.T) {
	missing := errors.New("RCI: unable to find the DNS route rule with index \"old\"")
	forbidden := errors.New("RCI POST: HTTP 403")
	for _, tc := range []struct {
		name     string
		replaces bool
		err      error
		wantOK   bool
	}{
		{"replaced", true, missing, true},
		{"still exists", false, missing, false},
		{"forbidden", true, forbidden, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			b := &replacingWarpBackend{warpTestBackend: warpTestBackend{obs: Observed{
				Groups: map[string][]string{warpGroup: {"example.org"}},
				Routes: []Route{{Group: warpGroup, Interface: "OpkgTun0", Auto: true}},
			}}, deleteErr: tc.err, replaces: tc.replaces}
			m := NewManager(b, &jsonStore{}, Config{Apply: true, WarpNativeIface: "Wireguard2",
				Ifaces: map[Mode]string{ModeWarp: "OpkgTun0"}})
			if err := m.SetDesired(Desired{Lists: []List{{Name: "WARP", Mode: ModeWarp, Domains: []string{"example.org"}}}}); err != nil {
				t.Fatal(err)
			}
			err := m.SwitchWarp(ctx, WarpAWG, "opkgtun0", func(prepare, bind, _ func(context.Context) error, commit func() error) error {
				if err := prepare(ctx); err != nil {
					return err
				}
				if err := bind(ctx); err != nil {
					return err
				}
				return commit()
			})
			d, _ := m.Desired()
			if tc.wantOK {
				if err != nil || d.WarpNativeIface != "Wireguard2" || len(b.obs.Routes) != 1 {
					t.Fatalf("switch: %v, desired: %+v, routes: %+v", err, d, b.obs.Routes)
				}
			} else if !errors.Is(err, tc.err) || d.WarpTransport != "" {
				t.Fatalf("switch: %v, desired: %+v", err, d)
			}
		})
	}
}

func TestAdoptNativeWarpPreservesExistingRoute(t *testing.T) {
	forbidden := errors.New("RCI GET: HTTP 403")
	for _, tc := range []struct {
		name                            string
		iface                           string
		missing, extra                  string
		verifyErr, cleanupErr           error
		wantVerify, wantCleanup, wantOK bool
	}{
		{"matching", "Wireguard2", "", "", nil, nil, true, true, true},
		{"domains missing on router", "Wireguard2", "example.net", "", nil, nil, true, true, true},
		{"unexpected domain on router", "Wireguard2", "", "unlisted.example", nil, nil, false, false, false},
		{"wrong route", "Wireguard1", "", "", nil, nil, false, false, false},
		{"failed probe", "Wireguard2", "", "", errors.New("warp-off"), nil, true, false, false},
		{"failed cleanup", "Wireguard2", "", "", nil, forbidden, true, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			b := &warpTestBackend{writeErr: errors.New("adoption must not rewrite routes"), obs: Observed{
				Groups: map[string][]string{warpGroup: {"example.org"}},
				Routes: []Route{{Group: warpGroup, Interface: tc.iface, Auto: true}},
			}}
			store := &jsonStore{}
			lists := []List{{Name: "WARP", Mode: ModeWarp, Domains: []string{"example.org"}}}
			if tc.missing != "" {
				lists[0].Domains = append(lists[0].Domains, tc.missing)
			}
			if tc.extra != "" {
				b.obs.Groups[warpGroup] = append(b.obs.Groups[warpGroup], tc.extra)
			}
			if err := store.SaveJSON(stateName, Desired{WarpTransport: WarpAWG, OnDown: OnDownDirect, Lists: lists}); err != nil {
				t.Fatal(err)
			}
			m := NewManager(b, store, Config{Apply: true, WarpNativeIface: "Wireguard2", Ifaces: map[Mode]string{ModeWarp: "OpkgTun0"}})
			var verified, cleaned bool
			err := m.AdoptNativeWarp(ctx, func(context.Context) error {
				verified = true
				return tc.verifyErr
			}, func(context.Context) error {
				cleaned = true
				return tc.cleanupErr
			})
			d, _ := m.Desired()
			if (err == nil) != tc.wantOK || tc.wantVerify != verified || tc.wantCleanup != cleaned ||
				(d.WarpNativeIface == "Wireguard2") != tc.wantOK || !reflect.DeepEqual(d.Lists, lists) ||
				len(b.obs.Routes) != 1 || b.obs.Routes[0].Interface != tc.iface {
				t.Fatalf("adoption: %v, verify=%v, cleanup=%v, desired=%+v, routes=%v", err, verified, cleaned, d, b.obs.Routes)
			}
		})
	}
}

func TestReconcilePreservesManualNativeRouteWhileAdoptionIsIncomplete(t *testing.T) {
	ctx := context.Background()
	b := &warpTestBackend{
		writeErr: errors.New("the existing manual route must be preserved"),
		obs: Observed{
			Groups: map[string][]string{warpGroup: {"example.org"}},
			Routes: []Route{{Group: warpGroup, Interface: "Wireguard2", Auto: true}},
		},
	}
	store := &jsonStore{}
	if err := store.SaveJSON(stateName, Desired{WarpTransport: WarpAWG, OnDown: OnDownDirect,
		Lists: []List{{Name: "WARP", Mode: ModeWarp, Domains: []string{"example.org"}}}}); err != nil {
		t.Fatal(err)
	}
	m := NewManager(b, store, Config{Apply: true, WarpNativeCandidate: "Wireguard2", Ifaces: map[Mode]string{ModeWarp: "OpkgTun0"}})
	legacy := &warpTestRoutes{domains: []string{"already-configured.example"}}
	m.AWG = legacy
	m.Reconcile(ctx)
	st := m.Status()
	if st.LastError != "" || len(st.Warnings) == 0 || !reflect.DeepEqual(legacy.domains, []string{"already-configured.example"}) ||
		len(b.obs.Routes) != 1 || b.obs.Routes[0].Interface != "Wireguard2" {
		t.Fatalf("unsafe reconcile: status=%+v, old DNS=%v, routes=%v", st, legacy.domains, b.obs.Routes)
	}
}

func TestReplaceNativeWarpRecreatesDeletedTunnel(t *testing.T) {
	ctx := t.Context()
	for _, policy := range []string{"", "PolicyNuxk"} {
		t.Run(policy, func(t *testing.T) {
			b := &warpTestBackend{obs: Observed{
				Groups:     map[string][]string{warpGroup: {"example.org"}},
				Interfaces: map[string]bool{"OpkgTun0": true, "Wireguard1": true},
				WarpPolicy: policy,
			}}
			m := NewManager(b, &jsonStore{}, Config{Apply: true, WarpNativeIface: "Wireguard0",
				Ifaces: map[Mode]string{ModeWarp: "OpkgTun0"}})
			if err := m.Store.SaveJSON(stateName, Desired{
				WarpTransport: WarpAWG, WarpNativeIface: "Wireguard0",
				Lists: []List{{Name: "WARP", Mode: ModeWarp, Domains: []string{"example.org"}}},
			}); err != nil {
				t.Fatal(err)
			}
			err := m.ReplaceNativeWarpProfile(ctx, "nwg0", "new", true,
				func(prepare, bind, restore func(context.Context) error, commit func() error) error {
					if err := prepare(ctx); err != nil {
						return err
					}
					b.obs.Interfaces["Wireguard0"] = true
					if err := bind(ctx); err != nil {
						return err
					}
					delete(b.obs.Interfaces, "Wireguard0")
					if err := restore(ctx); err != nil || len(b.obs.Routes) != 0 {
						t.Fatalf("rollback restored a route to the deleted tunnel: %v, routes=%v", err, b.obs.Routes)
					}
					b.obs.Interfaces["Wireguard0"] = true
					if err := bind(ctx); err != nil {
						return err
					}
					return commit()
				})
			if err != nil || len(b.obs.Routes) != 1 || b.obs.Routes[0].Interface != "Wireguard0" || !b.obs.Interfaces["Wireguard1"] {
				t.Fatalf("recreate failed: %v, routes=%v", err, b.obs.Routes)
			}
		})
	}
}
