// Command nuxk-core is the GP Horizon control daemon.
//
// It owns platform state (the learned domain->mode cache, engine configs,
// settings), supervises the engines (nfqws2, usque, xray) through a single
// adapter contract, drives the routing plane, runs health probes and the
// out-of-band mode auto-discovery, and exposes everything over /api/v1.
//
// The web UI and the engines never talk to each other — only to this daemon.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"time"

	"nuxk.dev/horizon/core/internal/api"
	"nuxk.dev/horizon/core/internal/auth"
	"nuxk.dev/horizon/core/internal/config"
	"nuxk.dev/horizon/core/internal/core"
	"nuxk.dev/horizon/core/internal/dns"
	"nuxk.dev/horizon/core/internal/engine"
	"nuxk.dev/horizon/core/internal/engine/keeneticwg"
	"nuxk.dev/horizon/core/internal/engine/nfqws2"
	"nuxk.dev/horizon/core/internal/engine/usque"
	"nuxk.dev/horizon/core/internal/engine/xray"
	"nuxk.dev/horizon/core/internal/logbuf"
	"nuxk.dev/horizon/core/internal/node"
	"nuxk.dev/horizon/core/internal/plane"
	"nuxk.dev/horizon/core/internal/plane/entware"
	"nuxk.dev/horizon/core/internal/plane/keenetic"
	"nuxk.dev/horizon/core/internal/probe"
	"nuxk.dev/horizon/core/internal/release"
	"nuxk.dev/horizon/core/internal/state"
	"nuxk.dev/horizon/core/internal/suggest"
	"nuxk.dev/horizon/core/internal/update"
	"nuxk.dev/horizon/core/internal/warpscout"
)

// Set by -ldflags at build time (see VERSION at the repo root and the Makefile).
var (
	version = "0.0.0-dev"
	commit  = "unknown"
)

