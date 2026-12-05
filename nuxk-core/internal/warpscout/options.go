package warpscout

import (
	"encoding/hex"
	"fmt"
	"net/netip"
	"regexp"
	"strconv"
	"strings"
)

const defaultMasqueSNI = "consumer-masque.cloudflareclient.com"

// Options contains the supported scan flags. Zero values leave CLI defaults in effect.
type Options struct {
	Protocol       string `json:"protocol"`
	IPv6           bool   `json:"ipv6,omitempty"`
	TunPing        bool   `json:"tun_ping,omitempty"`
	Speed          bool   `json:"speed,omitempty"`
	Node           string `json:"node,omitempty"`
	Country        string `json:"country,omitempty"`
	ExcludeNode    string `json:"exclude_node,omitempty"`
	ExcludeCountry string `json:"exclude_country,omitempty"`
	Target         string `json:"target,omitempty"`
	Full           bool   `json:"full,omitempty"`
	Sample         int    `json:"sample,omitempty"`
	Port           int    `json:"port,omitempty"`
	SweepPorts     string `json:"sweep_ports,omitempty"`
	PingTarget     string `json:"ping_target,omitempty"`
	TunPingCount   int    `json:"tun_ping_count,omitempty"`
	Timeout        int    `json:"timeout,omitempty"`
	TunnelJobs     int    `json:"tunnel_jobs,omitempty"`
	I1             string `json:"i1,omitempty"`
	GenI1          string `json:"gen_i1,omitempty"`
	I1SNI          string `json:"i1_sni,omitempty"`
	GenJunk        bool   `json:"gen_junk,omitempty"`
	Jc             *int   `json:"jc,omitempty"`
	Jmin           *int   `json:"jmin,omitempty"`
	Jmax           *int   `json:"jmax,omitempty"`
	MasqueSNI      string `json:"masque_sni,omitempty"`
	MasqueAttempts int    `json:"masque_attempts,omitempty"`
}

func (o Options) isMasque() bool {
	return o.Protocol == "masque" || o.Protocol == "masque-h2"
}

// Preview builds a safe argument list, omitting the service-owned paths.
func (s *Service) Preview(options Options) ([]string, error) {
	_, args, err := prepareOptions(options)
	return args, err
}

