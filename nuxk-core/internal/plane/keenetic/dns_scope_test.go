package keenetic

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
)

const (
	testHorizonDNS = "192.168.2.1:53053"
	testWARPDNS    = "192.168.2.1:53054"
)

type testDNSRecord struct {
	address string
	domain  string
	iface   string
}

type scopeDNSFixture struct {
	mu                 sync.Mutex
	records            []testDNSRecord
	commands           []string
	reject             string
	ignore             string
	proxies            map[string]string
	engine             string
	segment            string
	hosts              map[string]string
	profiles           map[string]*testNativeDNSProfile
	nameServerReads    int
	failNameServerRead int
	firewall           *dnsFirewallFixture
}

type testNativeDNSProfile struct {
	description string
	intercept   bool
	upstreams   []string
}

func dnsScopeFixture(t *testing.T, records ...testDNSRecord) (*Backend, *scopeDNSFixture) {
	t.Helper()
	f := &scopeDNSFixture{
		records: records, hosts: map[string]string{},
		profiles: map[string]*testNativeDNSProfile{},
		firewall: &dnsFirewallFixture{tables: map[string][]string{}},
	}
	server := httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(server.Close)
	b := New(server.URL)
	b.Run = f.firewall.run
	b.Addrs = func() ([]net.Addr, error) {
		return []net.Addr{&net.IPNet{IP: net.ParseIP("192.168.2.1"), Mask: net.CIDRMask(24, 32)}}, nil
	}
	return b, f
}

func (f *scopeDNSFixture) serve(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	enc := json.NewEncoder(w)
	switch r.URL.Path {
	case "/rci/show/interface":
		_ = enc.Encode(map[string]any{"Bridge0": map[string]string{"id": "Bridge0", "interface-name": "Home"}})
	case "/rci/ip/name-server", "/rci/show/ip/name-server":
		if r.URL.Path == "/rci/ip/name-server" {
			f.nameServerReads++
			if f.nameServerReads == f.failNameServerRead {
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
		}
		rows := make([]map[string]any, 0, len(f.records))
		for _, record := range f.records {
			if r.URL.Path == "/rci/show/ip/name-server" && record.iface != "" && record.domain == "" {
				continue
			}
			host, port, _ := net.SplitHostPort(record.address)
			number, _ := strconv.Atoi(port)
			rows = append(rows, map[string]any{"address": host, "port": number, "domain": record.domain, "interface": record.iface})
		}
		if r.URL.Path == "/rci/ip/name-server" {
			_ = enc.Encode(rows)
		} else {
			_ = enc.Encode(map[string]any{"server": rows})
		}
	case "/rci/show/dns-proxy":
		rows := make([]map[string]string, 0, len(f.proxies))
		for name, config := range f.proxies {
			rows = append(rows, map[string]string{"proxy-name": name, "proxy-config": config})
		}
		_ = enc.Encode(map[string]any{"proxy-status": rows})
	case "/rci/dns-proxy":
		_ = enc.Encode(f.dnsFilterResponse())
	case "/rci/":
		var cmd struct {
			Parse string `json:"parse"`
		}
		_ = json.NewDecoder(r.Body).Decode(&cmd)
		f.commands = append(f.commands, cmd.Parse)
		status, message := "message", "ok"
		switch cmd.Parse {
		case f.reject:
			status, message = "error", "injected DNS registration failure"
		case f.ignore:
			// A successful return without the expected record is not a verified change.
		default:
			if strings.HasPrefix(cmd.Parse, "dns-proxy ") {
				if !f.applyDNSFilterCommand(cmd.Parse) {
					status, message = "error", "unexpected filter command"
				}
				break
			}
			fields := strings.Fields(strings.TrimPrefix(cmd.Parse, "no "))
			record := testDNSRecord{address: fields[2]}
			if len(fields) > 3 && fields[3] != `""` {
				record.domain = fields[3]
			}
			if len(fields) > 5 {
				record.iface = fields[5]
				if record.iface == "Home" {
					record.iface = "Bridge0"
				}
			}
			if strings.HasPrefix(cmd.Parse, "no ") {
				index := slices.Index(f.records, record)
				if index < 0 {
					status, message = "error", "no such name server"
				} else {
					f.records = slices.Delete(f.records, index, index+1)
				}
			} else {
				f.records = append(f.records, record)
			}
		}
		_ = enc.Encode(map[string]any{"parse": map[string]any{"status": []map[string]string{{"status": status, "message": message}}}})
	default:
		w.WriteHeader(http.StatusNotFound)
	}
}

func (f *scopeDNSFixture) dnsFilterResponse() map[string]any {
	profiles := make(map[string]any, len(f.profiles))
	for name, profile := range f.profiles {
		upstreams := make([]map[string]any, 0, len(profile.upstreams))
		for _, address := range profile.upstreams {
			host, port, _ := net.SplitHostPort(address)
			number, _ := strconv.Atoi(port)
			upstreams = append(upstreams, map[string]any{"address": host, "port": number})
		}
		profiles[name] = map[string]any{
			"description": profile.description, "dns53": map[string]any{"upstream": upstreams},
			"intercept": map[string]bool{"enable": profile.intercept},
		}
	}
	var hosts []dnsFilterHost
	for mac, profile := range f.hosts {
		hosts = append(hosts, dnsFilterHost{Host: mac, Profile: profile})
	}
	var interfaces []dnsFilterInterface
	if f.segment != "" {
		interfaces = append(interfaces, dnsFilterInterface{Interface: "Bridge0", Profile: f.segment})
	}
	return map[string]any{"filter": map[string]any{
		"engine": f.engine, "profile": profiles,
		"assign": map[string]any{
			"host":      map[string]any{"profile": hosts},
			"interface": map[string]any{"profile": interfaces},
		},
	}}
}

func (f *scopeDNSFixture) applyDNSFilterCommand(command string) bool {
	command = strings.TrimPrefix(command, "dns-proxy ")
	remove := strings.HasPrefix(command, "no ")
	fields := strings.Fields(strings.TrimPrefix(command, "no "))
	switch fields[1] {
	case "engine":
		f.engine = ""
		if !remove {
			f.engine = fields[2]
		}
	case "profile":
		profile := fields[2]
		if remove && len(fields) == 3 {
			delete(f.profiles, profile)
			return true
		}
		switch fields[3] {
		case "description":
			f.profiles[profile] = &testNativeDNSProfile{description: fields[4], intercept: true}
		case "intercept":
			item := f.profiles[profile]
			if item == nil {
				return false
			}
			item.intercept = !remove
		case "dns53":
			item := f.profiles[profile]
			if item == nil {
				return false
			}
			address := fields[5]
			if remove {
				item.upstreams = slices.DeleteFunc(item.upstreams, func(value string) bool { return value == address })
			} else {
				item.upstreams = append(item.upstreams, address)
			}
		default:
			return false
		}
	case "assign":
		switch fields[2] {
		case "host":
			if remove {
				delete(f.hosts, fields[4])
			} else {
				f.hosts[fields[4]] = fields[5]
			}
		case "interface":
			f.segment = ""
			if !remove {
				f.segment = fields[5]
			}
		default:
			return false
		}
	default:
		return false
	}
	return true
}

func (f *scopeDNSFixture) state() ([]testDNSRecord, []string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.records), slices.Clone(f.commands)
}

