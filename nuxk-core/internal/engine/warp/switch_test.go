package warp

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"

	"nuxk.dev/horizon/core/internal/engine"
)

type fakeEnd struct {
	kind     string
	log      *[]string
	up       bool
	bad      bool
	stuck    bool
	startErr error
	stopErr  error
	probe    engine.Probe
}

func (e *fakeEnd) Kind() engine.Kind { return engine.KindUsque }
func (e *fakeEnd) Info(context.Context) (engine.Info, error) {
	return engine.Info{Running: e.up}, nil
}
func (e *fakeEnd) Start(context.Context) error {
	*e.log = append(*e.log, "start:"+e.kind)
	if e.startErr != nil {
		return e.startErr
	}
	e.up = true
	return nil
}
func (e *fakeEnd) Stop(context.Context) error {
	*e.log = append(*e.log, "stop:"+e.kind)
	if !e.stuck {
		e.up = false
	}
	return e.stopErr
}

func TestSwitchRecoversWhenCandidateNeverStarted(t *testing.T) {
	var log []string
	old := &fakeEnd{kind: "usque", log: &log, up: true}
	next := &fakeEnd{kind: "awg", log: &log, startErr: errors.New("не наш интерфейс"), stopErr: errors.New("не наш интерфейс")}
	err := switchTransport(context.Background(), old, next, switchHooks{
		prepare: func(context.Context) error { return nil },
		restore: func(context.Context) error { return nil },
	})
	if err == nil || !old.up || next.up {
		t.Fatalf("USQUE not restored: %v (%v)", log, err)
	}
}
func (e *fakeEnd) Restart(context.Context) error { return errors.New("unexpected restart") }
func (e *fakeEnd) Probe(context.Context, []string) (engine.Probe, error) {
	*e.log = append(*e.log, "probe:"+e.kind)
	p := e.probe
	p.OK = !e.bad
	return p, nil
}
func (e *fakeEnd) ApplyRouting(context.Context, engine.Routing) error { return nil }

func TestSwitchCommitsAfterProbeAndBinding(t *testing.T) {
	var log []string
	old := &fakeEnd{kind: "usque", log: &log, up: true}
	next := &fakeEnd{kind: "awg", log: &log}
	err := switchTransport(context.Background(), old, next, switchHooks{
		prepare: func(context.Context) error { log = append(log, "prepare"); return nil },
		bind:    func(context.Context) error { log = append(log, "bind"); return nil },
		restore: func(context.Context) error { t.Fatal("unexpected restore"); return nil },
		commit:  func() error { log = append(log, "commit"); return nil },
	})
	want := []string{"prepare", "stop:usque", "start:awg", "probe:awg", "bind", "commit"}
	if err != nil || old.up || !next.up || !reflect.DeepEqual(log, want) {
		t.Fatalf("got %v (%v), want %v", log, err, want)
	}
}

func TestSwitchRestoresProfileBeforeRestart(t *testing.T) {
	var log []string
	e := &fakeEnd{kind: "awg", log: &log, up: true, bad: true}
	err := switchTransport(context.Background(), e, e, switchHooks{
		prepare: func(context.Context) error { return nil },
		stage:   func() error { log = append(log, "profile:new"); return nil },
		unstage: func() error { log = append(log, "profile:old"); return nil },
		bind:    func(context.Context) error { return nil },
		restore: func(context.Context) error { return nil },
		commit:  func() error { return nil },
	})
	want := []string{"stop:awg", "profile:new", "start:awg", "probe:awg", "stop:awg", "profile:old", "start:awg"}
	if err == nil || !e.up || !reflect.DeepEqual(log, want) {
		t.Fatalf("got %v (%v), want %v", log, err, want)
	}
}

func TestSwitchRollsBackOnFailedProbeOrCommit(t *testing.T) {
	for _, step := range []string{"probe", "probe with native internet off", "commit"} {
		t.Run(step, func(t *testing.T) {
			var log []string
			old := &fakeEnd{kind: "usque", log: &log, up: true}
			next := &fakeEnd{kind: "awg", log: &log, bad: step != "commit"}
			if step == "probe with native internet off" {
				next.probe = engine.Probe{Reason: "no-response", Detail: map[string]string{"native_global": "false"}}
			}
			err := switchTransport(context.Background(), old, next, switchHooks{
				prepare: func(context.Context) error { return nil },
				bind:    func(context.Context) error { return nil },
				restore: func(ctx context.Context) error {
					if next.up || !old.up || ctx.Err() != nil {
						t.Fatal("restoring routes before restoring old engine")
					}
					log = append(log, "restore")
					return nil
				},
				commit: func() error {
					if step != "commit" {
						t.Fatal("commit after failed probe")
					}
					return errors.New("read-only flash")
				},
			})
			want := []string{"stop:usque", "start:awg", "probe:awg", "stop:awg", "start:usque", "restore"}
			if err == nil || !reflect.DeepEqual(log, want) {
				t.Fatalf("got %v (%v), want %v", log, err, want)
			}
			if step == "probe with native internet off" &&
				(!strings.Contains(err.Error(), "no-response") || !strings.Contains(err.Error(), "«Использовать для выхода в интернет» снят")) {
				t.Fatalf("probe failure did not report the separate native setting: %v", err)
			}
		})
	}
}

func TestSwitchLeavesOldEngineRunningOnRejectedPreflight(t *testing.T) {
	var log []string
	old := &fakeEnd{kind: "usque", log: &log, up: true}
	next := &fakeEnd{kind: "awg", log: &log}
	err := switchTransport(context.Background(), old, next, switchHooks{
		prepare: func(context.Context) error { return errors.New("RCI POST: HTTP 403") },
	})
	if err == nil || !old.up || next.up || len(log) != 0 {
		t.Fatalf("preflight rejection changed the engines: %v (%v)", log, err)
	}
}

func TestSwitchRefusesSecondEngineWhenFirstStopDidNotTakeEffect(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Millisecond)
	defer cancel()
	var log []string
	old := &fakeEnd{kind: "usque", log: &log, up: true, stuck: true}
	next := &fakeEnd{kind: "awg", log: &log}
	err := switchTransport(ctx, old, next, switchHooks{
		prepare: func(context.Context) error { return nil },
		restore: func(context.Context) error { return nil },
	})
	if err == nil || !old.up || next.up || !reflect.DeepEqual(log, []string{"stop:usque"}) {
		t.Fatalf("expected only an attempted stop: %v (%v)", log, err)
	}
}
