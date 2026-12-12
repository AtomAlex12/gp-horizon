package keenetic

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net"
	"slices"
	"strconv"
	"strings"
	"time"

	"nuxk.dev/horizon/core/internal/plane"
)

const dnsHome = "Home"

const (
	dnsHomeProfile   = "HorizonDNSHome"
	dnsBypassProfile = "HorizonDNSBypass"
	dnsProfileOwner  = "nuxk-horizon-scope"
)

// RequireHorizonDNSBinding prevents DNS services from registering globally
// while a saved or requested bypass policy is awaiting its LAN binding.
func (b *Backend) RequireHorizonDNSBinding(required bool) {
	b.dnsBindingMu.Lock()
	defer b.dnsBindingMu.Unlock()
	b.dnsBindingRequired = required
}

// HasProtectedClients distinguishes assigned clients from the legacy global
// resolver setting, whose recovery still lets the router use its own DNS.
func (b *Backend) HasProtectedClients() bool {
	b.dnsBindingMu.Lock()
	defer b.dnsBindingMu.Unlock()
	return b.dnsBindingLAN && b.dnsProfileActive && (!b.dnsProfileSelected || len(b.dnsProfileClients) != 0)
}

func (b *Backend) CheckEntwareWarpPolicy() error {
	b.dnsBindingMu.Lock()
	defer b.dnsBindingMu.Unlock()
	if b.dnsProfileSelected {
		return errors.New("WARP через Entware AmneziaWG пока не поддерживает DNS по устройствам в политике Horizon")
	}
	return nil
}

func (b *Backend) checkDNSRegistrationBindingLocked() error {
	if b.dnsBindingRequired && !b.dnsBindingLAN {
		return errors.New("DNS Horizon: привязка к Home ещё не подтверждена, регистрация DNS заблокирована")
	}
	return nil
}

type dnsServer struct {
	Address   string `json:"address"`
	Port      int    `json:"port"`
	Domain    string `json:"domain"`
	Interface string `json:"interface"`
}

func (s dnsServer) endpoint() string {
	port := s.Port
	if port == 0 {
		port = 53
	}
	return net.JoinHostPort(s.Address, strconv.Itoa(port))
}

func (b *Backend) dnsServers(ctx context.Context) ([]dnsServer, error) {
	var response struct {
		Servers []dnsServer `json:"server"`
	}
	err := b.get(ctx, "show/ip/name-server", &response)
	return response.Servers, err
}

// Runtime status omits registrations that the DNS proxy chooses to ignore,
// for example a default resolver bound to Home on KeeneticOS 5.02.
func (b *Backend) configuredDNSServers(ctx context.Context) ([]dnsServer, error) {
	var servers []dnsServer
	err := b.get(ctx, "ip/name-server", &servers)
	return servers, err
}

func (b *Backend) dnsHomeID(ctx context.Context) (string, error) {
	var interfaces map[string]struct {
		Name string `json:"interface-name"`
	}
	if err := b.get(ctx, "show/interface", &interfaces); err != nil {
		return "", err
	}
	var home string
	for id, iface := range interfaces {
		if !strings.EqualFold(iface.Name, dnsHome) && !strings.EqualFold(id, dnsHome) {
			continue
		}
		if home != "" {
			return "", errors.New("DNS Horizon: неоднозначный интерфейс Home")
		}
		home = id
	}
	if home == "" {
		return "", errors.New("DNS Horizon: интерфейс Home отсутствует")
	}
	return home, nil
}

func isDNSHome(iface, id string) bool {
	return iface != "" && (strings.EqualFold(iface, dnsHome) || strings.EqualFold(iface, id))
}

type dnsRegistration struct {
	endpoint string
	domain   string
	lan      bool
}

func (r dnsRegistration) command(on, exactDefault bool) string {
	cmd := "ip name-server " + r.endpoint
	switch {
	case r.domain != "":
		cmd += " " + r.domain
	case r.lan || exactDefault:
		cmd += ` ""`
	}
	if r.lan {
		cmd += " on " + dnsHome
	}
	if !on {
		cmd = "no " + cmd
	}
	return cmd
}

func (b *Backend) dnsEndpoint(addr string) (string, error) {
	host, port, err := net.SplitHostPort(addr)
	ip := net.ParseIP(host)
	n, portErr := strconv.Atoi(port)
	if err != nil || ip == nil || ip.To4() == nil || portErr != nil || n <= 0 || n > 65535 || !b.local(ip) {
		return "", fmt.Errorf("refusing name-server %q: only nuxk's own, on this router's address", addr)
	}
	return net.JoinHostPort(ip.String(), strconv.Itoa(n)), nil
}

