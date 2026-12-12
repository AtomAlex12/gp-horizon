package keenetic

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"nuxk.dev/horizon/core/internal/state"
)

func TestVPNPolicyReadsNativeStateAndRejectsSharedLAN(t *testing.T) {
	fixture := &vpnPolicyFixture{modes: map[string]string{"Bridge7": horizonRoutePolicyID, "Bridge8": "PolicyForeign"}}
	server := httptest.NewServer(http.HandlerFunc(fixture.handle))
	defer server.Close()
	backend := New(server.URL)
	ctx := context.Background()

	got, err := backend.VPNPolicies(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(got.Servers) != 4 {
		t.Fatalf("want four enabled inbound servers, got %+v", got)
	}
	for _, row := range got.Servers {
		switch row.ID {
		case "ikev1", "ikev2":
			if row.Interface != "Bridge7" || row.Mode != VPNPolicyHorizon || !row.Writable {
				t.Fatalf("unexpected shared VPN policy: %+v", row)
			}
		case "pptp":
			if row.Mode != VPNPolicyDirect || row.Writable || row.Reason == "" {
				t.Fatalf("home LAN must be protected: %+v", row)
			}
		case "openconnect":
			if row.Mode != VPNPolicyOther || row.Writable || row.Reason == "" {
				t.Fatalf("foreign policy must be protected: %+v", row)
			}
		}
	}

	got, err = backend.SetVPNPolicy(ctx, VPNPolicyUpdate{
		ID: "ikev1", Interface: "Bridge7", Mode: VPNPolicyDirect, BaseMode: VPNPolicyHorizon,
	})
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"no ip hotspot policy Bridge7", "system configuration save"}; !slices.Equal(fixture.commands, want) {
		t.Fatalf("commands = %v, want %v", fixture.commands, want)
	}
	for _, row := range got.Servers {
		if row.Interface == "Bridge7" && row.Mode != VPNPolicyDirect {
			t.Fatalf("shared rows must read back the same actual policy: %+v", row)
		}
	}

	// A native edit made between read and write must win over the stale request.
	fixture.modes["Bridge7"] = horizonRoutePolicyID
	_, err = backend.SetVPNPolicy(ctx, VPNPolicyUpdate{
		ID: "ikev1", Interface: "Bridge7", Mode: VPNPolicyHorizon, BaseMode: VPNPolicyDirect,
	})
	if !errors.Is(err, ErrVPNPolicyConflict) || len(fixture.commands) != 2 {
		t.Fatalf("stale edit should conflict without a write: %v, %v", err, fixture.commands)
	}
	_, err = backend.SetVPNPolicy(ctx, VPNPolicyUpdate{
		ID: "pptp", Interface: "Bridge0", Mode: VPNPolicyHorizon, BaseMode: VPNPolicyDirect,
	})
	if !errors.Is(err, ErrVPNPolicyConflict) || len(fixture.commands) != 2 {
		t.Fatalf("home LAN edit should conflict without a write: %v, %v", err, fixture.commands)
	}
}

