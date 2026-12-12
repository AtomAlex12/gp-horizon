package keenetic

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"math/bits"
	"net/netip"
	"slices"
	"strconv"
	"strings"
	"time"
)

type VPNDNSMode string

const (
	VPNDNSRoute  VPNDNSMode = "route"
	VPNDNSClient VPNDNSMode = "client"
	vpnDNSState             = "vpn-dns"
)

func (m VPNDNSMode) Valid() bool { return m == VPNDNSRoute || m == VPNDNSClient }

type vpnDNSPool struct {
	Start string `json:"pool-start"`
	Size  string `json:"pool-size"`
	Users map[string]struct {
		Access  bool   `json:"access"`
		Address string `json:"address"`
	} `json:"users"`
}

type pooledVPNConfig struct {
	Enabled   *bool  `json:"enable"`
	Interface string `json:"interface"`
	vpnDNSPool
}

func (b *Backend) readPooledVPN(ctx context.Context, name, path string) (*pooledVPNConfig, error) {
	var native pooledVPNConfig
	if err := b.get(ctx, path, &native); err != nil {
		var status *rciStatusError
		if errors.As(err, &status) && status.code == 404 {
			return nil, nil
		}
		return nil, err
	}
	if native.Enabled == nil {
		return nil, fmt.Errorf("KeeneticOS не подтвердил состояние %s", name)
	}
	if !*native.Enabled {
		return nil, nil
	}
	return &native, nil
}

func (p vpnDNSPool) prefixes() ([]netip.Prefix, error) {
	first, err := netip.ParseAddr(p.Start)
	count, countErr := strconv.ParseUint(p.Size, 10, 64)
	if err != nil || !first.Is4() || countErr != nil || count == 0 || count > 1<<32 {
		return nil, errors.New("KeeneticOS не вернул корректный пул IPv4")
	}
	a := first.As4()
	start := uint64(binary.BigEndian.Uint32(a[:]))
	if start+count > 1<<32 {
		return nil, errors.New("пул VPN выходит за диапазон IPv4")
	}
	var result []netip.Prefix
	for count != 0 {
		size := min(bits.TrailingZeros32(uint32(start)), bits.Len64(count)-1)
		binary.BigEndian.PutUint32(a[:], uint32(start))
		result = append(result, netip.PrefixFrom(netip.AddrFrom4(a), 32-size))
		start += 1 << size
		count -= 1 << size
	}
	for _, user := range p.Users {
		if !user.Access || user.Address == "" {
			continue
		}
		addr, err := netip.ParseAddr(user.Address)
		if err != nil || !addr.Is4() {
			return nil, errors.New("KeeneticOS вернул некорректный статический IPv4-адрес VPN")
		}
		if !slices.ContainsFunc(result, func(prefix netip.Prefix) bool { return prefix.Contains(addr) }) {
			result = append(result, netip.PrefixFrom(addr, 32))
		}
	}
	slices.SortFunc(result, func(a, b netip.Prefix) int { return a.Addr().Compare(b.Addr()) })
	return result, nil
}

type vpnDNSTarget struct {
	mark string
	port string
}

// locateIKEv2DNSIngress reads the native IKEv2-server INPUT rule.
// The XFRM interface has no IPv4 address, so DNS must be sent to the
// gateway accepted by that rule instead of using REDIRECT on the interface.
func (b *Backend) locateIKEv2DNSIngress(ctx context.Context) (string, netip.Addr, error) {
	const chain = "_NDM_IKE2SRVVPN_IN"
	output, err := b.Run(ctx, "iptables", "-w", "-t", "filter", "-S", chain)
	if err != nil {
		return "", netip.Addr{}, fmt.Errorf("чтение входящего интерфейса IKEv2: %w", err)
	}
	var iface string
	var gateway netip.Addr
	for line := range strings.SplitSeq(output, "\n") {
		fields := strings.Fields(line)
		if len(fields) != 8 || fields[0] != "-A" || fields[1] != chain || fields[2] != "-d" ||
			fields[4] != "-i" || fields[6] != "-j" || fields[7] != "ACCEPT" {
			continue
		}
		prefix, parseErr := netip.ParsePrefix(fields[3])
		suffix, found := strings.CutPrefix(fields[5], "xfrms")
		index, indexErr := strconv.ParseUint(suffix, 10, 16)
		if parseErr != nil || !prefix.Addr().Is4() || prefix.Bits() != 32 || !prefix.Addr().IsGlobalUnicast() ||
			!found || indexErr != nil || fields[5] != "xfrms"+strconv.FormatUint(index, 10) {
			continue
		}
		if iface != "" && (iface != fields[5] || gateway != prefix.Addr()) {
			return "", netip.Addr{}, errors.New("KeeneticOS вернул неоднозначный входящий интерфейс IKEv2")
		}
		iface, gateway = fields[5], prefix.Addr()
	}
	if iface == "" {
		return "", netip.Addr{}, errors.New("KeeneticOS не показал входящий интерфейс и шлюз IKEv2")
	}
	return iface, gateway, nil
}