func (b *Backend) changeDNSRegistration(ctx context.Context, r dnsRegistration, on, exactDefault bool) error {
	err := b.post(ctx, map[string]any{"parse": r.command(on, exactDefault)})
	if !on && (r.domain != "" || exactDefault || r.lan) && err != nil && noSuchServer(err) {
		return nil
	}
	return err
}

// SetHorizonDNSBinding moves existing registrations for the supplied local
// Horizon listeners and selects the binding for future registrations. Home
// leaves the separate WAN-only Keenetic policy on its usual DNS upstreams.
func (b *Backend) SetHorizonDNSBinding(ctx context.Context, bindLAN bool, addresses ...string) error {
	b.dnsBindingMu.Lock()
	defer b.dnsBindingMu.Unlock()

	endpoints, err := b.dnsEndpoints(addresses)
	if err != nil {
		return err
	}
	home, err := b.dnsHomeID(ctx)
	if err != nil {
		return err
	}
	oldHome := b.dnsBindingHome
	b.dnsBindingHome = home
	committed := false
	defer func() {
		if !committed {
			b.dnsBindingHome = oldHome
		}
	}()
	before, err := b.horizonDNSRecords(ctx, endpoints, home, true)
	if err != nil {
		return err
	}
	want := make(map[dnsRegistration]bool, len(before))
	for entry := range before {
		entry.lan = bindLAN
		want[entry] = true
	}
	var native dnsNativeState
	if !bindLAN {
		native, err = b.readDNSNativeState(ctx, false)
		if err != nil {
			return err
		}
		if native.public && native.home.exists || b.dnsProfileSelected && b.dnsProfileActive {
			upstream := b.dnsProfileEndpoint
			if native.home.exists && len(native.home.upstreams) == 1 {
				upstream = native.home.upstreams[0]
			}
			if !endpoints[upstream] {
				return errors.New("DNS Horizon: невозможно восстановить общую запись защищённого DNS")
			}
			want[dnsRegistration{endpoint: upstream}] = true
		}
		for entry := range b.dnsScopedSelection {
			entry.lan = false
			want[entry] = true
		}
	}
	if err := b.replaceDNSRecords(ctx, before, want); err != nil {
		return b.rollbackDNSBinding(ctx, err, endpoints, home, before, want)
	}
	observed, err := b.horizonDNSRecords(ctx, endpoints, home, true)
	if err == nil && !maps.Equal(observed, want) {
		err = errors.New("DNS Horizon: KeeneticOS не подтвердил привязку DNS")
	}
	if err != nil {
		return b.rollbackDNSBinding(ctx, err, endpoints, home, before, want)
	}
	if !bindLAN {
		if err := b.applyDNSNativeState(ctx, native, dnsNativeState{}); err != nil {
			err = b.rollbackDNSBinding(ctx, err, endpoints, home, before, want)
			return b.rollbackDNSNativeState(ctx, err, native)
		}
	}
	b.dnsBindingLAN = bindLAN
	b.dnsBindingEndpoints = endpoints
	if !bindLAN {
		b.dnsProfileEndpoint = ""
		b.dnsProfileClients = nil
		b.dnsProfileActive = false
		b.dnsProfileSelected = false
		b.dnsScopedSelection = nil
	}
	committed = true
	return nil
}