func TestVPNPolicyEnumeratesOnlySevenEnabledServerTypes(t *testing.T) {
	fixture := &vpnPolicyFixture{modes: map[string]string{}, all: true}
	server := httptest.NewServer(http.HandlerFunc(fixture.handle))
	defer server.Close()
	backend := New(server.URL)
	result, err := backend.VPNPolicies(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	ids := make([]string, 0, len(result.Servers))
	for _, row := range result.Servers {
		ids = append(ids, row.ID)
		switch row.ID {
		case "wireguard":
			if row.Interface != "Wireguard1" || !row.Writable {
				t.Fatalf("WireGuard must target its actual VPN server interface: %+v", row)
			}
		case "openvpn-OpenVPN7":
			if row.Interface != "OpenVPN7" || !row.Writable {
				t.Fatalf("OpenVPN must route the server interface: %+v", row)
			}
		case "openconnect":
			if row.Writable {
				t.Fatalf("a bridge with an offline LAN port is shared: %+v", row)
			}
		}
	}
	slices.Sort(ids)
	want := []string{"ikev1", "ikev2", "l2tp", "openconnect", "openvpn-OpenVPN7", "pptp", "wireguard"}
	if !slices.Equal(ids, want) {
		t.Fatalf("server ids = %v, want %v", ids, want)
	}
}

type vpnPolicyFixture struct {
	modes    map[string]string
	commands []string
	all      bool
}

func (f *vpnPolicyFixture) handle(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	switch r.URL.Path {
	case "/rci/crypto/virtual-ip-server", "/rci/crypto/virtual-ip-server-ikev2":
		fmt.Fprint(w, `{"enable":true,"interface":"Bridge7","pool-start":"10.10.10.2"}`)
	case "/rci/crypto/l2tp-server", "/rci/wireguard-server/config":
		fmt.Fprintf(w, `{"enable":%t,"interface":"Bridge7"}`, f.all)
	case "/rci/show/wireguard-server":
		fmt.Fprint(w, `{"id":"Wireguard1","type":"Wireguard","description":"Wireguard VPN Server"}`)
	case "/rci/vpn-server/config":
		fmt.Fprint(w, `{"enable":true,"interface":"Bridge0"}`)
	case "/rci/oc-server/config":
		fmt.Fprint(w, `{"enable":true,"interface":"Bridge8"}`)
	case "/rci/show/interface":
		fmt.Fprint(w, `{
			"Bridge0":{"type":"Bridge","interface-name":"Home","security-level":"private","bridge":{"interface":["WifiMaster0/AccessPoint0"]}},
			"Bridge7":{"type":"Bridge","interface-name":"VPN","security-level":"private","bridge":{}},
			"Bridge8":{"type":"Bridge","interface-name":"VPN2","security-level":"private","bridge":{"interface":[{"link":false,"interface":"WifiMaster0/AccessPoint1"}]}},
			"Wireguard0":{"type":"Wireguard","interface-name":"WARP","security-level":"public"},
			"Wireguard1":{"type":"Wireguard","interface-name":"Wireguard1","security-level":"private"},
			"OpenVPN7":{"type":"OpenVPN","interface-name":"OpenVPN7","security-level":"private"},
			"OpenVPN8":{"type":"OpenVPN","interface-name":"OpenVPN8","security-level":"private"}
		}`)
	case "/rci/interface/OpenVPN7/openvpn/config":
		if !f.all {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]string{"config": "# comment\r\nproto udp\r\ndev tun\r\nserver 10.214.232.0 255.255.255.0\r\n"})
	case "/rci/interface/OpenVPN8/openvpn/config":
		_ = json.NewEncoder(w).Encode(map[string]string{"config": "# comment\nclient\nremote vpn.example.org\ndev tun\n"})
	case "/rci/ip/hotspot/policy":
		policies := make([]map[string]string, 0, len(f.modes))
		for iface, policy := range f.modes {
			policies = append(policies, map[string]string{"interface": iface, "policy": policy})
		}
		_ = json.NewEncoder(w).Encode(policies)
	case "/rci/ip/policy":
		fmt.Fprint(w, `{"PolicyNuxk":{}}`)
	case "/rci/show/ip/hotspot":
		fmt.Fprint(w, `{"host":[]}`)
	case "/rci/":
		var req struct {
			Parse string `json:"parse"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		f.commands = append(f.commands, req.Parse)
		if target, ok := strings.CutPrefix(req.Parse, "no ip hotspot policy "); ok {
			delete(f.modes, target)
		}
		if target, ok := strings.CutPrefix(req.Parse, "ip hotspot policy "); ok {
			if iface, policy, ok := strings.Cut(target, " "); ok {
				f.modes[iface] = policy
			}
		}
		fmt.Fprint(w, `{"parse":{"status":[{"status":"message","message":"ok"}]}}`)
	default:
		w.WriteHeader(http.StatusNotFound)
	}
}

func TestVPNRoutingScopeSuspendsOnlyManagedServerAssignments(t *testing.T) {
	st, err := state.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	fixture := &vpnPolicyFixture{modes: map[string]string{
		"Bridge7": horizonRoutePolicyID, "Bridge8": "PolicyForeign", "Bridge0": horizonRoutePolicyID,
	}}
	server := httptest.NewServer(http.HandlerFunc(fixture.handle))
	defer server.Close()
	backend := New(server.URL)
	applied := false
	change := func() error { applied = true; return nil }
	if err := backend.WithVPNRoutingScope(ctx, st, true, change); err == nil || applied || len(fixture.commands) != 0 {
		t.Fatalf("shared LAN binding was not protected: %v / %v / %v", err, applied, fixture.commands)
	}
	delete(fixture.modes, "Bridge0")
	if err := backend.WithVPNRoutingScope(ctx, st, true, change); err != nil {
		t.Fatal(err)
	}
	view, err := backend.VPNPolicies(ctx)
	if err != nil || !view.Global || fixture.modes["Bridge7"] != "" || fixture.modes["Bridge8"] != "PolicyForeign" {
		t.Fatalf("global VPN state: %+v / %v / %v", view, fixture.modes, err)
	}
	if _, err := backend.SetVPNPolicy(ctx, VPNPolicyUpdate{
		ID: "ikev2", Interface: "Bridge7", Mode: VPNPolicyHorizon, BaseMode: VPNPolicyDirect,
	}); !errors.Is(err, ErrVPNPolicyConflict) {
		t.Fatalf("an individual policy can be changed in global mode: %v", err)
	}
	// A new process restores the saved assignment, without touching the foreign segment.
	backend = New(server.URL)
	if err := backend.WithVPNRoutingScope(ctx, st, false, change); err != nil {
		t.Fatal(err)
	}
	if fixture.modes["Bridge7"] != horizonRoutePolicyID || fixture.modes["Bridge8"] != "PolicyForeign" {
		t.Fatalf("VPN policies were not restored: %v", fixture.modes)
	}
}

func TestVPNRoutingScopeRepairsDelayedDNSFirewallRebuild(t *testing.T) {
	st, err := state.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	fixture := &vpnPolicyFixture{modes: map[string]string{}}
	var saved atomic.Bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/rci/oc-server/config" || r.URL.Path == "/rci/crypto/virtual-ip-server-ikev2" {
			http.NotFound(w, r)
			return
		}
		if r.URL.Path == "/rci/" {
			saved.Store(true)
		}
		fixture.handle(w, r)
	}))
	defer server.Close()
	backend := New(server.URL)
	paths := t.TempDir()
	backend.ConfigureDNSPort53(st, paths+"/horizon-dns.sh", paths+"/horizon-dns.lock")
	backend.dnsBindingHome = "Bridge0"
	firewall := &dnsFirewallFixture{tables: map[string][]string{}}
	dns := dnsNativeState{
		home:           dnsNativeProfile{exists: true},
		protectedHosts: []string{"02:00:00:00:00:01"},
	}
	readsAfterSave := 0
	backend.Run = func(ctx context.Context, name string, args ...string) (string, error) {
		if saved.Load() && name == "iptables" && slices.Equal(args, []string{"-w", "-t", "filter", "-S"}) {
			readsAfterSave++
			if readsAfterSave == 2 {
				// NDM replaced its tables after the first complete, successful readback.
				firewall.tables["iptables/filter"] = nil
				firewall.tables["iptables/nat"] = nil
			}
		}
		return firewall.run(ctx, name, args...)
	}
	err = backend.WithVPNRoutingScope(ctx, st, false, func() error {
		return backend.syncDNSPort53(ctx, dns, false)
	})
	if err != nil {
		t.Fatal(err)
	}
	if readsAfterSave < 3 {
		t.Fatalf("scope acknowledged before the delayed firewall rebuild could be observed: %d reads", readsAfterSave)
	}
	if err := backend.syncDNSPort53(ctx, dns, true); err != nil {
		t.Fatalf("scope acknowledged without the selected client's DNS protection: %v", err)
	}
}
