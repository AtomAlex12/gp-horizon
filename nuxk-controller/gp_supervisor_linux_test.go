package main

import (
	_ "embed"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

//go:embed plugins/gp/check-state.py
var gpSchemaGuard []byte

func gpTestSupervisor(t *testing.T, busy bool) (*Supervisor, *pluginProc) {
	return gpTestSupervisorStatus(t, func() bool { return busy }, true, nil)
}

func gpTestSupervisorStatus(t *testing.T, busy func() bool, capability bool, health http.HandlerFunc) (*Supervisor, *pluginProc) {
	t.Helper()
	mux := http.NewServeMux()
	if health != nil {
		mux.HandleFunc("GET /api/health", health)
	}
	mux.HandleFunc("POST /api/v2/access/authentication", func(w http.ResponseWriter, r *http.Request) {
		var v map[string]string
		json.NewDecoder(r.Body).Decode(&v)
		if v["password"] != "stored-gp-secret" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.Write([]byte(`{"bearer_token":"accepted","expires_at":"2099-01-01T00:00:00Z"}`))
	})
	mux.HandleFunc("GET /api/v2/service/status", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer accepted" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if r.ContentLength != 0 {
			w.WriteHeader(http.StatusUnprocessableEntity)
			return
		}
		json.NewEncoder(w).Encode(map[string]any{
			"api_version": "2", "core_version": "0.5.0", "storage": "ready", "busy": busy(),
			"backup_restore_idempotency": capability,
		})
	})
	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)
	p := &pluginProc{
		m:  &Manifest{Name: "gp", DefaultVersion: "v0.5.0-alpha.5", Listen: strings.TrimPrefix(server.URL, "http://"), Health: "/api/health", dir: t.TempDir()},
		st: PluginState{Version: "v0.5.0-alpha.4", Enabled: true}, phase: "running",
	}
	s := &Supervisor{DataDir: t.TempDir(), HealthTimeout: 100 * time.Millisecond, procs: map[string]*pluginProc{"gp": p}, http: server.Client()}
	st, _ := OpenStore(s.DataDir)
	if err := st.SetPluginSecret("gp", "stored-gp-secret"); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(s.pluginDir("gp"), "versions"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(p.m.dir, "check-state.py"), gpSchemaGuard, 0o644); err != nil {
		t.Fatal(err)
	}
	return s, p
}

func TestGPBusyConflictsBeforeAcceptingInstall(t *testing.T) {
	s, _ := gpTestSupervisor(t, true)
	for _, op := range []string{"install", "restart", "rollback"} {
		resp := s.handle(supReq{Op: op, Name: "gp"})
		if resp.OK || !strings.Contains(resp.Error, "занят") {
			t.Errorf("%s during search: %+v", op, resp)
		}
	}
	if _, err := os.Stat(filepath.Join(s.pluginDir("gp"), "install.log")); !os.IsNotExist(err) {
		t.Fatalf("installer touched the installation log: %v", err)
	}
}

func TestGPProxyLeaseRejectsLifecycleUntilConnectionCloses(t *testing.T) {
	s, _ := gpTestSupervisor(t, false)
	client, server := net.Pipe()
	defer client.Close()
	done := make(chan struct{})
	go func() {
		defer close(done)
		s.handleConn(server)
	}()
	client.SetDeadline(time.Now().Add(time.Second))
	if err := json.NewEncoder(client).Encode(supReq{Op: "gp_lease", Name: "gp"}); err != nil {
		t.Fatal(err)
	}
	var resp supResp
	if err := json.NewDecoder(client).Decode(&resp); err != nil || !resp.OK {
		t.Fatalf("lease: %+v %v", resp, err)
	}
	if got := s.handle(supReq{Op: "install", Name: "gp"}); got.OK || !strings.Contains(got.Error, "занят") {
		t.Errorf("install with live lease: %+v", got)
	}
	client.Close()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("lease not released on close")
	}
	if got := s.handle(supReq{Op: "rollback", Name: "gp"}); !strings.Contains(got.Error, "нет предыдущей версии") {
		t.Fatalf("rollback after lease release: %+v", got)
	}
}

