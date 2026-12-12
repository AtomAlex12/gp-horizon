package api

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"slices"
	"sync"

	"nuxk.dev/horizon/core/internal/config"
	"nuxk.dev/horizon/core/internal/plane/keenetic"
	"nuxk.dev/horizon/core/internal/state"
)

const deviceScopeState = "nfqws2-device-scope"

type deviceScopePolicy struct {
	Mode     string   `json:"mode"`
	Selected []string `json:"selected"`
}

type deviceScopeView struct {
	deviceScopePolicy
	Devices []keenetic.Client `json:"devices"`
	Warning string            `json:"warning,omitempty"`
}

// DeviceScopes is shared by the standalone router UI and controller proxy.
type DeviceScopes struct {
	mu               sync.Mutex
	store            *state.Store
	clients          func(context.Context) ([]keenetic.Client, error)
	apply            func(context.Context, string, []string) error
	horizon          func(context.Context, []string) error
	nativeHorizon    func(context.Context) ([]string, error)
	adoptHorizon     func(context.Context, []string) error
	nativeWarning    string
	nativeDirty      bool
	horizonSelected  bool
	warning          string
	routingScope     config.HorizonScope
	scopeUnknown     bool
	withRoutingScope func(context.Context, bool, func() error) error
}

func NewDeviceScopes(store *state.Store, clients func(context.Context) ([]keenetic.Client, error), apply func(context.Context, string, []string) error) *DeviceScopes {
	return &DeviceScopes{store: store, clients: clients, apply: apply}
}

func (s *DeviceScopes) load() (deviceScopePolicy, error) {
	p := deviceScopePolicy{Mode: "all", Selected: []string{}}
	err := s.store.LoadJSON(deviceScopeState, &p)
	return p, err
}

// Restore is called before the engine watchdog starts on a router reboot.
func (s *DeviceScopes) Restore(ctx context.Context) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	err := s.restore(ctx)
	s.scopeUnknown = err != nil && s.withRoutingScope != nil
	if err != nil {
		s.warning = err.Error()
	} else {
		s.warning = ""
	}
	return err
}

func (s *DeviceScopes) view(ctx context.Context) (deviceScopeView, error) {
	p, err := s.load()
	if err != nil {
		return deviceScopeView{}, err
	}
	devices, err := s.clients(ctx)
	if devices == nil {
		devices = []keenetic.Client{}
	}
	return deviceScopeView{deviceScopePolicy: p, Devices: devices, Warning: s.warning}, err
}

func (d Deps) handleDeviceScopes(w http.ResponseWriter, r *http.Request) {
	s := d.Devices
	if s == nil {
		writeErr(w, http.StatusServiceUnavailable, "device_scope_unavailable", "Отбор устройств NFQWS2 на этом узле недоступен")
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	global, err := s.globalRouting()
	if err != nil {
		writeErr(w, http.StatusServiceUnavailable, "device_scope_unavailable", err.Error())
		return
	}
	if global && r.Method != http.MethodGet {
		writeErr(w, http.StatusConflict, "global_routing", "Разделение устройств выключено в настройках маршрутизации.")
		return
	}
	if s.scopeUnknown && r.Method != http.MethodGet {
		writeErr(w, http.StatusConflict, "scope_unconfirmed", "Сначала подтвердите режим маршрутизации в настройках Horizon.")
		return
	}
	view, err := s.view(r.Context())
	if err != nil {
		writeErr(w, http.StatusServiceUnavailable, "device_scope_unavailable", err.Error())
		return
	}
	active, err := s.loadHorizon()
	if err != nil {
		writeErr(w, http.StatusServiceUnavailable, "device_scope_unavailable", err.Error())
		return
	}
	if s.routingScope == config.ScopeGlobal {
		view.deviceScopePolicy = deviceScopePolicy{Mode: "all", Selected: []string{}}
	} else if active.members() != nil {
		if r.Method != http.MethodGet {
			writeErr(w, http.StatusConflict, "device_policy_active", "Устройства управляются общей политикой Horizon")
			return
		}
		if active.Selected != nil {
			view.deviceScopePolicy = deviceScopePolicy{Mode: "selected", Selected: *active.Selected}
		} else {
			view.deviceScopePolicy = horizonNFQWSPolicy(active.Excluded)
		}
	}
	if r.Method == http.MethodGet {
		writeJSON(w, http.StatusOK, view)
		return
	}
	var next deviceScopePolicy
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&next); err != nil || dec.Decode(new(any)) != io.EOF {
		writeErr(w, http.StatusBadRequest, "bad_device_scope", "Некорректный запрос настройки NFQWS2")
		return
	}
	if next.Selected == nil || !next.valid(view) {
		writeErr(w, http.StatusBadRequest, "bad_device_scope", "Выберите режим и зарегистрированные устройства без повторов")
		return
	}
	if next.Mode == "all" {
		next.Selected = []string{}
	}
	slices.Sort(next.Selected)
	if next.Mode != view.Mode || !slices.Equal(next.Selected, view.Selected) || s.warning != "" {
		ctx := context.WithoutCancel(r.Context())
		if err := s.apply(ctx, next.Mode, next.Selected); err != nil {
			s.warning = err.Error()
			writeErr(w, http.StatusConflict, "device_scope_apply_failed", err.Error())
			return
		}
		if err := s.store.SaveJSON(deviceScopeState, next); err != nil {
			// A browser can disconnect while a change is being applied. The
			// previous scope still has to be put back if persistence fails.
			err = errors.Join(err, s.apply(ctx, view.Mode, view.Selected))
			s.warning = err.Error()
			writeErr(w, http.StatusInternalServerError, "device_scope_save_failed", err.Error())
			return
		}
		s.warning = ""
	}
	view.deviceScopePolicy = next
	view.Warning = s.warning
	writeJSON(w, http.StatusOK, view)
}

func (p deviceScopePolicy) valid(current deviceScopeView) bool {
	if p.Mode != "all" && p.Mode != "selected" && p.Mode != "excluded" {
		return false
	}
	known := make(map[string]bool, len(current.Devices)+len(current.Selected))
	for _, client := range current.Devices {
		known[client.ID] = true
	}
	for _, id := range current.Selected {
		known[id] = true
	}
	for _, id := range p.Selected {
		if !known[id] {
			return false
		}
		delete(known, id)
	}
	return true
}