// VerifyHorizonDNSBinding checks System and the managed DNS profile assignments.
// The legacy exclusion mode also checks the effective bypass resolver.
func (b *Backend) VerifyHorizonDNSBinding(ctx context.Context, addresses ...string) error {
	b.dnsBindingMu.Lock()
	defer b.dnsBindingMu.Unlock()

	if !b.dnsBindingLAN {
		return errors.New("DNS Horizon: привязка к Home не применена")
	}
	endpoints, err := b.dnsEndpoints(addresses)
	if err != nil {
		return err
	}
	expected, err := b.horizonDNSRecords(ctx, endpoints, b.dnsBindingHome, true)
	if err != nil {
		return err
	}
	proxies, err := b.dnsProxyConfigs(ctx)
	if err != nil {
		return err
	}
	needsBypassProxy := !b.dnsProfileSelected && (b.dnsProfileEndpoint == "" || len(b.dnsProfileClients) != 0)
	if proxies["System"] == "" {
		return errors.New("DNS Horizon: KeeneticOS не показал DNS-прокси System")
	}
	if needsBypassProxy && proxies["PolicyNuxk"] == "" {
		return errors.New("DNS Horizon: KeeneticOS не показал DNS-прокси PolicyNuxk")
	}
	system, bypass := dnsProxyUpstreams(proxies["System"]), dnsProxyUpstreams(proxies["PolicyNuxk"])
	if b.dnsProfileSelected {
		if len(expected) != 0 {
			return errors.New("DNS Horizon: общие записи DNS остались вне профилей выбранных устройств")
		}
		var ordinary bool
		for entry := range system {
			if endpoints[entry.endpoint] {
				return errors.New("DNS Horizon: System использует DNS выбранных устройств")
			}
			ordinary = ordinary || entry.domain == ""
		}
		if !ordinary {
			return errors.New("DNS Horizon: у System нет обычного DNS-сервера")
		}
		return b.verifyProtectedDNSProfiles(ctx, expected)
	}
	if b.dnsProfileEndpoint != "" {
		if err := b.verifyProtectedDNSProfiles(ctx, expected); err != nil {
			return err
		}
	}
	var hasDefaultDNS bool
	for entry := range bypass {
		if endpoints[entry.endpoint] {
			return fmt.Errorf("DNS Horizon: DNS-прокси PolicyNuxk использует %s", entry.endpoint)
		}
		hasDefaultDNS = hasDefaultDNS || entry.domain == ""
	}
	if needsBypassProxy && !hasDefaultDNS {
		return errors.New("DNS Horizon: у PolicyNuxk нет обычного DNS-сервера")
	}
	for entry := range expected {
		if !entry.lan {
			return fmt.Errorf("DNS Horizon: %s не привязан к Home", entry.endpoint)
		}
		entry.lan = false
		if !system[entry] {
			return fmt.Errorf("DNS Horizon: DNS-прокси System не использует %s для %q", entry.endpoint, entry.domain)
		}
	}
	return nil
}

func (b *Backend) dnsProxyConfigs(ctx context.Context) (map[string]string, error) {
	var response struct {
		Proxies []struct {
			Name   string `json:"proxy-name"`
			Config string `json:"proxy-config"`
		} `json:"proxy-status"`
	}
	if err := b.get(ctx, "show/dns-proxy", &response); err != nil {
		return nil, err
	}
	proxies := make(map[string]string, len(response.Proxies))
	for _, proxy := range response.Proxies {
		proxies[proxy.Name] = proxy.Config
	}
	return proxies, nil
}

func dnsProxyUpstreams(config string) map[dnsRegistration]bool {
	records := make(map[dnsRegistration]bool)
	for line := range strings.SplitSeq(config, "\n") {
		fields := strings.Fields(line)
		if len(fields) < 4 || fields[0] != "dns_server" || fields[1] != "=" {
			continue
		}
		endpoint := fields[2]
		if ip := net.ParseIP(endpoint); ip != nil {
			endpoint = net.JoinHostPort(ip.String(), "53")
		}
		domain := strings.ToLower(strings.TrimSuffix(fields[3], "."))
		records[dnsRegistration{endpoint: endpoint, domain: domain}] = true
	}
	return records
}

type dnsFilterHost struct {
	Host    string `json:"host"`
	Profile string `json:"profile"`
}

type dnsFilterInterface struct {
	Interface string `json:"interface"`
	Profile   string `json:"profile"`
}

type dnsFilter struct {
	Engine  string                     `json:"engine"`
	Profile map[string]json.RawMessage `json:"profile"`
	Assign  struct {
		Host struct {
			Profiles []dnsFilterHost   `json:"profile"`
			Presets  []json.RawMessage `json:"preset"`
		} `json:"host"`
		Interface struct {
			Profiles []dnsFilterInterface `json:"profile"`
			Presets  []json.RawMessage    `json:"preset"`
		} `json:"interface"`
	} `json:"assign"`
}

type dnsNativeProfile struct {
	exists    bool
	intercept bool
	upstreams []string
}

type dnsNativeState struct {
	public         bool
	home           dnsNativeProfile
	bypass         dnsNativeProfile
	segment        bool
	hosts          []string
	protectedHosts []string
}

func (s dnsNativeState) ownsProfiles() bool {
	return s.home.exists || s.bypass.exists
}

