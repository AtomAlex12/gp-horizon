package api

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"

	"nuxk.dev/horizon/core/internal/plane/keenetic"
)

func (d Deps) handleVPNPolicy(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if d.Keenetic == nil {
		writeErr(w, http.StatusServiceUnavailable, "vpn_policy_unavailable", "Политика входящих VPN недоступна на этом узле")
		return
	}
	var update keenetic.VPNPolicyUpdate
	if r.Method == http.MethodPut {
		decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096))
		decoder.DisallowUnknownFields()
		if err := decoder.Decode(&update); err != nil || decoder.Decode(new(any)) != io.EOF ||
			update.ID == "" || update.Interface == "" ||
			(update.Mode != keenetic.VPNPolicyHorizon && update.Mode != keenetic.VPNPolicyDirect) ||
			(update.BaseMode != keenetic.VPNPolicyHorizon && update.BaseMode != keenetic.VPNPolicyDirect && update.BaseMode != keenetic.VPNPolicyOther) {
			writeErr(w, http.StatusBadRequest, "bad_vpn_policy", "Укажите сервер, интерфейс и маршрут «Horizon» или «Напрямую»")
			return
		}
		if (update.DNSMode != "" || update.BaseDNSMode != "") &&
			(!update.DNSMode.Valid() || !update.BaseDNSMode.Valid() || update.Mode != update.BaseMode) {
			writeErr(w, http.StatusBadRequest, "bad_vpn_dns", "Укажите новый и предыдущий режим DNS для текущего маршрута VPN")
			return
		}
	}
	global := d.VPNGlobal
	var unconfirmed bool
	if s := d.Devices; s != nil {
		s.mu.Lock()
		defer s.mu.Unlock()
		if s.withRoutingScope != nil {
			var err error
			global, err = s.globalRouting()
			if err != nil {
				writeErr(w, http.StatusServiceUnavailable, "vpn_policy_unavailable", err.Error())
				return
			}
		}
		unconfirmed = s.scopeUnknown
	}
	const confirmScope = "Сначала подтвердите режим маршрутизации в настройках Horizon."
	if r.Method == http.MethodGet {
		view, err := d.Keenetic.VPNPolicies(r.Context())
		if err != nil {
			writeErr(w, http.StatusServiceUnavailable, "vpn_policy_unavailable", err.Error())
			return
		}
		if unconfirmed {
			for i := range view.Servers {
				row := &view.Servers[i]
				row.Writable, row.DNSWritable = false, false
				row.Reason = confirmScope
			}
		}
		writeJSON(w, http.StatusOK, vpnViewForScope(view, global))
		return
	}
	if unconfirmed {
		writeErr(w, http.StatusConflict, "scope_unconfirmed", confirmScope)
		return
	}
	if global {
		writeErr(w, http.StatusConflict, "global_routing", "Управление входящими VPN доступно в режиме «По политикам».")
		return
	}
	view, err := d.Keenetic.SetVPNPolicy(r.Context(), update)
	if errors.Is(err, keenetic.ErrVPNPolicyConflict) {
		writeErr(w, http.StatusConflict, "vpn_policy_changed", "Назначение VPN изменилось или недоступно. Обновите список входящих VPN.")
		return
	}
	if err != nil {
		writeErr(w, http.StatusServiceUnavailable, "vpn_policy_apply_failed", err.Error())
		return
	}
	writeJSON(w, http.StatusOK, vpnViewForScope(view, global))
}

func vpnViewForScope(view keenetic.VPNPolicyView, global bool) keenetic.VPNPolicyView {
	if global {
		view.Global = true
		for i := range view.Servers {
			view.Servers[i].Writable, view.Servers[i].DNSWritable = false, false
		}
	}
	return view
}