func requireDNSRecords(t *testing.T, f *scopeDNSFixture, want ...testDNSRecord) {
	t.Helper()
	got, _ := f.state()
	if len(got) != len(want) {
		t.Fatalf("registrations = %+v, want %+v", got, want)
	}
	for _, entry := range want {
		if !slices.Contains(got, entry) {
			t.Fatalf("missing %+v in %+v", entry, got)
		}
	}
}

func TestSetHorizonDNSBindingMovesOnlyHorizonRecords(t *testing.T) {
	ctx := context.Background()
	protected := testDNSRecord{address: testHorizonDNS}
	warp := testDNSRecord{address: testWARPDNS, domain: "example.com"}
	other := testDNSRecord{address: "192.168.1.1:53", iface: "GigabitEthernet1"}
	custom := testDNSRecord{address: "192.168.2.1:6053", domain: "other.example"}
	b, f := dnsScopeFixture(t, protected, warp, other, custom)
	if err := b.SetHorizonDNSBinding(ctx, true, testHorizonDNS, testWARPDNS); err != nil {
		t.Fatal(err)
	}
	protected.iface, warp.iface = "Bridge0", "Bridge0"
	requireDNSRecords(t, f, protected, warp, other, custom)

	_, commands := f.state()
	if err := b.SetHorizonDNSBinding(ctx, true, testHorizonDNS, testWARPDNS); err != nil {
		t.Fatal(err)
	}
	if _, again := f.state(); !slices.Equal(commands, again) {
		t.Fatalf("reapply performed extra writes: %v", again)
	}

	wantDomain := "later.example"
	if err := b.ScopedNameServer(ctx, testWARPDNS, wantDomain, true); err != nil {
		t.Fatal(err)
	}
	names, err := b.ScopedNameServers(ctx, testWARPDNS)
	if err != nil || len(names) != 2 || !slices.Contains(names, wantDomain) {
		t.Fatalf("scoped query got %v, %v", names, err)
	}
	later := testDNSRecord{address: testWARPDNS, domain: wantDomain, iface: "Bridge0"}
	requireDNSRecords(t, f, protected, warp, other, custom, later)

	h := DNSHook{B: b}
	if err := h.Detach(ctx, testHorizonDNS); err != nil {
		t.Fatal(err)
	}
	requireDNSRecords(t, f, warp, other, custom, later)
	if err := h.Attach(ctx, testHorizonDNS); err != nil {
		t.Fatal(err)
	}
	requireDNSRecords(t, f, protected, warp, other, custom, later)

	if err := b.SetHorizonDNSBinding(ctx, false, testHorizonDNS, testWARPDNS); err != nil {
		t.Fatal(err)
	}
	protected.iface, warp.iface, later.iface = "", "", ""
	requireDNSRecords(t, f, protected, warp, other, custom, later)
}

