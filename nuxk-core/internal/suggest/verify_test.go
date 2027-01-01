package suggest

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	"nuxk.dev/horizon/core/internal/plane"
	"nuxk.dev/horizon/core/internal/probe"
)

// applying: the plane in apply mode with nfqws2's list and the tunnel groups
// carrying domain.
func applying(domain string) plane.Status {
	return plane.Status{
		Apply: true, DesyncOn: true, DesyncOK: true, Desync: []string{domain},
		Groups: []plane.Group{{Mode: plane.ModeWarp, Domains: []string{domain}}, {Mode: plane.ModeVless, Domains: []string{domain}}},
	}
}

// accepted: x.example suggested (SNI cut, DPI with WARP as the alternative)
// and accepted as mode.
func accepted(t *testing.T, mode string) (*Service, *fakeProber, *fakeRouter, *clock) {
	t.Helper()
	p := newFake()
	p.set("x.example", probe.ViaDirect, sniCut())
	p.set("x.example", probe.ViaWarp, opened(300, 0))
	rt := &fakeRouter{status: applying("x.example")}
	s, _, c := newService(t, p, rt, true)
	s.Check([]string{"x.example"}, true)
	drain(s)
	if it := item(t, s, "x.example"); it.Mode != "desync" || it.Alt != "warp" {
		t.Fatalf("suggestion: %+v", it)
	}
	if err := s.Accept("x.example", mode); err != nil {
		t.Fatal(err)
	}
	p.reset()
	return s, p, rt, c
}

func TestVerifyDesyncWorks(t *testing.T) {
	s, p, _, c := accepted(t, "desync")
	p.set("x.example", probe.ViaDesync, opened(400, 0))
	c.advance(time.Minute)
	s.verifyDue(context.Background())
	if len(p.calls) != 0 {
		t.Fatalf("measured before the plane had time: %v", p.calls)
	}
	c.advance(verifyAfter)
	s.verifyDue(context.Background())
	it := item(t, s, "x.example")
	if !it.Verified || it.VerifiedAt != c.t.Unix() || it.VerifyDue != c.t.Add(reverifyEvery).Unix() || it.Next != "" || !strings.Contains(it.VerifyNote, "DPI") {
		t.Fatalf("after verify: %+v", it)
	}
	if got := p.walked("x.example"); len(got) != 1 || got[0] != "desync" {
		t.Errorf("walked %v", got)
	}
	if it.Paths[len(it.Paths)-1].Via != "desync" || !it.Paths[len(it.Paths)-1].Acceptable {
		t.Errorf("the check's measurement must be in the paths: %+v", it.Paths)
	}

	// daily: measured again a day later, not before
	p.reset()
	c.advance(time.Hour)
	s.verifyDue(context.Background())
	if len(p.calls) != 0 {
		t.Fatalf("re-measured too soon: %v", p.calls)
	}
	p.set("x.example", probe.ViaDesync, sniCut()) // the strategy stopped working
	c.advance(reverifyEvery)
	s.verifyDue(context.Background())
	if it := item(t, s, "x.example"); it.Verified || it.Next != NextSearch || it.Interim != "warp" {
		t.Fatalf("a day later: %+v", it)
	}
}

func TestVerifyDesyncFailsAdvisesSearch(t *testing.T) {
	s, p, _, c := accepted(t, "desync")
	p.set("x.example", probe.ViaDesync, sniCut())
	c.advance(verifyAfter)
	s.verifyDue(context.Background())
	it := item(t, s, "x.example")
	if it.Verified || it.VerifiedAt == 0 || it.Next != NextSearch || it.Interim != "warp" || !strings.Contains(it.VerifyNote, "подбор стратегии") {
		t.Fatalf("%+v", it)
	}
	if got := p.walked("x.example"); strings.Join(got, ",") != "desync,warp" {
		t.Errorf("walked %v", got)
	}
	if it.State != StateAccepted {
		t.Errorf("a failed check changes nothing: %+v", it)
	}
}

