package config

import (
	"errors"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	DefaultInfoEverySec  = 5
	DefaultProbeEverySec = 60
	MaxIntervalSeconds   = math.MaxInt64 / int64(time.Second)
)

var ErrPollingInterval = errors.New("Интервалы должны быть целыми положительными числами секунд.")

type PollingIntervals struct {
	InfoEverySec  int64 `json:"info_every_sec"`
	ProbeEverySec int64 `json:"probe_every_sec"`
}

func DefaultPolling() PollingIntervals {
	return PollingIntervals{InfoEverySec: DefaultInfoEverySec, ProbeEverySec: DefaultProbeEverySec}
}

func (c Config) Polling() PollingIntervals {
	s := DefaultPolling()
	if c.InfoEvery > 0 {
		s.InfoEverySec = int64(c.InfoEvery / time.Second)
	}
	if c.ProbeEvery > 0 {
		s.ProbeEverySec = int64(c.ProbeEvery / time.Second)
	}
	return s
}

// SavePolling changes the supplied intervals in one config write.
// A rename leaves the original config intact if writing the replacement fails.
func SavePolling(path string, s PollingIntervals, planeEverySec *int64) error {
	if s.InfoEverySec < 1 || s.InfoEverySec > MaxIntervalSeconds ||
		s.ProbeEverySec < 1 || s.ProbeEverySec > MaxIntervalSeconds {
		return ErrPollingInterval
	}

	entries := []assignment{
		{"INFO_EVERY", strconv.FormatInt(s.InfoEverySec, 10)},
		{"PROBE_EVERY", strconv.FormatInt(s.ProbeEverySec, 10)},
	}
	if planeEverySec != nil {
		if *planeEverySec < 1 || *planeEverySec > MaxIntervalSeconds {
			return ErrPollingInterval
		}
		entries = append(entries, assignment{"PLANE_EVERY", strconv.FormatInt(*planeEverySec, 10)})
	}
	return saveAssignments(path, entries...)
}

type assignment struct{ key, value string }

var configWriteMu sync.Mutex

func saveAssignments(path string, entries ...assignment) error {
	configWriteMu.Lock()
	defer configWriteMu.Unlock()
	mode := os.FileMode(0o600)
	var contents []byte
	info, err := os.Lstat(path)
	if err == nil {
		if info.Mode()&os.ModeSymlink != 0 {
			path, err = filepath.EvalSymlinks(path)
			if err != nil {
				return err
			}
			info, err = os.Stat(path)
			if err != nil {
				return err
			}
		}
		if !info.Mode().IsRegular() {
			return errors.New("Horizon config is not a regular file")
		}
		mode = info.Mode().Perm()
		contents, err = os.ReadFile(path)
		if err != nil {
			return err
		}
	} else if !os.IsNotExist(err) {
		return err
	}

	lines := strings.SplitAfter(string(contents), "\n")
	eol := "\n"
	if strings.Contains(string(contents), "\r\n") {
		eol = "\r\n"
	}
	for _, entry := range entries {
		lineValue := entry.key + `="` + entry.value + `"`
		index := -1
		for i, line := range lines {
			key, _, ok := strings.Cut(line, "=")
			if ok && strings.TrimSpace(key) == entry.key {
				index = i
			}
		}
		if index >= 0 {
			raw := lines[index]
			lines[index] = lineValue + raw[len(strings.TrimRight(raw, "\r\n")):]
		} else {
			lines = append(lines, lineValue+eol)
			if previous := len(lines) - 2; lines[previous] != "" && !strings.HasSuffix(lines[previous], "\n") {
				lines[previous] += eol
			}
		}
	}
	dir := filepath.Dir(path)
	temp, err := os.CreateTemp(dir, ".nuxk-config-*")
	if err != nil {
		return err
	}
	defer os.Remove(temp.Name())
	if err := temp.Chmod(mode); err != nil {
		temp.Close()
		return err
	}
	if _, err := temp.WriteString(strings.Join(lines, "")); err != nil {
		temp.Close()
		return err
	}
	if err := errors.Join(temp.Sync(), temp.Close()); err != nil {
		return err
	}
	if err := os.Rename(temp.Name(), path); err != nil {
		return err
	}
	if parent, err := os.Open(dir); err == nil {
		_ = parent.Sync()
		_ = parent.Close()
	}
	return nil
}
