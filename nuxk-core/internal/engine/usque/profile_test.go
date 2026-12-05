package usque

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

type capabilityRunner struct {
	fakeRunner
	value string
	calls int
}

const fixtureMASQUE = `{"private_key":"fixture-key","endpoint_pub_key":"fixture-pub","id":"fixture-device","access_token":"fixture-token","endpoint_v4":"198.51.100.24","endpoint_v6":"2001:db8::1","endpoint_h2_v4":"198.51.100.25","endpoint_h2_v6":"2001:db8::2","ipv4":"172.16.0.2","ipv6":"2001:db8::3"}`

func TestMASQUEStageAndRestoreProfile(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("requires POSIX file modes")
	}
	dir := t.TempDir()
	path := filepath.Join(dir, "horizon-masque.json")
	session := filepath.Join(dir, "session.conf")
	if err := os.WriteFile(session, []byte("legacy-session"), 0600); err != nil {
		t.Fatal(err)
	}
	a := &Adapter{x: &capabilityRunner{value: "1"}, profilePath: path}
	wantFile := func(id, header string) []byte {
		t.Helper()
		if got := a.ProfileID(); got != id {
			t.Fatalf("selected profile = %q, want %q", got, id)
		}
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if !json.Valid(data) || !bytes.HasPrefix(data, []byte(header)) || !bytes.Contains(data, []byte("fixture-key")) {
			t.Fatal("selected file does not contain the expected metadata and USQUE config")
		}
		info, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		if info.Mode().Perm() != 0600 {
			t.Fatalf("profile permissions = %o", info.Mode().Perm())
		}
		return data
	}
	wantAbsent := func() {
		t.Helper()
		if got := a.ProfileID(); got != "" {
			t.Fatalf("unexpected selected profile: %q", got)
		}
		if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("expected no selected file, stat error = %v", err)
		}
	}
	stage, restore, err := a.StageMASQUE("quic-profile", []byte(fixtureMASQUE), "quic.fixture.test", 18443, false, false)
	if err != nil {
		t.Fatal(err)
	}
	wantAbsent()
	if err := stage(); err != nil {
		t.Fatal(err)
	}
	saved := wantFile("quic-profile", "{\"horizon-masque-v1\":\"quic-profile quic.fixture.test 18443 quic 4\",\n")

	stageH2, restoreH2, err := a.StageMASQUE("h2-profile", []byte(fixtureMASQUE), "h2.fixture.test", 18444, true, true)
	if err != nil {
		t.Fatal(err)
	}
	if err := stageH2(); err != nil {
		t.Fatal(err)
	}
	wantFile("h2-profile", "{\"horizon-masque-v1\":\"h2-profile h2.fixture.test 18444 http2 6\",\n")
	if err := restoreH2(); err != nil {
		t.Fatal(err)
	}
	wantSame := func() {
		t.Helper()
		data, err := os.ReadFile(path)
		if err != nil || !bytes.Equal(data, saved) || a.ProfileID() != "quic-profile" {
			t.Fatal("rollback did not restore the exact previous profile")
		}
	}
	wantSame()

	clear, undoClear, err := a.StageMASQUE("", nil, "", 0, false, false)
	if err != nil {
		t.Fatal(err)
	}
	if err := clear(); err != nil {
		t.Fatal(err)
	}
	wantAbsent()
	if err := undoClear(); err != nil {
		t.Fatal(err)
	}
	wantSame()
	if err := restore(); err != nil {
		t.Fatal(err)
	}
	wantAbsent()
	if legacy, err := os.ReadFile(session); err != nil || string(legacy) != "legacy-session" {
		t.Fatal("native session changed")
	}
}