func TestVerifyDesyncFailsNoInterim(t *testing.T) {
	s, p, _, c := accepted(t, "desync")
	p.set("x.example", probe.ViaDesync, sniCut())
	p.set("x.example", probe.ViaWarp, refused())
	c.advance(verifyAfter)
	s.verifyDue(context.Background())
	if it := item(t, s, "x.example"); it.Next != NextSearch || it.Interim != "" {
		t.Fatalf("%+v", it)
	}
}

func TestVerifyTunnelFails(t *testing.T) {
	s, p, _, c := accepted(t, "warp")
	p.set("x.example", probe.ViaWarp, refused())
	c.advance(verifyAfter)
	s.verifyDue(context.Background())
	it := item(t, s, "x.example")
	if it.Verified || it.Next != "" || !strings.Contains(it.VerifyNote, "WARP") {
		t.Fatalf("%+v", it)
	}
	if got := p.walked("x.example"); strings.Join(got, ",") != "warp" {
		t.Errorf("walked %v", got)
	}
}

func TestVerifyWaitsForThePlane(t *testing.T) {
	s, p, rt, c := accepted(t, "desync")
	rt.status.Apply = false
	c.advance(verifyAfter)
	s.verifyDue(context.Background())
	it := item(t, s, "x.example")
	if len(p.calls) != 0 || it.VerifiedAt != 0 || it.VerifyDue != c.t.Add(verifyWait).Unix() || !strings.Contains(it.VerifyNote, "PLANE_APPLY") {
		t.Fatalf("plan mode: %+v calls %v", it, p.calls)
	}
	rt.status = applying("x.example")
	rt.status.DesyncOK = false // nfqws2 hasn't got the list yet
	c.advance(verifyWait)
	s.verifyDue(context.Background())
	if it := item(t, s, "x.example"); len(p.calls) != 0 || !strings.Contains(it.VerifyNote, "nfqws2") {
		t.Fatalf("list not pushed: %+v", it)
	}
	rt.added = nil // taken out of the lists by hand
	c.advance(verifyWait)
	s.verifyDue(context.Background())
	if it := item(t, s, "x.example"); it.VerifyDue != 0 || len(p.calls) != 0 {
		t.Fatalf("removed: %+v", it)
	}
}

func TestVerifyResumesAfterReturn(t *testing.T) {
	for _, mode := range []plane.Mode{plane.ModeDesync, plane.ModeWarp} {
		s, p, rt, c := accepted(t, "desync")
		rt.added = nil
		c.advance(verifyAfter)
		s.verifyDue(context.Background())
		c.advance(reverifyEvery)
		s.verifyDue(context.Background())
		if len(p.calls) != 0 || item(t, s, "x.example").VerifyDue != 0 {
			t.Fatal("probed removed domain")
		}
		rt.added = []string{string(mode) + ":x.example"}
		p.set("x.example", modeVia[string(mode)], opened(300, 0))
		s.verifyDue(context.Background())
		it := item(t, s, "x.example")
		if it.Accepted != string(mode) || it.VerifyDue != c.t.Add(verifyAfter).Unix() || len(p.calls) != 0 {
			t.Fatalf("return: %+v", it)
		}
		c.advance(verifyAfter)
		s.verifyDue(context.Background())
		if !item(t, s, "x.example").Verified {
			t.Fatalf("no successful check after return: %v", p.calls)
		}
	}
}

func TestDismissedNeverVerified(t *testing.T) {
	p := newFake()
	p.set("x.example", probe.ViaDirect, sniCut())
	p.set("x.example", probe.ViaWarp, opened(300, 0))
	s, _, c := newService(t, p, &fakeRouter{status: applying("x.example")}, true)
	s.Check([]string{"x.example"}, true)
	drain(s)
	if err := s.Dismiss("x.example"); err != nil {
		t.Fatal(err)
	}
	p.reset()
	c.advance(48 * time.Hour)
	s.verifyDue(context.Background())
	s.discover()
	if len(p.calls) != 0 {
		t.Fatalf("a dismissed item was measured: %v", p.calls)
	}
}

