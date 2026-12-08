package keeneticwg

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"
)

const privateKey = "AQEBAQEBAQEBAQEBAQEBAQEBAQEBAQEBAQEBAQEBAQE="
const publicKey = "pOCSkrZRwni5dyxWn1+puxPZBrRqtoyd+dwrRAn4ogk="
const peerKey = "AgICAgICAgICAgICAgICAgICAgICAgICAgICAgICAgI="

func stubNativeStatus(a *Adapter, public func() string) {
	a.readInterface = func(_ context.Context, id string) ([]byte, error) {
		return fmt.Appendf(nil, `{"id":%q,"type":"Wireguard","state":"down","public-key":%q}`, id, public()), nil
	}
}

func TestNativeImportUsesFirmwareCLI(t *testing.T) {
	a := New("Wireguard0", "nwg0")
	payload := []byte("[Interface]\n")
	a.writeProfileCommand = func(context.Context, string) error {
		return errors.New("NDMS rejected import through RCI parse")
	}
	a.run = func(ctx context.Context, line string) (string, error) {
		address, ok := strings.CutPrefix(line, "interface Wireguard0 wireguard import ")
		if !ok {
			t.Fatal("expected NDMS import command")
		}
		readImportedTestProfile(t, ctx, address, payload)
		return "", nil
	}
	if err := a.importConfig(context.Background(), payload, false); err != nil {
		t.Fatal(err)
	}
}