func (s dnsNativeState) equals(other dnsNativeState) bool {
	return s.public == other.public && s.segment == other.segment &&
		s.home.exists == other.home.exists && s.home.intercept == other.home.intercept && slices.Equal(s.home.upstreams, other.home.upstreams) &&
		s.bypass.exists == other.bypass.exists && s.bypass.intercept == other.bypass.intercept && slices.Equal(s.bypass.upstreams, other.bypass.upstreams) &&
		slices.Equal(s.hosts, other.hosts) && slices.Equal(s.protectedHosts, other.protectedHosts)
}

// SetHorizonDNSClients records the bypass clients before allowing protected DNS
// to attach. If already attached, update the active profiles immediately.
func (b *Backend) SetHorizonDNSClients(ctx context.Context, excluded []string, protectedAddr string) error {
	return b.setHorizonDNSClients(ctx, excluded, protectedAddr, false)
}

// SetHorizonDNSSelection protects only the selected hosts. An explicit empty
// list uses ordinary System DNS for everyone. Nil is not a selection. The
// protected DNS service's Attach/Detach still controls whether DNS is enabled.
func (b *Backend) SetHorizonDNSSelection(ctx context.Context, selected []string, protectedAddr string) error {
	if selected == nil {
		return errors.New("DNS Horizon: укажите список выбранных устройств")
	}
	return b.setHorizonDNSClients(ctx, selected, protectedAddr, true)
}

// ProtectedHorizonDNSHosts reads the explicit host assignments already using
// the local Horizon resolver, including before this process sets up its binding.
func (b *Backend) ProtectedHorizonDNSHosts(ctx context.Context, protectedAddr string) ([]string, error) {
	b.dnsBindingMu.Lock()
	defer b.dnsBindingMu.Unlock()
	endpoint, err := b.dnsEndpoint(protectedAddr)
	if err != nil {
		return nil, err
	}
	native, err := b.readDNSNativeState(ctx, false)
	if err != nil {
		return nil, err
	}
	if !native.public || !slices.Equal(native.home.upstreams, []string{endpoint}) {
		return nil, nil
	}
	return native.protectedHosts, nil
}

func (b *Backend) setHorizonDNSClients(ctx context.Context, ids []string, protectedAddr string, selected bool) error {
	b.dnsBindingMu.Lock()
	defer b.dnsBindingMu.Unlock()

	if !b.dnsBindingLAN {
		if len(ids) == 0 && !selected {
			return nil
		}
		return errors.New("DNS Horizon: привязка к Home не применена")
	}
	protected, err := b.dnsEndpoint(protectedAddr)
	if err != nil {
		return err
	}
	hosts := make(map[string]bool, len(ids))
	for _, id := range ids {
		mac, parseErr := net.ParseMAC(id)
		if parseErr != nil || len(mac) != 6 || mac[0]&1 != 0 || mac.String() == "00:00:00:00:00:00" {
			return errors.New("DNS Horizon: недопустимый MAC-адрес клиента")
		}
		hosts[mac.String()] = true
	}
	clients := slices.Sorted(maps.Keys(hosts))
	before, err := b.readDNSNativeState(ctx, false)
	if err != nil {
		return err
	}
	endpoints := b.dnsBindingEndpoints
	if len(endpoints) == 0 {
		endpoints = map[string]bool{protected: true}
	}
	records, err := b.horizonDNSRecords(ctx, endpoints, b.dnsBindingHome, true)
	if err != nil {
		return err
	}
	active := b.dnsProfileActive || before.public && before.ownsProfiles()
	for entry := range records {
		active = active || entry.endpoint == protected && entry.domain == ""
	}
	oldSelected, oldActive := b.dnsProfileSelected, b.dnsProfileActive
	b.dnsProfileSelected = selected
	committed := false
	defer func() {
		if !committed {
			b.dnsProfileSelected, b.dnsProfileActive = oldSelected, oldActive
		}
	}()
	if active || before.ownsProfiles() {
		if err := b.configureProtectedDNS(ctx, protected, clients, active); err != nil {
			return err
		}
	}
	if selected || oldSelected {
		rollback := func(cause error, attempted map[dnsRegistration]bool) error {
			cause = b.rollbackDNSBinding(ctx, cause, endpoints, b.dnsBindingHome, records, attempted)
			return b.rollbackDNSNativeState(ctx, cause, before)
		}
		current, err := b.horizonDNSRecords(ctx, endpoints, b.dnsBindingHome, true)
		if err != nil {
			return rollback(err, records)
		}
		want := maps.Clone(current)
		scoped := maps.Clone(b.dnsScopedSelection)
		if scoped == nil {
			scoped = make(map[dnsRegistration]bool)
		}
		if selected {
			for entry := range current {
				delete(want, entry)
				if entry.domain != "" {
					scoped[entry] = true
				}
			}
		} else {
			for entry := range scoped {
				entry.lan = true
				want[entry] = true
			}
		}
		err = b.replaceDNSRecords(ctx, current, want)
		if err == nil {
			var observed map[dnsRegistration]bool
			observed, err = b.horizonDNSRecords(ctx, endpoints, b.dnsBindingHome, true)
			if err == nil && !maps.Equal(observed, want) {
				err = errors.New("DNS Horizon: KeeneticOS не подтвердил изоляцию DNS выбранных устройств")
			}
		}
		if err != nil {
			return rollback(err, want)
		}
		b.dnsScopedSelection = scoped
		if !selected {
			b.dnsScopedSelection = nil
		}
	}
	b.dnsProfileEndpoint, b.dnsProfileClients = protected, clients
	committed = true
	return nil
}

