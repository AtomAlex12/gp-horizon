package keenetic

import (
	"context"
	"crypto/rand"
	"fmt"
	"net"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

// These values are shared with engines/nuxk-amneziawg/warp-awg-device.
const horizonBypassSet = "NUXK_HORIZON_BYPASS"
const horizonSelectedSet = "NUXK_HORIZON_SELECTED"
const horizonAWGModeSet = "NUXK_HORIZON_AWG_MODE"
const horizonAWGMark = 0x3a4e0000
const horizonBypassCapacity = "4096"

var quotedRuleArgument = regexp.MustCompile(`"(?:[^"\\]|\\.)*"`)

// BypassMACs owns the source-address exceptions read by the WARP routing rules.
type BypassMACs struct {
	run Runner
}

func NewBypassMACs(run func(context.Context, string, ...string) (string, error)) *BypassMACs {
	if run == nil {
		run = execRunner
	}
	return &BypassMACs{run: run}
}

// Check probes the hash:mac capability and detects still-active legacy WARP rules.
func (b *BypassMACs) Check(ctx context.Context) error {
	if err := b.checkAWGRules(ctx); err != nil {
		return err
	}
	return b.ensureSet(ctx)
}

func (b *BypassMACs) checkAWGRules(ctx context.Context) error {
	return b.checkAWGGuards(ctx, func(parts []string) bool {
		return hasSetMatch(parts, horizonBypassSet, "src", true) || hasSelectionGuard(parts)
	})
}

func (b *BypassMACs) checkSelectionRules(ctx context.Context) error {
	var inherited, selected bool
	err := b.checkAWGGuards(ctx, func(parts []string) bool {
		switch {
		case hasSelectionGuard(parts):
			selected = true
		case hasSetMatch(parts, horizonAWGModeSet, "dst", true):
			inherited = true
		default:
			return false
		}
		return true
	})
	if err == nil && inherited != selected {
		return fmt.Errorf("правила отбора устройств WARP применены частично, перезапустите WARP с обновлённым драйвером")
	}
	return err
}

func (b *BypassMACs) checkAWGGuards(ctx context.Context, guarded func([]string) bool) error {
	rules, err := b.run(ctx, "iptables", "-w", "-t", "mangle", "-S", "PREROUTING")
	if err != nil {
		return fmt.Errorf("не удалось проверить исключения маршрутизации WARP: %w", err)
	}
	for _, line := range strings.Split(rules, "\n") {
		// Comments serialized by iptables can contain text resembling options.
		parts := strings.Fields(quotedRuleArgument.ReplaceAllString(line, " "))
		for i := 2; i+3 < len(parts); i++ {
			if parts[i] != "-j" || parts[i+1] != "MARK" ||
				(parts[i+2] != "--set-xmark" && parts[i+2] != "--set-mark") {
				continue
			}
			value, _, _ := strings.Cut(parts[i+3], "/")
			mark, _ := strconv.ParseUint(value, 0, 32)
			if mark == horizonAWGMark && !guarded(parts[2:i]) {
				return fmt.Errorf("маршрутизация WARP активна без поддержки отбора устройств, перезапустите WARP с обновлённым драйвером")
			}
		}
	}
	return nil
}

func hasSelectionGuard(parts []string) bool {
	return hasSetMatch(parts, horizonAWGModeSet, "dst", false) &&
		hasSetMatch(parts, horizonSelectedSet, "src", false)
}

func hasSetMatch(parts []string, name, direction string, negate bool) bool {
	pattern := []string{"-m", "set", "--match-set", name, direction}
	if negate {
		pattern = []string{"-m", "set", "!", "--match-set", name, direction}
	}
	for i := 0; i+len(pattern) <= len(parts); i++ {
		if slices.Equal(parts[i:i+len(pattern)], pattern) {
			return true
		}
	}
	return false
}

func (b *BypassMACs) ensureSet(ctx context.Context) error {
	if _, err := b.run(ctx, "ipset", "create", horizonBypassSet, "hash:mac", "maxelem", horizonBypassCapacity, "-exist"); err != nil {
		return fmt.Errorf("обход Horizon недоступен: не удалось подготовить набор ipset hash:mac: %w", err)
	}
	return nil
}

// Replace stages a full list before changing the set referenced by the firewall.
func (b *BypassMACs) Replace(ctx context.Context, ids []string) error {
	macs, err := normalizeMACs(ids)
	if err != nil {
		return err
	}
	if err := b.ensureSet(ctx); err != nil {
		return err
	}
	return b.swapSet(ctx, horizonBypassSet, macOptions(), macs, func(ctx context.Context) error {
		// The user must be able to clear the set even if WARP regressed.
		if len(macs) == 0 {
			return nil
		}
		return b.checkAWGRules(ctx)
	})
}

// PrepareSelection changes userspace AWG to opt-in. Program the allowlist before
// enabling its mode gate, including when the initial allowlist is empty.
func (b *BypassMACs) PrepareSelection(ctx context.Context, ids []string) error {
	macs, active, err := b.selectionState(ctx, ids)
	if err != nil {
		return err
	}
	update := func(ctx context.Context) error {
		return b.swapSet(ctx, horizonSelectedSet, macOptions(), macs, b.checkSelectionRules)
	}
	if active {
		return update(ctx)
	}
	// hash:net does not accept a zero prefix. The two halves cover every IPv4
	// destination, so one atomic swap selects the rule family for all clients.
	return b.swapSet(ctx, horizonAWGModeSet, modeOptions(), []string{"0.0.0.0/1", "128.0.0.0/1"}, update)
}

// ReplaceSelection updates the allowlist atomically, without changing mode.
func (b *BypassMACs) ReplaceSelection(ctx context.Context, ids []string) error {
	macs, active, err := b.selectionState(ctx, ids)
	if err != nil {
		return err
	}
	if !active {
		return fmt.Errorf("режим отбора устройств WARP не активирован")
	}
	return b.swapSet(ctx, horizonSelectedSet, macOptions(), macs, b.checkSelectionRules)
}

func (b *BypassMACs) selectionState(ctx context.Context, ids []string) ([]string, bool, error) {
	macs, err := normalizeMACs(ids)
	if err != nil {
		return nil, false, err
	}
	if err := b.checkSelectionRules(ctx); err != nil {
		return nil, false, err
	}
	if err := b.createPolicySet(ctx, horizonAWGModeSet, modeOptions()); err != nil {
		return nil, false, err
	}
	if err := b.createPolicySet(ctx, horizonSelectedSet, macOptions()); err != nil {
		return nil, false, err
	}
	active, err := b.selectionModeActive(ctx)
	return macs, active, err
}

func (b *BypassMACs) selectionModeActive(ctx context.Context) (bool, error) {
	raw, err := b.run(ctx, "ipset", "save", horizonAWGModeSet)
	if err != nil {
		return false, fmt.Errorf("не удалось проверить режим отбора устройств WARP: %w", err)
	}
	var low, high bool
	for _, line := range strings.Split(raw, "\n") {
		fields := strings.Fields(line)
		if len(fields) == 0 || fields[0] != "add" {
			continue
		}
		if slices.Equal(fields, []string{"add", horizonAWGModeSet, "0.0.0.0/1"}) {
			low = true
		} else if slices.Equal(fields, []string{"add", horizonAWGModeSet, "128.0.0.0/1"}) {
			high = true
		} else {
			return false, fmt.Errorf("набор режима отбора устройств WARP содержит посторонние записи")
		}
	}
	if low != high {
		return false, fmt.Errorf("набор режима отбора устройств WARP заполнен не полностью")
	}
	return low && high, nil
}

// ClearSelection restores inherited AWG behavior. Clear the allowlist before
// dropping the mode gate, so interleaved packets never use stale membership.
func (b *BypassMACs) ClearSelection(ctx context.Context) error {
	list, err := b.run(ctx, "ipset", "list", "-n")
	if err != nil {
		return fmt.Errorf("не удалось проверить наборы устройств WARP: %w", err)
	}
	names := strings.Fields(list)
	for _, name := range []string{horizonSelectedSet, horizonAWGModeSet} {
		if !slices.Contains(names, name) {
			continue
		}
		if _, err := b.run(ctx, "ipset", "flush", name); err != nil {
			return fmt.Errorf("не удалось снять отбор устройств WARP: %w", err)
		}
	}
	return nil
}

func macOptions() []string { return []string{"hash:mac", "maxelem", horizonBypassCapacity} }

func modeOptions() []string { return []string{"hash:net", "family", "inet", "maxelem", "2"} }

func (b *BypassMACs) createPolicySet(ctx context.Context, name string, options []string) error {
	args := append([]string{"create", name}, options...)
	if _, err := b.run(ctx, "ipset", append(args, "-exist")...); err != nil {
		return fmt.Errorf("отбор устройств WARP: не удалось подготовить набор %s: %w", name, err)
	}
	return nil
}

func normalizeMACs(ids []string) ([]string, error) {
	macs := make([]string, 0, len(ids))
	for _, id := range ids {
		mac, err := net.ParseMAC(id)
		if err != nil || len(mac) != 6 || mac[0]&1 != 0 || !slices.ContainsFunc(mac, func(octet byte) bool { return octet != 0 }) {
			return nil, fmt.Errorf("недопустимый MAC-адрес устройства %q", id)
		}
		macs = append(macs, mac.String())
	}
	slices.Sort(macs)
	return slices.Compact(macs), nil
}

func (b *BypassMACs) swapSet(ctx context.Context, name string, options, members []string, check func(context.Context) error) error {
	var nonce [8]byte
	rand.Read(nonce[:])
	stage := fmt.Sprintf("NUXK_HBP_STAGE_%x", nonce)
	if _, err := b.run(ctx, "ipset", append([]string{"create", stage}, options...)...); err != nil {
		return fmt.Errorf("не удалось подготовить временный набор обхода Horizon: %w", err)
	}
	defer func() {
		cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
		defer cancel()
		_, _ = b.run(cleanup, "ipset", "destroy", stage)
	}()
	for _, member := range members {
		if _, err := b.run(ctx, "ipset", "add", stage, member); err != nil {
			return fmt.Errorf("не удалось добавить устройство в набор обхода Horizon: %w", err)
		}
	}
	if check != nil {
		if err := check(ctx); err != nil {
			return err
		}
	}
	if _, err := b.run(ctx, "ipset", "swap", stage, name); err != nil {
		return fmt.Errorf("не удалось применить набор обхода Horizon: %w", err)
	}
	return nil
}
