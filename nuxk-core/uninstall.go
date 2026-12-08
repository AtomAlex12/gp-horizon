package main

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"strings"
	"time"

	"nuxk.dev/horizon/core/internal/config"
	"nuxk.dev/horizon/core/internal/engine/nfqws2"
	"nuxk.dev/horizon/core/internal/plane/entware"
	"nuxk.dev/horizon/core/internal/plane/keenetic"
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
	return router.CleanupHorizon(ctx, addresses, clearPolicy, readKeeneticStartup)
}

func readKeeneticStartup(ctx context.Context) (string, error) {
	cmd := exec.CommandContext(ctx, "/bin/ndmc", "-c", "more startup-config")
	cmd.Env = append(os.Environ(), "LD_LIBRARY_PATH=/lib:/usr/lib")
	out, err := cmd.Output()
	return string(out), err
}
