package main

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"nuxk.dev/horizon/core/internal/config"
	"nuxk.dev/horizon/core/internal/core"
	"nuxk.dev/horizon/core/internal/engine"
)

func TestScoutComponentAvailabilityFollowsConfiguredSymlink(t *testing.T) {
	cfg := config.Defaults()
	cfg.StateDir = t.TempDir()
	target := filepath.Join(cfg.StateDir, "warpscout-executable")
	if err := os.WriteFile(target, []byte("availability fixture"), 0755); err != nil {
		t.Fatal(err)
	}
	cfg.WarpScoutCommand = filepath.Join(cfg.StateDir, "warpscout")
	if err := os.Symlink(target, cfg.WarpScoutCommand); err != nil {
		if runtime.GOOS == "windows" {
			t.Skipf("cannot create a symlink: %v", err)
		}
		t.Fatal(err)
	}
	if got := presence("scout", core.Snapshot{}, nil, nil, cfg); !got.Installed || got.Cannot != "" {
		t.Errorf("working Scout path: %+v", got)
	}
	if err := os.Remove(target); err != nil {
		t.Fatal(err)
	}
	if got := presence("scout", core.Snapshot{}, nil, nil, cfg); got.Installed || got.Cannot == "" {
		t.Errorf("dangling Scout path: %+v", got)
	}
}

// DNS goes through WARP only while its tunnel is connected: bound to a WARP
// still connecting, SmartDNS waited out every question (the router after a
// reboot: 1.8 s a name, then a storm of retries).
func TestWarpIfaceOnlyWhileConnected(t *testing.T) {
	cfg := config.Defaults()
	usque := func(running bool, state string, h engine.Health) core.Snapshot {
		return core.Snapshot{Engines: []core.EngineState{{Info: engine.Info{
			Kind: engine.KindUsque, Running: running, Health: h, Iface: "opkgtun0",
			Detail: map[string]string{"tunnel_state": state},
		}}}}
	}
	for name, c := range map[string]struct {
		snap core.Snapshot
		want string
	}{
		"connected":         {usque(true, "connected", engine.HealthOK), "opkgtun0"},
		"script can't tell": {usque(true, "unknown", engine.HealthUnknown), "opkgtun0"},
		"connecting":        {usque(true, "disconnected", engine.HealthDegraded), ""},
		"stopped":           {usque(false, "stopped", engine.HealthDown), ""},
		"not seen yet":      {core.Snapshot{}, ""},
	} {
		if got := warpIface(c.snap, cfg); got != c.want {
			t.Errorf("%s: %q, want %q", name, got, c.want)
		}
	}
}

// A live process and a connected interface are insufficient when its last
// traffic probe failed: DNS must not remain dependent on that tunnel.
func TestWarpIfaceRejectsFailedProbe(t *testing.T) {
	snap := core.Snapshot{Engines: []core.EngineState{{Info: engine.Info{
		Kind: engine.KindUsque, Running: true, Health: engine.HealthDegraded, Iface: "opkgtun0",
		Detail: map[string]string{"tunnel_state": "connected"},
	}, Probe: &engine.Probe{OK: false}}}}
	if got := warpIface(snap, config.Defaults()); got != "" {
		t.Fatalf("failed WARP probe still selected %q", got)
	}
}
