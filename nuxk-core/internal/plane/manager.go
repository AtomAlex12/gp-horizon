package plane

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"
)

// Store persists the desired plane (state/plane.json).
type Store interface {
	LoadJSON(name string, v any) error
	SaveJSON(name string, v any) error
}

type dnsGroupNameMigrator interface {
	MigrateDNSGroupNames(context.Context, Store) error
}

// Config is the plane's part of nuxk.conf.
type Config struct {
	WarpNativeIface       string
	WarpNativeCandidate   string          // preserve a manually bound route during incomplete adoption
	WarpNativeUnavailable bool            // keep native intent, route through USQUE while the native adapter is unavailable
	Ifaces                map[Mode]string // mode → route target (PLANE_IFACE_WARP / _VLESS)
	Apply                 bool            // PLANE_APPLY=1: change the router; otherwise plan only
	V6Deny                bool            // PLANE_V6=deny (default): refuse IPv6 to nuxk groups
	Every                 time.Duration   // reconcile period
	// Desync pushes the DPI hostlist to nfqws2 (nil = no nfqws2 engine). An
	// empty non-nil slice clears the list.
	Desync func(ctx context.Context, domains []string) error
}

// Status is what /api/v1/plane and the Hub show.
type Status struct {
	Backend    string            `json:"backend"`
	Apply      bool              `json:"apply"`
	Ifaces     map[Mode]string   `json:"ifaces"`
	OnDown     OnDown            `json:"on_down"`
	Groups     []Group           `json:"groups"`              // wanted firmware groups
	Desync     []string          `json:"desync"`              // wanted nfqws2 hostlist
	DesyncOK   bool              `json:"desync_ok"`           // nfqws2 has exactly Desync
	DesyncOn   bool              `json:"desync_managed"`      // nuxk owns nfqws2's hostlist (see Desired.ManageDesync)
	Lists      []List            `json:"lists"`               // desired lists as stored
	Pending    []Op              `json:"pending"`             // plan not applied (plan-only mode, or failed)
	Conflicts  []Conflict        `json:"conflicts,omitempty"` // held back: still in a user list
	Foreign    []Foreign         `json:"foreign,omitempty"`   // user groups with routes — importable
	Warnings   []string          `json:"warnings,omitempty"`
	WarpRoute  *WarpRouteStatus  `json:"warp_route,omitempty"`
	VlessRoute *VlessRouteStatus `json:"vless_route,omitempty"`
	LastError  string            `json:"last_error,omitempty"`
	CheckedAt  int64             `json:"checked_at,omitempty"`
	AppliedAt  int64             `json:"applied_at,omitempty"`
}

// Foreign is a user's (non-nuxk) routed group, offered for import.
type Foreign struct {
	Group       string   `json:"group"`
	Description string   `json:"description,omitempty"`
	Interface   string   `json:"interface"`
	Domains     []string `json:"domains"`
}

// Manager keeps the firmware's nuxk-* objects equal to the desired lists.
type Manager struct {
	B     Backend
	Store Store
	Cfg   Config
	AWG   WarpRouting // optional Linux data plane for the same WARP group
	// Clean up the previous Entware data plane even when the current adapter is native.
	CleanupInactiveAWG func(context.Context) error

	kick            chan struct{}
	intervalChanged chan struct{}
	every           time.Duration
	edit            sync.Mutex // serializes edits, reconciliation and transport changes
	pushed          []string   // last desync list nfqws2 accepted; nil = not pushed yet
	mu              sync.Mutex // guards st and ifaces: Status never waits for a slow pass
	st              Status
	ifaces          map[string]bool // the firmware's interfaces, as the last pass saw them; nil = not known
}

// Interface: is name among the firmware's interfaces (OpkgTun0), as the last
// pass saw them; known = false when no pass could tell yet.
func (m *Manager) Interface(name string) (exists, known bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.ifaces == nil {
		return false, false
	}
	return m.ifaces[name], true
}

const stateName = "plane"

const DefaultReconcileEvery = 60 * time.Second

func NewManager(b Backend, st Store, cfg Config) *Manager {
	if cfg.Every <= 0 {
		cfg.Every = DefaultReconcileEvery
	}
	m := &Manager{B: b, Store: st, Cfg: cfg, every: cfg.Every,
		kick: make(chan struct{}, 1), intervalChanged: make(chan struct{}, 1)}
	m.st = Status{Backend: b.Name(), Apply: cfg.Apply, Ifaces: cfg.Ifaces}
	return m
}

