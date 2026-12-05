package keenetic

import (
	"context"
	"errors"
	"net"
	"net/netip"
	"sort"
	"strings"
)

// Client is a registered Keenetic client. Its ID is the canonical MAC address.
// IPv4 only describes the currently active connection.
type Client struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	IPv4      string `json:"ipv4,omitempty"`
	Interface string `json:"-"`
}

type hotspotHost struct {
	MAC        string `json:"mac"`
	Name       string `json:"name"`
	Hostname   string `json:"hostname"`
	IP         string `json:"ip"`
	Registered bool   `json:"registered"`
	Active     bool   `json:"active"`
	Interface  struct {
		ID string `json:"id"`
	} `json:"interface"`
}

// Clients reads registered devices from the firmware, including offline clients.
func (b *Backend) Clients(ctx context.Context) ([]Client, error) {
	var response struct {
		Hosts []hotspotHost `json:"host"`
	}
	if err := b.get(ctx, "show/ip/hotspot", &response); err != nil {
		return nil, err
	}
	if response.Hosts == nil {
		return nil, errors.New("RCI show/ip/hotspot: missing client list")
	}

	clients := make([]Client, 0, len(response.Hosts))
	seen := make(map[string]bool, len(response.Hosts))
	for _, host := range response.Hosts {
		if !host.Registered {
			continue
		}
		mac, err := net.ParseMAC(host.MAC)
		if err != nil || len(mac) != 6 || mac[0]&1 != 0 {
			continue
		}
		id := mac.String()
		if id == "00:00:00:00:00:00" {
			continue
		}
		if seen[id] {
			return nil, errors.New("RCI show/ip/hotspot: duplicate registered client")
		}
		seen[id] = true
		name := strings.TrimSpace(host.Name)
		if name == "" {
			name = strings.TrimSpace(host.Hostname)
		}
		if name == "" {
			name = id
		}
		client := Client{ID: id, Name: name}
		if host.Active {
			client.Interface = strings.TrimSpace(host.Interface.ID)
			if ip, err := netip.ParseAddr(host.IP); err == nil && ip.Is4() && ip.IsGlobalUnicast() {
				client.IPv4 = ip.String()
			}
		}
		clients = append(clients, client)
	}
	sort.Slice(clients, func(i, j int) bool {
		return clients[i].ID < clients[j].ID
	})
	return clients, nil
}
