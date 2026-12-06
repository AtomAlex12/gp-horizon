package warp

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"strconv"
	"sync"
	"time"

	"nuxk.dev/horizon/core/internal/engine"
	"nuxk.dev/horizon/core/internal/plane"
	"nuxk.dev/horizon/core/internal/state"
)

var ErrTransport = errors.New("неизвестный транспорт WARP")
var ErrProfileBusy = errors.New("для замены профиля дождитесь конца операции и выберите USQUE")
var ErrProfileUnavailable = errors.New("импорт профиля AmneziaWG недоступен на этом узле")

// GenerationKey binds probes to the selected transport and its current run,
// including native interfaces for which KeeneticOS does not report uptime.
const GenerationKey = "warp_generation"

type Status struct {
	Transport         string                  `json:"transport"`
	Available         bool                    `json:"available"`
	UnavailableReason string                  `json:"unavailable_reason,omitempty"`
	Pending           bool                    `json:"pending"`
	Error             string                  `json:"error,omitempty"`
	AWGInstalled      *bool                   `json:"awg_installed,omitempty"`
	NativeInterface   string                  `json:"native_interface,omitempty"`
	ProfileConfigured *bool                   `json:"profile_configured,omitempty"`
	ProfileID         string                  `json:"profile_id,omitempty"`
	USQUEProfileID    string                  `json:"usque_profile_id,omitempty"`
	MASQUEAvailable   bool                    `json:"masque_available,omitempty"`
	ProfileChecks     map[string]ProfileCheck `json:"profile_checks,omitempty"`
}

type ProfileCheck struct {
	At int64 `json:"at"`
	OK bool  `json:"ok"`
}

func (m *Mux) ProfileConfigured() bool {
	adapter, ok := m.awg.(interface{ ProfileConfigured() bool })
	return ok && adapter.ProfileConfigured()
}

func (m *Mux) SaveProfile(config string) error {
	if !m.action.TryLock() {
		return ErrProfileBusy
	}
	defer m.action.Unlock()
	m.mu.RLock()
	busy := m.state.Pending || m.state.Transport == plane.WarpAWG
	m.mu.RUnlock()
	if busy {
		return ErrProfileBusy
	}
	adapter, ok := m.awg.(interface{ SaveProfile(string) error })
	if !ok {
		return ErrProfileUnavailable
	}
	return adapter.SaveProfile(config)
}

type Mux struct {
	usque, awg    engine.Engine
	action        sync.Mutex
	mu            sync.RWMutex
	state         Status
	generation    uint64
	changing      bool
	checkNative   func(context.Context) error
	nativeAction  func(context.Context, func(context.Context) (bool, error)) error
	nativeRetry   bool
	nativeConfirm bool
	runIntent     *state.Store
	profileChecks map[string]ProfileCheck
}

func New(usque, awg engine.Engine, saved string) *Mux {
	if saved != plane.WarpAWG {
		saved = plane.WarpUSQUE
	}
	return &Mux{usque: usque, awg: awg, state: Status{Transport: saved}, generation: 1}
}

// ConfigureUnavailable sets a configuration error before the mux is started.
func (m *Mux) ConfigureUnavailable(reason string) {
	m.state.UnavailableReason = reason
}

// ConfigureNativeRecovery sets the ownership check before the mux is started.
func (m *Mux) ConfigureNativeRecovery(check func(context.Context) error) {
	m.checkNative = check
}

// ConfigureNativeLifecycle serializes and persists standalone native actions
// with the router's other configuration changes.
func (m *Mux) ConfigureNativeLifecycle(run func(context.Context, func(context.Context) (bool, error)) error) {
	m.nativeAction = run
}

// ConfigureNativeRunIntent connects native lifecycle and profile changes to controller run state.
func (m *Mux) ConfigureNativeRunIntent(store *state.Store) {
	m.runIntent = store
}

func (m *Mux) Status() Status {
	m.mu.RLock()
	defer m.mu.RUnlock()
	s := m.state
	s.Available = m.awg != nil
	if native, ok := m.awg.(interface{ NativeInterface() string }); ok {
		s.NativeInterface = native.NativeInterface()
	}
	if p, ok := m.awg.(interface{ ProfileID() string }); ok && !s.Pending {
		s.ProfileID = p.ProfileID()
	}
	return s
}

