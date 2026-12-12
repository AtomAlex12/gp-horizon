package main

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"nuxk.dev/horizon/core/internal/api"
	"nuxk.dev/horizon/core/internal/state"
)

type testSelectionMACs struct {
	calls *[]string
}

func TestHorizonRestoreKeepsExistingDNSAssignments(t *testing.T) {
	for _, tc := range []struct {
		name        string
		persisted   []string
		native      []string
		existingDNS []string
		readErr     error
		want        []string
	}{
		{
			name: "same protected client", persisted: []string{"pi4"},
			native: []string{"pi4"}, existingDNS: []string{"pi4"},
			want: []string{"prepare:pi4", "dns:pi4", "allow:pi4"},
		},
		{
			name: "Keenetic removed one client and added another", persisted: []string{"keep", "remove"},
			native: []string{"add", "keep"}, existingDNS: []string{"keep", "remove"},
			want: []string{"prepare:keep", "dns:keep", "dns:add,keep", "allow:add,keep"},
		},
		{
			name: "confirmed empty DNS assignments", persisted: []string{"pi4"},
			native: []string{"pi4"},
			want:   []string{"prepare:", "dns:", "dns:pi4", "allow:pi4"},
		},
		{
			name: "explicitly empty native choice", persisted: []string{},
			native: []string{}, existingDNS: []string{"pi4"},
			want: []string{"prepare:", "dns:", "allow:"},
		},
		{
			name: "transient DNS read failure", persisted: []string{"pi4"},
			native: []string{"pi4"}, readErr: errors.New("Keenetic is busy"),
		},
		{
			name: "no persisted policy", native: []string{"pi4"}, existingDNS: []string{"pi4"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			st, err := state.Open(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			if tc.persisted != nil {
				if err := st.SaveJSON("horizon-device-policy", map[string][]string{"selected": tc.persisted}); err != nil {
					t.Fatal(err)
				}
			}
			var calls []string
			runtime := devicePolicyRuntime{
				macs:        testSelectionMACs{&calls},
				checkRoutes: func(context.Context) error { return nil },
				bindDNS:     func(context.Context, bool) error { return nil },
				routePolicy: func(context.Context, bool) error { return nil },
				verifyDNS:   func(context.Context) error { return nil },
				previousDNS: func(context.Context) ([]string, error) { return tc.existingDNS, tc.readErr },
				dnsClients: func(_ context.Context, ids []string) error {
					calls = append(calls, "dns:"+strings.Join(ids, ","))
					return nil
				},
				checkNativeNFQWS: func(context.Context, string, []string) error { return nil },
				adoptNFQWS:       func(context.Context, string, []string) error { return nil },
			}
			devices := api.NewDeviceScopes(st, nil, func(context.Context, string, []string) error { return nil })
			devices.ConfigureSelectedHorizon(runtime.Apply, func(context.Context) ([]string, error) { return tc.native, nil }, runtime.Adopt)
			if err := devices.Restore(context.Background()); !errors.Is(err, tc.readErr) {
				t.Fatalf("restore returned %v, want %v", err, tc.readErr)
			}
			if !slices.Equal(calls, tc.want) {
				t.Fatalf("routing and DNS writes = %v, want %v", calls, tc.want)
			}
		})
	}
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
