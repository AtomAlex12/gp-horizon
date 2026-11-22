package main

import (
	"os"
	"path/filepath"
	"testing"

	"nuxk.dev/horizon/core/internal/config"
	"nuxk.dev/horizon/core/internal/engine/warp"
	"nuxk.dev/horizon/core/internal/plane"
)

func TestWarpWiring(t *testing.T) {
	dir := t.TempDir()
	script := filepath.Join(dir, "test-driver")
	if err := os.WriteFile(script, []byte("#!/bin/sh\n"), 0755); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name      string
		listen    string
		override  string
		apply     bool
		native    string
		saved     plane.Desired
		wantAddr  string
		available bool
	}{
		{name: "AWG available on normal Lite configuration", listen: "192.168.9.1:4141", apply: true, wantAddr: "192.168.9.1:53054", available: true},
		{name: "explicit legacy override", listen: ":4141", override: "192.168.9.1:5454", apply: true, wantAddr: "192.168.9.1:5454", available: true},
		{name: "plan only", listen: "192.168.9.1:4141", wantAddr: "192.168.9.1:53054"},
		{name: "wildcard", listen: "0.0.0.0:4141", apply: true},
		{name: "loopback", listen: "127.0.0.1:4141", apply: true},
		{name: "unsafe override", listen: "192.168.9.1:4141", override: "127.0.0.1:53054", apply: true, wantAddr: "127.0.0.1:53054"},
		{name: "native", listen: ":4141", native: "Wireguard0", apply: true, saved: plane.Desired{WarpTransport: plane.WarpAWG, WarpNativeIface: "Wireguard0"}, available: true},
		{name: "saved native requires the original native config", listen: "192.168.9.1:4141", apply: true, saved: plane.Desired{WarpTransport: plane.WarpAWG, WarpNativeIface: "Wireguard0"}, wantAddr: "192.168.9.1:53054"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := config.Config{Listen: tc.listen, StateDir: dir, WarpAWGAddr: tc.override, WarpAWGDriver: script,
				WarpNativeIface: tc.native, WarpNativeDevice: "nwg0", Plane: config.PlaneConfig{Backend: "keenetic", Apply: tc.apply, IfaceWarp: "OpkgTun0"}}
			cfg.Engines.Usque = script
			wiring := makeWarp(cfg, tc.saved)
			status := warp.Status{Transport: plane.WarpUSQUE}
			if wiring.mux != nil {
				status = wiring.mux.Status()
			}
			if status.Available != tc.available || wiring.addr != tc.wantAddr || status.NativeInterface != tc.native {
				t.Fatalf("wiring = %+v, address %q; want available %v, address %q, native %q", status, wiring.addr, tc.available, tc.wantAddr, tc.native)
			}
			if tc.saved.WarpTransport != "" && status.Transport != tc.saved.WarpTransport {
				t.Fatalf("saved transport %q became %q", tc.saved.WarpTransport, status.Transport)
			}
		})
	}
}