func (m *Manager) Every() time.Duration {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.every
}

func (m *Manager) SetEvery(every time.Duration) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if every <= 0 || every == m.every {
		return
	}
	m.every = every
	select {
	case m.intervalChanged <- struct{}{}:
	default:
	}
}

func (m *Manager) Status() Status {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.st
}

func (m *Manager) Desired() (Desired, error) {
	s, err := m.loadDesiredState()
	return s.Desired, err
}

func (m *Manager) loadDesiredState() (desiredState, error) {
	var s desiredState
	err := m.Store.LoadJSON(stateName, &s)
	return s, err
}

var ErrBadList = errors.New("list needs a name, mode desync|warp|vless and at least one domain")

var ErrBadOnDown = errors.New("on_down must be direct or block")
var ErrAWGBlockUnsupported = errors.New("AmneziaWG пока не поддерживает режим блокировки при падении: требуется проверка клиентского DNS-кеша на Keenetic")

// SetDesired replaces the desired lists and reconciles right away.
func (m *Manager) SetDesired(d Desired) error {
	m.edit.Lock()
	defer m.edit.Unlock()
	return m.setDesiredLocked(d, d.WarpRouteEnabled != nil)
}

// setDesiredLocked commits a complete snapshot while the caller holds edit.
func (m *Manager) setDesiredLocked(d Desired, editRoute bool) error {
	prev, err := m.loadDesiredState()
	if err != nil {
		return err
	}
	if d.OnDown == "" {
		d.OnDown = OnDownDirect
	}
	if !d.OnDown.Valid() {
		return ErrBadOnDown
	}
	for i, l := range d.Lists {
		l.Domains = Normalize(l.Domains)
		if l.Name == "" || !l.Mode.Valid() || (len(l.Domains) == 0 && !slices.ContainsFunc(prev.Lists, func(p List) bool {
			return l.Mode.Routed() && p.Mode == l.Mode && p.Name == l.Name && p.Source == l.Source && len(p.Domains) == 0
		})) {
			return ErrBadList
		}
		if l.Source == "" {
			l.Source = "manual"
		}
		d.Lists[i] = l
		if l.Mode == ModeDesync {
			d.ManageDesync = true
		}
	}
	d.ManageDesync = d.ManageDesync || prev.ManageDesync
	d.WarpTransport = prev.WarpTransport
	d.WarpNativeIface = prev.WarpNativeIface
	d.WarpNativeProfile = prev.WarpNativeProfile
	if d.WarpTransport == WarpAWG && d.OnDown == OnDownBlock {
		return ErrAWGBlockUnsupported
	}
	if !editRoute {
		d.WarpRouteEnabled = prev.WarpRouteEnabled
	}
	if prev.WarpSync != nil {
		if editRoute || (d.OnDown == OnDownBlock) != (prev.OnDown == OnDownBlock) {
			prev.WarpSync.Auto = nil
			prev.WarpSync.Pending = true
		}
		if editRoute {
			prev.WarpSync.PreserveRoute = false
		}
	}
	oldVless, newVless := desiredDomains(prev.Desired, ModeVless), desiredDomains(d, ModeVless)
	onDownChanged := (prev.OnDown == OnDownBlock) != (d.OnDown == OnDownBlock)
	isVless := func(l List) bool { return l.Mode == ModeVless }
	hadVlessList := slices.ContainsFunc(prev.Lists, isVless)
	hasVlessList := slices.ContainsFunc(d.Lists, isVless)
	removedVlessList := hadVlessList && !hasVlessList
	if prev.VlessSync != nil {
		if onDownChanged || removedVlessList {
			prev.VlessSync.Auto = nil
		}
		if removedVlessList {
			// Deleting the last list is explicit even when it came from an
			// empty Keenetic group that still has a managed route.
			prev.VlessSync.PreserveRoutes = false
		}
	}
	hasVless := len(newVless) != 0 || prev.VlessSync != nil && prev.VlessSync.Observed.GroupPresent
	if hadVlessList != hasVlessList || !slices.Equal(oldVless, newVless) || hasVless && onDownChanged {
		if prev.VlessSave == nil {
			prev.VlessSave = &vlessSaveState{}
		}
		prev.VlessSave.Verified = false
	}
	prev.Desired = d
	if err := m.Store.SaveJSON(stateName, prev); err != nil {
		return err
	}
	m.Kick()
	return nil
}

