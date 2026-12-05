package warpscout

import "errors"

var ErrKeeneticProtocol = errors.New("Для импорта в WireGuard Keenetic выберите профиль AmneziaWG или WireGuard")

// KeeneticConfig returns the validated WARPSCOUT bytes for manual import.
func (s *Service) KeeneticConfig(id string) ([]byte, error) {
	profile, data, err := s.Config(id)
	if err != nil {
		return nil, err
	}
	switch profile.Protocol {
	case "wg", "awg":
		return data, nil
	default:
		return nil, ErrKeeneticProtocol
	}
}