func TestSetHorizonDNSBindingRollsBackOnFailureOrUnconfirmedWrite(t *testing.T) {
	ctx := context.Background()
	protected := testDNSRecord{address: testHorizonDNS}
	warp := testDNSRecord{address: testWARPDNS, domain: "example.com"}
	for _, cause := range []string{"reject", "ignore"} {
		t.Run(cause, func(t *testing.T) {
			b, f := dnsScopeFixture(t, protected, warp)
			cmd := "ip name-server " + testWARPDNS + " example.com on Home"
			if cause == "reject" {
				f.reject = cmd
			} else {
				f.ignore = cmd
			}
			if err := b.SetHorizonDNSBinding(ctx, true, testHorizonDNS, testWARPDNS); err == nil {
				t.Fatal("unconfirmed binding reported success")
			}
			requireDNSRecords(t, f, protected, warp)
			if err := b.ScopedNameServer(ctx, testWARPDNS, "later.example", true); err != nil {
				t.Fatal(err)
			}
			requireDNSRecords(t, f, protected, warp, testDNSRecord{address: testWARPDNS, domain: "later.example"})
		})
	}
}

func TestSetHorizonDNSBindingRejectsForeignInterface(t *testing.T) {
	ctx := context.Background()
	other := testDNSRecord{address: testHorizonDNS, iface: "GigabitEthernet1"}
	b, f := dnsScopeFixture(t, other)
	if err := b.SetHorizonDNSBinding(ctx, true, testHorizonDNS); err == nil {
		t.Fatal("Horizon DNS remains reachable in ISP policy")
	}
	requireDNSRecords(t, f, other)
	if _, commands := f.state(); len(commands) != 0 {
		t.Fatalf("foreign registration was touched: %v", commands)
	}
}

func TestVerifyHorizonDNSBindingRequiresSeparateEffectiveProxies(t *testing.T) {
	ctx := context.Background()
	protected := testDNSRecord{address: testHorizonDNS, iface: "Bridge0"}
	warp := testDNSRecord{address: testWARPDNS, domain: "example.com", iface: "Bridge0"}
	b, f := dnsScopeFixture(t, protected, warp)
	if err := b.SetHorizonDNSBinding(ctx, true, testHorizonDNS, testWARPDNS); err != nil {
		t.Fatal(err)
	}
	dns := "dns_server = " + testHorizonDNS + " .\n"
	warpDNS := "dns_server = " + testWARPDNS + " example.com\n"
	isp := "dns_server = 192.168.1.1 .\n"
	for _, tt := range []struct {
		system, bypass string
		ok             bool
	}{
		{dns + warpDNS + isp, isp, true},
		{dns + warpDNS + isp, isp + dns, false},
		{dns + warpDNS + isp, isp + warpDNS, false},
		{dns + isp, isp, false},
		{dns + warpDNS + isp, "", false},
		{dns + warpDNS + isp, "dns_server = 192.168.1.1 corp.test\n", false},
	} {
		f.mu.Lock()
		f.proxies = map[string]string{"System": tt.system}
		if tt.bypass != "" {
			f.proxies["PolicyNuxk"] = tt.bypass
		}
		f.mu.Unlock()
		if err := b.VerifyHorizonDNSBinding(ctx, testHorizonDNS, testWARPDNS); (err == nil) != tt.ok {
			t.Errorf("System=%q, Bypass=%q: err=%v, want success=%v", tt.system, tt.bypass, err, tt.ok)
		}
	}
}