func (b *Backend) readDNSNativeState(ctx context.Context, requireExclusive bool) (dnsNativeState, error) {
	var response struct {
		Filter dnsFilter `json:"filter"`
	}
	if err := b.get(ctx, "dns-proxy", &response); err != nil {
		return dnsNativeState{}, err
	}
	filter := response.Filter
	home, homeForeign, err := parseDNSNativeProfile(filter.Profile[dnsHomeProfile])
	if err != nil {
		return dnsNativeState{}, err
	}
	bypass, bypassForeign, err := parseDNSNativeProfile(filter.Profile[dnsBypassProfile])
	if err != nil {
		return dnsNativeState{}, err
	}
	state := dnsNativeState{home: home, bypass: bypass, public: filter.Engine == "public"}
	if !state.ownsProfiles() && !requireExclusive {
		return dnsNativeState{}, nil
	}
	if homeForeign || bypassForeign || filter.Engine != "" && (!state.public || !state.ownsProfiles()) {
		return dnsNativeState{}, errors.New("DNS Horizon: уже настроен сторонний DNS-фильтр или профиль")
	}
	if len(filter.Assign.Host.Presets)+len(filter.Assign.Interface.Presets) != 0 {
		return dnsNativeState{}, errors.New("DNS Horizon: обнаружены сторонние назначения DNS-фильтра")
	}
	seen := map[string]bool{}
	for _, entry := range filter.Assign.Host.Profiles {
		mac, err := net.ParseMAC(entry.Host)
		if err != nil || len(mac) != 6 || seen[mac.String()] {
			return dnsNativeState{}, errors.New("DNS Horizon: обнаружено стороннее назначение DNS-профиля клиента")
		}
		switch {
		case entry.Profile == dnsBypassProfile && state.bypass.exists:
			state.hosts = append(state.hosts, mac.String())
		case entry.Profile == dnsHomeProfile && state.home.exists:
			state.protectedHosts = append(state.protectedHosts, mac.String())
		default:
			return dnsNativeState{}, errors.New("DNS Horizon: обнаружено стороннее назначение DNS-профиля клиента")
		}
		seen[mac.String()] = true
	}
	homeID := b.dnsBindingHome
	if homeID == "" && len(filter.Assign.Interface.Profiles) != 0 {
		homeID, err = b.dnsHomeID(ctx)
		if err != nil {
			return dnsNativeState{}, err
		}
	}
	for _, entry := range filter.Assign.Interface.Profiles {
		if !isDNSHome(entry.Interface, homeID) || entry.Profile != dnsHomeProfile || !state.home.exists || state.segment {
			return dnsNativeState{}, errors.New("DNS Horizon: обнаружено стороннее назначение DNS-профиля сегмента")
		}
		state.segment = true
	}
	slices.Sort(state.hosts)
	slices.Sort(state.protectedHosts)
	return state, nil
}

