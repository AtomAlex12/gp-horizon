// Package entware routes the logical WARP group to the Linux AWG device.
package entware

import (
	"context"
	"crypto/rand"
	"encoding/binary"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/netip"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"nuxk.dev/horizon/core/internal/dns"
	"nuxk.dev/horizon/core/internal/plane"
)

const (
	set4 = "NUXK_WARP_AWG4"
)

type scopedRCI interface {
	ScopedNameServer(context.Context, string, string, bool) error
	ScopedNameServers(context.Context, string) ([]string, error)
}

type routeDriver interface {
	Action(context.Context, string) error
	ActionWithInput(context.Context, string, string) (string, error)
}

type Routing struct {
	Addr        string
	RouterDNS   string
	Script      routeDriver
	RCI         scopedRCI
	Store       plane.Store
	CheckPolicy func() error

	mu         sync.RWMutex
	names      []string
	cancel     func()
	block      bool
	verifyName string
	verifyDone chan struct{}
	bound      bool
}

const registration = "warp-awg-dns"

type journal struct {
	Active bool     `json:"active"`
	Addr   string   `json:"addr,omitempty"`
	Names  []string `json:"names"`
	Owned  []string `json:"owned,omitempty"`
}

// DedicatedAddress accepts a canonical private IPv4 address and a separate port.
func DedicatedAddress(addr string) bool {
	host, port, err := net.SplitHostPort(addr)
	ip, ipErr := netip.ParseAddr(host)
	number, portErr := strconv.ParseUint(port, 10, 16)
	return err == nil && ipErr == nil && ip.Is4() && ip.IsPrivate() && portErr == nil && number != 0 && number != 53 &&
		net.JoinHostPort(ip.String(), strconv.FormatUint(number, 10)) == addr
}

func (r *Routing) Check(ctx context.Context) error {
	if r.CheckPolicy != nil {
		if err := r.CheckPolicy(); err != nil {
			return err
		}
	}
	if !DedicatedAddress(r.Addr) {
		return errors.New("DNS WARP: укажите WARP_AWG_DNS_ADDR как локальный IPv4-адрес роутера и отдельный порт")
	}
	host, _, _ := net.SplitHostPort(r.Addr)
	local, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.ParseIP(host)})
	if err != nil {
		return fmt.Errorf("DNS WARP: адрес %s должен принадлежать этому роутеру: %w", host, err)
	}
	_ = local.Close()
	return r.Script.Action(ctx, "route-check")
}

// Set reconciles the AWG group's registrations. Names describes the intent;
// only Owned proves that this agent added a binding to the dedicated address.
func (r *Routing) Set(ctx context.Context, names []string, block bool) error {
	if len(names) != 0 && r.CheckPolicy != nil {
		if err := r.CheckPolicy(); err != nil {
			return err
		}
	}
	var state journal
	if err := r.Store.LoadJSON(registration, &state); err != nil {
		return err
	}
	names = plane.Normalize(names)
	if !state.Active && len(names) == 0 {
		return nil
	}
	if state.Active && !DedicatedAddress(state.Addr) {
		return errors.New("DNS WARP: в журнале указан недопустимый адрес")
	}
	if len(names) != 0 && state.Active && state.Addr != r.Addr {
		return errors.New("DNS WARP: верните прежний WARP_AWG_DNS_ADDR и переключитесь на USQUE перед сменой адреса")
	}
	if !state.Active {
		if !DedicatedAddress(r.Addr) {
			return errors.New("DNS WARP: укажите WARP_AWG_DNS_ADDR как локальный IPv4-адрес роутера и отдельный порт")
		}
		state = journal{Active: true, Addr: r.Addr}
		if err := r.Store.SaveJSON(registration, state); err != nil {
			return err
		}
	}
	r.mu.RLock()
	checkDNS := !r.bound || !slices.Equal(r.names, names)
	r.mu.RUnlock()
	if len(names) > 0 {
		if err := r.enable(ctx, names, block); err != nil {
			return err
		}
	}
	previous, owned := slices.Clone(state.Names), slices.Clone(state.Owned)
	changes, err := r.reconcileDNS(ctx, &state, names)
	if err != nil {
		return err
	}
	if len(names) > 0 && (checkDNS || changes.added != 0) {
		if err := r.verify(ctx, names[0]); err != nil {
			r.mu.Lock()
			r.bound = false
			r.mu.Unlock()
			return err
		}
		r.mu.Lock()
		r.bound = true
		r.mu.Unlock()
	}
	if len(names) == 0 {
		if err := r.disable(ctx); err != nil {
			return err
		}
		if err := r.Store.SaveJSON(registration, journal{}); err != nil {
			return err
		}
		slog.Info("очистка прежних DNS-привязок WARP", "адрес", state.Addr, "удалено", changes.removed,
			"сохранено без подтверждения принадлежности", changes.preserved)
		return nil
	}
	if !slices.Equal(previous, names) || !slices.Equal(owned, state.Owned) {
		state.Names = names
		return r.Store.SaveJSON(registration, state)
	}
	return nil
}

type dnsChanges struct{ added, removed, preserved int }

