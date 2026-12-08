package api

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"nuxk.dev/horizon/core/internal/plane/keenetic"
	"nuxk.dev/horizon/core/internal/state"
)

func TestHorizonDevicePolicyMigrationRolesAndRestore(t *testing.T) {
	st, err := state.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	const pi = "02:00:00:00:00:01"
	const phone = "02:00:00:00:00:02"
	if err := st.SaveJSON(deviceScopeState, deviceScopePolicy{Mode: "excluded", Selected: []string{pi}}); err != nil {
		t.Fatal(err)
	}
	clients := func(context.Context) ([]keenetic.Client, error) {
		return []keenetic.Client{{ID: pi, Name: "Pi2"}, {ID: phone, Name: "S26"}}, nil
	}
	var active []string
	var legacyMode string
	var fail bool
	legacy := func(_ context.Context, mode string, ids []string) error {
		legacyMode = mode
		active = slices.Clone(ids)
		return nil
	}
	global := func(_ context.Context, ids []string) error {
		active = slices.Clone(ids)
		if fail && slices.Contains(ids, pi) {
			return errors.New("DNS policy not confirmed")
		}
		return nil
	}
	s := NewDeviceScopes(st, clients, legacy)
	s.ConfigureHorizon(global)
	if saved, err := s.HasSavedHorizonPolicy(); err != nil || saved {
		t.Fatalf("legacy settings must not enable the Horizon policy: %v, %v", saved, err)
	}
	handler := NewRouter(Deps{Token: "test-token", Devices: s})
	request := func(method, path, body string, status int, bearer bool) string {
		t.Helper()
		req := httptest.NewRequest(method, "/api/v1"+path, strings.NewReader(body))
		if bearer {
			req.Header.Set("Authorization", "Bearer test-token")
		}
		out := httptest.NewRecorder()
		handler.ServeHTTP(out, req)
		if out.Code != status {
			t.Fatalf("%s %s gave %d, want %d: %s", method, path, out.Code, status, out.Body)
		}
		return out.Body.String()
	}
	selection := func(id string) string { return `{"excluded":["` + id + `"]}` }
	fail = true
	request("GET", "/devices/policy", "", 401, false)
	if body := request("GET", "/devices/policy", "", 200, true); !strings.Contains(body, `"legacy":true`) || !strings.Contains(body, pi) || !strings.Contains(body, phone) {
		t.Fatalf("migration view: %s", body)
	}
	request("PUT", "/devices/policy", selection(pi), 409, true)
	if legacyMode != "excluded" || !slices.Equal(active, []string{pi}) {
		t.Fatalf("legacy state lost after failed migration: %s, %v", legacyMode, active)
	}
	request("PUT", "/devices/policy", `{"excluded":null}`, 400, true)
	request("PUT", "/devices/policy", `{"excluded":["`+phone+`","`+phone+`"]}`, 400, true)
	request("PUT", "/devices/policy", `{"excluded":["02:00:00:00:00:03"]}`, 400, true)
	body := request("PUT", "/devices/policy", selection(phone), 200, true)
	if strings.Contains(body, `"legacy":true`) || !slices.Equal(active, []string{phone}) {
		t.Fatalf("did not commit roles: %s active=%v", body, active)
	}
	request(http.MethodPut, "/nfqws2/devices", `{"mode":"all","selected":[]}`, 409, true)
	request("PUT", "/devices/policy", selection(pi), 409, true)
	if !slices.Equal(active, []string{phone}) {
		t.Fatalf("failed change left a different active policy: %v", active)
	}
	restarted := NewDeviceScopes(st, clients, legacy)
	restarted.ConfigureHorizon(global)
	active = nil
	if err := restarted.Restore(context.Background()); err != nil || !slices.Equal(active, []string{phone}) {
		t.Fatalf("restore global state: %v active=%v", err, active)
	}
	request("PUT", "/devices/policy", `{"excluded":[]}`, 200, true)
	if saved, err := restarted.HasSavedHorizonPolicy(); err != nil || !saved {
		t.Fatalf("empty saved policy must be restored before DNS starts: %v, %v", saved, err)
	}
	active = nil
	if err := restarted.Restore(context.Background()); err != nil || active == nil || len(active) != 0 {
		t.Fatalf("restoring an empty policy must not select legacy mode: %v active=%#v", err, active)
	}
}