func TestMASQUERejectsInvalidInput(t *testing.T) {
	withoutH2V6 := strings.Replace(fixtureMASQUE, `,"endpoint_h2_v6":"2001:db8::2"`, "", 1)
	for _, tc := range []struct {
		name, id, config, sni string
		port                  int
		h2, v6                bool
	}{
		{"path traversal", "../profile", fixtureMASQUE, "example.org", 443, false, false},
		{"shell syntax in SNI", "valid", fixtureMASQUE, "example.org;exec", 443, false, false},
		{"flag in SNI", "valid", fixtureMASQUE, "--insecure", 443, false, false},
		{"port outside range", "valid", fixtureMASQUE, "example.org", 65536, false, false},
		{"wrong config", "valid", "{\"private_key\":\"fixture-secret\"}", "example.org", 443, false, false},
		{"extra JSON", "valid", fixtureMASQUE + "{}", "example.org", 443, false, false},
		{"missing selected endpoint", "valid", withoutH2V6, "example.org", 443, true, true},
		{"nonempty clear request", "", fixtureMASQUE, "", 0, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := &Adapter{x: &capabilityRunner{value: "1"}, profilePath: filepath.Join(t.TempDir(), "horizon-masque.json")}
			apply, restore, err := a.StageMASQUE(tc.id, []byte(tc.config), tc.sni, tc.port, tc.h2, tc.v6)
			if apply != nil || restore != nil || !errors.Is(err, ErrInvalidMASQUEProfile) {
				t.Fatal("invalid profile was not rejected")
			}
			if strings.Contains(err.Error(), "fixture-secret") {
				t.Fatal("error disclosed a private config value")
			}
		})
	}
}

func TestMASQUERejectsUnsafeStorageAndOldHelper(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "horizon-masque.json")
	a := &Adapter{x: &capabilityRunner{}, profilePath: path}
	reject := func() {
		t.Helper()
		stage, restore, err := a.StageMASQUE("valid", []byte(fixtureMASQUE), "example.org", 443, false, false)
		if stage != nil || restore != nil || !errors.Is(err, ErrMASQUEProfileUnavailable) {
			t.Fatal("the selected helper or storage should be refused")
		}
	}
	reject()
	if runtime.GOOS == "windows" {
		return
	}
	a.x = &capabilityRunner{value: "1"}
	other := filepath.Join(dir, "other.json")
	if err := os.WriteFile(other, []byte("untouched"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(other, path); err != nil {
		t.Fatal(err)
	}
	reject()
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("public"), 0644); err != nil {
		t.Fatal(err)
	}
	reject()
}

func (r *capabilityRunner) KV(ctx context.Context, sub string) (map[string]string, []string, error) {
	if sub != "masque-profile-capability" {
		return r.fakeRunner.KV(ctx, sub)
	}
	r.calls++
	return map[string]string{"masque.profile": r.value}, nil, r.fail
}

func TestMASQUECachesStatusButRechecksBeforeStaging(t *testing.T) {
	helper := &capabilityRunner{value: "1"}
	a := &Adapter{x: helper, profilePath: filepath.Join(t.TempDir(), "horizon-masque.json")}
	if !a.CanStageMASQUE() || !a.CanStageMASQUE() || helper.calls != 1 {
		t.Fatalf("two status reads must use one helper call, got %d", helper.calls)
	}
	helper.value = ""
	stage, restore, err := a.StageMASQUE("valid", []byte(fixtureMASQUE), "example.org", 443, false, false)
	if stage != nil || restore != nil || !errors.Is(err, ErrMASQUEProfileUnavailable) || helper.calls != 2 {
		t.Fatalf("staging must recheck the helper, calls = %d, err = %v", helper.calls, err)
	}
	if a.CanStageMASQUE() || helper.calls != 2 {
		t.Fatalf("status must reflect the stage compatibility check, calls = %d", helper.calls)
	}
}

func TestMASQUERequiresCompatibleHelper(t *testing.T) {
	for _, tc := range []struct {
		name  string
		value string
		err   error
		want  bool
	}{
		{"compatible", "1", nil, true},
		{"old script returns usage", "", nil, false},
		{"other protocol version", "2", nil, false},
		{"probe failure", "1", errors.New("test probe failure"), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := &Adapter{x: &capabilityRunner{fakeRunner: fakeRunner{fail: tc.err}, value: tc.value}}
			adapter, ok := any(a).(interface{ CanStageMASQUE() bool })
			if !ok {
				t.Fatal("adapter does not support checking the MASQUE helper protocol")
			}
			if got := adapter.CanStageMASQUE(); got != tc.want {
				t.Errorf("CanStageMASQUE() = %t, want %t", got, tc.want)
			}
		})
	}
}
