package warpscout

import (
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/netip"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

const (
	maxAccountSize = 64 << 10
	maxConfigSize  = 32 << 10
	maxProfileSize = 64 << 10
)

type Profile struct {
	ID        string    `json:"id"`
	Name      string    `json:"name"`
	Protocol  string    `json:"protocol"`
	Endpoint  string    `json:"endpoint"`
	CreatedAt time.Time `json:"created_at"`
	Port      int       `json:"port"`
	SNI       string    `json:"sni,omitempty"`
	Mode      string    `json:"mode,omitempty"`
}

type privateProfile struct {
	Profile Profile `json:"profile"`
	Config  []byte  `json:"config"`
}

// Save copies only a working endpoint from the most recent completed scan.
func (s *Service) Save(runID, endpoint, name string) (Profile, error) {
	var result Profile
	endpointAddr, ok := parseEndpoint(endpoint)
	if !ok {
		return result, ErrInvalidSelection
	}
	endpoint = endpointAddr.String()
	name = strings.TrimSpace(name)
	if name == "" || !utf8.ValidString(name) || utf8.RuneCountInString(name) > 48 || strings.ContainsFunc(name, unicode.IsControl) {
		return result, ErrInvalidName
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	job := s.job
	if job == nil || job.ID != runID || job.State != "done" || job.Kind != "scan" || job.Options == nil {
		return result, ErrInvalidSelection
	}
	found := false
	for _, row := range job.Results {
		if row.OK && row.Endpoint == endpoint {
			found = true
			break
		}
	}
	if !found {
		return result, ErrInvalidSelection
	}
	config, err := patchConfig(s.template, *job.Options, endpoint)
	if err != nil {
		return result, errBrokenConfig
	}
	result = Profile{
		ID: newID(), Name: name, Protocol: job.Options.Protocol,
		Endpoint: endpoint, Port: int(endpointAddr.Port()), CreatedAt: time.Now().UTC(),
	}
	if job.Options.isMasque() {
		result.SNI = job.Options.MasqueSNI
		if result.SNI == "" {
			result.SNI = defaultMasqueSNI
		}
		result.Mode = "quic"
		if job.Options.Protocol == "masque-h2" {
			result.Mode = "http2"
		}
	}

	dir := filepath.Join(s.dir, "profiles")
	if !isPrivateDir(s.dir) || ensurePrivateDir(dir) != nil {
		return Profile{}, errStorage
	}
	envelope, err := json.Marshal(privateProfile{Profile: result, Config: config})
	if err != nil || writePrivate(filepath.Join(dir, result.ID+".json"), envelope) != nil {
		return Profile{}, errStorage
	}
	return result, nil
}

func newID() string {
	var random [16]byte
	_, _ = rand.Read(random[:])
	return hex.EncodeToString(random[:])
}

// Config returns private profile bytes for the engine integration.
func (s *Service) Config(id string) (Profile, []byte, error) {
	p, err := s.loadProfile(id)
	return p.Profile, p.Config, err
}

func (s *Service) loadProfile(id string) (privateProfile, error) {
	var p privateProfile
	if len(id) != 32 || strings.ToLower(id) != id {
		return p, ErrProfileNotFound
	}
	if _, err := hex.DecodeString(id); err != nil {
		return p, ErrProfileNotFound
	}
	dir := filepath.Join(s.dir, "profiles")
	if !isPrivateDir(s.dir) || !isPrivateDir(dir) {
		return p, ErrProfileNotFound
	}
	data, err := readPrivate(filepath.Join(dir, id+".json"), maxProfileSize)
	if err != nil || json.Unmarshal(data, &p) != nil || p.Profile.ID != id || len(p.Config) == 0 || len(p.Config) > maxConfigSize {
		return privateProfile{}, ErrProfileNotFound
	}
	if err := validateSavedProfile(p); err != nil {
		return privateProfile{}, ErrProfileNotFound
	}
	return p, nil
}

func validateSavedProfile(p privateProfile) error {
	addr, ok := parseEndpoint(p.Profile.Endpoint)
	if !ok || p.Profile.Port != int(addr.Port()) {
		return errBrokenConfig
	}
	switch p.Profile.Protocol {
	case "wg", "awg":
		data, err := patchWG(p.Config, addr)
		if err != nil || string(data) != string(p.Config) || p.Profile.Mode != "" || p.Profile.SNI != "" {
			return errBrokenConfig
		}
	case "masque", "masque-h2":
		config, err := decodeMasque(p.Config)
		h2 := p.Profile.Protocol == "masque-h2"
		mode := "quic"
		if h2 {
			mode = "http2"
		}
		if err != nil || p.Profile.Mode != mode || !validHostname(p.Profile.SNI) ||
			*config.endpoint(h2, addr.Addr().Is4()) != addr.Addr().String() {
			return errBrokenConfig
		}
	default:
		return errBrokenConfig
	}
	return nil
}

func (s *Service) profiles() []Profile {
	profiles := []Profile{}
	dir := filepath.Join(s.dir, "profiles")
	if !isPrivateDir(s.dir) || !isPrivateDir(dir) {
		return profiles
	}
	files, err := os.ReadDir(dir)
	if err != nil {
		return profiles
	}
	for _, entry := range files {
		id, ok := strings.CutSuffix(entry.Name(), ".json")
		if !ok {
			continue
		}
		if stored, err := s.loadProfile(id); err == nil {
			profiles = append(profiles, stored.Profile)
		}
	}
	sort.Slice(profiles, func(i, j int) bool {
		if profiles[i].CreatedAt.Equal(profiles[j].CreatedAt) {
			return profiles[i].ID < profiles[j].ID
		}
		return profiles[i].CreatedAt.After(profiles[j].CreatedAt)
	})
	return profiles
}

func isPrivateDir(dir string) bool {
	if !filepath.IsAbs(dir) {
		return false
	}
	info, err := os.Lstat(dir)
	return err == nil && info.IsDir() && privateMode(info.Mode())
}

func ensurePrivateDir(dir string) error {
	if !filepath.IsAbs(dir) {
		return errStorage
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return errStorage
	}
	info, err := os.Lstat(dir)
	if err != nil || !info.IsDir() || !privateMode(info.Mode()) {
		return errStorage
	}
	return nil
}

func privateMode(mode os.FileMode) bool {
	// Windows does not encode ownership and ACLs in FileMode.
	return runtime.GOOS == "windows" || mode.Perm()&0o077 == 0
}

func readPrivate(path string, limit int64) ([]byte, error) {
	return readRegular(path, limit, true)
}

func readRegular(path string, limit int64, private bool) ([]byte, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() || info.Size() > limit || (private && !privateMode(info.Mode())) {
		return nil, errStorage
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err != nil || int64(len(data)) > limit {
		return nil, errStorage
	}
	return data, nil
}

func writePrivate(path string, data []byte) error {
	dir := filepath.Dir(path)
	if !isPrivateDir(dir) {
		return errStorage
	}
	file, err := os.CreateTemp(dir, ".write-*")
	if err != nil {
		return errStorage
	}
	defer os.Remove(file.Name())
	defer file.Close()
	if _, err := file.Write(data); err != nil {
		return errStorage
	}
	if err := file.Sync(); err != nil {
		return errStorage
	}
	if err := file.Close(); err != nil {
		return errStorage
	}
	if err := os.Rename(file.Name(), path); err != nil {
		return errStorage
	}
	if parent, err := os.Open(dir); err == nil {
		_ = parent.Sync()
		_ = parent.Close()
	}
	return nil
}

func validAccount(data []byte) bool {
	var account struct {
		PrivateKey    string `json:"private_key"`
		PeerPublicKey string `json:"peer_public_key"`
	}
	return json.Unmarshal(data, &account) == nil && wireGuardKey(account.PrivateKey) && wireGuardKey(account.PeerPublicKey)
}

func wireGuardKey(value string) bool {
	key, err := base64.StdEncoding.DecodeString(value)
	return err == nil && len(key) == 32
}

func patchConfig(data []byte, options Options, endpoint string) ([]byte, error) {
	addr, ok := parseEndpoint(endpoint)
	if !ok {
		return nil, errBrokenConfig
	}
	if !options.isMasque() {
		return patchWG(data, addr)
	}
	config, err := decodeMasque(data)
	if err != nil {
		return nil, err
	}
	*config.endpoint(options.Protocol == "masque-h2", addr.Addr().Is4()) = addr.Addr().String()
	return json.MarshalIndent(config, "", "  ")
}

// patchWG validates the single interface and peer emitted by WARPSCOUT.
// It preserves the template's bytes outside the Endpoint value.
func patchWG(data []byte, endpoint netip.AddrPort) ([]byte, error) {
	if len(data) == 0 || len(data) > maxConfigSize || !utf8.Valid(data) {
		return nil, errBrokenConfig
	}
	lines := strings.Split(string(data), "\n")
	var section string
	seen := make(map[string]bool)
	for i, line := range lines {
		row := strings.TrimSpace(line)
		switch row {
		case "":
			continue
		case "[Interface]":
			if section != "" {
				return nil, errBrokenConfig
			}
			section = "interface"
			continue
		case "[Peer]":
			if section != "interface" {
				return nil, errBrokenConfig
			}
			section = "peer"
			continue
		}
		if strings.HasPrefix(row, "#") {
			continue
		}
		key, _, ok := strings.Cut(row, "=")
		key = strings.TrimSpace(key)
		keyID := section + "/" + key
		if !ok || seen[keyID] {
			return nil, errBrokenConfig
		}
		seen[keyID] = true
		eq := strings.IndexByte(line, '=')
		right := line[eq+1:]
		value := strings.TrimSpace(right)
		if !validWGValue(keyID, value) {
			return nil, errBrokenConfig
		}
		if keyID == "peer/Endpoint" {
			at := eq + 1 + strings.Index(right, value)
			lines[i] = line[:at] + endpoint.String() + line[at+len(value):]
		}
	}
	for _, field := range []string{"interface/Address", "interface/PrivateKey", "peer/PublicKey", "peer/Endpoint", "peer/AllowedIPs"} {
		if !seen[field] {
			return nil, errBrokenConfig
		}
	}
	return []byte(strings.Join(lines, "\n")), nil
}

func validWGValue(key, value string) bool {
	switch key {
	case "interface/Address", "peer/AllowedIPs":
		_, err := netip.ParsePrefix(value)
		return err == nil
	case "interface/PrivateKey", "peer/PublicKey":
		return wireGuardKey(value)
	case "peer/Endpoint":
		_, ok := parseEndpoint(value)
		return ok
	case "interface/DNS":
		for _, part := range strings.Split(value, ",") {
			addr, err := netip.ParseAddr(strings.TrimSpace(part))
			if err != nil || addr.Zone() != "" {
				return false
			}
		}
		return value != ""
	case "interface/Table":
		return value == "off"
	case "interface/I1":
		return value != "none" && validI1(value)
	case "interface/Jc":
		return intInRange(value, 1, 128)
	case "interface/Jmin", "interface/Jmax":
		return intInRange(value, 0, 1280)
	case "interface/MTU", "peer/PersistentKeepalive":
		return intInRange(value, 0, 65535)
	default:
		return false
	}
}

func intInRange(value string, minimum, maximum int) bool {
	n, err := strconv.Atoi(value)
	return err == nil && n >= minimum && n <= maximum
}

type masqueConfig struct {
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

func (c *masqueConfig) endpoint(h2 bool, v4 bool) *string {
	switch {
	case h2 && v4:
		return &c.EndpointH2V4
	case h2:
		return &c.EndpointH2V6
	case v4:
		return &c.EndpointV4
	default:
		return &c.EndpointV6
	}
}

func decodeMasque(data []byte) (masqueConfig, error) {
	var c masqueConfig
	dec := json.NewDecoder(strings.NewReader(string(data)))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&c); err != nil || !errors.Is(dec.Decode(new(any)), io.EOF) ||
		c.PrivateKey == "" || c.EndpointPubKey == "" || c.ID == "" || c.AccessToken == "" ||
		!isIPFamily(c.EndpointV4, true) || !isIPFamily(c.EndpointV6, false) ||
		(c.EndpointH2V4 != "" && !isIPFamily(c.EndpointH2V4, true)) ||
		(c.EndpointH2V6 != "" && !isIPFamily(c.EndpointH2V6, false)) ||
		(c.IPv4 == "" && c.IPv6 == "") || (c.IPv4 != "" && !isIPFamily(c.IPv4, true)) ||
		(c.IPv6 != "" && !isIPFamily(c.IPv6, false)) {
		return masqueConfig{}, errBrokenConfig
	}
	return c, nil
}

func isIPFamily(value string, v4 bool) bool {
	addr, err := netip.ParseAddr(value)
	return err == nil && addr.Zone() == "" && !addr.Is4In6() && addr.Is4() == v4
}