// Import copies user groups into desired lists with the given mode. The user's
// groups and routes are left as they are — the domains are held back as
// conflicts until the user takes them out of the old lists.
func (m *Manager) Import(groups []string, mode Mode) (Desired, error) {
	if !mode.Valid() {
		return Desired{}, ErrBadList
	}
	m.edit.Lock()
	defer m.edit.Unlock()
	st := m.Status()
	d, err := m.Desired()
	if err != nil {
		return d, err
	}
	for _, name := range groups {
		for _, f := range st.Foreign {
			if f.Group != name {
				continue
			}
			l := List{Name: firstNonEmpty(f.Description, f.Group), Mode: mode, Domains: f.Domains, Source: "imported:" + f.Group}
			replaced := false
			for i := range d.Lists {
				if d.Lists[i].Source == l.Source {
					d.Lists[i], replaced = l, true
				}
			}
			if !replaced {
				d.Lists = append(d.Lists, l)
			}
		}
	}
	return d, m.setDesiredLocked(d, false)
}

// AutoSource marks lists the route-suggestion screen fills ("suggest:<mode>").
const AutoSource = "suggest"

var ErrDomainCovered = errors.New("домен уже находится в списке: обновите предложение")

var autoTitle = map[Mode]string{ModeDesync: "Подбор: DPI", ModeWarp: "Подбор: WARP", ModeVless: "Подбор: VLESS"}

// AddAuto puts one accepted suggestion into the per-mode «Подбор» list (made on
// first use). The usual plane rules apply: nothing changes on the router unless
// the plane is in apply mode.
func (m *Manager) AddAuto(mode Mode, domain string) error {
	normalized := Normalize([]string{domain})
	if !mode.Valid() || len(normalized) != 1 {
		return ErrBadList
	}
	domain = normalized[0]
	m.edit.Lock()
	defer m.edit.Unlock()
	d, err := m.Desired()
	if err != nil {
		return err
	}
	if why := m.covered(d, domain, true); why != "" {
		return fmt.Errorf("%w: %s", ErrDomainCovered, why)
	}
	src := AutoSource + ":" + string(mode)
	added := false
	for i := range d.Lists {
		if d.Lists[i].Source == src {
			d.Lists[i].Domains = append(d.Lists[i].Domains, domain)
			added = true
		}
	}
	if !added {
		d.Lists = append(d.Lists, List{Name: autoTitle[mode], Mode: mode, Domains: []string{domain}, Source: src})
	}
	return m.setDesiredLocked(d, false)
}

// Covered says where a domain is already routed — one of nuxk's lists, or one
// of the user's own routed Keenetic groups — or "" when nowhere. A parent
// domain covers its subdomains (the firmware does).
func (m *Manager) Covered(domain string) string {
	domain = strings.ToLower(strings.TrimSuffix(strings.TrimSpace(domain), "."))
	d, _ := m.Desired()
	return m.covered(d, domain, false)
}

func (m *Manager) covered(d Desired, domain string, includeChildren bool) string {
	matches := func(entries []string) bool {
		if listCovers(entries, domain) {
			return true
		}
		if includeChildren {
			for _, entry := range entries {
				if strings.HasSuffix(strings.ToLower(entry), "."+domain) {
					return true
				}
			}
		}
		return false
	}
	for _, l := range d.Lists {
		if matches(l.Domains) {
			return "список «" + l.Name + "»"
		}
	}
	for _, f := range m.Status().Foreign {
		if matches(f.Domains) {
			return "ваш список Keenetic «" + firstNonEmpty(f.Description, f.Group) + "»"
		}
	}
	return ""
}

// ModeOf is the mode of nuxk's list that carries domain, "" when none does. A
// tunnel wins over DPI: a domain routed into a tunnel no longer meets nfqws2.
func (m *Manager) ModeOf(domain string) Mode {
	return m.ModesOf([]string{domain})[domain]
}