func TestRequireHorizonDNSBindingBlocksRegistrationUntilConfirmed(t *testing.T) {
	ctx := context.Background()
	protected := testDNSRecord{address: testHorizonDNS}
	warp := testDNSRecord{address: testWARPDNS, domain: "example.com"}
	b, f := dnsScopeFixture(t, protected)
	h := DNSHook{B: b}
	b.RequireHorizonDNSBinding(true)

	for _, register := range []func() error{
		func() error { return b.NameServer(ctx, testHorizonDNS, true) },
		func() error { return b.ScopedNameServer(ctx, testWARPDNS, warp.domain, true) },
		func() error { return h.Attach(ctx, testHorizonDNS) },
	} {
		if err := register(); err == nil || !strings.Contains(err.Error(), "Home") {
			t.Fatalf("local binding missing but registration returned %v", err)
		}
	}
	requireDNSRecords(t, f, protected)
	if _, commands := f.state(); len(commands) != 0 {
		t.Fatalf("blocked registration wrote to RCI: %v", commands)
	}
	if err := h.Detach(ctx, testHorizonDNS); err != nil {
		t.Fatal(err)
	}
	requireDNSRecords(t, f)
	if err := b.SetHorizonDNSBinding(ctx, true, testHorizonDNS, testWARPDNS); err != nil {
		t.Fatal(err)
	}
	if err := b.ScopedNameServer(ctx, testWARPDNS, warp.domain, true); err != nil {
		t.Fatal(err)
	}
	warp.iface = "Bridge0"
	requireDNSRecords(t, f, warp)
	if err := b.SetHorizonDNSBinding(ctx, false, testHorizonDNS, testWARPDNS); err != nil {
		t.Fatal(err)
	}
	warp.iface = ""
	requireDNSRecords(t, f, warp)
	if err := h.Attach(ctx, testHorizonDNS); err == nil {
		t.Fatal("late attach reintroduced global DNS before the scope coordinator cleared the guard")
	}
	b.RequireHorizonDNSBinding(false)
	if err := h.Attach(ctx, testHorizonDNS); err != nil {
		t.Fatal(err)
	}
	requireDNSRecords(t, f, warp, protected)
}

func TestSetHorizonDNSClientsKeepsDisabledProtectionDisabled(t *testing.T) {
	ctx := context.Background()
	b, f := dnsScopeFixture(t)
	if err := b.SetHorizonDNSBinding(ctx, true, testHorizonDNS); err != nil {
		t.Fatal(err)
	}
	if err := b.SetHorizonDNSClients(ctx, []string{"b8:27:eb:07:b6:b6"}, testHorizonDNS); err != nil {
		t.Fatal(err)
	}
	requireDNSRecords(t, f)
	if _, commands := f.state(); len(commands) != 0 {
		t.Fatalf("disabled protected DNS changed router configuration: %v", commands)
	}
}

