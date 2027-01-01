package main

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestGPV2PasswordRotation(t *testing.T) {
	password := "admin"
	mux := http.NewServeMux()
	mux.HandleFunc("POST /api/v2/access/authentication", func(w http.ResponseWriter, r *http.Request) {
		var body map[string]string
		json.NewDecoder(r.Body).Decode(&body)
		if body["password"] != password {
			w.WriteHeader(401)
			return
		}
		w.Write([]byte(`{"bearer_token":"new-token","expires_at":"2099-01-01T00:00:00Z"}`))
	})
	mux.HandleFunc("PUT /api/v2/access/change_password", func(w http.ResponseWriter, r *http.Request) {
		var body map[string]string
		json.NewDecoder(r.Body).Decode(&body)
		if body["username"] != "admin" || body["old_password"] != password || r.Header.Get("Authorization") != "Bearer new-token" {
			w.WriteHeader(403)
			return
		}
		password = body["new_password"]
		w.WriteHeader(204)
	})
	server := httptest.NewServer(mux)
	defer server.Close()
	store, err := OpenStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	client := NewGPClient(server.URL, store, nil)
	client.v2 = true
	token, err := client.Token(context.Background())
	if err != nil || token != "new-token" || password == "admin" || store.PluginSecret("gp") != password {
		t.Fatalf("API 2 rotation failed: %v", err)
	}
}

// Restoration can invalidate access tokens. A new login must not replay
// the restore request or send the stored credential back to the browser.
func TestGPV2AfterRestore(t *testing.T) {
	for _, path := range []string{"backup/restore", "backup/restore-file"} {
		t.Run(path, func(t *testing.T) {
			var restored atomic.Int32
			var logins atomic.Int32
			mux := http.NewServeMux()
			mux.HandleFunc("POST /api/v2/access/authentication", func(w http.ResponseWriter, r *http.Request) {
				var body map[string]string
				if json.NewDecoder(r.Body).Decode(&body) != nil || body["password"] != "local-test-password" {
					w.WriteHeader(401)
					return
				}
				logins.Add(1)
				token := "before"
				if restored.Load() > 0 {
					token = "after"
				}
				json.NewEncoder(w).Encode(map[string]any{"bearer_token": token, "expires_at": "2099-01-01T00:00:00Z"})
			})
			mux.HandleFunc("POST /api/v2/"+path, func(w http.ResponseWriter, r *http.Request) {
				b, _ := io.ReadAll(r.Body)
				if r.Header.Get("Authorization") != "Bearer before" || (path == "backup/restore-file" && (string(b) != "archive" || r.Header.Get("Content-Type") != "application/octet-stream")) {
					w.WriteHeader(400)
					return
				}
				restored.Add(1)
				w.WriteHeader(204)
			})
			mux.HandleFunc("GET /api/v2/service/status", func(w http.ResponseWriter, r *http.Request) {
				if r.Header.Get("Authorization") != "Bearer after" {
					w.WriteHeader(401)
					return
				}
				w.Write([]byte("{}"))
			})
			server := httptest.NewServer(mux)
			defer server.Close()
			store, err := OpenStore(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			if err := store.SetPluginSecret("gp", "local-test-password"); err != nil {
				t.Fatal(err)
			}
			g := NewGPClient(server.URL, store, NewPluginHost(gpRunning(t)))
			g.v2 = true
			run := func(method, path string, want int) {
				r := httptest.NewRequest(method, "/"+path, strings.NewReader("archive"))
				r.SetPathValue("path", path)
				r.Header.Set("Content-Type", "application/octet-stream")
				w := httptest.NewRecorder()
				g.handle(w, r)
				if w.Code != want || strings.Contains(w.Body.String(), "local-test-password") {
					t.Fatalf("%s: %d", path, w.Code)
				}
			}
			run("POST", path, 204)
			run("GET", "service/status", 200)
			run("GET", "service/status", 200)
			if restored.Load() != 1 || logins.Load() != 2 || store.PluginSecret("gp") != "local-test-password" {
				t.Fatal("wrong restore or login count, or changed credential")
			}
		})
	}
}

func TestGPV2RoutePolicy(t *testing.T) {
	for _, tc := range []struct {
		method, path string
		allowed      bool
	}{
		{"GET", "search/events", true},
		{"GET", "data/sources/v2fly/categories/geolocation-!cn/domains", true},
		{"GET", "data/strategies/42/archive", true},
		{"POST", "backup/restore-file", true},
		{"PUT", "access/change_password", false},
		{"POST", "service/updates", false},
		{"GET", "data/strategies/../archive", false},
	} {
		if gpV2Allowed(tc.method, tc.path) != tc.allowed {
			t.Errorf("%s %s", tc.method, tc.path)
		}
	}
}

func TestGPV2RollbackInvalidatesBearer(t *testing.T) {
	server := httptest.NewServer(http.NotFoundHandler())
	defer server.Close()
	socket := fakeSupervisor(t, func(supReq) supResp {
		return supResp{OK: true, Plugins: []PluginInfo{{Name: "gp", Phase: "running", Version: "v0.4.4"}}}
	})
	store, err := OpenStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	client := NewGPClient(server.URL, store, NewPluginHost(socket))
	client.v2 = true
	client.token = "stale"
	client.expires = time.Now().Add(time.Hour)
	request := httptest.NewRequest(http.MethodGet, "/ctl/v1/gp2/service/status", nil)
	request.SetPathValue("path", "service/status")
	response := httptest.NewRecorder()
	client.handle(response, request)
	var body struct{ Error struct{ Code string } }
	if err := json.Unmarshal(response.Body.Bytes(), &body); err != nil || body.Error.Code != "gp_api_version" {
		t.Fatalf("rollback status: %d %s", response.Code, response.Body.String())
	}
}
