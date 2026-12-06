package warp

import (
	"context"
	"errors"
	"reflect"
	"testing"

	"nuxk.dev/horizon/core/internal/engine"
	"nuxk.dev/horizon/core/internal/plane"
	"nuxk.dev/horizon/core/internal/state"
)

type nativeActionEngine struct{ nativeEnd }

type unconfirmedNativeState struct{ error }

func (unconfirmedNativeState) NativeStateUnconfirmed() bool { return true }

func (e nativeActionEngine) Info(ctx context.Context) (engine.Info, error) {
	info, err := e.fakeEnd.Info(ctx)
	admin := "down"
	if e.up {
		admin = "up"
	}
	info.Detail = map[string]string{"native_admin_state": admin}
	return info, err
}

func (e nativeActionEngine) Restart(ctx context.Context) error {
	if err := e.Stop(ctx); err != nil {
		return err
	}
	return e.Start(ctx)
}

func TestNativeRunActionSavesConfirmedLifecycleOnly(t *testing.T) {
	for _, tc := range []struct {
		name, action string
		before       bool
		fail         bool
		want         []string
	}{
		{name: "start", action: "start", want: []string{"intent", "start:native", "save"}},
		{name: "stop", action: "stop", before: true, want: []string{"intent", "stop:native", "save"}},
		{name: "restart", action: "restart", before: true, want: []string{"intent", "stop:native", "start:native", "save"}},
		{name: "failed restart", action: "restart", before: true, fail: true, want: []string{"intent", "stop:native", "start:native"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var log []string
			native := nativeActionEngine{nativeEnd{&fakeEnd{kind: "native", log: &log, up: tc.before}}}
			if tc.fail {
				native.startErr = errors.New("start failed")
			}
			m := New(&fakeEnd{kind: "usque", log: &log}, native, plane.WarpAWG)
			m.ConfigureNativeRecovery(func(context.Context) error { return nil })
			m.ConfigureNativeLifecycle(func(ctx context.Context, action func(context.Context) (bool, error)) error {
				save, err := action(ctx)
				if err == nil && save {
					log = append(log, "save")
				}
				return err
			})
			err := m.RunAction(t.Context(), tc.action, func() error {
				log = append(log, "intent")
				return nil
			})
			if (err != nil) != tc.fail || !reflect.DeepEqual(log, tc.want) {
				t.Fatalf("got %v, err=%v, want %v", log, err, tc.want)
			}
		})
	}
}

func TestNativeReconcileAdoptsManualToggleWithoutWritingKeenetic(t *testing.T) {
	var log []string
	store, err := state.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	run := true
	if _, err := store.UpdateDesired(engine.KindUsque, func(d *state.Desired) { d.Run = &run }); err != nil {
		t.Fatal(err)
	}
	native := nativeActionEngine{nativeEnd{&fakeEnd{kind: "native", log: &log}}}
	m := New(&fakeEnd{kind: "usque", log: &log}, native, plane.WarpAWG)
	m.ConfigureNativeRunIntent(store)
	for _, enabled := range []bool{false, true} {
		native.up = enabled
		// The controller requests the old, opposite intent on mismatch.
		action := "start"
		if enabled {
			action = "stop"
		}
		if err := m.RunAction(t.Context(), action, nil); err != nil {
			t.Fatal(err)
		}
		d, err := store.LoadDesired(engine.KindUsque)
		if err != nil || d.Run == nil || *d.Run != enabled || len(log) != 0 {
			t.Fatalf("manual toggle reverted: enabled=%v, run=%v, commands=%v, err=%v", enabled, d.Run, log, err)
		}
	}
}

