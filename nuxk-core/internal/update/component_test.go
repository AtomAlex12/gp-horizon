package update

import (
	"errors"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"nuxk.dev/horizon/core/internal/logbuf"
)

// fakeAdd stands for `nuxk warp|vless|dns|nfqws2 --yes`: reports the way
// nuxk-lite.sh does, the task the agent named included.
const fakeAdd = `#!/bin/sh
[ "$2" = "--yes" ] || exit 9
case "$1" in scout) [ "$NUXK_VERSION" = "0.5.0" ] || exit 10 ;; esac
echo "▸ $1"
{ echo "state done"; echo "pid $$"; echo "started $NUXK_STARTED"; echo "task $NUXK_TASK"; echo "at $(date +%s)"; echo "message $1 установлен "; } >"$NUXK_STATUS.tmp" && mv "$NUXK_STATUS.tmp" "$NUXK_STATUS"
`

func componentUpdater(t *testing.T, have map[string]Presence) *Updater {
	t.Helper()
	cmd := filepath.Join(t.TempDir(), "nuxk")
	if err := os.WriteFile(cmd, []byte(fakeAdd), 0o755); err != nil {
		t.Fatal(err)
	}
	return New(Options{Current: "0.5.0", Command: cmd, Dir: t.TempDir(),
		Have: func(id string) Presence { return have[id] }}, memStore{})
}

func item(c Components, id string) Component {
	for _, it := range c.Items {
		if it.ID == id {
			return it
		}
	}
	return Component{}
}

func TestComponents(t *testing.T) {
	u := componentUpdater(t, map[string]Presence{
		"nfqws2":   {Installed: true, Version: "1.3.1"},
		"smartdns": {Cannot: "SmartDNS отключён"},
	})
	c := u.Components()
	if len(c.Items) != 5 || c.Run != nil {
		t.Fatalf("%+v", c)
	}
	if n := item(c, "nfqws2"); !n.Installed || n.Version != "1.3.1" || n.CanInstall || n.Cannot != "" {
		t.Fatalf("installed: %+v", n)
	}
	if w := item(c, "warp"); w.Installed || !w.CanInstall || w.Confirm == "" || w.Name == "" {
		t.Fatalf("addable: %+v", w)
	}
	if s := item(c, "smartdns"); s.CanInstall || s.Cannot != "SmartDNS отключён" {
		t.Fatalf("not here: %+v", s)
	}
	// installed, but broken (WARP without its interface): offered again
	u.o.Have = func(id string) Presence {
		if id == "warp" {
			return Presence{Installed: true, Broken: "интерфейса OpkgTun0 в Keenetic нет"}
		}
		return Presence{}
	}
	if w := item(u.Components(), "warp"); !w.Installed || !w.CanInstall || w.Broken == "" {
		t.Fatalf("broken: %+v", w)
	}
	// not a router: nothing from the panel
	u.o.Have = nil
	if w := item(u.Components(), "warp"); w.CanInstall || w.Cannot == "" {
		t.Fatalf("no Have: %+v", w)
	}
}

