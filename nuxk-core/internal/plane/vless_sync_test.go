package plane

import (
	"context"
	"errors"
	"maps"
	"slices"
	"testing"
)

func TestVlessKeepsLastVerifiedSnapshotUntilStableNativeRead(t *testing.T) {
	for _, readErr := range []error{nil, errors.New("router unavailable")} {
		ctx := context.Background()
		m, b, _ := warpSyncFixture(t)
		m.Reconcile(ctx)
		previous := m.Status().VlessRoute
		b.obs.Groups[vlessGroup] = []string{"native.example"}
		reads := 0
		b.onRead = func() (Observed, error) {
			reads++
			obs := b.obs
			if reads < 2 {
				return obs, nil
			}
			obs.Groups = maps.Clone(obs.Groups)
			obs.Groups[vlessGroup] = []string{"different.example"}
			return obs, readErr
		}
		m.Reconcile(ctx)
		d, err := m.Desired()
		if err != nil {
			t.Fatal(err)
		}
		if reads != 2 || !sameVlessObservation(previous, m.Status().VlessRoute) ||
			!slices.Equal(d.Lists[1].Domains, []string{"vless.example"}) || len(b.writes) != 0 || len(b.saves) != 0 {
			t.Fatalf("unstable observation affected current state: reads=%d status=%+v lists=%v writes=%v", reads, m.Status(), d.Lists, b.writes)
		}
		b.onRead = nil
		m.Reconcile(ctx)
		if got := m.Status().VlessRoute; got == nil || !slices.Equal(got.Domains, []string{"native.example"}) {
			t.Fatalf("stable retry did not publish updated snapshot: %+v", got)
		}
	}
}

func TestVlessKeepsManualNativeRoutesAfterHorizonDomainEdit(t *testing.T) {
	ctx := context.Background()
	m, b, store := warpSyncFixture(t)
	m.Reconcile(ctx)
	native := []Route{
		{Group: vlessGroup, Interface: "ISP", Auto: false, Index: "external"},
		{Group: vlessGroup, Interface: "Wireguard0", Auto: true, Index: "other"},
	}
	b.obs.Routes = append(b.obs.Routes[:1], native...)
	m = NewManager(b, store, m.Cfg)
	m.Reconcile(ctx)
	if got := m.Status().VlessRoute; got == nil || !slices.Equal(got.Routes, native) || len(b.writes) != 0 {
		t.Fatalf("manual route was changed or omitted: status=%+v writes=%v", got, b.writes)
	}
	d, err := m.Desired()
	if err != nil {
		t.Fatal(err)
	}
	d.Lists[1].Domains = []string{"horizon.example"}
	if err := m.SetDesired(d); err != nil {
		t.Fatal(err)
	}
	m.Reconcile(ctx)
	if !slices.Equal(b.obs.Routes[1:], native) || !slices.Equal(b.obs.Groups[vlessGroup], d.Lists[1].Domains) || len(b.saves) != 1 {
		t.Fatalf("domain edit changed manual routing: groups=%v routes=%v saves=%v", b.obs.Groups, b.obs.Routes, b.saves)
	}
}

func TestVlessNativeGroupRemovalKeepsEmptyDraftAndDisabledRoute(t *testing.T) {
	ctx := context.Background()
	m, b, store := warpSyncFixture(t)
	m.Reconcile(ctx)
	b.obs.Routes = b.obs.Routes[:1]
	delete(b.obs.Groups, vlessGroup)
	m.Reconcile(ctx)
	m = NewManager(b, store, m.Cfg)
	m.Reconcile(ctx)
	d, err := m.Desired()
	if err != nil {
		t.Fatal(err)
	}
	if len(d.Lists) != 2 || len(d.Lists[1].Domains) != 0 || len(b.writes) != 0 {
		t.Fatalf("native removal did not survive reboot: lists=%v writes=%v", d.Lists, b.writes)
	}
	if err := m.SetDesired(d); err != nil {
		t.Fatalf("saving existing empty VLESS list should work: %v", err)
	}
	d.Lists[1].Domains = []string{"horizon.example"}
	if err := m.SetDesired(d); err != nil {
		t.Fatal(err)
	}
	m.Reconcile(ctx)
	if got := m.Status().VlessRoute; got == nil || !got.GroupPresent || len(got.Routes) != 0 || len(b.saves) != 1 {
		t.Fatalf("adding a domain should not recreate the removed rule: status=%+v saves=%v", got, b.saves)
	}
}

