package keenetic

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"

	"nuxk.dev/horizon/core/internal/plane"
)

func TestUninstallDNSPreservesUnrelatedProfilesAndWAN(t *testing.T) {
	b, fixture := dnsScopeFixture(t,
		testDNSRecord{address: testHorizonDNS, iface: "Bridge0"},
		testDNSRecord{address: testWARPDNS, domain: "example.com"},
		testDNSRecord{address: "192.168.1.1:53", iface: "ISP"},
	)
	fixture.engine = "public"
	fixture.hosts["02:00:00:00:00:01"] = dnsHomeProfile
	fixture.hosts["02:00:00:00:00:02"] = "CustomDNS"
	fixture.profiles[dnsHomeProfile] = &testNativeDNSProfile{description: dnsProfileOwner, upstreams: []string{testHorizonDNS}}
	fixture.profiles["CustomDNS"] = &testNativeDNSProfile{description: "My DNS", upstreams: []string{"192.168.1.1:53"}}

	for range 2 {
		if err := b.removeHorizonDNS(context.Background(), []string{testHorizonDNS, testWARPDNS}); err != nil {
			t.Fatal(err)
		}
	}
	if fixture.engine != "public" || len(fixture.profiles) != 1 || fixture.profiles["CustomDNS"] == nil {
		t.Fatal("foreign DNS profile or its public filter was changed")
	}
	if len(fixture.hosts) != 1 || fixture.hosts["02:00:00:00:00:02"] != "CustomDNS" {
		t.Fatal("DNS host assignments were not selectively removed")
	}
	if want := []testDNSRecord{{address: "192.168.1.1:53", iface: "ISP"}}; !slices.Equal(fixture.records, want) {
		t.Fatalf("remaining registrations = %+v, want %+v", fixture.records, want)
	}
}

func TestUninstallDNSRetainsOwnershipOnUnconfirmedWrite(t *testing.T) {
	for _, ignored := range []string{
		"dns-proxy no filter engine",
		"dns-proxy no filter assign host profile 02:00:00:00:00:01",
	} {
		t.Run(ignored, func(t *testing.T) {
			b, fixture := dnsScopeFixture(t)
			fixture.engine = "public"
			fixture.profiles[dnsHomeProfile] = &testNativeDNSProfile{description: dnsProfileOwner}
			fixture.hosts["02:00:00:00:00:01"] = dnsHomeProfile
			fixture.ignore = ignored
			if err := b.removeHorizonDNS(context.Background(), []string{testHorizonDNS}); err == nil {
				t.Fatal("expected an unconfirmed cleanup to fail")
			}
			if fixture.profiles[dnsHomeProfile] == nil {
				t.Fatal("lost the ownership marker needed for retry")
			}
			fixture.ignore = ""
			if err := b.removeHorizonDNS(context.Background(), []string{testHorizonDNS}); err != nil {
				t.Fatal(err)
			}
			if fixture.engine != "" || len(fixture.profiles) != 0 || len(fixture.hosts) != 0 {
				t.Fatal("retry did not complete cleanup")
			}
		})
	}
}

func TestUninstallRejectsEmptyReadBack(t *testing.T) {
	for _, response := range []string{"", "null", `{"status":"error","message":"system is busy"}`} {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte(response))
		}))
		_, err := New(server.URL).readUninstallRoutes(context.Background(), false)
		server.Close()
		if err == nil {
			t.Fatalf("RCI reply %q is not proof of removal", response)
		}
	}
}

func TestUninstallDoesNotRemoveWireGuardUsedByForeignRoute(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/rci/show/interface":
			_, _ = w.Write([]byte(`{"Wireguard0":{"type":"Wireguard","description":"Horizon-WARP-Managed"}}`))
		case "/rci/dns-proxy":
			_, _ = w.Write([]byte(`{"route":[{"group":"my-list","interface":"Wireguard0","auto":true}]}`))
		default:
			t.Errorf("unexpected RCI operation: %s %s", r.Method, r.URL.Path)
		}
	}))
	defer server.Close()
	if _, err := New(server.URL).uninstallWireGuard(context.Background(), nil, false); err == nil {
		t.Fatal("managed interface used by a foreign route must remain")
	}
}

func TestUninstallWaitsForStartupWrite(t *testing.T) {
	groups := map[string]rciGroup{"nuxk-warp": {Description: "Horizon WARP / USQUE"}}
	replies := []string{
		"",
		"interface Bridge0\nobject-group fqdn nuxk-warp\n",
		"interface Bridge0\n    filter profile HorizonDNSHome description nuxk-horizon-scope\n",
		"interface Bridge0\nobject-group fqdn my-list\n",
	}
	next := 0
	err := verifyUninstalledStartup(context.Background(), []string{testHorizonDNS}, groups, true, nil,
		func(context.Context) (string, error) {
			reply := replies[next]
			next++
			return reply, nil
		})
	if err != nil || next != len(replies) {
		t.Fatalf("checked %d snapshots, got %v", next, err)
	}
}

func TestUninstallDNSRemovesOwnPublicFilter(t *testing.T) {
	b, fixture := dnsScopeFixture(t)
	fixture.engine = "public"
	fixture.profiles[dnsHomeProfile] = &testNativeDNSProfile{description: dnsProfileOwner, upstreams: []string{testHorizonDNS}}
	fixture.hosts["02:00:00:00:00:01"] = dnsHomeProfile
	if err := b.removeHorizonDNS(context.Background(), []string{testHorizonDNS}); err != nil {
		t.Fatal(err)
	}
	if fixture.engine != "" || len(fixture.profiles) != 0 || len(fixture.hosts) != 0 {
		t.Fatal("owned filter or assignments survived")
	}
}

func TestUninstallLeavesForeignObjectsEvenWithReservedNames(t *testing.T) {
	filter := dnsFilter{
		Engine:  "public",
		Profile: map[string]json.RawMessage{dnsHomeProfile: json.RawMessage(`{"description":"My DNS"}`)},
	}
	commands, disable, err := horizonDNSRemoval(filter, dnsHome)
	if err != nil || len(commands) != 0 || disable {
		t.Fatalf("foreign filter cleanup: %v, %v, %v", commands, disable, err)
	}
	groups := map[string]rciGroup{
		"nuxk-warp":  {Description: "Horizon WARP / USQUE"},
		"nuxk-vless": {Description: "My VLESS"},
		"nuxk-test":  {Description: "My custom list"},
	}
	if !horizonUninstallGroup("nuxk-warp", groups) || horizonUninstallGroup("nuxk-vless", groups) ||
		horizonUninstallGroup("nuxk-test", groups) {
		t.Fatal("group ownership is broader than Horizon's own groups")
	}
	if err := verifyUninstallPolicyRoutes([]plane.Route{{Group: "nuxk-vless", Interface: "OpkgTun1"}}, groups); err == nil {
		t.Fatal("attempt to remove a policy with an unrelated route must fail")
	}
}