func TestGPReadinessRequiresManagedProcessAndStableCapability(t *testing.T) {
	const stable = "v0.5.0-alpha.5"
	h := http.Header{}
	h.Set("X-GP-Core-Version", "0.5.0")
	h.Set("X-GP-Core-Pid", strconv.Itoa(1490))
	s, p := gpTestSupervisor(t, false)
	if err := s.verifyGPHealth(t.Context(), p, h, stable, 1470); err == nil || !strings.Contains(err.Error(), "PID") {
		t.Fatalf("other listener's health admitted: %v", err)
	}
	if err := s.verifyGPHealth(t.Context(), p, h, stable, 1490); err != nil {
		t.Fatalf("managed stable listener: %v", err)
	}
	s, p = gpTestSupervisorStatus(t, func() bool { return false }, false, nil)
	if err := s.verifyGPHealth(t.Context(), p, h, stable, 1490); err == nil || !strings.Contains(err.Error(), "возможности сборки") {
		t.Fatalf("older build with the same version admitted: %v", err)
	}
}

func seedGPDB(t *testing.T, s *Supervisor, schema string) string {
	t.Helper()
	db := filepath.Join(s.pluginDir("gp"), "data", "state-api2", "strategy-finder", "state.sqlite3")
	if err := os.MkdirAll(filepath.Dir(db), 0o755); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("/usr/bin/python3", "-c", `import sqlite3, sys
with sqlite3.connect(sys.argv[1]) as db:
    db.execute("create table meta (key text primary key, value text)")
    db.execute("insert into meta values ('schema_version', ?)", (sys.argv[2],))
    db.execute("create table marker (value text)")
    db.execute("insert into marker values ('keep this row')")
`, db, schema)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("seed sqlite: %v %s", err, out)
	}
	return db
}

func setGPLayout(t *testing.T, s *Supervisor, p *pluginProc, st PluginState, current string) {
	t.Helper()
	for _, ref := range []string{st.Version, st.Previous, current} {
		if ref != "" {
			if err := os.MkdirAll(filepath.Join(s.pluginDir("gp"), "versions", ref), 0o755); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := s.writeState("gp", st); err != nil {
		t.Fatal(err)
	}
	if err := s.point("gp", current); err != nil {
		t.Fatal(err)
	}
	p.st = st
}

func TestGPRecoveryRepointsBeforeStartingAndRespectsInitializationIntent(t *testing.T) {
	for _, tc := range []struct {
		name, marker, schema string
		allowed              bool
	}{
		{"first-install-pending", "fresh", "", true},
		{"installed-database-missing", "", "", false},
		{"migrated-database-with-pending-marker", "fresh", "13", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const stable = "v0.5.0-alpha.5"
			const old = "v0.5.0-alpha.4"
			s, p := gpTestSupervisor(t, false)
			st := PluginState{Version: stable, Previous: old, Enabled: true, GPInitializing: tc.marker}
			setGPLayout(t, s, p, st, old)
			if tc.schema != "" {
				seedGPDB(t, s, tc.schema)
			}
			err := s.recoverGP(p, nil)
			if (err == nil) != tc.allowed {
				t.Fatalf("recovery allowed=%v: %v", tc.allowed, err)
			}
			want := filepath.Join("versions", old)
			if tc.allowed {
				want = filepath.Join("versions", stable)
			}
			got, err := os.Readlink(filepath.Join(s.pluginDir("gp"), "current"))
			if err != nil || got != want {
				t.Fatalf("current: %q want %q (%v)", got, want, err)
			}
		})
	}
}

func TestGPStableReadinessClearsDurableInitializationIntent(t *testing.T) {
	const stable = "v0.5.0-alpha.5"
	const pid = 1490
	health := func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-GP-Core-Version", "0.5.0")
		w.Header().Set("X-GP-Core-Pid", strconv.Itoa(pid))
		w.WriteHeader(http.StatusOK)
	}
	s, p := gpTestSupervisorStatus(t, func() bool { return false }, true, health)
	s.HealthTimeout = time.Second
	p.phase = "starting"
	setGPLayout(t, s, p, PluginState{Version: stable, Enabled: true, GPInitializing: "fresh"}, stable)
	seedGPDB(t, s, "13")
	s.watchHealth(t.Context(), p, stable, pid)
	st, err := s.readState("gp")
	if err != nil || st.GPInitializing != "" || p.phase != "running" || p.upVersion != stable {
		t.Fatalf("authentic readiness did not persist: %+v %s %v", st, p.phase, err)
	}
}