// Moved by hand to the tunnel advised while a strategy search runs: the
// check follows the domain instead of waiting for nfqws2 forever.
func TestVerifyFollowsAMove(t *testing.T) {
	s, p, rt, c := accepted(t, "desync")
	p.set("x.example", probe.ViaDesync, sniCut())
	c.advance(verifyAfter)
	s.verifyDue(context.Background())
	if it := item(t, s, "x.example"); it.Next != NextSearch || it.Interim != "warp" {
		t.Fatalf("before the move: %+v", it)
	}
	rt.modes = map[string]plane.Mode{"x.example": plane.ModeWarp}
	p.reset()
	c.advance(reverifyEvery)
	s.verifyDue(context.Background())
	it := item(t, s, "x.example")
	if it.Accepted != "warp" || it.Next != "" || it.Interim != "" || it.VerifiedAt != 0 ||
		it.VerifyDue != c.t.Add(verifyAfter).Unix() || !strings.Contains(it.VerifyNote, "перенесён") || len(p.calls) != 0 {
		t.Fatalf("after the move: %+v calls %v", it, p.calls)
	}
	c.advance(verifyAfter)
	s.verifyDue(context.Background())
	if it := item(t, s, "x.example"); !it.Verified || strings.Join(p.walked("x.example"), ",") != "warp" {
		t.Fatalf("the new way: %+v walked %v", it, p.walked("x.example"))
	}
}

// DNS resolution failures leave the last measured result intact.
func TestVerifyDNSFailureKeepsTheResult(t *testing.T) {
	for _, tc := range []struct {
		code, note string
		retry      time.Duration
	}{
		{"timeout", "Проверить не удалось: DNS не ответил вовремя — попробую ещё раз через 10 минут.", verifyWait},
		{"bogus", "Проверить не удалось: DNS вернул подменённый ответ.", reverifyEvery},
		{"nxdomain", "Проверить не удалось: DNS не знает такого имени.", reverifyEvery},
		{"servfail", "Не удалось получить IP-адрес домена через DNS.", reverifyEvery},
	} {
		t.Run(tc.code, func(t *testing.T) {
			s, p, _, c := accepted(t, "warp")
			c.advance(verifyAfter)
			s.verifyDue(context.Background())
			before := item(t, s, "x.example")
			if !before.Verified {
				t.Fatalf("initial verification: %+v", before)
			}
			p.reset()
			p.dns["x.example"] = tc.code
			c.advance(reverifyEvery)
			s.verifyDue(context.Background())
			got := item(t, s, "x.example")
			if got.VerifyNote != tc.note || got.VerifyDue != c.t.Add(tc.retry).Unix() {
				t.Fatalf("note = %q, next check = %d, want %q and %d", got.VerifyNote, got.VerifyDue, tc.note, c.t.Add(tc.retry).Unix())
			}
			if !got.Verified || got.VerifiedAt != before.VerifiedAt || !slices.Equal(got.Paths, before.Paths) || len(p.walked("x.example")) != 0 {
				t.Fatalf("DNS failure changed the measured result: %+v", got)
			}
		})
	}
}

func TestVerifySkippedKeepsTheResult(t *testing.T) {
	s, p, _, c := accepted(t, "desync")
	p.set("x.example", probe.ViaDesync, opened(400, 0))
	c.advance(verifyAfter)
	s.verifyDue(context.Background())
	before := item(t, s, "x.example")
	p.reset()
	p.skip[probe.ViaDesync] = "превышен предел заголовков"
	c.advance(reverifyEvery)
	s.verifyDue(context.Background())
	got := item(t, s, "x.example")
	if !got.Verified || got.VerifiedAt != before.VerifiedAt || got.Next != "" ||
		got.VerifyDue != c.t.Add(verifyWait).Unix() || !strings.Contains(got.VerifyNote, p.skip[probe.ViaDesync]) {
		t.Fatalf("skipped verification replaced a real result: %+v", got)
	}
	for _, call := range p.calls {
		if strings.HasPrefix(call, "x.example ") && call != "x.example desync" {
			t.Fatalf("skipped verification compared another path: %v", p.calls)
		}
	}
}

