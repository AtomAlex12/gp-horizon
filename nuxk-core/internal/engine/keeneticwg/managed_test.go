package keeneticwg

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
)

const provisionProfile = "[Interface]\nPrivateKey = " + privateKey +
	"\nAddress = 192.0.2.11/32\nMTU = 1280\nJc = 4\nJmin = 40\nJmax = 70\n[Peer]\nPublicKey = " + peerKey +
	"\nEndpoint = 198.18.5.2:51500\nAllowedIPs = 0.0.0.0/0\nPersistentKeepalive = 25\n"

func supportedFirmware(context.Context, string) (string, error) {
	return "release: 5.02.C.0.0-2\n", nil
}

func TestManagedDiscoveryLeavesLegacyFirmwareAvailable(t *testing.T) {
	for _, saved := range []string{"", "Wireguard1"} {
		for _, sample := range []struct {
			release string
			err     error
		}{
			{release: "release: 5.1.10\n"},
			{release: "title: 5.2.0\n"},
			{err: errors.New("unavailable")},
		} {
			read := func(context.Context) (map[string]nativeInterface, error) {
				inventory := map[string]nativeInterface{"OpkgTun0": {Type: "OpkgTun"}}
				if saved != "" {
					inventory[saved] = nativeInterface{Type: "Wireguard", Description: managedDescription}
				}
				return inventory, nil
			}
			version := func(context.Context, string) (string, error) { return sample.release, sample.err }
			a, err := newManaged(t.Context(), saved, read, version)
			if a != nil || !errors.Is(err, errNativeImportVersion) {
				t.Fatalf("unsupported firmware selected a managed interface (saved ID %q): %v, %v", saved, a, err)
			}
		}
	}
}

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
		{saved: "Wireguard1", want: "Wireguard1"},
		{saved: "Wireguard0"},
	} {
		a, err := newManaged(context.Background(), scenario.saved, read, supportedFirmware)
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
	a, err := newManaged(context.Background(), "Wireguard4", read, supportedFirmware)
	if err != nil || a.NativeInterface() != "Wireguard4" || !a.ProfileConfigured() {
		t.Fatalf("failed to reopen the owned interface: %v", err)
	}
	inventory["Wireguard0"] = nativeInterface{Type: "Wireguard"}
	if _, err := newManaged(context.Background(), "", read, supportedFirmware); err == nil {
		t.Fatal("ambiguous router inventory was accepted")
	}
}

