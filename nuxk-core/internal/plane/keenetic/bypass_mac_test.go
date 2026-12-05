package keenetic

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"testing"
)

const fakeBypassSet = "NUXK_HORIZON_BYPASS"

func TestBypassMACsSwap(t *testing.T) {
	ctx := context.Background()
	var calls []string
	var stage string
	run := func(_ context.Context, cmd string, args ...string) (string, error) {
		if cmd == "iptables" {
			return "-P PREROUTING ACCEPT\n-A PREROUTING -m set ! --match-set NUXK_HORIZON_BYPASS src -j MARK --set-xmark 0x3a4e0000/0xffffffff\n", nil
		}
		if args[0] == "create" && args[1] != fakeBypassSet {
			stage = args[1]
			if len(stage) > 31 || len(args) != 5 {
				t.Fatalf("stage create is not unique: %v", args)
			}
		}
		calls = append(calls, strings.Join(args, " "))
		return "", nil
	}
	err := NewBypassMACs(run).Replace(ctx, []string{"12:00:00:00:00:09", "02-00-00-00-00-0A", "02:00:00:00:00:0a"})
	if err != nil {
		t.Fatal(err)
	}
	want := []string{
		"create " + fakeBypassSet + " hash:mac maxelem 4096 -exist",
		"create " + stage + " hash:mac maxelem 4096",
		"add " + stage + " 02:00:00:00:00:0a",
		"add " + stage + " 12:00:00:00:00:09",
		"swap " + stage + " " + fakeBypassSet,
		"destroy " + stage,
	}
	if !reflect.DeepEqual(calls, want) {
		t.Fatalf("operations = %v, want %v", calls, want)
	}
}

func TestBypassMACsRejectsLegacyAWGRules(t *testing.T) {
	const legacy = "-A PREROUTING -m set --match-set NUXK_WARP_AWG4 dst -j MARK --set-xmark 0x3a4e0000/0xffffffff"
	const protected = "-A PREROUTING -m set ! --match-set NUXK_HORIZON_BYPASS src -j MARK --set-xmark 0x3a4e0000/0xffffffff"
	for _, rule := range []string{
		legacy,
		protected + "\n" + legacy,
		strings.Replace(protected, "! --match-set", "--match-set", 1),
		strings.Replace(protected, " src ", " dst ", 1),
		strings.Replace(legacy, "--set-xmark 0x3a4e0000/0xffffffff", "--set-mark 0x3a4e0000", 1),
		strings.Replace(legacy, " -j MARK", ` -m comment --comment "-m set ! --match-set NUXK_HORIZON_BYPASS src" -j MARK`, 1),
	} {
		var swapped bool
		run := func(_ context.Context, cmd string, args ...string) (string, error) {
			if cmd == "iptables" {
				return rule, nil
			}
			swapped = swapped || args[0] == "swap"
			return "", nil
		}
		macs := NewBypassMACs(run)
		if err := macs.Check(context.Background()); err == nil {
			t.Errorf("Check accepted %q", rule)
		}
		if err := macs.Replace(context.Background(), []string{"02:00:00:00:00:01"}); err == nil || swapped {
			t.Errorf("Replace did not reject %q before swap", rule)
		}
		if err := macs.Replace(context.Background(), nil); err != nil || !swapped {
			t.Errorf("Clear under legacy AWG should be permitted, got %v", err)
		}
	}
}

func TestBypassMACsFailureLeavesLiveSetAlone(t *testing.T) {
	for _, failure := range []string{"create", "add", "swap"} {
		t.Run(failure, func(t *testing.T) {
			var destroyed bool
			var swapping bool
			run := func(_ context.Context, cmd string, args ...string) (string, error) {
				if cmd == "iptables" {
					return "", nil
				}
				if args[0] == "destroy" {
					if args[1] == fakeBypassSet {
						t.Fatal("attempt to destroy live set")
					}
					destroyed = true
				}
				swapping = swapping || args[0] == "swap"
				if args[0] == failure {
					return "", errors.New("router unavailable")
				}
				return "", nil
			}
			err := NewBypassMACs(run).Replace(context.Background(), []string{"02:00:00:00:00:01"})
			if err == nil || destroyed != (failure != "create") || swapping != (failure == "swap") {
				t.Fatalf("error %v, staging cleanup %t, swap attempted %t", err, destroyed, swapping)
			}
		})
	}
}

func TestBypassMACsRejectsMalformedClientBeforeCommands(t *testing.T) {
	run := func(_ context.Context, command string, params ...string) (string, error) {
		t.Fatalf("unexpected command %s %v", command, params)
		return "", nil
	}
	for _, id := range []string{"-exist", "00:00:00:00:00:00", "01:00:00:00:00:00", "02:00:00:00:00:00:00:00"} {
		if err := NewBypassMACs(run).Replace(context.Background(), []string{id}); err == nil {
			t.Errorf("accepted invalid device %q", id)
		}
	}
}

const fakeAWGSelected = "NUXK_HORIZON_SELECTED"
const fakeAWGMode = "NUXK_HORIZON_AWG_MODE"

