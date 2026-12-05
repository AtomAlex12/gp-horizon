package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"nuxk.dev/horizon/core/internal/engine/warp"
)

func TestCheckWarpTunnelsRequiresAuthAndReportsUnconfigured(t *testing.T) {
	router := NewRouter(Deps{Token: "test-token"})
	check := func(token string) *httptest.ResponseRecorder {
		t.Helper()
		r := httptest.NewRequest(http.MethodPost, "/api/v1/warp/tunnels/check", nil)
		r.Header.Set("Authorization", "Bearer "+token)
		w := httptest.NewRecorder()
		router.ServeHTTP(w, r)
		return w
	}
	if w := check("invalid"); w.Code != http.StatusUnauthorized {
		t.Fatalf("unauthorized tunnel check: %d", w.Code)
	}
	w := check("test-token")
	if w.Code != http.StatusOK || w.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("authorized tunnel check: %d, cache-control = %q", w.Code, w.Header().Get("Cache-Control"))
	}
	var got warp.TunnelChecks
	if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil || got != (warp.TunnelChecks{
		Selected: "usque",
		USQUE:    warp.TunnelCheck{State: warp.TunnelNotConfigured},
		Keenetic: warp.TunnelCheck{State: warp.TunnelNotConfigured},
	}) {
		t.Fatalf("tunnel check = %+v, error %v", got, err)
	}
}