// Keenetic allocates the DNS listeners and marks at runtime. Learn the
// Horizon listener from the native rule for this segment, never from a
// firmware-version-specific port. Both TCP and UDP must describe it.
func vpnHorizonDNSTarget(rules, bridge string) (vpnDNSTarget, error) {
	targets := policyDNSListeners(rules, bridge)
	if len(targets) > 1 {
		return vpnDNSTarget{}, errors.New("KeeneticOS вернул несколько DNS-резолверов политики VPN")
	}
	if len(targets) == 1 {
		return targets[0], nil
	}
	return vpnDNSTarget{}, errors.New("KeeneticOS не показал DNS-резолвер политики Horizon для этого сегмента")
}

func policyDNSListeners(rules, bridge string) []vpnDNSTarget {
	type listener struct {
		port               uint64
		tcp, udp, conflict bool
	}
	marks := map[uint64]listener{}
	for line := range strings.SplitSeq(rules, "\n") {
		fields := strings.Fields(line)
		option := func(name string) string {
			if i := slices.Index(fields, name); i >= 0 && i+1 < len(fields) {
				return fields[i+1]
			}
			return ""
		}
		if len(fields) < 2 || fields[0] != "-A" || fields[1] != "_NDM_HOTSPOT_DNSREDIR" ||
			option("-i") != bridge || option("--dport") != "53" || option("-j") != "REDIRECT" {
			continue
		}
		proto := option("-p")
		p, portErr := strconv.ParseUint(option("--to-ports"), 10, 16)
		m, markErr := strconv.ParseUint(option("--mark"), 0, 32)
		if proto != "tcp" && proto != "udp" || portErr != nil || p <= 53 || markErr != nil || m == 0 {
			continue
		}
		got := marks[m]
		got.conflict = got.conflict || got.port != 0 && got.port != p
		got.port = p
		got.tcp = got.tcp || proto == "tcp"
		got.udp = got.udp || proto == "udp"
		marks[m] = got
	}
	var targets []vpnDNSTarget
	for mark, got := range marks {
		if !got.conflict && got.tcp && got.udp {
			targets = append(targets, vpnDNSTarget{mark: fmt.Sprintf("0x%x", mark), port: strconv.FormatUint(got.port, 10)})
		}
	}
	slices.SortFunc(targets, func(a, b vpnDNSTarget) int { return strings.Compare(a.mark, b.mark) })
	return targets
}

var vpnDNSRedirect = dnsFirewallTable{name: "nat", entry: "PREROUTING", chain: "NUXK_VPN_DNS"}
var vpnDNSGuard = dnsFirewallTable{name: "filter", entry: "FORWARD", chain: "NUXK_VPN_DNS_GUARD"}

type vpnDNSAdapter struct {
	id, name, path, state, ingress string
	redirect, guard                dnsFirewallTable
}

var vpnDNSAdapters = []vpnDNSAdapter{
	{
		id: "openconnect", name: "OpenConnect", path: "oc-server/config",
		state: vpnDNSState, ingress: "oc+", redirect: vpnDNSRedirect, guard: vpnDNSGuard,
	},
	{
		id: "ikev2", name: "IKEv2/IPsec", path: "crypto/virtual-ip-server-ikev2",
		state:    "vpn-dns-ikev2",
		redirect: dnsFirewallTable{name: "nat", entry: "PREROUTING", chain: "NUXK_IKEV2_DNS"},
		guard:    dnsFirewallTable{name: "filter", entry: "FORWARD", chain: "NUXK_IKEV2_DNS_GUARD"},
	},
}

func vpnDNSAdapterFor(id string) *vpnDNSAdapter {
	for i := range vpnDNSAdapters {
		if vpnDNSAdapters[i].id == id {
			return &vpnDNSAdapters[i]
		}
	}
	return nil
}

