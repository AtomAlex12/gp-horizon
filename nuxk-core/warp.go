package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"nuxk.dev/horizon/core/internal/config"
	"nuxk.dev/horizon/core/internal/engine"
	"nuxk.dev/horizon/core/internal/engine/amneziawg"
	"nuxk.dev/horizon/core/internal/engine/keeneticwg"
	"nuxk.dev/horizon/core/internal/engine/usque"
	"nuxk.dev/horizon/core/internal/engine/warp"
	"nuxk.dev/horizon/core/internal/plane"
	"nuxk.dev/horizon/core/internal/plane/entware"
	"nuxk.dev/horizon/core/internal/plane/keenetic"
	"nuxk.dev/horizon/core/internal/state"
	"nuxk.dev/horizon/core/internal/warpscout"
)

type warpWiring struct {
	mux       *warp.Mux
	addr      string
	native    *keeneticwg.Adapter
	userspace bool
}

func makeWarp(cfg config.Config, saved plane.Desired, firmwareErr error) warpWiring {
	return makeWarpWithDiscovery(cfg, saved, firmwareErr, keeneticwg.NewManaged)
}

func makeWarpWithDiscovery(cfg config.Config, saved plane.Desired, firmwareErr error, discover func(context.Context, string) (*keeneticwg.Adapter, error)) warpWiring {
	w := warpWiring{addr: cfg.WarpAWGDNSAddr()}
	if _, err := os.Stat(cfg.Engines.Usque); err != nil {
		return w
	}
	if firmwareErr != nil && (saved.WarpTransport != plane.WarpAWG || saved.WarpNativeIface != "") {
		w.mux = warp.New(usque.New(cfg.Engines.Usque), nil, plane.WarpUSQUE)
		w.mux.ConfigureUnavailable(firmwareErr.Error())
		return w
	}
	var adapter engine.Engine
	var reason string
	var native *keeneticwg.Adapter
	if firmwareErr == nil {
		native = keeneticwg.New(cfg.WarpNativeIface, cfg.WarpNativeDevice)
	}
	var nativeErr error
	if firmwareErr == nil && cfg.WarpNativeIface == "" && cfg.WarpNativeDevice == "" &&
		cfg.Plane.Backend == "keenetic" && cfg.Plane.Apply && cfg.Plane.IfaceWarp != "" &&
		(saved.WarpTransport != plane.WarpAWG || saved.WarpNativeIface != "") {
		native, nativeErr = discover(context.Background(), saved.WarpNativeIface)
	}
	switch {
	case cfg.Plane.Backend != "keenetic":
		reason = "для переключения WARP включите маршрутизацию Keenetic (PLANE=keenetic)"
	case !cfg.Plane.Apply:
		reason = "для переключения WARP включите применение маршрутов Keenetic (PLANE_APPLY=1)"
	case cfg.Plane.IfaceWarp == "":
		reason = "для переключения WARP нужен настроенный интерфейс USQUE"
	case native != nil && (saved.WarpTransport != plane.WarpAWG || saved.WarpNativeIface == native.NativeInterface()):
		adapter, w.native = native, native
	case saved.WarpTransport == plane.WarpAWG && saved.WarpNativeIface != "":
		reason = "восстановите прежний интерфейс WireGuard Keenetic перед переключением WARP"
	case !entware.DedicatedAddress(w.addr):
		reason = "DNS WARP: нужен IPv4-адрес роутера в LAN и отдельный порт (WARP_AWG_DNS_ADDR)"
	default:
		if fi, err := os.Stat(cfg.WarpAWGDriver); err == nil && fi.Mode().IsRegular() {
			// Wire the adapter before the package exists. Each status read
			// and subsequent transition checks the current tools.
			adapter = amneziawg.New(cfg.WarpAWGDriver, filepath.Join(cfg.StateDir, "warp-awg.conf"))
			w.userspace = true
		} else if nativeErr != nil {
			reason = nativeErr.Error()
		} else {
			reason = "AmneziaWG: не найден драйвер warp-awg-device"
		}
	}
	w.mux = warp.New(usque.New(cfg.Engines.Usque), adapter, saved.WarpTransport)
	w.mux.ConfigureUnavailable(reason)
	return w
}

func restoreNativeWarpProfile(ctx context.Context, native *keeneticwg.Adapter, desired plane.Desired, scout *warpscout.Service) error {
	if native == nil || !native.ProfileConfigured() {
		return nil
	}
	var id string
	if saved := desired.WarpNativeProfile; saved != nil {
		if saved.Interface != native.NativeInterface() {
			return nil
		}
		id = saved.ID
	} else if desired.WarpNativeIface == native.NativeInterface() {
		info, err := native.Info(ctx)
		if err != nil {
			return err
		}
		// Older state recorded the interface only. Adopt a profile only when
		// its endpoint has one saved candidate and all settings match below.
		for _, profile := range scout.Status().Profiles {
			if profile.Endpoint != info.Endpoint || (profile.Protocol != "wg" && profile.Protocol != "awg") {
				continue
			}
			if id != "" {
				return nil
			}
			id = profile.ID
		}
	}
	if id == "" {
		return nil
	}
	profile, settings, err := scout.Config(id)
	if err != nil {
		return err
	}
	return native.RestoreProfile(ctx, id, profile.Protocol, settings)
}

func adoptManualNativeWarp(ctx context.Context, cfg config.Config, st *state.Store, native *keeneticwg.Adapter) error {
	intent, err := st.LoadDesired(engine.KindUsque)
	if err != nil {
		return err
	}
	if intent.Run != nil && !*intent.Run {
		return errors.New("WARP остановлен по сохранённой настройке Horizon")
	}
	router := keenetic.New(cfg.Plane.RCI)
	p := plane.NewManager(router, st, plane.Config{
		Apply: cfg.Plane.Apply, WarpNativeIface: native.NativeInterface(),
		Ifaces: map[plane.Mode]string{plane.ModeWarp: cfg.Plane.IfaceWarp, plane.ModeVless: cfg.Plane.IfaceVless},
	})
	legacy := &entware.Routing{Addr: cfg.WarpAWGDNSAddr(), Script: engine.Exec{Script: cfg.WarpAWGDriver}, RCI: router, Store: st}
	return p.AdoptNativeWarp(ctx, func(ctx context.Context) error {
		if err := native.Preflight(ctx); err != nil {
			return err
		}
		probe, err := native.Probe(ctx, nil)
		if err != nil {
			return err
		}
		if !probe.OK {
			return fmt.Errorf("проверка штатного WARP: %s", probe.Reason)
		}
		return nil
	}, func(ctx context.Context) error {
		if err := legacy.Script.Action(ctx, "stop-if-owned"); err != nil {
			return err
		}
		return legacy.Set(ctx, nil, false)
	})
}
