package keenetic

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"nuxk.dev/horizon/core/internal/state"
)

const (
	dnsRedirectChain = "NUXK_DNS_53"
	dnsGuardChain    = "NUXK_DNS_GUARD"
	dnsFirewallState = "dns-port53"
	DNSPort53Hook    = "/opt/etc/ndm/netfilter.d/110-horizon-dns.sh"
)

const dnsPort53HookScript = `#!/bin/sh
# Managed by GP Horizon. Restore just the table Keenetic has replaced.
export PATH=/opt/sbin:/opt/bin:/opt/usr/sbin:/opt/usr/bin:/usr/sbin:/usr/bin:/sbin:/bin
case "$type/$table" in iptables/nat|iptables/filter|ip6tables/nat|ip6tables/filter) ;; *) exit 0 ;; esac
[ -x /opt/usr/bin/nuxk-core ] || exit 0
exec /opt/usr/bin/nuxk-core -restore-dns-port53 "$type/$table"
`

type dnsFirewallPlan struct {
	BridgeID  string   `json:"bridge,omitempty"`
	Segment   bool     `json:"segment,omitempty"`
	Protected []string `json:"protected,omitempty"`
	Excluded  []string `json:"excluded,omitempty"`
}

// ConfigureDNSPort53 is used by the installed router daemon and its helpers.
func (b *Backend) ConfigureDNSPort53(store *state.Store, hook, lock string) {
	b.dnsFirewallStore, b.dnsFirewallHook, b.dnsFirewallLock = store, hook, lock
}

func (b *Backend) saveDNSFirewallPlan(plan dnsFirewallPlan) error {
	if b.dnsFirewallStore == nil {
		return nil
	}
	var saved dnsFirewallPlan
	if err := b.dnsFirewallStore.LoadJSON(dnsFirewallState, &saved); err != nil {
		return err
	}
	if plan.BridgeID != saved.BridgeID || plan.Segment != saved.Segment ||
		!slices.Equal(plan.Protected, saved.Protected) || !slices.Equal(plan.Excluded, saved.Excluded) {
		if err := b.dnsFirewallStore.SaveJSON(dnsFirewallState, plan); err != nil {
			return err
		}
	}
	if plan.BridgeID == "" {
		return nil
	}
	return ensureFirewallHook(b.dnsFirewallHook, dnsPort53HookScript)
}

func ensureFirewallHook(path, script string) error {
	data, err := os.ReadFile(path)
	if err == nil {
		if string(data) != script {
			return fmt.Errorf("Horizon: путь к обработчику firewall уже занят: %s", path)
		}
		return nil
	}
	if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".horizon-hook-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	_, writeErr := tmp.WriteString(script)
	chmodErr := tmp.Chmod(0o755)
	if err := errors.Join(writeErr, chmodErr, tmp.Close()); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}

func (b *Backend) removeDNSPort53Hook() error {
	return removeFirewallHook(b.dnsFirewallHook, dnsPort53HookScript)
}

func removeFirewallHook(path, script string) error {
	if path == "" {
		return nil
	}
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil || string(data) != script {
		return err
	}
	return os.Remove(path)
}

