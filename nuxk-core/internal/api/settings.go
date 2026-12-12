package api

import (
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"time"

	"nuxk.dev/horizon/core/internal/config"
	"nuxk.dev/horizon/core/internal/plane"
)

type systemSettings struct {
	Polling         config.PollingIntervals `json:"polling"`
	Defaults        config.PollingIntervals `json:"defaults"`
	IPv6Deny        bool                    `json:"ipv6_deny"`
	HorizonScope    config.HorizonScope     `json:"horizon_scope,omitempty"`
	ScopeConfigured bool                    `json:"horizon_scope_configured,omitempty"`
	RoutingWarning  string                  `json:"routing_warning,omitempty"`
	ScopeUnknown    bool                    `json:"routing_unconfirmed,omitempty"`
	PlaneEverySec   int64                   `json:"plane_every_sec,omitempty"`
	PlaneDefaultSec int64                   `json:"plane_every_default_sec,omitempty"`
}

func (d Deps) handleSettings(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if d.ConfigPath == "" {
		writeErr(w, http.StatusNotFound, "settings_unavailable", "Настройки этого узла недоступны.")
		return
	}
	if r.Method == http.MethodPut {
		var next struct {
			HorizonScope config.HorizonScope `json:"horizon_scope"`
			InfoEvery    *int64              `json:"info_every_sec"`
			ProbeEvery   *int64              `json:"probe_every_sec"`
			PlaneEvery   *int64              `json:"plane_every_sec"`
		}
		decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1024))
		decoder.DisallowUnknownFields()
		if err := decoder.Decode(&next); err != nil || decoder.Decode(new(any)) != io.EOF {
			writeErr(w, http.StatusBadRequest, "bad_body", "Проверьте значения настроек.")
			return
		}
		switch {
		case next.HorizonScope != "":
			if !next.HorizonScope.Valid() || next.InfoEvery != nil || next.ProbeEvery != nil || next.PlaneEvery != nil {
				writeErr(w, http.StatusBadRequest, "bad_scope", config.ErrHorizonScope.Error())
				return
			}
			if d.Devices == nil || d.Devices.withRoutingScope == nil {
				writeErr(w, http.StatusConflict, "scope_unavailable", "Режим маршрутизации на этом узле недоступен.")
				return
			}
			_ = http.NewResponseController(w).SetWriteDeadline(time.Now().Add(125 * time.Second))
			if err := d.Devices.saveRoutingScope(r.Context(), d.ConfigPath, next.HorizonScope); err != nil {
				slog.Warn("не удалось переключить режим маршрутизации Horizon", "err", err)
				writeErr(w, http.StatusConflict, "scope_failed", err.Error())
				return
			}
		default:
			if next.InfoEvery == nil || next.ProbeEvery == nil {
				writeErr(w, http.StatusBadRequest, "bad_settings", config.ErrPollingInterval.Error())
				return
			}
			if next.PlaneEvery != nil && d.Plane == nil {
				writeErr(w, http.StatusConflict, "plane_unavailable", "Сверка списков на этом узле недоступна.")
				return
			}
			if err := d.savePolling(w, config.PollingIntervals{InfoEverySec: *next.InfoEvery, ProbeEverySec: *next.ProbeEvery}, next.PlaneEvery); err != nil {
				return
			}
		}
	}
	d.settingsMu.Lock()
	out := systemSettings{Polling: d.Ctl.Polling(), Defaults: config.DefaultPolling(), IPv6Deny: d.PlaneIPv6Deny}
	if d.Plane != nil {
		out.PlaneEverySec = int64(d.Plane.Every() / time.Second)
		out.PlaneDefaultSec = int64(plane.DefaultReconcileEvery / time.Second)
	}
	d.settingsMu.Unlock()
	if s := d.Devices; s != nil && s.withRoutingScope != nil {
		s.mu.Lock()
		mode, err := s.effectiveScope()
		out.RoutingWarning = s.warning
		out.ScopeConfigured = s.routingScope.Valid()
		out.ScopeUnknown = s.scopeUnknown
		s.mu.Unlock()
		if err != nil {
			out.RoutingWarning = err.Error()
		} else {
			out.HorizonScope = mode
		}
	}
	writeJSON(w, http.StatusOK, out)
}

func (d Deps) savePolling(w http.ResponseWriter, next config.PollingIntervals, every *int64) error {
	d.settingsMu.Lock()
	defer d.settingsMu.Unlock()
	err := d.Ctl.SavePolling(d.ConfigPath, next, every)
	if err != nil {
		if errors.Is(err, config.ErrPollingInterval) {
			writeErr(w, http.StatusBadRequest, "bad_settings", err.Error())
		} else {
			slog.Warn("не удалось сохранить интервалы опроса", "err", err)
			writeErr(w, http.StatusInternalServerError, "settings_failed", "Не удалось записать настройки на узле.")
		}
	} else if every != nil {
		d.Plane.SetEvery(time.Duration(*every) * time.Second)
	}
	return err
}
