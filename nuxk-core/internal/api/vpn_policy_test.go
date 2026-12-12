package api

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"nuxk.dev/horizon/core/internal/config"
	"nuxk.dev/horizon/core/internal/plane/keenetic"
)

func TestVPNPolicyUpdateValidation(t *testing.T) {
	testCases := []struct{ name, body string }{
		{"missing claimed current mode", `{"id":"ikev2","interface":"Bridge7","mode":"horizon"}`},
		{"unknown mode", `{"id":"ikev2","interface":"Bridge7","mode":"other","base_mode":"direct"}`},
		{"unrecognized field", `{"id":"ikev2","interface":"Bridge7","mode":"horizon","base_mode":"direct","force":true}`},
		{"multiple JSON values", `{"id":"ikev2","interface":"Bridge7","mode":"horizon","base_mode":"direct"} {}`},
	}
	for _, tt := range testCases {
		t.Run(tt.name, func(t *testing.T) {
			// Invalid requests must return before accessing the router.
			d := Deps{Keenetic: &keenetic.Backend{}}
			response := httptest.NewRecorder()
			d.handleVPNPolicy(response, httptest.NewRequest(http.MethodPut, "/api/v1/vpn/policy", strings.NewReader(tt.body)))
			if response.Code != http.StatusBadRequest || response.Header().Get("Cache-Control") != "no-store" {
				t.Fatalf("got %d %v %s", response.Code, response.Header(), response.Body.String())
			}
		})
	}
}

func TestVPNRouteAssignmentBlockedInGlobalOrUnconfirmedScope(t *testing.T) {
	for _, spec := range []struct {
		scope       config.HorizonScope
		unconfirmed bool
		want        string
	}{
		{config.ScopeGlobal, false, "global_routing"},
		{config.ScopePolicy, true, "scope_unconfirmed"},
	} {
		t.Run(spec.want, func(t *testing.T) {
			// A refused request must never invoke RCI.
			d := Deps{Keenetic: &keenetic.Backend{}, Devices: &DeviceScopes{
				routingScope: spec.scope, scopeUnknown: spec.unconfirmed,
			}}
			if spec.scope == config.ScopeGlobal {
				d.Devices.withRoutingScope = func(_ context.Context, _ bool, _ func() error) error {
					t.Fatal("VPN request tried to switch the global scope")
					return nil
				}
			}
			for _, body := range []string{
				`{"id":"ikev2","interface":"Bridge7","mode":"horizon","base_mode":"direct"}`,
				`{"id":"ikev2","interface":"Bridge7","mode":"direct","base_mode":"direct","dns_mode":"client","base_dns_mode":"route"}`,
			} {
				w := httptest.NewRecorder()
				d.handleVPNPolicy(w, httptest.NewRequest(http.MethodPut, "/api/v1/vpn/policy", strings.NewReader(body)))
				if w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), spec.want) {
					t.Fatalf("request %s: got %d %s", body, w.Code, w.Body)
				}
			}
		})
	}
}

func TestGlobalScopeRefusesVPNDNSWithoutNFQWS(t *testing.T) {
	d := Deps{Keenetic: &keenetic.Backend{}, VPNGlobal: true}
	body := `{"id":"ikev2","interface":"Bridge7","mode":"direct","base_mode":"direct","dns_mode":"client","base_dns_mode":"route"}`
	w := httptest.NewRecorder()
	d.handleVPNPolicy(w, httptest.NewRequest(http.MethodPut, "/api/v1/vpn/policy", strings.NewReader(body)))
	if w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), "global_routing") {
		t.Fatalf("got %d %s", w.Code, w.Body)
	}
}