// ModesOf reads a single snapshot and indexes each list once per batch.
func (m *Manager) ModesOf(domains []string) map[string]Mode {
	modes := make(map[string]Mode, len(domains))
	d, err := m.Desired()
	if err != nil {
		return modes
	}
	for _, l := range d.Lists {
		set := domainSet(l.Domains)
		for _, raw := range domains {
			if mode := modes[raw]; mode != "" && mode != ModeDesync {
				continue
			}
			domain := strings.ToLower(strings.TrimSuffix(strings.TrimSpace(raw), "."))
			if coversDomain(set, domain) {
				modes[raw] = l.Mode
			}
		}
	}
	return modes
}

// listCovers: some entry equals domain or is a parent of it.
func listCovers(entries []string, domain string) bool {
	return coversDomain(domainSet(entries), domain)
}

func domainSet(entries []string) map[string]bool {
	set := make(map[string]bool, len(entries))
	for _, e := range entries {
		set[strings.TrimPrefix(strings.ToLower(e), "*.")] = true
	}
	return set
}

func coversDomain(set map[string]bool, domain string) bool {
	for h := domain; ; {
		if set[h] {
			return true
		}
		i := strings.IndexByte(h, '.')
		if i < 0 || !strings.Contains(h[i+1:], ".") {
			return false
		}
		h = h[i+1:]
	}
}

func (m *Manager) Kick() {
	select {
	case m.kick <- struct{}{}:
	default:
	}
}

// Run reconciles on the adjustable timer and on Kick until ctx ends.
func (m *Manager) Run(ctx context.Context) {
	t := time.NewTicker(m.Every())
	defer t.Stop()
	m.Reconcile(ctx)
	for {
		select {
		case <-ctx.Done():
			return
		case <-m.intervalChanged:
			t.Reset(m.Every())
			continue
		case <-t.C:
		case <-m.kick:
		}
		m.Reconcile(ctx)
	}
}