// The agent stopping mid-check leaves no verdict behind.
func TestVerifyStoppingLeavesItDue(t *testing.T) {
	s, _, _, c := accepted(t, "warp")
	c.advance(verifyAfter)
	due := item(t, s, "x.example").VerifyDue
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	s.verifyDue(ctx)
	if it := item(t, s, "x.example"); it.VerifiedAt != 0 || it.VerifyNote != "" || it.VerifyDue != due {
		t.Fatalf("%+v", it)
	}
}

type countStore struct {
	Store
	saves int
}

func (c *countStore) SaveJSON(name string, v any) error {
	c.saves++
	return c.Store.SaveJSON(name, v)
}

// In plan mode the check waits; waiting again with nothing new for the person
// doesn't rewrite the file every 10 minutes.
func TestVerifyWaitDoesNotRewrite(t *testing.T) {
	s, _, rt, c := accepted(t, "desync")
	cs := &countStore{Store: s.Store}
	s.Store = cs
	rt.status.Apply = false
	c.advance(verifyAfter)
	s.verifyDue(context.Background())
	for range 3 {
		c.advance(verifyWait)
		s.verifyDue(context.Background())
	}
	if it := item(t, s, "x.example"); cs.saves != 1 || it.VerifyDue != c.t.Add(verifyWait).Unix() {
		t.Fatalf("saves %d, item %+v", cs.saves, it)
	}
}

// The check ran out of its time: no verdict, a note, the next look soon.
func TestVerifyOverBudget(t *testing.T) {
	s, p, _, c := accepted(t, "warp")
	defer func(b time.Duration) { probeBudget = b }(probeBudget)
	probeBudget = 50 * time.Millisecond
	p.hang = map[probe.Via]bool{probe.ViaWarp: true}
	c.advance(verifyAfter)
	s.verifyDue(context.Background())
	if it := item(t, s, "x.example"); it.VerifiedAt != 0 || it.VerifyDue != c.t.Add(verifyWait).Unix() || !strings.Contains(it.VerifyNote, "5 минут") {
		t.Fatalf("%+v", it)
	}
}

// The agent stopping while the way is measured leaves no verdict either.
func TestVerifyStoppingWhileMeasuring(t *testing.T) {
	s, p, _, c := accepted(t, "warp")
	ctx, cancel := context.WithCancel(context.Background())
	p.onWay = func(probe.Via) { cancel() }
	c.advance(verifyAfter)
	due := item(t, s, "x.example").VerifyDue
	s.verifyDue(ctx)
	if it := item(t, s, "x.example"); it.VerifiedAt != 0 || it.VerifyNote != "" || it.VerifyDue != due || len(p.calls) != 1 {
		t.Fatalf("%+v calls %v", it, p.calls)
	}
}

// Moved into the person's own Keenetic group: nuxk doesn't check those.
func TestVerifyStopsInAForeignList(t *testing.T) {
	s, p, rt, c := accepted(t, "warp")
	rt.added = nil
	rt.covered = map[string]string{"x.example": "ваш список Keenetic «AI»"}
	c.advance(verifyAfter)
	s.verifyDue(context.Background())
	if it := item(t, s, "x.example"); it.VerifyDue != 0 || !strings.Contains(it.VerifyNote, "«AI»") || len(p.calls) != 0 {
		t.Fatalf("%+v calls %v", it, p.calls)
	}
}
