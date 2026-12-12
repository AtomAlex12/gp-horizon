//go:build linux

package keenetic

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"nuxk.dev/horizon/core/internal/state"
)

func TestDNSFirewallHookCannotRestoreStaleSelectionAfterDisable(t *testing.T) {
	ctx := context.Background()
	path := t.TempDir()
	store, err := state.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	const member = "02:00:00:00:00:01"
	b, fixture := dnsScopeFixture(t, testDNSRecord{address: testHorizonDNS})
	hook, lock := filepath.Join(path, "horizon-dns.sh"), filepath.Join(path, "horizon-dns.lock")
	b.ConfigureDNSPort53(store, hook, lock)
	fixture.proxies = map[string]string{"System": "dns_server = 192.168.1.1 .\n"}
	if err := b.SetHorizonDNSBinding(ctx, true, testHorizonDNS); err != nil {
		t.Fatal(err)
	}
	if err := b.SetHorizonDNSSelection(ctx, []string{member}, testHorizonDNS); err != nil {
		t.Fatal(err)
	}
	fixture.firewall.tables["iptables/nat"] = nil
	helper := New("")
	helper.ConfigureDNSPort53(store, hook, lock)
	entered, proceed := make(chan struct{}), make(chan struct{})
	first := true
	helper.Run = func(ctx context.Context, name string, args ...string) (string, error) {
		if first {
			first = false
			close(entered)
			<-proceed
		}
		return fixture.firewall.run(ctx, name, args...)
	}
	result := make(chan error, 1)
	go func() { result <- helper.RestoreDNSPort53(ctx, "iptables/nat") }()
	<-entered // helper read the active plan and still owns the file lock
	wait, cancel := context.WithTimeout(ctx, 70*time.Millisecond)
	defer cancel()
	err = b.syncDNSPort53(wait, dnsNativeState{}, false)
	close(proceed)
	restoreErr := <-result
	if !errors.Is(err, context.DeadlineExceeded) || restoreErr != nil {
		t.Fatalf("expected the daemon to wait for the in-flight callback: %v, %v", err, restoreErr)
	}
	if err := b.SetHorizonDNSSelection(ctx, []string{}, testHorizonDNS); err != nil {
		t.Fatal(err)
	}
	if err := helper.RestoreDNSPort53(ctx, "iptables/nat"); err != nil || len(fixture.firewall.tables["iptables/nat"]) != 0 {
		t.Fatalf("a later callback revived the old DNS selection: %v", err)
	}
}
