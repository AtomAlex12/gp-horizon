package keenetic

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"

	"nuxk.dev/horizon/core/internal/state"
)

type dnsFirewallFixture struct {
	mu     sync.Mutex
	tables map[string][]string
	writes int
	fail   string
}

func (f *dnsFirewallFixture) run(_ context.Context, name string, args ...string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if slices.Equal(args[:min(len(args), 2)], []string{"-w", "-t"}) && len(args) == 4 && args[3] == "-S" {
		return strings.Join(f.tables[name+"/"+args[2]], "\n"), nil
	}
	if name != "sh" || len(args) != 5 || args[2] != "horizon-dns" {
		return "", fmt.Errorf("unexpected command %s %v", name, args)
	}
	if strings.Contains(args[3], "-m addrtype") {
		return "", fmt.Errorf("Hopper Netfilter does not provide xt_addrtype")
	}
	lines := strings.Split(args[3], "\n")
	key := strings.TrimSuffix(args[4], "-restore") + "/" + strings.TrimPrefix(lines[0], "*")
	if key == f.fail {
		f.fail = ""
		return "", fmt.Errorf("injected restore failure (%s)", key)
	}
	table := slices.Clone(f.tables[key])
	for _, line := range lines[1:] {
		fields := strings.Fields(line)
		if len(fields) < 2 {
			continue
		}
		switch fields[0] {
		case "-N", "-A":
			if strings.Contains(line, " -j REDIRECT --to-ports ") && !slices.Contains(fields, "-p") {
				return "", fmt.Errorf("Keenetic xt_REDIRECT requires an explicit protocol when changing ports")
			}
			table = append(table, line)
		case "-I":
			added := "-A " + fields[1] + " " + strings.Join(fields[3:], " ")
			table = append([]string{added}, table...)
		case "-D":
			table = slices.DeleteFunc(table, func(s string) bool { return s == "-A"+line[2:] })
		case "-F":
			table = slices.DeleteFunc(table, func(s string) bool { return strings.HasPrefix(s, "-A "+fields[1]+" ") })
		case "-X":
			table = slices.DeleteFunc(table, func(s string) bool { return s == "-N "+fields[1] })
		default:
			return "", fmt.Errorf("unexpected restore rule %q", line)
		}
	}
	f.tables[key] = table
	f.writes++
	return "", nil
}

func TestDNSPort53FollowsSelectionAndPreservesForeignRules(t *testing.T) {
	ctx := context.Background()
	const first, second = "02:00:00:00:00:01", "02:00:00:00:00:02"
	const foreign = "-A PREROUTING -p tcp --dport 443 -j MY_CHAIN"
	b, fixture := dnsScopeFixture(t, testDNSRecord{address: testHorizonDNS})
	fixture.proxies = map[string]string{"System": "dns_server = 192.168.1.1 .\n"}
	fixture.firewall.tables["iptables/nat"] = []string{foreign}
	if err := b.SetHorizonDNSBinding(ctx, true, testHorizonDNS); err != nil {
		t.Fatal(err)
	}
	if err := b.SetHorizonDNSSelection(ctx, []string{first}, testHorizonDNS); err != nil {
		t.Fatal(err)
	}
	if err := b.VerifyHorizonDNSBinding(ctx, testHorizonDNS); err != nil {
		t.Fatal(err)
	}
	writes := fixture.firewall.writes
	if err := b.SetHorizonDNSSelection(ctx, []string{first}, testHorizonDNS); err != nil || fixture.firewall.writes != writes {
		t.Fatalf("unchanged selection rewrote the firewall: %v", err)
	}
	for key, lines := range fixture.firewall.tables {
		joined := strings.Join(slices.DeleteFunc(slices.Clone(lines), func(s string) bool { return s == foreign }), "\n")
		if !strings.Contains(joined, "-p tcp -m tcp --dport 53") || !strings.Contains(joined, "-p udp -m udp --dport 53") ||
			!strings.Contains(joined, "--mac-source "+first) || strings.Contains(joined, "853") || strings.Contains(joined, "443") {
			t.Fatalf("%s active rules are not restricted to the selected client's plain DNS: %v", key, lines)
		}
	}
	fixture.firewall.fail = "ip6tables/nat"
	if err := b.SetHorizonDNSSelection(ctx, []string{second}, testHorizonDNS); err == nil {
		t.Fatal("an incomplete dual-stack update was accepted")
	}
	if err := b.VerifyHorizonDNSBinding(ctx, testHorizonDNS); err != nil {
		t.Fatalf("the failed update did not restore the former rules and profile: %v", err)
	}
	if err := b.SetHorizonDNSSelection(ctx, []string{second}, testHorizonDNS); err != nil {
		t.Fatal(err)
	}
	for key, lines := range fixture.firewall.tables {
		joined := strings.Join(lines, "\n")
		if strings.Contains(joined, first) || !strings.Contains(joined, second) {
			t.Fatalf("%s still has the old device after selection changed: %v", key, lines)
		}
	}
	if err := b.SetHorizonDNSSelection(ctx, []string{}, testHorizonDNS); err != nil {
		t.Fatal(err)
	}
	for key, lines := range fixture.firewall.tables {
		if key == "iptables/nat" && slices.Equal(lines, []string{foreign}) || key != "iptables/nat" && len(lines) == 0 {
			continue
		}
		t.Fatalf("%s cleanup added, left or removed unrelated rules: %v", key, lines)
	}
}

