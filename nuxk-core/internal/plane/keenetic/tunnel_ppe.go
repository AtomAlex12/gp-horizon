package keenetic

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"nuxk.dev/horizon/core/internal/state"
)

const (
	TunnelPPEHook       = "/opt/etc/ndm/netfilter.d/090-horizon-tunnel-ppe.sh"
	tunnelPPELegacyHook = "115-horizon-tunnel-ppe.sh"
	tunnelPPEState      = "tunnel-ppe"
)

const tunnelPPEHookScript = `#!/bin/sh
# Managed by GP Horizon. Restore the exception after Keenetic rebuilds mangle.
export PATH=/opt/sbin:/opt/bin:/opt/usr/sbin:/opt/usr/bin:/usr/sbin:/usr/bin:/sbin:/bin
[ "$type/$table" = iptables/mangle ] || exit 0
[ -x /opt/usr/bin/nuxk-core ] || exit 0
exec /opt/usr/bin/nuxk-core -restore-tunnel-ppe
`

const tunnelPPEChain = "NUXK_TUNNEL_PPE"

var tunnelPPETable = dnsFirewallTable{name: "mangle", entry: "FORWARD", chain: tunnelPPEChain, appendHook: true}

type tunnelPPEConfig struct {
	store *state.Store
	hook  string
	lock  string
}

func (c tunnelPPEConfig) removeLegacyHook() error {
	if c.hook == "" {
		return nil
	}
	return removeFirewallHook(filepath.Join(filepath.Dir(c.hook), tunnelPPELegacyHook), tunnelPPEHookScript)
}

func (b *Backend) ConfigureTunnelPPE(store *state.Store, hook, lock string) {
	b.tunnelPPE = tunnelPPEConfig{store: store, hook: hook, lock: lock}
}

func tunnelDevice(value, prefix, replacement string) (string, bool) {
	number, ok := strings.CutPrefix(value, prefix)
	index, err := strconv.ParseUint(number, 10, 16)
	if !ok || err != nil || strconv.FormatUint(index, 10) != number {
		return "", false
	}
	return replacement + number, true
}

func (b *Backend) tunnelPPEInterfaces(ctx context.Context) ([]string, error) {
	b.routeMu.Lock()
	defer b.routeMu.Unlock()
	if b.horizonRoutePending {
		return nil, errRouteScopePending
	}
	routes, err := b.readRoutes(ctx, b.horizonRoutePolicy)
	if err != nil {
		return nil, err
	}
	ifaces := map[string]bool{}
	for _, route := range routes {
		if route.Group != "nuxk-warp" && route.Group != "nuxk-vless" {
			continue
		}
		if name, ok := tunnelDevice(route.Interface, "OpkgTun", "opkgtun"); ok {
			ifaces[name] = true
		} else if name, ok := tunnelDevice(route.Interface, "Wireguard", "nwg"); ok {
			ifaces[name] = true
		}
	}
	return slices.Sorted(maps.Keys(ifaces)), nil
}

// RefreshTunnelPPE follows the installed native routes, including edits from
// Keenetic. The netfilter callback can run while RCI rebuilds those rules, so it
// replays the last confirmed interfaces from disk without calling RCI.
func (b *Backend) RefreshTunnelPPE(ctx context.Context) error {
	cfg := b.tunnelPPE
	if cfg.store == nil {
		return nil
	}
	var interfaces []string
	fastNAT, err := b.Run(ctx, "cat", "/proc/sys/net/netfilter/nf_conntrack_fastnat")
	if err != nil && !strings.Contains(fastNAT, "No such file or directory") {
		return fmt.Errorf("FastNAT Horizon: чтение состояния: %w", err)
	}
	if strings.TrimSpace(fastNAT) == "1" {
		interfaces, err = b.tunnelPPEInterfaces(ctx)
		if err != nil {
			return err
		}
	}
	unlock, err := lockDNSFirewall(ctx, cfg.lock)
	if err != nil {
		return err
	}
	defer unlock()
	var saved []string
	if err := cfg.store.LoadJSON(tunnelPPEState, &saved); err != nil {
		return err
	}
	if len(interfaces) != 0 {
		if err := ensureFirewallHook(cfg.hook, tunnelPPEHookScript); err != nil {
			return err
		}
		if err := cfg.removeLegacyHook(); err != nil {
			return err
		}
	}
	if !slices.Equal(saved, interfaces) {
		if err := cfg.store.SaveJSON(tunnelPPEState, interfaces); err != nil {
			return err
		}
	}
	return b.syncTunnelPPE(ctx, interfaces, false)
}

