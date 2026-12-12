package keenetic

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"slices"
	"strings"
	"time"

	"nuxk.dev/horizon/core/internal/plane"
)

// CleanupHorizon uninstalls router-side state while the agent is stopped. A
// failed step leaves the installed files available so cleanup can be retried.
func (b *Backend) CleanupHorizon(ctx context.Context, endpoints []string, clearPolicy func(context.Context) error, readStartup func(context.Context) (string, error)) error {
	if _, err := b.dnsEndpoints(endpoints); err != nil {
		return err
	}
	policy, err := b.uninstallPolicy(ctx)
	if err != nil {
		return err
	}
	groups := map[string]rciGroup{}
	if err := b.readUninstallState(ctx, "object-group/fqdn", &groups); err != nil {
		return err
	}
	wireGuard, err := b.uninstallWireGuard(ctx, groups, policy != "")
	if err != nil {
		return err
	}
	scoped := policy == "Horizon"
	if scoped {
		routes, err := b.readUninstallRoutes(ctx, true)
		if err != nil {
			return err
		}
		if err := verifyUninstallPolicyRoutes(routes, groups); err != nil {
			return err
		}
		if err := b.removeHorizonRoutes(ctx, true, groups); err != nil {
			return err
		}
	}
	if err := b.removeHorizonRoutes(ctx, false, groups); err != nil {
		return err
	}
	for _, name := range []string{"nuxk-warp", "nuxk-vless"} {
		if horizonUninstallGroup(name, groups) {
			if err := b.post(ctx, fqdn(name, map[string]any{"no": true})); err != nil {
				return err
			}
		}
	}
	actual := map[string]rciGroup{}
	if err := b.readUninstallState(ctx, "object-group/fqdn", &actual); err != nil {
		return err
	}
	for _, name := range []string{"nuxk-warp", "nuxk-vless"} {
		if _, exists := actual[name]; exists && horizonUninstallGroup(name, groups) {
			return fmt.Errorf("Keenetic не удалил доменный список %q", name)
		}
	}
	if err := b.removeHorizonDNS(ctx, endpoints); err != nil {
		return err
	}
	if scoped {
		routes, err := b.readUninstallRoutes(ctx, true)
		if err != nil {
			return err
		}
		if len(routes) != 0 {
			return errors.New("политика Horizon изменилась во время удаления")
		}
	}
	if clearPolicy != nil {
		if err := clearPolicy(ctx); err != nil {
			return err
		}
	}
	if policy != "" {
		if current, err := b.uninstallPolicy(ctx); err != nil {
			return err
		} else if current != "" {
			return errors.New("Keenetic не удалил политику Horizon. Проверьте конфигурацию NFQWS2")
		}
	}
	if len(wireGuard) != 0 {
		wireGuard, err = b.uninstallWireGuard(ctx, groups, false)
		if err != nil {
			return err
		}
	}
	for _, name := range wireGuard {
		if err := b.post(ctx, map[string]any{"parse": "no interface " + name}); err != nil {
			return err
		}
	}
	if len(wireGuard) != 0 {
		remaining, err := b.uninstallWireGuard(ctx, groups, false)
		if err != nil {
			return err
		}
		if len(remaining) != 0 {
			return errors.New("Keenetic не удалил управляемый интерфейс WireGuard")
		}
	}
	if err := b.post(ctx, map[string]any{"parse": "system configuration save"}); err != nil {
		return err
	}
	return verifyUninstalledStartup(ctx, endpoints, groups, policy != "", wireGuard, readStartup)
}

// Configuration save queues a write. Do not remove the agent and its recovery
// files until the startup configuration reflects the same removal.
func verifyUninstalledStartup(ctx context.Context, endpoints []string, groups map[string]rciGroup, policy bool, wireGuard []string, read func(context.Context) (string, error)) error {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	ticker := time.NewTicker(250 * time.Millisecond)
	defer ticker.Stop()
	for {
		if text, err := read(ctx); err == nil && cleanStartup(text, endpoints, groups, policy, wireGuard) {
			return nil
		}
		select {
		case <-ctx.Done():
			return errors.New("Keenetic не подтвердил сохранение конфигурации после удаления Horizon")
		case <-ticker.C:
		}
	}
}