func TestVlessNativeEditWinsAfterVerifiedConfigurationSaveFailed(t *testing.T) {
	ctx := context.Background()
	m, b, store := warpSyncFixture(t)
	m.Reconcile(ctx)
	d, err := m.Desired()
	if err != nil {
		t.Fatal(err)
	}
	d.Lists[1].Domains = []string{"horizon.example"}
	if err := m.SetDesired(d); err != nil {
		t.Fatal(err)
	}
	b.failSave = true
	m.Reconcile(ctx)
	if len(b.saves) != 1 || m.Status().LastError == "" {
		t.Fatalf("expected failed startup save: saves=%d error=%q", len(b.saves), m.Status().LastError)
	}
	b.failSave = false
	b.obs.Groups[vlessGroup] = []string{"native-after-apply.example"}
	writes := len(b.writes)
	m = NewManager(b, store, m.Cfg)
	m.Reconcile(ctx)
	d, err = m.Desired()
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(d.Lists[1].Domains, []string{"native-after-apply.example"}) || len(b.saves) != 1 || len(b.writes) != writes {
		t.Fatalf("the newer native edit must win without a retry write: lists=%v saves=%v writes=%v", d.Lists, b.saves, b.writes)
	}
}

func TestRemovingLastSavedEmptyVlessListPersistsGroupAndRouteDeletion(t *testing.T) {
	for _, iface := range []string{"OpkgTun1", "ISP"} {
		t.Run(iface, func(t *testing.T) {
			ctx := context.Background()
			m, b, store := warpSyncFixture(t)
			m.Reconcile(ctx)
			b.obs.Groups[vlessGroup] = nil
			b.obs.Routes[1].Interface = iface
			m.Reconcile(ctx)
			d, err := m.Desired()
			if err != nil {
				t.Fatal(err)
			}
			if len(d.Lists) != 2 || len(d.Lists[1].Domains) != 0 || len(b.writes) != 0 {
				t.Fatalf("want empty list with its original firmware group: lists=%v writes=%v", d.Lists, b.writes)
			}

			d.Lists = d.Lists[:1]
			if err := m.SetDesired(d); err != nil {
				t.Fatal(err)
			}
			m = NewManager(b, store, m.Cfg)
			m.Reconcile(ctx)
			m.Reconcile(ctx)
			_, exists := b.obs.Groups[vlessGroup]
			if exists || len(b.obs.Routes) != 1 || b.obs.Routes[0].Group != warpGroup || len(b.saves) != 1 {
				t.Fatalf("explicit deletion should remove VLESS from router and save once: groups=%v routes=%v saves=%v", b.obs.Groups, b.obs.Routes, b.saves)
			}
		})
	}
}

func TestVlessKeepsManualRouteMembershipWithoutConfiguredInterface(t *testing.T) {
	ctx := context.Background()
	m, b, store := warpSyncFixture(t)
	m.Reconcile(ctx)
	b.obs.Routes[1].Interface = "ISP"
	m.Reconcile(ctx)

	cfg := m.Cfg
	cfg.Ifaces = maps.Clone(cfg.Ifaces)
	cfg.Ifaces[ModeVless] = ""
	m = NewManager(b, store, cfg)
	m.Reconcile(ctx)
	if !slices.Equal(b.obs.Groups[vlessGroup], []string{"vless.example"}) ||
		len(b.obs.Routes) != 2 || b.obs.Routes[1].Interface != "ISP" || len(b.writes) != 0 {
		t.Fatalf("want native group and membership with no engine binding: groups=%v routes=%v writes=%v", b.obs.Groups, b.obs.Routes, b.writes)
	}
}