func parseDNSNativeProfile(raw json.RawMessage) (dnsNativeProfile, bool, error) {
	if len(raw) == 0 {
		return dnsNativeProfile{}, false, nil
	}
	var owner struct {
		Description string `json:"description"`
	}
	if err := json.Unmarshal(raw, &owner); err != nil {
		return dnsNativeProfile{}, false, err
	}
	if owner.Description != dnsProfileOwner {
		return dnsNativeProfile{}, true, nil
	}
	var profile struct {
		Description string `json:"description"`
		DNS53       struct {
			Upstream []struct {
				Address string `json:"address"`
				Port    int    `json:"port"`
			} `json:"upstream"`
		} `json:"dns53"`
		Intercept struct {
			Enable bool `json:"enable"`
		} `json:"intercept"`
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&profile); err != nil {
		return dnsNativeProfile{}, false, fmt.Errorf("DNS Horizon: управляемый профиль изменён вне Horizon: %w", err)
	}
	upstreams := make([]string, 0, len(profile.DNS53.Upstream))
	for _, upstream := range profile.DNS53.Upstream {
		ip := net.ParseIP(upstream.Address)
		if ip == nil || ip.To4() == nil || upstream.Port < 0 || upstream.Port > 65535 {
			return dnsNativeProfile{}, false, errors.New("DNS Horizon: недопустимый сервер управляемого профиля")
		}
		upstreams = append(upstreams, (dnsServer{Address: ip.String(), Port: upstream.Port}).endpoint())
	}
	slices.Sort(upstreams)
	return dnsNativeProfile{exists: true, intercept: profile.Intercept.Enable, upstreams: upstreams}, false, nil
}

func (b *Backend) ordinaryDNSUpstreams(ctx context.Context, protected string) ([]string, error) {
	proxies, err := b.dnsProxyConfigs(ctx)
	if err != nil {
		return nil, err
	}
	config := proxies["PolicyNuxk"]
	if config == "" {
		config = proxies["System"]
	}
	ordinary := map[string]bool{}
	for entry := range dnsProxyUpstreams(config) {
		if entry.domain != "" || entry.endpoint == protected {
			continue
		}
		host, port, err := net.SplitHostPort(entry.endpoint)
		ip := net.ParseIP(host)
		if err != nil || ip == nil || ip.To4() == nil || port != "53" || b.local(ip) {
			return nil, errors.New("DNS Horizon: штатный DNS использует серверы, которые нельзя перенести в профиль обхода")
		}
		ordinary[entry.endpoint] = true
	}
	if len(ordinary) == 0 {
		return nil, errors.New("DNS Horizon: KeeneticOS не показал обычные DNS-серверы подключения")
	}
	if len(ordinary) > 6 {
		return nil, errors.New("DNS Horizon: больше шести DNS-серверов в обычном профиле не поддерживаются KeeneticOS")
	}
	return slices.Sorted(maps.Keys(ordinary)), nil
}

func (b *Backend) protectedDNSState(ctx context.Context, protected string, clients []string) (dnsNativeState, error) {
	if b.dnsProfileSelected {
		if len(clients) == 0 {
			return dnsNativeState{}, nil
		}
		return dnsNativeState{
			public: true, protectedHosts: clients,
			home: dnsNativeProfile{exists: true, upstreams: []string{protected}},
		}, nil
	}
	state := dnsNativeState{
		public: true, segment: true, hosts: clients,
		home: dnsNativeProfile{exists: true, upstreams: []string{protected}},
	}
	if len(clients) != 0 {
		ordinary, err := b.ordinaryDNSUpstreams(ctx, protected)
		if err != nil {
			return dnsNativeState{}, err
		}
		state.bypass = dnsNativeProfile{exists: true, upstreams: ordinary}
	}
	return state, nil
}

func (b *Backend) configureProtectedDNS(ctx context.Context, protected string, clients []string, active bool) error {
	before, err := b.readDNSNativeState(ctx, active)
	if err != nil {
		return err
	}
	var desired dnsNativeState
	if active {
		desired, err = b.protectedDNSState(ctx, protected, clients)
		if err != nil {
			return err
		}
	}
	if err := b.applyDNSNativeState(ctx, before, desired); err != nil {
		return b.rollbackDNSNativeState(ctx, err, before)
	}
	records, err := b.horizonDNSRecords(ctx, map[string]bool{protected: true}, b.dnsBindingHome, true)
	if err != nil {
		return b.rollbackDNSNativeState(ctx, err, before)
	}
	want := maps.Clone(records)
	for entry := range records {
		if entry.domain == "" {
			delete(want, entry)
		}
	}
	if !maps.Equal(records, want) {
		if err = b.replaceDNSRecords(ctx, records, want); err == nil {
			var observed map[dnsRegistration]bool
			observed, err = b.horizonDNSRecords(ctx, map[string]bool{protected: true}, b.dnsBindingHome, true)
			if err == nil && !maps.Equal(observed, want) {
				err = errors.New("DNS Horizon: KeeneticOS не удалил общую запись DNS")
			}
		}
		if err != nil {
			err = b.rollbackDNSBinding(ctx, err, map[string]bool{protected: true}, b.dnsBindingHome, records, want)
			return b.rollbackDNSNativeState(ctx, err, before)
		}
	}
	b.dnsProfileActive = active
	return nil
}