func (b *Backend) syncVPNDNS(ctx context.Context, adapter vpnDNSAdapter, prefixes []netip.Prefix, bridge string, route VPNPolicyMode) error {
	unlock, err := lockDNSFirewall(ctx, b.dnsFirewallLock)
	if err != nil {
		return err
	}
	defer unlock()
	if len(prefixes) == 0 {
		if err := b.syncDNSFirewallChain(ctx, "iptables", adapter.redirect, nil, nil, false); err != nil {
			return err
		}
		return b.syncDNSFirewallChain(ctx, "iptables", adapter.guard, nil, nil, false)
	}
	ingress := adapter.ingress
	var gateway netip.Addr
	if adapter.id == "ikev2" {
		ingress, gateway, err = b.locateIKEv2DNSIngress(ctx)
		if err != nil {
			return err
		}
	}
	// FORWARD catches queries that already have a conntrack entry and
	// therefore skip NAT, as well as a temporarily missing native redirect.
	hooks, rules := vpnDNSRules(adapter.guard, ingress, prefixes, vpnDNSTarget{}, gateway)
	if err := b.syncDNSFirewallChain(ctx, "iptables", adapter.guard, hooks, rules, false); err != nil {
		return err
	}
	target := vpnDNSTarget{port: "53"}
	if adapter.id == "ikev2" {
		// Keenetic leaves directly routed IKEv2 traffic unmarked. Keep the
		// old redirect from matching if the native Horizon policy changes
		// before its new DNS listener is available to this reconciler.
		target.mark = "0x0"
	}
	if route == VPNPolicyHorizon {
		output, err := b.Run(ctx, "iptables", "-w", "-t", "nat", "-S", "_NDM_HOTSPOT_DNSREDIR")
		if err != nil {
			return fmt.Errorf("чтение DNS политики KeeneticOS: %w", err)
		}
		target, err = vpnHorizonDNSTarget(output, bridge)
		if err != nil {
			return err
		}
	}
	hooks, rules = vpnDNSRules(adapter.redirect, ingress, prefixes, target, gateway)
	return b.syncDNSFirewallChain(ctx, "iptables", adapter.redirect, hooks, rules, false)
}

func vpnDNSRules(table dnsFirewallTable, ingress string, prefixes []netip.Prefix, target vpnDNSTarget, gateway netip.Addr) (hooks, rules []string) {
	for _, proto := range []string{"tcp", "udp"} {
		hooks = append(hooks, "-A "+table.entry+" -i "+ingress+" -p "+proto+" -m "+proto+" --dport 53 -j "+table.chain)
	}
	for _, prefix := range prefixes {
		source := "-A " + table.chain + " -s " + prefix.String()
		if target.port == "" {
			rules = append(rules, source+" -j REJECT --reject-with icmp-port-unreachable")
			continue
		}
		for _, proto := range []string{"tcp", "udp"} {
			rule := source + " -p " + proto
			if target.mark != "" {
				rule += " -m mark --mark " + target.mark
			}
			if gateway.IsValid() {
				rules = append(rules, rule+" -j DNAT --to-destination "+gateway.String()+":"+target.port)
			} else {
				rules = append(rules, rule+" -j REDIRECT --to-ports "+target.port)
			}
		}
	}
	return hooks, rules
}

// ClearVPNDNS is used by uninstall; the rules are independent of LAN DNS.
func (b *Backend) ClearVPNDNS(ctx context.Context) error {
	if b.dnsFirewallStore == nil {
		return nil
	}
	var err error
	for _, adapter := range vpnDNSAdapters {
		err = errors.Join(err, b.syncVPNDNS(ctx, adapter, nil, "", ""))
	}
	return err
}

func (b *Backend) readVPNDNSMode(adapter vpnDNSAdapter) (VPNDNSMode, error) {
	mode := VPNDNSRoute
	err := b.dnsFirewallStore.LoadJSON(adapter.state, &mode)
	if err == nil && !mode.Valid() {
		err = errors.New("неизвестный сохранённый режим DNS входящего VPN")
	}
	return mode, err
}

func (b *Backend) reconcileVPNDNS(ctx context.Context, view *VPNPolicyView, skipID string) {
	if b.dnsFirewallStore == nil {
		return
	}
	for i := range view.Servers {
		row := &view.Servers[i]
		if vpnDNSAdapterFor(row.ID) == nil {
			row.DNSError = "Управление DNS для этого VPN пока недоступно"
		}
	}
	for _, adapter := range vpnDNSAdapters {
		if adapter.id != skipID {
			_ = b.reconcileVPNServerDNS(ctx, view, adapter)
		}
	}
}

