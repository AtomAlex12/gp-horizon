package main

import (
	"context"
	"log/slog"
	"time"

	"nuxk.dev/horizon/core/internal/plane/keenetic"
)

func refreshVPNDNS(ctx context.Context, router *keenetic.Backend) {
	tick := time.NewTicker(6 * time.Second)
	defer tick.Stop()
	var lastError string
	for ctx.Err() == nil {
		probe, cancel := context.WithTimeout(ctx, 5*time.Second)
		err := router.RefreshVPNDNS(probe)
		cancel()
		if err == nil {
			lastError = ""
		} else if err.Error() != lastError && ctx.Err() == nil {
			lastError = err.Error()
			slog.Warn("не удалось обновить DNS входящего VPN", "err", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}