// Reconcile observes the firmware, plans, and — with Apply — executes the
// plan op by op, stopping at the first failure (the next pass retries).
func (m *Manager) Reconcile(ctx context.Context) {
	m.edit.Lock()
	defer m.edit.Unlock()
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()

	prev := m.Status()
	st := Status{Backend: m.B.Name(), Apply: m.Cfg.Apply, Ifaces: m.Cfg.Ifaces, AppliedAt: prev.AppliedAt, CheckedAt: time.Now().Unix()}
	publish := func() {
		m.mu.Lock()
		m.st = st
		m.mu.Unlock()
	}
	fail := func(err error) {
		st.LastError = err.Error()
		if err.Error() != prev.LastError { // a persistent failure is logged once
			slog.Warn("plane", "err", err)
		}
		publish()
	}

	s, err := m.loadDesiredState()
	if err != nil {
		fail(err)
		return
	}
	st.Lists, st.OnDown = s.Lists, s.OnDown
	if s.VlessSync != nil {
		snapshot := s.VlessSync.Observed
		st.VlessRoute = &snapshot
	}
	if st.OnDown == "" {
		st.OnDown = OnDownDirect
	}
	obs, err := m.B.Observe(ctx)
	if err != nil {
		fail(err)
		return
	}
	if obs.Interfaces != nil {
		m.mu.Lock()
		m.ifaces = obs.Interfaces
		m.mu.Unlock()
	}
	entwareAWG := s.WarpTransport == WarpAWG && s.WarpNativeIface == ""
	manualNative := entwareAWG && m.Cfg.WarpNativeCandidate != "" && slices.ContainsFunc(obs.Routes, func(r Route) bool {
		return r.Group == warpGroup && strings.EqualFold(r.Interface, m.Cfg.WarpNativeCandidate)
	})
	nativeFallback := s.WarpTransport == WarpAWG && s.WarpNativeIface != "" && m.Cfg.WarpNativeUnavailable
	unavailableAWG := entwareAWG && m.AWG == nil || !nativeFallback && s.WarpNativeIface != "" && s.WarpNativeIface != m.Cfg.WarpNativeIface
	iface := m.Cfg.Ifaces[ModeWarp]
	if s.WarpTransport == WarpAWG && !nativeFallback {
		iface = s.WarpNativeIface
		if manualNative {
			iface = m.Cfg.WarpNativeCandidate
		} else if iface == "" {
			iface = AWGDevice
		}
		if unavailableAWG {
			st.Warnings = append(st.Warnings, "настройки выбранного транспорта WARP недоступны")
		}
		st.Ifaces = map[Mode]string{ModeWarp: iface, ModeVless: m.Cfg.Ifaces[ModeVless]}
	}
	if manualNative {
		st.Warnings = append(st.Warnings, "сохранён ручной маршрут WARP, принятие штатного туннеля ещё не завершено")
	}
	observedWarp := observeWarp(obs)
	st.WarpRoute = observedWarp
	scopedWarp := obs.WarpPolicy != "" || s.WarpSync != nil
	skipFallback := nativeFallback && !s.canFallbackWarp(obs.Routes, iface)
	if nativeFallback {
		if skipFallback {
			st.Warnings = append(st.Warnings, "штатный WireGuard недоступен, текущая привязка маршрута WARP сохранена")
		} else {
			st.Warnings = append(st.Warnings, "штатный WireGuard недоступен, выбран маршрут через USQUE")
		}
	}
	canSyncWarp := observedWarp != nil && obs.Interfaces[iface] && !entwareAWG && !unavailableAWG && !skipFallback
	if scopedWarp && !canSyncWarp {
		st.Warnings = append(st.Warnings, "настройки маршрута WARP пока не подтверждены KeeneticOS")
	}
	intent := desiredWarpIntent(s.Desired, iface)
	observedIntent := intent
	if nativeFallback {
		// A confirmed native binding can carry a pending Keenetic edit on
		// restart. Compare it to the native baseline before replacing it.
		observedIntent.Interface = s.WarpNativeIface
	}
	if m.Cfg.Apply && canSyncWarp && s.drifted(observedIntent, observedWarp) {
		// Keenetic can temporarily show a group and its route at different
		// stages of a native edit. Verify any change before saving it.
		confirmed, err := m.B.Observe(ctx)
		if err != nil {
			st.WarpRoute = nil
			fail(err)
			return
		}
		fresh := observeWarp(confirmed)
		if !observedWarp.equal(fresh) || !confirmed.Interfaces[iface] {
			canSyncWarp = false
			st.WarpRoute = nil
			st.Warnings = append(st.Warnings, "маршрут WARP изменился во время чтения KeeneticOS")
		} else {
			obs = confirmed
			observedWarp, st.WarpRoute = fresh, fresh
			s.adoptWarp(observedIntent, observedWarp)
			if err := m.Store.SaveJSON(stateName, s); err != nil {
				fail(err)
				return
			}
			intent = s.WarpSync.Intent
			intent.Interface = iface
			st.Lists = s.Lists
		}
	}
	vlessIface := m.Cfg.Ifaces[ModeVless]
	observedVless := observeVless(obs)
	scopedVless := obs.WarpPolicy != "" || s.VlessSync != nil
	canSyncVless := observedVless != nil
	if m.Cfg.Apply && canSyncVless && (s.VlessSave == nil || s.VlessSave.Verified) && s.VlessSync != nil &&
		s.VlessSync.Observed.Policy == observedVless.Policy && !sameVlessObservation(&s.VlessSync.Observed, observedVless) {
		confirmed, err := m.B.Observe(ctx)
		if err != nil {
			fail(err)
			return
		}
		if !sameVlessObservation(observedVless, observeVless(confirmed)) {
			canSyncVless = false
			st.Warnings = append(st.Warnings, "маршрут VLESS изменился во время чтения KeeneticOS")
		} else {
			s.adoptVless(observedVless, vlessIface)
			s.VlessSave = nil
			if err := m.Store.SaveJSON(stateName, s); err != nil {
				fail(err)
				return
			}
			st.Lists = s.Lists
		}
	}
	if canSyncVless && !m.Cfg.Apply {
		st.VlessRoute = observedVless
	}
	d := s.Desired
	st.DesyncOn = d.ManageDesync && m.Cfg.Desync != nil
	st.Desync = Desync(d, m.Cfg.Ifaces[ModeWarp] != "")
	st.DesyncOK = m.pushed != nil && slices.Equal(m.pushed, st.Desync)
	if st.Desync == nil {
		st.Desync = []string{}
	}
	want := Build(d, m.Cfg.Ifaces)
	if d.WarpTransport == WarpAWG {
		want = withAWG(want, iface)
	}
	want = s.withObservedWarp(want, intent, observedWarp)
	want = s.withObservedVless(want, observedVless, vlessIface)
	if observedWarp != nil && (len(observedWarp.Routes) > 1 || slices.ContainsFunc(observedWarp.Routes, func(r Route) bool {
		return !strings.EqualFold(r.Interface, iface)
	})) {
		st.Warnings = append(st.Warnings, "маршрут WARP в KeeneticOS использует другую привязку, чем выбранный транспорт Horizon")
	}
	st.Warnings = append(st.Warnings, InfraWarnings(d)...)
	if obs.Interfaces != nil {
		// a route to a missing interface fails the whole pass: skip that mode
		// (its tunnel isn't installed yet) and say so
		kept := want[:0]
		for _, g := range want {
			if g.Interface == AWGDevice || obs.Interfaces[g.Interface] || g.Name == vlessGroup && g.preserveRoutes {
				kept = append(kept, g)
			} else {
				st.Warnings = append(st.Warnings, "интерфейс "+g.Interface+" для режима "+string(g.Mode)+" не найден на роутере — список пока не применяется")
			}
		}
		want = kept
	}
	ops, conflicts := Plan(want, obs, m.Cfg.V6Deny)
	if skipFallback || scopedWarp && !canSyncWarp {
		ops = slices.DeleteFunc(ops, func(op Op) bool { return op.Group == warpGroup })
	}
	if scopedVless && !canSyncVless {
		ops = slices.DeleteFunc(ops, func(op Op) bool { return op.Group == vlessGroup })
	}
	st.Groups, st.Conflicts, st.Foreign = want, conflicts, foreign(obs)
	slog.Debug("plane: plan", "lists", len(d.Lists), "groups", len(want), "ops", len(ops), "changes", Changes(ops),
		"conflicts", len(conflicts), "apply", m.Cfg.Apply)

	if !m.Cfg.Apply {
		st.Pending = pendingOnly(ops)
		publish()
		return
	}
	// DPI first: it is cheap, local and independent of the firmware objects
	if m.Cfg.Desync != nil && !st.DesyncOK && d.ManageDesync {
		if err := m.Cfg.Desync(ctx, st.Desync); err != nil {
			st.Warnings = append(st.Warnings, "список DPI не передан в nfqws2: "+err.Error())
		} else {
			m.pushed, st.DesyncOK = slices.Clone(st.Desync), true
			slog.Info("plane: desync list pushed to nfqws2", "domains", len(st.Desync))
		}
	}
	var awgErr error
	if entwareAWG && m.AWG != nil && !manualNative && !scopedWarp {
		awgErr = m.AWG.Set(ctx, warpNames(want, conflicts), d.OnDown == OnDownBlock)
	}
	warpWrites := canSyncWarp && slices.ContainsFunc(ops, func(op Op) bool { return op.Group == warpGroup })
	_, savesWarp := m.B.(warpConfigurationSaver)
	vlessMutations := canSyncVless && slices.ContainsFunc(ops, func(op Op) bool { return op.Group == vlessGroup })
	vlessWrites := s.VlessSave != nil && savesWarp && vlessMutations
	saveProgress := false
	if s.VlessSave != nil && (!scopedVless || canSyncVless) {
		switch {
		case vlessWrites && s.VlessSave.Policy != obs.WarpPolicy:
			s.VlessSave.Policy = obs.WarpPolicy
			saveProgress = true
		case !vlessWrites && (!savesWarp || s.VlessSave.Policy == "" || s.VlessSave.Policy != obs.WarpPolicy):
			s.VlessSave = nil
			saveProgress = true
		}
	}
	if warpWrites && (s.WarpSync == nil || !s.WarpSync.Pending || savesWarp && !s.WarpSync.SaveRequired) {
		if s.WarpSync == nil {
			s.WarpSync = &warpSyncState{}
		}
		s.WarpSync.Pending = true
		s.WarpSync.SaveRequired = savesWarp
		saveProgress = true
	}
	if saveProgress {
		if err := m.Store.SaveJSON(stateName, s); err != nil {
			fail(err)
			return
		}
	}
	for i, op := range ops {
		if op.Group == warpGroup && (unavailableAWG || manualNative || awgErr != nil) {
			continue
		}
		if op.Kind == OpAddRoute && op.Group == warpGroup && op.Interface == AWGDevice {
			continue // installed separately in Entware
		}
		if warpWrites && op.Group == warpGroup {
			st.WarpRoute = nil
		}
		if err := m.applyWarpOp(ctx, op); err != nil {
			st.Pending = pendingOnly(ops[i:])
			fail(err)
			return
		}
		if op.Kind != OpEnsureV6Deny {
			slog.Info("plane: applied", "op", op.Kind, "group", op.Group, "iface", op.Interface, "domains", len(op.Domains))
		}
	}
	if awgErr != nil {
		fail(awgErr)
		return
	}
	if warpWrites || vlessMutations {
		final, err := m.B.Observe(ctx)
		if err != nil {
			fail(err)
			return
		}
		remaining, _ := Plan(want, final, false)
		if vlessMutations {
			observedVless = observeVless(final)
			if observedVless == nil || observedVless.Policy != obs.WarpPolicy ||
				slices.ContainsFunc(remaining, func(op Op) bool { return op.Group == vlessGroup }) {
				fail(errors.New("KeeneticOS не подтвердил изменения списка или маршрута VLESS"))
				return
			}
		}
		if warpWrites {
			observedWarp = observeWarp(final)
			if observedWarp == nil || observedWarp.Policy != obs.WarpPolicy || !final.Interfaces[iface] ||
				slices.ContainsFunc(remaining, func(op Op) bool { return op.Group == warpGroup }) {
				fail(errors.New("KeeneticOS не подтвердил изменения списка или маршрута WARP"))
				return
			}
			st.WarpRoute = observedWarp
		}
	}
	warpConfirmed := canSyncWarp && (s.WarpSync != nil || len(intent.Domains) != 0 || observedWarp.GroupPresent)
	if warpConfirmed {
		if s.WarpSync == nil {
			s.WarpSync = &warpSyncState{}
		}
		sync := s.WarpSync
		if sync.Pending || !sync.Intent.equal(intent) || !sync.Observed.equal(observedWarp) {
			sync.Pending, sync.Intent, sync.Observed = false, intent, *observedWarp
			if err := m.Store.SaveJSON(stateName, s); err != nil {
				fail(err)
				return
			}
		}
	}
	if canSyncVless {
		if s.VlessSync == nil {
			s.VlessSync = &vlessSyncState{}
		}
		newlyVerified := s.VlessSave != nil && s.VlessSave.Policy == obs.WarpPolicy && !s.VlessSave.Verified
		if newlyVerified || !sameVlessObservation(&s.VlessSync.Observed, observedVless) {
			if newlyVerified {
				s.VlessSave.Verified = true
			}
			s.VlessSync.Observed = *observedVless
			if err := m.Store.SaveJSON(stateName, s); err != nil {
				fail(err)
				return
			}
		}
		st.VlessRoute = observedVless
	}
	vlessConfirmed := canSyncVless && s.VlessSave != nil && s.VlessSave.Policy == obs.WarpPolicy
	if err := m.saveRouteConfiguration(ctx, &s, warpConfirmed, vlessConfirmed); err != nil {
		fail(err)
		return
	}
	// A save for DNS group names also persists the whole router configuration.
	// Wait if any previous route write still needs confirmation.
	if migrator, ok := m.B.(dnsGroupNameMigrator); ok && !s.hasPendingConfigurationSave() {
		if err := migrator.MigrateDNSGroupNames(ctx, m.Store); err != nil {
			message := "не удалось обновить имена списков DNS в KeeneticOS: " + err.Error()
			st.Warnings = append(st.Warnings, message)
			if !slices.Contains(prev.Warnings, message) {
				slog.Warn(message)
			}
		}
	}
	if !entwareAWG && m.CleanupInactiveAWG != nil {
		if err := m.CleanupInactiveAWG(ctx); err != nil {
			fail(err)
			return
		}
	}
	if Changes(ops) > 0 {
		st.AppliedAt = time.Now().Unix()
	}
	publish()
}

// pendingOnly drops the idempotent v6 check from what's shown as pending.
func pendingOnly(ops []Op) []Op {
	var out []Op
	for _, o := range ops {
		if o.Kind != OpEnsureV6Deny {
			out = append(out, o)
		}
	}
	return out
}

func foreign(obs Observed) []Foreign {
	var out []Foreign
	for _, r := range obs.Routes {
		if Owned(r.Group) {
			continue
		}
		doms, ok := obs.Groups[r.Group]
		if !ok {
			continue
		}
		out = append(out, Foreign{Group: r.Group, Description: obs.Descr[r.Group], Interface: r.Interface, Domains: doms})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Group < out[j].Group })
	return out
}

func firstNonEmpty(ss ...string) string {
	for _, s := range ss {
		if s != "" {
			return s
		}
	}
	return ""
}