func TestAWGSelectionActivatesAfterAllowlistSwap(t *testing.T) {
	var calls []string
	var modeActive bool
	fake := func(_ context.Context, command string, args ...string) (string, error) {
		if command == "iptables" {
			return "-A PREROUTING -m set --match-set NUXK_HORIZON_AWG_MODE dst -m set --match-set NUXK_HORIZON_SELECTED src -j MARK --set-xmark 0x3a4e0000/0xffffffff\n" +
				"-A PREROUTING -m set ! --match-set NUXK_HORIZON_AWG_MODE dst -j MARK --set-xmark 0x3a4e0000/0xffffffff\n", nil
		}
		if args[0] == "list" && args[1] == "-n" {
			return fakeAWGSelected + "\n" + fakeAWGMode, nil
		}
		if args[0] == "save" && modeActive {
			return "add " + fakeAWGMode + " 0.0.0.0/1\nadd " + fakeAWGMode + " 128.0.0.0/1\n", nil
		}
		switch args[0] {
		case "swap":
			calls = append(calls, "swap "+args[2])
			modeActive = modeActive || args[2] == fakeAWGMode
		case "add":
			calls = append(calls, "add "+args[2])
		case "flush":
			calls = append(calls, "flush "+args[1])
		}
		return "", nil
	}
	b := NewBypassMACs(fake)
	ctx := context.Background()
	if err := b.PrepareSelection(ctx, nil); err != nil {
		t.Fatal(err)
	}
	if err := b.ReplaceSelection(ctx, []string{"02:00:00:00:00:01"}); err != nil {
		t.Fatal(err)
	}
	if err := b.PrepareSelection(ctx, nil); err != nil {
		t.Fatal(err)
	}
	if err := b.ClearSelection(ctx); err != nil {
		t.Fatal(err)
	}
	want := []string{
		"add 0.0.0.0/1", "add 128.0.0.0/1", "swap " + fakeAWGSelected, "swap " + fakeAWGMode,
		"add 02:00:00:00:00:01", "swap " + fakeAWGSelected, "swap " + fakeAWGSelected,
		"flush " + fakeAWGSelected, "flush " + fakeAWGMode,
	}
	if !reflect.DeepEqual(calls, want) {
		t.Fatalf("operations = %v, want %v", calls, want)
	}
}

func TestAWGSelectionRejectsIncompleteMode(t *testing.T) {
	run := func(_ context.Context, command string, args ...string) (string, error) {
		if command == "iptables" {
			return "", nil
		}
		if args[0] == "save" {
			return "add " + fakeAWGMode + " 0.0.0.0/1\n", nil
		}
		if args[0] != "create" || args[len(args)-1] != "-exist" {
			t.Fatalf("unsafe command after incomplete mode: %s %v", command, args)
		}
		return "", nil
	}
	if err := NewBypassMACs(run).PrepareSelection(context.Background(), nil); err == nil {
		t.Fatal("enabled route selection from a partially populated gate")
	}
}

func TestAWGSelectionDoesNotActivateAfterAllowlistFailure(t *testing.T) {
	run := func(_ context.Context, command string, args ...string) (string, error) {
		if command == "iptables" {
			return "", nil
		}
		switch args[0] {
		case "add":
			if args[2] == "02:00:00:00:00:01" {
				return "", errors.New("router unavailable")
			}
		case "swap":
			t.Fatalf("live set changed after allowlist staging failed: %v", args)
		}
		return "", nil
	}
	if err := NewBypassMACs(run).PrepareSelection(context.Background(), []string{"02:00:00:00:00:01"}); err == nil {
		t.Fatal("enabled route selection after allowlist staging failed")
	}
}

func TestAWGSelectionRejectsLegacyRulesBeforeSwapping(t *testing.T) {
	for _, line := range []string{
		"-A PREROUTING -m set ! --match-set NUXK_HORIZON_BYPASS src -j MARK --set-xmark 0x3a4e0000/0xffffffff",
		"-A PREROUTING -m set --match-set NUXK_HORIZON_AWG_MODE dst -j MARK --set-xmark 0x3a4e0000/0xffffffff",
		"-A PREROUTING -m set --match-set NUXK_HORIZON_AWG_MODE dst -m set ! --match-set NUXK_HORIZON_SELECTED src -j MARK --set-xmark 0x3a4e0000/0xffffffff",
		"-A PREROUTING -m set ! --match-set NUXK_HORIZON_AWG_MODE dst -j MARK --set-xmark 0x3a4e0000/0xffffffff",
	} {
		fake := func(_ context.Context, cmd string, args ...string) (string, error) {
			if cmd == "iptables" {
				return line, nil
			}
			t.Fatalf("kernel set changed before validating the existing rule: %v", args)
			return "", nil
		}
		if err := NewBypassMACs(fake).PrepareSelection(context.Background(), nil); err == nil {
			t.Errorf("accepted unguarded rule %q", line)
		}
	}
}