func TestHorizonSynchronizesNativeAssignments(t *testing.T) {
	ctx := context.Background()
	st, err := state.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	const pi4 = "02:00:00:00:00:04"
	clients := func(context.Context) ([]keenetic.Client, error) {
		return []keenetic.Client{{ID: pi4, Name: "Pi4"}}, nil
	}
	var native, active []string
	var applied, adopted int
	var failAdopt bool
	s := NewDeviceScopes(st, clients, nil)
	s.ConfigureHorizon(func(_ context.Context, ids []string) error {
		applied++
		native, active = slices.Clone(ids), slices.Clone(ids)
		return nil
	})
	s.ConfigureNativeHorizon(func(context.Context) ([]string, error) { return slices.Clone(native), nil }, func(_ context.Context, ids []string) error {
		adopted++
		active = slices.Clone(ids)
		if failAdopt {
			return errors.New("failed after changing the runtime")
		}
		return nil
	})
	h := NewRouter(Deps{Token: "test-token", Devices: s})
	request := func(method, body string, status int, contains string) {
		t.Helper()
		r := httptest.NewRequest(method, "/api/v1/devices/policy", strings.NewReader(body))
		r.Header.Set("Authorization", "Bearer test-token")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != status || !strings.Contains(w.Body.String(), contains) {
			t.Fatalf("%s: %d %s", method, w.Code, w.Body.String())
		}
	}
	request("PUT", `{"excluded":[]}`, 200, `"excluded":[]`)
	if native == nil || applied != 1 || adopted != 0 {
		t.Fatalf("empty group not configured: %#v %d %d", native, applied, adopted)
	}
	native = []string{pi4}
	request("PUT", `{"excluded":[],"base_excluded":[]}`, 409, "device_policy_changed")
	request("GET", "", 200, `"excluded":["`+pi4+`"]`)
	if applied != 1 || adopted != 1 || !slices.Equal(active, native) {
		t.Fatalf("native move was overwritten or not applied: %v %d %d", active, applied, adopted)
	}
	native = []string{}
	if err := s.Restore(ctx); err != nil {
		t.Fatal(err)
	}
	request("GET", "", 200, `"excluded":[]`)
	if active == nil || len(active) != 0 || applied != 1 || adopted != 2 {
		t.Fatalf("restore overwrote the latest native change: %#v %d %d", active, applied, adopted)
	}
	request("PUT", `{"excluded":["`+pi4+`"],"base_excluded":[]}`, 200, `"excluded":["`+pi4+`"]`)
	request("PUT", `{"excluded":[],"base_excluded":["`+pi4+`"]}`, 200, `"excluded":[]`)
	if native == nil || len(native) != 0 || applied != 3 || adopted != 2 {
		t.Fatalf("Horizon writes are not reflected in the native policy: %#v %d %d", native, applied, adopted)
	}
	failAdopt = true
	native = []string{pi4}
	request("GET", "", 200, "failed after changing the runtime")
	failAdopt = false
	native = []string{}
	request("GET", "", 200, `"excluded":[]`)
	if active == nil || len(active) != 0 || adopted != 4 {
		t.Fatalf("recovering the original native list must repair the runtime: %#v %d", active, adopted)
	}
}