// ProfileStatus includes optional capabilities for the profile management UI.
func (m *Mux) ProfileStatus() Status {
	status := m.Status()
	m.mu.RLock()
	status.ProfileChecks = maps.Clone(m.profileChecks)
	m.mu.RUnlock()
	if a, ok := m.usque.(masqueStager); ok {
		status.MASQUEAvailable = a.CanStageMASQUE()
		if status.MASQUEAvailable && !status.Pending {
			status.USQUEProfileID = a.ProfileID()
		}
	}
	return status
}

func (m *Mux) KernelInterface(usque string) string {
	if m.Status().Transport == plane.WarpAWG {
		if native, ok := m.awg.(interface{ KernelInterface() string }); ok {
			return native.KernelInterface()
		}
		return plane.AWGDevice
	}
	return usque
}

func (m *Mux) selected() engine.Engine {
	if m.Status().Transport == plane.WarpAWG {
		return m.awg
	}
	return m.usque
}

func (m *Mux) Kind() engine.Kind { return engine.KindUsque }

func (m *Mux) withSelected(lifecycle bool, record func() error, fn func(engine.Engine) error) error {
	m.action.Lock()
	defer m.action.Unlock()
	if record != nil {
		if err := record(); err != nil {
			return err
		}
	}
	e := m.selected()
	if e == nil {
		return errors.New("настройка выбранного транспорта WARP недоступна")
	}
	if lifecycle {
		m.mu.Lock()
		m.changing = true
		m.mu.Unlock()
		defer func() {
			m.mu.Lock()
			m.changing = false
			m.generation++
			m.mu.Unlock()
		}()
	}
	return fn(e)
}

func (m *Mux) Start(ctx context.Context) error {
	return m.RunAction(ctx, "start", nil)
}

// Recover stops a process left active by an interrupted transition or by
// Entware boot before the agent reads its own saved selection.
func (m *Mux) Recover(ctx context.Context) error {
	m.action.Lock()
	defer m.action.Unlock()
	_, err := m.stopInactive(ctx)
	return err
}

func (m *Mux) stopInactive(ctx context.Context) (nativeStopped bool, err error) {
	inactive := m.awg
	if m.Status().Transport == plane.WarpAWG {
		inactive = m.usque
	}
	if inactive == nil {
		return false, nil
	}
	info, err := inactive.Info(ctx)
	if err != nil || !info.Running {
		return false, err
	}
	_, native := inactive.(interface{ NativeInterface() string })
	if native {
		if m.checkNative == nil {
			return false, errors.New("принадлежность интерфейса KeeneticOS к WARP не подтверждена")
		}
		if err := m.checkNative(ctx); err != nil {
			return false, err
		}
	}
	err = stopAndCheck(ctx, inactive)
	return native && err == nil, err
}

func (m *Mux) Stop(ctx context.Context) error {
	return m.RunAction(ctx, "stop", nil)
}

func (m *Mux) Restart(ctx context.Context) error {
	return m.RunAction(ctx, "restart", nil)
}

// RunAction serializes a user run intent and the engine action with profile changes.
func (m *Mux) RunAction(ctx context.Context, action string, record func() error) error {
	switch action {
	case "start", "restart", "stop":
	default:
		return errors.New("неизвестное действие WARP")
	}
	return m.withSelected(true, record, func(e engine.Engine) error {
		_, native := e.(interface{ NativeInterface() string })
		if native && record == nil && action != "restart" && m.runIntent != nil {
			handled, err := m.adoptNativeRun(ctx, e, action == "start")
			if handled || err != nil {
				return err
			}
		}
		// Once the intent is recorded, preflight failures must keep it
		// pending just like lifecycle failures.
		if native {
			m.nativeRetry = true
			if record != nil {
				m.nativeConfirm = false
			}
		}
		run := func(ctx context.Context) (bool, error) {
			if native && m.checkNative != nil {
				if err := m.checkNative(ctx); err != nil {
					return false, err
				}
			}
			var nativeStopped bool
			var err error
			if action != "stop" {
				nativeStopped, err = m.stopInactive(ctx)
			}
			if err == nil {
				switch action {
				case "stop":
					err = e.Stop(ctx)
				case "restart":
					err = e.Restart(ctx)
				case "start":
					err = e.Start(ctx)
				}
			}
			if native {
				if err == nil {
					m.nativeRetry, m.nativeConfirm = false, false
				} else {
					var pending interface{ NativeStateUnconfirmed() bool }
					if errors.As(err, &pending) && pending.NativeStateUnconfirmed() == (action != "stop") {
						m.nativeConfirm = true
					}
				}
			}
			return native || nativeStopped, err
		}
		_, nativeAvailable := m.awg.(interface{ NativeInterface() string })
		if m.nativeAction != nil && (native || (nativeAvailable && action != "stop")) {
			return m.nativeAction(ctx, run)
		}
		_, err := run(ctx)
		return err
	})
}

