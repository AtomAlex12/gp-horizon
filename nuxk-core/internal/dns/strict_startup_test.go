package dns

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestStrictSmartDNSResumeStopsPreviousWANOnApplyFailure(t *testing.T) {
	for _, tc := range []struct {
		name      string
		stopFails bool
	}{
		{name: "confirmed stop retains protected attachment"},
		{name: "unconfirmed stop prevents registration", stopFails: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			wanRunning := true
			hook := &fakeHook{onAtt: func() {
				if wanRunning {
					t.Error("registered a resolver still running with WAN upstreams")
				}
			}}
			s := newStrictStartupService(t, t.TempDir(), hook, SmartDNSOptions{})
			var stops int
			s.sd.runScript = func(_ context.Context, _ string, args ...string) (string, error) {
				switch args[0] {
				case "set-config":
					return "", errors.New("could not write stage")
				case "down":
					stops++
					if tc.stopFails {
						return "", errors.New("could not stop SmartDNS")
					}
					wanRunning = false
				}
				return "", nil
			}

			s.resume()
			s.tick(context.Background())

			if stops == 0 || s.isAttached() == tc.stopFails || hook.count("detach") != 0 {
				t.Fatalf("stop attempts %d, attached %t, hook %q", stops, s.isAttached(), hook.log())
			}
			if tc.stopFails && !strings.Contains(s.Status().Error, "could not stop SmartDNS") {
				t.Fatalf("failed safety action missing from status: %q", s.Status().Error)
			}
		})
	}
}

func TestStrictSmartDNSSwitchStopsPreviousWANWithCancelledRequest(t *testing.T) {
	hook := &fakeHook{}
	s := newStrictStartupService(t, t.TempDir(), hook, SmartDNSOptions{})
	s.set.Via = ViaDirect
	s.attached = true
	wanRunning := true
	s.sd.runScript = func(ctx context.Context, _ string, args ...string) (string, error) {
		if args[0] == "set-config" {
			return "", ctx.Err()
		}
		if args[0] == "down" {
			if err := ctx.Err(); err != nil {
				return "", err
			}
			wanRunning = false
		}
		return "", nil
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	set := s.Settings()
	set.Via = ViaWarp
	if _, err := s.SetSettings(ctx, set); !errors.Is(err, context.Canceled) {
		t.Fatalf("switch error = %v, want context cancellation", err)
	}
	if wanRunning || !s.isAttached() || hook.count("detach") != 0 {
		t.Fatalf("WAN still running %t, DNS attached %t, hook %q", wanRunning, s.isAttached(), hook.log())
	}
}

func TestStrictSmartDNSResumePreservesWarmResolver(t *testing.T) {
	dir := t.TempDir()
	s := newStrictStartupService(t, dir, &fakeHook{}, SmartDNSOptions{
		StrictWarpIface: func() string { return "nwg0" },
	})
	conf := SmartDNSConf{
		Listen: s.o.Listen, Allow: []string{"127.0.0.1"}, Dir: dir,
		Resolvers: Catalog[:1], Cache: true, WarpOnly: true, Iface: "nwg0",
	}.Render()
	var restarts int
	s.sd.runScript = func(_ context.Context, next string, args ...string) (string, error) {
		if args[0] == "set-config" && next != conf {
			restarts++
			conf = next
		}
		return "version test", nil
	}

	s.resume()

	if restarts != 0 || !strings.Contains(conf, "-interface nwg0\n") || !s.isAttached() {
		t.Fatalf("warm resolver restarted %d times, attached %t, config:\n%s", restarts, s.isAttached(), conf)
	}
}

func TestStrictSmartDNSColdStartWaitsClosedAndAppliesOnWarpUpdate(t *testing.T) {
	updates := make(chan struct{}, 1)
	var warpReady atomic.Bool
	hook := &fakeHook{}
	attached := make(chan struct{}, 1)
	hook.onAtt = func() {
		select {
		case attached <- struct{}{}:
		default:
		}
	}
	s := newStrictStartupService(t, t.TempDir(), hook, SmartDNSOptions{
		WarpUpdates: updates,
		WarpIface: func() string {
			if warpReady.Load() {
				return "nwg0"
			}
			return ""
		},
	})
	type application struct {
		config, mode string
	}
	applied := make(chan application, 4)
	runningConf := "server-https https://9.9.9.9/dns-query\n"
	s.sd.runScript = func(_ context.Context, conf string, args ...string) (string, error) {
		if args[0] == "set-config" {
			runningConf = conf
			applied <- application{runningConf, strings.Join(args[1:], " ")}
		}
		return "version test", nil
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		s.Run(ctx)
	}()
	defer func() {
		cancel()
		<-done
	}()

	select {
	case <-attached:
	case <-time.After(2 * time.Second):
		t.Fatal("strict DNS was not attached at startup")
	}
	var outage application
	select {
	case outage = <-applied:
	default:
		t.Fatal("strict DNS was attached while the previous WAN configuration was still running")
	}
	if outage.mode != "warp-only" || !strings.Contains(outage.config, "server 127.0.0.1:1 -exclude-default-group\n") ||
		strings.Contains(outage.config, "server-https") {
		t.Fatalf("startup with no WARP allowed an upstream outside the tunnel: %+v", outage)
	}

	warpReady.Store(true)
	updates <- struct{}{}
	select {
	case recovered := <-applied:
		if recovered.mode != "warp-only" || !strings.Contains(recovered.config, "-interface nwg0\n") ||
			strings.Contains(recovered.config, "-fallback") || strings.Contains(recovered.config, "server 127.0.0.1:1") {
			t.Fatalf("unexpected recovered upstreams: %+v", recovered)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("strict SmartDNS waited for its regular health check after WARP became ready")
	}
	if !s.isAttached() || hook.count("detach") != 0 {
		t.Fatalf("protected DNS attachment changed: %q", hook.log())
	}
}

func newStrictStartupService(t *testing.T, dir string, hook Hook, smart SmartDNSOptions) *Service {
	t.Helper()
	smart.Dir = dir
	smart.Script = filepath.Join(dir, "installed")
	if err := os.WriteFile(smart.Script, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	s := New(Options{Hook: hook, Resolvers: Catalog[:1], SmartDNS: &smart}, nil)
	s.set = Settings{Enabled: true, Engine: EngineSmartDNS, Via: ViaWarp, Cache: true, Resolvers: []string{Catalog[0].ID}}
	return s
}
