package keenetic

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"sort"
	"strings"
	"time"
)

type VPNPolicyMode string

const (
	VPNPolicyHorizon VPNPolicyMode = "horizon"
	VPNPolicyDirect  VPNPolicyMode = "direct"
	VPNPolicyOther   VPNPolicyMode = "other"
)

type VPNServerPolicy struct {
	ID            string        `json:"id"`
	Name          string        `json:"name"`
	Interface     string        `json:"interface"`
	Mode          VPNPolicyMode `json:"mode"`
	Writable      bool          `json:"writable"`
	Reason        string        `json:"reason,omitempty"`
	DNSMode       VPNDNSMode    `json:"dns_mode,omitempty"`
	DNSWritable   bool          `json:"dns_writable,omitempty"`
	DNSResolver   string        `json:"dns_resolver,omitempty"`
	DNSError      string        `json:"dns_error,omitempty"`
	dnsEligible   bool
	scopeEligible bool
}

type VPNPolicyView struct {
	Servers       []VPNServerPolicy `json:"servers"`
	Global        bool              `json:"global,omitempty"`
	dnsPools      map[string]vpnDNSPool
	dnsReadErrors map[string]error
}

type VPNPolicyUpdate struct {
	ID          string        `json:"id"`
	Interface   string        `json:"interface"`
	Mode        VPNPolicyMode `json:"mode"`
	BaseMode    VPNPolicyMode `json:"base_mode"`
	DNSMode     VPNDNSMode    `json:"dns_mode,omitempty"`
	BaseDNSMode VPNDNSMode    `json:"base_dns_mode,omitempty"`
}

var ErrVPNPolicyConflict = errors.New("назначение VPN изменилось или недоступно")

var vpnTargetID = regexp.MustCompile(`^(Bridge|Wireguard|OpenVPN)[0-9]+$`)

var builtinVPNServers = []struct{ id, name, path string }{
	{"wireguard", "WireGuard", "wireguard-server/config"},
	{"ikev2", "IKEv2/IPsec", "crypto/virtual-ip-server-ikev2"},
	{"openconnect", "OpenConnect", "oc-server/config"},
	{"l2tp", "L2TP/IPsec", "crypto/l2tp-server"},
	{"pptp", "PPTP", "vpn-server/config"},
	{"ikev1", "IKEv1/IPsec XAuth", "crypto/virtual-ip-server"},
}

type vpnInterface struct {
	Name     string          `json:"interface-name"`
	Label    string          `json:"description"`
	Type     string          `json:"type"`
	Security string          `json:"security-level"`
	Bridge   json.RawMessage `json:"bridge"`
}

type vpnNativeConfig struct {
	Enabled   bool   `json:"enable"`
	Interface string `json:"interface"`
}

func (b *Backend) VPNPolicies(ctx context.Context) (VPNPolicyView, error) {
	b.vpnPolicyMu.Lock()
	defer b.vpnPolicyMu.Unlock()
	view, err := b.readVPNPolicies(ctx)
	if err != nil {
		return view, err
	}
	b.reconcileVPNDNS(ctx, &view, "")
	return view, nil
}

func (b *Backend) readVPNPolicies(ctx context.Context) (VPNPolicyView, error) {
	return b.readVPNServers(ctx, false)
}

func (b *Backend) readVPNServers(ctx context.Context, includeDisabled bool) (VPNPolicyView, error) {
	view := VPNPolicyView{
		Global:        b.vpnGlobalScope,
		Servers:       make([]VPNServerPolicy, 0, len(builtinVPNServers)),
		dnsPools:      make(map[string]vpnDNSPool),
		dnsReadErrors: make(map[string]error),
	}
	interfaces, err := b.readVPNInterfaces(ctx)
	if err != nil {
		return view, err
	}
	for _, spec := range builtinVPNServers {
		var native vpnNativeConfig
		if !includeDisabled && vpnDNSAdapterFor(spec.id) != nil {
			config, err := b.readPooledVPN(ctx, spec.name, spec.path)
			if err != nil {
				view.dnsReadErrors[spec.id] = err
				view.Servers = append(view.Servers, VPNServerPolicy{ID: spec.id, Name: spec.name})
				continue
			}
			if config == nil {
				continue
			}
			native = vpnNativeConfig{Enabled: true, Interface: config.Interface}
			view.dnsPools[spec.id] = config.vpnDNSPool
		} else if err := b.readOptionalVPN(ctx, spec.path, &native); err != nil {
			return view, err
		}
		if !native.Enabled && (!includeDisabled || native.Interface == "") {
			continue
		}
		if spec.id == "wireguard" {
			target, err := b.wireguardVPNTarget(ctx)
			if err != nil {
				return view, err
			}
			native.Interface = target
		}
		view.Servers = append(view.Servers, VPNServerPolicy{ID: spec.id, Name: spec.name, Interface: native.Interface})
	}
	for id, iface := range interfaces {
		if !strings.HasPrefix(id, "OpenVPN") || !vpnTargetID.MatchString(id) || !strings.EqualFold(iface.Type, "OpenVPN") {
			continue
		}
		var setup struct {
			Config string `json:"config"`
		}
		if err := b.readOptionalVPN(ctx, "interface/"+id+"/openvpn/config", &setup); err != nil {
			return view, err
		}
		if !hasOpenVPNServerConfig(setup.Config) {
			continue
		}
		name := "OpenVPN"
		if iface.Label != "" {
			name += " · " + iface.Label
		}
		view.Servers = append(view.Servers, VPNServerPolicy{ID: "openvpn-" + id, Name: name, Interface: id})
	}
	sort.SliceStable(view.Servers, func(i, j int) bool {
		return view.Servers[i].Name < view.Servers[j].Name
	})
	return view, b.populateVPNPolicyModes(ctx, interfaces, view.Servers)
}