func (m *Mux) adoptNativeRun(ctx context.Context, e engine.Engine, expected bool) (bool, error) {
	// A controller tick may have observed a mismatch before a later explicit
	// action completed. Re-read both states under the same action lock.
	intent, err := m.runIntent.LoadDesired(engine.KindUsque)
	if err != nil || intent.Run == nil || *intent.Run != expected {
		return true, err
	}
	if m.nativeRetry {
		return false, nil
	}
	info, err := e.Info(ctx)
	if err != nil {
		return true, err
	}
	admin := info.Detail["native_admin_state"]
	if admin != "up" && admin != "down" {
		return false, nil
	}
	running := admin == "up"
	if running != expected {
		_, err = m.runIntent.UpdateDesired(engine.KindUsque, func(d *state.Desired) { d.Run = &running })
	}
	return true, err
}

func (m *Mux) ApplyRouting(ctx context.Context, r engine.Routing) error {
	return m.withSelected(false, nil, func(e engine.Engine) error { return e.ApplyRouting(ctx, r) })
}

func (m *Mux) observation() (engine.Engine, string, string) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	transport := m.state.Transport
	e := m.usque
	if transport == plane.WarpAWG {
		e = m.awg
	}
	if m.state.Pending || m.changing {
		return e, transport, ""
	}
	return e, transport, strconv.FormatUint(m.generation, 10)
}

func observationDetail(detail map[string]string, transport, generation string) map[string]string {
	next := make(map[string]string, len(detail)+2)
	maps.Copy(next, detail)
	next["transport"] = transport
	next[GenerationKey] = generation
	return next
}

func (m *Mux) Probe(ctx context.Context, target []string) (engine.Probe, error) {
	if e, transport, generation := m.observation(); e != nil {
		id := ""
		if profile, ok := e.(interface{ ProfileID() string }); ok && generation != "" {
			id = profile.ProfileID()
		}
		p, err := e.Probe(ctx, target)
		p.Detail = observationDetail(p.Detail, transport, generation)
		if id != "" {
			m.rememberProfileCheck(id, generation, err == nil && p.OK)
		}
		return p, err
	}
	return engine.Probe{}, errors.New("настройка выбранного транспорта WARP недоступна")
}

func (m *Mux) rememberProfileCheck(id, generation string, ok bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.state.Pending || m.changing || generation != strconv.FormatUint(m.generation, 10) {
		return
	}
	if m.profileChecks == nil {
		m.profileChecks = make(map[string]ProfileCheck)
	}
	if _, known := m.profileChecks[id]; !known && len(m.profileChecks) >= 64 {
		oldest := ""
		for key, check := range m.profileChecks {
			if oldest == "" || check.At < m.profileChecks[oldest].At {
				oldest = key
			}
		}
		delete(m.profileChecks, oldest)
	}
	m.profileChecks[id] = ProfileCheck{At: time.Now().Unix(), OK: ok}
}

func (m *Mux) Info(ctx context.Context) (engine.Info, error) {
	if e, transport, generation := m.observation(); e != nil {
		info, err := e.Info(ctx)
		if err == nil {
			m.confirmNativeRun(ctx, e, generation, info.Detail["native_admin_state"])
		}
		info.Detail = observationDetail(info.Detail, transport, generation)
		return info, err
	}
	return engine.Info{Kind: m.Kind(), Health: engine.HealthDown}, nil
}

