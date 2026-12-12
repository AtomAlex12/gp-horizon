package core

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"nuxk.dev/horizon/core/internal/config"
	"nuxk.dev/horizon/core/internal/engine"
)

func TestPollingIntervalChangesWhileRunIsActive(t *testing.T) {
	for _, test := range []struct {
		name      string
		intervals config.PollingIntervals
	}{
		{"status", config.PollingIntervals{InfoEverySec: 1, ProbeEverySec: 60}},
		{"probe", config.PollingIntervals{InfoEverySec: 60, ProbeEverySec: 1}},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			hub := NewHub("test")
			events, unsubscribe := hub.Subscribe()
			defer unsubscribe()

			ctl := NewController(engine.NewRegistry(), nil, hub, "test")
			ctl.ConfigurePolling(config.PollingIntervals{InfoEverySec: 60, ProbeEverySec: 60})
			ctx, cancel := context.WithCancel(context.Background())
			done := make(chan struct{})
			go func() {
				ctl.Run(ctx)
				close(done)
			}()
			defer func() {
				cancel()
				<-done
			}()

			waitTick := func() {
				t.Helper()
				select {
				case <-events:
				case <-time.After(4 * time.Second):
					t.Fatal("controller did not run a tick")
				}
			}
			waitTick()
			if err := ctl.SavePolling(filepath.Join(t.TempDir(), "nuxk.conf"), test.intervals, nil); err != nil {
				t.Fatal(err)
			}
			waitTick()
		})
	}
}
