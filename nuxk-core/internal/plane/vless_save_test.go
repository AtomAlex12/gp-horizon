package plane

import (
	"context"
	"slices"
	"testing"
)

func TestScopedVlessReplacementSavesOnlyAfterCompleteAndRetriesAfterRestart(t *testing.T) {
	ctx := context.Background()
	m, b, store := warpSyncFixture(t)
	m.Reconcile(ctx)
	d, err := m.Desired()
	if err != nil {
		t.Fatal(err)
	}
	d.Lists[1].Domains = []string{"replacement.example"}
	if err := m.SetDesired(d); err != nil {
		t.Fatal(err)
	}

	b.failOp = OpDelDomains
	m.Reconcile(ctx)
	if len(b.saves) != 0 || m.Status().LastError == "" {
		t.Fatalf("partial replacement: saves=%d error=%q", len(b.saves), m.Status().LastError)
	}
	b.failOp = ""
	b.failSave = true
	m.Reconcile(ctx)
	if len(b.vlessAtSave) != 1 || !slices.Equal(b.vlessAtSave[0], d.Lists[1].Domains) || m.Status().LastError == "" {
		t.Fatalf("failed save after complete replacement: saved=%v error=%q", b.vlessAtSave, m.Status().LastError)
	}

	writes := len(b.writes)
	b.failSave = false
	m = NewManager(b, store, m.Cfg)
	m.Reconcile(ctx)
	m.Reconcile(ctx)
	if len(b.vlessAtSave) != 2 || !slices.Equal(b.vlessAtSave[1], d.Lists[1].Domains) || len(b.writes) != writes || m.Status().LastError != "" {
		t.Fatalf("save retry should not rewrite or repeat: saved=%v writes=%v error=%q", b.vlessAtSave, b.writes, m.Status().LastError)
	}
}

func TestScopedWarpAndVlessChangesShareOneSave(t *testing.T) {
	ctx := context.Background()
	m, b, _ := warpSyncFixture(t)
	m.Reconcile(ctx)
	d, err := m.Desired()
	if err != nil {
		t.Fatal(err)
	}
	d.Lists[0].Domains = []string{"warp-new.example"}
	d.Lists[1].Domains = []string{"vless-new.example"}
	if err := m.SetDesired(d); err != nil {
		t.Fatal(err)
	}
	m.Reconcile(ctx)
	m.Reconcile(ctx)
	if len(b.saves) != 1 || !slices.Equal(b.saves[0].Domains, d.Lists[0].Domains) || !slices.Equal(b.vlessAtSave[0], d.Lists[1].Domains) {
		t.Fatalf("want one save after both updates: WARP=%v VLESS=%v", b.saves, b.vlessAtSave)
	}
}

func TestUnscopedVlessReplacementPreservesSaveBehavior(t *testing.T) {
	ctx := context.Background()
	m, b, _ := warpSyncFixture(t)
	b.obs.WarpPolicy = ""
	b.obs.Groups["nuxk-vless"] = []string{"old.example"}
	m.Reconcile(ctx)
	if !slices.Equal(b.obs.Groups["nuxk-vless"], []string{"vless.example"}) || len(b.saves) != 0 {
		t.Fatalf("want reapply without save outside scope: groups=%v saves=%v", b.obs.Groups, b.saves)
	}
}

func TestScopedVlessRouteChangeSavesWithoutWarp(t *testing.T) {
	ctx := context.Background()
	m, b, _ := warpSyncFixture(t)
	delete(b.obs.Groups, warpGroup)
	b.obs.Routes = b.obs.Routes[1:]
	d := Desired{Lists: []List{{Name: "VLESS", Mode: ModeVless, Domains: []string{"vless.example"}}}}
	if err := m.SetDesired(d); err != nil {
		t.Fatal(err)
	}
	m.Reconcile(ctx)
	d.OnDown = OnDownBlock
	if err := m.SetDesired(d); err != nil {
		t.Fatal(err)
	}
	m.Reconcile(ctx)
	m.Reconcile(ctx)
	if len(b.saves) != 1 || len(b.obs.Routes) != 1 || b.obs.Routes[0].Auto || m.Status().LastError != "" {
		t.Fatalf("want one save after VLESS route change: saves=%d routes=%v error=%q", len(b.saves), b.obs.Routes, m.Status().LastError)
	}
}