func main() {
	var (
		cfgPath    = flag.String("config", "/opt/etc/nuxk/nuxk.conf", "path to config file")
		listen     = flag.String("listen", "", "override API listen address")
		webRoot    = flag.String("web", "", "dir to serve nuxk-web static build (empty = API only)")
		debug      = flag.Bool("debug", false, "verbose logging")
		showVer    = flag.Bool("version", false, "print version and exit")
		logPath    = flag.String("log", "", "log file, rotated in-process at 512 KiB (empty = stderr)")
		verify     = flag.String("verify", "", "check FILE against FILE.sig, the GP Horizon release signature, and exit (1 = not signed by it)")
		nfqLock    = flag.Bool("nfqws2-lock", false, "run the NFQWS2 adapter under its lifecycle lock")
		cleanup    = flag.Bool("cleanup-horizon", false, "remove the agent's Keenetic settings after stopping the agent")
		restoreDNS = flag.String("restore-dns-port53", "", "restore Horizon rules after a Keenetic firewall-table rebuild")
		restorePPE = flag.Bool("restore-tunnel-ppe", false, "restore Horizon's FastNAT exception after a Keenetic firewall-table rebuild")
		settlePPE  = flag.String("settle-tunnel-ppe", "", "restore and verify the FastNAT exception for a starting tunnel")
	)
	flag.Parse()
	if *nfqLock {
		fmt.Fprintln(os.Stderr, nfqws2.RunLocked(flag.Args()))
		os.Exit(1)
	}
	if *showVer {
		// One machine-readable line — nuxk-lite.sh parses it to decide
		// whether the router's copy needs an upgrade.
		fmt.Printf("nuxk-core %s %s\n", version, commit)
		return
	}
	if *verify != "" {
		// nuxk-lite.sh asks the agent already on the router whether a new
		// release's SHA256SUMS is signed by the release key: exit 0 = it is.
		// (An agent too old to know -verify exits 2 on the unknown flag.)
		k, err := release.VerifyFile(*verify)
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		fmt.Printf("%s %s\n", k.Principal, k.Fingerprint())
		return
	}
	if *cleanup {
		if err := cleanupHorizon(*cfgPath); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		return
	}
	if *restoreDNS != "" {
		if err := restoreDNSFirewall(*cfgPath, *restoreDNS); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		return
	}
	if *restorePPE || *settlePPE != "" {
		if err := restoreTunnelPPE(*cfgPath, *settlePPE); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		return
	}

	dbg := logbuf.NewDebug(*debug) // the panel's «Отладка» switches it for a while
	var logOut io.Writer = os.Stderr
	if *logPath != "" {
		lf, err := logbuf.OpenFile(*logPath, 512<<10)
		if err != nil {
			fmt.Fprintln(os.Stderr, "open log:", err)
			os.Exit(1)
		}
		logOut = lf
	}
	logs := logbuf.NewRing(2000) // GET /api/v1/logs; debug fills it fast
	slog.SetDefault(slog.New(logbuf.NewHandler(logOut, logs, dbg.FileLevel(), dbg)))
	slog.Info("nuxk-core starting", "version", version, "commit", commit)

	cfg, err := config.Load(*cfgPath)
	if err != nil {
		slog.Error("load config", "path", *cfgPath, "err", err)
		os.Exit(1)
	}
	if *listen != "" {
		cfg.Listen = *listen
	}
	if *webRoot != "" {
		cfg.WebRoot = *webRoot
	}
	// Entware keeps its CA bundle under /opt and Go looks in /etc: without
	// this, HTTPS from the router (a 3x-ui subscription) can't be verified
	if os.Getenv("SSL_CERT_FILE") == "" {
		for _, f := range []string{"/opt/etc/ssl/certs/ca-certificates.crt", "/opt/etc/ssl/cert.pem"} {
			if _, err := os.Stat(f); err == nil {
				os.Setenv("SSL_CERT_FILE", f)
				break
			}
		}
	}

	st, err := state.Open(cfg.StateDir)
	if err != nil {
		slog.Error("open state", "dir", cfg.StateDir, "err", err)
		os.Exit(1)
	}

	// Engine registry. An engine is wired only when its init script is
	// configured and present — a box running just usque shouldn't poll two
	// missing scripts every 5s and show two permanently "unknown" cards.
	//   MVP-1: usque   MVP-2: + nfqws2   MVP-3: + xray
	reg := engine.NewRegistry()
	var planeIntent plane.Desired
	if err := st.LoadJSON("plane", &planeIntent); err != nil {
		slog.Warn("warp: не удалось прочитать состояние маршрутизации", "err", err)
	}
	firmwareCtx, cancelFirmware := context.WithTimeout(context.Background(), 5*time.Second)
	firmwareErr := keeneticwg.CheckVersion(firmwareCtx)
	cancelFirmware()
	var scout *warpscout.Service
	var scoutDisabled string
	if firmwareErr == nil {
		scout = warpscout.New(cfg.WarpScoutCommand, filepath.Join(cfg.StateDir, "warpscout"))
		defer func() { _ = scout.Stop() }()
	} else {
		scoutDisabled = "Для WARPScout требуется KeeneticOS 5.2.0 или новее"
	}
	var pendingNativeWarp string
	if firmwareErr == nil && cfg.Plane.Backend == "keenetic" && cfg.Plane.Apply && planeIntent.WarpTransport == plane.WarpAWG && planeIntent.WarpNativeIface == "" {
		if native := keeneticwg.New(cfg.WarpNativeIface, cfg.WarpNativeDevice); native != nil {
			recoverCtx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
			err := adoptManualNativeWarp(recoverCtx, cfg, st, native)
			cancel()
			if err == nil {
				planeIntent.WarpNativeIface = native.NativeInterface()
			} else {
				pendingNativeWarp = native.NativeInterface()
				slog.Warn("warp: не удалось принять штатный маршрут", "err", err)
			}
		}
	}
	warpRuntime := makeWarp(cfg, planeIntent, firmwareErr)
	warpMux := warpRuntime.mux
	var nativeWarp, manualNativeWarp string
	if warpRuntime.native != nil {
		warpMux.ConfigureNativeRunIntent(st)
		nativeWarp = warpRuntime.native.NativeInterface()
		if !warpRuntime.native.Provisionable() {
			manualNativeWarp = nativeWarp
		}
		restore, cancel := context.WithTimeout(context.Background(), 16*time.Second)
		if err := restoreNativeWarpProfile(restore, warpRuntime.native, planeIntent, scout); err != nil {
			slog.Warn("warp: не удалось сверить сохранённый профиль WireGuard Keenetic", "err", err)
		}
		cancel()
	}
	var nfqwsAdapter *nfqws2.Adapter
	for _, w := range []struct {
		kind   engine.Kind
		script string
		mk     func(string) engine.Engine
	}{
		{engine.KindUsque, cfg.Engines.Usque, func(s string) engine.Engine {
			if warpMux != nil {
				return warpMux
			}
			return usque.New(s)
		}},
		{engine.KindNfqws2, cfg.Engines.Nfqws2, func(s string) engine.Engine {
			nfqwsAdapter = nfqws2.New(s)
			return nfqwsAdapter
		}},
		{engine.KindXray, cfg.Engines.Xray, func(s string) engine.Engine { return xray.New(s, strings.ToLower(cfg.Plane.IfaceVless)) }},
	} {
		switch _, err := os.Stat(w.script); {
		case w.script == "":
			slog.Info("engine disabled in config", "engine", w.kind)
		case err != nil:
			slog.Warn("engine script not found, engine not wired", "engine", w.kind, "script", w.script)
		default:
			reg.Add(w.mk(w.script))
			slog.Info("engine wired", "engine", w.kind, "script", w.script)
		}
	}

	hub := core.NewHub(version)

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	ctl := core.NewController(reg, st, hub, version)
	ctl.ConfigurePolling(cfg.Polling())

	// Routing plane: drives the firmware's DNS routing. Off unless configured,
	// plan-only unless PLANE_APPLY=1.
	var pm *plane.Manager
	keeneticAPI := keenetic.New(cfg.Plane.RCI)
	keeneticAPI.ConfigureHorizonRoutePermits(st, manualNativeWarp)
	localKeenetic := runtime.GOOS == "linux" && *cfgPath == "/opt/etc/nuxk/nuxk.conf"
	switch cfg.Plane.Backend {
	case "", "off":
	case "keenetic":
		if localKeenetic {
			keeneticAPI.ConfigureDNSPort53(st, keenetic.DNSPort53Hook, filepath.Join(cfg.StateDir, "dns-port53.lock"))
			keeneticAPI.ConfigureTunnelPPE(st, keenetic.TunnelPPEHook, filepath.Join(cfg.StateDir, "tunnel-ppe.lock"))
		}
		pc := plane.Config{
			WarpNativeIface:       nativeWarp,
			WarpNativeCandidate:   pendingNativeWarp,
			WarpNativeUnavailable: firmwareErr != nil,
			Ifaces:                map[plane.Mode]string{plane.ModeWarp: cfg.Plane.IfaceWarp, plane.ModeVless: cfg.Plane.IfaceVless},
			Apply:                 cfg.Plane.Apply, V6Deny: cfg.Plane.V6Deny, Every: cfg.Plane.Every,
		}
		if _, ok := reg.Get(engine.KindNfqws2); ok {
			// «DPI» list → nfqws2 hostlist, through the controller so it is
			// stored and restored like any other routing change
			pc.Desync = func(ctx context.Context, doms []string) error {
				return ctl.Apply(ctx, engine.KindNfqws2, engine.Routing{Domains: append([]string{}, doms...)})
			}
		}
		router := keeneticAPI
		pm = plane.NewManager(router, st, pc)
		entwareRouting := &entware.Routing{Addr: warpRuntime.addr, RouterDNS: cfg.DNSRouterAddr(),
			Script: engine.Exec{Script: cfg.WarpAWGDriver}, RCI: router, Store: st, CheckPolicy: router.CheckEntwareWarpPolicy}
		pm.CleanupInactiveAWG = func(ctx context.Context) error {
			if fi, err := os.Stat(cfg.WarpAWGDriver); err == nil && fi.Mode().IsRegular() {
				if err := entwareRouting.Script.Action(ctx, "stop-if-owned"); err != nil {
					return err
				}
			}
			return entwareRouting.Set(ctx, nil, false)
		}
		if warpRuntime.userspace {
			pm.AWG = entwareRouting
		}
		if warpMux != nil && nativeWarp != "" {
			warpMux.ConfigureNativeRecovery(pm.CheckNativeWarpOwnership)
			warpMux.ConfigureNativeLifecycle(pm.RunNativeWarpAction)
		}
		ctl.PlaneStatus = func() any { return pm.Status() }
		// nfqws2's probe skips what goes into a tunnel: the person's own
		// routed lists (e.g. «Meta» → Wireguard1) and nuxk's WARP/VLESS
		// groups — once they are applied, not while only planned
		ctl.Tunneled = func() []string {
			s := pm.Status()
			var doms []string
			for _, g := range s.Groups {
				if s.Apply && (g.Mode != plane.ModeWarp || s.WarpRoute == nil) {
					doms = append(doms, g.Domains...)
				}
			}
			if s.Apply && s.WarpRoute != nil && len(s.WarpRoute.Routes) != 0 {
				doms = append(doms, s.WarpRoute.Domains...)
			}
			for _, f := range s.Foreign {
				doms = append(doms, f.Domains...)
			}
			return doms
		}
		slog.Info("routing plane", "backend", "keenetic", "apply", cfg.Plane.Apply, "v6deny", cfg.Plane.V6Deny)
	default:
		slog.Error("unknown PLANE backend", "plane", cfg.Plane.Backend)
		os.Exit(1)
	}
	var devices *api.DeviceScopes
	var restoredDevicePolicy bool
	if nfqwsAdapter != nil {
		scope := nfqwsAdapter.DeviceScope(cfg.Engines.Nfqws2, manualNativeWarp)
		devices = api.NewDeviceScopes(st, keeneticAPI.Clients, scope.Apply)
		if pm != nil {
			addresses := []string{cfg.DNSAddr()}
			if entware.DedicatedAddress(warpRuntime.addr) && warpRuntime.addr != addresses[0] {
				addresses = append(addresses, warpRuntime.addr)
			}
			runtime := &devicePolicyRuntime{
				macs:             keenetic.NewBypassMACs(keeneticAPI.Run),
				checkNFQWS:       scope.CheckHorizon,
				applyNFQWS:       scope.ApplyHorizon,
				checkNativeNFQWS: scope.CheckNativeHorizon,
				adoptNFQWS:       scope.AdoptHorizon,
				checkRoutes: func(ctx context.Context) error {
					intent, err := pm.Desired()
					if err != nil {
						return err
					}
					if intent.WarpTransport == plane.WarpAWG && intent.WarpNativeIface == "" && pm.AWG != nil {
						return errors.New("политика Horizon требует WARP USQUE или нативный WARP: Entware AmneziaWG пока не поддерживает выбранный DNS")
					}
					return keeneticAPI.CheckHorizonRoutePolicy(ctx)
				},
				routePolicy: pm.SetHorizonRoutePolicy,
				bindDNS: func(ctx context.Context, bind bool) error {
					if bind {
						keeneticAPI.RequireHorizonDNSBinding(true)
					}
					if err := keeneticAPI.SetHorizonDNSBinding(ctx, bind, addresses...); err != nil {
						return err
					}
					if !bind {
						keeneticAPI.RequireHorizonDNSBinding(false)
					}
					return nil
				},
				dnsClients: func(ctx context.Context, ids []string) error {
					return keeneticAPI.SetHorizonDNSSelection(ctx, ids, cfg.DNSAddr())
				},
				previousDNS: func(ctx context.Context) ([]string, error) {
					return keeneticAPI.ProtectedHorizonDNSHosts(ctx, cfg.DNSAddr())
				},
				verifyDNS: func(ctx context.Context) error {
					return keeneticAPI.VerifyHorizonDNSBinding(ctx, addresses...)
				},
			}
			devices.ConfigureSelectedHorizon(runtime.Apply, scope.NativeHorizon, runtime.Adopt)
			if cfg.Plane.Apply {
				devices.ConfigureRoutingScope(cfg.HorizonScope, func(ctx context.Context, global bool, change func() error) error {
					if global {
						if err := keeneticAPI.CheckHorizonPolicyRemoval(ctx); err != nil {
							return err
						}
					}
					return keeneticAPI.WithVPNRoutingScope(ctx, st, global, change)
				})
			}
			if saved, err := devices.HasSavedHorizonPolicy(); saved || err != nil {
				keeneticAPI.RequireHorizonDNSBinding(true)
				keeneticAPI.AwaitHorizonRouteScope()
				// Do not start DNS or the routing reconciler before a saved
				// policy has had the chance to rebuild its router-side state.
				restoredDevicePolicy = true
				if err := devices.Restore(ctx); err != nil {
					slog.Warn("не удалось восстановить политику Horizon", "err", err)
				}
			}
			go devices.WatchNativeHorizon(ctx)
		}
	}
	go func() {
		if devices != nil && !restoredDevicePolicy {
			if err := devices.Restore(ctx); err != nil {
				slog.Warn("не удалось восстановить политику устройств", "err", err)
			}
		}
		if pm != nil && localKeenetic {
			go refreshVPNDNS(ctx, keeneticAPI)
			go refreshTunnelPPE(ctx, keeneticAPI, cfg.Plane.Apply)
		}
		if warpMux != nil {
			boot, cancel := context.WithTimeout(ctx, 25*time.Second)
			if err := warpMux.Recover(boot); err != nil {
				slog.Warn("warp: не удалось остановить невыбранный транспорт", "err", err)
			}
			if warpMux.Status().Transport == plane.WarpAWG {
				intent, err := st.LoadDesired(engine.KindUsque)
				if err == nil && warpRuntime.native != nil && intent.Run != nil {
					info, readErr := warpMux.Info(boot)
					err = readErr
					if err == nil && info.Running != *intent.Run {
						action := "stop"
						if *intent.Run {
							action = "start"
						}
						err = ctl.Action(boot, engine.KindUsque, action)
					}
				} else if err == nil && (intent.Run == nil || *intent.Run) {
					err = ctl.Action(boot, engine.KindUsque, "start")
				}
				if err != nil {
					slog.Warn("warp: не удалось восстановить AmneziaWG", "err", err)
				}
			}
			cancel()
		}
		if pm != nil {
			go pm.Run(ctx)
		}
		ctl.Run(ctx)
	}()

	// browser logins; an update from the panel hands them to the next agent
	// (sessions.handoff), so the person who pressed the button stays logged in
	var guard *auth.Guard
	handoff := filepath.Join(cfg.StateDir, "sessions.handoff")
	if cfg.AuthUser != "" {
		guard = auth.New(cfg.AuthUser, cfg.AuthFiles...)
		if n := guard.TakeHandoff(handoff); n > 0 {
			slog.Info("logins kept across the update", "sessions", n)
		}
	}

	var dnsSvc *dns.Service // below; the components ask it about SmartDNS
	uo := update.Options{
		Current: version, Repo: cfg.UpdateRepo, API: cfg.UpdateAPI, Command: cfg.UpdateCommand, Dir: cfg.StateDir,
		BaseURL: cfg.UpdateBaseURL,
		Handoff: func() error {
			if guard == nil {
				return nil
			}
			return guard.Handoff(handoff)
		},
	}
	// components from the panel: a router's, where `nuxk` put them
	if pm != nil {
		uo.Have = func(id string) update.Presence {
			if id == "scout" && scoutDisabled != "" {
				return update.Presence{Cannot: scoutDisabled}
			}
			return presence(id, hub.Get(), dnsSvc, pm, cfg)
		}
	}
	upd := update.New(uo, st)
	go upd.Run(ctx)

	// Protected DNS: a forwarder the router's DNS proxy asks once it's turned
	// on in the panel; DoH through VLESS, then WARP, then straight.
	dopt := dns.Options{
		Listen: cfg.DNSAddr(), RouterDNS: cfg.DNSRouterAddr(),
		Paths: func() []dns.Path { return dnsPaths(hub.Get(), cfg) },
	}
	if pm != nil {
		dopt.Hook = keenetic.DNSHook{B: keeneticAPI}
		dopt.KeepProtectedClients = keeneticAPI.HasProtectedClients
		dopt.RepairClientFirewall = keeneticAPI.RefreshDNSPort53
		// SmartDNS (beta): offered on a router; installed by `nuxk dns`
		if cfg.SmartDNSInit != "" {
			warpUpdates, unsubscribe := hub.Subscribe()
			defer unsubscribe()
			dopt.SmartDNS = &dns.SmartDNSOptions{
				Script: cfg.SmartDNSInit, Dir: cfg.SmartDNSDir,
				WarpIface:   func() string { return warpIface(hub.Get(), cfg) },
				WarpUpdates: warpUpdates,
			}
			if native := warpRuntime.native; native != nil && planeIntent.WarpNativeIface == native.NativeInterface() &&
				native.KernelInterface() == "nwg"+strings.TrimPrefix(native.NativeInterface(), "Wireguard") {
				dopt.SmartDNS.StrictWarpIface = func() string {
					snap := hub.Get()
					if _, seen := snapEngine(snap, engine.KindUsque); !seen {
						status := warpMux.Status()
						if status.Transport == plane.WarpAWG && !status.Pending {
							iface := warmNativeWARPIface(ctx, native, st)
							snap = hub.Get()
							status = warpMux.Status()
							if _, seen := snapEngine(snap, engine.KindUsque); !seen &&
								status.Transport == plane.WarpAWG && !status.Pending {
								return iface
							}
						}
					}
					return warpIface(snap, cfg)
				}
			}
		}
		dopt.Domains = func() []string {
			des, err := pm.Desired()
			if err != nil {
				return nil
			}
			var doms []string
			for _, l := range des.Lists {
				doms = append(doms, l.Domains...)
			}
			return doms
		}
	}
	dnsSvc = dns.New(dopt, st)
	go dnsSvc.Run(ctx)

	// the router's clock against 1.1.1.1's: a wrong one is said aloud
	nd := node.New(cfg.NodeRole, cfg.Plane.RCI, version, commit)
	nd.Clock = node.NewClock()
	go nd.Clock.Run(ctx)

	// Route suggestions: advise only — nothing changes routing on its own. In
	// the background they only measure: an accepted way after acceptance and
	// daily, and (with protected DNS on) one new site from the router's DNS
	// questions every few minutes. Probes use the defaults: 5 tries a way,
	// direct marked past nfqws2 (the provider's path as it is).
	var rt suggest.Router
	if pm != nil {
		rt = pm
	}
	prober := &probe.Prober{Ifaces: map[probe.Via]string{
		probe.ViaVless: strings.ToLower(cfg.Plane.IfaceVless), probe.ViaWarp: strings.ToLower(cfg.Plane.IfaceWarp),
	}}
	if warpMux != nil {
		prober.WarpIface = func() string { return warpMux.KernelInterface(strings.ToLower(cfg.Plane.IfaceWarp)) }
	}
	sg := suggest.New(prober, st, rt, func() bool { _, ok := reg.Get(engine.KindNfqws2); return ok })
	sg.DNS = dnsSvc
	go sg.Run(ctx)

	srv := &http.Server{
		Addr: cfg.Listen,
		Handler: api.NewRouter(api.Deps{
			Keenetic: keeneticAPI, Devices: devices,
			ConfigPath: *cfgPath, PlaneIPv6Deny: cfg.Plane.V6Deny, VPNGlobal: cfg.HorizonScope == config.ScopeGlobal,
			Version: version, Commit: commit, Engines: reg, Hub: hub, Ctl: ctl, Plane: pm, Suggest: sg,
			WebRoot: cfg.WebRoot, Token: cfg.APIToken, Auth: guard, Logs: logs, Debug: dbg,
			Node:   nd,
			Update: upd, DNS: dnsSvc, Warp: warpMux, Life: ctx,
			Scout: scout, ScoutDisabled: scoutDisabled,
		}),
		ReadHeaderTimeout: 5 * time.Second,
		WriteTimeout:      30 * time.Second,
		IdleTimeout:       120 * time.Second,
	}

	errc := make(chan error, 1)
	go func() {
		slog.Info("api listening", "addr", cfg.Listen, "web", cfg.WebRoot != "")
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errc <- err
		}
	}()

	select {
	case err := <-errc:
		slog.Error("server error", "err", err)
		os.Exit(1)
	case <-ctx.Done():
		slog.Info("shutdown signal received")
	}

	shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := srv.Shutdown(shutdownCtx); err != nil {
		slog.Warn("graceful shutdown failed", "err", err)
	}
	slog.Info("nuxk-core stopped")
}

