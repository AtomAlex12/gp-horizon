package api

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/netip"
	"time"

	"nuxk.dev/horizon/core/internal/engine/warp"
	"nuxk.dev/horizon/core/internal/warpscout"
)

func (d Deps) scoutContext() context.Context {
	if d.Life != nil {
		return d.Life
	}
	return context.Background()
}

func scoutDecode(w http.ResponseWriter, r *http.Request, model any) bool {
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 8192))
	decoder.DisallowUnknownFields()
	if decoder.Decode(model) == nil && decoder.Decode(new(any)) == io.EOF {
		return true
	}
	writeErr(w, http.StatusBadRequest, "bad_body", "Некорректные параметры WARPSCOUT")
	return false
}

func scoutError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, warpscout.ErrInvalidOptions), errors.Is(err, warpscout.ErrInvalidSelection), errors.Is(err, warpscout.ErrInvalidName):
		writeErr(w, http.StatusBadRequest, "scout_invalid", err.Error())
	case errors.Is(err, warpscout.ErrProfileNotFound):
		writeErr(w, http.StatusNotFound, "scout_profile_not_found", err.Error())
	case errors.Is(err, warpscout.ErrKeeneticProtocol):
		writeErr(w, http.StatusBadRequest, "scout_incompatible_profile", err.Error())
	case errors.Is(err, warpscout.ErrUnavailable), errors.Is(err, warpscout.ErrBusy), errors.Is(err, warpscout.ErrNotRegistered), errors.Is(err, warpscout.ErrNoRunningJob):
		writeErr(w, http.StatusConflict, "scout_unavailable", err.Error())
	default:
		writeErr(w, http.StatusInternalServerError, "scout_failed", "WARPSCOUT: не удалось выполнить операцию")
	}
}

func (d Deps) scoutReady(w http.ResponseWriter) bool {
	w.Header().Set("Cache-Control", "no-store")
	if d.ScoutDisabled != "" {
		writeErr(w, http.StatusConflict, "scout_firmware_unsupported", d.ScoutDisabled)
		return false
	}
	if d.Scout == nil {
		scoutError(w, warpscout.ErrUnavailable)
		return false
	}
	return true
}

func (d Deps) handleScout(w http.ResponseWriter, _ *http.Request) {
	if d.ScoutDisabled != "" {
		w.Header().Set("Cache-Control", "no-store")
		writeJSON(w, http.StatusOK, warpscout.Status{
			Profiles: []warpscout.Profile{}, UnavailableReason: d.ScoutDisabled,
		})
		return
	}
	if d.scoutReady(w) {
		writeJSON(w, http.StatusOK, d.Scout.Status())
	}
}

func (d Deps) handleScoutRegister(w http.ResponseWriter, _ *http.Request) {
	if !d.scoutReady(w) {
		return
	}
	if err := d.Scout.Register(d.scoutContext()); err != nil {
		scoutError(w, err)
		return
	}
	writeJSON(w, http.StatusAccepted, d.Scout.Status())
}

func (d Deps) handleScoutPreview(w http.ResponseWriter, r *http.Request) {
	var options warpscout.Options
	if !d.scoutReady(w) || !scoutDecode(w, r, &options) {
		return
	}
	args, err := d.Scout.Preview(options)
	if err != nil {
		scoutError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string][]string{"args": args})
}

func (d Deps) handleScoutStart(w http.ResponseWriter, r *http.Request) {
	var options warpscout.Options
	if !d.scoutReady(w) || !scoutDecode(w, r, &options) {
		return
	}
	if err := d.Scout.Start(d.scoutContext(), options); err != nil {
		scoutError(w, err)
		return
	}
	writeJSON(w, http.StatusAccepted, d.Scout.Status())
}

func (d Deps) handleScoutStop(w http.ResponseWriter, _ *http.Request) {
	if !d.scoutReady(w) {
		return
	}
	if err := d.Scout.Stop(); err != nil {
		scoutError(w, err)
		return
	}
	writeJSON(w, http.StatusAccepted, d.Scout.Status())
}

func (d Deps) handleScoutSave(w http.ResponseWriter, r *http.Request) {
	var body struct {
		RunID    string `json:"run_id"`
		Endpoint string `json:"endpoint"`
		Name     string `json:"name"`
	}
	if !d.scoutReady(w) || !scoutDecode(w, r, &body) {
		return
	}
	profile, err := d.Scout.Save(body.RunID, body.Endpoint, body.Name)
	if err != nil {
		scoutError(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, profile)
}

func (d Deps) handleScoutKeeneticDownload(w http.ResponseWriter, r *http.Request) {
	if !d.scoutReady(w) {
		return
	}
	data, err := d.Scout.KeeneticConfig(r.PathValue("id"))
	if err != nil {
		scoutError(w, err)
		return
	}
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Content-Disposition", `attachment; filename="warp-keenetic.conf"`)
	w.Header().Set("X-Content-Type-Options", "nosniff")
	_, _ = w.Write(data)
}

func (d Deps) handleScoutApply(w http.ResponseWriter, r *http.Request) {
	if !d.scoutReady(w) {
		return
	}
	id := r.PathValue("id")
	profile, config, err := d.Scout.Config(id)
	if err != nil {
		scoutError(w, err)
		return
	}
	if profile.Protocol == "awg" || profile.Protocol == "wg" {
		if d.Warp == nil || d.Warp.Status().NativeInterface == "" {
			writeErr(w, http.StatusConflict, "warp_native_required", "Для применения профиля нужен штатный WireGuard и KeeneticOS (NDMS) 5.2.0 или новее")
			return
		}
	}
	if d.Warp == nil {
		writeErr(w, http.StatusConflict, "warp_unavailable", warp.ErrProfileUnavailable.Error())
		return
	}
	ctx, cancel := context.WithTimeout(d.scoutContext(), 90*time.Second)
	finish := func() {
		cancel()
		if d.Ctl != nil {
			d.Ctl.Kick()
		}
	}
	switch profile.Protocol {
	case "awg", "wg":
		err = d.Warp.QueueNativeProfile(ctx, d.Plane, id, profile.Protocol, config, finish)
	case "masque", "masque-h2":
		endpoint, parseErr := netip.ParseAddrPort(profile.Endpoint)
		if parseErr != nil {
			err = warp.ErrProfileUnavailable
			break
		}
		err = d.Warp.QueueMASQUE(ctx, d.Plane, warp.MASQUEProfile{
			ID: id, Config: config, SNI: profile.SNI, Port: profile.Port,
			HTTP2: profile.Protocol == "masque-h2", IPv6: endpoint.Addr().Is6(),
		}, finish)
	default:
		err = warp.ErrProfileUnavailable
	}
	if err != nil {
		cancel()
		writeErr(w, http.StatusConflict, "warp_unavailable", err.Error())
		return
	}
	writeJSON(w, http.StatusAccepted, d.Warp.Status())
}
