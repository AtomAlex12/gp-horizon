package core

import (
	"context"
	"testing"
	"time"

	"nuxk.dev/horizon/core/internal/engine"
	"nuxk.dev/horizon/core/internal/engine/warp"
	"nuxk.dev/horizon/core/internal/plane"
	"nuxk.dev/horizon/core/internal/state"
)

type warpStatusEngine struct {
	*fakeEngine
	generation string
}

func (e warpStatusEngine) Info(context.Context) (engine.Info, error) {
	return engine.Info{Kind: engine.KindUsque, Running: true, Health: engine.HealthUnknown,
		Detail: map[string]string{"transport": "amneziawg", "warp_generation": e.generation}}, nil
}

func TestConvergeDoesNotStopWARPWhileProfileIsChanging(t *testing.T) {
	transport := &warpStatusEngine{fakeEngine: &fakeEngine{kind: engine.KindUsque}}
	c, store := newTestController(t, transport)
	wantRun := false
	if _, err := store.UpdateDesired(engine.KindUsque, func(d *state.Desired) { d.Run = &wantRun }); err != nil {
		t.Fatal(err)
	}
	c.tick(t.Context(), false)
	if calls := transport.count("stop"); calls != 0 {
		t.Fatalf("stop calls during transition: %d", calls)
	}
	transport.generation = "1"
	c.tick(t.Context(), false)
	if calls := transport.count("stop"); calls != 1 {
		t.Fatalf("stop calls after transition: %d, want 1", calls)
	}
}

func TestRegisteredWARPActionKeepsRunIntentWithLifecycle(t *testing.T) {
	native := &fakeEngine{kind: engine.KindUsque, running: true}
	mux := warp.New(&fakeEngine{kind: engine.KindUsque}, native, plane.WarpAWG)
	c, store := newTestController(t, mux)
	registered, _ := c.Reg.Get(engine.KindUsque)
	if _, ok := registered.(engine.RunIntentAction); !ok {
		t.Fatal("engine guard hid WARP's run intent action")
	}
	if err := c.Action(t.Context(), engine.KindUsque, "stop"); err != nil {
		t.Fatal(err)
	}
	intent, err := store.LoadDesired(engine.KindUsque)
	if err != nil || intent.Run == nil || *intent.Run || native.count("stop") != 1 {
		t.Fatalf("stop intent or lifecycle not applied: intent=%+v calls=%v err=%v", intent, native.calls, err)
	}
}

type nativeWARPStatusEngine struct{ *fakeEngine }

func (e nativeWARPStatusEngine) NativeInterface() string { return "Wireguard0" }

func (e nativeWARPStatusEngine) Info(ctx context.Context) (engine.Info, error) {
	info, err := e.fakeEngine.Info(ctx)
	admin := "down"
	if info.Running {
		admin = "up"
	}
	info.Detail = map[string]string{"native_admin_state": admin}
	return info, err
}

func TestWARPReconcilePublishesNativeToggleWithoutUndoingIt(t *testing.T) {
	native := nativeWARPStatusEngine{&fakeEngine{kind: engine.KindUsque, running: true}}
	mux := warp.New(&fakeEngine{kind: engine.KindUsque}, native, plane.WarpAWG)
	c, store := newTestController(t, mux)
	mux.ConfigureNativeRunIntent(store)
	if err := c.Action(t.Context(), engine.KindUsque, "start"); err != nil {
		t.Fatal(err)
	}
	for _, running := range []bool{false, true} {
		native.running = running
		c.tick(t.Context(), false)
		status := c.Hub.Get().Engines[0]
		if status.Running != running || status.WantRun == nil || *status.WantRun != running {
			t.Fatalf("native state=%v, status=%+v", running, status)
		}
		c.tick(t.Context(), false)
	}
	if native.count("stop") != 0 || native.count("start") != 1 {
		t.Fatalf("reconcile changed a native toggle: %v", native.calls)
	}
}

func TestWARPOlderInfoCannotHideNewRunManualProbe(t *testing.T) {
	transport := &warpStatusEngine{fakeEngine: &fakeEngine{kind: engine.KindUsque}, generation: "1"}
	transport.probe = &engine.Probe{Reason: "no-response", Detail: map[string]string{"transport": "amneziawg", "warp_generation": "1"}}
	c, _ := newTestController(t, transport)
	ctx := context.Background()
	c.tick(ctx, true)
	captured, resume, done := make(chan struct{}), make(chan struct{}), make(chan struct{})
	// Hold the reconcile tick after Info released the engine guard, but
	// before delivering the captured generation to the status hub.
	c.PlaneStatus = func() any { close(captured); <-resume; return nil }
	go func() { c.tick(ctx, false); close(done) }()
	<-captured
	transport.generation = "2"
	transport.probe = &engine.Probe{OK: true, Detail: map[string]string{"transport": "amneziawg", "warp_generation": "2"}}
	_, err := c.Probe(ctx, engine.KindUsque)
	close(resume)
	<-done
	if err != nil {
		t.Fatal(err)
	}
	st := c.Hub.Get().Engines[0]
	if st.Detail["warp_generation"] != "2" || st.Probe == nil || !st.Probe.OK || st.Health != engine.HealthOK {
		t.Fatalf("older information overrode the new run: %+v", st)
	}
}

