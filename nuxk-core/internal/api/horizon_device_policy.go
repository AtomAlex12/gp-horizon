package api

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"slices"
	"time"

	"nuxk.dev/horizon/core/internal/config"
	"nuxk.dev/horizon/core/internal/plane/keenetic"
)

const horizonDeviceState = "horizon-device-policy"

var errNativePolicyMissing = errors.New("Политика Horizon отсутствует в Keenetic. Примените её кнопкой «Сохранить»")

type horizonDeviceSelection struct {
	Excluded []string `json:"excluded"`
}

type savedHorizonPolicy struct {
	horizonDeviceSelection
	Selected *[]string `json:"selected,omitempty"`
}

func (p savedHorizonPolicy) members() []string {
	if p.Selected != nil {
		return *p.Selected
	}
	return p.Excluded
}

func (p savedHorizonPolicy) excluded(devices []keenetic.Client) []string {
	if p.Selected != nil {
		return complementHorizonClients(devices, *p.Selected)
	}
	return p.Excluded
}

func complementHorizonClients(devices []keenetic.Client, ids []string) []string {
	seen := make(map[string]bool, len(ids))
	for _, id := range ids {
		seen[id] = true
	}
	result := make([]string, 0, len(devices))
	for _, device := range devices {
		if !seen[device.ID] {
			result = append(result, device.ID)
		}
	}
	slices.Sort(result)
	return result
}

type horizonDeviceView struct {
	horizonDeviceSelection
	Devices []keenetic.Client `json:"devices"`
	Warning string            `json:"warning,omitempty"`
	Legacy  bool              `json:"legacy,omitempty"`
	Global  bool              `json:"global,omitempty"`
}

// ConfigureHorizon installs the router runtime before the service starts.
func (s *DeviceScopes) ConfigureHorizon(apply func(context.Context, []string) error) {
	s.horizon = apply
}

func (s *DeviceScopes) ConfigureNativeHorizon(read func(context.Context) ([]string, error), adopt func(context.Context, []string) error) {
	s.nativeHorizon = read
	s.adoptHorizon = adopt
}

// ConfigureSelectedHorizon makes the native Horizon policy include processed
// clients. The web API still presents the complement as its bypass list.
func (s *DeviceScopes) ConfigureSelectedHorizon(apply func(context.Context, []string) error, read func(context.Context) ([]string, error), adopt func(context.Context, []string) error) {
	s.ConfigureHorizon(apply)
	s.ConfigureNativeHorizon(read, adopt)
	s.horizonSelected = true
}

func horizonExclusionsWithDenied(excluded []string, devices []keenetic.Client) []string {
	result := slices.Clone(excluded)
	for _, device := range devices {
		if device.AccessDenied && !slices.Contains(result, device.ID) {
			result = append(result, device.ID)
		}
	}
	slices.Sort(result)
	return result
}

func (s *DeviceScopes) desiredMembers(excluded []string, devices []keenetic.Client) []string {
	if s.horizonSelected {
		return complementHorizonClients(devices, horizonExclusionsWithDenied(excluded, devices))
	}
	return excluded
}

func (s *DeviceScopes) saveHorizon(members []string) (savedHorizonPolicy, error) {
	var next savedHorizonPolicy
	if s.horizonSelected {
		next.Selected = &members
	} else {
		next.Excluded = members
	}
	return next, s.store.SaveJSON(horizonDeviceState, next)
}

// WatchNativeHorizon applies changes from Keenetic even with both UIs closed.
func (s *DeviceScopes) WatchNativeHorizon(ctx context.Context) {
	ticker := time.NewTicker(6 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			s.mu.Lock()
			if current, err := s.loadHorizon(); err == nil {
				s.acceptNativeHorizon(ctx, current)
			}
			s.mu.Unlock()
		}
	}
}

func (s *DeviceScopes) acceptNativeHorizon(ctx context.Context, current savedHorizonPolicy) (savedHorizonPolicy, error) {
	if s.routingScope == config.ScopeGlobal || s.scopeUnknown || s.nativeHorizon == nil || current.members() == nil {
		return current, nil
	}
	actual, err := s.nativeHorizon(ctx)
	if err == nil && actual == nil {
		err = errNativePolicyMissing
	}
	changed := !slices.Equal(actual, current.members()) || s.horizonSelected && current.Selected == nil
	if err == nil && (changed || s.nativeDirty) {
		err = s.adoptHorizon(context.WithoutCancel(ctx), actual)
		if err == nil && changed {
			var next savedHorizonPolicy
			next, err = s.saveHorizon(actual)
			if err == nil {
				current = next
			}
		}
		if err == nil && s.nativeDirty {
			s.warning = ""
		}
		s.nativeDirty = err != nil
	}
	s.nativeWarning = ""
	if err != nil {
		s.nativeWarning = err.Error()
	}
	return current, err
}