func TestScopedVlessAdoptsNativeMembershipAndAutoWithoutNewFlashSave(t *testing.T) {
	ctx := context.Background()
	m, b, store := warpSyncFixture(t)
	m.Reconcile(ctx)
	b.obs.Groups[vlessGroup] = []string{"native.example"}
	b.obs.Routes[1].Auto = false
	m = NewManager(b, store, m.Cfg)
	m.Reconcile(ctx)
	m.Reconcile(ctx)
	d, err := m.Desired()
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(d.Lists[0].Domains, []string{"before.example"}) || !slices.Equal(d.Lists[1].Domains, []string{"native.example"}) ||
		d.OnDown != OnDownDirect || b.obs.Routes[1].Auto || len(b.saves) != 0 || len(b.writes) != 0 {
		t.Fatalf("want native VLESS membership and auto without touching WARP: lists=%v routes=%v saves=%v writes=%v", d.Lists, b.obs.Routes, b.saves, b.writes)
	}
}

func TestScopedWarpSwitchDefersSaveUntilVlessReplacementIsComplete(t *testing.T) {
	ctx := context.Background()
	m, b, _ := warpSyncFixture(t)
	m.Reconcile(ctx)
	d, err := m.Desired()
	if err != nil {
		t.Fatal(err)
	}
	d.Lists[1].Domains = []string{"replacement.example"}
	if err := m.SetDesired(d); err != nil {
		t.Fatal(err)
	}
	b.failOp = OpDelDomains
	m.Reconcile(ctx)
	if !slices.Equal(b.obs.Groups[vlessGroup], []string{"replacement.example", "vless.example"}) {
		t.Fatalf("want partially replaced VLESS membership: %v", b.obs.Groups[vlessGroup])
	}
	if err := m.SwitchWarp(ctx, WarpAWG, "opkgtun0",
		func(prepare, bind, _ func(context.Context) error, commit func() error) error {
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
	if len(b.saves) != 0 {
		t.Fatalf("WARP switch persisted a partial VLESS replacement: %v", b.vlessAtSave)
	}
	b.failOp = ""
	m.Reconcile(ctx)
	m.Reconcile(ctx)
	if len(b.saves) != 1 || !slices.Equal(b.vlessAtSave[0], d.Lists[1].Domains) ||
		len(b.saves[0].Routes) != 1 || b.saves[0].Routes[0].Interface != "Wireguard0" {
		t.Fatalf("want one save after both changes complete: WARP=%v VLESS=%v", b.saves, b.vlessAtSave)
	}
}

func TestScopedVlessSaveWaitsForIncompleteWarpReconcile(t *testing.T) {
	ctx := context.Background()
	m, b, _ := warpSyncFixture(t)
	m.Reconcile(ctx)
	d, err := m.Desired()
	if err != nil {
		t.Fatal(err)
	}
	d.Lists[0].Domains = []string{"warp-new.example"}
	if err := m.SetDesired(d); err != nil {
		t.Fatal(err)
	}
	b.failOp = OpDelDomains
	m.Reconcile(ctx)
	b.failOp = ""
	b.obs.Interfaces["OpkgTun0"] = false
	d.Lists[1].Domains = []string{"vless-new.example"}
	if err := m.SetDesired(d); err != nil {
		t.Fatal(err)
	}
	m.Reconcile(ctx)
	if len(b.saves) != 0 || !slices.Equal(b.obs.Groups[vlessGroup], d.Lists[1].Domains) {
		t.Fatalf("completed VLESS change must wait to save: groups=%v saves=%v", b.obs.Groups, b.saves)
	}
	b.obs.Interfaces["OpkgTun0"] = true
	m.Reconcile(ctx)
	m.Reconcile(ctx)
	if len(b.saves) != 1 || !slices.Equal(b.saves[0].Domains, d.Lists[0].Domains) ||
		!slices.Equal(b.vlessAtSave[0], d.Lists[1].Domains) {
		t.Fatalf("want one save after both changes complete: WARP=%v VLESS=%v", b.saves, b.vlessAtSave)
	}
}
