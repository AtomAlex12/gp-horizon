package main

import (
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
)

type warpWiring struct {
	mux       *warp.Mux
	addr      string
	native    string
	userspace bool
}

func makeWarp(cfg config.Config, saved plane.Desired) warpWiring {
	w := warpWiring{addr: cfg.WarpAWGDNSAddr()}
	if _, err := os.Stat(cfg.Engines.Usque); err != nil {
		return w
	}
	var adapter engine.Engine
	var reason string
	native := keeneticwg.New(cfg.WarpNativeIface, cfg.WarpNativeDevice)
	switch {
	case cfg.Plane.Backend != "keenetic":
		reason = "для переключения WARP включите маршрутизацию Keenetic (PLANE=keenetic)"
	case !cfg.Plane.Apply:
		reason = "для переключения WARP включите применение маршрутов Keenetic (PLANE_APPLY=1)"
	case cfg.Plane.IfaceWarp == "":
		reason = "для переключения WARP нужен настроенный интерфейс USQUE"
	case native != nil && (saved.WarpTransport != plane.WarpAWG || saved.WarpNativeIface == cfg.WarpNativeIface):
		adapter, w.native = native, cfg.WarpNativeIface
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
		} else {
			reason = "AmneziaWG: не найден драйвер warp-awg-device"
		}
	}
	w.mux = warp.New(usque.New(cfg.Engines.Usque), adapter, saved.WarpTransport)
	w.mux.ConfigureUnavailable(reason)
	return w
}
