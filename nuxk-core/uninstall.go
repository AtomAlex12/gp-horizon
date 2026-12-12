package main

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"nuxk.dev/horizon/core/internal/config"
	"nuxk.dev/horizon/core/internal/engine/nfqws2"
	"nuxk.dev/horizon/core/internal/plane/entware"
	"nuxk.dev/horizon/core/internal/plane/keenetic"
	"nuxk.dev/horizon/core/internal/state"
)

func cleanupHorizon(configPath string) error {
	if _, err := os.Stat(configPath); err != nil {
		return err
	}
	cfg, err := config.Load(configPath)
	if err != nil {
		return err
	}
	if rci := strings.TrimRight(cfg.Plane.RCI, "/"); rci != "" && rci != "http://127.0.0.1:79" {
		return errors.New("удаление Horizon доступно только через локальный RCI 127.0.0.1:79")
	}
	router := keenetic.New(cfg.Plane.RCI)
	if configPath == "/opt/etc/nuxk/nuxk.conf" {
		store, err := state.Open(cfg.StateDir)
		if err != nil {
			return err
		}
		router.ConfigureDNSPort53(store, keenetic.DNSPort53Hook, filepath.Join(cfg.StateDir, "dns-port53.lock"))
		router.ConfigureTunnelPPE(store, keenetic.TunnelPPEHook, filepath.Join(cfg.StateDir, "tunnel-ppe.lock"))
	}
	addresses := []string{cfg.DNSAddr()}
	if awgDNS := cfg.WarpAWGDNSAddr(); entware.DedicatedAddress(awgDNS) && awgDNS != addresses[0] {
		addresses = append(addresses, awgDNS)
	}
	var clearPolicy func(context.Context) error
	if script := cfg.Engines.Nfqws2; script != "" {
		scope := nfqws2.New(script).DeviceScope(script, "")
		clearPolicy = func(ctx context.Context) error {
			return scope.Apply(ctx, "all", nil)
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	if err := errors.Join(router.ClearVPNDNS(ctx), router.ClearTunnelPPE(ctx)); err != nil {
		return err
	}
	return router.CleanupHorizon(ctx, addresses, clearPolicy, readKeeneticStartup)
}

func restoreTunnelPPE(configPath, settleIface string) error {
	cfg, err := config.Load(configPath)
	if err != nil || cfg.Plane.Backend != "keenetic" || !cfg.Plane.Apply {
		return err
	}
	store, err := state.Open(cfg.StateDir)
	if err != nil {
		return err
	}
	router := keenetic.New(cfg.Plane.RCI)
	router.ConfigureTunnelPPE(store, keenetic.TunnelPPEHook, filepath.Join(cfg.StateDir, "tunnel-ppe.lock"))
	if settleIface != "" {
		ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
		defer cancel()
		return router.SettleTunnelPPE(ctx, settleIface)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	return router.RestoreTunnelPPE(ctx)
}

func restoreDNSFirewall(configPath, event string) error {
	cfg, err := config.Load(configPath)
	if err != nil || cfg.Plane.Backend != "keenetic" {
		return err
	}
	store, err := state.Open(cfg.StateDir)
	if err != nil {
		return err
	}
	router := keenetic.New(cfg.Plane.RCI)
	router.ConfigureDNSPort53(store, keenetic.DNSPort53Hook, filepath.Join(cfg.StateDir, "dns-port53.lock"))
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	return router.RestoreDNSPort53(ctx, event)
}

func readKeeneticStartup(ctx context.Context) (string, error) {
	cmd := exec.CommandContext(ctx, "/bin/ndmc", "-c", "more startup-config")
	cmd.Env = append(os.Environ(), "LD_LIBRARY_PATH=/lib:/usr/lib")
	out, err := cmd.Output()
	return string(out), err
}