func cleanStartup(text string, endpoints []string, groups map[string]rciGroup, policy bool, wireGuard []string) bool {
	hasInterface := false
	for line := range strings.SplitSeq(text, "\n") {
		fields := strings.Fields(line)
		switch {
		case len(fields) == 2 && fields[0] == "interface":
			hasInterface = true
			if slices.ContainsFunc(wireGuard, func(name string) bool { return strings.EqualFold(name, fields[1]) }) {
				return false
			}
		case slices.Equal(fields, []string{"ip", "policy", horizonRoutePolicyID}) && policy:
			return false
		case len(fields) == 3 && fields[0] == "object-group" && fields[1] == "fqdn" && horizonUninstallGroup(fields[2], groups):
			return false
		case len(fields) >= 3 && fields[0] == "ip" && fields[1] == "name-server" && slices.Contains(endpoints, fields[2]):
			return false
		case len(fields) == 5 && fields[0] == "filter" && fields[1] == "profile" && fields[3] == "description" &&
			(fields[2] == dnsHomeProfile || fields[2] == dnsBypassProfile) && fields[4] == dnsProfileOwner:
			return false
		}
	}
	return hasInterface
}

func (b *Backend) uninstallWireGuard(ctx context.Context, groups map[string]rciGroup, ownedPolicy bool) ([]string, error) {
	type native struct {
		Type        string `json:"type"`
		Description string `json:"description"`
	}
	ifaces := map[string]native{}
	if err := b.readUninstallState(ctx, "show/interface", &ifaces); err != nil {
		return nil, err
	}
	var managed []string
	for name, iface := range ifaces {
		canonical, ok := routePermitInterface(name)
		if !ok || !strings.EqualFold(iface.Type, "Wireguard") || iface.Description != "Horizon-WARP-Managed" {
			continue
		}
		managed = append(managed, canonical)
	}
	if len(managed) == 0 {
		return nil, nil
	}
	usesManaged := func(iface string) bool {
		return slices.ContainsFunc(managed, func(name string) bool {
			return strings.EqualFold(name, iface)
		})
	}
	foreign := errors.New("управляемый WireGuard используется сторонним маршрутом или политикой Keenetic")
	routes, err := b.readUninstallRoutes(ctx, false)
	if err != nil {
		return nil, err
	}
	for _, r := range routes {
		if usesManaged(r.Interface) && !horizonUninstallGroup(r.Group, groups) {
			return nil, foreign
		}
	}
	var policies map[string]struct {
		Permit []struct {
			Interface string `json:"interface"`
		} `json:"permit"`
		DNS rciDNSProxy `json:"dns-proxy"`
	}
	if err := b.readUninstallState(ctx, "ip/policy", &policies); err != nil {
		return nil, err
	}
	for id, policy := range policies {
		own := ownedPolicy && id == horizonRoutePolicyID
		if !own {
			for _, permit := range policy.Permit {
				if usesManaged(permit.Interface) {
					return nil, foreign
				}
			}
		}
		for _, route := range policy.DNS.Route {
			if usesManaged(route.Interface) && (!own || !horizonUninstallGroup(route.Group, groups)) {
				return nil, foreign
			}
		}
	}
	for _, path := range []string{"ip/route", "ipv6/route"} {
		var routes []struct {
			Interface string `json:"interface"`
		}
		if err := b.readUninstallState(ctx, path, &routes); err != nil {
			return nil, err
		}
		for _, route := range routes {
			if usesManaged(route.Interface) {
				return nil, foreign
			}
		}
	}
	return managed, nil
}

