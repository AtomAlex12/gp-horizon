package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"
)

// GP (plugin "gp") is the strategy search behind «Прогоны»: its core API
// listens on the plugin's loopback port inside this container. The browser
// never sees GP: it calls /ctl/v1/gp/*, the controller adds GP's token.
//
// GP starts with admin/admin; the first time the controller reaches it, it
// replaces that with a random password kept in controller.json.

const gpUser = "admin"

type GPClient struct {
	Base  string // http://127.0.0.1:8081
	Store *Store
	Host  *PluginHost
	HTTP  *http.Client
	// Stream: archives, exports and events — no limit on the whole exchange
	// (a 30 s one cut a slow download short), only on GP starting to answer;
	// the browser leaving ends it
	Stream *http.Client

	v2             bool
	mu             sync.Mutex
	token          string
	expires        time.Time
	runtimeVersion string
	runtimeSince   int64
}

// NewGPClient: base "" = the plugin's own listen address.
func NewGPClient(base string, st *Store, host *PluginHost) *GPClient {
	return &GPClient{Base: base, Store: st, Host: host,
		HTTP:   &http.Client{Timeout: 30 * time.Second},
		Stream: &http.Client{Transport: &http.Transport{ResponseHeaderTimeout: 30 * time.Second}},
	}
}

// gpStreams: calls whose answer (or request) may be big or long.
var gpStreams = map[string]bool{
	"backups/download-archive":   true,
	"backups/upload":             true,
	"strategy-candidates/export": true,
	"events":                     true,
}

type gpBearer struct {
	Token     string    `json:"access_token"`
	ExpiresIn int       `json:"expires_in"`
	ExpiresAt time.Time `json:"expires_at"`
	Bearer    string    `json:"bearer_token"`
}

// errGPAuth: GP took neither the stored password nor admin/admin.
var errGPAPIVersion = errors.New("установленный Core не поддерживает API 2")

var errGPAuth = errors.New("GP не принял пароль контроллера — сбросьте данные плагина GP (переустановка) или задайте пароль заново")

func (g *GPClient) authRequest(ctx context.Context, method, path, token string, body any, out any) (int, error) {
	var b []byte
	if body != nil {
		b, _ = json.Marshal(body)
	}
	req, _ := http.NewRequestWithContext(ctx, method, g.Base+path, bytes.NewReader(b))
	if len(b) != 0 {
		req.Header.Set("Content-Type", "application/json")
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := g.HTTP.Do(req)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return resp.StatusCode, err
	}
	if resp.StatusCode == http.StatusOK && out != nil {
		if err := json.Unmarshal(raw, out); err != nil {
			return resp.StatusCode, err
		}
	}
	return resp.StatusCode, nil
}

func (g *GPClient) login(ctx context.Context, password string) (gpBearer, int, error) {
	var b gpBearer
	path := "/api/auth/login"
	if g.v2 {
		path = "/api/v2/access/authentication"
	}
	code, err := g.authRequest(ctx, http.MethodPost, path, "", map[string]string{"username": gpUser, "password": password}, &b)
	if g.v2 && code == http.StatusNotFound && err == nil {
		return b, code, errGPAPIVersion
	}
	if g.v2 && code == http.StatusOK && err == nil {
		if b.Bearer == "" || !b.ExpiresAt.After(time.Now()) {
			return b, code, errors.New("некорректный токен GP")
		}
		b.Token = b.Bearer
	}
	return b, code, err
}

