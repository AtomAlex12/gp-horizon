package warp

import (
	"context"
	"errors"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"nuxk.dev/horizon/core/internal/engine"
	"nuxk.dev/horizon/core/internal/plane"
	"nuxk.dev/horizon/core/internal/state"
)

type nativeProfileEnd struct {
	*nativeEnd
	profile      string
	stageFailure bool
	probeFailure bool
	cancel       context.CancelFunc
}

func (e *nativeProfileEnd) ProfileID() string { return e.profile }

func (e *nativeProfileEnd) Info(ctx context.Context) (engine.Info, error) {
	info, err := e.fakeEnd.Info(ctx)
	info.Iface = "nwg0"
	return info, err
}

func (e *nativeProfileEnd) Probe(ctx context.Context, sites []string) (engine.Probe, error) {
	e.bad = e.probeFailure && e.profile == "candidate"
	return e.fakeEnd.Probe(ctx, sites)
}

func (e *nativeProfileEnd) StageNativeProfile(_ context.Context, id, protocol string, config []byte) (func() error, func() error, error) {
	*e.log = append(*e.log, "snapshot:"+protocol+":"+string(config))
	old := e.profile
	return func() error {
			if e.up {
				return errors.New("profile staged while running")
			}
			e.profile = id
			*e.log = append(*e.log, "stage:"+id)
			if e.stageFailure {
				e.cancel()
				return errors.New("partial write")
			}
			return nil
		}, func() error {
			if e.up {
				return errors.New("profile restored while running")
			}
			e.profile = old
			*e.log = append(*e.log, "restore:"+old)
			return nil
		}, nil
}

type nativeProfileUSQUE struct{ *fakeEnd }

func (e nativeProfileUSQUE) Info(ctx context.Context) (engine.Info, error) {
	info, err := e.fakeEnd.Info(ctx)
	info.Iface = "OpkgTun0"
	return info, err
}

type profilePlaneBackend struct {
	log      *[]string
	observed plane.Observed
}

type profileIntentStore struct {
	*state.Store
	saveErr error
}

func (s profileIntentStore) SaveJSON(name string, v any) error {
	if s.saveErr != nil {
		return s.saveErr
	}
	return s.Store.SaveJSON(name, v)
}

func (*profilePlaneBackend) Name() string { return "test" }

func (b *profilePlaneBackend) Observe(context.Context) (plane.Observed, error) {
	return b.observed, nil
}

func (b *profilePlaneBackend) CheckPost(context.Context) error {
	*b.log = append(*b.log, "prepare")
	return nil
}

func (b *profilePlaneBackend) Apply(ctx context.Context, op plane.Op) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	sameRoute := func(r plane.Route) bool {
		return r.Group == op.Group && r.Interface == op.Interface
	}
	switch op.Kind {
	case plane.OpAddRoute:
		for i, route := range b.observed.Routes {
			if sameRoute(route) {
				b.observed.Routes[i].Auto = !op.Block
				return nil
			}
		}
		b.observed.Routes = append(b.observed.Routes, plane.Route{Group: op.Group, Interface: op.Interface, Auto: !op.Block})
	case plane.OpDelRoute:
		b.observed.Routes = slices.DeleteFunc(b.observed.Routes, sameRoute)
	default:
		return errors.New("unexpected route mutation")
	}
	return nil
}

