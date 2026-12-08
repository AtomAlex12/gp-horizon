package keenetic

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
)

func hotspotBackend(t *testing.T, status int, body string) *Backend {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/rci/show/ip/hotspot" {
			t.Errorf("unexpected RCI request: %s %s", r.Method, r.URL.Path)
		}
		w.WriteHeader(status)
		_, _ = fmt.Fprint(w, body)
	}))
	t.Cleanup(server.Close)
	return New(server.URL)
}

func TestClientsReturnsRegisteredDevicesAndCurrentAddresses(t *testing.T) {
	backend := hotspotBackend(t, http.StatusOK, `{"host":[
		{"mac":"B8:27:EB:00:00:02","ip":"192.168.2.55","name":" Pi2 ","registered":true,"active":true,"interface":{"id":"Bridge0"}},
		{"mac":"02:00:00:00:00:04","ip":"192.168.2.56","name":"Unregistered","registered":false,"active":true},
		{"mac":"02:00:00:00:00:01","ip":"0.0.0.0","name":"S26","registered":true,"active":false},
		{"mac":"02-00-00-00-00-03","ip":"192.168.2.58","hostname":"Laptop","registered":true,"active":false}
	]}`)

	got, err := backend.Clients(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	want := []Client{
		{ID: "02:00:00:00:00:01", Name: "S26"},
		{ID: "02:00:00:00:00:03", Name: "Laptop"},
		{ID: "b8:27:eb:00:00:02", Name: "Pi2", IPv4: "192.168.2.55", Interface: "Bridge0"},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("Clients() = %+v, want %+v", got, want)
	}
	encoded, err := json.Marshal(got[2])
	if err != nil {
		t.Fatal(err)
	}
	if want := `{"id":"b8:27:eb:00:00:02","name":"Pi2","ipv4":"192.168.2.55"}`; string(encoded) != want {
		t.Fatalf("client JSON = %s, want %s", encoded, want)
	}
}

func TestClientsRejectsInvalidIdentitiesAndAddresses(t *testing.T) {
	backend := hotspotBackend(t, http.StatusOK, `{"host":[
		{"mac":"not-a-mac","registered":true,"active":true,"ip":"192.168.2.55"},
		{"mac":"ff:ff:ff:ff:ff:ff","registered":true,"active":true,"ip":"192.168.2.56"},
		{"mac":"00:00:00:00:00:00","registered":true,"active":true,"ip":"192.168.2.57"},
		{"mac":"02:00:00:00:00:01","registered":true,"active":true,"ip":"::ffff:192.168.2.10"},
		{"mac":"02:00:00:00:00:02","registered":true,"active":true,"ip":"127.0.0.1"},
		{"mac":"02:00:00:00:00:03","registered":true,"active":true,"ip":"192.168.2.0/24"},
		{"mac":"02:00:00:00:00:04","registered":true,"active":true,"ip":"224.0.0.1"}
	]}`)

	got, err := backend.Clients(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 4 {
		t.Fatalf("unexpected client list: %+v", got)
	}
	for _, client := range got {
		if client.Name != client.ID || client.IPv4 != "" {
			t.Errorf("invalid hostname or address exposed: %+v", client)
		}
	}
}

func TestClientsDistinguishesEmptyInventoryFromMalformedReply(t *testing.T) {
	for _, test := range []struct {
		name   string
		status int
		body   string
		ok     bool
	}{
		{"empty list", http.StatusOK, `{"host":[]}`, true},
		{"empty reply", http.StatusOK, "", false},
		{"null list", http.StatusOK, `{"host":null}`, false},
		{"wrong shape", http.StatusOK, `{"host":"unexpected"}`, false},
		{"invalid JSON", http.StatusOK, `{"host":`, false},
		{"different RCI response", http.StatusOK, `{"status":[{"status":"error"}]}`, false},
		{"duplicate registered ID", http.StatusOK, `{"host":[{"mac":"02:00:00:00:00:01","registered":true},{"mac":"02-00-00-00-00-01","registered":true}]}`, false},
		{"denied", http.StatusForbidden, "firmware refused", false},
	} {
		t.Run(test.name, func(t *testing.T) {
			backend := hotspotBackend(t, test.status, test.body)
			clients, err := backend.Clients(context.Background())
			if (err == nil) != test.ok {
				t.Fatalf("Clients() = %v, %v; want success %t", clients, err, test.ok)
			}
			if test.ok && (clients == nil || len(clients) != 0) {
				t.Fatalf("Clients() = %#v; want empty non-nil list", clients)
			}
		})
	}
}

func TestClientsCoalescesAddressesInSameSegment(t *testing.T) {
	const homeHost = `{"mac":"02:00:00:00:00:01","name":"Pi","ip":"192.168.1.10","registered":true,"active":true,"access":"permit","interface":{"id":"Bridge0"}}`
	const dockerHost = `{"mac":"02-00-00-00-00-01","name":"Pi","ip":"172.19.0.1","registered":true,"active":true,"access":"permit","interface":{"id":"Bridge0"}}`
	for _, test := range []struct {
		name       string
		hosts      string
		interfaces string
		wantIP     string
		wantError  bool
	}{
		{"LAN first", homeHost + "," + dockerHost, `{"Bridge0":{"address":"192.168.1.1","mask":"255.255.255.0"}}`, "192.168.1.10", false},
		{"Docker first", dockerHost + "," + homeHost, `{"Bridge0":{"address":"192.168.1.1","mask":"255.255.255.0"}}`, "192.168.1.10", false},
		{"different alias name", strings.Replace(dockerHost, "Pi", "Bridge", 1) + "," + homeHost, `{"Bridge0":{"address":"192.168.1.1","mask":"255.255.255.0"}}`, "192.168.1.10", false},
		{"subnet unavailable", homeHost + "," + dockerHost, "", "", false},
		{"different segment", homeHost + "," + strings.Replace(dockerHost, "Bridge0", "Bridge1", 1), "", "", true},
		{"different access", homeHost + "," + strings.Replace(dockerHost, "permit", "deny", 1), "", "", true},
	} {
		t.Run(test.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/rci/show/ip/hotspot":
					fmt.Fprintf(w, `{"host":[%s]}`, test.hosts)
				case "/rci/show/interface":
					if test.interfaces == "" {
						w.WriteHeader(http.StatusServiceUnavailable)
						return
					}
					fmt.Fprint(w, test.interfaces)
				default:
					t.Errorf("unexpected RCI request: %s", r.URL.Path)
					w.WriteHeader(http.StatusNotFound)
				}
			}))
			defer server.Close()
			got, err := New(server.URL).Clients(context.Background())
			if test.wantError {
				if err == nil {
					t.Fatalf("Clients() = %+v, want conflict", got)
				}
				return
			}
			want := []Client{{ID: "02:00:00:00:00:01", Name: "Pi", IPv4: test.wantIP, Interface: "Bridge0"}}
			if err != nil || !reflect.DeepEqual(got, want) {
				t.Fatalf("Clients() = %+v, %v, want %+v", got, err, want)
			}
		})
	}
}