func readImportedTestProfile(t *testing.T, ctx context.Context, address string, want []byte) {
	t.Helper()
	u, err := url.Parse(address)
	if err != nil || u.Scheme != "http" || u.Hostname() != "127.0.0.1" || u.Path == "/" {
		t.Fatal("expected a private loopback import URL")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, address, nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := (&http.Client{Transport: &http.Transport{}}).Do(req)
	if err != nil {
		t.Fatal("NDMS could not fetch the profile")
	}
	defer resp.Body.Close()
	got, err := io.ReadAll(resp.Body)
	if err != nil || resp.StatusCode != http.StatusOK || string(got) != string(want) {
		t.Fatal("NDMS did not receive the original profile")
	}
}

func TestNativeProfileStageAndRestore(t *testing.T) {
	for _, sample := range []struct {
		name, failure    string
		managed          bool
		slowReadback     bool
		baseline, staged string
	}{
		{name: "explicit without priority"},
		{name: "explicit with priority", baseline: "    ip global 77\n", staged: "    ip global 77\n"},
		{name: "managed with internet access disabled", managed: true},
		{name: "managed with priority", managed: true, baseline: "    ip global 77\n", staged: "    ip global 77\n"},
		{name: "slow readback after import", slowReadback: true},
		{name: "lost response", failure: "lost response"},
		{name: "missing address and peer", failure: "missing address and peer"},
	} {
		t.Run(sample.name, func(t *testing.T) {
			a := New("Wireguard0", "nwg0")
			if sample.managed {
				a.inventory = func(context.Context) (map[string]nativeInterface, error) {
					return map[string]nativeInterface{"Wireguard0": {Type: "Wireguard", Description: managedDescription}}, nil
				}
				a.configured.Store(true)
			}
			stubNativeStatus(a, func() string { return publicKey })
			addressSet, peerSet := true, true
			endpoint := "198.18.5.4:51500"
			keepalive := "11"
			asc := ""
			global := sample.baseline
			var pendingReadback bool
			remainingSlowReads := 0
			original := "[Interface]\nPrivateKey = " + privateKey + "\nAddress = 192.0.2.11/32\n"
			tunnel := "Jc = 4\nJmin = 40\nJmax = 70\n[Peer]\nPublicKey = " + peerKey +
				"\nEndpoint = 198.18.5.2:51500\nAllowedIPs = 0.0.0.0/0\n"
			config := []byte(original + "DNS = 1.1.1.1\nTable = off\n" + tunnel)
			a.run = func(ctx context.Context, command string) (string, error) {
				if address, ok := strings.CutPrefix(command, "interface Wireguard0 wireguard import "); ok {
					readImportedTestProfile(t, ctx, address, []byte(original+tunnel))
					endpoint, keepalive, asc = "198.18.5.2:51500", "", "    wireguard asc 4 40 70 0 0 11 22 33 44 0 0\n"
					global = "    ip global 1000\n"
					if sample.failure == "missing address and peer" {
						addressSet, peerSet = false, false
					}
					if sample.failure != "" {
						return "", errors.New("simulated lost response")
					}
					pendingReadback = true
					if sample.slowReadback {
						remainingSlowReads = 2
					}
					return "", nil
				}
				switch command {
				case "show version":
					return "release: 5.2.0\n", nil
				case "show interface Wireguard0":
					return "id: Wireguard0\ntype: Wireguard\nstate: down\npublic-key: " + publicKey + "\n", nil
				case "show running-config":
					if remainingSlowReads > 0 {
						remainingSlowReads--
						select {
						case <-time.After(3480 * time.Millisecond):
						case <-ctx.Done():
							return "", ctx.Err()
						}
					}
					if pendingReadback {
						pendingReadback = false
						return "interface Wireguard0\n    ip address 192.0.2.11/32\n    wireguard peer " + peerKey +
							"\n        endpoint 198.18.5.4:51500\n        allow-ips 0.0.0.0/0\n        keepalive-interval 11\n!\n", nil
					}
					keep := ""
					if keepalive != "" {
						keep = "        keepalive-interval " + keepalive + "\n"
					}
					out := "interface Wireguard0\n    description unrelated\n" + asc + global
					if addressSet {
						out += "    ip address 192.0.2.11 255.255.255.255\n"
					}
					if peerSet {
						out += "    wireguard peer " + peerKey + "\n        endpoint " + endpoint + "\n        allow-ips 0.0.0.0/0\n" + keep
					}
					return out + "!\n", nil
				default:
					t.Fatalf("unexpected read command %q", command)
					return "", nil
				}
			}
			a.writeProfileCommand = func(ctx context.Context, command string) error {
				if err := ctx.Err(); err != nil {
					return err
				}
				prefix := "interface Wireguard0 wireguard peer " + peerKey + " "
				switch command {
				case "interface Wireguard0 ip address 192.0.2.11 255.255.255.255":
					addressSet = true
				case strings.TrimSpace(prefix):
					peerSet = true
				case prefix + "allow-ips 0.0.0.0 0.0.0.0":
				case "interface Wireguard0 no ip global":
					global = ""
				case "interface Wireguard0 ip global 1":
					global = "    ip global 1\n"
				case "interface Wireguard0 ip global 77":
					global = "    ip global 77\n"
				case "interface Wireguard0 no wireguard asc":
					asc = ""
				case prefix + "endpoint 198.18.5.4:51500":
					endpoint = "198.18.5.4:51500"
				case prefix + "keepalive-interval 11":
					keepalive = "11"
				default:
					t.Fatalf("unexpected write command %q", command)
				}
				return nil
			}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			stage, restore, err := a.StageNativeProfile(ctx, "selected", "awg", config)
			if err != nil {
				t.Fatal(err)
			}
			if err = stage(); (err != nil) != (sample.failure != "") {
				t.Fatalf("stage error %v", err)
			}
			if sample.failure == "" && (a.ProfileID() != "selected" || global != sample.staged) {
				t.Fatal("staged profile lacks the expected global setting")
			}
			cancel()
			if err = restore(); err != nil {
				t.Fatal(err)
			}
			if !addressSet || !peerSet || endpoint != "198.18.5.4:51500" || keepalive != "11" || asc != "" || global != sample.baseline || a.ProfileID() != "" {
				t.Fatal("baseline not restored")
			}
		})
	}
}

func TestNativeRestoreUsesFirmwareAllowedNetworkSyntax(t *testing.T) {
	a := New("Wireguard2", "nwg2")
	a.run = func(_ context.Context, line string) (string, error) {
		if line != "show running-config" {
			t.Fatalf("unexpected CLI read %q", line)
		}
		return "interface Wireguard2\n    ip address 192.0.2.11 255.255.255.255\n    wireguard peer " + peerKey +
			"\n        endpoint 198.18.5.4:51500\n        allow-ips 192.0.2.0 255.255.255.0\n        allow-ips 2001:db8:1:: 48\n!\n", nil
	}
	baseline, err := a.readNativeProfile(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	current := baseline
	current.allowed = []string{"198.51.100.0/24", "2001:db8:2::/48"}
	prefix := "interface Wireguard2 wireguard peer " + peerKey + " "
	want := []string{
		prefix + "no allow-ips 198.51.100.0 255.255.255.0",
		prefix + "no allow-ips 2001:db8:2:: 48",
		prefix + "allow-ips 192.0.2.0 255.255.255.0",
		prefix + "allow-ips 2001:db8:1:: 48",
	}
	var writes []string
	a.writeProfileCommand = func(_ context.Context, line string) error {
		writes = append(writes, line)
		return nil
	}
	if err := a.changeNativeProfile(t.Context(), current, baseline); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(writes, want) {
		t.Fatalf("restore commands = %q, want %q", writes, want)
	}
}

func TestNativeProfileRejectsNonReversibleInputs(t *testing.T) {
	config := "[Interface]\nPrivateKey = " + privateKey + "\nAddress = 192.0.2.11/32\n[Peer]\nPublicKey = " + peerKey + "\nEndpoint = 198.18.5.2:51500\nAllowedIPs = 0.0.0.0/0\n"
	baseline := "interface Wireguard0\n    ip address 192.0.2.11/32\n    wireguard peer " + peerKey + "\n        endpoint 198.18.5.4:51500\n        allow-ips 0.0.0.0/0\n!\n"
	for _, sample := range []struct{ status, config, snapshot string }{
		{"", config, baseline},
		{peerKey, config, baseline},
		{publicKey, strings.Replace(config, peerKey, privateKey, 1), baseline},
		{publicKey, config + "PresharedKey = " + privateKey + "\n", baseline},
		{publicKey, config, strings.Replace(baseline, "!\n", "    wireguard peer "+privateKey+"\n!\n", 1)},
	} {
		a := New("Wireguard0", "nwg0")
		stubNativeStatus(a, func() string { return sample.status })
		a.run = func(_ context.Context, command string) (string, error) {
			if command == "show version" {
				return "release: 5.2.0\n", nil
			}
			if command == "show running-config" {
				return sample.snapshot, nil
			}
			return "", errors.New("unexpected CLI command")
		}
		a.writeProfileCommand = func(context.Context, string) error { t.Fatal("unexpected write"); return nil }
		if _, _, err := a.StageNativeProfile(context.Background(), "id", "wg", []byte(sample.config)); err == nil || strings.Contains(err.Error(), privateKey) {
			t.Fatalf("expected sanitized rejection, got %v", err)
		}
	}
}

func TestProfileRCIRequiresExplicitSuccess(t *testing.T) {
	for _, sample := range []struct {
		body    string
		success bool
	}{
		{`{"parse":{"status":[{"status":"message","code":"0"}]}}`, true},
		{`{"parse":{"status":[{"status":"message","code":"0"},{"status":"error","message":"secret detail"}]}}`, false},
		{`{"parse":{}}`, false},
		{`{"parse":{"status":[{"message":"secret detail"}]}}`, false},
		{`{"parse":{"status":[{"status":"unknown"}]}}`, false},
	} {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method != http.MethodPost || r.Header.Get("Content-Type") != "application/json" {
				t.Error("expected a JSON POST")
			}
			fmt.Fprint(w, sample.body)
		}))
		err := postNativeProfileCommand(context.Background(), server.Client(), server.URL, "interface Wireguard0 ip mtu 1280")
		server.Close()
		if (err == nil) != sample.success || err != nil && err != errNativeWrite {
			t.Fatalf("unexpected status for %s: %v", sample.body, err)
		}
	}
}

