package main

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
)

type testSelectionMACs struct {
	calls *[]string
}

func (m testSelectionMACs) PrepareSelection(_ context.Context, ids []string) error {
	*m.calls = append(*m.calls, "prepare:"+strings.Join(ids, ","))
	return nil
}

func (m testSelectionMACs) ReplaceSelection(_ context.Context, ids []string) error {
	*m.calls = append(*m.calls, "allow:"+strings.Join(ids, ","))
	return nil
}

func (m testSelectionMACs) ClearSelection(context.Context) error {
	*m.calls = append(*m.calls, "clear")
	return nil
}

func TestHorizonKeepsOnlyRetainedClientsDuringTransition(t *testing.T) {
	var calls []string
	runtime := devicePolicyRuntime{
		macs:        testSelectionMACs{&calls},
		checkRoutes: func(context.Context) error { return nil },
		checkNFQWS:  func(context.Context, string, []string) error { return nil },
		routePolicy: func(_ context.Context, enabled bool) error {
			calls = append(calls, fmt.Sprintf("routes:%v", enabled))
			return nil
		},
		bindDNS: func(_ context.Context, bind bool) error {
			calls = append(calls, fmt.Sprintf("dns:%v", bind))
			return nil
		},
		dnsClients: func(_ context.Context, ids []string) error {
			calls = append(calls, "dns-clients:"+strings.Join(ids, ","))
			return nil
		},
		applyNFQWS: func(_ context.Context, mode string, ids []string) error {
			calls = append(calls, mode+":"+strings.Join(ids, ","))
			return nil
		},
		verifyDNS: func(context.Context) error {
			calls = append(calls, "verified")
			return nil
		},
	}
	ctx := context.Background()
	if err := runtime.Apply(ctx, []string{"a", "control"}); err != nil {
		t.Fatal(err)
	}
	calls = nil
	if err := runtime.Apply(ctx, []string{"b", "control"}); err != nil {
		t.Fatal(err)
	}
	want := []string{"prepare:control", "dns:true", "dns-clients:control", "selected:b,control", "routes:true", "dns-clients:b,control", "verified", "allow:b,control"}
	if !slices.Equal(calls, want) {
		t.Fatalf("unsafe order: got %v, want %v", calls, want)
	}
	calls = nil
	if err := runtime.Apply(ctx, []string{}); err != nil {
		t.Fatal(err)
	}
	want = []string{"prepare:", "dns:true", "dns-clients:", "selected:", "routes:true", "verified", "allow:"}
	if !slices.Equal(calls, want) || runtime.selected == nil {
		t.Fatalf("empty selection: got %v, want %v", calls, want)
	}

	runtime.verifyDNS = func(context.Context) error { return errors.New("DNS separation missing") }
	calls = nil
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	if err := runtime.Apply(cancelled, []string{"d"}); err == nil || slices.Contains(calls, "allow:d") {
		t.Fatalf("unverified scope accepted: %v, %v", err, calls)
	}
	calls = nil
	if err := runtime.Apply(ctx, nil); err != nil {
		t.Fatal(err)
	}
	want = []string{"routes:false", "all:", "dns:false", "clear"}
	if !slices.Equal(calls, want) {
		t.Fatalf("reset: got %v, want %v", calls, want)
	}
}