func TestGPRecoveredReadinessRefreshesRollbackAvailability(t *testing.T) {
	const stable = "v0.5.0-alpha.5"
	const old = "v0.5.0-alpha.4"
	const pid = 1490
	health := func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-GP-Core-Version", "0.5.0")
		w.Header().Set("X-GP-Core-Pid", strconv.Itoa(pid))
		w.WriteHeader(http.StatusOK)
	}
	s, p := gpTestSupervisorStatus(t, func() bool { return false }, true, health)
	s.HealthTimeout = time.Second
	p.phase = "starting"
	setGPLayout(t, s, p, PluginState{Version: stable, Previous: old, Enabled: true}, stable)
	db := seedGPDB(t, s, "12")
	if err := s.recoverGP(p, nil); err != nil || s.list()[0].Previous != old {
		t.Fatalf("recovering v12 with compatible prior version: %v", err)
	}
	cmd := exec.Command("/usr/bin/python3", "-c", `import sqlite3,sys
with sqlite3.connect(sys.argv[1]) as db:
    db.execute("update meta set value=13 where key='schema_version'")
`, db)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("migrate test database: %v %s", err, out)
	}
	s.watchHealth(t.Context(), p, stable, pid)
	if info := s.list()[0]; info.Phase != "running" || info.Previous != "" || !strings.Contains(info.RollbackBlocked, "схема 13") {
		t.Fatalf("v13 readiness offered stale rollback: %+v", info)
	}
}

