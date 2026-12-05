package api

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"nuxk.dev/horizon/core/internal/plane/keenetic"
	"nuxk.dev/horizon/core/internal/state"
)

func TestDeviceScopeRoutesSharePersistedPolicy(t *testing.T) {
	st, err := state.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	const laptop = "02:00:00:00:00:01"
	const hopper = "02:00:00:00:00:02"
	clients := func(context.Context) ([]keenetic.Client, error) {
		return []keenetic.Client{
			{ID: laptop, Name: "Laptop", IPv4: "192.168.1.15"},
			{ID: hopper, Name: "Hopper", IPv4: "192.168.1.200"},
		}, nil
	}
	var applied []deviceScopePolicy
	simulated := func(_ context.Context, mode string, ids []string) error {
		if mode == "selected" {
			return errors.New("test failure")
		}
		applied = append(applied, deviceScopePolicy{Mode: mode, Selected: ids})
		return nil
	}
	handler := NewRouter(Deps{Token: "test-token", Devices: NewDeviceScopes(st, clients, simulated)})
	request := func(h http.Handler, method, bearer, body string, status int) string {
		t.Helper()
		req := httptest.NewRequest(method, "/api/v1/nfqws2/devices", strings.NewReader(body))
		if bearer != "" {
			req.Header.Set("Authorization", "Bearer "+bearer)
		}
		out := httptest.NewRecorder()
		h.ServeHTTP(out, req)
		if out.Code != status {
			t.Fatalf("%s status %d, want %d: %s", method, out.Code, status, out.Body)
		}
		return out.Body.String()
	}
	request(handler, "GET", "", "", 401)
	if body := request(handler, "GET", "test-token", "", 200); !strings.Contains(body, `"mode":"all","selected":[]`) ||
		!strings.Contains(body, `"ipv4":"192.168.1.200"`) {
		t.Fatalf("unexpected default data: %s", body)
	}
	request(handler, "PUT", "test-token", `{"mode":"excluded","selected":["`+hopper+`"]}`, 200)
	request(handler, "PUT", "test-token", `{"mode":"selected","selected":["`+laptop+`"]}`, 409)
	request(handler, "PUT", "test-token", `{"mode":"excluded"}`, 400)
	request(handler, "PUT", "test-token", `{"mode":"excluded","selected":null}`, 400)
	request(handler, "PUT", "test-token", `{"mode":"excluded","selected":["02:00:00:00:00:03"]}`, 400)
	request(handler, "PUT", "test-token", `{"mode":"excluded","selected":["`+hopper+`"]} {}`, 400)

	otherView := NewRouter(Deps{Token: "other-token", Devices: NewDeviceScopes(st, clients, simulated)})
	body := request(otherView, "GET", "other-token", "", 200)
	if !strings.Contains(body, `"mode":"excluded","selected":["`+hopper+`"]`) ||
		!reflect.DeepEqual(applied, []deviceScopePolicy{{Mode: "excluded", Selected: []string{hopper}}}) {
		t.Fatalf("saved=%s applied=%+v", body, applied)
	}
}

func TestDeviceScopeRestoresPriorChoiceAndCanRetry(t *testing.T) {
	st, err := state.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	const hopper = "02:00:00:00:00:02"
	if err := st.SaveJSON(deviceScopeState, deviceScopePolicy{Mode: "excluded", Selected: []string{hopper}}); err != nil {
		t.Fatal(err)
	}
	clients := func(context.Context) ([]keenetic.Client, error) {
		return []keenetic.Client{{ID: hopper, Name: "Hopper"}}, nil
	}
	attempts := 0
	s := NewDeviceScopes(st, clients, func(_ context.Context, mode string, ids []string) error {
		if mode != "excluded" || !reflect.DeepEqual(ids, []string{hopper}) {
			t.Fatalf("unexpected scope: %s %v", mode, ids)
		}
		attempts++
		if attempts == 1 {
			return errors.New("router unavailable on start")
		}
		return nil
	})
	if err := s.Restore(context.Background()); err == nil {
		t.Fatal("expected restoration error")
	}
	h := NewRouter(Deps{Token: "test-token", Devices: s})
	get := httptest.NewRecorder()
	getReq := httptest.NewRequest("GET", "/api/v1/nfqws2/devices", nil)
	getReq.Header.Set("Authorization", "Bearer test-token")
	h.ServeHTTP(get, getReq)
	if get.Code != 200 || !strings.Contains(get.Body.String(), "router unavailable on start") {
		t.Fatalf("GET %d %s", get.Code, get.Body)
	}
	put := httptest.NewRecorder()
	putReq := httptest.NewRequest("PUT", "/api/v1/nfqws2/devices",
		strings.NewReader(`{"mode":"excluded","selected":["`+hopper+`"]}`))
	putReq.Header.Set("Authorization", "Bearer test-token")
	h.ServeHTTP(put, putReq)
	if put.Code != 200 || strings.Contains(put.Body.String(), "warning") || attempts != 2 {
		t.Fatalf("PUT %d %s, attempts=%d", put.Code, put.Body, attempts)
	}
}
