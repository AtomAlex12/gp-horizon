package warpscout

import (
	"errors"
	"strings"
)

var ErrKeeneticProtocol = errors.New("Для импорта в WireGuard Keenetic выберите профиль AmneziaWG или WireGuard")

const keeneticAWGDefaults = "S1 = 0\nS2 = 0\nS3 = 0\nS4 = 0\nH1 = 1\nH2 = 2\nH3 = 3\nH4 = 4\n"

// KeeneticConfig exports a copy of a validated WARPSCOUT profile for manual import.
func (s *Service) KeeneticConfig(id string) ([]byte, error) {
	profile, data, err := s.Config(id)
	if err != nil {
		return nil, err
	}
	switch profile.Protocol {
	case "wg":
		return data, nil
	case "awg":
		// The WARPSCOUT storage format has no S1–S4 or H1–H4 fields.
		// KeeneticOS 5.1 expects them for this AWG profile.
		lines := strings.SplitAfter(string(data), "\n")
		for i, line := range lines {
			if strings.TrimSpace(line) == "[Interface]" {
				defaults := keeneticAWGDefaults
				if strings.HasSuffix(line, "\r\n") {
					defaults = strings.ReplaceAll(defaults, "\n", "\r\n")
				}
				lines[i] += defaults
				return []byte(strings.Join(lines, "")), nil
			}
		}
		return nil, errBrokenConfig
	default:
		return nil, ErrKeeneticProtocol
	}
}
