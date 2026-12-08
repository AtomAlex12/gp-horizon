package keeneticwg

import (
	"bytes"
	"context"
	"crypto/ecdh"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/netip"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

var (
	errNativeConfig   = errors.New("профиль WARPSCOUT содержит неподдерживаемые настройки WireGuard Keenetic")
	errNativeSnapshot = errors.New("не удалось безопасно прочитать настройки выбранного интерфейса WireGuard Keenetic")
	errNativeIdentity = errors.New("не удалось подтвердить совпадение ключей профиля с интерфейсом WireGuard Keenetic; используйте ручной импорт")
	errNativeWrite    = errors.New("KeeneticOS не подтвердил изменение настроек WireGuard")
)

type nativeProfile struct {
	address                  netip.Prefix
	endpoint                 netip.AddrPort
	allowed                  []string
	mtu, keepalive           uint64
	peerKey, privateKey, asc string
	global                   string
	requestedASC             [16]string
	keepaliveSet, plain      bool
}

func keyBytes(key string) []byte {
	data, err := base64.StdEncoding.Strict().DecodeString(key)
	if err != nil || len(data) != 32 || base64.StdEncoding.EncodeToString(data) != key {
		return nil
	}
	return data
}

func ipv4Prefix(value string) netip.Prefix {
	prefix, _ := netip.ParsePrefix(value)
	if !prefix.IsValid() || !prefix.Addr().Is4() {
		return netip.Prefix{}
	}
	return prefix
}

func nativeAddress(values []string) netip.Prefix {
	if len(values) == 1 {
		return ipv4Prefix(values[0])
	}
	if len(values) == 2 {
		mask, err := netip.ParseAddr(values[1])
		if err == nil && mask.Is4() {
			bits, size := net.IPMask(mask.AsSlice()).Size()
			if size == 32 {
				return ipv4Prefix(values[0] + "/" + strconv.Itoa(bits))
			}
		}
	}
	return netip.Prefix{}
}

func nativeAllowed(value string) (string, bool) {
	prefix, err := netip.ParsePrefix(value)
	if err != nil {
		// NDMS writes IPv4 allowed networks as an address and dotted mask.
		prefix = nativeAddress(strings.Fields(value))
	}
	if !prefix.IsValid() || prefix != prefix.Masked() {
		return "", false
	}
	return prefix.String(), true
}

// NDMS prints IPv6 allowed networks as an address followed by the prefix length.
func nativeAllowedReadback(value string) (string, bool) {
	if prefix, ok := nativeAllowed(value); ok {
		return prefix, true
	}
	fields := strings.Fields(value)
	if len(fields) == 2 {
		return nativeAllowed(fields[0] + "/" + fields[1])
	}
	return "", false
}

func nativeAllowedArguments(cidr string) string {
	prefix := netip.MustParsePrefix(cidr)
	mask := strconv.Itoa(prefix.Bits())
	if prefix.Addr().Is4() {
		mask = net.IP(net.CIDRMask(prefix.Bits(), 32)).String()
	}
	return prefix.Addr().String() + " " + mask
}

var cpsValue = regexp.MustCompile(`^(<[A-Za-z0-9 :.,_+*/=-]+>)+$`)
var ascArgument = regexp.MustCompile(`"[^"\\]*"|[^\s"]+`)
var ascHeaderKey = regexp.MustCompile(`^"[A-Za-z0-9+/_=-]*"$|^[A-Za-z0-9+/_=-]+$`)

func canonicalASC(value string) (string, bool) {
	args := ascArgument.FindAllString(value, -1)
	if strings.Join(args, " ") != value || (len(args) != 9 && len(args) != 11 && len(args) != 16 && len(args) != 31) {
		return "", false
	}
	numbers := min(len(args), 11)
	for i := range numbers {
		start, end, hasRange := strings.Cut(args[i], "-")
		if hasRange && i >= 5 && i <= 8 {
			lo, loErr := strconv.ParseUint(start, 10, 32)
			hi, hiErr := strconv.ParseUint(end, 10, 32)
			if loErr != nil || hiErr != nil || lo > hi {
				return "", false
			}
			args[i] = strconv.FormatUint(lo, 10)
			if lo != hi {
				args[i] += "-" + strconv.FormatUint(hi, 10)
			}
			continue
		}
		number, err := strconv.ParseUint(args[i], 10, 32)
		if err != nil {
			return "", false
		}
		args[i] = strconv.FormatUint(number, 10)
	}
	if len(args) == 9 {
		args = append(args, "0", "0")
	}
	for _, arg := range args[11:min(len(args), 16)] {
		if arg != `""` && !(strings.HasPrefix(arg, `"`) && strings.HasSuffix(arg, `"`) && cpsValue.MatchString(arg[1:len(arg)-1])) {
			return "", false
		}
	}
	if len(args) == 31 {
		if !ascHeaderKey.MatchString(args[16]) {
			return "", false
		}
		for _, arg := range args[17:29] {
			if _, err := strconv.ParseUint(arg, 10, 32); err != nil {
				return "", false
			}
		}
		for _, arg := range args[29:] {
			if arg != "0" && arg != "1" && arg != "true" && arg != "false" {
				return "", false
			}
		}
	}
	if len(args) == 16 && strings.Join(args[11:], " ") == `"" "" "" "" ""` {
		args = args[:11]
	}
	return strings.Join(args, " "), true
}

func profileFromConfig(protocol string, config []byte) (nativeProfile, error) {
	var result nativeProfile
	if len(config) > 64<<10 || (protocol != "awg" && protocol != "wg") {
		return result, errNativeConfig
	}
	section := ""
	seen := make(map[string]bool)
	result.plain = protocol == "wg"
	for _, raw := range strings.Split(string(config), "\n") {
		line := strings.TrimSpace(raw)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		if line == "[Interface]" && section == "" || line == "[Peer]" && section == "[Interface]" {
			section = line
			continue
		}
		name, value, ok := strings.Cut(line, "=")
		name, value = strings.TrimSpace(name), strings.TrimSpace(value)
		field := section + name
		if !ok || value == "" || seen[field] {
			return result, errNativeConfig
		}
		seen[field] = true
		switch field {
		case "[Interface]Address":
			result.address = ipv4Prefix(value)
		case "[Interface]PrivateKey":
			result.privateKey = value
		case "[Interface]DNS":
			for _, entry := range strings.Split(value, ",") {
				if _, err := netip.ParseAddr(strings.TrimSpace(entry)); err != nil {
					return result, errNativeConfig
				}
			}
		case "[Interface]Table":
			if value != "off" {
				return result, errNativeConfig
			}
		case "[Interface]MTU":
			mtu, err := strconv.ParseUint(value, 10, 16)
			if err != nil || mtu < 576 {
				return result, errNativeConfig
			}
			result.mtu = mtu
		case "[Interface]Jc", "[Interface]Jmin", "[Interface]Jmax",
			"[Interface]S1", "[Interface]S2", "[Interface]H1", "[Interface]H2",
			"[Interface]H3", "[Interface]H4", "[Interface]S3", "[Interface]S4":
			number, err := strconv.ParseUint(value, 10, 32)
			if result.plain || err != nil {
				return result, errNativeConfig
			}
			index := slices.Index([]string{"Jc", "Jmin", "Jmax", "S1", "S2", "H1", "H2", "H3", "H4", "S3", "S4"}, name)
			result.requestedASC[index] = strconv.FormatUint(number, 10)
		case "[Interface]I1":
			if result.plain || !cpsValue.MatchString(value) {
				return result, errNativeConfig
			}
			result.requestedASC[11] = `"` + value + `"`
		case "[Peer]PublicKey":
			result.peerKey = value
		case "[Peer]Endpoint":
			result.endpoint, _ = netip.ParseAddrPort(value)
		case "[Peer]AllowedIPs":
			for _, entry := range strings.Split(value, ",") {
				prefix, ok := nativeAllowed(strings.TrimSpace(entry))
				if !ok || slices.Contains(result.allowed, prefix) {
					return result, errNativeConfig
				}
				result.allowed = append(result.allowed, prefix)
			}
		case "[Peer]PersistentKeepalive":
			keepalive, err := strconv.ParseUint(value, 10, 16)
			if err != nil {
				return result, errNativeConfig
			}
			result.keepalive = keepalive
			result.keepaliveSet = true
		default:
			return result, errNativeConfig
		}
	}
	if keyBytes(result.privateKey) == nil || keyBytes(result.peerKey) == nil || !result.address.IsValid() ||
		!validNativeEndpoint(result.endpoint) || len(result.allowed) == 0 {
		return result, errNativeConfig
	}
	slices.Sort(result.allowed)
	return result, nil
}

func validNativeEndpoint(endpoint netip.AddrPort) bool {
	return endpoint.IsValid() && endpoint.Addr().Zone() == "" && endpoint.Port() != 0
}

func indentation(raw string) int {
	return len(raw) - len(strings.TrimLeft(raw, " \t"))
}

func (a *Adapter) readNativeProfile(ctx context.Context) (nativeProfile, error) {
	return a.readNativeProfileSnapshot(ctx, false)
}

func (a *Adapter) readNativeProfileSnapshot(ctx context.Context, allowIncomplete bool) (nativeProfile, error) {
	var result nativeProfile
	if a.Provisionable() {
		if present, err := a.managedPresent(ctx); err != nil || !present {
			return result, errNativeSnapshot
		}
	}
	out, err := a.run(ctx, "show running-config")
	if err != nil {
		return result, errNativeSnapshot
	}
	inTarget, seenTarget := false, false
	peerIndent := 0
	seen := make(map[string]bool)
	for _, raw := range strings.Split(out, "\n") {
		line := strings.TrimSpace(raw)
		if line == "" {
			continue
		}
		indent := indentation(raw)
		if indent == 0 {
			inTarget = line == "interface "+a.id
			if inTarget && seenTarget {
				return result, errNativeSnapshot
			}
			seenTarget = seenTarget || inTarget
			continue
		}
		if !inTarget {
			continue
		}
		if indent <= peerIndent {
			peerIndent = 0
		}
		field, value, known := nativeConfigLine(line, peerIndent != 0)
		if !known {
			// Settings outside the tunnel are not part of this snapshot.
			continue
		}
		if field != "allow-ips" && seen[field] {
			return result, errNativeSnapshot
		}
		seen[field] = true
		switch field {
		case "ip address":
			result.address = nativeAddress(strings.Fields(value))
			if !result.address.IsValid() {
				return result, errNativeSnapshot
			}
		case "ip global":
			priority := strings.TrimPrefix(value, "order ")
			if _, err := strconv.ParseUint(priority, 10, 16); err != nil && value != "auto" {
				return result, errNativeSnapshot
			}
			result.global = value
		case "ip mtu":
			result.mtu, err = strconv.ParseUint(value, 10, 16)
			if err != nil || result.mtu < 576 {
				return result, errNativeSnapshot
			}
		case "wireguard private-key":
			result.privateKey = value
		case "wireguard asc":
			var ok bool
			result.asc, ok = canonicalASC(value)
			if !ok {
				return result, errNativeSnapshot
			}
		case "wireguard peer":
			if keyBytes(value) == nil {
				return result, errNativeSnapshot
			}
			result.peerKey = value
			peerIndent = indent
		case "endpoint":
			result.endpoint, _ = netip.ParseAddrPort(value)
			if !validNativeEndpoint(result.endpoint) {
				return result, errNativeSnapshot
			}
		case "allow-ips":
			prefix, ok := nativeAllowedReadback(value)
			if !ok || slices.Contains(result.allowed, prefix) {
				return result, errNativeSnapshot
			}
			result.allowed = append(result.allowed, prefix)
		case "keepalive-interval":
			result.keepalive, err = strconv.ParseUint(value, 10, 16)
			if err != nil {
				return result, errNativeSnapshot
			}
		}
	}
	if !seenTarget || (!allowIncomplete && (!result.address.IsValid() || result.peerKey == "")) {
		return result, errNativeSnapshot
	}
	slices.Sort(result.allowed)
	return result, nil
}

func nativeConfigLine(line string, inPeer bool) (string, string, bool) {
	fields := []string{"ip address", "ip mtu", "ip global", "wireguard private-key", "wireguard asc", "wireguard peer"}
	if inPeer {
		fields = []string{"endpoint", "allow-ips", "keepalive-interval"}
	}
	for _, field := range fields {
		if value, found := strings.CutPrefix(line, field+" "); found {
			return field, strings.TrimSpace(value), true
		}
	}
	return "", "", false
}

type nativeInterfaceStatus struct {
	running     bool
	localPublic string
	global      *bool
}

func (a *Adapter) nativeStatus(ctx context.Context) (nativeInterfaceStatus, error) {
	var result nativeInterfaceStatus
	out, err := a.readInterface(ctx, a.id)
	if err != nil {
		return result, errNativeSnapshot
	}
	var snapshot struct {
		ID        string  `json:"id"`
		Type      string  `json:"type"`
		State     string  `json:"state"`
		Global    *bool   `json:"global"`
		PublicKey *string `json:"public-key"`
		Wireguard struct {
			PublicKey *string `json:"public-key"`
		} `json:"wireguard"`
	}
	if json.Unmarshal(out, &snapshot) != nil || snapshot.ID != a.id || snapshot.Type != "Wireguard" ||
		(snapshot.State != "up" && snapshot.State != "down") {
		return result, errNativeSnapshot
	}
	localKey := snapshot.Wireguard.PublicKey
	if snapshot.PublicKey != nil {
		if localKey != nil {
			return result, errNativeIdentity
		}
		localKey = snapshot.PublicKey
	}
	if localKey != nil {
		if keyBytes(*localKey) == nil {
			return result, errNativeIdentity
		}
		result.localPublic = *localKey
	}
	result.running = snapshot.State == "up"
	result.global = snapshot.Global
	return result, nil
}

func sameNativeRegistration(profile, baseline nativeProfile, ifState nativeInterfaceStatus) bool {
	return profile.peerKey == baseline.peerKey && sameNativeLocalKey(profile, baseline, ifState)
}

func sameNativeLocalKey(profile, baseline nativeProfile, ifState nativeInterfaceStatus) bool {
	private, err := ecdh.X25519().NewPrivateKey(keyBytes(profile.privateKey))
	if err != nil {
		return false
	}
	switch {
	case ifState.localPublic != "":
		return bytes.Equal(private.PublicKey().Bytes(), keyBytes(ifState.localPublic))
	case keyBytes(baseline.privateKey) != nil:
		return profile.privateKey == baseline.privateKey
	default:
		return false
	}
}

func nativeProfileEqual(a, b nativeProfile) bool {
	return a.address == b.address && a.endpoint == b.endpoint && a.peerKey == b.peerKey &&
		slices.Equal(a.allowed, b.allowed) && a.mtu == b.mtu && a.keepalive == b.keepalive &&
		a.asc == b.asc && a.global == b.global
}

// matchesImportedProfile checks the values the config supplies. Firmware
// chooses the implicit ASC values and may serialize them in running-config.
func matchesImportedProfile(profile, actual nativeProfile) bool {
	if profile.address != actual.address || profile.endpoint != actual.endpoint ||
		profile.peerKey != actual.peerKey || !slices.Equal(profile.allowed, actual.allowed) ||
		(profile.mtu != 0 && profile.mtu != actual.mtu) ||
		(profile.keepaliveSet && profile.keepalive != actual.keepalive) ||
		(profile.plain && actual.asc != "") {
		return false
	}
	args := ascArgument.FindAllString(actual.asc, -1)
	for i, value := range profile.requestedASC {
		if value != "" && (i >= len(args) || args[i] != value) {
			return false
		}
	}
	return true
}

func (a *Adapter) ProfileID() string {
	if id := a.profileID.Load(); id != nil {
		return *id
	}
	return ""
}

// StageNativeProfile prepares a firmware import on the dedicated tunnel.
// An existing interface must have the same registration as the candidate.
func (a *Adapter) StageNativeProfile(ctx context.Context, id, protocol string, config []byte) (stage, restore func() error, err error) {
	target, err := profileFromConfig(protocol, config)
	if err != nil || id == "" {
		return nil, nil, errNativeConfig
	}
	if err := a.checkImportVersion(ctx); err != nil {
		return nil, nil, err
	}
	if a.Provisionable() {
		present, err := a.managedPresent(ctx)
		if err != nil {
			return nil, nil, err
		}
		if !present {
			stage, restore = a.stageManagedCreation(ctx, id, config, target)
			return stage, restore, nil
		}
	}
	baseline, err := a.readNativeProfile(ctx)
	if err != nil && !a.Provisionable() {
		if _, found, readErr := a.readNativeSlot(ctx); readErr == nil && !found {
			a.profileID.Store(nil)
			stage, restore = a.stageManagedCreation(ctx, id, config, target)
			return stage, restore, nil
		}
	}
	if err != nil || !validNativeEndpoint(baseline.endpoint) || len(baseline.allowed) == 0 {
		return nil, nil, errNativeSnapshot
	}
	status, err := a.nativeStatus(ctx)
	if err != nil {
		return nil, nil, err
	}
	if !sameNativeRegistration(target, baseline, status) {
		return nil, nil, errNativeIdentity
	}
	oldID := a.profileID.Load()
	attempted := false
	stage = func() error {
		status, err := a.nativeStatus(ctx)
		if err != nil {
			return err
		}
		if status.running {
			return errors.New("остановите выбранный интерфейс WireGuard перед изменением профиля")
		}
		current, err := a.readNativeProfile(ctx)
		if err != nil || !nativeProfileEqual(current, baseline) {
			return errNativeSnapshot
		}
		if !sameNativeRegistration(target, current, status) {
			return errNativeIdentity
		}
		attempted = true
		if err := a.applyImportedProfile(ctx, config, target, baseline.global, a.Provisionable()); err != nil {
			return err
		}
		a.profileID.Store(&id)
		return nil
	}
	restore = func() error {
		if !attempted {
			return nil
		}
		recovery, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		current, err := a.readNativeProfileSnapshot(recovery, true)
		if err != nil {
			return err
		}
		status, err := a.nativeStatus(recovery)
		if err != nil || (current.peerKey != "" && current.peerKey != baseline.peerKey) ||
			!sameNativeLocalKey(target, current, status) {
			return errNativeIdentity
		}
		if !nativeProfileEqual(current, baseline) {
			if status.running {
				if err := a.Stop(recovery); err != nil {
					return err
				}
			}
			if err := a.changeNativeProfile(recovery, current, baseline); err != nil {
				return err
			}
		}
		a.profileID.Store(oldID)
		attempted = false
		return nil
	}
	return stage, restore, nil
}

func (a *Adapter) changeNativeProfile(ctx context.Context, current, target nativeProfile) error {
	prefix := "interface " + a.id + " "
	peer := "wireguard peer " + target.peerKey + " "
	var commands []string
	if current.address != target.address {
		mask := net.IP(net.CIDRMask(target.address.Bits(), 32)).String()
		commands = append(commands, "ip address "+target.address.Addr().String()+" "+mask)
	}
	if current.mtu != target.mtu {
		commands = append(commands, nativeSetting("ip mtu", target.mtu))
	}
	if current.global != target.global {
		if target.global == "" {
			commands = append(commands, "no ip global")
		} else {
			commands = append(commands, "ip global "+target.global)
		}
	}
	if current.asc != target.asc {
		if target.asc == "" {
			commands = append(commands, "no wireguard asc")
		} else {
			commands = append(commands, "wireguard asc "+target.asc)
		}
	}
	if current.peerKey == "" {
		commands = append(commands, "wireguard peer "+target.peerKey)
	}
	if current.endpoint != target.endpoint {
		commands = append(commands, peer+"endpoint "+target.endpoint.String())
	}
	for _, allowed := range current.allowed {
		if !slices.Contains(target.allowed, allowed) {
			commands = append(commands, peer+"no allow-ips "+nativeAllowedArguments(allowed))
		}
	}
	for _, allowed := range target.allowed {
		if !slices.Contains(current.allowed, allowed) {
			commands = append(commands, peer+"allow-ips "+nativeAllowedArguments(allowed))
		}
	}
	if current.keepalive != target.keepalive {
		commands = append(commands, peer+nativeSetting("keepalive-interval", target.keepalive))
	}
	for _, line := range commands {
		if err := a.writeProfileCommand(ctx, prefix+line); err != nil {
			return errNativeWrite
		}
	}
	actual, err := a.readNativeProfile(ctx)
	if err != nil || !nativeProfileEqual(actual, target) {
		return errNativeSnapshot
	}
	return nil
}

func nativeSetting(name string, value uint64) string {
	if value == 0 {
		return "no " + name
	}
	return name + " " + strconv.FormatUint(value, 10)
}

var nativeRCIClient = &http.Client{
	Timeout: 4 * time.Second,
	CheckRedirect: func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	},
	Transport: &http.Transport{},
}

func writeNativeProfileCommand(ctx context.Context, line string) error {
	return postNativeProfileCommand(ctx, nativeRCIClient, "http://127.0.0.1:79/rci/", line)
}

func postNativeProfileCommand(ctx context.Context, client *http.Client, url, line string) error {
	payload, err := json.Marshal(struct {
		Parse string `json:"parse"`
	}{Parse: line})
	if err != nil {
		return errNativeWrite
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(payload))
	if err != nil {
		return errNativeWrite
	}
	req.Header.Set("Content-Type", "application/json")
	response, err := client.Do(req)
	if err != nil {
		return errNativeWrite
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return errNativeWrite
	}
	data, err := io.ReadAll(io.LimitReader(response.Body, 64<<10))
	var result struct {
		Parse struct {
			Status []struct {
				Status string `json:"status"`
			} `json:"status"`
		} `json:"parse"`
	}
	if err != nil || json.Unmarshal(data, &result) != nil || len(result.Parse.Status) == 0 {
		return errNativeWrite
	}
	for _, status := range result.Parse.Status {
		if status.Status != "message" && status.Status != "success" {
			return errNativeWrite
		}
	}
	return nil
}
