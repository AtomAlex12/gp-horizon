package entware

import (
	"context"
	"encoding/json"
	"net"
	"reflect"
	"slices"
	"testing"
	"time"

	"nuxk.dev/horizon/core/internal/dns"
)

type recordedDNS struct {
	changes   []string
	addresses []string
	names     []string
	delayed   bool
}

type recordedDriver struct{ changes []string }

func (r *recordedDriver) Action(_ context.Context, action string) error {
	r.changes = append(r.changes, action)
	return nil
}

func (r *recordedDriver) ActionWithInput(ctx context.Context, action, _ string) (string, error) {
	return "", r.Action(ctx, action)
}

type memoryJournal []byte

func (s *memoryJournal) LoadJSON(_ string, value any) error {
	return json.Unmarshal(*s, value)
}

func (s *memoryJournal) SaveJSON(_ string, value any) error {
	data, err := json.Marshal(value)
	if err == nil {
		*s = data
	}
	return err
}

func (r *recordedDNS) ScopedNameServer(_ context.Context, addr, name string, on bool) error {
	r.addresses = append(r.addresses, addr)
	if on {
		r.changes = append(r.changes, "+"+name)
		r.names = append(r.names, name)
	} else {
		r.changes = append(r.changes, "-"+name)
		if !r.delayed {
			r.names = slices.DeleteFunc(r.names, func(current string) bool { return current == name })
		}
	}
	return nil
}

func (r *recordedDNS) ScopedNameServers(context.Context, string) ([]string, error) {
	return slices.Clone(r.names), nil
}

func TestReconcileOnlyChangesMissingAndOwnedDNS(t *testing.T) {
	rci := &recordedDNS{names: []string{"keep.example", "remove.example", "other.example"}}
	state := journal{Addr: "192.168.1.1:53054", Names: []string{"keep.example", "remove.example"},
		Owned: []string{"remove.example", "already-absent.example"}}
	var stored memoryJournal
	r := Routing{RCI: rci, Store: &stored}
	changes, err := r.reconcileDNS(context.Background(), &state, []string{"keep.example", "repair.example"})
	if err != nil || changes.added != 1 || !reflect.DeepEqual(rci.changes, []string{"+repair.example", "-remove.example"}) ||
		!reflect.DeepEqual(state.Owned, []string{"repair.example"}) {
		t.Fatalf("repair = %v, changes = %v, owned = %v, error = %v", changes, rci.changes, state.Owned, err)
	}
}

func TestLegacyJournalNeverAuthorizesDeletingAnExistingDNSBinding(t *testing.T) {
	state := memoryJournal(`{"active":true,"addr":"192.168.1.1:53054","names":["keep.example"]}`)
	rci := &recordedDNS{names: []string{"keep.example"}}
	r := Routing{Addr: "192.168.1.1:53054", RCI: rci, Store: &state, Script: &recordedDriver{}}
	if err := r.Set(context.Background(), nil, false); err != nil {
		t.Fatal(err)
	}
	if len(rci.changes) != 0 {
		t.Fatalf("pre-existing DNS binding changed: %v", rci.changes)
	}
}

func TestCleanupUsesPriorAddressAndDoesNotRepeatAfterRestart(t *testing.T) {
	state := memoryJournal(`{"active":true,"addr":"192.168.1.1:53054","names":["keep.example","remove.example"],"owned":["remove.example"]}`)
	rci, script := &recordedDNS{names: []string{"keep.example", "remove.example"}}, &recordedDriver{}
	for range 2 {
		r := Routing{Addr: "192.168.1.1:53055", RCI: rci, Store: &state, Script: script}
		if err := r.Set(context.Background(), nil, false); err != nil {
			t.Fatal(err)
		}
	}
	if !reflect.DeepEqual(rci.changes, []string{"-remove.example"}) || !reflect.DeepEqual(rci.addresses, []string{"192.168.1.1:53054"}) ||
		!reflect.DeepEqual(script.changes, []string{"route-disable"}) {
		t.Fatalf("DNS changes %v at %v, driver actions %v", rci.changes, rci.addresses, script.changes)
	}
}

func TestCleanupRetriesUntilFirmwareConfirmsRemoval(t *testing.T) {
	state := memoryJournal(`{"active":true,"addr":"192.168.1.1:53054","owned":["remove.example"]}`)
	rci := &recordedDNS{names: []string{"remove.example"}, delayed: true}
	script := &recordedDriver{}
	r := Routing{RCI: rci, Store: &state, Script: script}
	if err := r.Set(context.Background(), nil, false); err == nil || len(script.changes) != 0 {
		t.Fatalf("cleanup committed without firmware confirmation: %v, %v", err, script.changes)
	}
	rci.delayed = false
	if err := r.Set(context.Background(), nil, false); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(rci.changes, []string{"-remove.example", "-remove.example"}) ||
		!reflect.DeepEqual(script.changes, []string{"route-disable"}) {
		t.Fatalf("DNS changes %v, driver actions %v", rci.changes, script.changes)
	}
}

func TestVerifyWaitsForScopedDNSAfterRouterReply(t *testing.T) {
	conn, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if err := conn.SetReadDeadline(time.Now().Add(time.Second)); err != nil {
		t.Fatal(err)
	}

	r := Routing{RouterDNS: conn.LocalAddr().String(), names: []string{"example.com"}}
	done := make(chan struct{})
	go func() {
		defer close(done)
		var buf [512]byte
		n, from, err := conn.ReadFromUDP(buf[:])
		if err != nil {
			return
		}
		query := buf[:n]
		answer := dns.ServFail(query)
		answer[3] &= 0xf0 // NOERROR
		_, _ = conn.WriteToUDP(answer, from)
		time.Sleep(100 * time.Millisecond)
		r.verifiedAnswer(dns.QName(query))
	}()

	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	err = r.verify(ctx, "example.com")
	<-done
	if err != nil {
		t.Fatal(err)
	}
}
