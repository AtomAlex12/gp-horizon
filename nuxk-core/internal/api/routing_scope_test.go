package api

import (
	"context"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"nuxk.dev/horizon/core/internal/config"
	"nuxk.dev/horizon/core/internal/core"
	"nuxk.dev/horizon/core/internal/engine"
	"nuxk.dev/horizon/core/internal/plane/keenetic"
	"nuxk.dev/horizon/core/internal/state"
)

func TestRoutingScopeRoundTrip(t *testing.T) {
	st, err := state.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	const phone = "02:00:00:00:00:04"
	const direct = "02:00:00:00:00:05"
	var applied []string
	var vpnSuspended, rejectPolicy bool
	path := filepath.Join(t.TempDir(), "nuxk.conf")
	if err := os.WriteFile(path, []byte("# keep\nINFO_EVERY=9\n"), 0600); err != nil {
		t.Fatal(err)
	}
	clients := func(context.Context) ([]keenetic.Client, error) {
		return []keenetic.Client{{ID: phone}, {ID: direct}}, nil
	}
	create := func(mode config.HorizonScope) *DeviceScopes {
		s := NewDeviceScopes(st, clients, func(context.Context, string, []string) error { return nil })
		s.ConfigureSelectedHorizon(func(_ context.Context, ids []string) error {
			if ids != nil && rejectPolicy {
				return errors.New("DNS did not relocate")
			}
			applied = slices.Clone(ids)
			return nil
		}, func(context.Context) ([]string, error) { return applied, nil }, func(context.Context, []string) error { return nil })
		s.ConfigureRoutingScope(mode, func(_ context.Context, global bool, change func() error) error {
			if err := change(); err != nil {
				return err
			}
			vpnSuspended = global
			return nil
		})
		return s
	}
	s := create("")
	if _, err := s.saveHorizon([]string{phone}); err != nil {
		t.Fatal(err)
	}
	applied = []string{phone}
	ctl := core.NewController(engine.NewRegistry(), nil, nil, "test")
	request := func(method, endpoint, body string, status int) string {
		t.Helper()
		h := NewRouter(Deps{Devices: s, Ctl: ctl, ConfigPath: path, Token: "scope-token"})
		w := do(h, method, "/api/v1"+endpoint, body, "192.168.1.5:5000", "scope-token")
		if w.Code != status {
			t.Fatalf("%s %s gave %d, want %d: %s", method, endpoint, w.Code, status, w.Body)
		}
		return w.Body.String()
	}
	if got := request(http.MethodGet, "/settings", "", 200); !strings.Contains(got, `"horizon_scope":"policy"`) {
		t.Fatal(got)
	}
	request(http.MethodPut, "/settings", `{"horizon_scope":"other"}`, 400)
	request(http.MethodPut, "/settings", `{"horizon_scope":"global"}`, 200)
	if applied != nil || !vpnSuspended {
		t.Fatalf("global mode did not suspend assignments: %v, %v", applied, vpnSuspended)
	}
	cfg, err := config.Load(path)
	if err != nil || cfg.HorizonScope != config.ScopeGlobal || cfg.Polling().InfoEverySec != 9 {
		t.Fatalf("settings did not survive reload: %v / %v / %v", cfg.HorizonScope, cfg.Polling(), err)
	}
	s = create(cfg.HorizonScope)
	if err := s.Restore(ctx); err != nil || applied != nil {
		t.Fatalf("global mode did not survive restart: %v / %v", applied, err)
	}
	request(http.MethodPut, "/devices/policy", `{"excluded":[]}`, 409)
	rejectPolicy = true
	request(http.MethodPut, "/settings", `{"horizon_scope":"policy"}`, 409)
	cfg, err = config.Load(path)
	if err != nil || cfg.HorizonScope != config.ScopeGlobal || applied != nil || !vpnSuspended {
		t.Fatalf("failed transition left changed mode: %v / %v / %v / %v", cfg.HorizonScope, applied, vpnSuspended, err)
	}
	rejectPolicy = false
	request(http.MethodPut, "/settings", `{"horizon_scope":"policy"}`, 200)
	if !slices.Equal(applied, []string{phone}) || vpnSuspended {
		t.Fatalf("previous selection was lost: %v / %v", applied, vpnSuspended)
	}

	// Kill between detaching native assignments and writing the config.
	before, err := s.loadHorizon()
	if err != nil {
		t.Fatal(err)
	}
	if err := st.SaveJSON(routingScopeTransitionState, routingScopeTransition{To: config.ScopeGlobal, Before: before}); err != nil {
		t.Fatal(err)
	}
	applied, vpnSuspended = []string{}, true
	s = create(config.ScopePolicy)
	if err := s.Restore(ctx); err != nil || !slices.Equal(applied, []string{phone}) || vpnSuspended {
		t.Fatalf("restart interpreted a partial change as a native edit: %v / %v / %v", applied, vpnSuspended, err)
	}

	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(path, 0700); err != nil {
		t.Fatal(err)
	}
	request(http.MethodPut, "/settings", `{"horizon_scope":"global"}`, 409)
	if !slices.Equal(applied, []string{phone}) || vpnSuspended {
		t.Fatalf("config write failure left different assignments: %v / %v", applied, vpnSuspended)
	}
}

func TestInferredGlobalScopeRefusesDeviceAssignmentsBeforeFirstSave(t *testing.T) {
	st, err := state.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	s := NewDeviceScopes(st, func(context.Context) ([]keenetic.Client, error) {
		return []keenetic.Client{{ID: "02:00:00:00:00:01"}}, nil
	}, func(context.Context, string, []string) error { t.Fatal("rewrote legacy NFQWS scope"); return nil })
	s.ConfigureHorizon(func(context.Context, []string) error {
		t.Fatal("created a native policy in inferred global mode")
		return nil
	})
	s.ConfigureRoutingScope("", func(_ context.Context, _ bool, apply func() error) error { return apply() })
	handler := NewRouter(Deps{Devices: s, Token: "scope-fixture"})
	req := func(method, endpoint, body string) string {
		t.Helper()
		return do(handler, method, endpoint, body, "192.168.1.5:5000", "scope-fixture").Body.String()
	}
	observed := req(http.MethodGet, "/api/v1/devices/policy", "")
	if !strings.Contains(observed, `"global":true`) || !strings.Contains(observed, `"devices":[]`) {
		t.Fatalf("assignment controls should be unavailable: %s", observed)
	}
	for _, spec := range []struct{ endpoint, body string }{
		{"/api/v1/devices/policy", `{"excluded":[]}`},
		{"/api/v1/nfqws2/devices", `{"mode":"all","selected":[]}`},
	} {
		if got := req(http.MethodPut, spec.endpoint, spec.body); !strings.Contains(got, `"code":"global_routing"`) {
			t.Fatalf("mode gate missing for %s: %s", spec.endpoint, got)
		}
	}
}
