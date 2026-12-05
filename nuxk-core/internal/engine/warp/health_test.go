package warp

import (
	"context"
	"errors"
	"reflect"
	"testing"
)

type nativeEnd struct{ *fakeEnd }

func (nativeEnd) NativeInterface() string { return "Wireguard0" }

func TestMuxDoesNotStopRunningNativeWithoutOwnership(t *testing.T) {
	var log []string
	native := nativeEnd{&fakeEnd{kind: "native", log: &log, up: true}}
	mux := New(&fakeEnd{kind: "usque", log: &log}, native, "usque")
	ctx := context.Background()
	if err := mux.Recover(ctx); err == nil {
		t.Fatal("expected an ownership error for the running inactive native interface")
	}
	if err := mux.Start(ctx); err == nil {
		t.Fatal("expected start to honor the native ownership check")
	}
	if !native.up || len(log) != 0 {
		t.Fatalf("unverified interface or selected transport was changed: %v", log)
	}
}

func TestMuxRecoversOnlyVerifiedNativeInterface(t *testing.T) {
	ctx := context.Background()
	var log []string
	native := nativeEnd{&fakeEnd{kind: "native", log: &log, up: true}}
	mux := New(&fakeEnd{kind: "usque", log: &log}, native, "usque")
	denied := errors.New("another application owns the interface")
	mux.ConfigureNativeRecovery(func(context.Context) error { return denied })
	if err := mux.Recover(ctx); !errors.Is(err, denied) || !native.up {
		t.Fatalf("conflicting native interface changed during recovery: up=%v, err=%v", native.up, err)
	}

	mux = New(&fakeEnd{kind: "usque", log: &log}, native, "usque")
	mux.ConfigureNativeRecovery(func(context.Context) error { log = append(log, "check"); return nil })
	if err := mux.Recover(ctx); err != nil {
		t.Fatal(err)
	}
	if err := mux.Recover(ctx); err != nil {
		t.Fatal(err)
	}
	if native.up || !reflect.DeepEqual(log, []string{"check", "stop:native"}) {
		t.Fatalf("recovery did not verify ownership and stop once: %v", log)
	}
}

func TestMuxProbeIdentityChangesAfterRestart(t *testing.T) {
	ctx := context.Background()
	var log []string
	usque := &fakeEnd{kind: "usque", log: &log}
	awg := &fakeEnd{kind: "awg", log: &log, up: true}
	m := New(usque, awg, "amneziawg")
	info, err := m.Info(ctx)
	if err != nil {
		t.Fatal(err)
	}
	probe, err := m.Probe(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	first := info.Detail["warp_generation"]
	if first == "" || probe.Detail["warp_generation"] != first || probe.Detail["transport"] != "amneziawg" {
		t.Fatalf("probe was not tagged with the current run: info=%v probe=%v", info.Detail, probe.Detail)
	}
	if err := m.Stop(ctx); err != nil {
		t.Fatal(err)
	}
	if err := m.Start(ctx); err != nil {
		t.Fatal(err)
	}
	info, err = m.Info(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if next := info.Detail["warp_generation"]; next == "" || next == first {
		t.Fatalf("stop/start reused probe identity %q", next)
	}
}