func (b *Backend) verifyProtectedDNSProfiles(ctx context.Context, registered map[dnsRegistration]bool) error {
	for entry := range registered {
		if entry.endpoint == b.dnsProfileEndpoint && entry.domain == "" {
			return errors.New("DNS Horizon: общая запись защищённого DNS осталась вне профилей")
		}
	}
	state, err := b.readDNSNativeState(ctx, false)
	if err != nil {
		return err
	}
	var want dnsNativeState
	if !b.dnsProfileActive {
		if state.ownsProfiles() {
			return errors.New("DNS Horizon: состояние профилей защищённого DNS изменилось вне Horizon")
		}
	} else {
		want, err = b.protectedDNSState(ctx, b.dnsProfileEndpoint, b.dnsProfileClients)
		if err != nil {
			return err
		}
	}
	if !state.equals(want) {
		return errors.New("DNS Horizon: назначения защищённого DNS и обхода не совпадают с настройками")
	}
	return b.syncDNSPort53(ctx, want, true)
}

func (b *Backend) applyDNSNativeState(ctx context.Context, have, want dnsNativeState) error {
	if want.home.exists && !want.home.intercept {
		// Install capture before disabling the older firmware intercept.
		if err := b.syncDNSPort53(ctx, want, false); err != nil {
			return err
		}
		return b.writeDNSNativeState(ctx, have, want)
	}
	if err := b.writeDNSNativeState(ctx, have, want); err != nil {
		return err
	}
	return b.syncDNSPort53(ctx, dnsNativeState{}, false)
}

func (b *Backend) writeDNSNativeState(ctx context.Context, have, want dnsNativeState) error {
	if have.equals(want) {
		return nil
	}
	var commands []string
	if have.public && !want.public {
		commands = append(commands, "dns-proxy no filter engine")
	}
	commands = appendDNSProfileChanges(commands, dnsHomeProfile, have.home, want.home)
	commands = appendDNSProfileChanges(commands, dnsBypassProfile, have.bypass, want.bypass)
	for _, host := range want.hosts {
		if !slices.Contains(have.hosts, host) {
			commands = append(commands, "dns-proxy filter assign host profile "+host+" "+dnsBypassProfile)
		}
	}
	for _, host := range want.protectedHosts {
		if !slices.Contains(have.protectedHosts, host) {
			commands = append(commands, "dns-proxy filter assign host profile "+host+" "+dnsHomeProfile)
		}
	}
	if want.segment && !have.segment {
		commands = append(commands, "dns-proxy filter assign interface profile Home "+dnsHomeProfile)
	}
	if have.segment && !want.segment {
		commands = append(commands, "dns-proxy no filter assign interface profile Home")
	}
	for _, host := range have.hosts {
		if !slices.Contains(want.hosts, host) && !slices.Contains(want.protectedHosts, host) {
			commands = append(commands, "dns-proxy no filter assign host profile "+host)
		}
	}
	for _, host := range have.protectedHosts {
		if !slices.Contains(want.protectedHosts, host) && !slices.Contains(want.hosts, host) {
			commands = append(commands, "dns-proxy no filter assign host profile "+host)
		}
	}
	if have.home.exists && !want.home.exists {
		commands = append(commands, "dns-proxy no filter profile "+dnsHomeProfile)
	}
	if have.bypass.exists && !want.bypass.exists {
		commands = append(commands, "dns-proxy no filter profile "+dnsBypassProfile)
	}
	if want.public && !have.public {
		commands = append(commands, "dns-proxy filter engine public")
	}
	for _, command := range commands {
		if err := b.post(ctx, map[string]any{"parse": command}); err != nil {
			return err
		}
	}
	observed, err := b.readDNSNativeState(ctx, true)
	if err != nil {
		return err
	}
	if !observed.equals(want) {
		return errors.New("DNS Horizon: KeeneticOS не подтвердил настройки DNS-профилей")
	}
	return nil
}

func appendDNSProfileChanges(commands []string, profile string, have, want dnsNativeProfile) []string {
	if !want.exists {
		return commands
	}
	const prefix = "dns-proxy "
	if !have.exists {
		commands = append(commands, prefix+"filter profile "+profile+" description "+dnsProfileOwner)
	}
	if !have.exists || have.intercept != want.intercept {
		command := prefix + "no filter profile "
		if want.intercept {
			command = prefix + "filter profile "
		}
		commands = append(commands, command+profile+" intercept enable")
	}
	for _, address := range want.upstreams {
		if !slices.Contains(have.upstreams, address) {
			commands = append(commands, prefix+"filter profile "+profile+" dns53 upstream "+address)
		}
	}
	for _, address := range have.upstreams {
		if !slices.Contains(want.upstreams, address) {
			commands = append(commands, prefix+"no filter profile "+profile+" dns53 upstream "+address)
		}
	}
	return commands
}