func TestDNSPort53RebuildRestoresOnlyChangedTable(t *testing.T) {
	ctx := context.Background()
	store, err := state.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	const member = "02:00:00:00:00:01"
	b, fixture := dnsScopeFixture(t, testDNSRecord{address: testHorizonDNS})
	paths := t.TempDir()
	b.ConfigureDNSPort53(store, paths+"/horizon-dns.sh", paths+"/horizon-dns.lock")
	fixture.proxies = map[string]string{"System": "dns_server = 192.168.1.1 .\n"}
	if err := b.SetHorizonDNSBinding(ctx, true, testHorizonDNS); err != nil {
		t.Fatal(err)
	}
	if err := b.SetHorizonDNSSelection(ctx, []string{member}, testHorizonDNS); err != nil {
		t.Fatal(err)
	}
	fixture.firewall.tables["iptables/nat"] = nil
	before := fixture.firewall.writes
	if err := b.RestoreDNSPort53(ctx, "iptables/nat"); err != nil {
		t.Fatal(err)
	}
	if fixture.firewall.writes != before+1 {
		t.Fatal("rebuild must restore just the changed table")
	}
	if err := b.VerifyHorizonDNSBinding(ctx, testHorizonDNS); err != nil {
		t.Fatal(err)
	}
	fixture.firewall.tables["iptables/filter"] = nil
	if err := b.RefreshDNSPort53(ctx); err != nil {
		t.Fatal(err)
	}
	if err := b.VerifyHorizonDNSBinding(ctx, testHorizonDNS); err != nil {
		t.Fatal(err)
	}
	if err := b.SetHorizonDNSSelection(ctx, []string{}, testHorizonDNS); err != nil {
		t.Fatal(err)
	}
	if err := b.RestoreDNSPort53(ctx, "iptables/nat"); err != nil || len(fixture.firewall.tables["iptables/nat"]) != 0 {
		t.Fatalf("rebuild reinstated an explicitly removed selection: %v", err)
	}
}

func TestDNSPort53UsesPolicyListenerAfterRebuild(t *testing.T) {
	ctx := context.Background()
	store, err := state.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	const member = "02:00:00:00:00:01"
	b, fixture := dnsScopeFixture(t, testDNSRecord{address: testHorizonDNS})
	paths := t.TempDir()
	b.ConfigureDNSPort53(store, paths+"/horizon-dns.sh", paths+"/horizon-dns.lock")
	native := func(bridge, mark, port string) []string {
		var rules []string
		for _, proto := range []string{"tcp", "udp"} {
			rules = append(rules, "-A _NDM_HOTSPOT_DNSREDIR -i "+bridge+" -p "+proto+" -m mark --mark "+mark+" -m pkttype --pkt-type unicast -m "+proto+" --dport 53 -j REDIRECT --to-ports "+port)
		}
		return rules
	}
	for _, tool := range []string{"iptables", "ip6tables"} {
		fixture.firewall.tables[tool+"/nat"] = append(native("br0", "0xffffaac", "41100"), native("br7", "0xffffaad", "41101")...)
	}
	if err := b.SetHorizonDNSBinding(ctx, true, testHorizonDNS); err != nil {
		t.Fatal(err)
	}
	if err := b.SetHorizonDNSSelection(ctx, []string{member}, testHorizonDNS); err != nil {
		t.Fatal(err)
	}
	check := func(tool, mark, port string) {
		t.Helper()
		var rules []string
		for _, rule := range fixture.firewall.tables[tool+"/nat"] {
			if strings.HasPrefix(rule, "-A "+dnsRedirectChain+" ") {
				rules = append(rules, rule)
			}
		}
		prefix := "-A " + dnsRedirectChain
		match := " -m mac --mac-source " + member + " -m mark --mark " + mark +
			" -m pkttype --pkt-type unicast -j REDIRECT --to-ports " + port
		if !slices.Equal(rules, []string{prefix + " -p tcp" + match, prefix + " -p udp" + match,
			prefix + " -m mac --mac-source " + member + " -j REDIRECT"}) {
			t.Fatalf("%s did not prefer the current policy listener over the default one: %v", tool, rules)
		}
	}
	check("iptables", "0xffffaac", "41100")
	check("ip6tables", "0xffffaac", "41100")
	const nativeJump = "-A PREROUTING -j _NDM_HOTSPOT_DNSREDIR"
	fixture.firewall.tables["iptables/nat"] = append([]string{nativeJump}, fixture.firewall.tables["iptables/nat"]...)
	if err := b.RefreshDNSPort53(ctx); err != nil {
		t.Fatal(err)
	}
	if first := fixture.firewall.tables["iptables/nat"][0]; !strings.HasSuffix(first, " -j "+dnsRedirectChain) {
		t.Fatalf("the native jump retained higher priority: %q", first)
	}
	fixture.firewall.tables["iptables/nat"] = native("br0", "0xffffaaf", "41108")
	if err := b.RestoreDNSPort53(ctx, "iptables/nat"); err != nil {
		t.Fatal(err)
	}
	check("iptables", "0xffffaaf", "41108")
}
