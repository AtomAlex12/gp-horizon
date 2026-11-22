package warpscout

import (
	"bytes"
	"context"
	"fmt"
	"log/slog"
	"strconv"
	"strings"
	"time"
)

const (
	maxProgressEvents = 30
	maxProgressLine   = 512
)

type ProgressEvent struct {
	Seq     int    `json:"seq"`
	At      int64  `json:"at"`
	Message string `json:"message"`
}

// appendProgress publishes a sanitized event once, under the service mutex.
func (j *Job) appendProgress(level slog.Level, message string) {
	seq := 1
	if n := len(j.Progress); n > 0 {
		seq = j.Progress[n-1].Seq + 1
		if n == maxProgressEvents {
			copy(j.Progress, j.Progress[1:])
			j.Progress = j.Progress[:n-1]
		}
	}
	j.Progress = append(j.Progress, ProgressEvent{Seq: seq, At: time.Now().Unix(), Message: message})
	slog.Log(context.Background(), level, "WARPSCOUT: "+message, "component", "warpscout", "run_id", j.ID)
}

type scanPhase struct {
	label string
	title string
}

// scanProgress recognizes the stderr records emitted by WARPSCOUT 0.16.1
// plainEmit. Only fixed titles and parsed counts may reach the public journal.
type scanProgress struct {
	phases  [4]scanPhase
	emit    func(string)
	line    [maxProgressLine]byte
	length  int
	discard bool
	active  *scanPhase
	total   uint64
	done    uint64
}

func newScanProgress(protocol string, emit func(string)) *scanProgress {
	return &scanProgress{
		phases: [4]scanPhase{
			{"Phase 1: probing reachable WARP ports", "Проверка доступности портов WARP"},
			{"Phase 1: sweeping alternate WARP ports", "Проверка запасных портов WARP"},
			{"Phase 2: verifying tunnels (proto=" + protocol + ")", "Проверка туннелей"},
			{"Speedtest phase: measuring picked endpoints one at a time", "Измерение скорости"},
		},
		emit: emit,
	}
}

func (p *scanProgress) Write(data []byte) (int, error) {
	size := len(data)
	for len(data) > 0 {
		part, rest, newline := bytes.Cut(data, []byte{'\n'})
		if len(part) > len(p.line)-p.length {
			p.discard = true
		}
		if !p.discard {
			p.length += copy(p.line[p.length:], part)
		}
		if newline {
			if !p.discard {
				p.parseLine(strings.TrimSuffix(string(p.line[:p.length]), "\r"))
			}
			p.length, p.discard = 0, false
		}
		data = rest
	}
	return size, nil
}

func (p *scanProgress) parseLine(line string) {
	if counter, ok := strings.CutPrefix(line, "  "); ok {
		p.parseCounter(counter)
		return
	}
	for i := range p.phases {
		phase := &p.phases[i]
		record, ok := strings.CutPrefix(line, phase.label+": ")
		if !ok {
			continue
		}
		if raw, ok := strings.CutSuffix(record, "..."); ok {
			if total, err := strconv.ParseUint(raw, 10, 32); err == nil {
				p.active, p.total, p.done = phase, total, 0
				p.emit(fmt.Sprintf("%s — всего %d", phase.title, total))
			}
			return
		}
		if phase == p.active && isPhaseEnd(i, record) {
			p.active = nil
			p.emit(phase.title + " — завершено")
		}
		return
	}
}

func (p *scanProgress) parseCounter(counter string) {
	doneRaw, totalRaw, ok := strings.Cut(counter, "/")
	if p.active == nil || !ok {
		return
	}
	done, doneErr := strconv.ParseUint(doneRaw, 10, 32)
	total, totalErr := strconv.ParseUint(totalRaw, 10, 32)
	if doneErr != nil || totalErr != nil || total != p.total || done <= p.done || done >= total {
		return
	}
	p.done = done
	p.emit(fmt.Sprintf("%s — %d/%d", p.active.title, done, total))
}

func isPhaseEnd(phase int, summary string) bool {
	switch phase {
	case 0, 1:
		return summary == "none reachable" ||
			strings.HasPrefix(summary, "reachable ports [") && strings.HasSuffix(summary, "]")
	case 2:
		return summary == "done"
	case 3:
		return summary == "nothing measured" ||
			strings.HasPrefix(summary, "fastest ") && strings.Contains(summary, " Mbps at ")
	default:
		return false
	}
}