func TestNativeStatusDoesNotAcceptPeerPublicKey(t *testing.T) {
	a := New("Wireguard0", "nwg0")
	a.readInterface = func(context.Context, string) ([]byte, error) {
		return fmt.Appendf(nil, `{"id":"Wireguard0","type":"Wireguard","state":"down","wireguard":{"peer":[{"public-key":%q}]}}`, publicKey), nil
	}
	status, err := a.nativeStatus(context.Background())
	if err != nil || status.localPublic != "" {
		t.Fatal("nested peer key was treated as local identity")
	}
}

func TestNativeStatusReadsLocalWireGuardPublicKey(t *testing.T) {
	a := New("Wireguard0", "nwg0")
	a.readInterface = func(context.Context, string) ([]byte, error) {
		return fmt.Appendf(nil, `{"id":"Wireguard0","type":"Wireguard","state":"down","wireguard":{"public-key":%q,"peer":[{"public-key":%q}]}}`, publicKey, peerKey), nil
	}
	status, err := a.nativeStatus(t.Context())
	if err != nil || status.localPublic != publicKey {
		t.Fatal("native WireGuard interface key was not identified")
	}
}

func TestNativeStatusReadsHopperSnapshot(t *testing.T) {
	a := New("Wireguard15", "nwg15")
	a.readInterface = func(_ context.Context, id string) ([]byte, error) {
		if id != "Wireguard15" {
			t.Fatalf("unexpected interface %q", id)
		}
		return fmt.Appendf(nil, `{"id":"Wireguard15","type":"Wireguard","state":"down","wireguard":{"public-key":%q}}`, publicKey), nil
	}
	a.run = func(context.Context, string) (string, error) {
		return "               id: Wireguard15\n             type: Wireguard\n            state: down\n" +
			"        wireguard: \n           public-key: " + publicKey + "\n", nil
	}
	status, err := a.nativeStatus(t.Context())
	if err != nil || status.running || status.localPublic != publicKey {
		t.Fatalf("Hopper snapshot failed: got running=%v, error=%v", status.running, err)
	}
	info, err := a.Info(t.Context())
	if err != nil || info.Running {
		t.Fatalf("Hopper CLI status failed: got running=%v, error=%v", info.Running, err)
	}
}