// presence: is a component on the router — an engine the config wires up
// (and its version as the engine reports it), SmartDNS as DNS knows it. A
// tunnel whose Keenetic interface isn't there (the firmware refused it, or
// an Entware ndmc died making it) is installed but broken.
func presence(id string, snap core.Snapshot, d *dns.Service, pm *plane.Manager, cfg config.Config) update.Presence {
	kinds := map[string]engine.Kind{"nfqws2": engine.KindNfqws2, "warp": engine.KindUsque, "vless": engine.KindXray}
	ifaces := map[string]string{"warp": cfg.Plane.IfaceWarp, "vless": cfg.Plane.IfaceVless}
	if k, ok := kinds[id]; ok {
		i, ok := snapEngine(snap, k)
		if !ok {
			return update.Presence{}
		}
		p := update.Presence{Installed: true, Version: snap.Engines[i].Version}
		if id == "warp" && snap.Engines[i].Detail["transport"] == plane.WarpAWG {
			return p
		}
		if want := ifaces[id]; want != "" && pm != nil {
			if exists, known := pm.Interface(want); known && !exists {
				p.Broken = "интерфейса " + want + " в Keenetic нет — туннель не работает"
			}
		}
		return p
	}
	if id == "scout" {
		if warpscout.Available(cfg.WarpScoutCommand, filepath.Join(cfg.StateDir, "warpscout")) {
			return update.Presence{Installed: true}
		}
		if runtime.GOARCH != "arm64" && runtime.GOARCH != "amd64" && runtime.GOARCH != "mipsle" {
			return update.Presence{Cannot: "Подписанная поставка WARPSCOUT доступна для MIPSel, ARM64 и x86-64"}
		}
		_, err := os.Lstat(cfg.WarpScoutCommand)
		if cfg.WarpScoutCommand != "/opt/libexec/nuxk/warpscout" || !os.IsNotExist(err) {
			return update.Presence{Cannot: "Проверьте путь WARP_SCOUT_COMMAND"}
		}
		return update.Presence{}
	}
	if id == "smartdns" {
		var sd *dns.SmartDNSState
		if d != nil {
			sd = d.Status().SmartDNS
		}
		if sd == nil {
			return update.Presence{Cannot: "SmartDNS отключён в nuxk.conf (SMARTDNS_INIT=off)"}
		}
		return update.Presence{Installed: sd.Installed, Version: sd.Version}
	}
	return update.Presence{}
}