func TestScopedProtectedDNSMigratesAndRestoresWithoutChangingWARP(t *testing.T) {
	ctx := context.Background()
	const firstClient, secondClient = "b8:27:eb:07:b6:b6", "00:11:22:33:44:55"
	protected := testDNSRecord{address: testHorizonDNS}
	warp := testDNSRecord{address: testWARPDNS, domain: "example.com"}
	b, f := dnsScopeFixture(t, protected, warp)
	f.proxies = map[string]string{
		"System":     "dns_server = 192.168.1.1 .\ndns_server = " + testWARPDNS + " example.com\n",
		"PolicyNuxk": "dns_server = 192.168.1.1 .\n",
	}
	b.RequireHorizonDNSBinding(true)
	if err := b.SetHorizonDNSBinding(ctx, true, testHorizonDNS, testWARPDNS); err != nil {
		t.Fatal(err)
	}
	warp.iface = "Bridge0"
	if err := b.SetHorizonDNSClients(ctx, []string{firstClient}, testHorizonDNS); err != nil {
		t.Fatal(err)
	}
	if f.profiles[dnsHomeProfile].intercept || f.profiles[dnsBypassProfile].intercept {
		t.Fatal("firmware interception blocks external encrypted DNS in both profiles")
	}
	requireDNSRecords(t, f, warp)
	if err := b.VerifyHorizonDNSBinding(ctx, testHorizonDNS, testWARPDNS); err != nil {
		t.Fatal(err)
	}
	f.mu.Lock()
	profiles := f.profiles
	f.profiles = map[string]*testNativeDNSProfile{}
	f.mu.Unlock()
	if err := b.VerifyHorizonDNSBinding(ctx, testHorizonDNS, testWARPDNS); err == nil {
		t.Fatal("removal of active protected DNS profiles was ignored")
	}
	f.mu.Lock()
	f.profiles = profiles
	f.mu.Unlock()
	if err := b.SetHorizonDNSClients(ctx, []string{secondClient}, testHorizonDNS); err != nil {
		t.Fatal(err)
	}
	if _, ok := f.hosts[firstClient]; ok || f.hosts[secondClient] != dnsBypassProfile {
		t.Fatalf("bypass clients were not replaced: %v", f.hosts)
	}
	if err := b.SetHorizonDNSClients(ctx, nil, testHorizonDNS); err != nil {
		t.Fatal(err)
	}
	requireDNSRecords(t, f, warp)
	if f.segment != dnsHomeProfile || len(f.hosts) != 0 || f.profiles[dnsBypassProfile] != nil {
		t.Fatalf("clearing the last exclusion must leave just the Home profile: %+v", f.dnsFilterResponse())
	}
	delete(f.proxies, "PolicyNuxk")
	if err := b.VerifyHorizonDNSBinding(ctx, testHorizonDNS, testWARPDNS); err != nil {
		t.Fatalf("the Home profile should work with no bypass proxy: %v", err)
	}
	h := DNSHook{B: b}
	if err := h.Detach(ctx, testHorizonDNS); err != nil {
		t.Fatal(err)
	}
	requireDNSRecords(t, f, warp)
	if f.engine != "" || len(f.profiles) != 0 || f.segment != "" || len(f.hosts) != 0 {
		t.Fatalf("detaching left native profiles: %+v", f.dnsFilterResponse())
	}
	if err := h.Attach(ctx, testHorizonDNS); err != nil {
		t.Fatal(err)
	}
	requireDNSRecords(t, f, warp)
	if err := b.SetHorizonDNSBinding(ctx, false, testHorizonDNS, testWARPDNS); err != nil {
		t.Fatal(err)
	}
	warp.iface = ""
	requireDNSRecords(t, f, protected, warp)
	if f.engine != "" || len(f.profiles) != 0 || f.segment != "" || len(f.hosts) != 0 {
		t.Fatalf("disabling the scope left profiles: %+v", f.dnsFilterResponse())
	}
}

func TestScopedProtectedDNSProfileFailureRestoresPreviousConfiguration(t *testing.T) {
	ctx := context.Background()
	const client = "b8:27:eb:07:b6:b6"
	protected := testDNSRecord{address: testHorizonDNS}
	for _, conflict := range []bool{false, true} {
		b, f := dnsScopeFixture(t, protected)
		f.proxies = map[string]string{"System": "dns_server = 192.168.1.1 .\n"}
		if conflict {
			f.engine = "public"
		} else {
			f.reject = "dns-proxy filter assign host profile " + client + " " + dnsBypassProfile
		}
		if err := b.SetHorizonDNSBinding(ctx, true, testHorizonDNS); err != nil {
			t.Fatal(err)
		}
		if err := b.SetHorizonDNSClients(ctx, []string{client}, testHorizonDNS); err == nil {
			t.Fatal("broken activation succeeded")
		}
		requireDNSRecords(t, f, testDNSRecord{address: testHorizonDNS, iface: "Bridge0"})
		if (f.engine != "") != conflict || len(f.profiles) != 0 || f.segment != "" || len(f.hosts) != 0 {
			t.Fatalf("profile failure left new DNS settings: %+v", f.dnsFilterResponse())
		}
	}
}

func selectHorizonDNS(t *testing.T, b *Backend, clients []string) error {
	t.Helper()
	return b.SetHorizonDNSSelection(context.Background(), clients, testHorizonDNS)
}

