package keeneticwg

import (
	"context"
	"errors"
	"strings"
	"testing"
)

const provisionProfile = "[Interface]\nPrivateKey = " + privateKey +
	"\nAddress = 192.0.2.11/32\nMTU = 1280\n[Peer]\nPublicKey = " + peerKey +
	"\nEndpoint = 198.18.5.2:51500\nAllowedIPs = 0.0.0.0/0\nPersistentKeepalive = 25\n"

func TestManagedSelectsFreeAndReopensOwned(t *testing.T) {
	inventory := map[string]nativeInterface{
		"OpkgTun0":   {Type: "OpkgTun"},
		"wireguard0": {Type: "Wireguard", Description: "Personal"},
	}
	read := func(context.Context) (map[string]nativeInterface, error) { return inventory, nil }
	for _, scenario := range []struct {
		saved, want string
		configured  bool
	}{
		{want: "Wireguard1"},
		{saved: "Wireguard0"},
	} {
		a, err := newManaged(context.Background(), scenario.saved, read)
		if scenario.want == "" {
			if err == nil {
				t.Fatal("accepted a foreign saved interface")
			}
			continue
		}
		if err != nil || a.NativeInterface() != scenario.want || a.KernelInterface() != "nwg1" ||
			!a.Provisionable() || a.ProfileConfigured() != scenario.configured {
			t.Fatalf("unexpected discovery result %v / %v", a, err)
		}
	}
	inventory["Wireguard4"] = nativeInterface{Type: "Wireguard", Description: "Horizon-WARP-Managed"}
	a, err := newManaged(context.Background(), "Wireguard4", read)
	if err != nil || a.NativeInterface() != "Wireguard4" || !a.ProfileConfigured() {
		t.Fatalf("failed to reopen the owned interface: %v", err)
	}
	inventory["Wireguard0"] = nativeInterface{Type: "Wireguard"}
	if _, err := newManaged(context.Background(), "", read); err == nil {
		t.Fatal("ambiguous router inventory was accepted")
	}
}

func TestManagedStageCreatesAndRestoresOnlyOwnedInterface(t *testing.T) {
	for _, failure := range []string{"", "create response", "key response", "delete response", "wrong public key", "foreign", "owner changed"} {
		t.Run(failure, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			inventory := map[string]nativeInterface{
				"OpkgTun0":   {Type: "OpkgTun"},
				"Wireguard0": {Type: "Wireguard", Description: "Personal"},
			}
			read := func(context.Context) (map[string]nativeInterface, error) { return inventory, nil }
			a, err := newManaged(ctx, "", read)
			if err != nil {
				t.Fatal(err)
			}
			var writes []string
			var address, mtu, asc, peer, endpoint, allowed, keepalive, actualKey string
			a.run = func(_ context.Context, line string) (string, error) {
				switch line {
				case "show running-config":
					out := "interface OpkgTun0\n!\ninterface Wireguard0\n    description Personal\n!\n"
					if item, exists := inventory["Wireguard1"]; exists {
						out += "interface Wireguard1\n    description " + item.Description + "\n"
						for _, entry := range []string{address, mtu, asc, peer, endpoint, allowed, keepalive} {
							if entry != "" {
								out += entry + "\n"
							}
						}
						out += "!\n"
					}
					return out, nil
				case "show interface Wireguard1":
					result := "id: Wireguard1\ntype: Wireguard\nstate: down\n"
					if actualKey == privateKey {
						key := publicKey
						if failure == "wrong public key" {
							key = peerKey
						}
						result += "public-key: " + key + "\n"
					}
					return result, nil
				default:
					t.Fatal("unexpected CLI command")
					return "", nil
				}
			}
			prefix := "interface Wireguard1 "
			peerPrefix := "wireguard peer " + peerKey
			a.writeProfileCommand = func(ctx context.Context, line string) error {
				if err := ctx.Err(); err != nil {
					return err
				}
				writes = append(writes, line)
				switch line {
				case prefix + "description Horizon-WARP-Managed":
					inventory["Wireguard1"] = nativeInterface{Type: "Wireguard", Description: "Horizon-WARP-Managed"}
					if failure == "create response" {
						return errors.New("response lost")
					}
				case prefix + "wireguard private-key " + privateKey:
					actualKey = privateKey
					if failure == "key response" {
						return errors.New("response included " + privateKey)
					}
				case prefix + peerPrefix:
					peer = "    " + peerPrefix
				case prefix + "ip address 192.0.2.11 255.255.255.255":
					address = "    ip address 192.0.2.11 255.255.255.255"
				case prefix + "ip mtu 1280":
					mtu = "    ip mtu 1280"
				case prefix + "wireguard asc 0 0 0 0 0 1 2 3 4 0 0":
					asc = "    wireguard asc 0 0 0 0 0 1 2 3 4 0 0"
				case prefix + peerPrefix + " endpoint 198.18.5.2:51500":
					endpoint = "        endpoint 198.18.5.2:51500"
				case prefix + peerPrefix + " allow-ips 0.0.0.0/0":
					allowed = "        allow-ips 0.0.0.0/0"
				case prefix + peerPrefix + " keepalive-interval 25":
					keepalive = "        keepalive-interval 25"
				case "no interface Wireguard1":
					delete(inventory, "Wireguard1")
					if failure == "delete response" {
						return errors.New("response lost")
					}
				default:
					t.Fatal("unexpected or unsafe RCI write")
				}
				return nil
			}
			info, err := a.Info(ctx)
			if err != nil || info.Running || a.Start(ctx) == nil || len(writes) != 0 {
				t.Fatalf("absent interface was treated as running or changed: %v", err)
			}
			stage, restore, err := a.StageNativeProfile(ctx, "picked", "awg", []byte(provisionProfile))
			if err != nil || len(writes) != 0 {
				t.Fatalf("invalid prepare result: %v", err)
			}
			if failure == "foreign" {
				inventory["Wireguard1"] = nativeInterface{Type: "Wireguard", Description: "Another"}
			}
			wantStageErr := failure == "foreign" || failure == "create response" || failure == "key response" || failure == "wrong public key"
			if err := stage(); (err != nil) != wantStageErr || err != nil && strings.Contains(err.Error(), privateKey) {
				t.Fatalf("unexpected stage result %v", err)
			}
			if !wantStageErr && (!a.ProfileConfigured() || a.ProfileID() != "picked" || endpoint == "" || actualKey != privateKey) {
				t.Fatal("saved profile is not installed")
			}
			if failure == "owner changed" {
				inventory["Wireguard1"] = nativeInterface{Type: "Wireguard", Description: "Another"}
			}
			cancel()
			err = restore()
			if (err != nil) != (failure == "owner changed") {
				t.Fatalf("failed rollback: %v", err)
			}
			_, stillExists := inventory["Wireguard1"]
			if stillExists != (failure == "foreign" || failure == "owner changed") {
				t.Fatal("rollback retained the candidate or removed a foreign interface")
			}
			if inventory["Wireguard0"].Description != "Personal" ||
				failure == "foreign" && len(writes) != 0 || !stillExists && (a.ProfileID() != "" || a.ProfileConfigured()) {
				t.Errorf("foreign or removed profile state changed (%d writes)", len(writes))
			}
		})
	}
}
