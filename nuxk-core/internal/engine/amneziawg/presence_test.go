package amneziawg

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

func TestUserspaceAvailabilityFollowsBundleAndLegacyPairs(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Entware tools use Unix executable mode")
	}
	bundle, legacy := t.TempDir(), t.TempDir()
	t.Setenv("PATH", legacy)
	write := func(dir, name string, mode os.FileMode) string {
		t.Helper()
		file := filepath.Join(dir, name)
		if err := os.WriteFile(file, []byte("#!/bin/sh\n"), mode); err != nil {
			t.Fatal(err)
		}
		return file
	}
	if installed(bundle) || bundledInstalled(bundle) {
		t.Fatal("missing AWG reported installed")
	}
	write(bundle, "amneziawg-go", 0755)
	write(legacy, "awg", 0755)
	if installed(bundle) || bundledInstalled(bundle) {
		t.Fatal("mixed partial kits reported installed")
	}
	write(legacy, "amneziawg-go", 0755)
	if !installed(bundle) || bundledInstalled(bundle) {
		t.Fatal("manual kit should work without a bundled package")
	}
	tool := write(bundle, "awg", 0644)
	if bundledInstalled(bundle) {
		t.Fatal("non-executable package reported installed")
	}
	if err := os.Chmod(tool, 0755); err != nil {
		t.Fatal(err)
	}
	if !bundledInstalled(bundle) || !installed(bundle) {
		t.Fatal("newly installed package not discovered")
	}
	t.Setenv("PATH", t.TempDir())
	if !installed(bundle) {
		t.Fatal("private kit depends on PATH")
	}
	if err := os.Remove(tool); err != nil {
		t.Fatal(err)
	}
	if installed(bundle) || bundledInstalled(bundle) {
		t.Fatal("incomplete private kit reported installed")
	}
}