func TestHorizonDNSSelectionMigratesSegmentToProtectedHosts(t *testing.T) {
	ctx := context.Background()
	const selected, bypassed = "02:00:00:00:00:01", "02:00:00:00:00:02"
	protected := testDNSRecord{address: testHorizonDNS}
	warp := testDNSRecord{address: testWARPDNS, domain: "example.com"}
	foreign := testDNSRecord{address: "192.168.1.1:53", domain: "corp.test"}
	b, f := dnsScopeFixture(t, protected, warp, foreign)
	f.proxies = map[string]string{"System": "dns_server = 192.168.1.1 .\n", "PolicyNuxk": "dns_server = 192.168.1.1 .\n"}
	if err := b.SetHorizonDNSBinding(ctx, true, testHorizonDNS, testWARPDNS); err != nil {
		t.Fatal(err)
	}
	if err := b.SetHorizonDNSClients(ctx, []string{bypassed}, testHorizonDNS); err != nil {
		t.Fatal(err)
	}
	if err := selectHorizonDNS(t, b, []string{selected}); err != nil {
		t.Fatal(err)
	}
	if f.segment != "" || len(f.hosts) != 1 || f.hosts[selected] != dnsHomeProfile || f.profiles[dnsBypassProfile] != nil {
		t.Fatalf("protected DNS leaked outside selected hosts: %+v", f.dnsFilterResponse())
	}
	requireDNSRecords(t, f, foreign)
	names, err := b.ScopedNameServers(ctx, testWARPDNS)
	if err != nil || !slices.Equal(names, []string{"example.com"}) {
		t.Fatalf("WARP registration lifecycle lost during migration: %v, %v", names, err)
	}
	if err := b.ScopedNameServer(ctx, testWARPDNS, "later.example", true); err != nil {
		t.Fatal(err)
	}
	requireDNSRecords(t, f, foreign)
	delete(f.proxies, "PolicyNuxk")
	if err := b.VerifyHorizonDNSBinding(ctx, testHorizonDNS, testWARPDNS); err != nil {
		t.Fatal(err)
	}
	f.proxies["System"] += "dns_server = " + testWARPDNS + " later.example\n"
	if err := b.VerifyHorizonDNSBinding(ctx, testHorizonDNS, testWARPDNS); err == nil {
		t.Fatal("System DNS leaked a Horizon listener to unselected hosts")
	}
}

func TestHorizonDNSSelectionEmptyAndDisabledLifecycle(t *testing.T) {
	ctx := context.Background()
	const selected = "02:00:00:00:00:01"
	b, f := dnsScopeFixture(t)
	f.proxies = map[string]string{"System": "dns_server = 192.168.1.1 .\n"}
	if err := b.SetHorizonDNSBinding(ctx, true, testHorizonDNS); err != nil {
		t.Fatal(err)
	}
	if err := selectHorizonDNS(t, b, []string{selected}); err != nil {
		t.Fatal(err)
	}
	if len(f.profiles) != 0 || len(f.hosts) != 0 {
		t.Fatal("selecting a host enabled disabled protected DNS")
	}
	h := DNSHook{B: b}
	if err := h.Attach(ctx, testHorizonDNS); err != nil {
		t.Fatal(err)
	}
	if f.hosts[selected] != dnsHomeProfile || f.segment != "" {
		t.Fatalf("attach did not protect just selected host: %+v", f.dnsFilterResponse())
	}
	if err := selectHorizonDNS(t, b, []string{}); err != nil {
		t.Fatal(err)
	}
	if len(f.profiles) != 0 || len(f.hosts) != 0 || f.engine != "" {
		t.Fatalf("empty selection did not restore ordinary DNS: %+v", f.dnsFilterResponse())
	}
	if err := b.VerifyHorizonDNSBinding(ctx, testHorizonDNS); err != nil {
		t.Fatal(err)
	}
	if err := selectHorizonDNS(t, b, []string{selected}); err != nil {
		t.Fatal(err)
	}
	if f.hosts[selected] != dnsHomeProfile {
		t.Fatal("selection after an empty list forgot that protected DNS is enabled")
	}
	if err := h.Detach(ctx, testHorizonDNS); err != nil {
		t.Fatal(err)
	}
	if len(f.profiles) != 0 || len(f.hosts) != 0 || f.engine != "" {
		t.Fatalf("detach left selected DNS profiles: %+v", f.dnsFilterResponse())
	}
	if err := selectHorizonDNS(t, b, nil); err == nil {
		t.Fatal("nil selected list must not silently change the DNS selection")
	}
}

func TestHorizonDNSSelectionMigratesBroadIntercept(t *testing.T) {
	ctx := context.Background()
	const selected = "02:00:00:00:00:01"
	const enable = "dns-proxy filter profile " + dnsHomeProfile + " intercept enable"
	b, f := dnsScopeFixture(t)
	f.proxies = map[string]string{"System": "dns_server = 192.168.1.1 .\n"}
	if err := b.SetHorizonDNSBinding(ctx, true, testHorizonDNS); err != nil {
		t.Fatal(err)
	}
	if err := selectHorizonDNS(t, b, []string{selected}); err != nil {
		t.Fatal(err)
	}
	if err := (DNSHook{B: b}).Attach(ctx, testHorizonDNS); err != nil {
		t.Fatal(err)
	}
	if f.profiles[dnsHomeProfile].intercept {
		t.Fatal("a protected profile must allow client DoT and DoH")
	}

	f.mu.Lock()
	f.profiles[dnsHomeProfile].intercept = true // state left by hotfix.2
	f.ignore = strings.Replace(enable, "filter", "no filter", 1)
	f.mu.Unlock()
	if err := b.VerifyHorizonDNSBinding(ctx, testHorizonDNS); err == nil {
		t.Fatal("verification accepted the broad firmware interception")
	}
	if err := selectHorizonDNS(t, b, []string{selected}); err == nil {
		t.Fatal("reapply accepted a router response that left broad interception enabled")
	}
	f.mu.Lock()
	f.ignore = ""
	f.mu.Unlock()
	if err := selectHorizonDNS(t, b, []string{selected}); err != nil {
		t.Fatal(err)
	}
	if err := b.VerifyHorizonDNSBinding(ctx, testHorizonDNS); err != nil {
		t.Fatal(err)
	}
	if f.profiles[dnsHomeProfile].intercept || f.hosts[selected] != dnsHomeProfile ||
		f.segment != "" || len(f.hosts) != 1 {
		t.Fatalf("reapply did not repair just the selected host: %+v", f.dnsFilterResponse())
	}
}

