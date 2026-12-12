// Package keenetic drives KeeneticOS's built-in DNS routing through RCI, the
// firmware's local JSON API (http://127.0.0.1:79/rci/). From the router
// itself RCI needs no password — verified on KeeneticOS 5.01, 25.09 — so the
// agent never stores the admin credentials.
//
// Writes use the same structure reads return, "no": true deletes, and every
// action answers with status entries (code + message); an "error" status
// fails the op. IPv6: the firmware fills _NDM_OGDN_6_@<group> but routes
// nothing through it, so v6 to nuxk groups is refused (REJECT) to make
// clients fall back to IPv4, which is routed.
package keenetic

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os/exec"
	"sort"
	"strings"
	"sync"
	"time"

	"nuxk.dev/horizon/core/internal/plane"
	"nuxk.dev/horizon/core/internal/state"
)

// Runner runs a command on the router (ip6tables/ipset). Tests fake it.
type Runner func(ctx context.Context, name string, args ...string) (string, error)

func execRunner(ctx context.Context, name string, args ...string) (string, error) {
	start := time.Now()
	out, err := exec.CommandContext(ctx, name, args...).CombinedOutput()
	if err != nil {
		slog.Debug("plane: command", "cmd", name+" "+strings.Join(args, " "), "took", time.Since(start).Round(time.Millisecond),
			"err", err, "out", short(string(out), 300))
	} else {
		slog.Debug("plane: command", "cmd", name+" "+strings.Join(args, " "), "took", time.Since(start).Round(time.Millisecond))
	}
	return string(out), err
}

// short flattens s to one line of at most n bytes, for the debug log.
func short(s string, n int) string {
	s = strings.Join(strings.Fields(s), " ")
	if len(s) > n {
		s = s[:n] + "…"
	}
	return s
}

// Backend is the Keenetic plane backend.
type Backend struct {
	URL  string // RCI base, default http://127.0.0.1:79
	HTTP *http.Client
	Run  Runner
	// Addrs lists this box's addresses (net.InterfaceAddrs; tests replace it)
	Addrs func() ([]net.Addr, error)

	vpnPolicyMu                sync.Mutex
	vpnGlobalScope             bool
	routeMu                    sync.Mutex
	horizonRoutePolicy         bool
	horizonGlobalRoutes        bool
	horizonRoutePending        bool
	routePermitStore           horizonRoutePermitStore
	routePermits               map[string]bool
	routePermitManualWireguard string

	dnsBindingMu        sync.Mutex
	dnsBindingRequired  bool
	dnsBindingLAN       bool
	dnsBindingHome      string
	dnsProfileEndpoint  string
	dnsProfileClients   []string
	dnsProfileActive    bool
	dnsProfileSelected  bool
	dnsBindingEndpoints map[string]bool
	dnsScopedSelection  map[dnsRegistration]bool
	dnsFirewallStore    *state.Store
	dnsFirewallHook     string
	dnsFirewallLock     string
	tunnelPPE           tunnelPPEConfig
}

func New(url string) *Backend {
	if url == "" {
		url = "http://127.0.0.1:79"
	}
	return &Backend{URL: strings.TrimRight(url, "/"), HTTP: &http.Client{Timeout: 15 * time.Second}, Run: execRunner}
}

func (b *Backend) Name() string { return "keenetic" }

const forbiddenRCI = "HTTP 403 — проверьте адрес RCI и права доступа агента. На Ultra KN-1810 с KeeneticOS 5.1.9 проверьте обновление до 5.1.10"

type rciStatusError struct {
	path string
	code int
}

func (e *rciStatusError) Error() string { return fmt.Sprintf("RCI %s: HTTP %d", e.path, e.code) }

// --- RCI transport ------------------------------------------------------------