func (b *Backend) uninstallPolicy(ctx context.Context) (string, error) {
	var policies map[string]struct {
		Description string `json:"description"`
	}
	if err := b.readUninstallState(ctx, "ip/policy", &policies); err != nil {
		return "", err
	}
	name := policies[horizonRoutePolicyID].Description
	switch name {
	case "Horizon", "nuxk-nfqws2-scope":
		return name, nil
	default:
		return "", nil
	}
}

// Unlike runtime RCI lookups, an empty reply cannot prove a destructive change.
func (b *Backend) readUninstallState(ctx context.Context, path string, out any) error {
	var raw json.RawMessage
	if err := b.get(ctx, path, &raw); err != nil {
		return err
	}
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 || bytes.Equal(raw, []byte("null")) {
		return fmt.Errorf("Keenetic не вернул состояние %q", path)
	}
	var response any
	if err := json.Unmarshal(raw, &response); err != nil {
		return err
	}
	if msgs := statusErrors(response); len(msgs) != 0 {
		return fmt.Errorf("RCI %s: %s", path, strings.Join(msgs, "; "))
	}
	return json.Unmarshal(raw, out)
}

func (b *Backend) readUninstallRoutes(ctx context.Context, scoped bool) ([]plane.Route, error) {
	if scoped {
		var routes []plane.Route
		err := b.readUninstallState(ctx, "ip/policy/"+horizonRoutePolicyID+"/dns-proxy/route", &routes)
		return routes, err
	}
	var reply rciDNSProxy
	err := b.readUninstallState(ctx, "dns-proxy", &reply)
	return reply.Route, err
}

func horizonUninstallGroup(name string, groups map[string]rciGroup) bool {
	group, exists := groups[name]
	if !exists {
		return false
	}
	switch name {
	case "nuxk-warp":
		return slices.Contains([]string{"Horizon WARP / USQUE", "Horizon WARP", "nuxk Horizon — managed, do not edit"}, group.Description)
	case "nuxk-vless":
		return group.Description == "Horizon VLESS" || group.Description == "nuxk Horizon — managed, do not edit"
	default:
		return false
	}
}

func verifyUninstallPolicyRoutes(routes []plane.Route, groups map[string]rciGroup) error {
	for _, r := range routes {
		if !horizonUninstallGroup(r.Group, groups) {
			return fmt.Errorf("политика Horizon содержит сторонний маршрут %q. Снимите его перед удалением", r.Group)
		}
	}
	return nil
}

func (b *Backend) removeHorizonRoutes(ctx context.Context, scoped bool, groups map[string]rciGroup) error {
	routes, err := b.readUninstallRoutes(ctx, scoped)
	if err != nil {
		return err
	}
	for _, r := range routes {
		if horizonUninstallGroup(r.Group, groups) {
			if r.Interface == "" {
				return fmt.Errorf("не удалось определить интерфейс маршрута Horizon %q", r.Group)
			}
			if err := b.postRoute(ctx, scoped, r, true); err != nil {
				return err
			}
		}
	}
	actual, err := b.readUninstallRoutes(ctx, scoped)
	if err != nil {
		return err
	}
	for _, r := range actual {
		if horizonUninstallGroup(r.Group, groups) {
			return fmt.Errorf("Keenetic не удалил маршрут Horizon %q", r.Group)
		}
	}
	return nil
}