// Token returns a valid GP bearer token, logging in (and rotating GP's
// factory password) as needed.
func (g *GPClient) Token(ctx context.Context) (string, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.token != "" && time.Until(g.expires) > 5*time.Minute {
		return g.token, nil
	}
	pw := g.Store.PluginSecret("gp")
	if pw != "" {
		b, code, err := g.login(ctx, pw)
		if err != nil {
			return "", fmt.Errorf("GP не отвечает: %w", err)
		}
		slog.Debug("gp: login", "code", code) // never the token
		if code == http.StatusOK {
			return g.keep(b), nil
		}
	}
	// a switch cut short — its answer lost, or the store refused the new
	// password after GP took it: GP may have that one
	next := g.Store.PluginNext("gp")
	if next != "" {
		b, code, err := g.login(ctx, next)
		if err != nil {
			return "", fmt.Errorf("GP не отвечает: %w", err)
		}
		if code == http.StatusOK {
			if err := g.Store.SetPluginSecret("gp", next); err != nil {
				slog.Warn("gp: the new password works but isn't stored yet", "err", err)
			}
			slog.Info("gp: password switch completed")
			return g.keep(b), nil
		}
	}
	if g.v2 && pw != "" {
		return "", errGPAuth
	}
	// a fresh GP (or its data was reset): take over from the factory password
	b, code, err := g.login(ctx, "admin")
	if err != nil {
		return "", fmt.Errorf("GP не отвечает: %w", err)
	}
	if code != http.StatusOK {
		return "", errGPAuth
	}
	// the new password is kept before GP is asked to take it: whatever
	// happens after, the controller knows it
	pw = next
	if pw == "" {
		pw = randomPassword()
		if err := g.Store.SetPluginNext("gp", pw); err != nil {
			return "", fmt.Errorf("не сохранил новый пароль GP — заводской не меняю: %w", err)
		}
	}
	var nb gpBearer
	expected := http.StatusOK
	if g.v2 {
		expected = http.StatusNoContent
		code, err = g.authRequest(ctx, http.MethodPut, "/api/v2/access/change_password", b.Token, map[string]string{"username": gpUser, "old_password": "admin", "new_password": pw}, nil)
	} else {
		code, err = g.authRequest(ctx, http.MethodPost, "/api/auth/change-password", b.Token, map[string]string{"current_password": "admin", "new_password": pw}, &nb)
	}
	if err != nil || code != expected {
		return "", fmt.Errorf("GP: не удалось сменить заводской пароль (HTTP %d): %v", code, err)
	}
	if err := g.Store.SetPluginSecret("gp", pw); err != nil {
		slog.Warn("gp: factory password replaced, the new one kept as pending — stored at the next login", "err", err)
	} else {
		slog.Info("gp: factory password replaced")
	}
	if g.v2 {
		nb, code, err = g.login(ctx, pw)
		if err != nil || code != http.StatusOK {
			return "", fmt.Errorf("GP: повторный вход после смены пароля (HTTP %d): %v", code, err)
		}
	}
	return g.keep(nb), nil
}

func (g *GPClient) keep(b gpBearer) string {
	g.token = b.Token
	g.expires = b.ExpiresAt
	if !g.v2 {
		g.expires = time.Now().Add(time.Duration(max(b.ExpiresIn, 60)) * time.Second)
	}
	return b.Token
}

func (g *GPClient) forget() {
	g.mu.Lock()
	g.token = ""
	g.mu.Unlock()
}

func randomPassword() string {
	b := make([]byte, 24)
	rand.Read(b)
	return base64.RawURLEncoding.EncodeToString(b)
}

// gpAllowed: the GP calls the UI may make, "METHOD path": under /api/core/,
// or under /api/service/ for "service/…" (GP's openapi.json, plugins/gp).
// Never GP's own auth (the controller holds GP's password), its clean-install
// vaults (its own installer's) or the slices of its own web UI.
var gpAllowed = map[string]bool{
	"GET status":                       true,
	"GET events":                       true,
	"GET strategy-discovery/preflight": true,
	"GET strategy-discovery/current-run-progress":   true,
	"GET strategy-discovery/current-run-latest-log": true,
	"POST strategy-discovery/start-run":             true,
	"POST strategy-discovery/stop-current-run":      true,
	"GET runs/history":                              true,
	"GET runs/latest-log":                           true,
	"GET strategy-candidates":                       true,
	"GET strategy-candidates/export":                true,
	"GET presets/domain-lists":                      true,
	"POST presets/save-domain-list":                 true,
	"POST presets/delete-user-domain-list":          true,
	"GET presets/v2fly/categories":                  true,
	"GET presets/v2fly/category-domains":            true,
	"GET run-settings":                              true,
	"POST run-settings/save":                        true,
	"GET backups/list":                              true,
	"POST backups/create":                           true,
	"POST backups/restore":                          true,
	"POST backups/delete":                           true,
	"GET backups/download-archive":                  true,
	"POST backups/upload":                           true,
	"GET service/status":                            true,
	"GET service/v2fly/local-storage-status":        true,
	"POST service/v2fly/check-updates":              true,
	"POST service/v2fly/update-local-storage":       true,
}

