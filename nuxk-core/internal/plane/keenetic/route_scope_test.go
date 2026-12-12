package keenetic

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"testing"

	"nuxk.dev/horizon/core/internal/plane"
	"nuxk.dev/horizon/core/internal/state"
)

type routeScopeFirmware struct {
	global, policy []plane.Route
	changes        []string
	unsupported    bool
	rejectAdd      string
	ignoreAdd      string
	permits        map[string]bool
	failSave       bool
	description    string
	nonGlobal      string
	interfaces     map[string]map[string]string
}

func routeScopeBackend(t *testing.T, fw *routeScopeFirmware) *Backend {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(fw.serve))
	t.Cleanup(srv.Close)
	return New(srv.URL)
}

func (f *routeScopeFirmware) serve(w http.ResponseWriter, r *http.Request) {
	reply := func(v any) { _ = json.NewEncoder(w).Encode(v) }
	switch r.URL.Path {
	case "/rci/show/version":
		reply(map[string]string{"release": "5.02.C.0.0-2"})
	case "/rci/object-group/fqdn":
		reply(map[string]any{})
	case "/rci/show/interface":
		if f.interfaces == nil {
			reply(map[string]any{})
		} else {
			reply(f.interfaces)
		}
	case "/rci/dns-proxy":
		reply(rciDNSProxy{Route: f.global})
	case "/rci/ip/policy":
		permits := []map[string]any{{"interface": "ISP", "enabled": true}}
		for name, enabled := range f.permits {
			permits = append(permits, map[string]any{"interface": name, "enabled": enabled, "no": !enabled})
		}
		reply(map[string]any{"PolicyNuxk": map[string]any{"permit": permits, "description": f.description}})
	case "/rci/ip/policy/PolicyNuxk/dns-proxy/route":
		if f.unsupported {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		reply(append([]plane.Route{}, f.policy...))
	case "/rci/":
		var request struct {
			Parse string `json:"parse"`
			DNS   struct {
				Route *struct {
					plane.Route
					No bool `json:"no"`
				} `json:"route"`
			} `json:"dns-proxy"`
			IP struct {
				Policy map[string]struct {
					DNS struct {
						Route *struct {
							plane.Route
							No bool `json:"no"`
						} `json:"route"`
					} `json:"dns-proxy"`
				} `json:"policy"`
			} `json:"ip"`
		}
		if r.Method != http.MethodPost || json.NewDecoder(r.Body).Decode(&request) != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if request.Parse != "" {
			if request.Parse == "system configuration save" {
				f.changes = append(f.changes, "save")
				if f.failSave {
					reply(map[string]string{"status": "error", "message": "save refused"})
				} else {
					reply(map[string]string{"status": "ok"})
				}
				return
			}
			fields := strings.Fields(request.Parse)
			if len(fields) < 6 || !slices.Equal(fields[:3], []string{"ip", "policy", "PolicyNuxk"}) {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			name := fields[len(fields)-1]
			enable := fields[3] != "no"
			sign := "-"
			if enable {
				sign = "+"
			}
			f.changes = append(f.changes, "permit"+sign+name)
			if enable && name == f.nonGlobal {
				reply(map[string]string{"status": "error", "message": "no such global interface: " + name})
				return
			}
			if f.permits == nil {
				f.permits = make(map[string]bool)
			}
			f.permits[name] = enable
			reply(map[string]string{"status": "ok"})
			return
		}
		routes, name, change := &f.global, "global", request.DNS.Route
		if req, scoped := request.IP.Policy["PolicyNuxk"]; scoped {
			routes, name, change = &f.policy, "policy", req.DNS.Route
		}
		if change == nil || change.Group == "" || change.Interface == "" {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		action := "+"
		if change.No {
			action = "-"
		}
		f.changes = append(f.changes, name+action+change.Group)
		if !change.No && name == "policy" && change.Group == f.rejectAdd {
			reply(map[string]string{"status": "error", "message": "scoped route refused"})
			return
		}
		if !change.No && name == "policy" && change.Group == f.ignoreAdd {
			reply(map[string]string{"status": "ok"})
			return
		}
		*routes = slices.DeleteFunc(*routes, func(existing plane.Route) bool {
			return existing.Group == change.Group && existing.Interface == change.Interface
		})
		if !change.No {
			*routes = append(*routes, change.Route)
		}
		reply(map[string]string{"status": "ok"})
	default:
		w.WriteHeader(http.StatusNotFound)
	}
}

func TestHorizonRoutePolicyMovesOwnedRoutesAndKeepsForeignRoutes(t *testing.T) {
	warp := plane.Route{Group: "nuxk-warp", Interface: "OpkgTun0", Auto: true}
	vless := plane.Route{Group: "nuxk-vless", Interface: "OpkgTun1"}
	user := plane.Route{Group: "user", Interface: "Wireguard0"}
	userScoped := plane.Route{Group: "user-policy", Interface: "Wireguard0"}
	fw := &routeScopeFirmware{global: []plane.Route{warp, vless, user}, policy: []plane.Route{userScoped}}
	backend := routeScopeBackend(t, fw)
	ctx := context.Background()

	if err := backend.SetHorizonRoutePolicy(ctx, true); err != nil {
		t.Fatal(err)
	}
	if want := []string{"global-nuxk-warp", "global-nuxk-vless", "permit+OpkgTun0", "permit+OpkgTun1", "policy+nuxk-warp", "policy+nuxk-vless"}; !reflect.DeepEqual(fw.changes, want) {
		t.Fatalf("migration writes: %v, want %v", fw.changes, want)
	}
	if !reflect.DeepEqual(fw.global, []plane.Route{user}) || !reflect.DeepEqual(fw.policy, []plane.Route{userScoped, warp, vless}) {
		t.Fatalf("unexpected router state: global=%+v scoped=%+v", fw.global, fw.policy)
	}
	obs, err := backend.Observe(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(obs.Routes, warp) || !slices.Contains(obs.Routes, user) || !slices.Contains(obs.Routes, userScoped) {
		t.Fatalf("combined route view: %+v", obs.Routes)
	}
	if err := backend.SetHorizonRoutePolicy(ctx, true); err != nil || len(fw.changes) != 6 {
		t.Fatalf("second migration: %v, writes: %v", err, fw.changes)
	}
	if err := backend.Apply(ctx, plane.Op{Kind: plane.OpDelRoute, Group: vless.Group, Interface: vless.Interface}); err != nil {
		t.Fatal(err)
	}
	if err := backend.Apply(ctx, plane.Op{Kind: plane.OpAddRoute, Group: vless.Group, Interface: vless.Interface, Block: true}); err != nil {
		t.Fatal(err)
	}
	if want := []string{"policy-nuxk-vless", "permit-OpkgTun1", "permit+OpkgTun1", "policy+nuxk-vless"}; !reflect.DeepEqual(fw.changes[6:], want) {
		t.Fatalf("scoped Apply wrote to wrong table: %v", fw.changes)
	}
	if err := backend.SetHorizonRoutePolicy(ctx, false); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(fw.global, []plane.Route{user, warp, vless}) || !reflect.DeepEqual(fw.policy, []plane.Route{userScoped}) {
		t.Fatalf("rollback to legacy: global=%+v scoped=%+v", fw.global, fw.policy)
	}
	if fw.permits[warp.Interface] || fw.permits[vless.Interface] {
		t.Fatalf("owned permits left after legacy restore: %v", fw.permits)
	}
}

func TestGlobalScopeFindsScopedRoutesAfterRestart(t *testing.T) {
	warp := plane.Route{Group: "nuxk-warp", Interface: "OpkgTun0", Auto: true}
	vless := plane.Route{Group: "nuxk-vless", Interface: "OpkgTun1"}
	ctx := context.Background()
	fw := &routeScopeFirmware{policy: []plane.Route{warp, vless}, description: "Horizon"}
	backend := routeScopeBackend(t, fw)
	backend.AwaitHorizonRouteScope()
	if _, err := backend.tunnelPPEInterfaces(ctx); err != errRouteScopePending {
		t.Fatalf("FastNAT read an unconfirmed table: %v", err)
	}
	if err := backend.CheckHorizonPolicyRemoval(ctx); err != nil {
		t.Fatal(err)
	}
	if err := backend.SetHorizonRoutePolicy(ctx, false); err != nil {
		t.Fatal(err)
	}
	routes, policy, err := backend.observeRoutes(ctx)
	if err != nil || policy != plane.KeeneticDefaultPolicy || !slices.Equal(routes, []plane.Route{warp, vless}) || len(fw.policy) != 0 {
		t.Fatalf("global table: %+v / %q / %+v / %v", routes, policy, fw.policy, err)
	}
	ifaces, err := backend.tunnelPPEInterfaces(ctx)
	if err != nil || !slices.Equal(ifaces, []string{"opkgtun0", "opkgtun1"}) {
		t.Fatalf("active FastNAT exclusions lost after transition: %v / %v", ifaces, err)
	}
	fw.policy = []plane.Route{{Group: "foreign", Interface: "OpkgTun2"}}
	if err := backend.CheckHorizonPolicyRemoval(ctx); err == nil {
		t.Fatal("foreign scoped route would be deleted")
	}
	fw.policy = nil
	fw.permits = map[string]bool{"Wireguard8": true}
	if err := backend.CheckHorizonPolicyRemoval(ctx); err == nil {
		t.Fatal("an unrelated native tunnel permit would be deleted")
	}
}

func TestHorizonRoutePolicyKeepsForeignPermitsAndRestoresOwnedAfterRestart(t *testing.T) {
	ctx := context.Background()
	warp := plane.Route{Group: "nuxk-warp", Interface: "OpkgTun0", Auto: true}
	vless := plane.Route{Group: "nuxk-vless", Interface: "OpkgTun1", Auto: true}
	foreign := plane.Route{Group: "user", Interface: "OpkgTun0", Auto: true}
	fw := &routeScopeFirmware{global: []plane.Route{warp, vless}, permits: map[string]bool{vless.Interface: true}}
	store, err := state.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	backend := routeScopeBackend(t, fw)
	backend.ConfigureHorizonRoutePermits(store, "")
	if err := backend.SetHorizonRoutePolicy(ctx, true); err != nil {
		t.Fatal(err)
	}
	restarted := routeScopeBackend(t, fw)
	restarted.ConfigureHorizonRoutePermits(store, "")
	if err := restarted.SetHorizonRoutePolicy(ctx, true); err != nil {
		t.Fatal(err)
	}
	// A user's scoped route requires the permit after the Horizon route goes.
	fw.policy = append(fw.policy, foreign)
	for _, entry := range []plane.Route{warp, vless} {
		if err := restarted.Apply(ctx, plane.Op{Kind: plane.OpDelRoute, Group: entry.Group, Interface: entry.Interface}); err != nil {
			t.Fatal(err)
		}
	}
	if !fw.permits[warp.Interface] || !fw.permits[vless.Interface] {
		t.Fatalf("removed an active foreign permit: %v", fw.permits)
	}
	fw.policy = nil
	if err := restarted.SetHorizonRoutePolicy(ctx, true); err != nil {
		t.Fatal(err)
	}
	if fw.permits[warp.Interface] || !fw.permits[vless.Interface] {
		t.Fatalf("restart lost permit ownership: %v", fw.permits)
	}
}

func TestHorizonRoutePolicyWireguardOwnership(t *testing.T) {
	for _, tc := range []struct {
		name, configured, kind, description string
		allowed                             bool
	}{
		{name: "manually dedicated", configured: "Wireguard0", kind: "Wireguard", allowed: true},
		{name: "foreign interface", configured: "Wireguard1", kind: "Wireguard"},
		{name: "wrong interface type", configured: "Wireguard0", kind: "Bridge"},
		{name: "managed interface", kind: "Wireguard", description: "Horizon-WARP-Managed", allowed: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			warp := plane.Route{Group: "nuxk-warp", Interface: "Wireguard0", Auto: true}
			fw := &routeScopeFirmware{
				global: []plane.Route{warp},
				interfaces: map[string]map[string]string{
					"Wireguard0": {"interface-name": "Wireguard0", "type": tc.kind, "description": tc.description},
				},
			}
			backend := routeScopeBackend(t, fw)
			backend.ConfigureHorizonRoutePermits(nil, tc.configured)
			err := backend.SetHorizonRoutePolicy(ctx, true)
			if !tc.allowed {
				if err == nil || !strings.Contains(err.Error(), "не владеет разрешением") || len(fw.changes) != 0 {
					t.Fatalf("unowned interface was not refused before writes: err=%v, writes=%v", err, fw.changes)
				}
				return
			}
			if err != nil || !slices.Equal(fw.policy, []plane.Route{warp}) || !fw.permits["Wireguard0"] {
				t.Fatalf("could not move the WARP route: err=%v, scoped=%v, permits=%v", err, fw.policy, fw.permits)
			}
			if err := backend.SetHorizonRoutePolicy(ctx, false); err != nil ||
				!slices.Equal(fw.global, []plane.Route{warp}) || fw.permits["Wireguard0"] {
				t.Fatalf("could not restore the WARP route: err=%v, global=%v, permits=%v", err, fw.global, fw.permits)
			}
		})
	}
}

func TestHorizonRoutePolicyRestoresWithoutTakingOverManuallyChangedTarget(t *testing.T) {
	ctx := context.Background()
	warp := plane.Route{Group: "nuxk-warp", Interface: "Unmanaged", Auto: true}
	user := plane.Route{Group: "user", Interface: "ISP", Auto: true}
	fw := &routeScopeFirmware{global: []plane.Route{user}, policy: []plane.Route{warp}}
	backend := routeScopeBackend(t, fw)
	if err := backend.SetHorizonRoutePolicy(ctx, true); err != nil || len(fw.changes) != 0 {
		t.Fatalf("restore tried to take over an already placed WARP rule: err=%v, writes=%v", err, fw.changes)
	}
	op := plane.Op{Kind: plane.OpAddRoute, Group: "nuxk-vless", Interface: "OpkgTun1"}
	if err := backend.Apply(ctx, op); err != nil || !slices.Contains(fw.policy, warp) || !slices.Equal(fw.global, []plane.Route{user}) {
		t.Fatalf("foreign target affected a separate managed route: err=%v, global=%v, scoped=%v", err, fw.global, fw.policy)
	}
	if !slices.Equal(fw.changes, []string{"permit+OpkgTun1", "policy+nuxk-vless"}) {
		t.Fatalf("separate route edited unrelated permission or route: %v", fw.changes)
	}
}

func TestSaveWarpConfigurationRequiresScopeAndChecksRCIStatus(t *testing.T) {
	ctx := context.Background()
	fw := &routeScopeFirmware{failSave: true}
	backend := routeScopeBackend(t, fw)
	if err := backend.SaveWarpConfiguration(ctx); err == nil || len(fw.changes) != 0 {
		t.Fatalf("attempted an unscoped save: err=%v, writes=%v", err, fw.changes)
	}
	if err := backend.SetHorizonRoutePolicy(ctx, true); err != nil {
		t.Fatal(err)
	}
	if err := backend.SaveWarpConfiguration(ctx); err == nil || !strings.Contains(err.Error(), "save refused") {
		t.Fatalf("RCI rejected save without returning its error: %v", err)
	}
	fw.failSave = false
	if err := backend.SaveWarpConfiguration(ctx); err != nil || !slices.Equal(fw.changes, []string{"save", "save"}) {
		t.Fatalf("wrong save command or retries: err=%v, writes=%v", err, fw.changes)
	}
}

func TestWireGuardPermitReportsKeeneticGlobalInterfaceRequirement(t *testing.T) {
	fw := &routeScopeFirmware{nonGlobal: "Wireguard0"}
	backend := routeScopeBackend(t, fw)
	attempted, err := backend.setRoutePermit(t.Context(), "Wireguard0", true)
	if !attempted || err == nil || !strings.Contains(err.Error(), "«Использовать для выхода в интернет»") ||
		!strings.Contains(err.Error(), "no such global interface: Wireguard0") || fw.permits["Wireguard0"] {
		t.Fatalf("non-global permit must preserve the native refusal and explain the requirement: attempted=%v, err=%v, permits=%v", attempted, err, fw.permits)
	}
}

func TestSaveNativeWarpConfigurationWorksWithoutHorizonPolicy(t *testing.T) {
	fw := &routeScopeFirmware{failSave: true}
	backend := routeScopeBackend(t, fw)
	if err := backend.SaveNativeWarpConfiguration(t.Context()); err == nil || !strings.Contains(err.Error(), "save refused") {
		t.Fatalf("RCI rejected save without returning its error: %v", err)
	}
	fw.failSave = false
	if err := backend.SaveNativeWarpConfiguration(t.Context()); err != nil || !slices.Equal(fw.changes, []string{"save", "save"}) {
		t.Fatalf("wrong save command or retries: err=%v, writes=%v", err, fw.changes)
	}
}

func TestHorizonRoutePolicyRefusesUnsupportedFirmwareBeforeWriting(t *testing.T) {
	fw := &routeScopeFirmware{unsupported: true, global: []plane.Route{{Group: "nuxk-warp", Interface: "OpkgTun0"}}}
	backend := routeScopeBackend(t, fw)
	ctx := context.Background()

	if err := backend.SetHorizonRoutePolicy(ctx, true); err == nil || len(fw.changes) != 0 {
		t.Fatalf("unsupported selection: %v, writes: %v", err, fw.changes)
	}
	if err := backend.CheckHorizonRoutePolicy(ctx); err == nil || len(fw.changes) != 0 {
		t.Fatalf("unsupported firmware check: %v, writes: %v", err, fw.changes)
	}
	if err := backend.Apply(ctx, plane.Op{Kind: plane.OpAddRoute, Group: "nuxk-vless", Interface: "OpkgTun1"}); err != nil {
		t.Fatalf("legacy Apply: %v", err)
	}
	if want := []string{"global+nuxk-vless"}; !reflect.DeepEqual(fw.changes, want) {
		t.Fatalf("legacy writes: %v", fw.changes)
	}
}

func TestHorizonRoutePolicyRestoresGlobalRoutesIfScopedWriteFails(t *testing.T) {
	warp := plane.Route{Group: "nuxk-warp", Interface: "OpkgTun0", Auto: true}
	vless := plane.Route{Group: "nuxk-vless", Interface: "OpkgTun1"}
	for _, tt := range []struct {
		name        string
		reject, nop string
	}{
		{name: "RCI error", reject: vless.Group},
		{name: "RCI acknowledgement without route", nop: vless.Group},
	} {
		t.Run(tt.name, func(t *testing.T) {
			fw := &routeScopeFirmware{global: []plane.Route{warp, vless}, rejectAdd: tt.reject, ignoreAdd: tt.nop}
			backend := routeScopeBackend(t, fw)
			if err := backend.SetHorizonRoutePolicy(context.Background(), true); err == nil {
				t.Fatal("expected scoped application error")
			}
			if len(fw.policy) != 0 || len(fw.global) != 2 || !slices.Contains(fw.global, warp) || !slices.Contains(fw.global, vless) {
				t.Fatalf("failed transaction left changed routes: global=%+v scoped=%+v", fw.global, fw.policy)
			}
			if fw.permits[warp.Interface] || fw.permits[vless.Interface] {
				t.Fatalf("rollback left new tunnel permits: %v", fw.permits)
			}
		})
	}
}
