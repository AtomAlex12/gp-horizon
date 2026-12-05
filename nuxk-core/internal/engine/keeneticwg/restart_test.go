package keeneticwg

import (
	"context"
	"strings"
	"testing"
)

func TestRestoreNativeProfileAdoptsVerifiedInterfaceWithoutWrites(t *testing.T) {
	for _, scenario := range []string{"matches", "endpoint changed", "key changed", "foreign interface"} {
		t.Run(scenario, func(t *testing.T) {
			description := managedDescription
			endpoint := "198.18.5.2:51500"
			key := publicKey
			switch scenario {
			case "endpoint changed":
				endpoint = "198.18.5.4:51500"
			case "key changed":
				key = peerKey
			}
			read := func(context.Context) (map[string]nativeInterface, error) {
				return map[string]nativeInterface{"Wireguard0": {Type: "Wireguard", Description: description}}, nil
			}
			a, err := newManaged(t.Context(), "Wireguard0", read, supportedFirmware)
			if err != nil {
				t.Fatal(err)
			}
			if scenario == "foreign interface" {
				description = "Private connection"
			}
			a.run = func(_ context.Context, command string) (string, error) {
				switch command {
				case "show interface Wireguard0":
					return "id: Wireguard0\ntype: Wireguard\nstate: down\npublic-key: " + key + "\n", nil
				case "show running-config":
					return strings.Join([]string{
						"interface Wireguard0",
						"    ip address 192.0.2.11 255.255.255.255",
						"    ip mtu 1280",
						"    wireguard asc 4 40 70 0 0 1 2 3 4 0 0",
						"    wireguard peer " + peerKey,
						"        allow-ips 0.0.0.0/0",
						"        endpoint " + endpoint,
						"        keepalive-interval 25",
						"    !", "!", "",
					}, "\n"), nil
				default:
					t.Fatalf("unexpected CLI command %q", command)
					return "", nil
				}
			}
			a.writeProfileCommand = func(context.Context, string) error {
				t.Fatal("restoring an existing profile must not write to Keenetic")
				return nil
			}
			err = a.RestoreProfile(t.Context(), "chosen-profile", "awg", []byte(provisionProfile))
			if scenario == "matches" {
				if err != nil || a.ProfileID() != "chosen-profile" {
					t.Fatalf("restored = %q, error=%v", a.ProfileID(), err)
				}
			} else if err == nil || a.ProfileID() != "" {
				t.Fatalf("adopted a changed connection, error=%v", err)
			}
		})
	}
}
