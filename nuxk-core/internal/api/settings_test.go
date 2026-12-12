package api

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"nuxk.dev/horizon/core/internal/config"
	"nuxk.dev/horizon/core/internal/core"
	"nuxk.dev/horizon/core/internal/engine"
	"nuxk.dev/horizon/core/internal/plane"
)

func TestSystemSettingsPersistsPollingAndKeepsOtherConfig(t *testing.T) {
	path := filepath.Join(t.TempDir(), "nuxk.conf")
	const original = "# INFO_EVERY=99\r\nAPI_TOKEN=\"configured-test-secret\"\r\nINFO_EVERY=\"4\"\r\n# keep this comment\r\nPLANE_APPLY=\"1\""
	if err := os.WriteFile(path, []byte(original), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	ctl := core.NewController(engine.NewRegistry(), nil, nil, "test")
	ctl.ConfigurePolling(cfg.Polling())
	handler := NewRouter(Deps{Ctl: ctl, ConfigPath: path, Token: "test-admin"})

	const endpoint = "/api/v1/settings"
	const remote = "192.168.1.5:5000"
	if w := do(handler, http.MethodGet, endpoint, "", remote, ""); w.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated settings: %d", w.Code)
	}
	check := func(wantInfo, wantProbe int64) {
		t.Helper()
		w := do(handler, http.MethodGet, endpoint, "", remote, "test-admin")
		if w.Code != http.StatusOK || strings.Contains(w.Body.String(), "configured-test-secret") {
			t.Fatalf("settings: %d %s", w.Code, w.Body)
		}
		var payload struct {
			Polling config.PollingIntervals `json:"polling"`
		}
		if err := json.Unmarshal(w.Body.Bytes(), &payload); err != nil {
			t.Fatal(err)
		}
		if payload.Polling.InfoEverySec != wantInfo || payload.Polling.ProbeEverySec != wantProbe {
			t.Fatalf("polling = %+v, want %d/%d", payload.Polling, wantInfo, wantProbe)
		}
	}
	check(4, 60)
	const update = `{"info_every_sec":9,"probe_every_sec":90}`
	if w := do(handler, http.MethodPut, endpoint, update, remote, "test-admin"); w.Code != http.StatusOK {
		t.Fatalf("save: %d %s", w.Code, w.Body)
	}
	check(9, 90)
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	const want = "# INFO_EVERY=99\r\nAPI_TOKEN=\"configured-test-secret\"\r\nINFO_EVERY=\"9\"\r\n# keep this comment\r\nPLANE_APPLY=\"1\"\r\nPROBE_EVERY=\"90\"\r\n"
	if string(data) != want {
		t.Fatalf("config was not preserved: %q", data)
	}
	for _, body := range []string{
		`{"info_every_sec":0,"probe_every_sec":90}`,
		`{"info_every_sec":9,"probe_every_sec":9223372037}`,
		`{"info_every_sec":9,"probe_every_sec":90,"api_token":"replacement"}`,
		update + ` {}`,
	} {
		if w := do(handler, http.MethodPut, endpoint, body, remote, "test-admin"); w.Code != http.StatusBadRequest {
			t.Fatalf("invalid settings %q: %d %s", body, w.Code, w.Body)
		}
	}
	check(9, 90)
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(path, 0o700); err != nil {
		t.Fatal(err)
	}
	if w := do(handler, http.MethodPut, endpoint, `{"info_every_sec":11,"probe_every_sec":99}`, remote, "test-admin"); w.Code != http.StatusInternalServerError {
		t.Fatalf("failed persistence: %d %s", w.Code, w.Body)
	}
	check(9, 90)
}

func TestSystemSettingsPersistsReconciliationInterval(t *testing.T) {
	path := filepath.Join(t.TempDir(), "nuxk.conf")
	if err := os.WriteFile(path, []byte("PLANE_EVERY=30\nPLANE_APPLY=1\n"), 0600); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	ctl := core.NewController(engine.NewRegistry(), nil, nil, "test")
	pm := plane.NewManager(&stubPlane{}, nil, plane.Config{Every: cfg.Plane.Every})
	handler := NewRouter(Deps{Ctl: ctl, ConfigPath: path, Plane: pm, Token: "test-admin"})
	request := func(method, body string, status int) string {
		t.Helper()
		w := do(handler, method, "/api/v1/settings", body, "192.168.1.5:5000", "test-admin")
		if w.Code != status {
			t.Fatalf("%s %s: got %d: %s", method, body, w.Code, w.Body)
		}
		return w.Body.String()
	}
	if got := request(http.MethodGet, "", 200); !strings.Contains(got, `"plane_every_sec":30`) {
		t.Fatal(got)
	}
	request(http.MethodPut, `{"info_every_sec":9,"probe_every_sec":90,"plane_every_sec":0}`, 400)
	request(http.MethodPut, `{"info_every_sec":9,"probe_every_sec":90,"plane_every_sec":45}`, 200)
	cfg, err = config.Load(path)
	if err != nil || cfg.Plane.Every != 45*time.Second || !cfg.Plane.Apply || cfg.Polling().InfoEverySec != 9 {
		t.Fatalf("unexpected saved settings: %v / %v / %v", cfg.Plane, cfg.Polling(), err)
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(path, 0700); err != nil {
		t.Fatal(err)
	}
	request(http.MethodPut, `{"info_every_sec":11,"probe_every_sec":99,"plane_every_sec":70}`, 500)
	if got := request(http.MethodGet, "", 200); !strings.Contains(got, `"plane_every_sec":45`) ||
		!strings.Contains(got, `"info_every_sec":9`) {
		t.Fatalf("runtime changed after failed persistence: %s", got)
	}
}