func TestGPRecoveredUnreadyStartupPermitsRetryAfterTimeout(t *testing.T) {
	const stable = "v0.5.0-alpha.5"
	healthCalled := make(chan struct{}, 1)
	health := func(w http.ResponseWriter, r *http.Request) {
		select {
		case healthCalled <- struct{}{}:
		default:
		}
		w.WriteHeader(http.StatusServiceUnavailable)
	}
	s, p := gpTestSupervisorStatus(t, func() bool { return false }, true, health)
	s.HealthTimeout = time.Second
	setGPLayout(t, s, p, PluginState{Version: stable, Enabled: true}, stable)
	seedGPDB(t, s, "13")
	p.m.Run = []string{"run"}
	bin := filepath.Join(s.pluginDir("gp"), "versions", stable, "run")
	if err := os.WriteFile(bin, []byte("#!/bin/sh\nexec /bin/sleep 60\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	s.mu.Lock()
	s.startLocked(p)
	s.mu.Unlock()
	t.Cleanup(func() { s.stopAndWait(p) })
	select {
	case <-healthCalled:
	case <-time.After(3 * time.Second):
		t.Fatal("candidate never began its readiness checks")
	}
	if err := s.gpIdle(p); err == nil || !strings.Contains(err.Error(), "ещё запускается") {
		t.Fatalf("retry during normal readiness window: %v", err)
	}
	deadline := time.Now().Add(4 * time.Second)
	for time.Now().Before(deadline) {
		info := s.list()[0]
		if info.Phase == "failed" {
			if !strings.Contains(info.LastError, "готовность") || s.gpIdle(p) != nil {
				t.Fatalf("not retryable after readiness timeout: %+v", info)
			}
			return
		}
		time.Sleep(15 * time.Millisecond)
	}
	t.Fatalf("unready recovered process never became retryable: %+v", s.list()[0])
}

func TestGPAutoRestartStopsBeforeLaunchingWhenReadyDatabaseIsMissing(t *testing.T) {
	const stable = "v0.5.0-alpha.5"
	s, p := gpTestSupervisor(t, false)
	setGPLayout(t, s, p, PluginState{Version: stable, Enabled: true}, stable)
	p.m.Run = []string{"run"}
	bin := filepath.Join(s.pluginDir("gp"), "versions", stable, "run")
	if err := os.WriteFile(bin, []byte("#!/bin/sh\ntouch \"$PLUGIN_DIR/launched\"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := s.runOnce(p, make(chan struct{})); err == nil || !strings.Contains(err.Error(), "отсутствует ожидаемая база") {
		t.Fatalf("restart did not detect lost database: %v", err)
	}
	if _, err := os.Stat(filepath.Join(filepath.Dir(bin), "launched")); !os.IsNotExist(err) {
		t.Fatalf("launcher ran despite missing database: %v", err)
	}
}

func TestGPRejectsManualAndAutomaticRollbackAfterMigration(t *testing.T) {
	const stable = "v0.5.0-alpha.5"
	const old = "v0.5.0-alpha.4"
	s, p := gpTestSupervisor(t, false)
	p.phase = "failed"
	st := PluginState{Version: stable, Previous: old, Enabled: true}
	setGPLayout(t, s, p, st, stable)
	db := seedGPDB(t, s, "13")
	before, err := os.ReadFile(db)
	if err != nil {
		t.Fatal(err)
	}
	for _, req := range []supReq{{Op: "install", Name: "gp", Version: old}, {Op: "rollback", Name: "gp"}} {
		got := s.handle(req)
		if got.OK || !strings.Contains(got.Error, "схема 13") {
			t.Errorf("%s got %+v", req.Op, got)
		}
	}
	if err := s.rollback(p, "automatic attempt"); err == nil || !strings.Contains(err.Error(), "схема 13") {
		t.Fatalf("automatic rollback: %v", err)
	}
	got, err := os.Readlink(filepath.Join(s.pluginDir("gp"), "current"))
	if err != nil || got != filepath.Join("versions", stable) {
		t.Fatalf("rollback changed retry target: %q (%v)", got, err)
	}
	if got, err := s.readState("gp"); err != nil || got != st {
		t.Fatalf("rollback changed persisted target: %+v (%v)", got, err)
	}
	row, err := os.ReadFile(db)
	if err != nil || string(row) != string(before) {
		t.Fatalf("rollback changed migrated data: %v", err)
	}
	info := s.list()[0]
	if info.Previous != "" || !strings.Contains(info.RollbackBlocked, "схема 13") {
		t.Fatalf("rollback still offered: %+v", info)
	}
}

func TestGPInstallChecksAgainAfterPreparing(t *testing.T) {
	var busy atomic.Bool
	s, p := gpTestSupervisorStatus(t, busy.Load, true, nil)
	const old = "v0.5.0-alpha.4"
	setGPLayout(t, s, p, PluginState{Version: old, Enabled: true}, old)
	seedGPDB(t, s, "12")
	p.m.Install = "install.sh"
	p.m.Run = []string{"run"}
	if err := os.WriteFile(filepath.Join(p.m.dir, p.m.Install), []byte(`set -eu
touch "$PWD/ready"
for i in $(seq 1 100); do
    if [ -f "$PWD/finish" ]; then
        printf '#!/bin/sh\nexit 1\n' > "$2/run"
        chmod +x "$2/run"
        exit 0
    fi
    sleep .02
done
exit 1
`), 0o644); err != nil {
		t.Fatal(err)
	}
	if got := s.handle(supReq{Op: "install", Name: "gp"}); !got.OK {
		t.Fatalf("install before search: %+v", got)
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		if _, err := os.Stat(filepath.Join(p.m.dir, "ready")); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("install never began preparation")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if p := s.list()[0]; p.Phase != "installing" || !p.RuntimeRunning {
		t.Fatalf("old runtime unavailable during staging: %+v", p)
	}
	if got := s.handle(supReq{Op: "restart", Name: "gp"}); got.OK {
		t.Fatal("restart allowed during preparation")
	}
	busy.Store(true)
	if err := os.WriteFile(filepath.Join(p.m.dir, "finish"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	for {
		info := s.list()[0]
		if info.Phase != "installing" {
			if info.Version != old || info.Phase != "running" || !strings.Contains(info.Notice, "занят") {
				t.Fatalf("late search did not prevent a switch: %+v", info)
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("install did not leave preparation")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestGPFailedStartupAfterMigrationKeepsCompatibleRetry(t *testing.T) {
	const stable = "v0.5.0-alpha.5"
	const old = "v0.5.0-alpha.4"
	var accepting atomic.Bool
	var pidFile string
	health := func(w http.ResponseWriter, r *http.Request) {
		if !accepting.Load() {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		pid, err := os.ReadFile(pidFile)
		if err != nil {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.Header().Set("X-GP-Core-Version", "0.5.0")
		w.Header().Set("X-GP-Core-Pid", strings.TrimSpace(string(pid)))
		w.WriteHeader(http.StatusOK)
	}
	s, p := gpTestSupervisorStatus(t, func() bool { return false }, true, health)
	s.HealthTimeout = 500 * time.Millisecond
	t.Cleanup(func() { s.stopAndWait(p) })
	pidFile = filepath.Join(s.pluginDir("gp"), "data", "candidate.pid")
	setGPLayout(t, s, p, PluginState{Version: old, Enabled: true}, old)
	db := seedGPDB(t, s, "12")
	p.m.Install = "install.sh"
	p.m.Run = []string{"run"}
	recipe := `cat > "$2/run" <<'SH'
#!/bin/sh
set -eu
exec /usr/bin/python3 -c '
import os, sqlite3, sys, time
from pathlib import Path
root = Path(sys.argv[1])
with sqlite3.connect(root / "state-api2/strategy-finder/state.sqlite3") as db:
    db.execute("update meta set value=13 where key=?", ("schema_version",))
(root / "candidate.pid").write_text(str(os.getpid()))
time.sleep(60)
' "$PLUGIN_DATA"
SH
chmod +x "$2/run"`
	if err := os.WriteFile(filepath.Join(p.m.dir, p.m.Install), []byte(recipe), 0o644); err != nil {
		t.Fatal(err)
	}
	startAndWait := func() PluginInfo {
		t.Helper()
		if result := s.handle(supReq{Op: "install", Name: "gp", Version: stable}); !result.OK {
			t.Fatalf("install failed: %+v", result)
		}
		deadline := time.Now().Add(10 * time.Second)
		for time.Now().Before(deadline) {
			if info := s.list()[0]; info.Phase != "installing" {
				return info
			}
			time.Sleep(10 * time.Millisecond)
		}
		t.Fatal("install did not finish")
		return PluginInfo{}
	}
	first := startAndWait()
	if first.Phase != "failed" || first.Version != stable || first.Previous != "" || !strings.Contains(first.Notice, "схема 13") {
		t.Fatalf("failed migration candidate: %+v", first)
	}
	st, err := s.readState("gp")
	link, linkErr := os.Readlink(filepath.Join(s.pluginDir("gp"), "current"))
	if err != nil || linkErr != nil || st.Version != stable || link != filepath.Join("versions", stable) {
		t.Fatalf("failed candidate lost compatible retry: %+v %q (%v %v)", st, link, err, linkErr)
	}
	check := exec.Command("/usr/bin/python3", "-c", `import sqlite3,sys
with sqlite3.connect(sys.argv[1]) as db:
    print(db.execute("select value from meta").fetchone()[0])
    print(db.execute("select value from marker").fetchone()[0])
`, db)
	if out, err := check.CombinedOutput(); err != nil || string(out) != "13\nkeep this row\n" {
		t.Fatalf("migrated data changed: %q (%v)", out, err)
	}
	accepting.Store(true)
	if retry := startAndWait(); retry.Phase != "running" || retry.Version != stable || retry.Notice != "" {
		t.Fatalf("compatible retry didn't become ready: %+v", retry)
	}
}