// Read the selected native tunnel before the first full engine observation.
// The caller has already matched its saved Keenetic ID to the kernel device.
func warmNativeWARPIface(ctx context.Context, native *keeneticwg.Adapter, store *state.Store) string {
	intent, err := store.LoadDesired(engine.KindUsque)
	if err != nil || (intent.Run != nil && !*intent.Run) || !native.ProfileConfigured() {
		return ""
	}
	iface, err := net.InterfaceByName(native.KernelInterface())
	if err != nil || iface.Flags&net.FlagUp == 0 {
		return ""
	}
	boot, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	info, err := native.Info(boot)
	if err != nil || info.Iface != iface.Name || info.Detail["native_admin_state"] != "up" ||
		!tunnelUp(core.EngineState{Info: info}) {
		return ""
	}
	return iface.Name
}

// warpIface: WARP's interface as the kernel names it (opkgtun0) — usque's
// own report, else the config's — whether or not it's up now: SmartDNS is
// told once and falls back straight while it's down.
func warpIface(snap core.Snapshot, cfg config.Config) string {
	for _, e := range snap.Engines {
		if e.Kind != engine.KindUsque {
			continue
		}
		// SmartDNS bound to a WARP that isn't connected waits out every
		// question before its straight fallback: 1.8 s a name after a reboot,
		// devices asking again, a storm. Straight while WARP is down.
		if !tunnelUp(e) {
			return ""
		}
		if e.Iface != "" {
			return strings.ToLower(e.Iface)
		}
		return strings.ToLower(cfg.Plane.IfaceWarp)
	}
	return "" // not wired, or not seen yet (the agent just started): straight
}

