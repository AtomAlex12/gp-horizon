package warp

import (
	"context"
	"errors"
	"testing"

	"nuxk.dev/horizon/core/internal/engine"
	"nuxk.dev/horizon/core/internal/plane"
)

type checkedEnd struct {
	*fakeEnd
	info       engine.Info
	infoErr    error
	probe      engine.Probe
	probeErr   error
	infoCalls  int
	probeCalls int
}

func (e *checkedEnd) Info(context.Context) (engine.Info, error) {
	e.infoCalls++
	return e.info, e.infoErr
}

func (e *checkedEnd) Probe(context.Context, []string) (engine.Probe, error) {
	e.probeCalls++
	return e.probe, e.probeErr
}

type checkedNative struct{ *checkedEnd }

func (checkedNative) NativeInterface() string { return "Wireguard0" }

func TestCheckTunnelsObservesActualEngines(t *testing.T) {
	var operations []string
	usque := &checkedEnd{
		fakeEnd: &fakeEnd{kind: "usque", log: &operations},
		info:    engine.Info{Iface: "OpkgTun0", Running: true},
		probe:   engine.Probe{OK: true, EgressIP: "192.0.2.10", Detail: map[string]string{"warp": "on"}},
	}
	native := &checkedEnd{
		fakeEnd: &fakeEnd{kind: "native", log: &operations},
		info:    engine.Info{Iface: "nwg0"},
		probe:   engine.Probe{OK: true, EgressIP: "192.0.2.22", Detail: map[string]string{"warp": "plus"}},
	}
	mux := New(usque, checkedNative{native}, plane.WarpUSQUE)
	got, err := mux.CheckTunnels(t.Context())
	want := TunnelChecks{
		Selected: plane.WarpUSQUE,
		USQUE:    TunnelCheck{State: "working", Interface: "OpkgTun0", EgressIP: "192.0.2.10"},
		Keenetic: TunnelCheck{State: "down", Interface: "Wireguard0"},
	}
	if err != nil || got != want || native.probeCalls != 0 {
		t.Fatalf("one working = %+v, error %v, native probe calls %d; want %+v", got, err, native.probeCalls, want)
	}

	// The configured selection is still USQUE when the native tunnel is enabled externally.
	native.info.Running = true
	want.Keenetic = TunnelCheck{State: "working", Interface: "Wireguard0", EgressIP: "192.0.2.22"}
	if got, err = mux.CheckTunnels(t.Context()); err != nil || got != want {
		t.Fatalf("both working = %+v, error %v; want %+v", got, err, want)
	}

	native.probeErr = errors.New("sensitive command error")
	usque.infoErr = errors.New("sensitive info error")
	want.USQUE = TunnelCheck{State: "unavailable"}
	want.Keenetic = TunnelCheck{State: "probe_failed", Interface: "Wireguard0"}
	if got, err = mux.CheckTunnels(t.Context()); err != nil || got != want {
		t.Fatalf("unhealthy = %+v, error %v; want %+v", got, err, want)
	}
	if len(operations) != 0 || usque.infoCalls != 3 || usque.probeCalls != 2 || native.infoCalls != 3 || native.probeCalls != 2 {
		t.Fatalf("unexpected runtime operations: %v, USQUE info/probe %d/%d, Keenetic %d/%d",
			operations, usque.infoCalls, usque.probeCalls, native.infoCalls, native.probeCalls)
	}
}

func TestCheckTunnelsDistinguishesBuiltInAWGFromKeenetic(t *testing.T) {
	builtIn := &checkedEnd{info: engine.Info{Iface: "awg0", Running: true}}
	mux := New(nil, builtIn, plane.WarpAWG)
	got, err := mux.CheckTunnels(t.Context())
	want := TunnelChecks{
		Selected: plane.WarpAWG,
		USQUE:    TunnelCheck{State: "not_configured"},
		Keenetic: TunnelCheck{State: "not_configured"},
	}
	if err != nil || got != want || builtIn.infoCalls != 0 || builtIn.probeCalls != 0 {
		t.Fatalf("check = %+v, error %v, built-in AWG observed %d/%d times", got, err, builtIn.infoCalls, builtIn.probeCalls)
	}
}

func TestCheckTunnelsRequiresWARPEgress(t *testing.T) {
	for _, sample := range []struct{ warp, ip string }{
		{"off", "192.0.2.10"}, {"", "192.0.2.10"}, {"on", "unexpected provider data"},
	} {
		usque := &checkedEnd{
			info:  engine.Info{Iface: "OpkgTun0", Running: true},
			probe: engine.Probe{OK: true, EgressIP: sample.ip, Detail: map[string]string{"warp": sample.warp}},
		}
		got, err := New(usque, nil, plane.WarpUSQUE).CheckTunnels(t.Context())
		if err != nil || got.USQUE != (TunnelCheck{State: "probe_failed", Interface: "OpkgTun0"}) {
			t.Fatalf("probe with warp=%q and ip=%q: %+v, %v", sample.warp, sample.ip, got.USQUE, err)
		}
	}
}

func TestCheckTunnelsRejectsBusyMux(t *testing.T) {
	e := &checkedEnd{}
	mux := New(e, nil, plane.WarpUSQUE)
	mux.action.Lock()
	_, err := mux.CheckTunnels(t.Context())
	mux.action.Unlock()
	if !errors.Is(err, ErrTunnelCheckBusy) {
		t.Fatalf("check with operation lock returned %v", err)
	}
	mux.state.Pending = true
	if _, err = mux.CheckTunnels(t.Context()); !errors.Is(err, ErrTunnelCheckBusy) || e.infoCalls != 0 {
		t.Fatalf("check while switching returned %v, info calls = %d", err, e.infoCalls)
	}
}