func (b *Backend) get(ctx context.Context, path string, v any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, b.URL+"/rci/"+path, nil)
	if err != nil {
		return err
	}
	start := time.Now()
	resp, err := b.HTTP.Do(req)
	if err != nil {
		slog.Debug("rci", "method", "GET", "path", path, "took", time.Since(start).Round(time.Millisecond), "err", err)
		return fmt.Errorf("RCI %s: %w", path, err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	// the answer itself stays out of the log: it is the router's config
	slog.Debug("rci", "method", "GET", "path", path, "code", resp.StatusCode, "bytes", len(body), "took", time.Since(start).Round(time.Millisecond))
	if resp.StatusCode != http.StatusOK {
		if resp.StatusCode == http.StatusForbidden {
			return fmt.Errorf("RCI %s: %s", path, forbiddenRCI)
		}
		return &rciStatusError{path: path, code: resp.StatusCode}
	}
	if len(bytes.TrimSpace(body)) == 0 {
		return nil
	}
	return json.Unmarshal(body, v)
}

// post sends one change and fails if any status in the answer is an error.
func (b *Backend) post(ctx context.Context, body any) error {
	raw, err := json.Marshal(body)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, b.URL+"/rci/", bytes.NewReader(raw))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	start := time.Now()
	resp, err := b.HTTP.Do(req)
	if err != nil {
		slog.Debug("rci", "method", "POST", "body", short(string(raw), 300), "took", time.Since(start).Round(time.Millisecond), "err", err)
		return fmt.Errorf("RCI POST: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusForbidden {
		slog.Debug("rci", "method", "POST", "code", resp.StatusCode, "took", time.Since(start).Round(time.Millisecond))
		return errors.New("RCI POST: " + forbiddenRCI)
	}
	ans, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	// nuxk posts only its own objects (nuxk-* groups, routes, its OpkgTun)
	slog.Debug("rci", "method", "POST", "body", short(string(raw), 300), "code", resp.StatusCode,
		"took", time.Since(start).Round(time.Millisecond), "answer", short(string(ans), 300))
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("RCI POST: HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(ans)))
	}
	var tree any
	if err := json.Unmarshal(ans, &tree); err != nil {
		return fmt.Errorf("RCI POST: bad answer: %w", err)
	}
	if msgs := statusErrors(tree); len(msgs) > 0 {
		return errors.New("RCI: " + strings.Join(msgs, "; "))
	}
	return nil
}

// statusErrors walks an RCI answer and collects messages of error statuses.
func statusErrors(v any) []string {
	var out []string
	switch t := v.(type) {
	case map[string]any:
		if st, _ := t["status"].(string); st == "error" {
			msg, _ := t["message"].(string)
			code, _ := t["code"].(string)
			out = append(out, strings.TrimSpace(msg+" ("+code+")"))
		}
		for _, c := range t {
			out = append(out, statusErrors(c)...)
		}
	case []any:
		for _, c := range t {
			out = append(out, statusErrors(c)...)
		}
	}
	return out
}

// --- observe ------------------------------------------------------------------

type rciGroup struct {
	Description string `json:"description"`
	Include     []struct {
		Address string `json:"address"`
	} `json:"include"`
}

type rciDNSProxy struct {
	Route []plane.Route `json:"route"`
}

// Version returns the KeeneticOS release (e.g. "5.01.C.6.0-1").
func (b *Backend) Version(ctx context.Context) (string, error) {
	var v struct {
		Release string `json:"release"`
	}
	if err := b.get(ctx, "show/version", &v); err != nil {
		return "", err
	}
	return v.Release, nil
}

// Supported: built-in DNS routing exists from KeeneticOS 4; 4.x and 5.x are
// the versions it's known on. Anything else is refused rather than guessed at.
func Supported(release string) bool {
	return strings.HasPrefix(release, "4.") || strings.HasPrefix(release, "5.")
}

func (b *Backend) Observe(ctx context.Context) (plane.Observed, error) {
	obs := plane.Observed{Groups: map[string][]string{}, Descr: map[string]string{}}
	rel, err := b.Version(ctx)
	if err != nil {
		return obs, err
	}
	if !Supported(rel) {
		return obs, fmt.Errorf("KeeneticOS %q: the plane only knows 4.x/5.x — refusing to change it", rel)
	}
	groups := map[string]rciGroup{}
	if err := b.get(ctx, "object-group/fqdn", &groups); err != nil {
		return obs, err
	}
	for name, g := range groups {
		var doms []string
		for _, i := range g.Include {
			doms = append(doms, strings.ToLower(i.Address))
		}
		sort.Strings(doms)
		obs.Groups[name] = doms
		obs.Descr[name] = g.Description
	}
	obs.Routes, obs.WarpPolicy, err = b.observeRoutes(ctx)
	if err != nil {
		return obs, err
	}
	if obs.WarpPolicy != "" && groups == nil {
		return obs, errors.New("KeeneticOS не вернул список доменных групп")
	}
	var ifs map[string]json.RawMessage
	if err := b.get(ctx, "show/interface", &ifs); err == nil && len(ifs) > 0 {
		obs.Interfaces = map[string]bool{}
		for name := range ifs {
			obs.Interfaces[name] = true
		}
	}
	return obs, nil
}

// --- apply --------------------------------------------------------------------

func addrs(doms []string, no bool) []map[string]any {
	out := make([]map[string]any, 0, len(doms))
	for _, d := range doms {
		e := map[string]any{"address": d}
		if no {
			e["no"] = true
		}
		out = append(out, e)
	}
	return out
}

func fqdn(group string, body map[string]any) map[string]any {
	return map[string]any{"object-group": map[string]any{"fqdn": map[string]any{group: body}}}
}

// route: "auto" makes the firmware skip the route while the interface is
// down (traffic goes direct); without it traffic stays on the dead tunnel.
func route(group, iface string, no, block bool) map[string]any {
	r := map[string]any{"group": group, "interface": iface}
	if no {
		r["no"] = true
	} else if !block {
		r["auto"] = true
	}
	return map[string]any{"dns-proxy": map[string]any{"route": r}}
}

// Apply performs one op. Only nuxk-* objects are accepted — a last line of
// defence under plane.Plan, which never emits anything else.
func (b *Backend) Apply(ctx context.Context, op plane.Op) error {
	if op.Group != "" && !plane.Owned(op.Group) {
		return fmt.Errorf("refusing to touch %q: not a nuxk object", op.Group)
	}
	switch op.Kind {
	case plane.OpCreateGroup:
		if err := b.post(ctx, fqdn(op.Group, map[string]any{"include": addrs(op.Domains, false)})); err != nil {
			return err
		}
		// cosmetic, and not verified on every firmware: never fails the op
		_ = b.post(ctx, fqdn(op.Group, map[string]any{"description": dnsGroupDescription(op.Group)}))
		return nil
	case plane.OpAddDomains:
		return b.post(ctx, fqdn(op.Group, map[string]any{"include": addrs(op.Domains, false)}))
	case plane.OpDelDomains:
		return b.post(ctx, fqdn(op.Group, map[string]any{"include": addrs(op.Domains, true)}))
	case plane.OpAddRoute:
		return b.applyRoute(ctx, plane.Route{Group: op.Group, Interface: op.Interface, Auto: !op.Block}, false)
	case plane.OpDelRoute:
		return b.applyRoute(ctx, plane.Route{Group: op.Group, Interface: op.Interface}, true)
	case plane.OpDeleteGroup:
		return b.post(ctx, fqdn(op.Group, map[string]any{"no": true}))
	case plane.OpEnsureV6Deny:
		b.routeMu.Lock()
		defer b.routeMu.Unlock()
		if b.horizonRoutePolicy {
			// The legacy rules act globally. The scoped policy only supports IPv4.
			return b.ensureV6Deny(ctx, nil)
		}
		return b.ensureV6Deny(ctx, op.Groups)
	}
	return fmt.Errorf("unknown op %q", op.Kind)
}

// V6Chain is nuxk's own ip6tables chain, jumped to from FORWARD.
const V6Chain = "NUXK_V6_DENY"

func v6Set(group string) string { return "_NDM_OGDN_6_@" + group }

// v6Rules is the wanted content of V6Chain for these groups: TCP gets a reset
// (instant fallback), everything else an ICMPv6 refusal.
func v6Rules(groups []string) []string {
	var out []string
	for _, g := range groups {
		s := v6Set(g)
		out = append(out,
			"-A "+V6Chain+" -p tcp -m set --match-set "+s+" dst -j REJECT --reject-with tcp-reset",
			"-A "+V6Chain+" -m set --match-set "+s+" dst -j REJECT --reject-with icmp6-adm-prohibited",
		)
	}
	return out
}

// ensureV6Deny makes V6Chain hold exactly the rules for the given groups and
// be jumped to from FORWARD. Sets the firmware hasn't created yet are skipped
// (next pass picks them up). Idempotent: rewrites only on a difference.
// Keenetic rebuilds its firewall and drops foreign rules — the next reconcile
// pass puts them back.
func (b *Backend) ensureV6Deny(ctx context.Context, groups []string) error {
	sets, _ := b.Run(ctx, "ipset", "list", "-n")
	var ready []string
	for _, g := range groups {
		if strings.Contains("\n"+sets+"\n", "\n"+v6Set(g)+"\n") {
			ready = append(ready, g)
		}
	}
	want := v6Rules(ready)

	cur, err := b.Run(ctx, "ip6tables", "-w", "-S", V6Chain)
	if err != nil {
		if len(want) == 0 {
			return nil // nothing to deny and nothing of ours to clean up
		}
		if _, err := b.Run(ctx, "ip6tables", "-w", "-N", V6Chain); err != nil {
			return fmt.Errorf("ip6tables -N %s: %w", V6Chain, err)
		}
		cur = ""
	}
	var have []string
	for _, l := range strings.Split(cur, "\n") {
		if strings.HasPrefix(l, "-A "+V6Chain+" ") {
			have = append(have, strings.TrimSpace(l))
		}
	}
	if strings.Join(have, "\n") != strings.Join(want, "\n") {
		if _, err := b.Run(ctx, "ip6tables", "-w", "-F", V6Chain); err != nil {
			return fmt.Errorf("ip6tables -F %s: %w", V6Chain, err)
		}
		for _, r := range want {
			if _, err := b.Run(ctx, "ip6tables", append([]string{"-w"}, strings.Fields(r)...)...); err != nil {
				return fmt.Errorf("ip6tables %s: %w", r, err)
			}
		}
	}
	if _, err := b.Run(ctx, "ip6tables", "-w", "-C", "FORWARD", "-j", V6Chain); err != nil {
		if _, err := b.Run(ctx, "ip6tables", "-w", "-I", "FORWARD", "1", "-j", V6Chain); err != nil {
			return fmt.Errorf("ip6tables -I FORWARD: %w", err)
		}
	}
	return nil
}

// --- DNS ----------------------------------------------------------------------

// NameServer adds (on) or takes back one server of the firmware's DNS proxy
// through RCI's command parser — only nuxk's own forwarder, on an address of
// this very router (KeeneticOS refuses loopback ones: the LAN address, in
// practice), never anyone else's. The agent never saves it, but the firmware
// saves the whole running config whenever a setting is changed in its web
// interface — so after a reboot it may be there before the agent runs (the
// dns service takes it back if nuxk doesn't answer).
func (b *Backend) NameServer(ctx context.Context, addr string, on bool) error {
	return b.nameServer(ctx, addr, "", on)
}

// ScopedNameServer attaches the WARP forwarder for one name. In host selection
// mode the protected resolver owns DNS; retain the registration for the routing
// lifecycle without exposing that upstream to ordinary System DNS clients.
func (b *Backend) ScopedNameServer(ctx context.Context, addr, domain string, on bool) error {
	if normalized := plane.Normalize([]string{domain}); len(normalized) != 1 || normalized[0] != domain {
		return errors.New("DNS WARP: недопустимое доменное имя")
	}
	return b.nameServer(ctx, addr, domain, on)
}

// ScopedNameServers returns registrations for an exact local address and port.
// In host selection mode these are routing lifecycle registrations, deliberately
// absent from the firmware's System resolver.
func (b *Backend) ScopedNameServers(ctx context.Context, addr string) ([]string, error) {
	b.dnsBindingMu.Lock()
	defer b.dnsBindingMu.Unlock()
	if b.dnsProfileSelected {
		var names []string
		for record := range b.dnsScopedSelection {
			if record.endpoint == addr {
				names = append(names, record.domain)
			}
		}
		sort.Strings(names)
		return names, nil
	}
	servers, err := b.dnsServers(ctx)
	if err != nil {
		return nil, err
	}
	var names []string
	for _, server := range servers {
		domain := strings.ToLower(strings.TrimSuffix(server.Domain, "."))
		if domain == "" || server.endpoint() != addr {
			continue
		}
		if b.dnsBindingLAN && !isDNSHome(server.Interface, b.dnsBindingHome) ||
			!b.dnsBindingLAN && b.dnsBindingHome != "" && server.Interface != "" {
			continue
		}
		names = append(names, domain)
	}
	return names, nil
}

func (b *Backend) nameServer(ctx context.Context, addr, domain string, on bool) error {
	b.dnsBindingMu.Lock()
	defer b.dnsBindingMu.Unlock()
	return b.nameServerLocked(ctx, addr, domain, on)
}

func (b *Backend) nameServerLocked(ctx context.Context, addr, domain string, on bool) error {
	if on {
		if err := b.checkDNSRegistrationBindingLocked(); err != nil {
			return err
		}
	}
	endpoint, err := b.dnsEndpoint(addr)
	if err != nil {
		return err
	}
	if domain != "" && b.dnsProfileSelected {
		if !b.dnsBindingEndpoints[endpoint] {
			return errors.New("DNS Horizon: доменная запись использует неизвестный адрес DNS")
		}
		if b.dnsScopedSelection == nil {
			b.dnsScopedSelection = make(map[dnsRegistration]bool)
		}
		record := dnsRegistration{endpoint: endpoint, domain: domain, lan: true}
		if on {
			b.dnsScopedSelection[record] = true
		} else {
			delete(b.dnsScopedSelection, record)
		}
		return nil
	}
	if domain == "" && b.dnsBindingLAN && b.dnsProfileEndpoint != "" {
		if endpoint != b.dnsProfileEndpoint {
			return errors.New("DNS Horizon: адрес защищённого DNS отличается от настроек обхода")
		}
		return b.configureProtectedDNS(ctx, endpoint, b.dnsProfileClients, on)
	}
	if on && domain == "" && b.dnsBindingLAN && b.dnsBindingRequired {
		return errors.New("DNS Horizon: клиенты обхода DNS ещё не настроены")
	}
	record := dnsRegistration{endpoint: endpoint, domain: domain, lan: b.dnsBindingLAN}
	return b.changeDNSRegistration(ctx, record, on, b.dnsBindingHome != "")
}

// DNSHook adds nuxk's DNS forwarder to the DNS proxy (dns.Hook). Attach first
// takes back an old entry — after the agent's restart it's still there — so
// adding is never refused as a duplicate.
type DNSHook struct{ B *Backend }

func (h DNSHook) Attach(ctx context.Context, addr string) error {
	h.B.dnsBindingMu.Lock()
	defer h.B.dnsBindingMu.Unlock()
	if err := h.B.checkDNSRegistrationBindingLocked(); err != nil {
		return err
	}
	if h.B.dnsBindingLAN && (h.B.dnsProfileEndpoint != "" || h.B.dnsBindingRequired) {
		return h.B.nameServerLocked(ctx, addr, "", true)
	}
	_ = h.B.nameServerLocked(ctx, addr, "", false)
	return h.B.nameServerLocked(ctx, addr, "", true)
}

// Detach takes nuxk's server back. One that isn't there is as good as taken:
// the firmware refuses with "no such server" (the boot log of 10.10.2026),
// and the agent, believing itself attached after a reboot, asks exactly that.
// Any other refusal is an error: the router may still be asking nuxk.
func (h DNSHook) Detach(ctx context.Context, addr string) error {
	err := h.B.NameServer(ctx, addr, false)
	if err != nil && noSuchServer(err) {
		return nil
	}
	return err
}

func noSuchServer(err error) bool {
	m := strings.ToLower(err.Error())
	return strings.Contains(m, "no such server") || strings.Contains(m, "no such name server")
}

// local: ip is loopback or one of this box's own addresses.
func (b *Backend) local(ip net.IP) bool {
	if ip.IsLoopback() {
		return true
	}
	addrs := b.Addrs
	if addrs == nil {
		addrs = net.InterfaceAddrs
	}
	as, err := addrs()
	if err != nil {
		return false
	}
	for _, a := range as {
		if n, ok := a.(*net.IPNet); ok && n.IP.Equal(ip) {
			return true
		}
	}
	return false
}

type Interface struct {
	Name  string `json:"name"`
	Label string `json:"label"`
	Type  string `json:"type"`
}

func (b *Backend) Interfaces(ctx context.Context) ([]Interface, error) {
	var entries map[string]struct {
		InterfaceName string `json:"interface-name"`
		Description   string `json:"description"`
		Type          string `json:"type"`
	}
	if err := b.get(ctx, "show/interface", &entries); err != nil {
		return nil, err
	}
	out := make([]Interface, 0, len(entries))
	for _, entry := range entries {
		if entry.InterfaceName != "" {
			out = append(out, Interface{Name: entry.InterfaceName, Label: entry.Description, Type: entry.Type})
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}

// CheckPost checks permission to call RCI over POST without writing settings.
// Individual commands can still fail and must be checked at apply time.
func (b *Backend) CheckPost(ctx context.Context) error {
	return b.post(ctx, map[string]any{"parse": "show version"})
}