func (b *Backend) readVPNInterfaces(ctx context.Context) (map[string]vpnInterface, error) {
	var interfaces map[string]vpnInterface
	if err := b.get(ctx, "show/interface", &interfaces); err != nil {
		return nil, err
	}
	if len(interfaces) == 0 {
		return nil, errors.New("KeeneticOS не вернул сетевые интерфейсы")
	}
	return interfaces, nil
}

func (b *Backend) populateVPNPolicyModes(ctx context.Context, interfaces map[string]vpnInterface, servers []VPNServerPolicy) error {
	if len(servers) == 0 {
		return nil
	}
	native, err := b.readVPNPolicyBindings(ctx)
	if err != nil {
		return err
	}
	var policies map[string]json.RawMessage
	if err := b.get(ctx, "ip/policy", &policies); err != nil {
		return err
	}
	_, hasHorizon := policies[horizonRoutePolicyID]
	var hotspot struct {
		Hosts []hotspotHost `json:"host"`
	}
	if err := b.get(ctx, "show/ip/hotspot", &hotspot); err != nil {
		return err
	}
	for i := range servers {
		row := &servers[i]
		if strings.TrimSpace(row.Interface) == "" {
			row.Mode = VPNPolicyOther
			row.Reason = "KeeneticOS не вернул интерфейс этого сервера."
			continue
		}
		row.Mode = vpnMode(native[row.Interface])
		iface, ok := interfaces[row.Interface]
		switch {
		case !ok || !matchingVPNInterface(*row, iface):
			row.Reason = "Интерфейс сервера недоступен для назначения."
		case iface.Type == "Bridge" && !dedicatedVPNBridge(row.Interface, iface, hotspot.Hosts):
			row.Reason = "Выберите в Keenetic отдельный сегмент для входящих VPN."
		case row.Mode == VPNPolicyOther:
			row.Reason = "На интерфейсе назначена другая политика Keenetic."
		default:
			row.scopeEligible = true
			row.dnsEligible = vpnDNSAdapterFor(row.ID) != nil && (row.Mode == VPNPolicyDirect || hasHorizon)
			row.Writable = hasHorizon && !b.vpnGlobalScope
			if b.vpnGlobalScope {
				row.Reason = "Для сервера действуют общие маршруты Horizon."
			} else if !row.Writable {
				row.Reason = "Сначала настройте политику Horizon на странице устройств."
			}
		}
	}
	return nil
}

func matchingVPNInterface(row VPNServerPolicy, iface vpnInterface) bool {
	if !vpnTargetID.MatchString(row.Interface) {
		return false
	}
	switch {
	case row.ID == "wireguard":
		return strings.HasPrefix(row.Interface, "Wireguard") && iface.Type == "Wireguard"
	case strings.HasPrefix(row.ID, "openvpn-"):
		return strings.HasPrefix(row.Interface, "OpenVPN") && iface.Type == "OpenVPN"
	default:
		return strings.HasPrefix(row.Interface, "Bridge") && iface.Type == "Bridge"
	}
}

func vpnMode(policy string) VPNPolicyMode {
	switch policy {
	case horizonRoutePolicyID:
		return VPNPolicyHorizon
	case "":
		return VPNPolicyDirect
	default:
		return VPNPolicyOther
	}
}

func dedicatedVPNBridge(id string, iface vpnInterface, hosts []hotspotHost) bool {
	if id == "Bridge0" || iface.Security != "private" || len(iface.Bridge) == 0 {
		return false
	}
	// A bridge with any member port can serve regular LAN clients while all
	// those clients are offline. Do not rely on the current client list alone.
	if !emptyVPNBridge(iface.Bridge) {
		return false
	}
	return !slices.ContainsFunc(hosts, func(host hotspotHost) bool {
		return host.Interface.ID == id
	})
}

func emptyVPNBridge(raw json.RawMessage) bool {
	var members map[string]json.RawMessage
	if json.Unmarshal(raw, &members) != nil || members == nil {
		return false
	}
	for key, value := range members {
		if (key == "interface" || key == "port") && (string(value) == "[]" || string(value) == "{}" || string(value) == "null") {
			continue
		}
		return false
	}
	return true
}