func (s *DeviceScopes) loadHorizon() (savedHorizonPolicy, error) {
	var p savedHorizonPolicy
	err := s.store.LoadJSON(horizonDeviceState, &p)
	return p, err
}

// HasSavedHorizonPolicy is read before DNS can register an upstream.
func (s *DeviceScopes) HasSavedHorizonPolicy() (bool, error) {
	if s.routingScope.Valid() {
		return true, nil // explicit scope is restored synchronously on startup
	}
	if s.withRoutingScope != nil {
		var pending routingScopeTransition
		if err := s.store.LoadJSON(routingScopeTransitionState, &pending); err != nil || pending.To.Valid() {
			return true, err
		}
	}
	p, err := s.loadHorizon()
	return p.members() != nil, err
}

func (s *DeviceScopes) restore(ctx context.Context) error {
	if s.withRoutingScope != nil {
		if handled, err := s.recoverRoutingScope(ctx); handled {
			return err
		}
		if s.routingScope.Valid() {
			return s.applyRoutingScope(ctx, s.routingScope, false, false)
		}
	}
	return s.restorePolicy(ctx)
}

func (s *DeviceScopes) restorePolicy(ctx context.Context) error {
	current, err := s.loadHorizon()
	if err != nil {
		return err
	}
	if current.members() != nil {
		if s.horizon == nil {
			return errors.New("общая политика устройств Horizon на этом агенте недоступна")
		}
		if s.nativeHorizon != nil {
			s.nativeDirty = true
			actual, err := s.nativeHorizon(ctx)
			if err != nil {
				return err
			}
			if actual != nil {
				err := s.adoptHorizon(ctx, actual)
				s.nativeDirty = err != nil
				if err != nil {
					return err
				}
				if !slices.Equal(actual, current.members()) || s.horizonSelected && current.Selected == nil {
					_, err = s.saveHorizon(actual)
					s.nativeDirty = err != nil
					return err
				}
				return nil
			}
		}
		members := current.members()
		migrating := s.horizonSelected && current.Selected == nil
		if migrating {
			devices, err := s.clients(ctx)
			if err != nil {
				return err
			}
			members = s.desiredMembers(current.Excluded, devices)
		}
		err := s.horizon(ctx, members)
		if err == nil && migrating {
			_, err = s.saveHorizon(members)
		}
		s.nativeDirty = err != nil
		return err
	}
	legacy, err := s.load()
	if err != nil {
		return err
	}
	if s.routingScope == config.ScopePolicy {
		return s.startPolicy(ctx, legacy)
	}
	return s.apply(ctx, legacy.Mode, legacy.Selected)
}

func horizonNFQWSPolicy(ids []string) deviceScopePolicy {
	if len(ids) == 0 {
		return deviceScopePolicy{Mode: "all", Selected: []string{}}
	}
	return deviceScopePolicy{Mode: "excluded", Selected: ids}
}

func proposedExclusions(legacy deviceScopeView) []string {
	switch legacy.Mode {
	case "excluded":
		if len(legacy.Selected) > 0 {
			return legacy.Selected
		}
	case "selected":
		return complementHorizonClients(legacy.Devices, legacy.Selected)
	}
	return []string{}
}