func TestNativeASCReadbackAcceptsNDMS52Variant(t *testing.T) {
	const readback = `4 40 70 0 0 1-1 2-3 4 5 0 0 "<b 0xa1>" "" "" "" "" "" 0 0 0 0 0 0 0 0 0 0 0 0 0 0`
	asc, ok := canonicalASC(readback)
	if !ok || !strings.HasPrefix(asc, `4 40 70 0 0 1 2-3 4 5 0 0 "<b 0xa1>"`) {
		t.Fatal("unexpected ASC 3.1 readback")
	}
}

func TestNativeRestoreSkipsWritesWhenFirmwareRejectedChange(t *testing.T) {
	a := New("Wireguard0", "nwg0")
	stubNativeStatus(a, func() string { return publicKey })
	imports := 0
	a.run = func(_ context.Context, command string) (string, error) {
		if strings.HasPrefix(command, "interface Wireguard0 wireguard import ") {
			imports++
			return "", errors.New("import was rejected")
		}
		if command == "show version" {
			return "release: 5.2.0\n", nil
		}
		return "interface Wireguard0\n    ip address 192.0.2.11/32\n    wireguard peer " + peerKey +
			"\n        endpoint 198.18.5.4:51500\n        allow-ips 0.0.0.0/0\n!\n", nil
	}
	writes := 0
	a.writeProfileCommand = func(context.Context, string) error {
		writes++
		return errors.New("write was rejected")
	}
	config := "[Interface]\nPrivateKey = " + privateKey + "\nAddress = 192.0.2.11/32\n[Peer]\nPublicKey = " + peerKey +
		"\nEndpoint = 198.18.5.2:51500\nAllowedIPs = 0.0.0.0/0\n"
	stage, restore, err := a.StageNativeProfile(context.Background(), "selected", "wg", []byte(config))
	if err != nil {
		t.Fatal(err)
	}
	if err := stage(); err != errNativeWrite {
		t.Fatalf("stage returned %v", err)
	}
	if err := restore(); err != nil || imports != 1 || writes != 0 {
		t.Fatalf("restore returned %v after %d imports with %d RCI writes", err, imports, writes)
	}
}

func TestNativeProfileRejectsOldFirmwareBeforeWriting(t *testing.T) {
	a := New("Wireguard0", "nwg0")
	a.run = func(context.Context, string) (string, error) {
		return "release: 5.1.10\n", nil
	}
	a.writeProfileCommand = func(context.Context, string) error {
		t.Fatal("profile written on unsupported firmware")
		return nil
	}
	_, _, err := a.StageNativeProfile(t.Context(), "chosen", "awg", []byte(provisionProfile))
	if err == nil || !strings.Contains(err.Error(), "5.2.0") {
		t.Fatalf("want a firmware version error, got %v", err)
	}
}