func (b *Backend) reconcileVPNServerDNS(ctx context.Context, view *VPNPolicyView, adapter vpnDNSAdapter) error {
	i := slices.IndexFunc(view.Servers, func(row VPNServerPolicy) bool { return row.ID == adapter.id })
	if i < 0 {
		return b.syncVPNDNS(ctx, adapter, nil, "", "")
	}
	row := &view.Servers[i]
	if err := view.dnsReadErrors[adapter.id]; err != nil {
		row.Reason = "KeeneticOS временно не подтвердил настройки сервера."
		row.DNSError = err.Error()
		return err
	}
	mode, err := b.readVPNDNSMode(adapter)
	row.DNSMode = mode
	row.DNSError, row.DNSResolver = "", ""
	row.DNSWritable = row.dnsEligible && err == nil
	if err != nil {
		row.DNSError = err.Error()
		return err
	}
	if !row.dnsEligible {
		row.DNSError = row.Reason
		return b.syncVPNDNS(ctx, adapter, nil, "", "")
	}
	if mode == VPNDNSClient {
		if err := b.syncVPNDNS(ctx, adapter, nil, "", ""); err != nil {
			row.DNSError = err.Error()
			return err
		}
		row.DNSResolver = "client"
		return nil
	}
	prefixes, err := view.dnsPools[adapter.id].prefixes()
	if err != nil {
		row.DNSError = err.Error()
		return err
	}
	bridge, err := dnsLinuxBridge(row.Interface)
	if err == nil {
		err = b.syncVPNDNS(ctx, adapter, prefixes, bridge, row.Mode)
	}
	if err != nil {
		row.DNSError = err.Error()
		return err
	}
	row.DNSResolver = "system"
	if row.Mode == VPNPolicyHorizon {
		row.DNSResolver = "horizon"
	}
	return nil
}

func (b *Backend) setVPNDNS(ctx context.Context, before VPNPolicyView, update VPNPolicyUpdate) (VPNPolicyView, error) {
	adapter := vpnDNSAdapterFor(update.ID)
	if b.dnsFirewallStore == nil || adapter == nil || !update.DNSMode.Valid() || !update.BaseDNSMode.Valid() {
		return before, ErrVPNPolicyConflict
	}
	previous, err := b.readVPNDNSMode(*adapter)
	if err != nil {
		return before, err
	}
	if previous != update.BaseDNSMode {
		return before, ErrVPNPolicyConflict
	}
	if previous != update.DNSMode {
		if err := b.dnsFirewallStore.SaveJSON(adapter.state, update.DNSMode); err != nil {
			return before, err
		}
	}
	if err := b.reconcileVPNServerDNS(ctx, &before, *adapter); err != nil {
		if previous == update.DNSMode {
			return before, err
		}
		saveErr := b.dnsFirewallStore.SaveJSON(adapter.state, previous)
		restoreCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 4*time.Second)
		defer cancel()
		restoreErr := b.reconcileVPNServerDNS(restoreCtx, &before, *adapter)
		return before, errors.Join(err, saveErr, restoreErr)
	}
	b.reconcileVPNDNS(ctx, &before, update.ID)
	return before, nil
}

// RefreshVPNDNS adopts native policy changes and repairs a rebuilt firewall
// even while the Horizon Web page is closed.
func (b *Backend) RefreshVPNDNS(ctx context.Context) error {
	b.vpnPolicyMu.Lock()
	defer b.vpnPolicyMu.Unlock()
	return b.refreshVPNDNSLocked(ctx)
}

func (b *Backend) refreshVPNDNSLocked(ctx context.Context) error {
	if b.dnsFirewallStore == nil {
		return nil
	}
	view := VPNPolicyView{dnsPools: make(map[string]vpnDNSPool)}
	active := make([]vpnDNSAdapter, 0, len(vpnDNSAdapters))
	var result error
	for _, adapter := range vpnDNSAdapters {
		native, err := b.readPooledVPN(ctx, adapter.name, adapter.path)
		switch {
		case err != nil:
			result = errors.Join(result, err)
		case native == nil:
			result = errors.Join(result, b.syncVPNDNS(ctx, adapter, nil, "", ""))
		default:
			view.Servers = append(view.Servers, VPNServerPolicy{ID: adapter.id, Name: adapter.name, Interface: native.Interface})
			view.dnsPools[adapter.id] = native.vpnDNSPool
			active = append(active, adapter)
		}
	}
	if len(active) == 0 {
		return result
	}
	interfaces, err := b.readVPNInterfaces(ctx)
	if err != nil {
		return errors.Join(result, err)
	}
	if err := b.populateVPNPolicyModes(ctx, interfaces, view.Servers); err != nil {
		return errors.Join(result, err)
	}
	for _, adapter := range active {
		result = errors.Join(result, b.reconcileVPNServerDNS(ctx, &view, adapter))
	}
	return result
}
