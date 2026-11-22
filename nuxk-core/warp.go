package main

import (
	"context"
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
	"nuxk.dev/horizon/core/internal/warpscout"
)

type warpWiring struct {
	mux       *warp.Mux
	addr      string
	native    *keeneticwg.Adapter
	userspace bool
}

func makeWarp(cfg config.Config, saved plane.Desired) warpWiring {
	return makeWarpWithDiscovery(cfg, saved, keeneticwg.NewManaged)
}

func makeWarpWithDiscovery(cfg config.Config, saved plane.Desired, discover func(context.Context, string) (*keeneticwg.Adapter, error)) warpWiring {
	w := warpWiring{addr: cfg.WarpAWGDNSAddr()}
	if _, err := os.Stat(cfg.Engines.Usque); err != nil {
		return w
	}
	var adapter engine.Engine
	var reason string
	native := keeneticwg.New(cfg.WarpNativeIface, cfg.WarpNativeDevice)
	var nativeErr error
	if cfg.WarpNativeIface == "" && cfg.WarpNativeDevice == "" &&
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
