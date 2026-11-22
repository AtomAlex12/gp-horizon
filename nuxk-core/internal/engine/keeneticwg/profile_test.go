package keeneticwg

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

const privateKey = "AQEBAQEBAQEBAQEBAQEBAQEBAQEBAQEBAQEBAQEBAQE="
const publicKey = "pOCSkrZRwni5dyxWn1+puxPZBrRqtoyd+dwrRAn4ogk="
const peerKey = "AgICAgICAgICAgICAgICAgICAgICAgICAgICAgICAgI="

func TestNativeProfileStageAndRestore(t *testing.T) {
	for _, fail := range []bool{false, true} {
		t.Run(fmt.Sprint(fail), func(t *testing.T) {
			a := New("Wireguard0", "nwg0")
			endpoint := "198.18.5.4:51500"
			keepalive := "11"
			a.run = func(_ context.Context, command string) (string, error) {
				switch command {
				case "show interface Wireguard0":
					return "id: Wireguard0\ntype: Wireguard\nstate: down\npublic-key: " + publicKey + "\n", nil
				case "show running-config":
					keep := ""
					if keepalive != "" {
						keep = "        keepalive-interval " + keepalive + "\n"
					}
					return "interface Wireguard0\n    description unrelated\n    ip address 192.0.2.11 255.255.255.255\n    wireguard peer " + peerKey + "\n        endpoint " + endpoint + "\n        allow-ips 0.0.0.0/0\n" + keep + "!\n", nil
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
				case prefix + "endpoint 198.18.5.2:51500":
					endpoint = "198.18.5.2:51500"
				case prefix + "endpoint 198.18.5.4:51500":
					endpoint = "198.18.5.4:51500"
				case prefix + "no keepalive-interval":
					keepalive = ""
					if fail {
						return errors.New("simulated lost response")
					}
				case prefix + "keepalive-interval 11":
					keepalive = "11"
				default:
					t.Fatalf("unexpected write command %q", command)
				}
				return nil
			}
			config := []byte("[Interface]\nPrivateKey = " + privateKey + "\nAddress = 192.0.2.11/32\nDNS = 1.1.1.1\n[Peer]\nPublicKey = " + peerKey + "\nEndpoint = 198.18.5.2:51500\nAllowedIPs = 0.0.0.0/0\n")
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			stage, restore, err := a.StageNativeProfile(ctx, "selected", "wg", config)
			if err != nil {
				t.Fatal(err)
			}
			if err = stage(); (err != nil) != fail {
				t.Fatalf("stage error %v", err)
			}
			if !fail && a.ProfileID() != "selected" {
				t.Fatal("missing staged profile")
			}
			cancel()
			if err = restore(); err != nil {
				t.Fatal(err)
			}
			if endpoint != "198.18.5.4:51500" || keepalive != "11" || a.ProfileID() != "" {
				t.Fatal("baseline not restored")
			}
		})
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
		a.run = func(_ context.Context, command string) (string, error) {
			if command == "show running-config" {
				return sample.snapshot, nil
			}
			return "id: Wireguard0\ntype: Wireguard\nstate: down\npublic-key: " + sample.status + "\n", nil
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
	a.run = func(context.Context, string) (string, error) {
		return "id: Wireguard0\ntype: Wireguard\nstate: down\npeer:\n    public-key: " + publicKey + "\n", nil
	}
	status, err := a.nativeStatus(context.Background())
	if err != nil || status.localPublic != "" {
		t.Fatal("nested peer key was treated as local identity")
	}
}

func TestNativeRestoreSkipsWritesWhenFirmwareRejectedChange(t *testing.T) {
	a := New("Wireguard0", "nwg0")
	a.run = func(_ context.Context, command string) (string, error) {
		if command == "show interface Wireguard0" {
			return "id: Wireguard0\ntype: Wireguard\nstate: down\npublic-key: " + publicKey, nil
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
	if err := restore(); err != nil || writes != 1 {
		t.Fatalf("restore returned %v with %d writes", err, writes)
	}
}
