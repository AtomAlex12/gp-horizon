package api

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"nuxk.dev/horizon/core/internal/warpscout"
)

func TestScoutKeeneticDownload(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "scout")
	profiles := filepath.Join(dir, "profiles")
	if err := os.MkdirAll(profiles, 0700); err != nil {
		t.Fatal(err)
	}
	const key = "AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA="
	const fields = "S1 = 0\nS2 = 0\nS3 = 0\nS4 = 0\nH1 = 1\nH2 = 2\nH3 = 3\nH4 = 4\n"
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
		data, err := json.Marshal(struct {
			Profile warpscout.Profile `json:"profile"`
			Config  []byte            `json:"config"`
		}{warpscout.Profile{ID: id, Name: "Тест", Protocol: proto, Endpoint: endpoint, Port: port, SNI: sni, Mode: mode}, []byte(raw)})
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(profiles, id+".json"), data, 0600); err != nil {
			t.Fatal(err)
		}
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
		{"selected AWG config", awg, auth, http.StatusOK, strings.Replace(awgConf, "[Interface]\n", "[Interface]\n"+fields, 1)},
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