func (d Deps) handleHorizonDevicePolicy(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	s := d.Devices
	if s == nil || s.horizon == nil {
		writeErr(w, http.StatusServiceUnavailable, "device_policy_unavailable", "Общая политика устройств Horizon на этом узле недоступна")
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.scopeUnknown && r.Method != http.MethodGet {
		writeErr(w, http.StatusConflict, "scope_unconfirmed", "Сначала подтвердите режим маршрутизации в настройках Horizon.")
		return
	}
	global, err := s.globalRouting()
	if err != nil {
		writeErr(w, http.StatusServiceUnavailable, "device_policy_unavailable", err.Error())
		return
	}
	if global {
		if r.Method != http.MethodGet {
			writeErr(w, http.StatusConflict, "global_routing", "Разделение устройств выключено в настройках маршрутизации.")
			return
		}
		writeJSON(w, http.StatusOK, horizonDeviceView{
			horizonDeviceSelection: horizonDeviceSelection{Excluded: []string{}},
			Devices:                []keenetic.Client{}, Global: true, Warning: s.warning,
		})
		return
	}
	legacy, err := s.view(r.Context())
	if err != nil {
		writeErr(w, http.StatusServiceUnavailable, "device_policy_unavailable", err.Error())
		return
	}
	current, err := s.loadHorizon()
	if err != nil {
		writeErr(w, http.StatusServiceUnavailable, "device_policy_unavailable", err.Error())
		return
	}

	// Adoption also runs in the background. Observe once here so loading the
	// page and saving after an edit both use the same Keenetic membership.
	current, nativeErr := s.acceptNativeHorizon(r.Context(), current)
	warning := s.warning
	if s.nativeWarning != "" {
		warning = s.nativeWarning
	}
	view := horizonDeviceView{horizonDeviceSelection: horizonDeviceSelection{Excluded: current.excluded(legacy.Devices)}, Devices: legacy.Devices, Warning: warning}
	if current.members() == nil {
		view.Excluded = proposedExclusions(legacy)
		view.Legacy = legacy.Mode != "all"
	}
	if s.horizonSelected {
		view.Excluded = horizonExclusionsWithDenied(view.Excluded, legacy.Devices)
	}
	if r.Method == http.MethodGet {
		writeJSON(w, http.StatusOK, view)
		return
	}
	if nativeErr != nil && !errors.Is(nativeErr, errNativePolicyMissing) {
		writeErr(w, http.StatusConflict, "device_policy_sync_failed", nativeErr.Error())
		return
	}
	var update struct {
		horizonDeviceSelection
		BaseExcluded []string `json:"base_excluded"`
	}
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&update); err != nil || dec.Decode(new(any)) != io.EOF || update.Excluded == nil {
		writeErr(w, http.StatusBadRequest, "bad_device_policy", "Укажите список исключённых устройств Horizon")
		return
	}
	if update.BaseExcluded != nil {
		slices.Sort(update.BaseExcluded)
		if !slices.Equal(update.BaseExcluded, view.Excluded) {
			writeErr(w, http.StatusConflict, "device_policy_changed", "Назначения устройств изменились. Список обновлён, повторите перенос")
			return
		}
	}
	next := update.horizonDeviceSelection
	known := legacy
	if current.members() != nil {
		known.Selected = view.Excluded
	}
	if !(deviceScopePolicy{Mode: "excluded", Selected: next.Excluded}).valid(known) {
		writeErr(w, http.StatusBadRequest, "bad_device_policy", "Выберите зарегистрированные устройства без повторов")
		return
	}
	if s.horizonSelected {
		next.Excluded = horizonExclusionsWithDenied(next.Excluded, legacy.Devices)
	} else {
		slices.Sort(next.Excluded)
	}
	if current.members() != nil && slices.Equal(view.Excluded, next.Excluded) && warning == "" && (!s.horizonSelected || current.Selected != nil) {
		writeJSON(w, http.StatusOK, view)
		return
	}

	ctx := context.WithoutCancel(r.Context())
	rollback := func() error {
		if current.members() != nil {
			return s.horizon(ctx, s.desiredMembers(view.Excluded, legacy.Devices))
		}
		return errors.Join(s.horizon(ctx, nil), s.apply(ctx, legacy.Mode, legacy.Selected))
	}
	members := s.desiredMembers(next.Excluded, legacy.Devices)
	if err := s.horizon(ctx, members); err != nil {
		s.warning = errors.Join(err, rollback()).Error()
		writeErr(w, http.StatusConflict, "device_policy_apply_failed", s.warning)
		return
	}
	if _, err := s.saveHorizon(members); err != nil {
		s.warning = errors.Join(err, rollback()).Error()
		writeErr(w, http.StatusInternalServerError, "device_policy_save_failed", s.warning)
		return
	}
	s.warning = ""
	s.nativeWarning = ""
	s.nativeDirty = false
	writeJSON(w, http.StatusOK, horizonDeviceView{horizonDeviceSelection: next, Devices: legacy.Devices})
}
