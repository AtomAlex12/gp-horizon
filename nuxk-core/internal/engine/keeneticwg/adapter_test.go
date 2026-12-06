package keeneticwg

import (
	"context"
	"errors"
	"strings"
	"testing"

	"nuxk.dev/horizon/core/internal/engine"
)

func TestInfoAndProbeUseDifferentInterfaceNames(t *testing.T) {
	a := New("Wireguard0", "nwg0")
	a.run = func(_ context.Context, command string) (string, error) {
		if command != "show interface Wireguard0" {
			t.Fatalf("unexpected command %q", command)
		}
		return "id: Wireguard0\ntype: Wireguard\nstate: up\nonline: yes\n", nil
	}
	a.trace = func(_ context.Context, iface string) (string, error) {
		if iface != "nwg0" {
			t.Fatalf("probe bound to %q", iface)
		}
		return "warp=on\nip=192.0.2.1\n", nil
	}
	info, err := a.Info(context.Background())
	if err != nil || !info.Running || info.Iface != "nwg0" {
		t.Fatalf("info=%+v %v", info, err)
	}
	p, err := a.Probe(context.Background(), nil)
	if err != nil || !p.OK || !strings.EqualFold(p.EgressIP, "192.0.2.1") || p.Detail["transport"] != "amneziawg" {
		t.Fatalf("probe=%+v %v", p, err)
	}
}

func TestProbeRejectsWarpTraceWithoutAnEgressAddress(t *testing.T) {
	a := New("Wireguard0", "nwg0")
	a.trace = func(context.Context, string) (string, error) {
		return "warp=on\nip=unknown\n", nil
	}
	p, err := a.Probe(context.Background(), nil)
	if err != nil || p.OK || p.EgressIP != "" || p.Detail["transport"] != "amneziawg" {
		t.Fatalf("probe=%+v %v", p, err)
	}
}

func TestProbeReportsInternetSettingSeparatelyFromNoResponse(t *testing.T) {
	a := New("Wireguard0", "nwg0")
	a.trace = func(context.Context, string) (string, error) {
		return "", errors.New("request timed out")
	}
	for _, global := range []string{"false", "true"} {
		a.readInterface = func(context.Context, string) ([]byte, error) {
			return []byte(`{"id":"Wireguard0","type":"Wireguard","state":"up","global":` + global + `}`), nil
		}
		p, err := a.Probe(t.Context(), nil)
		if err != nil || p.OK || p.Reason != "no-response" || p.Detail["native_global"] != global {
			t.Fatalf("global=%s: probe=%+v, err=%v", global, p, err)
		}
	}
}

func TestRejectMismatchedInterface(t *testing.T) {
	a := New("Wireguard0", "nwg0")
	a.run = func(context.Context, string) (string, error) {
		return "id: Wireguard1\ntype: Wireguard\nstate: up\n", nil
	}
	info, err := a.Info(t.Context())
	if err == nil || info.Detail["native_admin_state"] != "" {
		t.Fatalf("accepted a different interface: info=%+v, err=%v", info, err)
	}
}

func TestNativeAdminStateDoesNotDependOnTunnelHealth(t *testing.T) {
	for _, tc := range []struct {
		state   string
		running bool
		health  engine.Health
	}{
		{state: "up", running: true, health: engine.HealthDegraded},
		{state: "down", health: engine.HealthDown},
	} {
		a := New("Wireguard0", "nwg0")
		a.run = func(context.Context, string) (string, error) {
			return "id: Wireguard0\ntype: Wireguard\nstate: " + tc.state + "\nonline: no\n", nil
		}
		info, err := a.Info(t.Context())
		if err != nil || info.Detail["native_admin_state"] != tc.state || info.Running != tc.running || info.Health != tc.health {
			t.Fatalf("state=%s: info=%+v, err=%v", tc.state, info, err)
		}
	}
}

func TestNativeReadbackErrorIdentifiesAnAcceptedCommand(t *testing.T) {
	unavailable := errors.New("Keenetic temporarily unavailable")
	for _, step := range []string{"before command", "during command", "after command"} {
		t.Run(step, func(t *testing.T) {
			a := New("Wireguard0", "nwg0")
			writes := 0
			a.run = func(_ context.Context, command string) (string, error) {
				if command == "interface Wireguard0 up" {
					writes++
					if step == "during command" {
						return "", unavailable
					}
					return "", nil
				}
				if step == "before command" || writes != 0 {
					return "", unavailable
				}
				return "id: Wireguard0\ntype: Wireguard\nstate: down\nonline: no\n", nil
			}
			err := a.Start(t.Context())
			var pending interface{ NativeStateUnconfirmed() bool }
			marked := errors.As(err, &pending)
			if !errors.Is(err, unavailable) || marked != (step == "after command") || (marked && !pending.NativeStateUnconfirmed()) {
				t.Fatalf("step %q: marked=%v, err=%v", step, marked, err)
			}
		})
	}
}