// waitRun: the install from the panel is over
func waitRun(t *testing.T, u *Updater) {
	t.Helper()
	for i := 0; i < 200; i++ {
		if r := u.Components().Run; r != nil && r.State != "running" {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatal("the install didn't finish")
}

func TestInstall(t *testing.T) {
	if _, err := exec.LookPath("sh"); err != nil {
		t.Skip("no sh")
	}
	u := componentUpdater(t, map[string]Presence{"nfqws2": {Installed: true}, "warp": {Installed: true, Broken: "нет интерфейса"}})
	t.Setenv("NUXK_BASE_URL", "http://mirror-long-gone:8099") // the installer's, left in the agent
	if _, err := u.Install("tor"); !errors.Is(err, ErrUnknownComponent) {
		t.Fatalf("unknown: %v", err)
	}
	if _, err := u.Install("nfqws2"); !errors.Is(err, ErrInstalled) {
		t.Fatalf("installed: %v", err)
	}
	if c, err := u.Install("warp"); err != nil || c.Run == nil || c.Run.Task != "warp" { // broken: installed again
		t.Fatalf("broken: %v", err)
	}
	waitRun(t, u)
	c, err := u.Install("vless")
	if err != nil || c.Run == nil || c.Run.Task != "vless" {
		t.Fatalf("start: %v %+v", err, c.Run)
	}
	deadline := time.Now().Add(10 * time.Second)
	for c.Run.State != "done" && time.Now().Before(deadline) {
		time.Sleep(50 * time.Millisecond)
		c = u.Components()
	}
	if r := c.Run; r.State != "done" || r.Task != "vless" || r.Message != "vless установлен" || len(r.Log) != 1 || r.Log[0] != "▸ vless" {
		t.Fatalf("run: %+v", r)
	}
	// the update's own report stays apart
	if u.Status().Run != nil {
		t.Fatal("a component install shows up as an update")
	}
}

// One run at a time: an update going blocks an install, and the other way.
func TestInstallAndUpdateTakeTurns(t *testing.T) {
	u := componentUpdater(t, nil)
	now := strconv.FormatInt(time.Now().Unix(), 10)
	u.alive = func(pid int) bool { return pid == 4242 }
	_ = writeFile(u.statusPath(), "state running\nfrom 0.5.0\nto 0.5.1\npid 4242\nstarted 1\nat "+now+"\nmessage Скачиваю\n")
	if _, err := u.Install("warp"); !errors.Is(err, ErrBusy) {
		t.Fatalf("install during an update: %v", err)
	}
	if w := item(u.Components(), "warp"); w.CanInstall || w.Cannot == "" {
		t.Fatalf("shown as addable during an update: %+v", w)
	}
	_ = os.Remove(u.statusPath())
	_ = writeFile(filepath.Join(u.o.Dir, componentStatus), "state running\ntask warp\npid 4242\nstarted 1\nat "+now+"\nmessage Ставлю WARP\n")
	u.latest = &Release{Version: "0.5.1"}
	if _, err := u.Start("0.5.1"); !errors.Is(err, ErrBusy) {
		t.Fatalf("update during an install: %v", err)
	}
	// the install's script gone (a reboot): cut short, and the update may go
	u.alive = func(int) bool { return false }
	if r := u.Components().Run; r.State != "interrupted" || r.Task != "warp" {
		t.Fatalf("interrupted: %+v", r)
	}
}

func TestInstallScoutUsesAgentRelease(t *testing.T) {
	if _, err := exec.LookPath("sh"); err != nil {
		t.Skip("no sh")
	}
	t.Setenv("NUXK_VERSION", "stale")
	u := componentUpdater(t, nil)
	u.o.Handoff = func() error { t.Error("package install does not restart the agent"); return nil }
	if scout := item(u.Components(), "scout"); !scout.CanInstall || scout.Installed {
		t.Fatalf("missing package: %+v", scout)
	}
	c, err := u.Install("scout")
	if err != nil || c.Run == nil || c.Run.Task != "scout" {
		t.Fatalf("start: %v, run %+v", err, c.Run)
	}
	waitRun(t, u)
	if r := u.Components().Run; r.State != "done" || r.Task != "scout" || r.Message != "scout установлен" {
		t.Fatalf("run: %+v", r)
	}
}

func TestScoutInstallLogsProcessOutcome(t *testing.T) {
	if _, err := exec.LookPath("sh"); err != nil {
		t.Skip("no sh")
	}
	for _, tc := range []struct {
		name, script, state, message, level string
	}{
		{"success", fakeAdd, "done", "WARPSCOUT: установка завершена", "info"},
		{"exit failure", strings.Replace(fakeAdd, "state done", "state failed", 1) +
			"echo fixture-token >&2\nexit 7\n", "failed", "WARPSCOUT: установка завершилась с ошибкой", "warn"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			u := componentUpdater(t, nil)
			if err := os.WriteFile(u.o.Command, []byte(tc.script), 0o755); err != nil {
				t.Fatal(err)
			}
			logs := scoutInstallLogRing(t)
			if _, err := u.Install("scout"); err != nil {
				t.Fatal(err)
			}
			waitRun(t, u)
			for deadline := time.Now().Add(time.Second); len(logs.Since(0, 10)) < 2 && time.Now().Before(deadline); {
				time.Sleep(5 * time.Millisecond)
			}
			for range 3 {
				if r := u.Components().Run; r.State != tc.state || r.Task != "scout" {
					t.Fatalf("unexpected component run: %+v", r)
				}
			}
			entries := logs.Since(0, 10)
			if len(entries) != 2 || entries[0].Msg != "WARPSCOUT: установка запущена" || entries[0].Level != "info" ||
				entries[1].Msg != tc.message || entries[1].Level != tc.level ||
				entries[0].Attrs != "component=warpscout" || entries[1].Attrs != "component=warpscout" {
				t.Fatalf("expected safe start and process outcome in the common log, got %+v", entries)
			}
		})
	}
}

func TestScoutInstallLogsFailureToLaunch(t *testing.T) {
	u := componentUpdater(t, nil)
	u.o.Dir = u.o.Command // a regular file cannot hold the updater's files
	logs := scoutInstallLogRing(t)
	if _, err := u.Install("scout"); err == nil {
		t.Fatal("installation unexpectedly started")
	}
	entries := logs.Since(0, 10)
	if len(entries) != 1 || entries[0].Msg != "WARPSCOUT: не удалось запустить установку" ||
		entries[0].Level != "warn" || entries[0].Attrs != "component=warpscout" {
		t.Fatalf("expected safe launch failure in the common log, got %+v", entries)
	}
}

func scoutInstallLogRing(t *testing.T) *logbuf.Ring {
	t.Helper()
	logs := logbuf.NewRing(10)
	previous := slog.Default()
	slog.SetDefault(slog.New(logbuf.NewHandler(io.Discard, logs, slog.LevelInfo, slog.LevelInfo)))
	t.Cleanup(func() { slog.SetDefault(previous) })
	return logs
}
