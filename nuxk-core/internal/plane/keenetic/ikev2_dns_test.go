package keenetic

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"nuxk.dev/horizon/core/internal/state"
)

func TestIKEv2DNSIsIndependentOfOpenConnect(t *testing.T) {
	fixture := &vpnPolicyFixture{modes: map[string]string{"Bridge9": horizonRoutePolicyID}}
	var disabled, unreadable, nativeRuleMissing bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/rci/show/interface":
			fmt.Fprint(w, `{"Bridge7":{"type":"Bridge","security-level":"private","bridge":{}},"Bridge9":{"type":"Bridge","security-level":"private","bridge":{}}}`)
		case "/rci/oc-server/config":
			fmt.Fprint(w, `{"enable":true,"interface":"Bridge7","pool-start":"172.16.5.2","pool-size":"2"}`)
		case "/rci/crypto/virtual-ip-server-ikev2":
			if unreadable {
				http.Error(w, "unavailable", http.StatusServiceUnavailable)
				return
			}
			fmt.Fprintf(w, `{"enable":%t,"interface":"Bridge9","pool-start":"10.214.241.20","pool-size":"4","users":{"vpn":{"access":true,"address":"10.214.247.2"}}}`, !disabled)
		case "/rci/crypto/virtual-ip-server":
			fmt.Fprint(w, `{"enable":true,"interface":"Bridge7","pool-start":"10.214.247.2","pool-size":"2"}`)
		default:
			fixture.handle(w, r)
		}
	}))
	defer server.Close()
	s, err := state.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := s.SaveJSON("vpn-dns", VPNDNSClient); err != nil {
		t.Fatal(err)
	}
	const nativeUDP = "-A _NDM_HOTSPOT_DNSREDIR -i br9 -p udp -m mark --mark 0xaaff00 -m udp --dport 53 -j REDIRECT --to-ports 41501"
	const nativeTCP = "-A _NDM_HOTSPOT_DNSREDIR -i br9 -p tcp -m mark --mark 0xaaff00 -m tcp --dport 53 -j REDIRECT --to-ports 41501"
	fw := &dnsFirewallFixture{tables: map[string][]string{"iptables/nat": {nativeUDP, nativeTCP}}}
	run := func(ctx context.Context, name string, args ...string) (string, error) {
		if name == "iptables" && len(args) == 5 && args[4] == "_NDM_HOTSPOT_DNSREDIR" {
			return nativeUDP + "\n" + nativeTCP, nil
		}
		if name == "iptables" && len(args) == 5 && args[4] == "_NDM_IKE2SRVVPN_IN" {
			if nativeRuleMissing {
				return "", nil
			}
			return "-A _NDM_IKE2SRVVPN_IN -d 10.214.240.1/32 -i xfrms3 -j ACCEPT\n" +
				"-A _NDM_IKE2SRVVPN_IN -i xfrms3 -p udp -m udp --dport 67 -j ACCEPT", nil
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
		oc, _ := vpnPolicyServer(view, "openconnect")
		if oc.DNSMode != VPNDNSClient || oc.DNSResolver != "client" {
			t.Fatalf("existing OpenConnect preference was lost: %+v", oc)
		}
		ike, ok := vpnPolicyServer(view, "ikev2")
		if !ok || !ike.DNSWritable || ike.DNSMode != mode || ike.DNSResolver != target || ike.DNSError != "" {
			t.Fatalf("unexpected IKEv2 DNS state: %+v", ike)
		}
		return ike
	}
	ike := read(VPNDNSRoute, "horizon")
	nat := strings.Join(fw.tables["iptables/nat"], "\n")
	guard := strings.Join(fw.tables["iptables/filter"], "\n")
	for _, needle := range []string{"-i xfrms3", "10.214.241.20/30", "10.214.247.2/32", "--to-destination 10.214.240.1:41501"} {
		if !strings.Contains(nat, needle) {
			t.Errorf("missing IKEv2 redirect match %q in %s", needle, nat)
		}
	}
	if !strings.Contains(guard, "-i xfrms3") || !strings.Contains(guard, "10.214.241.20/30") ||
		!strings.Contains(guard, "-j REJECT") || strings.Contains(nat+guard, "oc+") {
		t.Fatalf("incorrect isolation between IKEv2 and OpenConnect: %s %s", nat, guard)
	}
	unreadable = true
	if err := b.RefreshVPNDNS(ctx); err == nil || nat != strings.Join(fw.tables["iptables/nat"], "\n") {
		t.Fatal("an IKEv2 status error must preserve confirmed IKEv2 DNS")
	}
	view, err := b.VPNPolicies(ctx)
	oc, _ := vpnPolicyServer(view, "openconnect")
	busy, _ := vpnPolicyServer(view, "ikev2")
	if err != nil || oc.DNSResolver != "client" || busy.DNSWritable || busy.DNSError == "" {
		t.Fatalf("failed IKEv2 read affected independent OpenConnect UI: %+v %+v %v", oc, busy, err)
	}
	unreadable = false
	nativeRuleMissing = true
	if err := b.RefreshVPNDNS(ctx); err == nil || nat != strings.Join(fw.tables["iptables/nat"], "\n") {
		t.Fatal("a missing native selector must preserve confirmed IKEv2 DNS")
	}
	nativeRuleMissing = false
	update := VPNPolicyUpdate{ID: ike.ID, Interface: ike.Interface, Mode: ike.Mode, BaseMode: ike.Mode,
		DNSMode: VPNDNSClient, BaseDNSMode: VPNDNSRoute}
	if _, err := b.SetVPNPolicy(ctx, update); err != nil {
		t.Fatal(err)
	}
	read(VPNDNSClient, "client")
	if len(fw.tables["iptables/filter"]) != 0 {
		t.Fatal("client DNS left a forward guard")
	}
	fixture.modes["Bridge9"] = ""
	if err := b.RefreshVPNDNS(ctx); err != nil {
		t.Fatal(err)
	}
	ike = read(VPNDNSClient, "client")
	if ike.Mode != VPNPolicyDirect {
		t.Fatal("native route change did not propagate")
	}
	if _, err := b.SetVPNPolicy(ctx, update); !errors.Is(err, ErrVPNPolicyConflict) {
		t.Fatalf("stale IKEv2 DNS update: %v", err)
	}
	update.Mode, update.BaseMode = VPNPolicyDirect, VPNPolicyDirect
	update.DNSMode, update.BaseDNSMode = VPNDNSRoute, VPNDNSClient
	if _, err := b.SetVPNPolicy(ctx, update); err != nil {
		t.Fatal(err)
	}
	read(VPNDNSRoute, "system")
	if !strings.Contains(strings.Join(fw.tables["iptables/nat"], "\n"), "--mark 0x0 -j DNAT --to-destination 10.214.240.1:53") {
		t.Fatal("direct IKEv2 did not switch to the system DNS")
	}
	disabled = true
	if err := b.RefreshVPNDNS(ctx); err != nil {
		t.Fatal(err)
	}
	if len(fw.tables["iptables/filter"]) != 0 {
		t.Fatal("disabled IKEv2 left a forward guard")
	}
}