func TestManagedStageCreatesAndRestoresOnlyOwnedInterface(t *testing.T) {
	for _, failure := range []string{
		"", "recreate manually configured slot", "create rejected", "create response lost", "foreign after create", "mark rejected", "mark response lost",
		"mark ignored", "import response", "global priority rejected", "global priority ignored", "delete response", "wrong public key",
		"WAN missing", "WAN tied", "tunnel as WAN", "WAN lost during import",
		"initial priority rejected", "initial priority ignored",
		"foreign", "owner changed", "marker cleared",
	} {
		t.Run(failure, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			inventory := map[string]nativeInterface{
				"OpkgTun0":   {Type: "OpkgTun"},
				"Wireguard0": {Type: "Wireguard", Description: "Personal"},
			}
			wanJSON := `{"type":"GigabitEthernet","global":true,"defaultgw":true,"priority":700,"connected":"yes"}`
			switch failure {
			case "WAN missing":
				wanJSON = strings.Replace(wanJSON, `"defaultgw":true`, `"defaultgw":false`, 1)
			case "WAN tied":
				wanJSON = strings.Replace(wanJSON, `"priority":700`, `"priority":1`, 1)
			case "tunnel as WAN":
				wanJSON = strings.Replace(wanJSON, `"type":"GigabitEthernet"`, `"type":"OpkgTun"`, 1)
			}
			var wan nativeInterface
			if err := json.Unmarshal([]byte(wanJSON), &wan); err != nil {
				t.Fatal(err)
			}
			inventory["GigabitEthernet1"] = wan
			read := func(context.Context) (map[string]nativeInterface, error) { return inventory, nil }
			a, err := newManaged(ctx, "", read, supportedFirmware)
			if err != nil {
				t.Fatal(err)
			}
			if failure == "recreate manually configured slot" {
				a = New("Wireguard1", "nwg1")
				a.manualInventory = read
			}
			var writes []string
			var address, mtu, asc, peer, endpoint, allowed, keepalive, global, actualKey string
			stubNativeStatus(a, func() string {
				if failure == "wrong public key" {
					return peerKey
				}
				return publicKey
			})
			prefix := "interface Wireguard1 "
			peerPrefix := "wireguard peer " + peerKey
			a.run = func(ctx context.Context, line string) (string, error) {
				if importURL, ok := strings.CutPrefix(line, prefix+"wireguard import "); ok {
					if !managedWireguard(inventory["Wireguard1"]) {
						t.Fatal("import started before the ownership marker appeared in inventory")
					}
					if global != "    ip global 1" {
						t.Error("import started before confirming a lower priority than WAN")
					}
					readImportedTestProfile(t, ctx, importURL, []byte(provisionProfile))
					if !strings.HasSuffix(importURL, "/"+managedDescription+".conf") {
						return "", errors.New("firmware would replace the ownership marker with the profile filename")
					}
					actualKey = privateKey
					peer = "    " + peerPrefix
					address = "    ip address 192.0.2.11 255.255.255.255"
					mtu = "    ip mtu 1280"
					asc = "    wireguard asc 4 40 70 0 0 1 2 3 4 0 0"
					endpoint = "        endpoint 198.18.5.2:51500"
					allowed = "        allow-ips 0.0.0.0 0.0.0.0"
					keepalive = "        keepalive-interval 25"
					global = "    ip global 1000"
					if failure == "WAN lost during import" {
						delete(inventory, "GigabitEthernet1")
					}
					if failure == "import response" {
						return "", errors.New("response included " + privateKey)
					}
					return "", nil
				}
				switch line {
				case "show version":
					return "release: 5.02.C.0.0-2\n", nil
				case "show running-config":
					out := "interface OpkgTun0\n!\ninterface Wireguard0\n    description Personal\n!\n"
					if item, exists := inventory["Wireguard1"]; exists {
						out += "interface Wireguard1\n    description " + item.Description + "\n"
						for _, entry := range []string{address, mtu, global, asc, peer, endpoint, allowed, keepalive} {
							if entry != "" {
								out += entry + "\n"
							}
						}
						out += "!\n"
					}
					return out, nil
				case "show interface Wireguard1":
					if _, present := inventory["Wireguard1"]; !present {
						return "", errors.New("CLI Keenetic: exit status 123")
					}
					return "id: Wireguard1\ntype: Wireguard\nstate: down\n", nil
				default:
					t.Fatal("unexpected CLI command")
					return "", nil
				}
			}
			a.writeProfileCommand = func(ctx context.Context, line string) error {
				if err := ctx.Err(); err != nil {
					return err
				}
				writes = append(writes, line)
				switch line {
				case "interface Wireguard1":
					if _, exists := inventory["Wireguard1"]; exists {
						t.Fatal("creation touched an occupied slot")
					}
					if failure == "create rejected" {
						return errors.New("creation rejected")
					}
					inventory["Wireguard1"] = nativeInterface{Type: "Wireguard"}
					if failure == "create response lost" {
						return errors.New("response lost")
					}
					if failure == "foreign after create" {
						inventory["Wireguard1"] = nativeInterface{Type: "Wireguard", Description: "Another"}
					}
				case prefix + "description Horizon-WARP-Managed":
					item, exists := inventory["Wireguard1"]
					if !exists {
						return errors.New("unable to find Wireguard1")
					}
					if item.Description != "" {
						t.Fatal("marking changed an existing description")
					}
					if failure == "mark rejected" {
						return errors.New("mark rejected")
					}
					if failure == "mark ignored" {
						return nil
					}
					item.Description = "Horizon-WARP-Managed"
					inventory["Wireguard1"] = item
					if failure == "mark response lost" {
						return errors.New("response lost")
					}
				case prefix + "ip global 1":
					if !managedWireguard(inventory["Wireguard1"]) {
						t.Fatal("changed the global setting before verifying the managed interface")
					}
					initial := actualKey == ""
					if initial && failure == "initial priority rejected" || !initial && failure == "global priority rejected" {
						return errors.New("global priority setting rejected")
					}
					if !(initial && failure == "initial priority ignored" || !initial && failure == "global priority ignored") {
						global = "    ip global 1"
					}
				case prefix + "no ip global":
					global = ""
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
			wantStageErr := failure != "" && failure != "recreate manually configured slot" && failure != "delete response" && failure != "owner changed" && failure != "marker cleared"
			if err := stage(); (err != nil) != wantStageErr || err != nil && strings.Contains(err.Error(), privateKey) {
				t.Fatalf("unexpected stage result %v", err)
			}
			if !wantStageErr && (!a.ProfileConfigured() || a.ProfileID() != "picked" || endpoint == "" || actualKey != privateKey) {
				t.Fatal("saved profile is not installed")
			}
			if !wantStageErr && global != "    ip global 1" {
				t.Fatal("new WireGuard must be internet-capable with a lower priority than WAN")
			}
			if (failure == "WAN missing" || failure == "WAN tied" || failure == "tunnel as WAN") && len(writes) != 0 {
				t.Fatalf("unsafe WAN priority wrote %d router settings", len(writes))
			}
			if (failure == "global priority rejected" || failure == "global priority ignored" || failure == "WAN lost during import") &&
				(a.ProfileConfigured() || a.ProfileID() != "" || a.Start(ctx) == nil) {
				t.Fatal("WireGuard became usable without a confirmed lower priority than WAN")
			}
			if failure == "owner changed" {
				inventory["Wireguard1"] = nativeInterface{Type: "Wireguard", Description: "Another"}
			}
			if failure == "marker cleared" {
				inventory["Wireguard1"] = nativeInterface{Type: "Wireguard"}
			}
			cancel()
			err = restore()
			wantRestoreErr := failure == "create response lost" || failure == "foreign after create" ||
				failure == "owner changed" || failure == "marker cleared"
			if (err != nil) != wantRestoreErr {
				t.Fatalf("failed rollback: %v", err)
			}
			_, stillExists := inventory["Wireguard1"]
			if stillExists != (failure == "foreign" || wantRestoreErr) {
				t.Fatal("rollback retained the candidate or removed a foreign interface")
			}
			if inventory["Wireguard0"].Description != "Personal" ||
				failure == "foreign" && len(writes) != 0 || !stillExists && (a.ProfileID() != "" || a.Provisionable() && a.ProfileConfigured()) {
				t.Errorf("foreign or removed profile state changed (%d writes)", len(writes))
			}
		})
	}
}