// RestoreDNSPort53 handles one firewall-table rebuild even during daemon restart.
func (b *Backend) RestoreDNSPort53(ctx context.Context, event string) error {
	tool, tableName, _ := strings.Cut(event, "/")
	if tool != "iptables" && tool != "ip6tables" || b.dnsFirewallStore == nil {
		return errors.New("DNS Horizon: неизвестное событие firewall")
	}
	// Use the existing lock file as the rebuild notification. Mark it before
	// acquiring the lock so the daemon knows a callback is already pending.
	if b.dnsFirewallLock != "" {
		now := time.Now()
		if err := os.Chtimes(b.dnsFirewallLock, now, now); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	unlock, err := lockDNSFirewall(ctx, b.dnsFirewallLock)
	if err != nil {
		return err
	}
	defer unlock()
	var plan dnsFirewallPlan
	if err := b.dnsFirewallStore.LoadJSON(dnsFirewallState, &plan); err != nil || plan.BridgeID == "" {
		return err
	}
	bridge, err := dnsLinuxBridge(plan.BridgeID)
	if err != nil {
		return err
	}
	for _, mac := range slices.Concat(plan.Protected, plan.Excluded) {
		if parsed, err := net.ParseMAC(mac); err != nil || len(parsed) != 6 || parsed.String() != mac {
			return errors.New("DNS Horizon: недопустимый MAC в сохранённых правилах firewall")
		}
	}
	for _, table := range dnsFirewallTables {
		if tableName == table.name {
			return b.syncDNSFirewallTable(ctx, tool, table, bridge, dnsNativeState{
				segment: plan.Segment, protectedHosts: plan.Protected, hosts: plan.Excluded,
			}, false)
		}
	}
	return errors.New("DNS Horizon: неизвестная таблица firewall")
}

// RefreshDNSPort53 is a periodic readback and repair for a healthy DNS service.
func (b *Backend) RefreshDNSPort53(ctx context.Context) error {
	b.dnsBindingMu.Lock()
	defer b.dnsBindingMu.Unlock()
	if !b.dnsBindingLAN || !b.dnsProfileActive || b.dnsProfileSelected && len(b.dnsProfileClients) == 0 {
		return nil
	}
	want, err := b.protectedDNSState(ctx, b.dnsProfileEndpoint, b.dnsProfileClients)
	if err != nil {
		return err
	}
	return b.syncDNSPort53(ctx, want, false)
}

// waitForDNSPort53 runs after the last native write of a scope change. The
// RCI reply only acknowledges the configuration, while Keenetic can replace
// the kernel tables later. The netfilter callback also records rebuilds too
// short to see in a readback.
func (b *Backend) waitForDNSPort53(ctx context.Context) error {
	if b.dnsFirewallStore == nil {
		return nil
	}
	b.dnsBindingMu.Lock()
	defer b.dnsBindingMu.Unlock()
	var plan dnsFirewallPlan
	if err := b.dnsFirewallStore.LoadJSON(dnsFirewallState, &plan); err != nil || plan.BridgeID == "" {
		return err
	}
	want := dnsNativeState{
		home:           dnsNativeProfile{exists: true},
		segment:        plan.Segment,
		protectedHosts: plan.Protected,
		hosts:          plan.Excluded,
	}

	const quiet = 3 * time.Second
	ctx, cancel := context.WithTimeout(ctx, 22*time.Second)
	defer cancel()
	ticker := time.NewTicker(250 * time.Millisecond)
	defer ticker.Stop()
	var confirmedSince, lastRebuild time.Time
	var lastFailure error
	for {
		err := b.syncDNSPort53(ctx, want, true)
		if err != nil {
			lastFailure = errors.Join(err, b.syncDNSPort53(ctx, want, false))
			confirmedSince = time.Time{}
		} else {
			var rebuilt time.Time
			if b.dnsFirewallLock != "" {
				info, err := os.Stat(b.dnsFirewallLock)
				if err != nil && !errors.Is(err, os.ErrNotExist) {
					return err
				}
				if info != nil {
					rebuilt = info.ModTime()
				}
			}
			now := time.Now()
			if confirmedSince.IsZero() || !rebuilt.Equal(lastRebuild) {
				confirmedSince = now
				lastRebuild = rebuilt
			} else if now.Sub(confirmedSince) >= quiet {
				return nil
			}
		}

		select {
		case <-ctx.Done():
			return errors.Join(lastFailure, ctx.Err())
		case <-ticker.C:
		}
	}
}

func dnsLinuxBridge(id string) (string, error) {
	index, found := strings.CutPrefix(id, "Bridge")
	n, err := strconv.ParseUint(index, 10, 16)
	if !found || err != nil {
		return "", fmt.Errorf("DNS Horizon: неизвестный Linux-интерфейс для %q", id)
	}
	return "br" + strconv.FormatUint(n, 10), nil
}

type dnsFirewallTable struct {
	name, entry, chain, action string
	appendHook                 bool
}

var dnsFirewallTables = []dnsFirewallTable{
	{name: "filter", entry: "FORWARD", chain: dnsGuardChain, action: "REJECT"},
	{name: "nat", entry: "PREROUTING", chain: dnsRedirectChain, action: "REDIRECT"},
}

// Keenetic uses the same native intercept switch for redirecting plain DNS
// and blocking client DoT/DoH. Keep its profile assignments but implement
// plain DNS capture independently. The FORWARD guard covers packets left
// unredirected by an existing conntrack entry or a missing NAT jump.
func (b *Backend) syncDNSPort53(ctx context.Context, state dnsNativeState, verifyOnly bool) error {
	unlock, err := lockDNSFirewall(ctx, b.dnsFirewallLock)
	if err != nil {
		return err
	}
	defer unlock()
	active := state.home.exists && !state.home.intercept && (state.segment || len(state.protectedHosts) != 0)
	var bridge string
	var plan dnsFirewallPlan
	if active {
		bridge, err = dnsLinuxBridge(b.dnsBindingHome)
		if err != nil {
			return err
		}
		plan = dnsFirewallPlan{b.dnsBindingHome, state.segment, state.protectedHosts, state.hosts}
	}
	if !verifyOnly {
		if err := b.saveDNSFirewallPlan(plan); err != nil {
			return err
		}
	}
	for _, tool := range []string{"iptables", "ip6tables"} {
		for _, table := range dnsFirewallTables {
			if err := b.syncDNSFirewallTable(ctx, tool, table, bridge, state, verifyOnly); err != nil {
				// RCI supports systems without an IPv6 stack. Never ignore an
				// ip6tables failure on an IPv6-capable router.
				if tool == "ip6tables" {
					status, checkErr := b.Run(ctx, "sh", "-c", "if [ -s /proc/net/if_inet6 ]; then printf enabled; else printf disabled; fi")
					if checkErr == nil && status == "disabled" {
						break
					}
				}
				return err
			}
		}
	}
	return nil
}

func dnsFirewallRules(tool string, table dnsFirewallTable, bridge string, state dnsNativeState, listeners []vpnDNSTarget) (hooks, rules []string) {
	if bridge == "" {
		return nil, nil
	}
	for _, proto := range []string{"tcp", "udp"} {
		hook := "-A " + table.entry + " -i " + bridge + " -p " + proto + " -m " + proto + " --dport 53"
		hooks = append(hooks, hook+" -j "+table.chain)
	}
	action := table.action
	if action == "REJECT" {
		reason := "icmp-port-unreachable"
		if tool == "ip6tables" {
			reason = "icmp6-port-unreachable"
		}
		// xtables includes its default reject reason in -S, so spell it out
		// to compare the rule with what the kernel actually returned.
		action += " --reject-with " + reason
	}
	appendCapture := func(match string) {
		for _, listener := range listeners {
			// Use the original packet's policy mark so ndnproxy can populate
			// that policy's domain route sets, even for requests sent to an
			// external resolver.
			for _, proto := range []string{"tcp", "udp"} {
				rules = append(rules, "-A "+table.chain+" -p "+proto+match+" -m mark --mark "+listener.mark+
					" -m pkttype --pkt-type unicast -j REDIRECT --to-ports "+listener.port)
			}
		}
		rules = append(rules, "-A "+table.chain+match+" -j "+action)
	}
	if state.segment {
		for _, mac := range state.hosts {
			rules = append(rules, "-A "+table.chain+" -m mac --mac-source "+mac+" -j RETURN")
		}
		appendCapture("")
	} else {
		for _, mac := range state.protectedHosts {
			appendCapture(" -m mac --mac-source " + mac)
		}
	}
	return hooks, rules
}

func (b *Backend) syncDNSFirewallTable(ctx context.Context, tool string, table dnsFirewallTable, bridge string, state dnsNativeState, verifyOnly bool) error {
	var listeners []vpnDNSTarget
	if table.name == "nat" && bridge != "" {
		out, err := b.Run(ctx, tool, "-w", "-t", table.name, "-S")
		if err != nil {
			return fmt.Errorf("DNS Horizon: чтение DNS-резолверов %s: %w (%s)", tool, err, strings.TrimSpace(out))
		}
		listeners = policyDNSListeners(out, bridge)
	}
	hooks, rules := dnsFirewallRules(tool, table, bridge, state, listeners)
	return b.syncDNSFirewallChain(ctx, tool, table, hooks, rules, verifyOnly)
}

func (b *Backend) syncDNSFirewallChain(ctx context.Context, tool string, table dnsFirewallTable, hooks, rules []string, verifyOnly bool) error {
	active := len(rules) != 0
	read := func() (bool, bool, []string, []string, error) {
		out, err := b.Run(ctx, tool, "-w", "-t", table.name, "-S")
		if err != nil {
			if !active && (errors.Is(err, exec.ErrNotFound) || strings.Contains(out, "Table does not exist")) {
				return false, true, nil, nil, nil
			}
			return false, false, nil, nil, fmt.Errorf("Horizon: чтение %s/%s: %w (%s)", tool, table.name, err, strings.TrimSpace(out))
		}
		var exists, nativeDNSFirst bool
		ordered := true
		var gotHooks, gotRules []string
		for line := range strings.SplitSeq(out, "\n") {
			line = strings.TrimSpace(line)
			switch {
			case line == "-N "+table.chain:
				exists = true
			case table.chain == dnsRedirectChain && strings.HasPrefix(line, "-A "+table.entry+" ") &&
				(strings.HasSuffix(line, " -j _NDM_HOTSPOT_DNSREDIR") || strings.HasSuffix(line, " -j _NDM_DNS_FLT_REDIR")):
				nativeDNSFirst = true
			case strings.HasPrefix(line, "-A "+table.entry+" ") && strings.HasSuffix(line, " -j "+table.chain):
				gotHooks = append(gotHooks, line)
				ordered = ordered && !nativeDNSFirst
			case table.appendHook && len(gotHooks) != 0 && strings.HasPrefix(line, "-A "+table.entry+" "):
				ordered = false
			case strings.HasPrefix(line, "-A "+table.chain+" "):
				gotRules = append(gotRules, line)
			}
		}
		return exists, ordered, gotHooks, gotRules, nil
	}
	match := func(exists, ordered bool, gotHooks, gotRules []string) bool {
		return exists == active && ordered && slices.Equal(gotHooks, hooks) && slices.EqualFunc(gotRules, rules, strings.EqualFold)
	}
	exists, ordered, gotHooks, gotRules, err := read()
	if err != nil || match(exists, ordered, gotHooks, gotRules) {
		return err
	}
	if !verifyOnly {
		batch := []string{"*" + table.name}
		for _, hook := range gotHooks {
			batch = append(batch, "-D"+hook[2:])
		}
		if exists {
			batch = append(batch, "-F "+table.chain)
		}
		if !active {
			if exists {
				batch = append(batch, "-X "+table.chain)
			}
		} else {
			if !exists {
				batch = append(batch, "-N "+table.chain)
			}
			batch = append(batch, rules...)
			if table.appendHook {
				batch = append(batch, hooks...)
			} else {
				for _, hook := range slices.Backward(hooks) {
					batch = append(batch, "-I "+table.entry+" 1"+strings.TrimPrefix(hook, "-A "+table.entry))
				}
			}
		}
		batch = append(batch, "COMMIT", "")
		if out, err := b.Run(ctx, "sh", "-c", `printf '%s' "$1" | "$2" --noflush`, "horizon-dns", strings.Join(batch, "\n"), tool+"-restore"); err != nil {
			return fmt.Errorf("Horizon: настройка %s/%s: %w (%s)", tool, table.name, err, strings.TrimSpace(out))
		}
		exists, ordered, gotHooks, gotRules, err = read()
		if err != nil || match(exists, ordered, gotHooks, gotRules) {
			return err
		}
	}
	return fmt.Errorf("Horizon: %s/%s не подтвердил цепочку %s", tool, table.name, table.chain)
}