func TestSelectedHorizonMigratesAndLeavesNewClientsDirect(t *testing.T) {
	ctx := context.Background()
	st, err := state.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	const pi2 = "02:00:00:00:00:02"
	const pi4 = "02:00:00:00:00:04"
	const newMAC = "02:00:00:00:00:05"
	if err := st.SaveJSON(horizonDeviceState, horizonDeviceSelection{Excluded: []string{pi2}}); err != nil {
		t.Fatal(err)
	}
	devices := []keenetic.Client{{ID: pi2}, {ID: pi4}}
	s := NewDeviceScopes(st, func(context.Context) ([]keenetic.Client, error) { return devices, nil }, nil)
	var native []string
	var adopted []string
	s.ConfigureSelectedHorizon(func(_ context.Context, selected []string) error { native = slices.Clone(selected); return nil },
		func(context.Context) ([]string, error) { return slices.Clone(native), nil },
		func(_ context.Context, selected []string) error { adopted = slices.Clone(selected); return nil })
	if err := s.Restore(ctx); err != nil || !slices.Equal(native, []string{pi4}) {
		t.Fatalf("migrated native selection %v, error %v", native, err)
	}
	h := NewRouter(Deps{Token: "test-token", Devices: s})
	request := func(method, resource, json, contains string) {
		t.Helper()
		r := httptest.NewRequest(method, "/api/v1"+resource, strings.NewReader(json))
		r.Header.Set("Authorization", "Bearer test-token")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != 200 || !strings.Contains(w.Body.String(), contains) {
			t.Fatalf("%s %s: %d %s", method, resource, w.Code, w.Body.String())
		}
	}
	devices = append(devices, keenetic.Client{ID: newMAC})
	request("GET", "/devices/policy", "", `"excluded":["`+pi2+`","`+newMAC+`"]`)
	request("GET", "/nfqws2/devices", "", `"mode":"selected","selected":["`+pi4+`"]`)
	native = []string{}
	request("GET", "/devices/policy", "", `"excluded":["`+pi2+`","`+pi4+`","`+newMAC+`"]`)
	if adopted == nil || len(adopted) != 0 {
		t.Fatalf("native removal must preserve an empty selection, got %#v", adopted)
	}
	request("PUT", "/devices/policy", `{"excluded":["`+pi2+`","`+newMAC+`"]}`, `"excluded":["`+pi2+`","`+newMAC+`"]`)
	if !slices.Equal(native, []string{pi4}) {
		t.Fatalf("Horizon write selected %v", native)
	}
}

func TestHorizonDevicePolicyLeavesDeniedClientsOutsideSelection(t *testing.T) {
	const permitted = "02:00:00:00:00:01"
	const denied = "02:00:00:00:00:02"
	rc := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"host":[
			{"mac":"` + permitted + `","registered":true,"access":"permit"},
			{"mac":"` + denied + `","registered":true,"access":"deny"}
		]}`))
	}))
	t.Cleanup(rc.Close)
	st, err := state.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	s := NewDeviceScopes(st, keenetic.New(rc.URL).Clients, nil)
	var applied []string
	s.ConfigureSelectedHorizon(func(_ context.Context, selected []string) error {
		applied = slices.Clone(selected)
		return nil
	}, nil, nil)
	h := NewRouter(Deps{Token: "test-token", Devices: s})
	request := func(method, body string) *httptest.ResponseRecorder {
		t.Helper()
		r := httptest.NewRequest(method, "/api/v1/devices/policy", strings.NewReader(body))
		r.Header.Set("Authorization", "Bearer test-token")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w
	}
	initial := request("GET", "")
	saved := request("PUT", `{"excluded":[]}`)
	for _, response := range []*httptest.ResponseRecorder{initial, saved} {
		if response.Code != http.StatusOK || !strings.Contains(response.Body.String(), `"excluded":["`+denied+`"]`) {
			t.Errorf("denied device should stay outside Horizon: %d %s", response.Code, response.Body)
		}
	}
	if !slices.Equal(applied, []string{permitted}) {
		t.Fatalf("Horizon applied selection %v, want only the permitted device", applied)
	}
}
