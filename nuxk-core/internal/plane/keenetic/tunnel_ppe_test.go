package keenetic

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"nuxk.dev/horizon/core/internal/state"
)

func TestTunnelPPEFollowsManagedRoutesAndRestoresAfterRebuild(t *testing.T) {
	ctx := context.Background()
	const native = "-A FORWARD -j nfqws_pre"
	const global = `[{"group":"nuxk-warp","interface":"OpkgTun0"}]`
	scoped := `[{"group":"nuxk-warp","interface":"Wireguard3"},{"group":"nuxk-vless","interface":"OpkgTun7"},{"group":"foreign","interface":"Wireguard10"},{"group":"nuxk-warp","interface":"PPPoE0"}]`
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/rci/ip/policy/PolicyNuxk/dns-proxy/route":
			_, _ = w.Write([]byte(scoped))
		case "/rci/dns-proxy":
			_, _ = w.Write([]byte(`{"route":` + global + `}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	dir := t.TempDir()
	store, err := state.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	hook, lock := filepath.Join(dir, "090-horizon-tunnel-ppe.sh"), filepath.Join(dir, "ppe.lock")
	legacy := filepath.Join(dir, "115-horizon-tunnel-ppe.sh")
	if err := os.WriteFile(legacy, []byte(tunnelPPEHookScript), 0o755); err != nil {
		t.Fatal(err)
	}
	f := &dnsFirewallFixture{tables: map[string][]string{"iptables/mangle": {native}}}
	b := New(server.URL)
	b.horizonRoutePolicy = true
	b.ConfigureTunnelPPE(store, hook, lock)
	b.Run = func(ctx context.Context, name string, args ...string) (string, error) {
		if name == "cat" {
			return "1\n", nil
		}
		return f.run(ctx, name, args...)
	}
	want := func(ifaces ...string) {
		t.Helper()
		expected := []string{native}
		if len(ifaces) > 0 {
			expected = append(expected, "-A FORWARD -p tcp -j NUXK_TUNNEL_PPE")
		}
		var got, rules []string
		for _, line := range f.tables["iptables/mangle"] {
			if strings.HasPrefix(line, "-A FORWARD ") {
				got = append(got, line)
			}
			if strings.HasPrefix(line, "-A NUXK_TUNNEL_PPE ") {
				rules = append(rules, line)
			}
		}
		var expectedRules []string
		for _, name := range ifaces {
			expectedRules = append(expectedRules,
				"-A NUXK_TUNNEL_PPE -o "+name+" -j PPE",
				"-A NUXK_TUNNEL_PPE -i "+name+" -j PPE")
		}
		if !slices.Equal(got, expected) || !slices.Equal(rules, expectedRules) {
			t.Fatalf("mangle FORWARD=%v PPE=%v, expected %v / %v", got, rules, expected, expectedRules)
		}
	}
	if err := b.RefreshTunnelPPE(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(legacy); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("previous callback is still registered: %v", err)
	}
	want("nwg3", "opkgtun7")
	writes := f.writes
	if err := b.RefreshTunnelPPE(ctx); err != nil || f.writes != writes {
		t.Fatalf("unchanged routes rewrote the firewall: %v", err)
	}
	// NFQWS can append its jump after the mangle callback has restored PPE.
	f.tables["iptables/mangle"] = append(slices.DeleteFunc(f.tables["iptables/mangle"], func(rule string) bool {
		return rule == native
	}), native)
	if err := b.RefreshTunnelPPE(ctx); err != nil {
		t.Fatal(err)
	}
	want("nwg3", "opkgtun7")
	f.tables["iptables/mangle"] = []string{native}
	helper := New("http://unused")
	helper.Run = b.Run
	helper.ConfigureTunnelPPE(store, hook, lock)
	if err := helper.RestoreTunnelPPE(ctx); err != nil {
		t.Fatal(err)
	}
	want("nwg3", "opkgtun7")
	// A second kernel rebuild can arrive after an initially successful restore.
	observations := 0
	helper.Run = func(ctx context.Context, name string, args ...string) (string, error) {
		if name == "iptables" && slices.Equal(args, []string{"-w", "-t", "mangle", "-S"}) {
			observations++
			if observations == 2 {
				f.tables["iptables/mangle"] = []string{native}
			}
		}
		return f.run(ctx, name, args...)
	}
	if err := helper.settleTunnelPPE(ctx, "opkgtun7", 10*time.Millisecond, time.Millisecond); err != nil {
		t.Fatal(err)
	}
	if observations < 4 {
		t.Fatal("the late table rebuild was not repaired and verified")
	}
	want("nwg3", "opkgtun7")
	scoped = `[{"group":"nuxk-warp","interface":"OpkgTun0"}]`
	if err := b.RefreshTunnelPPE(ctx); err != nil {
		t.Fatal(err)
	}
	want("opkgtun0")
	if err := b.ClearTunnelPPE(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(hook); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("uninstall left hook, stat error %v", err)
	}
	if err := helper.RestoreTunnelPPE(ctx); err != nil {
		t.Fatal(err)
	}
	want()
}