func prepareOptions(o Options) (Options, []string, error) {
	o.Jc, o.Jmin, o.Jmax = cloneValue(o.Jc), cloneValue(o.Jmin), cloneValue(o.Jmax)
	if o.Protocol == "" {
		o.Protocol = "awg"
	}
	if o.Protocol != "awg" && o.Protocol != "wg" && !o.isMasque() {
		return o, nil, invalid("protocol", "ожидается awg, wg, masque или masque-h2")
	}
	numbers := []struct {
		name, flag      string
		value, min, max int
	}{
		{"sample", "-n", o.Sample, 1, 4096},
		{"port", "-port", o.Port, 1, 65535},
		{"tun_ping_count", "-tun-ping-count", o.TunPingCount, 5, 100},
		{"timeout", "-t", o.Timeout, 1, 30},
		{"tunnel_jobs", "-jt", o.TunnelJobs, 1, 64},
		{"masque_attempts", "-masque-attempts", o.MasqueAttempts, 1, 20},
	}
	for _, n := range numbers {
		if n.value != 0 && (n.value < n.min || n.value > n.max) {
			return o, nil, invalid(n.name, fmt.Sprintf("ожидается число от %d до %d", n.min, n.max))
		}
	}
	if o.Full && o.Sample != 0 {
		return o, nil, invalid("sample", "недоступно при полном сканировании")
	}
	if o.SweepPorts != "" {
		if o.SweepPorts != "open" && o.SweepPorts != "all" {
			return o, nil, invalid("sweep_ports", "ожидается open или all")
		}
		if o.Port != 0 || o.isMasque() {
			return o, nil, invalid("sweep_ports", "несовместимо с фиксированным портом или MASQUE")
		}
	}
	if o.PingTarget != "" && ((!o.TunPing && o.TunPingCount == 0) || !validPingTarget(o.PingTarget)) {
		return o, nil, invalid("ping_target", "укажите IP-адрес или имя хоста и включите пинг")
	}
	filters := []struct {
		name, flag string
		size       int
		value      *string
	}{
		{"node", "-node", 3, &o.Node}, {"country", "-country", 2, &o.Country},
		{"exclude_node", "-exclude-node", 3, &o.ExcludeNode}, {"exclude_country", "-exclude-country", 2, &o.ExcludeCountry},
	}
	for _, f := range filters {
		if *f.value != "" {
			if o.isMasque() {
				return o, nil, invalid(f.name, "фильтр доступен для WG и AWG")
			}
			value, ok := normalizeCodes(*f.value, f.size)
			if !ok {
				return o, nil, invalid(f.name, "укажите коды через запятую")
			}
			*f.value = value
		}
	}
	if o.Target != "" {
		target, ipv6, ok := normalizeTargets(o.Target)
		if !ok || (o.IPv6 && !ipv6) {
			return o, nil, invalid("target", "укажите через запятую IP-адреса или CIDR одного семейства, IPv4 от /20")
		}
		o.Target, o.IPv6 = target, ipv6
	}
	if err := validateProtocolOptions(o); err != nil {
		return o, nil, err
	}
	o.TunPing = o.TunPing || o.TunPingCount > 0
	args := []string{"scan", "-plain", "-p", o.Protocol}
	for _, f := range []struct {
		flag string
		on   bool
	}{{"-6", o.IPv6}, {"-P", o.TunPing}, {"-speed", o.Speed}, {"-full", o.Full}} {
		if f.on {
			args = append(args, f.flag)
		}
	}
	for _, f := range filters {
		args = appendValue(args, f.flag, *f.value)
	}
	args = appendValue(args, "-target", o.Target)
	args = appendValue(args, "-sweep-ports", o.SweepPorts)
	args = appendValue(args, "-ping-target", o.PingTarget)
	for _, n := range numbers {
		if n.value != 0 {
			args = append(args, n.flag, strconv.Itoa(n.value))
		}
	}
	if o.GenJunk {
		args = append(args, "-gen-junk")
	}
	for _, f := range []struct {
		flag  string
		value *int
	}{{"-jc", o.Jc}, {"-jmin", o.Jmin}, {"-jmax", o.Jmax}} {
		if f.value != nil {
			args = append(args, f.flag, strconv.Itoa(*f.value))
		}
	}
	args = appendValue(args, "-i1", o.I1)
	args = appendValue(args, "-gen-i1", o.GenI1)
	args = appendValue(args, "-i1-sni", o.I1SNI)
	args = appendValue(args, "-masque-sni", o.MasqueSNI)
	return o, args, nil
}

func validateProtocolOptions(o Options) error {
	if o.MasqueSNI != "" || o.MasqueAttempts != 0 {
		if !o.isMasque() {
			return invalid("masque_sni/masque_attempts", "доступно для MASQUE и MASQUE H2")
		}
		if o.MasqueSNI != "" && !validHostname(o.MasqueSNI) {
			return invalid("masque_sni", "укажите имя хоста")
		}
	}
	if o.I1 == "" && o.GenI1 == "" && o.I1SNI == "" && !o.GenJunk && o.Jc == nil && o.Jmin == nil && o.Jmax == nil {
		return nil
	}
	if o.Protocol != "awg" {
		return invalid("i1/junk", "доступно для AWG")
	}
	if o.I1 != "" && (!validI1(o.I1) || o.GenI1 != "") {
		return invalid("i1", "укажите допустимую цепочку CPS или none, без генерации I1")
	}
	switch o.GenI1 {
	case "", "random", "quic", "dns", "sip", "stun":
	default:
		return invalid("gen_i1", "ожидается random, quic, dns, sip или stun")
	}
	if o.I1SNI != "" && (o.GenI1 == "" || !validHostname(o.I1SNI)) {
		return invalid("i1_sni", "укажите имя хоста и способ генерации I1")
	}
	if o.Jc != nil && (*o.Jc < 1 || *o.Jc > 128) {
		return invalid("jc", "ожидается число от 1 до 128")
	}
	// When only one value overrides random junk, it must work with the full
	// range of the other value. Generated Jmin=10..50, Jmax=30..150.
	min, max := 10, 50
	if o.GenJunk {
		min, max = 50, 30
	}
	if o.Jmin != nil {
		min = *o.Jmin
	}
	if o.Jmax != nil {
		max = *o.Jmax
	}
	if (o.Jmin != nil || o.Jmax != nil) && (min < 0 || min > max || max > 1280) {
		return invalid("jmin/jmax", "размер должен быть от 0 до 1280 байт, jmin ≤ jmax")
	}
	return nil
}