// A manual Keenetic change can complete a pending Horizon intent. Clear the
// retry when a stable read confirms it, even when the controller sees no drift.
func (m *Mux) confirmNativeRun(ctx context.Context, e engine.Engine, generation, admin string) {
	if generation == "" || (admin != "up" && admin != "down") || !m.action.TryLock() {
		return
	}
	defer m.action.Unlock()
	if !m.nativeRetry || m.runIntent == nil {
		return
	}
	if _, _, current := m.observation(); current != generation {
		return
	}
	intent, err := m.runIntent.LoadDesired(engine.KindUsque)
	if err != nil || intent.Run == nil || *intent.Run != (admin == "up") {
		return
	}
	if !m.nativeConfirm || m.nativeAction == nil {
		m.nativeRetry = false
		return
	}
	err = m.nativeAction(ctx, func(ctx context.Context) (bool, error) {
		if m.checkNative != nil {
			if err := m.checkNative(ctx); err != nil {
				return false, err
			}
		}
		info, err := e.Info(ctx)
		if err != nil || info.Detail["native_admin_state"] != admin {
			return false, err
		}
		m.nativeRetry, m.nativeConfirm = false, false
		return true, nil
	})
	if err != nil {
		slog.Warn("не удалось сохранить подтверждённое состояние WireGuard", "err", err)
	}
}

// Queue accepts a single transition and lets it finish even if the browser
// or the controller connection closes. Status carries the result.
func (m *Mux) Queue(ctx context.Context, p *plane.Manager, target string, onFinish func()) error {
	return m.queue(ctx, p, target, nil, onFinish)
}

func (m *Mux) QueueNativeProfile(ctx context.Context, p *plane.Manager, id, protocol string, config []byte, onFinish func()) error {
	adapter, ok := m.awg.(nativeProfileStager)
	if !ok || p == nil || m.runIntent == nil || id == "" || (protocol != "wg" && protocol != "awg") {
		return ErrProfileUnavailable
	}
	if iface := adapter.NativeInterface(); iface == "" || p.Cfg.WarpNativeIface != iface {
		return errors.New("выделенный интерфейс WireGuard Keenetic не настроен")
	}
	return m.queue(ctx, p, plane.WarpAWG, &stagedProfile{
		nativeID: id,
		prepare: func() (func() error, func() error, error) {
			return adapter.StageNativeProfile(ctx, id, protocol, config)
		},
	}, onFinish)
}

type MASQUEProfile struct {
	ID     string
	Config []byte
	SNI    string
	Port   int
	HTTP2  bool
	IPv6   bool
}

func (m *Mux) QueueMASQUE(ctx context.Context, p *plane.Manager, profile MASQUEProfile, onFinish func()) error {
	adapter, ok := m.usque.(masqueStager)
	if !ok || !adapter.CanStageMASQUE() {
		return errors.New("Для применения профиля MASQUE обновите компонент USQUE")
	}
	return m.queue(ctx, p, plane.WarpUSQUE, &stagedProfile{prepare: func() (func() error, func() error, error) {
		return adapter.StageMASQUE(profile.ID, profile.Config, profile.SNI, profile.Port, profile.HTTP2, profile.IPv6)
	}}, onFinish)
}

type stagedProfile struct {
	nativeID string
	prepare  func() (stage, restore func() error, err error)
}

func (m *Mux) queue(ctx context.Context, p *plane.Manager, target string, selection *stagedProfile, onFinish func()) error {
	if target != plane.WarpUSQUE && target != plane.WarpAWG {
		return ErrTransport
	}
	m.mu.Lock()
	if m.state.Pending {
		m.mu.Unlock()
		return errors.New("переключение WARP уже выполняется")
	}
	sameUSQUEProfile := target == plane.WarpUSQUE && m.state.Transport == target && selection != nil
	if !sameUSQUEProfile && (p == nil || m.awg == nil || !p.Cfg.Apply) {
		reason := m.state.UnavailableReason
		m.mu.Unlock()
		if reason != "" {
			return errors.New(reason)
		}
		return errors.New("для переключения WARP включите применение маршрутов Keenetic (PLANE_APPLY=1)")
	}
	if m.state.Transport == target && selection == nil {
		m.mu.Unlock()
		onFinish()
		return nil
	}
	if target == plane.WarpAWG {
		if adapter, ok := m.awg.(interface{ Installed() bool }); ok && !adapter.Installed() {
			m.mu.Unlock()
			return errors.New("установите комплект AmneziaWG")
		}
	}
	m.state.Pending, m.state.Error = true, ""
	m.mu.Unlock()
	go func() {
		m.action.Lock()
		slog.Info("переключение WARP начато", "warp_event", true, "transport", target)
		err := m.changeWithProfile(ctx, p, target, selection)
		m.action.Unlock()
		m.mu.Lock()
		m.state.Pending = false
		m.generation++
		if err != nil {
			m.state.Error = err.Error()
		}
		m.mu.Unlock()
		if err != nil {
			slog.Warn("переключение WARP не выполнено", "warp_event", true, "transport", target)
		} else {
			slog.Info("переключение WARP завершено", "warp_event", true, "transport", target)
		}
		onFinish()
	}()
	return nil
}