// tunnelUp: the engine runs and its tunnel is connected — or its script
// can't tell. A tunnel that says it's down carries nothing, whatever its
// interface shows.
func tunnelUp(e core.EngineState) bool {
	if !e.Running || e.Health == engine.HealthDown || (e.Health == engine.HealthDegraded && e.Probe != nil && !e.Probe.OK) {
		return false
	}
	switch e.Detail["tunnel_state"] {
	case "", "connected", "unknown":
		return true
	}
	return false
}

func snapEngine(snap core.Snapshot, k engine.Kind) (int, bool) {
	for i, e := range snap.Engines {
		if e.Kind == k {
			return i, true
		}
	}
	return 0, false
}

// dnsPaths: the tunnels DNS can go through right now — VLESS first, then WARP
// — each only while its tunnel is connected and its interface exists.
func dnsPaths(snap core.Snapshot, cfg config.Config) []dns.Path {
	var ps []dns.Path
	for _, w := range []struct {
		kind  engine.Kind
		name  string
		iface string
	}{
		{engine.KindXray, "vless", strings.ToLower(cfg.Plane.IfaceVless)},
		{engine.KindUsque, "warp", strings.ToLower(cfg.Plane.IfaceWarp)},
	} {
		for _, e := range snap.Engines {
			if e.Kind != w.kind || !tunnelUp(e) {
				continue
			}
			iface := w.iface
			if e.Iface != "" {
				iface = e.Iface
			}
			if dns.IfaceUp(iface) {
				ps = append(ps, dns.Path{Name: w.name, Iface: iface})
			}
		}
	}
	return ps
}
