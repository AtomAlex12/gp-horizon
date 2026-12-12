package keenetic

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"nuxk.dev/horizon/core/internal/state"
)

func TestOpenConnectDNSFollowsActualPolicyAndPersistsClientMode(t *testing.T) {
	fixture := &vpnPolicyFixture{modes: map[string]string{"Bridge7": horizonRoutePolicyID}}
	var unrelatedUnavailable, openConnectUnavailable, targetUnavailable bool
	var noHorizonPolicy, openConnectDisabled, openConnectEmpty bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/rci/crypto/virtual-ip-server-ikev2" {
			_, _ = w.Write([]byte(`{"enable":false}`))
			return
		}
		if unrelatedUnavailable && r.URL.Path == "/rci/wireguard-server/config" {
			http.Error(w, "unrelated service unavailable", 503)
			return
		}
		if r.URL.Path == "/rci/oc-server/config" {
			if openConnectUnavailable {
				http.Error(w, "openconnect config unavailable", 503)
				return
			}
			if openConnectDisabled {
				_, _ = w.Write([]byte(`{"enable":false}`))
				return
			}
			if openConnectEmpty {
				_, _ = w.Write([]byte("{}"))
				return
			}
			_, _ = w.Write([]byte(`{"enable":true,"interface":"Bridge7","pool-start":"172.16.5.2","pool-size":"2","users":{"vpn":{"access":true,"address":"172.16.5.25"},"off":{"access":false,"address":"172.16.5.26"}}}`))
			return
		}
		if noHorizonPolicy && r.URL.Path == "/rci/ip/policy" {
			_, _ = w.Write([]byte("{}"))
			return
		}
		fixture.handle(w, r)
	}))
	defer server.Close()
	s, err := state.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	const nativeUDP = "-A _NDM_HOTSPOT_DNSREDIR -d 10.214.240.1/32 -i br7 -p udp -m mark --mark 0xaaff00 -m udp --dport 53 -j REDIRECT --to-ports 41501"
	const nativeTCP = "-A _NDM_HOTSPOT_DNSREDIR -d 10.214.240.1/32 -i br7 -p tcp -m mark --mark 0xaaff00 -m tcp --dport 53 -j REDIRECT --to-ports 41501"
	const foreign = "-A PREROUTING -p tcp --dport 443 -j MY_CHAIN"
	fw := &dnsFirewallFixture{tables: map[string][]string{"iptables/nat": {nativeUDP, nativeTCP, foreign}}}
	run := func(ctx context.Context, name string, args ...string) (string, error) {
		if name == "iptables" && len(args) == 5 && args[4] == "_NDM_HOTSPOT_DNSREDIR" {
			if targetUnavailable {
				return "", errors.New("native DNS unavailable")
			}
			return nativeUDP + "\n" + nativeTCP, nil
		}
		return fw.run(ctx, name, args...)
	}
	b := New(server.URL)
	b.Run = run
	b.ConfigureDNSPort53(s, "", "")
	ctx := context.Background()

	read := func(mode VPNDNSMode, target string) VPNServerPolicy {
		t.Helper()
		view, err := b.VPNPolicies(ctx)
		if err != nil {
			t.Fatal(err)
		}
		got, ok := vpnPolicyServer(view, "openconnect")
		if !ok || !got.DNSWritable || got.DNSMode != mode || got.DNSResolver != target || got.DNSError != "" {
			t.Fatalf("unexpected DNS state: %+v", got)
		}
		return got
	}
	current := read(VPNDNSRoute, "horizon")
	state := strings.Join(fw.tables["iptables/nat"], "\n")
	for _, needle := range []string{"-i oc+", "-s 172.16.5.2/31 -p tcp ", "-s 172.16.5.25/32 -p udp ", "--mark 0xaaff00", "--to-ports 41501", foreign} {
		if !strings.Contains(state, needle) {
			t.Fatalf("missing %q in %s", needle, state)
		}
	}
	if strings.Contains(state, "172.16.5.26") {
		t.Fatal("disabled account added to capture")
	}
	guard := strings.Join(fw.tables["iptables/filter"], "\n")
	for _, needle := range []string{"-A FORWARD -i oc+", "--dport 53", "-s 172.16.5.2/31", "-j REJECT --reject-with icmp-port-unreachable"} {
		if !strings.Contains(guard, needle) {
			t.Errorf("missing scoped forward guard %q in %s", needle, guard)
		}
	}
	unrelatedUnavailable = true
	if err := b.RefreshVPNDNS(ctx); err != nil {
		t.Errorf("unrelated VPN blocked background refresh: %v", err)
	}
	unrelatedUnavailable = false
	openConnectUnavailable = true
	if err := b.RefreshVPNDNS(ctx); err == nil {
		t.Error("must report a transient native read failure")
	}
	openConnectUnavailable = false
	openConnectEmpty = true
	if err := b.RefreshVPNDNS(ctx); err == nil {
		t.Error("must distinguish an empty RCI response from a disabled server")
	}
	openConnectEmpty = false
	targetUnavailable = true
	if err := b.RefreshVPNDNS(ctx); err == nil {
		t.Error("must report the missing native DNS target")
	}
	targetUnavailable = false
	if state != strings.Join(fw.tables["iptables/nat"], "\n") || guard != strings.Join(fw.tables["iptables/filter"], "\n") {
		t.Error("transient read failures removed the last confirmed DNS rules")
	}

	fw.fail = "iptables/nat"
	edit := VPNPolicyUpdate{ID: current.ID, Interface: current.Interface, Mode: current.Mode,
		BaseMode: current.Mode, DNSMode: VPNDNSClient, BaseDNSMode: VPNDNSRoute}
	if _, err := b.SetVPNPolicy(ctx, edit); err == nil {
		t.Fatal("firewall apply error must reach the caller")
	}
	read(VPNDNSRoute, "horizon")
	fixture.modes["Bridge7"] = ""
	read(VPNDNSRoute, "system")
	state = strings.Join(fw.tables["iptables/nat"], "\n")
	if !strings.Contains(state, "-j REDIRECT --to-ports 53") {
		t.Fatal("native change to direct must use the system DNS")
	}
	if _, err := b.SetVPNPolicy(ctx, edit); !errors.Is(err, ErrVPNPolicyConflict) {
		t.Fatalf("stale route update: %v", err)
	}
	edit.Mode, edit.BaseMode = VPNPolicyDirect, VPNPolicyDirect
	if _, err := b.SetVPNPolicy(ctx, edit); err != nil {
		t.Fatal(err)
	}
	read(VPNDNSClient, "client")
	if want := []string{nativeUDP, nativeTCP, foreign}; !reflect.DeepEqual(fw.tables["iptables/nat"], want) {
		t.Fatalf("client mode touched unrelated rules: %s", fw.tables["iptables/nat"])
	}
	if len(fw.tables["iptables/filter"]) != 0 {
		t.Fatalf("client mode left a DNS forward guard: %s", fw.tables["iptables/filter"])
	}
	fresh := New(server.URL)
	fresh.Run = run
	fresh.ConfigureDNSPort53(s, "", "")
	view, err := fresh.VPNPolicies(ctx)
	got, _ := vpnPolicyServer(view, "openconnect")
	if err != nil || got.DNSMode != VPNDNSClient {
		t.Fatalf("DNS preference did not survive restart: %+v %v", got, err)
	}
	noHorizonPolicy = true
	edit.DNSMode, edit.BaseDNSMode = VPNDNSRoute, VPNDNSClient
	if _, err := b.SetVPNPolicy(ctx, edit); err != nil {
		t.Fatalf("direct DNS requires no Horizon policy: %v", err)
	}
	if got := read(VPNDNSRoute, "system"); got.Writable {
		t.Fatal("route assignment advertised without a Horizon policy")
	}
	openConnectDisabled = true
	if err := b.RefreshVPNDNS(ctx); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(strings.Join(fw.tables["iptables/nat"], "\n"), vpnDNSRedirect.chain) || len(fw.tables["iptables/filter"]) != 0 {
		t.Fatal("disabled OpenConnect left DNS rules")
	}
	if len(fixture.commands) != 0 {
		t.Fatalf("DNS edit changed route policy: %v", fixture.commands)
	}
}