func (b *Backend) RestoreTunnelPPE(ctx context.Context) error {
	_, err := b.restoreTunnelPPE(ctx, "", false)
	return err
}

func (b *Backend) SettleTunnelPPE(ctx context.Context, iface string) error {
	return b.settleTunnelPPE(ctx, iface, 2*time.Second, 200*time.Millisecond)
}

func (b *Backend) settleTunnelPPE(ctx context.Context, iface string, window, interval time.Duration) error {
	tick := time.NewTicker(interval)
	defer tick.Stop()
	var stableSince time.Time
	for {
		active, err := b.restoreTunnelPPE(ctx, iface, !stableSince.IsZero())
		switch {
		case err != nil:
			// A later rebuild invalidates the first successful restore.
			stableSince = time.Time{}
		case !active || !stableSince.IsZero() && time.Since(stableSince) >= window:
			return nil
		case stableSince.IsZero():
			stableSince = time.Now()
		}
		select {
		case <-ctx.Done():
			return errors.Join(ctx.Err(), err)
		case <-tick.C:
		}
	}
}

func (b *Backend) restoreTunnelPPE(ctx context.Context, iface string, verifyOnly bool) (bool, error) {
	cfg := b.tunnelPPE
	unlock, err := lockDNSFirewall(ctx, cfg.lock)
	if err != nil {
		return false, err
	}
	defer unlock()
	var interfaces []string
	if err := cfg.store.LoadJSON(tunnelPPEState, &interfaces); err != nil {
		return false, err
	}
	if len(interfaces) == 0 || iface != "" && !slices.Contains(interfaces, iface) {
		return false, nil
	}
	return true, b.syncTunnelPPE(ctx, interfaces, verifyOnly)
}

func (b *Backend) ClearTunnelPPE(ctx context.Context) error {
	cfg := b.tunnelPPE
	if cfg.store == nil {
		return nil
	}
	unlock, err := lockDNSFirewall(ctx, cfg.lock)
	if err != nil {
		return err
	}
	defer unlock()
	if err := cfg.store.SaveJSON(tunnelPPEState, []string{}); err != nil {
		return err
	}
	return errors.Join(
		b.syncTunnelPPE(ctx, nil, false),
		removeFirewallHook(cfg.hook, tunnelPPEHookScript),
		cfg.removeLegacyHook(),
	)
}

func (b *Backend) syncTunnelPPE(ctx context.Context, interfaces []string, verifyOnly bool) error {
	var hooks, rules []string
	if len(interfaces) != 0 {
		hooks = []string{"-A FORWARD -p tcp -j " + tunnelPPEChain}
	}
	for _, name := range interfaces {
		_, wireguard := tunnelDevice(name, "nwg", "nwg")
		_, entware := tunnelDevice(name, "opkgtun", "opkgtun")
		if !wireguard && !entware {
			return fmt.Errorf("FastNAT Horizon: недопустимое имя интерфейса %q", name)
		}
		rules = append(rules,
			"-A "+tunnelPPEChain+" -o "+name+" -j PPE",
			"-A "+tunnelPPEChain+" -i "+name+" -j PPE")
	}
	// A mangle rebuild may hide the exception on the SYN. Use subsequent
	// packets in either direction to protect the connection once it returns.
	return b.syncDNSFirewallChain(ctx, "iptables", tunnelPPETable, hooks, rules, verifyOnly)
}
