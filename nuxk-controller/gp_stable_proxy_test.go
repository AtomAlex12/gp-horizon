package main

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestGPV2ProxyRestoreTransport(t *testing.T) {
	for _, tc := range []struct {
		path, mediaType, payload string
	}{
		{"backup/restore", "application/json", "{}"},
		{"backup/restore-file", "application/octet-stream", "PK\x00archive"},
		{"backup", "application/json", "{}"},
	} {
		t.Run(tc.path, func(t *testing.T) {
			up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				body, _ := io.ReadAll(r.Body)
				wantKey := "restore-key-9"
				if tc.path == "backup" {
					wantKey = ""
				}
				if r.URL.Path != "/api/v2/"+tc.path || r.Header.Get("Content-Type") != tc.mediaType ||
					r.Header.Get("Authorization") != "Bearer bearer" || r.Header.Get("Idempotency-Key") != wantKey ||
					string(body) != tc.payload || r.Header.Get("Cookie") != "" {
					t.Errorf("upstream path=%s media=%s key=%q body=%q", r.URL.Path, r.Header.Get("Content-Type"), r.Header.Get("Idempotency-Key"), body)
				}
				w.Header().Set("Content-Type", "application/json")
				w.Write([]byte("{\"restored\":true}"))
			}))
			defer up.Close()
			c := NewGPClient(up.URL, nil, NewPluginHost(gpRunning(t)))
			c.v2, c.token, c.expires = true, "bearer", time.Now().Add(time.Hour)
			r := httptest.NewRequest(http.MethodPost, "/ctl/v1/gp2/"+tc.path, strings.NewReader(tc.payload))
			r.SetPathValue("path", tc.path)
			r.Header.Set("Content-Type", tc.mediaType)
			r.Header.Set("Idempotency-Key", "restore-key-9")
			r.Header.Set("Cookie", "session=secret")
			w := httptest.NewRecorder()
			c.handle(w, r)
			if w.Code != http.StatusOK || w.Body.String() != "{\"restored\":true}" {
				t.Fatalf("proxy: %d %s", w.Code, w.Body.String())
			}
		})
	}
}

func TestGPV2ProxyKeepsReadAndStopAvailableDuringPreparation(t *testing.T) {
	socket := fakeSupervisor(t, func(r supReq) supResp {
		return supResp{OK: true, Plugins: []PluginInfo{{Name: "gp", Phase: "installing", RuntimeRunning: true}}}
	})
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}))
	defer up.Close()
	c := NewGPClient(up.URL, nil, NewPluginHost(socket))
	c.v2, c.token, c.expires = true, "bearer", time.Now().Add(time.Hour)
	r := httptest.NewRequest(http.MethodPost, "/ctl/v1/gp2/search/stop", nil)
	r.SetPathValue("path", "search/stop")
	w := httptest.NewRecorder()
	c.handle(w, r)
	if w.Code != http.StatusNoContent {
		t.Fatalf("stop during preparation: %d %s", w.Code, w.Body.String())
	}
}

func TestGPV2ProxyStreamsPreserveMediaAndPayload(t *testing.T) {
	for _, tc := range []struct {
		path, media, filename, payload string
		flush                          bool
	}{
		{"backup/file", "application/octet-stream", "attachment; filename=gp.zip", "PK\x00archive", false},
		{"search/events", "text/event-stream", "", "event: search\ndata: {\"state\":\"running\"}\n\n", true},
	} {
		t.Run(tc.path, func(t *testing.T) {
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/api/v2/"+tc.path || r.URL.RawQuery != "" || r.Header.Get("Authorization") != "Bearer bearer" {
					t.Errorf("invalid upstream request %s", r.URL.RequestURI())
				}
				w.Header().Set("Content-Type", tc.media)
				if tc.filename != "" {
					w.Header().Set("Content-Disposition", tc.filename)
				}
				w.Write([]byte(tc.payload))
				if tc.flush {
					w.(http.Flusher).Flush()
				}
			}))
			defer upstream.Close()
			c := NewGPClient(upstream.URL, nil, NewPluginHost(gpRunning(t)))
			c.v2, c.token, c.expires = true, "bearer", time.Now().Add(time.Hour)
			r := httptest.NewRequest(http.MethodGet, "/ctl/v1/gp2/"+tc.path, nil)
			r.SetPathValue("path", tc.path)
			w := httptest.NewRecorder()
			c.handle(w, r)
			if w.Code != http.StatusOK || w.Header().Get("Content-Type") != tc.media ||
				w.Header().Get("Content-Disposition") != tc.filename || w.Header().Get("Cache-Control") != "no-store" ||
				w.Body.String() != tc.payload || w.Flushed != tc.flush {
				t.Fatalf("invalid stream: %d %v flushed=%v payload=%q", w.Code, w.Header(), w.Flushed, w.Body.String())
			}
		})
	}
}

func TestGPV2ArchiveDownloadsParticipateInSwitchAdmission(t *testing.T) {
	for _, path := range []string{"data/strategies/8/archive", "data/bundles/2/archive", "backup/file"} {
		if !gpNeedsLease(true, http.MethodGet, path) {
			t.Errorf("%s may start a Core archive operation without a supervisor lease", path)
		}
	}
	for _, path := range []string{"data/strategies", "data/bundles/2", "search/events", "service/status"} {
		if gpNeedsLease(true, http.MethodGet, path) {
			t.Errorf("%s unexpectedly blocks the switch", path)
		}
	}
}
func TestGPV2StoredCredentialFailureDoesNotTryFactoryPassword(t *testing.T) {
	attemptedFactory := false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if strings.Contains(string(body), "\"password\":\"admin\"") {
			attemptedFactory = true
		}
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer srv.Close()
	st, _ := OpenStore(t.TempDir())
	if err := st.SetPluginSecret("gp", "saved-password"); err != nil {
		t.Fatal(err)
	}
	c := NewGPClient(srv.URL, st, nil)
	c.v2 = true
	if _, err := c.Token(t.Context()); err == nil || attemptedFactory {
		t.Fatalf("stored credential failure: err=%v factory password tried=%v", err, attemptedFactory)
	}
}
