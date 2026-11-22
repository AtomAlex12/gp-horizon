package usque

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/netip"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"
)

const (
	masqueProfilePath   = "/opt/etc/usque/horizon-masque.json"
	masqueProfileName   = "horizon-masque.json"
	masqueHeader        = "{\"horizon-masque-v1\":\""
	maxMASQUEConfig     = 32 * 1024
	maxMASQUEFile       = maxMASQUEConfig + 512
	masqueCapabilityTTL = 10 * time.Second
)

var (
	ErrInvalidMASQUEProfile     = errors.New("недопустимый профиль MASQUE")
	ErrMASQUEProfileUnavailable = errors.New("профиль MASQUE недоступен")
	masqueID                    = regexp.MustCompile("^[a-zA-Z0-9-]{1,64}$")
	masqueDNSLabel              = regexp.MustCompile("^[a-zA-Z0-9]([a-zA-Z0-9-]{0,61}[a-zA-Z0-9])?$")
)

type masqueSession struct {
	PrivateKey     string `json:"private_key"`
	EndpointV4     string `json:"endpoint_v4"`
	EndpointV6     string `json:"endpoint_v6"`
	EndpointH2V4   string `json:"endpoint_h2_v4,omitempty"`
	EndpointH2V6   string `json:"endpoint_h2_v6,omitempty"`
	EndpointPubKey string `json:"endpoint_pub_key"`
	ID             string `json:"id"`
	AccessToken    string `json:"access_token"`
	IPv4           string `json:"ipv4"`
	IPv6           string `json:"ipv6"`
}

type masqueCapabilityCache struct {
	mu        sync.Mutex
	checkedAt time.Time
	supported bool
}

// CanStageMASQUE requires an explicit protocol response from S51usque.
// Polling callers reuse the result while the capability cache is fresh.
func (a *Adapter) CanStageMASQUE() bool {
	return a.checkMASQUECapability(false)
}

func (a *Adapter) checkMASQUECapability(refresh bool) bool {
	cache := &a.masqueCapability
	cache.mu.Lock()
	defer cache.mu.Unlock()
	if !refresh && time.Since(cache.checkedAt) < masqueCapabilityTTL {
		return cache.supported
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	kv, _, err := a.x.KV(ctx, "masque-profile-capability")
	cache.supported = err == nil && kv["masque.profile"] == "1"
	cache.checkedAt = time.Now()
	return cache.supported
}

func (a *Adapter) ProfileID() string {
	data, err := readMASQUEProfile(a.profilePath)
	if err != nil {
		return ""
	}
	first, _, _ := strings.Cut(string(data), "\n")
	meta, ok := strings.CutPrefix(first, masqueHeader)
	if !ok {
		return ""
	}
	meta, ok = strings.CutSuffix(meta, "\",")
	fields := strings.Fields(meta)
	if !ok || len(fields) != 5 || !masqueID.MatchString(fields[0]) {
		return ""
	}
	return fields[0]
}

// StageMASQUE prepares a replacement and rollback for the serialized transport
// switch. An empty request selects the native registration in session.conf.
func (a *Adapter) StageMASQUE(id string, config []byte, sni string, port int, http2, ipv6 bool) (stage, restore func() error, err error) {
	var next []byte
	if id == "" {
		if len(config) != 0 || sni != "" || port != 0 || http2 || ipv6 {
			return nil, nil, ErrInvalidMASQUEProfile
		}
	} else {
		next, err = encodeMASQUEProfile(id, config, sni, port, http2, ipv6)
		if err != nil {
			return nil, nil, err
		}
	}
	if !a.checkMASQUECapability(true) {
		return nil, nil, ErrMASQUEProfileUnavailable
	}
	path := a.profilePath
	old, err := readMASQUEProfile(path)
	if err != nil {
		return nil, nil, err
	}
	return func() error { return writeMASQUEProfile(path, next) },
		func() error { return writeMASQUEProfile(path, old) }, nil
}

func encodeMASQUEProfile(id string, config []byte, sni string, port int, http2, ipv6 bool) ([]byte, error) {
	if !masqueID.MatchString(id) || !validMASQUESNI(sni) || port < 1 || port > 65535 || len(config) > maxMASQUEConfig {
		return nil, ErrInvalidMASQUEProfile
	}
	var session masqueSession
	dec := json.NewDecoder(bytes.NewReader(config))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&session); err != nil || !errors.Is(dec.Decode(new(any)), io.EOF) ||
		session.PrivateKey == "" || session.EndpointPubKey == "" || session.ID == "" || session.AccessToken == "" ||
		(session.IPv4 == "" && session.IPv6 == "") ||
		(session.IPv4 != "" && !validMASQUEAddress(session.IPv4, false)) ||
		(session.IPv6 != "" && !validMASQUEAddress(session.IPv6, true)) {
		return nil, ErrInvalidMASQUEProfile
	}

	mode, family, endpoint := "quic", "4", session.EndpointV4
	switch {
	case http2 && ipv6:
		mode, family, endpoint = "http2", "6", session.EndpointH2V6
	case http2:
		mode, endpoint = "http2", session.EndpointH2V4
	case ipv6:
		family, endpoint = "6", session.EndpointV6
	}
	if !validMASQUEAddress(endpoint, ipv6) {
		return nil, ErrInvalidMASQUEProfile
	}
	document, err := json.Marshal(session)
	if err != nil || len(document) > maxMASQUEConfig {
		return nil, ErrInvalidMASQUEProfile
	}
	// USQUE ignores the metadata field. Keeping it in the same document makes
	// selecting the config and the launch arguments one atomic operation.
	header := fmt.Sprintf("%s%s %s %d %s %s\",\n", masqueHeader, id, sni, port, mode, family)
	return append([]byte(header), document[1:]...), nil
}