func TestWARPManualProbeReplacesFailedSnapshotImmediately(t *testing.T) {
	current := map[string]string{"transport": "amneziawg", "warp_generation": "2"}
	transport := &fakeEngine{kind: engine.KindUsque, probe: &engine.Probe{Reason: "no-response", Detail: current}}
	c, _ := newTestController(t, &warpStatusEngine{fakeEngine: transport, generation: "2"})
	ctx := context.Background()
	c.tick(ctx, true)
	if previous := c.Hub.Get().Engines[0].Probe; previous == nil || previous.Reason != "no-response" {
		t.Fatalf("missing initial failed probe: %+v", previous)
	}
	transport.probe = &engine.Probe{OK: true, EgressIP: "192.0.2.15", Detail: current}
	if _, err := c.Probe(ctx, engine.KindUsque); err != nil {
		t.Fatal(err)
	}
	st := c.Hub.Get().Engines[0]
	if st.Probe == nil || !st.Probe.OK || st.Probe.Reason != "" || st.Health != engine.HealthOK {
		t.Fatalf("snapshot still has stale probe or health: %+v", st)
	}
}

func TestWARPRunChangeTriggersProbeBeforeNextScheduledCheck(t *testing.T) {
	transport := &warpStatusEngine{fakeEngine: &fakeEngine{kind: engine.KindUsque}, generation: "1"}
	transport.probe = &engine.Probe{Reason: "no-response", Detail: map[string]string{"transport": "amneziawg", "warp_generation": "1"}}
	c, _ := newTestController(t, transport)
	ctx := context.Background()
	c.tick(ctx, true)
	transport.generation = "2"
	transport.probe = &engine.Probe{OK: true, Detail: map[string]string{"transport": "amneziawg", "warp_generation": "2"}}
	c.tick(ctx, false)
	st := c.Hub.Get().Engines[0]
	if st.Health != engine.HealthOK || st.Probe == nil || !st.Probe.OK {
		t.Fatalf("new run still awaits a probe: %+v", st)
	}
}

func TestWARPPreviousGenerationProbeIsNotShown(t *testing.T) {
	now := time.Unix(1000, 0)
	st := EngineState{
		Info: engine.Info{Kind: engine.KindUsque, Running: true, Health: engine.HealthUnknown,
			Detail: map[string]string{"transport": "amneziawg", "warp_generation": "3"}},
		Probe:   &engine.Probe{Reason: "no-response", Detail: map[string]string{"transport": "amneziawg", "warp_generation": "2"}},
		ProbeAt: now.Unix(),
	}
	applyProbeHealth(&st, now)
	if st.Probe != nil || st.ProbeAt != 0 || st.Health != engine.HealthUnknown {
		t.Fatalf("an old tunnel's probe escaped: %+v", st)
	}
}

func TestAWGHealthUsesOnlyCurrentProbe(t *testing.T) {
	now := time.Unix(1000, 0)
	for _, tc := range []struct {
		name      string
		transport string
		age       int64
		ok        bool
		want      engine.Health
	}{
		{"success", "amneziawg", 2, true, engine.HealthOK},
		{"failure", "amneziawg", 2, false, engine.HealthDegraded},
		{"old process", "amneziawg", 25, true, engine.HealthUnknown},
		{"other transport", "usque", 2, true, engine.HealthUnknown},
	} {
		t.Run(tc.name, func(t *testing.T) {
			st := EngineState{
				Info: engine.Info{Kind: engine.KindUsque, Running: true, UptimeSec: 20, Health: engine.HealthUnknown,
					Detail: map[string]string{"transport": "amneziawg"}},
				Probe:   &engine.Probe{OK: tc.ok, Detail: map[string]string{"transport": tc.transport}},
				ProbeAt: now.Unix() - tc.age,
			}
			applyProbeHealth(&st, now)
			if st.Health != tc.want {
				t.Fatalf("health = %s, want %s", st.Health, tc.want)
			}
		})
	}
}