func (m *Mux) change(ctx context.Context, p *plane.Manager, target string) error {
	return m.changeWithProfile(ctx, p, target, nil)
}

type nativeProfileStager interface {
	NativeInterface() string
	StageNativeProfile(context.Context, string, string, []byte) (stage, restore func() error, err error)
}

type masqueStager interface {
	CanStageMASQUE() bool
	ProfileID() string
	StageMASQUE(id string, config []byte, sni string, port int, http2, ipv6 bool) (stage, restore func() error, err error)
}

func (m *Mux) changeWithProfile(ctx context.Context, p *plane.Manager, target string, selection *stagedProfile) error {
	previous := m.Status().Transport
	old, next := m.selected(), m.usque
	if target == plane.WarpAWG {
		next = m.awg
	}
	replaceNative := selection != nil && selection.nativeID != ""
	info, err := old.Info(ctx)
	if err != nil {
		return err
	}
	if target == plane.WarpAWG && !info.Running && !replaceNative {
		return errors.New("запустите USQUE перед переключением на AmneziaWG")
	}
	var stage, unstage func() error
	if selection != nil {
		if ready, ok := next.(interface{ PreflightDevice(context.Context) error }); ok {
			if err := ready.PreflightDevice(ctx); err != nil {
				return err
			}
		}
		if stage, unstage, err = selection.prepare(); err != nil {
			return err
		}
	} else if ready, ok := next.(interface{ Preflight(context.Context) error }); ok {
		if err := ready.Preflight(ctx); err != nil {
			return err
		}
	}
	if previous == target && target == plane.WarpUSQUE {
		noChange := func(context.Context) error { return nil }
		return switchTransport(ctx, old, next, switchHooks{
			prepare: noChange, stage: stage, unstage: unstage, bind: noChange,
			restore: noChange, commit: func() error { return nil },
		})
	}
	changeRouting := p.SwitchWarp
	if selection != nil {
		changeRouting = p.ReplaceWarpProfile
	}
	transition := func(prepare, bind, restore func(context.Context) error, commit func() error) error {
		return switchTransport(ctx, old, next, switchHooks{
			prepare: prepare, stage: stage, unstage: unstage, bind: bind, restore: restore,
			restoreFailedStage: replaceNative, resumeOnUnstageError: replaceNative && previous != target,
			commit: func() error {
				var err error
				if replaceNative {
					err = m.commitNativeRunIntent(commit)
				} else {
					err = commit()
				}
				if err != nil {
					return err
				}
				m.nativeRetry, m.nativeConfirm = false, false
				m.mu.Lock()
				m.state.Transport = target
				m.mu.Unlock()
				return nil
			},
		})
	}
	if replaceNative {
		provisioner, ok := next.(interface{ Provisionable() bool })
		return p.ReplaceNativeWarpProfile(ctx, info.Iface, selection.nativeID, ok && provisioner.Provisionable(), transition)
	}
	return changeRouting(ctx, target, info.Iface, transition)
}

func (m *Mux) commitNativeRunIntent(commit func() error) error {
	var previous *bool
	run := true
	if _, err := m.runIntent.UpdateDesired(engine.KindUsque, func(d *state.Desired) {
		previous, d.Run = d.Run, &run
	}); err != nil {
		return fmt.Errorf("не удалось сохранить намерение запустить WARP: %w", err)
	}
	err := commit()
	if err == nil || (previous != nil && *previous) {
		return err
	}
	if _, restoreErr := m.runIntent.UpdateDesired(engine.KindUsque, func(d *state.Desired) {
		d.Run = previous
	}); restoreErr != nil {
		return errors.Join(err, fmt.Errorf("не удалось восстановить намерение запуска WARP: %w", restoreErr))
	}
	return err
}
