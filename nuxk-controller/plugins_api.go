package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"regexp"
	"strings"
	"sync"
	"time"
)

// PluginHost is the web/API side of the plugin host: it asks the supervisor
// (root, over its unix socket) for everything that needs rights.
type PluginHost struct {
	Socket string // "" = no supervisor: the controller runs without plugins
	HTTP   *http.Client

	mu       sync.Mutex
	releases map[string]releasesCache
}

type releasesCache struct {
	at   time.Time
	list []Release
	err  string
}

// Release is one version of a plugin, as its source publishes it.
type Release struct {
	Tag        string `json:"tag"`
	Name       string `json:"name,omitempty"`
	Prerelease bool   `json:"prerelease"`
	Published  string `json:"published_at,omitempty"`
	URL        string `json:"url,omitempty"`
	Version    string `json:"version,omitempty"`
	Channel    string `json:"channel,omitempty"`
	ReleaseID  int64  `json:"release_id,omitempty"`
}

func NewPluginHost(socket string) *PluginHost {
	return &PluginHost{Socket: socket, HTTP: &http.Client{Timeout: 10 * time.Second}, releases: map[string]releasesCache{}}
}

var errNoHost = errors.New("контроллер запущен без хоста плагинов")
var errGPBusy = errors.New("GP занят: дождитесь завершения операции")

func (h *PluginHost) call(req supReq) (supResp, error) {
	if h == nil || h.Socket == "" {
		return supResp{}, errNoHost
	}
	c, err := net.DialTimeout("unix", h.Socket, 3*time.Second)
	if err != nil {
		return supResp{}, fmt.Errorf("хост плагинов не отвечает: %w", err)
	}
	defer c.Close()
	c.SetDeadline(time.Now().Add(15 * time.Second))
	if err := json.NewEncoder(c).Encode(req); err != nil {
		return supResp{}, err
	}
	var resp supResp
	if err := json.NewDecoder(io.LimitReader(c, 4<<20)).Decode(&resp); err != nil {
		return supResp{}, err
	}
	if !resp.OK {
		return resp, errors.New(resp.Error)
	}
	return resp, nil
}

// gpLease is held until the proxy's upstream call completes or its
// controller process exits. The supervisor owns the actual switch lock.
func (h *PluginHost) gpLease() (net.Conn, error) {
	if h == nil || h.Socket == "" {
		return nil, errNoHost
	}
	c, err := net.DialTimeout("unix", h.Socket, 3*time.Second)
	if err != nil {
		return nil, err
	}
	c.SetDeadline(time.Now().Add(5 * time.Second))
	err = json.NewEncoder(c).Encode(supReq{Op: "gp_lease", Name: "gp"})
	if err == nil {
		var resp supResp
		err = json.NewDecoder(io.LimitReader(c, 4<<10)).Decode(&resp)
		switch {
		case err != nil:
		case resp.OK:
			c.SetDeadline(time.Time{})
			return c, nil
		case resp.Busy:
			err = errGPBusy
		default:
			err = errors.New(resp.Error)
		}
	}
	c.Close()
	return nil, err
}

// LogsSince is the host's own log after its seq.
func (h *PluginHost) LogsSince(after uint64) ([]LogEntry, error) {
	r, err := h.call(supReq{Op: "logs", After: after})
	return r.Logs, err
}

// Debug reads the host's debug switch; SetDebug switches it.
func (h *PluginHost) Debug() (LogDebugState, error) { return h.debug(supReq{Op: "debug"}) }

func (h *PluginHost) SetDebug(on bool, minutes int) (LogDebugState, error) {
	return h.debug(supReq{Op: "debug", Set: true, On: on, Minutes: minutes})
}

func (h *PluginHost) debug(req supReq) (LogDebugState, error) {
	r, err := h.call(req)
	if err != nil {
		return LogDebugState{}, err
	}
	if r.Debug == nil {
		return LogDebugState{}, errors.New("хост плагинов не знает отладки")
	}
	return *r.Debug, nil
}

// List returns the plugins, or nil when there is no host.
func (h *PluginHost) List() ([]PluginInfo, error) {
	r, err := h.call(supReq{Op: "list"})
	return r.Plugins, err
}

// Get returns one plugin's row.
func (h *PluginHost) Get(name string) (PluginInfo, bool) {
	list, err := h.List()
	if err != nil {
		return PluginInfo{}, false
	}
	for _, p := range list {
		if p.Name == name {
			return p, true
		}
	}
	return PluginInfo{}, false
}

// Releases lists a plugin's published versions (GitHub releases), cached.
func (h *PluginHost) Releases(ctx context.Context, p PluginInfo) ([]Release, error) {
	repo, ok := strings.CutPrefix(p.Releases, "github:")
	if !ok {
		return nil, errors.New("у плагина нет источника версий")
	}
	gp := p.Name == "gp"
	cacheKey := repo
	if gp {
		cacheKey = "gp:" + repo
	}
	h.mu.Lock()
	c, hit := h.releases[cacheKey]
	h.mu.Unlock()
	if hit && time.Since(c.at) < 30*time.Minute {
		if c.err != "" {
			return nil, errors.New(c.err)
		}
		return c.list, nil
	}
	list, err := h.fetchReleases(ctx, repo, gp)
	c = releasesCache{at: time.Now(), list: list}
	if err != nil {
		c.err = err.Error()
	}
	h.mu.Lock()
	h.releases[cacheKey] = c
	h.mu.Unlock()
	return list, err
}

var githubAPI = "https://api.github.com"