func hasOpenVPNServerConfig(config string) bool {
	for _, line := range strings.Split(config, "\n") {
		fields := strings.Fields(strings.TrimSpace(line))
		if len(fields) == 0 {
			continue
		}
		switch fields[0] {
		case "server", "server-bridge", "tls-server":
			return true
		case "mode":
			if len(fields) >= 2 && fields[1] == "server" {
				return true
			}
		}
	}
	return false
}

func (b *Backend) readOptionalVPN(ctx context.Context, path string, target any) error {
	err := b.get(ctx, path, target)
	var status *rciStatusError
	if errors.As(err, &status) && status.code == 404 {
		return nil
	}
	return err
}

func (b *Backend) wireguardVPNTarget(ctx context.Context) (string, error) {
	var status struct {
		ID   string `json:"id"`
		Type string `json:"type"`
	}
	if err := b.readOptionalVPN(ctx, "show/wireguard-server", &status); err != nil {
		return "", err
	}
	if status.Type != "Wireguard" || !strings.HasPrefix(status.ID, "Wireguard") || !vpnTargetID.MatchString(status.ID) {
		return "", nil
	}
	return status.ID, nil
}

type nativeVPNPolicyBinding struct {
	Interface string `json:"interface"`
	Policy    string `json:"policy"`
}

func (b *Backend) readAllVPNPolicyBindings(ctx context.Context) ([]nativeVPNPolicyBinding, error) {
	var native []nativeVPNPolicyBinding
	if err := b.get(ctx, "ip/hotspot/policy", &native); err != nil {
		return nil, err
	}
	return native, nil
}

func (b *Backend) readVPNPolicyBindings(ctx context.Context) (map[string]string, error) {
	native, err := b.readAllVPNPolicyBindings(ctx)
	if err != nil {
		return nil, err
	}
	bindings := make(map[string]string, len(native))
	for _, entry := range native {
		if !vpnTargetID.MatchString(entry.Interface) {
			continue
		}
		if previous, ok := bindings[entry.Interface]; ok && previous != entry.Policy {
			return nil, errors.New("KeeneticOS вернул неоднозначные назначения политики VPN")
		}
		bindings[entry.Interface] = entry.Policy
	}
	return bindings, nil
}

func (b *Backend) SetVPNPolicy(ctx context.Context, update VPNPolicyUpdate) (VPNPolicyView, error) {
	b.vpnPolicyMu.Lock()
	defer b.vpnPolicyMu.Unlock()
	if b.vpnGlobalScope {
		return VPNPolicyView{Global: true}, ErrVPNPolicyConflict
	}
	before, err := b.readVPNPolicies(ctx)
	if err != nil {
		return before, err
	}
	row, ok := vpnPolicyServer(before, update.ID)
	if !ok || row.Interface != update.Interface || row.Mode != update.BaseMode {
		return before, ErrVPNPolicyConflict
	}
	if update.DNSMode != "" || update.BaseDNSMode != "" {
		if !row.dnsEligible || update.Mode != row.Mode {
			return before, ErrVPNPolicyConflict
		}
		changeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		defer cancel()
		return b.setVPNDNS(changeCtx, before, update)
	}
	if !row.Writable {
		return before, ErrVPNPolicyConflict
	}
	if row.Mode == update.Mode {
		b.reconcileVPNDNS(ctx, &before, "")
		return before, nil
	}
	if !vpnTargetID.MatchString(row.Interface) || (update.Mode != VPNPolicyHorizon && update.Mode != VPNPolicyDirect) {
		return before, ErrVPNPolicyConflict
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 25*time.Second)
	defer cancel()
	apply := func(mode VPNPolicyMode) error {
		command := "no ip hotspot policy " + row.Interface
		if mode == VPNPolicyHorizon {
			command = "ip hotspot policy " + row.Interface + " " + horizonRoutePolicyID
		}
		return b.post(ctx, map[string]string{"parse": command})
	}
	if err := apply(update.Mode); err != nil {
		return before, fmt.Errorf("KeeneticOS не применил политику сервера: %w", err)
	}
	after, err := b.readVPNPolicies(ctx)
	if err != nil {
		return after, err
	}
	current, ok := vpnPolicyServer(after, row.ID)
	if !ok || current.Interface != row.Interface || current.Mode != update.Mode {
		return after, ErrVPNPolicyConflict
	}
	if err := b.post(ctx, map[string]string{"parse": "system configuration save"}); err != nil {
		bindings, readErr := b.readVPNPolicyBindings(ctx)
		if readErr != nil || vpnMode(bindings[row.Interface]) != update.Mode {
			return after, errors.Join(fmt.Errorf("KeeneticOS не сохранил конфигурацию: %w", err), readErr)
		}
		return after, errors.Join(fmt.Errorf("KeeneticOS не сохранил конфигурацию: %w", err), apply(row.Mode))
	}
	b.reconcileVPNDNS(ctx, &after, "")
	return after, nil
}

func vpnPolicyServer(view VPNPolicyView, id string) (VPNServerPolicy, bool) {
	i := slices.IndexFunc(view.Servers, func(row VPNServerPolicy) bool { return row.ID == id })
	if i < 0 {
		return VPNServerPolicy{}, false
	}
	return view.Servers[i], true
}