func validMASQUESNI(sni string) bool {
	if len(sni) > 253 {
		return false
	}
	for _, label := range strings.Split(strings.TrimSuffix(sni, "."), ".") {
		if !masqueDNSLabel.MatchString(label) {
			return false
		}
	}
	return true
}

func validMASQUEAddress(value string, ipv6 bool) bool {
	addr, err := netip.ParseAddr(value)
	return err == nil && addr.Zone() == "" && !addr.Is4In6() && addr.Is6() == ipv6
}

func readMASQUEProfile(path string) ([]byte, error) {
	if !filepath.IsAbs(path) || filepath.Base(path) != masqueProfileName {
		return nil, ErrMASQUEProfileUnavailable
	}
	dir, err := os.Lstat(filepath.Dir(path))
	if err != nil || !dir.IsDir() || dir.Mode().Perm()&0022 != 0 {
		return nil, ErrMASQUEProfileUnavailable
	}
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm() != 0600 || info.Size() <= 0 || info.Size() > maxMASQUEFile {
		return nil, ErrMASQUEProfileUnavailable
	}
	data, err := os.ReadFile(path)
	if err != nil || len(data) > maxMASQUEFile {
		return nil, ErrMASQUEProfileUnavailable
	}
	return data, nil
}

func writeMASQUEProfile(path string, data []byte) error {
	if data == nil {
		if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
			return ErrMASQUEProfileUnavailable
		}
		return nil
	}
	file, err := os.CreateTemp(filepath.Dir(path), ".horizon-masque-*")
	if err != nil {
		return ErrMASQUEProfileUnavailable
	}
	defer os.Remove(file.Name())
	defer file.Close()
	if _, err := file.Write(data); err != nil {
		return ErrMASQUEProfileUnavailable
	}
	if err := file.Sync(); err != nil {
		return ErrMASQUEProfileUnavailable
	}
	if err := file.Close(); err != nil {
		return ErrMASQUEProfileUnavailable
	}
	if err := os.Rename(file.Name(), path); err != nil {
		return ErrMASQUEProfileUnavailable
	}
	return nil
}