func TestQueueNativeProfile(t *testing.T) {
	for _, tc := range []struct {
		name, previous, endpoint string
		stageFail, probeFail     bool
		rejectOwnership          bool
		previousDown             bool
		wantLog                  []string
		saveFailure              bool
	}{
		{"apply", plane.WarpUSQUE, "Wireguard0", false, false, false, false,
			[]string{"snapshot:awg:config", "prepare", "stop:usque", "stage:candidate", "start:native", "probe:native"}, false},
		{"apply while USQUE is stopped", plane.WarpUSQUE, "Wireguard0", false, false, false, true,
			[]string{"snapshot:awg:config", "prepare", "stage:candidate", "start:native", "probe:native"}, false},
		{"partial write with cancelled context", plane.WarpUSQUE, "OpkgTun0", true, false, false, false,
			[]string{"snapshot:awg:config", "prepare", "stop:usque", "stage:candidate", "restore:original", "start:usque"}, false},
		{"replace native profile", plane.WarpAWG, "Wireguard0", false, false, false, false,
			[]string{"snapshot:awg:config", "prepare", "stop:native", "stage:candidate", "start:native", "probe:native"}, false},
		{"replace disconnected native profile", plane.WarpAWG, "Wireguard0", false, false, false, true,
			[]string{"snapshot:awg:config", "prepare", "stage:candidate", "start:native", "probe:native"}, false},
		{"restore running native profile after failed probe", plane.WarpAWG, "Wireguard0", false, true, false, false,
			[]string{"snapshot:awg:config", "prepare", "stop:native", "stage:candidate", "start:native", "probe:native", "stop:native", "restore:original", "start:native"}, false},
		{"keep stopped native intent after failed probe", plane.WarpAWG, "Wireguard0", false, true, false, true,
			[]string{"snapshot:awg:config", "prepare", "stage:candidate", "start:native", "probe:native", "stop:native", "restore:original"}, false},
		{"restore running native profile after failed state save", plane.WarpAWG, "Wireguard0", false, false, false, false,
			[]string{"snapshot:awg:config", "prepare", "stop:native", "stage:candidate", "start:native", "probe:native", "stop:native", "restore:original", "start:native"}, true},
		{"keep stopped native intent after failed state save", plane.WarpAWG, "Wireguard0", false, false, false, true,
			[]string{"snapshot:awg:config", "prepare", "stage:candidate", "start:native", "probe:native", "stop:native", "restore:original"}, true},
		{"foreign interface untouched", plane.WarpUSQUE, "OpkgTun0", false, false, true, false,
			[]string{"snapshot:awg:config"}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var log []string
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			nativeWasSelected := tc.previous == plane.WarpAWG
			native := &nativeProfileEnd{nativeEnd: &nativeEnd{&fakeEnd{kind: "native", log: &log, up: nativeWasSelected && !tc.previousDown}}, profile: "original",
				stageFailure: tc.stageFail, probeFailure: tc.probeFail, cancel: cancel}
			usque := nativeProfileUSQUE{&fakeEnd{kind: "usque", log: &log, up: !nativeWasSelected && !tc.previousDown}}
			mux := New(usque, native, tc.previous)
			desired := plane.Desired{WarpTransport: tc.previous, Lists: []plane.List{{Name: "WARP", Mode: plane.ModeWarp, Domains: []string{"example.test"}}}}
			initialIface := "OpkgTun0"
			if nativeWasSelected {
				initialIface = "Wireguard0"
				desired.WarpNativeIface = initialIface
				desired.WarpNativeProfile = &plane.NativeWarpProfile{Interface: initialIface, ID: "original"}
			}
			backend := &profilePlaneBackend{log: &log, observed: plane.Observed{
				Groups:     map[string][]string{"nuxk-warp": {"example.test"}},
				Interfaces: map[string]bool{"OpkgTun0": true, "Wireguard0": true},
				Routes:     []plane.Route{{Group: "nuxk-warp", Interface: initialIface, Auto: true}},
			}}
			if tc.rejectOwnership {
				backend.observed.Routes = append(backend.observed.Routes, plane.Route{Group: "foreign", Interface: "Wireguard0", Auto: true})
			}
			store, err := state.Open(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			if err := store.SaveJSON("plane", desired); err != nil {
				t.Fatal(err)
			}
			wasRunning := !tc.previousDown
			if _, err := store.UpdateDesired(engine.KindUsque, func(d *state.Desired) { d.Run = &wasRunning }); err != nil {
				t.Fatal(err)
			}
			mux.ConfigureNativeRunIntent(store)
			intentStore := profileIntentStore{Store: store}
			if tc.saveFailure {
				intentStore.saveErr = errors.New("state disk unavailable")
			}
			manager := plane.NewManager(backend, intentStore, plane.Config{Apply: true, WarpNativeIface: "Wireguard0",
				Ifaces: map[plane.Mode]string{plane.ModeWarp: "OpkgTun0"}})
			done := make(chan struct{})
			if err := mux.QueueNativeProfile(ctx, manager, "candidate", "awg", []byte("config"), func() { close(done) }); err != nil {
				t.Fatal(err)
			}
			select {
			case <-done:
			case <-time.After(5 * time.Second):
				t.Fatal("native transition timed out")
			}
			out := mux.Status()
			wantTransport, wantProfile := plane.WarpAWG, "candidate"
			failed := tc.stageFail || tc.probeFail || tc.rejectOwnership || tc.saveFailure
			if failed {
				wantTransport, wantProfile = tc.previous, "original"
			}
			if out.Pending || out.Transport != wantTransport || out.ProfileID != wantProfile || (out.Error != "") != failed {
				t.Fatalf("unexpected status %+v", out)
			}
			wantRun := !failed || wasRunning
			if native.up != (wantRun && wantTransport == plane.WarpAWG) || usque.up != (wantRun && wantTransport == plane.WarpUSQUE) ||
				backend.observed.Routes[0].Interface != tc.endpoint || !reflect.DeepEqual(tc.wantLog, log) {
				t.Fatalf("route=%+v, native=%v, usque=%v, log=%v", backend.observed.Routes, native.up, usque.up, log)
			}
			if tc.stageFail && !strings.Contains(out.Error, "partial write") {
				t.Fatal(out.Error)
			}
			if tc.saveFailure && !strings.Contains(out.Error, "state disk unavailable") {
				t.Fatal(out.Error)
			}
			saved, err := manager.Desired()
			if err != nil {
				t.Fatal(err)
			}
			wantAssociation := desired.WarpNativeProfile
			if !failed {
				wantAssociation = &plane.NativeWarpProfile{Interface: "Wireguard0", ID: "candidate"}
			}
			if !reflect.DeepEqual(saved.WarpNativeProfile, wantAssociation) {
				t.Fatalf("saved profile = %+v, want %+v", saved.WarpNativeProfile, wantAssociation)
			}
			savedEngine, err := store.LoadDesired(engine.KindUsque)
			if err != nil {
				t.Fatal(err)
			}
			if savedEngine.Run == nil {
				t.Fatal("saved WARP run intent is unset")
			}
			if *savedEngine.Run != wantRun {
				t.Fatalf("saved WARP run intent = %t, want %t", *savedEngine.Run, wantRun)
			}
		})
	}
}
