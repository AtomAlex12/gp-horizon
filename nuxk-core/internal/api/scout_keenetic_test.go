package api

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"nuxk.dev/horizon/core/internal/engine"
	"nuxk.dev/horizon/core/internal/engine/warp"
	"nuxk.dev/horizon/core/internal/plane"
	"nuxk.dev/horizon/core/internal/warpscout"
)

func saveScoutFixture(t *testing.T, dir string, profile warpscout.Profile, config string) {
	t.Helper()
	profiles := filepath.Join(dir, "profiles")
	if err := os.MkdirAll(profiles, 0700); err != nil {
		t.Fatal(err)
	}
	data, err := json.Marshal(struct {
		Profile warpscout.Profile `json:"profile"`
		Config  []byte            `json:"config"`
	}{profile, []byte(config)})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(profiles, profile.ID+".json"), data, 0600); err != nil {
		t.Fatal(err)
	}
}

func TestScoutFirmwareGate(t *testing.T) {
	const root = "/api/v1/warp/scout"
	const reason = "WARPScout требует KeeneticOS 5.2.0 или новее"
	const loopback = "127.0.0.1:5000"
	router := NewRouter(Deps{Scout: warpscout.New("", t.TempDir()), ScoutDisabled: reason})
	status := do(router, http.MethodGet, root, "", loopback, "")
	if status.Code != http.StatusOK || !strings.Contains(status.Body.String(), reason) ||
		!strings.Contains(status.Body.String(), `"available":false`) {
		t.Errorf("capability: %d %s", status.Code, status.Body.String())
	}
	for _, action := range []struct{ method, path string }{
		{http.MethodPost, "/register"},
		{http.MethodPost, "/preview"},
		{http.MethodPost, "/scan"},
		{http.MethodDelete, "/scan"},
		{http.MethodPost, "/profiles"},
		{http.MethodPost, "/profiles/id/apply"},
		{http.MethodGet, "/profiles/id/keenetic.conf"},
	} {
		result := do(router, action.method, root+action.path, "{}", loopback, "")
		if result.Code != http.StatusConflict || !strings.Contains(result.Body.String(), reason) {
			t.Errorf("%s %s: %d %s", action.method, action.path, result.Code, result.Body.String())
		}
	}
}