func (r *Routing) reconcileDNS(ctx context.Context, state *journal, names []string) (dnsChanges, error) {
	var changes dnsChanges
	observed, err := r.RCI.ScopedNameServers(ctx, state.Addr)
	if err != nil {
		return changes, err
	}
	for _, name := range names {
		if slices.Contains(observed, name) {
			continue
		}
		if err := r.RCI.ScopedNameServer(ctx, state.Addr, name, true); err != nil {
			return changes, err
		}
		changes.added++
		if !slices.Contains(state.Owned, name) {
			state.Owned = append(state.Owned, name)
			if err := r.Store.SaveJSON(registration, state); err != nil {
				repair, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
				defer cancel()
				return changes, errors.Join(err, r.RCI.ScopedNameServer(repair, state.Addr, name, false))
			}
		}
	}
	var removed []string
	for _, name := range state.Owned {
		if slices.Contains(names, name) || !slices.Contains(observed, name) {
			continue
		}
		if err := r.RCI.ScopedNameServer(ctx, state.Addr, name, false); err != nil {
			return changes, err
		}
		removed = append(removed, name)
		changes.removed++
	}
	if len(removed) != 0 {
		current, err := r.RCI.ScopedNameServers(ctx, state.Addr)
		if err != nil {
			return changes, err
		}
		for _, name := range removed {
			if slices.Contains(current, name) {
				return changes, errors.New("DNS WARP: KeeneticOS ещё не подтвердил удаление привязок")
			}
		}
	}
	for _, name := range state.Names {
		if !slices.Contains(state.Owned, name) && !slices.Contains(names, name) && slices.Contains(observed, name) {
			changes.preserved++
		}
	}
	state.Owned = slices.DeleteFunc(state.Owned, func(name string) bool { return !slices.Contains(names, name) })
	return changes, nil
}

func (r *Routing) enable(ctx context.Context, names []string, block bool) error {
	if err := r.Check(ctx); err != nil {
		return err
	}
	policy := "direct"
	if block {
		policy = "block"
	}
	if _, err := r.Script.ActionWithInput(ctx, "route-enable", policy+"\n"); err != nil {
		return err
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.names, r.block = names, block
	if r.cancel == nil {
		closeDNS, err := dns.StartScoped(r.Addr, r.paths, r.covers, record, r.verifiedAnswer)
		if err != nil {
			return err
		}
		r.cancel = closeDNS
	}
	return nil
}

func (r *Routing) disable(ctx context.Context) error {
	if err := r.Script.Action(ctx, "route-disable"); err != nil {
		return err
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.cancel != nil {
		r.cancel()
		r.cancel = nil
	}
	r.names = nil
	r.bound = false
	return nil
}

func (r *Routing) paths() []dns.Path {
	r.mu.RLock()
	defer r.mu.RUnlock()
	if !r.block {
		if _, err := net.InterfaceByName("awg0"); err != nil {
			return []dns.Path{{Name: dns.PathDirect}}
		}
	}
	return []dns.Path{{Name: dns.ViaWarp, Iface: "awg0"}}
}

func (r *Routing) covers(name string) bool {
	r.mu.RLock()
	defer r.mu.RUnlock()
	for _, domain := range r.names {
		if name == domain || strings.HasSuffix(name, "."+domain) {
			return true
		}
	}
	return false
}

func (r *Routing) verifiedAnswer(name string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if name == r.verifyName && r.verifyDone != nil {
		close(r.verifyDone)
		r.verifyDone = nil
	}
}

// Keenetic applies DNS registrations asynchronously and can answer the client
// before the scoped forwarder finishes. Try fresh names after a missed probe.
func (r *Routing) verify(ctx context.Context, domain string) error {
	var err error
	for range 3 {
		probe, cancel := context.WithTimeout(ctx, 2500*time.Millisecond)
		err = r.verifyOnce(probe, domain)
		cancel()
		if err == nil {
			return nil
		}
		if ctx.Err() != nil {
			break
		}
	}
	return err
}

func (r *Routing) verifyOnce(ctx context.Context, domain string) error {
	var nonce [4]byte
	if _, err := rand.Read(nonce[:]); err != nil {
		return err
	}
	name := fmt.Sprintf("nuxk-%x.%s", nonce, domain)
	id := binary.BigEndian.Uint16(nonce[:])
	query, err := dns.Query(id, name, dns.TypeA)
	if err != nil {
		return errors.New("DNS WARP: не удалось создать проверочный запрос")
	}
	done := make(chan struct{})
	r.mu.Lock()
	r.verifyName, r.verifyDone = name, done
	r.mu.Unlock()
	defer func() {
		r.mu.Lock()
		r.verifyName, r.verifyDone = "", nil
		r.mu.Unlock()
	}()

	c, err := (&net.Dialer{}).DialContext(ctx, "udp4", r.RouterDNS)
	if err != nil {
		return fmt.Errorf("DNS WARP: DNS Keenetic недоступен: %w", err)
	}
	defer c.Close()
	deadline, _ := ctx.Deadline()
	_ = c.SetDeadline(deadline)
	if _, err := c.Write(query); err != nil {
		return err
	}
	var response [4096]byte
	n, err := c.Read(response[:])
	if err != nil {
		return fmt.Errorf("DNS WARP: Keenetic не ответил на проверочный запрос: %w", err)
	}
	parsed, err := dns.Parse(response[:n])
	if err != nil || binary.BigEndian.Uint16(response[:2]) != id || dns.QName(response[:n]) != name ||
		(parsed.Rcode != dns.RcodeNoError && parsed.Rcode != dns.RcodeNXDomain) {
		return errors.New("DNS WARP: Keenetic вернул ошибку в ответ на проверочный запрос")
	}
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return errors.New("DNS WARP: выделенный DNS не подтвердил ответ на проверочный запрос")
	}
}

func record(ctx context.Context, addrs []netip.Addr, ttl uint32) error {
	var batch strings.Builder
	timeout := max(1, min(ttl, 2147483)) // ipset's timeout limit is about 24 days
	for _, addr := range addrs {
		fmt.Fprintf(&batch, "add %s %s timeout %d -exist\n", set4, addr.String(), timeout)
	}
	cmd := exec.CommandContext(ctx, "ipset", "restore")
	cmd.Stdin = strings.NewReader(batch.String())
	return cmd.Run()
}