func (h *PluginHost) fetchReleases(ctx context.Context, repo string, gp bool) ([]Release, error) {
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, githubAPI+"/repos/"+repo+"/releases?per_page=20", nil)
	req.Header.Set("Accept", "application/vnd.github+json")
	resp, err := h.HTTP.Do(req)
	if err != nil {
		return nil, fmt.Errorf("GitHub недоступен: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("GitHub ответил HTTP %d", resp.StatusCode)
	}
	var raw []struct {
		Tag        string `json:"tag_name"`
		Name       string `json:"name"`
		Draft      bool   `json:"draft"`
		Prerelease *bool  `json:"prerelease"`
		Published  string `json:"published_at"`
		URL        string `json:"html_url"`
		Body       string `json:"body"`
		ID         int64  `json:"id"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 2<<20)).Decode(&raw); err != nil {
		return nil, err
	}
	out := []Release{}
	for _, r := range raw {
		if r.Draft || !versionRe.MatchString(r.Tag) {
			continue
		}
		release := Release{Tag: r.Tag, Name: r.Name, Prerelease: r.Prerelease != nil && *r.Prerelease, Published: r.Published, URL: r.URL}
		if gp {
			if r.Prerelease == nil {
				continue
			}
			release.Version, release.Channel = gpReleaseStage(r.Tag, r.Body, *r.Prerelease)
			if release.Channel == "" {
				continue
			}
			release.ReleaseID = r.ID
		}
		out = append(out, release)
	}
	return out, nil
}

var (
	gpReleaseTag = regexp.MustCompile(`^v([0-9]+\.[0-9]+\.[0-9]+(?:(?:a|b|rc)[0-9]+)?(?:\.post[0-9]+)?)(?:-alpha\.[0-9]+)?$`)
	gpStageMark  = regexp.MustCompile(`<!--\s*gp-release-stage:\s*([a-z]+)\s*-->`)
)

// gpReleaseStage follows the Core catalog's stage rules. The Git ref is kept
// separately because historical stable releases can have an alpha-named ref.
func gpReleaseStage(tag, notes string, prerelease bool) (version, channel string) {
	match := gpReleaseTag.FindStringSubmatch(tag)
	if match == nil {
		return "", ""
	}
	marks := gpStageMark.FindAllStringSubmatch(notes, -1)
	switch {
	case len(marks) == 1 && strings.Count(notes, "gp-release-stage") == 1:
		channel = marks[0][1]
	case strings.Contains(notes, "gp-release-stage"):
		return "", ""
	case !prerelease:
		channel = "stable"
	case tag == "v0.5.0":
		channel = "alpha"
	default:
		channel = "prerelease"
	}
	switch channel {
	case "stable", "alpha", "prerelease":
		if prerelease == (channel != "stable") {
			return match[1], channel
		}
	}
	return "", ""
}

// --- HTTP: /ctl/v1/plugins ---------------------------------------------------

// PluginsState is GET /ctl/v1/plugins.
type PluginsState struct {
	Host    bool         `json:"host"`
	Reason  string       `json:"reason,omitempty"`
	Plugins []PluginInfo `json:"plugins"`
}

func (h *PluginHost) routes(mux *http.ServeMux) {
	mux.HandleFunc("GET /ctl/v1/plugins", func(w http.ResponseWriter, r *http.Request) {
		list, err := h.List()
		st := PluginsState{Host: err == nil, Plugins: list}
		if err != nil {
			st.Reason, st.Plugins = err.Error(), []PluginInfo{}
		}
		writeJSON(w, http.StatusOK, st)
	})
	mux.HandleFunc("POST /ctl/v1/plugins/{name}/{op}", func(w http.ResponseWriter, r *http.Request) {
		op := r.PathValue("op")
		switch op {
		case "install", "enable", "disable", "restart", "rollback":
		default:
			writeErr(w, http.StatusNotFound, "bad_op", "нет такого действия: "+op)
			return
		}
		var body struct {
			Version string `json:"version"`
		}
		if op == "install" && r.ContentLength != 0 {
			if !decode(w, r, &body) {
				return
			}
		}
		if _, err := h.call(supReq{Op: op, Name: r.PathValue("name"), Version: body.Version}); err != nil {
			code := http.StatusConflict
			if errors.Is(err, errNoHost) {
				code = http.StatusServiceUnavailable
			}
			writeErr(w, code, "plugin_"+op, err.Error())
			return
		}
		writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
	})
	mux.HandleFunc("GET /ctl/v1/plugins/{name}/log", func(w http.ResponseWriter, r *http.Request) {
		which := "run"
		if r.URL.Query().Get("which") == "install" {
			which = "install"
		}
		resp, err := h.call(supReq{Op: "log", Name: r.PathValue("name"), Which: which})
		if err != nil {
			writeErr(w, http.StatusServiceUnavailable, "plugin_log", err.Error())
			return
		}
		writeJSON(w, http.StatusOK, map[string]string{"log": resp.Log})
	})
	mux.HandleFunc("GET /ctl/v1/plugins/{name}/releases", func(w http.ResponseWriter, r *http.Request) {
		p, ok := h.Get(r.PathValue("name"))
		if !ok {
			writeErr(w, http.StatusNotFound, "no_plugin", "нет такого плагина")
			return
		}
		list, err := h.Releases(r.Context(), p)
		if err != nil {
			writeErr(w, http.StatusBadGateway, "releases", err.Error())
			return
		}
		writeJSON(w, http.StatusOK, list)
	})
}