func TestHorizonDNSSelectionFailureRestoresLegacyProfilesAndDomainRecords(t *testing.T) {
	ctx := context.Background()
	const selected, bypassed = "02:00:00:00:00:01", "02:00:00:00:00:02"
	warp := testDNSRecord{address: testWARPDNS, domain: "example.com"}
	for _, command := range []string{
		"dns-proxy filter assign host profile " + selected + " " + dnsHomeProfile,
		"dns-proxy no filter assign interface profile Home",
		"no ip name-server " + testWARPDNS + " example.com on Home",
	} {
		t.Run(command, func(t *testing.T) {
			b, f := dnsScopeFixture(t, testDNSRecord{address: testHorizonDNS}, warp)
			f.proxies = map[string]string{"System": "dns_server = 192.168.1.1 .\ndns_server = " + testWARPDNS + " example.com\n", "PolicyNuxk": "dns_server = 192.168.1.1 .\n"}
			if err := b.SetHorizonDNSBinding(ctx, true, testHorizonDNS, testWARPDNS); err != nil {
				t.Fatal(err)
			}
			if err := b.SetHorizonDNSClients(ctx, []string{bypassed}, testHorizonDNS); err != nil {
				t.Fatal(err)
			}
			f.reject = command
			if err := selectHorizonDNS(t, b, []string{selected}); err == nil {
				t.Fatal("failed selected migration returned success")
			}
			boundWarp := warp
			boundWarp.iface = "Bridge0"
			requireDNSRecords(t, f, boundWarp)
			if f.segment != dnsHomeProfile || len(f.hosts) != 1 || f.hosts[bypassed] != dnsBypassProfile || f.profiles[dnsBypassProfile] == nil {
				t.Fatalf("failed migration lost the previous DNS policy: %+v", f.dnsFilterResponse())
			}
			if err := b.VerifyHorizonDNSBinding(ctx, testHorizonDNS, testWARPDNS); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestHorizonDNSSelectionReadFailureRestoresGlobalRegistration(t *testing.T) {
	ctx := context.Background()
	b, f := dnsScopeFixture(t, testDNSRecord{address: testHorizonDNS})
	if err := b.SetHorizonDNSBinding(ctx, true, testHorizonDNS); err != nil {
		t.Fatal(err)
	}
	// Snapshot, removal snapshot, removal verification, then selection's read.
	f.failNameServerRead = f.nameServerReads + 4
	if err := selectHorizonDNS(t, b, []string{"02:00:00:00:00:01"}); err == nil {
		t.Fatal("post-migration read failure returned success")
	}
	requireDNSRecords(t, f, testDNSRecord{address: testHorizonDNS, iface: "Bridge0"})
	if len(f.profiles) != 0 || len(f.hosts) != 0 || f.segment != "" || f.engine != "" {
		t.Fatalf("failed migration left profiles: %+v", f.dnsFilterResponse())
	}
}

func TestHorizonDNSSelectionRestoresHostsAfterRestartAndLegacyRecordsOnReset(t *testing.T) {
	ctx := context.Background()
	const selected = "02:00:00:00:00:01"
	b, f := dnsScopeFixture(t, testDNSRecord{address: testHorizonDNS})
	f.proxies = map[string]string{"System": "dns_server = 192.168.1.1 .\n"}
	if err := b.SetHorizonDNSBinding(ctx, true, testHorizonDNS, testWARPDNS); err != nil {
		t.Fatal(err)
	}
	if err := selectHorizonDNS(t, b, []string{selected}); err != nil {
		t.Fatal(err)
	}
	restarted := New(b.URL)
	restarted.Run = f.firewall.run
	restarted.Addrs = b.Addrs
	if err := restarted.SetHorizonDNSBinding(ctx, true, testHorizonDNS, testWARPDNS); err != nil {
		t.Fatal(err)
	}
	if err := selectHorizonDNS(t, restarted, []string{selected}); err != nil {
		t.Fatal(err)
	}
	if err := restarted.VerifyHorizonDNSBinding(ctx, testHorizonDNS, testWARPDNS); err != nil {
		t.Fatal(err)
	}
	if f.segment != "" || len(f.hosts) != 1 || f.hosts[selected] != dnsHomeProfile {
		t.Fatalf("restart lost selected DNS hosts: %+v", f.dnsFilterResponse())
	}
	if err := restarted.ScopedNameServer(ctx, testWARPDNS, "example.com", true); err != nil {
		t.Fatal(err)
	}
	if err := restarted.ScopedNameServer(ctx, testWARPDNS, "removed.example", true); err != nil {
		t.Fatal(err)
	}
	if err := restarted.ScopedNameServer(ctx, testWARPDNS, "removed.example", false); err != nil {
		t.Fatal(err)
	}
	names, err := restarted.ScopedNameServers(ctx, testWARPDNS)
	if err != nil || !slices.Equal(names, []string{"example.com"}) {
		t.Fatalf("selected WARP registration lifecycle: %v, %v", names, err)
	}
	requireDNSRecords(t, f)
	if err := restarted.SetHorizonDNSBinding(ctx, false, testHorizonDNS, testWARPDNS); err != nil {
		t.Fatal(err)
	}
	requireDNSRecords(t, f, testDNSRecord{address: testHorizonDNS}, testDNSRecord{address: testWARPDNS, domain: "example.com"})
	if len(f.profiles) != 0 || len(f.hosts) != 0 || f.segment != "" || f.engine != "" {
		t.Fatalf("reset left selected DNS profiles: %+v", f.dnsFilterResponse())
	}
}

func TestProtectedHorizonDNSHostsUsesActiveLocalProfileBeforeBinding(t *testing.T) {
	ctx := context.Background()
	const selected = "02:00:00:00:00:01"
	b, f := dnsScopeFixture(t, testDNSRecord{address: testHorizonDNS})
	f.proxies = map[string]string{"System": "dns_server = 192.168.1.1 .\n"}
	if err := b.SetHorizonDNSBinding(ctx, true, testHorizonDNS, testWARPDNS); err != nil {
		t.Fatal(err)
	}
	if err := selectHorizonDNS(t, b, []string{selected}); err != nil {
		t.Fatal(err)
	}
	restarted := New(b.URL)
	restarted.Addrs = b.Addrs
	_, before := f.state()
	got, err := restarted.ProtectedHorizonDNSHosts(ctx, testHorizonDNS)
	if err != nil || !slices.Equal(got, []string{selected}) {
		t.Fatalf("local protected hosts = %v, %v", got, err)
	}
	got, err = restarted.ProtectedHorizonDNSHosts(ctx, testWARPDNS)
	if err != nil || len(got) != 0 {
		t.Fatalf("hosts for another local endpoint = %v, %v", got, err)
	}
	if _, after := f.state(); !slices.Equal(before, after) {
		t.Fatalf("reading assignments wrote to RCI: %v", after[len(before):])
	}
}

func TestGlobalScopeRestoresSystemDNSFromSelectedProfileAfterRestart(t *testing.T) {
	ctx := context.Background()
	b, f := dnsScopeFixture(t, testDNSRecord{address: testHorizonDNS})
	f.proxies = map[string]string{"System": "dns_server = 192.168.1.1 .\n"}
	if err := b.SetHorizonDNSBinding(ctx, true, testHorizonDNS, testWARPDNS); err != nil {
		t.Fatal(err)
	}
	if err := selectHorizonDNS(t, b, []string{"02:00:00:00:00:01"}); err != nil {
		t.Fatal(err)
	}
	requireDNSRecords(t, f)
	restarted := New(b.URL)
	restarted.Run = f.firewall.run
	restarted.Addrs = b.Addrs
	if err := restarted.SetHorizonDNSBinding(ctx, false, testHorizonDNS, testWARPDNS); err != nil {
		t.Fatal(err)
	}
	requireDNSRecords(t, f, testDNSRecord{address: testHorizonDNS})
	if len(f.profiles) != 0 || len(f.hosts) != 0 || f.segment != "" || f.engine != "" {
		t.Fatalf("global scope still has per-device DNS profiles: %+v", f.dnsFilterResponse())
	}
}
