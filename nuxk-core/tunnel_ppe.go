package main

import (
	"context"
	"log/slog"
	"time"

	"nuxk.dev/horizon/core/internal/plane/keenetic"
)

func refreshTunnelPPE(ctx context.Context, router *keenetic.Backend, apply bool) {
	tick := time.NewTicker(6 * time.Second)
	defer tick.Stop()
	var lastError string
	for ctx.Err() == nil {
		probe, cancel := context.WithTimeout(ctx, 5*time.Second)
		var err error
		if apply {
			err = router.RefreshTunnelPPE(probe)
		} else {
			err = router.ClearTunnelPPE(probe)
		}
		cancel()
		if err == nil {
			lastError = ""
			if !apply {
				return
			}
		} else if err.Error() != lastError && ctx.Err() == nil {
			lastError = err.Error()
			slog.Warn("не удалось обновить исключение FastNAT для туннелей Horizon", "err", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}
