package nfqws2

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net"
	"os/exec"
	"slices"
	"strings"
	"sync"
	"time"

	"nuxk.dev/horizon/core/internal/engine"
)

type deviceScopeRunner interface {
	ActionWithInput(context.Context, string, string) (string, error)
}

// DeviceScope applies an address-independent selection to NFQWS2. The
// Keenetic-specific verification and changes live in the NFQWS2 adapter shim.
type DeviceScope struct {
	runner    deviceScopeRunner
	mutations *sync.Mutex
}

type scopeCommand struct {
	script           string
	manualNativeWarp string
}

func (s scopeCommand) ActionWithInput(ctx context.Context, action, input string) (string, error) {
	cmd := exec.CommandContext(ctx, s.script, action)
	cmd.Env = append(cmd.Environ(), "NUXK_NATIVE_WARP_IFACE="+s.manualNativeWarp)
	cmd.Stdin = strings.NewReader(input)
	var out bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &out
	cmd.WaitDelay = 3 * time.Second // close inherited pipes after the shim exits
	if err := cmd.Run(); err != nil && !errors.Is(err, exec.ErrWaitDelay) {
		message := strings.TrimSpace(out.String())
		return "", &engine.ScriptError{Script: s.script, Args: []string{action}, Err: err, Output: message}
	}
	return out.String(), nil
}

func (a *Adapter) DeviceScope(script, manualNativeWarp string) *DeviceScope {
	if script == "" {
		return nil
	}
	return &DeviceScope{runner: scopeCommand{script: script, manualNativeWarp: manualNativeWarp}, mutations: &a.mutations}
}

func (s *DeviceScope) Apply(ctx context.Context, mode string, ids []string) error {
	return s.change(ctx, "apply-device-scope", mode, ids)
}

func (s *DeviceScope) Check(ctx context.Context, mode string, ids []string) error {
	return s.change(ctx, "check-device-scope", mode, ids)
}

func (s *DeviceScope) ApplyHorizon(ctx context.Context, mode string, ids []string) error {
	if mode == "all" {
		return s.Apply(ctx, mode, ids)
	}
	return s.change(ctx, "apply-horizon-scope", mode, ids)
}

func (s *DeviceScope) CheckHorizon(ctx context.Context, mode string, ids []string) error {
	return s.change(ctx, "check-horizon-scope", mode, ids)
}

func (s *DeviceScope) AdoptHorizon(ctx context.Context, mode string, ids []string) error {
	return s.change(ctx, "adopt-horizon-scope", mode, ids)
}

func (s *DeviceScope) CheckNativeHorizon(ctx context.Context, mode string, ids []string) error {
	return s.change(ctx, "check-native-horizon-scope", mode, ids)
}

// NativeHorizon returns nil when the managed policy has not been installed.
func (s *DeviceScope) NativeHorizon(ctx context.Context) ([]string, error) {
	output, err := s.runner.ActionWithInput(ctx, "read-horizon-selection", "")
	if err != nil {
		return nil, err
	}
	lines := strings.Fields(output)
	if len(lines) == 1 && lines[0] == "unconfigured" {
		return nil, nil
	}
	if len(lines) == 0 || lines[0] != "configured" {
		return nil, errors.New("не удалось прочитать политику Horizon в Keenetic")
	}
	ids := make([]string, 0, len(lines)-1)
	for _, line := range lines[1:] {
		mac, err := net.ParseMAC(line)
		if err != nil || len(mac) != 6 || mac[0]&1 != 0 || mac.String() == "00:00:00:00:00:00" {
			return nil, fmt.Errorf("Keenetic вернул некорректный MAC-адрес %q", line)
		}
		ids = append(ids, mac.String())
	}
	slices.Sort(ids)
	return slices.Compact(ids), nil
}

func (s *DeviceScope) change(ctx context.Context, action, mode string, ids []string) error {
	if mode != "all" && mode != "selected" && mode != "excluded" {
		return fmt.Errorf("неизвестный режим NFQWS2 %q", mode)
	}
	if mode == "all" && len(ids) != 0 {
		return errors.New("режим всех устройств NFQWS2 не принимает список")
	}
	input := make([]string, 0, len(ids)+1)
	for _, id := range ids {
		mac, err := net.ParseMAC(id)
		if err != nil || len(mac) != 6 || mac[0]&1 != 0 || !slices.ContainsFunc(mac, func(b byte) bool { return b != 0 }) {
			return fmt.Errorf("недопустимый MAC-адрес устройства %q", id)
		}
		input = append(input, mac.String())
	}
	slices.Sort(input)
	input = slices.Compact(input)
	if s == nil {
		return errors.New("NFQWS2 недоступен на этом узле")
	}
	// The stock configuration is replaced as a whole by both the policy and
	// strategy commands. Serialize them with engine restarts as well.
	if s.mutations != nil {
		s.mutations.Lock()
		defer s.mutations.Unlock()
	}
	// A browser disconnect must not interrupt the shim's change or rollback.
	_, err := s.runner.ActionWithInput(context.WithoutCancel(ctx), action, mode+"\n"+strings.Join(input, "\n")+"\n")
	return err
}