const (
	gpBodyMax = 1 << 20 // a JSON request
	// a backup archive (backups/upload; secure() lets it through) — as big
	// as one that can be downloaded, so whatever comes down goes back up
	gpUploadMax = 64 << 20
)

// gpReplyMax: an answer, a backup archive or every candidate as NDJSON (a
// variable for the tests). Bigger is refused before anything is sent; one
// that turns out bigger, or breaks off, breaks the browser's download too —
// never a cut file that looks whole.
var gpReplyMax int64 = 64 << 20

// handle proxies /ctl/v1/gp/<path> to GP's /api/core/<path> (or /api/<path>
// for service/…).
func (g *GPClient) handle(w http.ResponseWriter, r *http.Request) {
	path := r.PathValue("path")
	allowed := gpAllowed[r.Method+" "+path]
	if g.v2 {
		allowed = gpV2Allowed(r.Method, path)
	}
	if !allowed {
		writeErr(w, http.StatusNotFound, "not_allowed", "этот вызов GP недоступен из панели")
		return
	}
	api := "/api/core/" + path
	if strings.HasPrefix(path, "service/") {
		api = "/api/" + path
	}
	if g.v2 {
		api = "/api/v2/" + path
	}
	limit, ctype := int64(gpBodyMax), "application/json"
	if path == "backups/upload" || (g.v2 && path == "backup/restore-file") {
		expectedType := "application/zip"
		if g.v2 {
			expectedType = "application/octet-stream"
		}

		// the archive as it is: GP takes application/zip
		if ct := strings.TrimSpace(r.Header.Get("Content-Type")); ct != expectedType {
			writeErr(w, http.StatusUnsupportedMediaType, "bad_type", "бэкап GP загружается как "+expectedType)
			return
		}
		limit, ctype = gpUploadMax, expectedType
	}
	var body []byte
	if r.Body != nil {
		b, err := io.ReadAll(io.LimitReader(r.Body, limit+1))
		if err != nil || int64(len(b)) > limit {
			writeErr(w, http.StatusRequestEntityTooLarge, "too_large", fmt.Sprintf("запрос больше %d МБ", limit>>20))
			return
		}
		body = b
	}
	ctx := r.Context()
	mutating := false
	if gpNeedsLease(g.v2, r.Method, path) {
		lease, err := g.Host.gpLease()
		if err != nil {
			if errors.Is(err, errGPBusy) {
				writeErr(w, http.StatusConflict, "gp_busy", err.Error())
			} else {
				writeErr(w, http.StatusServiceUnavailable, "gp_not_running", err.Error())
			}
			return
		}
		defer lease.Close()
		mutating = r.Method != http.MethodGet
		if mutating {
			// GP may finish the mutation after the browser disconnects.
			// Retain the lease while Core processes the upstream request.
			var cancel context.CancelFunc
			ctx, cancel = context.WithTimeout(context.WithoutCancel(ctx), 5*time.Minute)
			defer cancel()
		}
	}
	p, ok := g.Host.Get("gp")
	if !ok || (p.Phase != "running" && !p.RuntimeRunning) {
		writeErr(w, http.StatusServiceUnavailable, "gp_not_running", "плагин GP не запущен — установите или включите его в «Плагинах»")
		return
	}
	g.mu.Lock()
	if g.Base == "" {
		g.Base = "http://" + p.Listen
	}
	if g.runtimeVersion != p.Version || g.runtimeSince != p.Since {
		g.token = ""
		g.runtimeVersion, g.runtimeSince = p.Version, p.Since
	}
	base := g.Base
	g.mu.Unlock()
	for attempt := 0; attempt < 2; attempt++ {
		tok, err := g.Token(ctx)
		if err != nil {
			if errors.Is(err, errGPAPIVersion) {
				writeErr(w, http.StatusNotFound, "gp_api_version", err.Error())
			} else {
				writeErr(w, http.StatusBadGateway, "gp_auth", err.Error())
			}
			return
		}
		u := base + api
		if r.URL.RawQuery != "" {
			u += "?" + r.URL.RawQuery
		}
		req, _ := http.NewRequestWithContext(ctx, r.Method, u, bytes.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+tok)
		if len(body) > 0 {
			req.Header.Set("Content-Type", ctype)
		}
		if g.v2 && r.Method == http.MethodPost && (path == "backup/restore" || path == "backup/restore-file") {
			if key := r.Header.Get("Idempotency-Key"); key != "" {
				req.Header.Set("Idempotency-Key", key)
			}
		}
		hc := g.HTTP
		stream := path == "events" || (g.v2 && path == "search/events")
		if (gpStreams[path] || stream || (g.v2 && (strings.HasSuffix(path, "/archive") || path == "backup/file" || path == "backup/restore-file"))) && g.Stream != nil {
			hc = g.Stream
		}
		if mutating {
			// The outer context bounds the entire mutation. A header deadline
			// could drop the lease while a valid restore is still running.
			client := *g.HTTP
			client.Timeout = 0
			hc = &client
			req.GetBody = nil // an uncertain outcome is retried explicitly by the caller
		}
		resp, err := hc.Do(req)
		if err != nil {
			writeErr(w, http.StatusBadGateway, "gp_unreachable", "GP не отвечает: "+err.Error())
			return
		}
		if resp.StatusCode == http.StatusUnauthorized && attempt == 0 {
			resp.Body.Close()
			g.forget() // the token expired or GP restarted: log in again once
			continue
		}
		defer resp.Body.Close()
		if resp.ContentLength > gpReplyMax {
			writeErr(w, http.StatusBadGateway, "too_large", fmt.Sprintf("ответ GP больше %d МБ — панель его не передаёт", gpReplyMax>>20))
			return
		}
		w.Header().Set("Content-Type", strings.TrimSpace(resp.Header.Get("Content-Type")))
		if cd := resp.Header.Get("Content-Disposition"); cd != "" {
			w.Header().Set("Content-Disposition", cd) // a backup archive, the NDJSON export
		}
		if resp.ContentLength >= 0 {
			// the browser knows how much to expect: a cut answer is a failed download
			w.Header().Set("Content-Length", strconv.FormatInt(resp.ContentLength, 10))
		}
		w.Header().Set("Cache-Control", "no-store")
		w.WriteHeader(resp.StatusCode)
		var n int64
		if stream {
			n, err = copyFlushing(w, resp.Body)
		} else {
			n, err = io.Copy(w, io.LimitReader(resp.Body, gpReplyMax+1))
		}
		if err != nil || (!stream && n > gpReplyMax) {
			// the status is gone already: only breaking the connection tells
			// the browser this answer isn't whole
			slog.Warn("gp: answer cut short — connection to the browser broken", "path", path, "bytes", n, "err", err)
			panic(http.ErrAbortHandler)
		}
		return
	}
}

func gpNeedsLease(v2 bool, method, path string) bool {
	if method == http.MethodGet {
		return v2 && (path == "backup/file" ||
			(strings.HasSuffix(path, "/archive") && (strings.HasPrefix(path, "data/strategies/") || strings.HasPrefix(path, "data/bundles/"))))
	}
	return path != "search/stop" && path != "strategy-discovery/stop-current-run"
}

// copyFlushing passes an event stream on as it comes.
func copyFlushing(w http.ResponseWriter, r io.Reader) (int64, error) {
	f, _ := w.(http.Flusher)
	buf := make([]byte, 4096)
	var n int64
	for {
		k, err := r.Read(buf)
		if k > 0 {
			if _, werr := w.Write(buf[:k]); werr != nil {
				return n, nil // the browser left
			}
			n += int64(k)
			if f != nil {
				f.Flush()
			}
		}
		if err == io.EOF {
			return n, nil
		}
		if err != nil {
			return n, err
		}
	}
}
