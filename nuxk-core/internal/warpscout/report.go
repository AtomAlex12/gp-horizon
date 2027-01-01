package warpscout

import (
	"bytes"
	"errors"
	"math"
	"net/netip"
	"regexp"
	"strconv"
	"strings"
)

const maxReportSize = 8 << 20

type Result struct {
	Endpoint       string   `json:"endpoint"`
	OK             bool     `json:"ok"`
	EndpointPingMS *float64 `json:"endpoint_ping_ms,omitempty"`
	TunnelPingMS   *float64 `json:"tunnel_ping_ms,omitempty"`
	LossPercent    *float64 `json:"loss_percent,omitempty"`
	SpeedMbps      *float64 `json:"speed_mbps,omitempty"`
	SeenAs         string   `json:"seen_as,omitempty"`
	Node           string   `json:"node,omitempty"`
	NodeLocation   string   `json:"node_location,omitempty"`
}

var (
	reportSummary      = regexp.MustCompile(`^# WARP endpoints: ([0-9]+) working / ([0-9]+) probed$`)
	tornSummary        = regexp.MustCompile(`^# ([0-9]+) torn down \(handshake ok, data flowed, then cut and never recovered\)$`)
	nodeLocation       = regexp.MustCompile(`^[\p{L}\p{M}][\p{L}\p{M}\p{N} .,'’()/-]{0,78}$`)
	errMalformedReport = errors.New("WARPSCOUT не сформировал полный отчёт")
)

type reportColumns struct {
	tunPing, speed, modern bool
}

func reportHeader(line string, nodePicks bool) (reportColumns, bool) {
	normalized := strings.Join(strings.Fields(line), " ")
	for _, col := range []reportColumns{{}, {tunPing: true}, {speed: true}, {tunPing: true, speed: true}} {
		modern := "ENDPOINT NODE SEEN AS ENDPOINT PING"
		if col.tunPing {
			modern += " TUNNEL PING LOSS"
		}
		if col.speed {
			modern += " Mbps"
		}
		if normalized == modern+" LOCATION" {
			col.modern = true
			return col, true
		}
		header := "ENDPOINT ENDPOINT PING"
		if col.tunPing {
			header += " TUN PING LOSS"
		}
		if col.speed {
			header += " SPEED"
		}
		header += " SEEN AS"
		if nodePicks {
			header = "NODE " + header
		} else {
			header += " NODE"
		}
		if normalized == header+" NODE LOCATION" {
			return col, true
		}
	}
	return reportColumns{}, false
}

// parseReport reads the plain -o artifact from both legacy and 0.19+ WARPSCOUT.
// The summary counts and section headers establish which rows are selectable.
func parseReport(data []byte, sweepPorts bool) ([]Result, error) {
	if len(data) == 0 || data[len(data)-1] != '\n' {
		return nil, errMalformedReport
	}
	line, rest, _ := bytes.Cut(data, []byte{'\n'})
	match := reportSummary.FindStringSubmatch(strings.TrimSpace(string(line)))
	if match == nil {
		return nil, errMalformedReport
	}
	working, err := strconv.Atoi(match[1])
	if err != nil {
		return nil, errMalformedReport
	}
	probed, err := strconv.Atoi(match[2])
	if err != nil || working > probed {
		return nil, errMalformedReport
	}
	results := make([]Result, 0)
	seen := make(map[string]Result)
	var columns reportColumns
	torn, workingRows, tornRows := 0, 0, 0
	expectedPicks := make(map[string]bool)
	section, hasHeader := "working", false
	empty := false
	for len(rest) > 0 {
		line, rest, _ = bytes.Cut(rest, []byte{'\n'})
		if len(line) > 1024 {
			return nil, errMalformedReport
		}
		row := strings.TrimSpace(string(line))
		if row == "" {
			continue
		}
		if m := tornSummary.FindStringSubmatch(row); m != nil && section == "working" {
			torn, err = strconv.Atoi(m[1])
			if err != nil || torn <= 0 || torn > probed-working {
				return nil, errMalformedReport
			}
			section, hasHeader = "torn", false
			continue
		}
		if strings.HasPrefix(row, "# Best endpoint per node (") && section != "picks" {
			section, hasHeader = "picks", false
			continue
		}
		if strings.HasPrefix(row, "# ") && section == "working" && !hasHeader {
			continue
		}
		if row == "No working endpoints found." && !hasHeader && section == "working" && working == 0 {
			empty = true
			continue
		}
		if !hasHeader {
			var ok bool
			columns, ok = reportHeader(row, section == "picks")
			if !ok {
				return nil, errMalformedReport
			}
			hasHeader = true
			continue
		}
		result, ok := parseRow(row, columns, section)
		if !ok {
			return nil, errMalformedReport
		}
		if section == "picks" {
			if original, exists := seen[result.Endpoint]; !exists || !original.OK {
				return nil, errMalformedReport
			}
			key := reportPickKey(result, sweepPorts)
			if !expectedPicks[key] {
				return nil, errMalformedReport
			}
			delete(expectedPicks, key)
			continue
		}
		if original, exists := seen[result.Endpoint]; exists && original.OK != result.OK {
			return nil, errMalformedReport
		}
		if result.OK {
			workingRows++
			expectedPicks[reportPickKey(result, sweepPorts)] = true
		} else {
			tornRows++
		}
		if _, exists := seen[result.Endpoint]; !exists {
			results = append(results, result)
		}
		seen[result.Endpoint] = result
	}
	if workingRows != working || tornRows != torn || len(expectedPicks) > 0 ||
		(working == 0 && torn == 0 && !empty) {
		return nil, errMalformedReport
	}
	return results, nil
}

