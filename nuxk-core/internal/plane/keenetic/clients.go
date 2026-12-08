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
	ID           string `json:"id"`
	Name         string `json:"name"`
	IPv4         string `json:"ipv4,omitempty"`
	Interface    string `json:"-"`
	AccessDenied bool   `json:"-"`
}

type hotspotHost struct {
	MAC        string `json:"mac"`
	Name       string `json:"name"`
	Hostname   string `json:"hostname"`
	IP         string `json:"ip"`
	Registered bool   `json:"registered"`
	Access     string `json:"access"`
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

	hostsByID := make(map[string][]hotspotHost, len(response.Hosts))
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
		hostsByID[id] = append(hostsByID[id], host)
	}

	clients := make([]Client, 0, len(hostsByID))
	var interfaces map[string]clientInterface
	interfacesRead := false
	for id, hosts := range hostsByID {
		client := hosts[0].client(id)
		if len(hosts) > 1 {
			addresses := make(map[string]string)
			commonName := client.Name
			for _, host := range hosts {
				entry := host.client(id)
				if client.Interface == "" || client.Interface != entry.Interface ||
					host.Access != hosts[0].Access {
					return nil, errors.New("RCI show/ip/hotspot: duplicate registered client")
				}
				if entry.Name != commonName {
					commonName = id
				}
				if entry.IPv4 != "" {
					previous := addresses[entry.IPv4]
					if previous == "" || previous == id || (entry.Name != id && entry.Name < previous) {
						addresses[entry.IPv4] = entry.Name
					}
				}
			}
			client.IPv4 = ""
			if len(addresses) == 1 {
				for address := range addresses {
					client.IPv4 = address
				}
			}
			if len(addresses) > 1 {
				if !interfacesRead {
					interfacesRead = true
					if err := b.get(ctx, "show/interface", &interfaces); err != nil {
						if ctx.Err() != nil {
							return nil, ctx.Err()
						}
						interfaces = nil
					}
				}
				client.IPv4 = interfaces[client.Interface].uniqueLocalAddress(addresses)
			}
			client.Name = commonName
			if name := addresses[client.IPv4]; name != "" {
				client.Name = name
			}
		}
		clients = append(clients, client)
	}
	sort.Slice(clients, func(i, j int) bool {
		return clients[i].ID < clients[j].ID
	})
	return clients, nil
}

func (host hotspotHost) client(id string) Client {
	name := strings.TrimSpace(host.Name)
	if name == "" {
		name = strings.TrimSpace(host.Hostname)
	}
	if name == "" {
		name = id
	}
	client := Client{ID: id, Name: name, AccessDenied: host.Access == "deny"}
	if host.Active {
		client.Interface = strings.TrimSpace(host.Interface.ID)
		if ip, err := netip.ParseAddr(host.IP); err == nil && ip.Is4() && ip.IsGlobalUnicast() {
			client.IPv4 = ip.String()
		}
	}
	return client
}

type clientInterface struct {
	Address string `json:"address"`
	Mask    string `json:"mask"`
}

// A hotspot row can carry an address learned from outside its recorded LAN.
func (iface clientInterface) uniqueLocalAddress(addresses map[string]string) string {
	address, err := netip.ParseAddr(iface.Address)
	mask := net.ParseIP(iface.Mask).To4()
	if err != nil || !address.Is4() || mask == nil {
		return ""
	}
	ones, bits := net.IPMask(mask).Size()
	if bits != 32 || ones == 0 {
		return ""
	}
	prefix := netip.PrefixFrom(address, ones)
	match := ""
	for candidate := range addresses {
		ip, err := netip.ParseAddr(candidate)
		if err != nil || !prefix.Contains(ip) {
			continue
		}
		if match != "" {
			return ""
		}
		match = candidate
	}
	return match
}