func (b *Backend) removeHorizonDNS(ctx context.Context, addresses []string) error {
	endpoints, err := b.dnsEndpoints(addresses)
	if err != nil {
		return err
	}
	home, err := b.dnsHomeID(ctx)
	if err != nil {
		return err
	}
	var response struct {
		Filter dnsFilter `json:"filter"`
	}
	if err := b.readUninstallState(ctx, "dns-proxy", &response); err != nil {
		return err
	}
	commands, disable, err := horizonDNSRemoval(response.Filter, home)
	if err != nil {
		return err
	}
	before, err := b.readUninstallDNSRecords(ctx, endpoints, home)
	if err != nil {
		return err
	}
	if err := b.replaceDNSRecords(ctx, before, nil); err != nil {
		return err
	}
	verified := false
	for _, command := range commands {
		if !verified && strings.HasPrefix(command, "dns-proxy no filter profile ") {
			response.Filter = dnsFilter{}
			if err := b.readUninstallState(ctx, "dns-proxy", &response); err != nil {
				return err
			}
			remaining, _, err := horizonDNSRemoval(response.Filter, home)
			if err != nil {
				return err
			}
			if disable && response.Filter.Engine != "" || slices.ContainsFunc(remaining, func(cmd string) bool {
				return strings.HasPrefix(cmd, "dns-proxy no filter assign ")
			}) {
				return errors.New("Keenetic не подтвердил снятие DNS-фильтра или назначений Horizon")
			}
			verified = true
		}
		if err := b.post(ctx, map[string]any{"parse": command}); err != nil {
			return err
		}
	}
	response.Filter = dnsFilter{}
	if err := b.readUninstallState(ctx, "dns-proxy", &response); err != nil {
		return err
	}
	remaining, _, err := horizonDNSRemoval(response.Filter, home)
	if err == nil && (len(remaining) != 0 || disable && response.Filter.Engine != "") {
		err = errors.New("Keenetic не удалил настройки DNS Horizon")
	}
	if err != nil {
		return err
	}
	records, err := b.readUninstallDNSRecords(ctx, endpoints, home)
	if err == nil && len(records) != 0 {
		err = errors.New("Keenetic не удалил регистрации DNS Horizon")
	}
	if err != nil {
		return err
	}
	if err := b.syncDNSPort53(ctx, dnsNativeState{}, false); err != nil {
		return err
	}
	return b.removeDNSPort53Hook()
}

func (b *Backend) readUninstallDNSRecords(ctx context.Context, endpoints map[string]bool, home string) (map[dnsRegistration]bool, error) {
	var servers []dnsServer
	if err := b.readUninstallState(ctx, "ip/name-server", &servers); err != nil {
		return nil, err
	}
	return horizonDNSRecordSet(servers, endpoints, home, true)
}

func horizonDNSRemoval(filter dnsFilter, home string) ([]string, bool, error) {
	owned := make(map[string]bool)
	for _, name := range []string{dnsHomeProfile, dnsBypassProfile} {
		raw := filter.Profile[name]
		if len(raw) == 0 {
			continue
		}
		var profile struct {
			Description string `json:"description"`
		}
		if err := json.Unmarshal(raw, &profile); err != nil {
			return nil, false, err
		}
		if profile.Description == dnsProfileOwner {
			owned[name] = true
		}
	}
	if len(owned) == 0 {
		return nil, false, nil
	}
	foreign := len(owned) != len(filter.Profile) || len(filter.Assign.Host.Presets)+len(filter.Assign.Interface.Presets) != 0
	var commands []string
	for _, entry := range filter.Assign.Host.Profiles {
		if !owned[entry.Profile] {
			foreign = true
			continue
		}
		mac, err := net.ParseMAC(entry.Host)
		if err != nil || len(mac) != 6 {
			return nil, false, errors.New("не удалось прочитать назначение DNS устройства Horizon")
		}
		commands = append(commands, "dns-proxy no filter assign host profile "+mac.String())
	}
	for _, entry := range filter.Assign.Interface.Profiles {
		if !owned[entry.Profile] {
			foreign = true
			continue
		}
		if !isDNSHome(entry.Interface, home) {
			return nil, false, errors.New("профиль DNS Horizon назначен стороннему сегменту Keenetic")
		}
		commands = append(commands, "dns-proxy no filter assign interface profile Home")
	}
	for _, name := range []string{dnsHomeProfile, dnsBypassProfile} {
		if owned[name] {
			commands = append(commands, "dns-proxy no filter profile "+name)
		}
	}
	disable := filter.Engine == "public" && !foreign
	if disable {
		commands = append([]string{"dns-proxy no filter engine"}, commands...)
	}
	return commands, disable, nil
}