func TestScoutKeeneticDownload(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "scout")
	const key = "AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA="
	const path = "/api/v1/warp/scout/profiles/"
	const auth = "scout-test-token"
	const remote = "192.0.2.20:5000"
	const awg = "00000000000000000000000000000001"
	const wg = "00000000000000000000000000000002"
	const masque = "00000000000000000000000000000003"
	const bad = "00000000000000000000000000000004"
	conf := func(endpoint, ip string) string {
		return "[Interface]\nPrivateKey = " + key + "\nAddress = " + ip + "\nMTU = 1280\n\n" +
			"[Peer]\nPublicKey = " + key + "\nEndpoint = " + endpoint + "\nAllowedIPs = 0.0.0.0/0\n"
	}
	store := func(id, proto, endpoint string, port int, raw, sni, mode string) {
		t.Helper()
		saveScoutFixture(t, dir, warpscout.Profile{ID: id, Name: "Тест", Protocol: proto, Endpoint: endpoint, Port: port, SNI: sni, Mode: mode}, raw)
	}
	const selected = "198.51.100.9:500"
	const second = "[2001:db8::9]:2408"
	awgConf := strings.Replace(conf(selected, "192.0.2.2/32"), "MTU = 1280\n", "MTU = 1280\nJc = 4\nJmin = 40\nJmax = 70\n", 1)
	wgConf := strings.ReplaceAll(conf(second, "2001:db8::2/128"), "\n", "\r\n")
	store(awg, "awg", selected, 500, awgConf, "", "")
	store(wg, "wg", second, 2408, wgConf, "", "")
	store(masque, "masque", selected, 500, `{"private_key":"`+key+`","endpoint_v4":"198.51.100.9","endpoint_v6":"2001:db8::9","endpoint_pub_key":"`+key+`","id":"fixture-id","access_token":"fixture-token","ipv4":"192.0.2.3","ipv6":"2001:db8::3"}`, "example.test", "quic")
	store(bad, "awg", selected, 500, strings.Replace(awgConf, "MTU = 1280", "PostUp = test", 1), "", "")
	service := warpscout.New("", dir)
	handler := NewRouter(Deps{Scout: service, Token: auth})
	for _, tc := range []struct {
		name, id, token string
		status          int
		want            string
	}{
		{"private file requires authentication", awg, "", http.StatusUnauthorized, ""},
		{"selected AWG config preserves the Scout bytes", awg, auth, http.StatusOK, awgConf},
		{"WireGuard keeps IPv6 and CRLF", wg, auth, http.StatusOK, wgConf},
		{"MASQUE rejected", masque, auth, http.StatusBadRequest, "scout_incompatible_profile"},
		{"unvalidated config rejected", bad, auth, http.StatusNotFound, ""},
		{"invalid profile id", "invalid", auth, http.StatusNotFound, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := do(handler, "GET", path+tc.id+"/keenetic.conf", "", remote, tc.token)
			if w.Code != tc.status {
				t.Fatalf("status %d, want %d", w.Code, tc.status)
			}
			if w.Code == http.StatusOK {
				if w.Header().Get("Cache-Control") != "no-store" ||
					w.Header().Get("Content-Type") != "application/octet-stream" ||
					w.Header().Get("Content-Disposition") != `attachment; filename="warp-keenetic.conf"` {
					t.Fatalf("invalid download headers: %v", w.Header())
				}
				if w.Body.String() != tc.want {
					t.Fatal("download bytes differ from expected config")
				}
			} else if strings.Contains(w.Body.String(), key) || strings.Contains(w.Body.String(), "fixture-token") ||
				!strings.Contains(w.Body.String(), tc.want) {
				t.Fatal("invalid or sensitive error response")
			}
		})
	}
	if _, data, err := service.Config(awg); err != nil || string(data) != awgConf {
		t.Fatal("original saved profile changed")
	}
}

type scoutUserspaceEngine struct{ engine.Engine }

func (scoutUserspaceEngine) StageProfile(string, string) (func() error, func() error, error) {
	return nil, nil, errors.New("test engine must remain untouched")
}

func (scoutUserspaceEngine) Info(context.Context) (engine.Info, error) {
	return engine.Info{}, errors.New("test engine must remain untouched")
}

func TestScoutApplyRejectsNonNativeWireGuard(t *testing.T) {
	const id = "00000000000000000000000000000001"
	const key = "AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA="
	const token = "scout-test-token"
	const endpoint = "198.51.100.9:500"
	const config = "[Interface]\nPrivateKey = " + key + "\nAddress = 192.0.2.2/32\n" +
		"[Peer]\nPublicKey = " + key + "\nEndpoint = " + endpoint + "\nAllowedIPs = 0.0.0.0/0\n"

	for _, protocol := range []string{"awg", "wg"} {
		t.Run(protocol, func(t *testing.T) {
			dir := filepath.Join(t.TempDir(), "scout")
			saveScoutFixture(t, dir, warpscout.Profile{
				ID: id, Name: "Тест", Protocol: protocol, Endpoint: endpoint, Port: 500,
			}, config)
			userspace := scoutUserspaceEngine{}
			mux := warp.New(userspace, userspace, plane.WarpUSQUE)
			handler := NewRouter(Deps{
				Scout: warpscout.New("", dir),
				Warp:  mux,
				Plane: &plane.Manager{Cfg: plane.Config{Apply: true}},
				Token: token,
			})

			response := do(handler, http.MethodPost, "/api/v1/warp/scout/profiles/"+id+"/apply", "", "192.0.2.20:5000", token)
			if response.Code != http.StatusConflict || !strings.Contains(response.Body.String(), "warp_native_required") {
				t.Fatalf("expected native-only rejection, got %d: %s", response.Code, response.Body.String())
			}
			if status := mux.Status(); status.Pending || status.Transport != plane.WarpUSQUE {
				t.Fatal("an unsupported profile changed WARP")
			}
		})
	}
}