func invalid(field, reason string) error {
	return fmt.Errorf("%w: %s — %s", ErrInvalidOptions, field, reason)
}

func appendValue(args []string, flag, value string) []string {
	if value == "" {
		return args
	}
	return append(args, flag, value)
}

func normalizeCodes(raw string, width int) (string, bool) {
	if len(raw) > 1024 {
		return "", false
	}
	items := strings.Split(raw, ",")
	for i, s := range items {
		s = strings.ToUpper(strings.TrimSpace(s))
		if len(s) != width || strings.IndexFunc(s, func(r rune) bool { return r < 'A' || r > 'Z' }) >= 0 {
			return "", false
		}
		items[i] = s
	}
	return strings.Join(items, ","), true
}

func normalizeTargets(raw string) (string, bool, bool) {
	if len(raw) > 4096 {
		return "", false, false
	}
	items := strings.Split(raw, ",")
	if len(items) > 64 {
		return "", false, false
	}
	var ipv6 bool
	for i, s := range items {
		s = strings.TrimSpace(s)
		addr, err := netip.ParseAddr(s)
		if err == nil && addr.Zone() == "" {
			addr = addr.Unmap()
			items[i] = addr.String()
		} else {
			prefix, err := netip.ParsePrefix(s)
			if err != nil || prefix.Addr().Is4In6() || (prefix.Addr().Is4() && prefix.Bits() < 20) {
				return "", false, false
			}
			addr = prefix.Addr()
			items[i] = prefix.Masked().String()
		}
		if i > 0 && ipv6 != addr.Is6() {
			return "", false, false
		}
		ipv6 = addr.Is6()
	}
	return strings.Join(items, ","), ipv6, true
}

func validPingTarget(raw string) bool {
	addr, err := netip.ParseAddr(raw)
	return (err == nil && addr.Zone() == "") || validHostname(raw)
}

var dnsLabel = regexp.MustCompile(`^[A-Za-z0-9]([A-Za-z0-9-]{0,61}[A-Za-z0-9])?$`)

func validHostname(raw string) bool {
	if len(raw) > 253 {
		return false
	}
	for _, label := range strings.Split(strings.TrimSuffix(raw, "."), ".") {
		if !dnsLabel.MatchString(label) {
			return false
		}
	}
	return true
}

var cpsTag = regexp.MustCompile(`^<([a-z]+)( [^<>]+)?>`)

func validI1(raw string) bool {
	if raw == "none" {
		return true
	}
	if raw == "" || len(raw) > 4096 {
		return false
	}
	var length int
	for raw != "" {
		m := cpsTag.FindStringSubmatch(raw)
		if m == nil {
			return false
		}
		payload := strings.TrimPrefix(m[2], " ")
		switch m[1] {
		case "r", "rd", "rc", "dz":
			n, err := strconv.Atoi(payload)
			if err != nil || n <= 0 || n > 1280 {
				return false
			}
			length += n
		case "b":
			data, err := hex.DecodeString(strings.TrimPrefix(payload, "0x"))
			if err != nil || len(data) == 0 {
				return false
			}
			length += len(data)
		case "t":
			if payload != "" {
				return false
			}
			length += 4
		case "d", "ds":
			if payload != "" {
				return false
			}
		default:
			return false
		}
		raw = raw[len(m[0]):]
	}
	return length <= 1280
}

func cloneValue[T any](p *T) *T {
	if p == nil {
		return nil
	}
	v := *p
	return &v
}