func TestNativeRunRetriesAfterOwnershipCheckTemporarilyFails(t *testing.T) {
	var log []string
	store, err := state.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	native := nativeActionEngine{nativeEnd{&fakeEnd{kind: "native", log: &log}}}
	m := New(&fakeEnd{kind: "usque", log: &log}, native, plane.WarpAWG)
	m.ConfigureNativeRunIntent(store)
	unavailable := errors.New("Keenetic temporarily unavailable")
	checkErr := unavailable
	m.ConfigureNativeRecovery(func(context.Context) error { return checkErr })
	run := true
	err = m.RunAction(t.Context(), "start", func() error {
		_, err := store.UpdateDesired(engine.KindUsque, func(d *state.Desired) { d.Run = &run })
		return err
	})
	if !errors.Is(err, unavailable) || len(log) != 0 {
		t.Fatalf("start ran without ownership verification: commands=%v, err=%v", log, err)
	}
	checkErr = nil
	if err := m.Start(t.Context()); err != nil {
		t.Fatal(err)
	}
	intent, err := store.LoadDesired(engine.KindUsque)
	if err != nil || intent.Run == nil || !*intent.Run || !native.up || !reflect.DeepEqual(log, []string{"start:native"}) {
		t.Fatalf("explicit start was not retried: intent=%+v, running=%v, commands=%v, err=%v", intent, native.up, log, err)
	}
}

func TestNativeRunRetryEndsWhenKeeneticReachesRequestedState(t *testing.T) {
	var log []string
	store, err := state.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	failed := errors.New("start failed")
	native := nativeActionEngine{nativeEnd{&fakeEnd{kind: "native", startErr: failed, log: &log}}}
	m := New(&fakeEnd{kind: "usque", log: &log}, native, plane.WarpAWG)
	m.ConfigureNativeRunIntent(store)
	run := true
	err = m.RunAction(t.Context(), "start", func() error {
		_, err := store.UpdateDesired(engine.KindUsque, func(d *state.Desired) { d.Run = &run })
		return err
	})
	if !errors.Is(err, failed) {
		t.Fatalf("invalid setup: start error=%v", err)
	}
	native.startErr = nil
	native.up = true
	if info, err := m.Info(t.Context()); err != nil || !info.Running {
		t.Fatalf("could not observe manual start: info=%+v, err=%v", info, err)
	}
	native.up = false
	if err := m.Start(t.Context()); err != nil {
		t.Fatal(err)
	}
	intent, err := store.LoadDesired(engine.KindUsque)
	if err != nil || intent.Run == nil || *intent.Run || native.up || !reflect.DeepEqual(log, []string{"start:native"}) {
		t.Fatalf("completed retry overrode manual stop: intent=%+v, running=%v, commands=%v, err=%v", intent, native.up, log, err)
	}
}

func TestNativeSaveWaitsForReadbackOfAnAcceptedCommand(t *testing.T) {
	for _, accepted := range []bool{false, true} {
		var log []string
		store, err := state.Open(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		readErr := errors.New("Keenetic temporarily unavailable")
		startErr := error(readErr)
		if accepted {
			startErr = unconfirmedNativeState{readErr}
		}
		native := nativeActionEngine{nativeEnd{&fakeEnd{kind: "native", startErr: startErr, log: &log}}}
		m := New(&fakeEnd{kind: "usque", log: &log}, native, plane.WarpAWG)
		m.ConfigureNativeRunIntent(store)
		saves := 0
		m.ConfigureNativeLifecycle(func(ctx context.Context, action func(context.Context) (bool, error)) error {
			save, err := action(ctx)
			if err == nil && save {
				saves++
			}
			return err
		})
		run := true
		err = m.RunAction(t.Context(), "start", func() error {
			_, err := store.UpdateDesired(engine.KindUsque, func(d *state.Desired) { d.Run = &run })
			return err
		})
		if err != startErr || saves != 0 {
			t.Fatalf("accepted=%v: saved before confirmation or lost error: saves=%d, err=%v", accepted, saves, err)
		}
		native.up = true
		for range 2 {
			if info, err := m.Info(t.Context()); err != nil || !info.Running {
				t.Fatalf("accepted=%v: invalid confirmation: info=%+v, err=%v", accepted, info, err)
			}
		}
		want := 0
		if accepted {
			want = 1
		}
		if saves != want || !reflect.DeepEqual(log, []string{"start:native"}) {
			t.Fatalf("accepted=%v: saves=%d, want=%d, commands=%v", accepted, saves, want, log)
		}
	}
}