func reportPickKey(result Result, sweepPorts bool) string {
	if sweepPorts {
		return result.Endpoint
	}
	return result.Node
}

func parseRow(row string, columns reportColumns, section string) (Result, bool) {
	fields := strings.Fields(row)
	next := func() string {
		if len(fields) == 0 {
			return ""
		}
		s := fields[0]
		fields = fields[1:]
		return s
	}
	result := Result{OK: section != "torn"}
	if !columns.modern && section == "picks" {
		result.Node = next()
	}
	endpoint, ok := parseEndpoint(next())
	if !ok {
		return Result{}, false
	}
	result.Endpoint = endpoint.String()
	if columns.modern {
		result.Node = next()
		result.SeenAs = next()
	}
	if result.EndpointPingMS, ok = parseMetric(next(), "?", "ms", math.MaxFloat64); !ok {
		return Result{}, false
	}
	if columns.tunPing {
		if result.TunnelPingMS, ok = parseMetric(next(), "?", "ms", math.MaxFloat64); !ok {
			return Result{}, false
		}
		if result.LossPercent, ok = parseMetric(next(), "-", "%", 100); !ok {
			return Result{}, false
		}
	}
	if columns.speed {
		speed := next()
		if speed != "-" {
			if !columns.modern && next() != "Mbps" {
				return Result{}, false
			}
			if result.SpeedMbps, ok = parseMetric(speed, "", "", math.MaxFloat64); !ok {
				return Result{}, false
			}
		}
	}
	if !columns.modern {
		result.SeenAs = next()
		if section != "picks" {
			result.Node = next()
		}
	}
	if !validReportCode(result.SeenAs, 2) || !validReportCode(result.Node, 3) {
		return Result{}, false
	}
	result.NodeLocation = strings.Join(fields, " ")
	if result.NodeLocation != "?" && !nodeLocation.MatchString(result.NodeLocation) {
		return Result{}, false
	}
	if result.SeenAs == "?" {
		result.SeenAs = ""
	}
	if result.Node == "?" {
		result.Node = ""
	}
	if result.NodeLocation == "?" {
		result.NodeLocation = ""
	}
	return result, true
}

func validReportCode(value string, width int) bool {
	if value == "?" {
		return true
	}
	normalized, ok := normalizeCodes(value, width)
	return ok && normalized == value
}

func parseMetric(raw, missing, suffix string, max float64) (*float64, bool) {
	if raw == "" {
		return nil, false
	}
	if raw == missing {
		return nil, true
	}
	n, ok := strings.CutSuffix(raw, suffix)
	if !ok || strings.IndexFunc(n, func(c rune) bool { return (c < '0' || c > '9') && c != '.' }) >= 0 {
		return nil, false
	}
	value, err := strconv.ParseFloat(n, 64)
	if err != nil || value < 0 || value > max {
		return nil, false
	}
	return &value, true
}

func parseEndpoint(raw string) (netip.AddrPort, bool) {
	endpoint, err := netip.ParseAddrPort(raw)
	if err != nil || endpoint.Port() == 0 || endpoint.Addr().Zone() != "" {
		return netip.AddrPort{}, false
	}
	return endpoint, true
}