func (b *Backend) rollbackDNSNativeState(ctx context.Context, cause error, before dnsNativeState) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
	defer cancel()
	current, err := b.readDNSNativeState(ctx, false)
	if err == nil {
		err = b.applyDNSNativeState(ctx, current, before)
	}
	if err != nil {
		return errors.Join(cause, fmt.Errorf("DNS Horizon: сбой отката DNS-профилей: %w", err))
	}
	return cause
}

func (b *Backend) dnsEndpoints(addresses []string) (map[string]bool, error) {
	endpoints := make(map[string]bool, len(addresses))
	for _, addr := range addresses {
		endpoint, err := b.dnsEndpoint(addr)
		if err != nil {
			return nil, err
		}
		endpoints[endpoint] = true
	}
	return endpoints, nil
}

func (b *Backend) horizonDNSRecords(ctx context.Context, endpoints map[string]bool, home string, requireScoped bool) (map[dnsRegistration]bool, error) {
	servers, err := b.configuredDNSServers(ctx)
	if err != nil {
		return nil, err
	}
	return horizonDNSRecordSet(servers, endpoints, home, requireScoped)
}

func horizonDNSRecordSet(servers []dnsServer, endpoints map[string]bool, home string, requireScoped bool) (map[dnsRegistration]bool, error) {
	records := make(map[dnsRegistration]bool)
	for _, server := range servers {
		endpoint := server.endpoint()
		if !endpoints[endpoint] {
			continue
		}
		lan := isDNSHome(server.Interface, home)
		if server.Interface != "" && !lan {
			if requireScoped {
				return nil, fmt.Errorf("DNS Horizon: %s уже привязан к стороннему интерфейсу %s", endpoint, server.Interface)
			}
			continue
		}
		domain := strings.ToLower(strings.TrimSuffix(server.Domain, "."))
		if domain != "" {
			names := plane.Normalize([]string{domain})
			if len(names) != 1 || names[0] != domain {
				return nil, fmt.Errorf("DNS Horizon: недопустимое доменное имя для %s", endpoint)
			}
		}
		records[dnsRegistration{endpoint: endpoint, domain: domain, lan: lan}] = true
	}
	return records, nil
}

func (b *Backend) replaceDNSRecords(ctx context.Context, current, desired map[dnsRegistration]bool) error {
	// Keenetic can reject a duplicate address and domain even across interface
	// bindings. Clear conflicting old registrations before adding replacements.
	for _, on := range []bool{false, true} {
		from, to := current, desired
		if on {
			from, to = desired, current
		}
		var changes []dnsRegistration
		for entry := range from {
			if !to[entry] {
				changes = append(changes, entry)
			}
		}
		slices.SortFunc(changes, func(a, c dnsRegistration) int {
			return strings.Compare(a.command(on, true), c.command(on, true))
		})
		for _, entry := range changes {
			if err := b.changeDNSRegistration(ctx, entry, on, true); err != nil {
				return err
			}
		}
	}
	return nil
}

func (b *Backend) rollbackDNSBinding(ctx context.Context, cause error, endpoints map[string]bool, home string, before, attempted map[dnsRegistration]bool) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
	defer cancel()
	current, err := b.horizonDNSRecords(ctx, endpoints, home, false)
	if err == nil {
		// Management changes outside our attempted transaction belong to the
		// user. Leave newly discovered registrations outside its snapshot.
		for entry := range current {
			if !before[entry] && !attempted[entry] {
				delete(current, entry)
			}
		}
		err = b.replaceDNSRecords(ctx, current, before)
	}
	if err == nil {
		current, err = b.horizonDNSRecords(ctx, endpoints, home, false)
		if err == nil {
			for entry := range current {
				if !before[entry] && !attempted[entry] {
					delete(current, entry)
				}
			}
			if !maps.Equal(current, before) {
				err = errors.New("KeeneticOS не подтвердил восстановление записей")
			}
		}
	}
	if err != nil {
		return errors.Join(cause, fmt.Errorf("DNS Horizon: сбой отката: %w", err))
	}
	return cause
}
