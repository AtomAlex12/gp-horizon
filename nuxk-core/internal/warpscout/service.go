// Package warpscout manages isolated WARPSCOUT scan jobs and private profiles.
package warpscout

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"time"
)

var (
	ErrUnavailable       = errors.New("WARPSCOUT недоступен")
	ErrBusy              = errors.New("WARPSCOUT уже выполняет задачу")
	ErrNotRegistered     = errors.New("Сначала зарегистрируйте аккаунт WARPSCOUT")
	ErrNoRunningJob      = errors.New("Нет активной задачи WARPSCOUT")
	ErrInvalidOptions    = errors.New("Недопустимые параметры WARPSCOUT")
	ErrInvalidSelection  = errors.New("Выберите рабочий эндпоинт последнего завершённого сканирования")
	ErrInvalidName       = errors.New("Имя профиля должно содержать от 1 до 48 символов")
	ErrProfileNotFound   = errors.New("Профиль WARPSCOUT не найден")
	errStorage           = errors.New("Не удалось записать закрытые данные WARPSCOUT")
	errBrokenConfig      = errors.New("WARPSCOUT не сформировал корректный профиль")
	errEmptyRegistration = errors.New("WARPSCOUT не сохранил действительный аккаунт")
)

type Status struct {
	UnavailableReason string    `json:"unavailable_reason,omitempty"`
	Available         bool      `json:"available"`
	Registered        bool      `json:"registered"`
	Job               *Job      `json:"job"`
	Profiles          []Profile `json:"profiles"`
}

type Job struct {
	ID       string          `json:"id"`
	Kind     string          `json:"kind"`
	State    string          `json:"state"`
	Args     []string        `json:"args"`
	Options  *Options        `json:"options,omitempty"`
	Results  []Result        `json:"results"`
	Error    string          `json:"error,omitempty"`
	Progress []ProgressEvent `json:"progress,omitempty"`
}

type Service struct {
	command        string
	dir            string
	commandContext func(context.Context, string, ...string) *exec.Cmd

	mu       sync.Mutex
	job      *Job
	cancel   context.CancelFunc
	template []byte
}

// New constructs a service for a trusted absolute executable and a dedicated
// private state directory. An unavailable binary leaves stored profiles usable.
func New(command, dir string) *Service {
	return &Service{command: command, dir: dir, commandContext: exec.CommandContext}
}

// Available reports whether command and the state path can be used by the service.
func Available(command, dir string) bool {
	if !filepath.IsAbs(command) || !filepath.IsAbs(dir) {
		return false
	}
	info, err := os.Stat(command)
	return err == nil && info.Mode().IsRegular() && (runtime.GOOS == "windows" || info.Mode().Perm()&0o111 != 0)
}

func (s *Service) Status() Status {
	s.mu.Lock()
	defer s.mu.Unlock()
	status := Status{Available: Available(s.command, s.dir), Profiles: s.profiles()}
	status.Registered = s.registered()
	if s.job != nil {
		job := *s.job
		job.Args = slices.Clone(job.Args)
		job.Results = slices.Clone(job.Results)
		job.Progress = slices.Clone(job.Progress)
		for i := range job.Results {
			row := &job.Results[i]
			row.EndpointPingMS = cloneValue(row.EndpointPingMS)
			row.TunnelPingMS = cloneValue(row.TunnelPingMS)
			row.LossPercent = cloneValue(row.LossPercent)
			row.SpeedMbps = cloneValue(row.SpeedMbps)
		}
		if job.Options != nil {
			o := *job.Options
			o.Jc, o.Jmin, o.Jmax = cloneValue(o.Jc), cloneValue(o.Jmin), cloneValue(o.Jmax)
			job.Options = &o
		}
		status.Job = &job
	}
	return status
}

func (s *Service) Register(ctx context.Context) error {
	return s.launch(ctx, "register", []string{"register", "-plain"}, nil, 15*time.Minute)
}

func (s *Service) Start(ctx context.Context, options Options) error {
	normalized, args, err := prepareOptions(options)
	if err != nil {
		return err
	}
	limit := 30 * time.Minute
	if normalized.Full || normalized.SweepPorts == "all" || normalized.Sample > 256 || normalized.Speed {
		limit = 2 * time.Hour
	}
	return s.launch(ctx, "scan", args, &normalized, limit)
}

func (s *Service) launch(ctx context.Context, kind string, args []string, options *Options, limit time.Duration) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.cancel != nil {
		return ErrBusy
	}
	if !Available(s.command, s.dir) {
		return ErrUnavailable
	}
	if kind == "scan" && !s.registered() {
		return ErrNotRegistered
	}
	if err := ensurePrivateDir(s.dir); err != nil {
		return errStorage
	}
	id := newID()
	dir := filepath.Join(s.dir, ".run-"+id)
	if err := os.Mkdir(dir, 0o700); err != nil {
		return errStorage
	}
	// A task outlives the HTTP request that accepted it.
	runCtx, cancel := context.WithTimeout(context.Background(), limit)
	s.job = &Job{
		ID: id, Kind: kind, State: "running",
		Args: args, Options: options, Results: []Result{},
	}
	if kind == "scan" {
		s.job.appendProgress(slog.LevelInfo, "Сканирование запущено")
	}
	s.template = nil
	s.cancel = cancel
	go s.run(runCtx, dir, s.job, cancel)
	return nil
}

// Stop requests cancellation. The job remains running until the process has
// exited and its temporary files have been cleaned up.
func (s *Service) Stop() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.cancel == nil {
		return ErrNoRunningJob
	}
	s.cancel()
	return nil
}

type processOutput struct {
	account  []byte
	template []byte
	results  []Result
}

func (s *Service) run(ctx context.Context, dir string, job *Job, cancel context.CancelFunc) {
	started := time.Now()
	defer cancel()
	output, err := s.execute(ctx, dir, job)
	for _, name := range []string{accountFile, reportFile, templateFile} {
		_ = os.Remove(filepath.Join(dir, name))
	}
	_ = os.Remove(dir)

	s.mu.Lock()
	defer s.mu.Unlock()
	s.cancel = nil
	switch ctx.Err() {
	case context.Canceled:
		job.State = "stopped"
	case context.DeadlineExceeded:
		job.State = "error"
		job.Error = "Задача WARPSCOUT превысила лимит времени"
	default:
		if len(output.account) > 0 && err == nil {
			if writePrivate(s.accountPath(), output.account) != nil {
				err = errStorage
			}
		}
		if output.results != nil {
			job.Results = output.results
		}
		if err != nil {
			job.State = "error"
			job.Error = err.Error()
		} else {
			job.State = "done"
			s.template = output.template
		}
	}
	if job.Kind == "scan" {
		switch job.State {
		case "stopped":
			job.appendProgress(slog.LevelInfo, "Сканирование остановлено")
		case "done":
			job.appendProgress(slog.LevelInfo, "Сканирование завершено")
		case "error":
			job.appendProgress(slog.LevelWarn, "Сканирование завершилось с ошибкой")
		}
	} else {
		slog.Debug("WARPSCOUT job", "kind", job.Kind, "state", job.State, "elapsed", time.Since(started), "error", job.Error)
	}
}

const (
	accountFile  = "account.json"
	reportFile   = "report.txt"
	templateFile = "profile"
)

func (s *Service) execute(ctx context.Context, dir string, job *Job) (processOutput, error) {
	var output processOutput
	args := slices.Clone(job.Args)
	account := s.accountPath()
	if job.Kind == "register" {
		// Let the CLI rotate the previous account in place inside the private
		// run directory. Publish that file only after a validated success.
		account = filepath.Join(dir, accountFile)
		old, err := readPrivate(s.accountPath(), maxAccountSize)
		if err != nil && !os.IsNotExist(err) {
			return output, errStorage
		}
		if err == nil && os.WriteFile(account, old, 0o600) != nil {
			return output, errStorage
		}
	}
	args = append(args, "-a", account)
	report, template := filepath.Join(dir, reportFile), filepath.Join(dir, templateFile)
	if job.Kind == "scan" {
		args = append(args, "-o", report, "-conf", template)
	}
	cmd := s.commandContext(ctx, s.command, args...)
	cmd.Dir = dir
	cmd.WaitDelay = 3 * time.Second
	stderr := &diagnosticTail{}
	cmd.Stderr = stderr
	if job.Kind == "scan" {
		progress := newScanProgress(job.Options.Protocol, func(message string) {
			s.mu.Lock()
			defer s.mu.Unlock()
			job.appendProgress(slog.LevelInfo, message)
		})
		cmd.Stderr = io.MultiWriter(stderr, progress)
	}
	var emptyScan bool
	if err := cmd.Run(); err != nil {
		diagnostic := string(stderr.data)
		emptyScan = job.Kind == "scan" && isEmptyScan(diagnostic)
		if !emptyScan {
			return output, cliError(job.Kind, diagnostic)
		}
	}
	if job.Kind == "register" {
		accountData, err := readPrivate(account, maxAccountSize)
		if err != nil || !validAccount(accountData) {
			return output, errEmptyRegistration
		}
		output.account = accountData
		return output, nil
	}
	reportData, err := readRegular(report, maxReportSize, false)
	if err != nil {
		// The CLI exits 1 without writing a report when none of its
		// probes passed traffic or its geo filters exclude every row.
		if emptyScan && os.IsNotExist(err) {
			return output, nil
		}
		return output, errMalformedReport
	}
	if output.results, err = parseReport(reportData, job.Options.SweepPorts != ""); err != nil {
		return output, err
	}
	best := slices.IndexFunc(output.results, func(result Result) bool { return result.OK })
	if best < 0 {
		return output, nil
	}
	if emptyScan {
		return processOutput{}, errMalformedReport
	}
	data, err := readPrivate(template, maxConfigSize)
	if err != nil {
		return output, errBrokenConfig
	}
	// Validate the format before any result becomes selectable.
	if _, err := patchConfig(data, *job.Options, output.results[best].Endpoint); err != nil {
		return output, errBrokenConfig
	}
	output.template = data
	return output, nil
}

type diagnosticTail struct{ data []byte }

func (b *diagnosticTail) Write(p []byte) (int, error) {
	const capBytes = 4096
	size := len(p)
	if size >= capBytes {
		b.data = append(b.data[:0], p[size-capBytes:]...)
	} else {
		over := max(0, len(b.data)+size-capBytes)
		b.data = append(b.data[:copy(b.data, b.data[over:])], p...)
	}
	return size, nil
}

func cliError(kind, stderr string) error {
	if kind == "register" {
		if strings.Contains(stderr, "could not register directly or through a WARP tunnel") {
			return errors.New("Не удалось зарегистрироваться. Проверьте, доступен ли Cloudflare WARP с роутера")
		}
		return errors.New("WARPSCOUT завершил регистрацию с ошибкой")
	}
	switch {
	case containsAny(stderr, "no WARP account at ", "holds no MASQUE device", "no MASQUE device in the account file"):
		return errors.New("Для этого сканирования обновите регистрацию аккаунта WARPSCOUT")
	default:
		return errors.New("WARPSCOUT завершил сканирование с ошибкой")
	}
}

func isEmptyScan(stderr string) bool {
	return containsAny(stderr, "no working endpoints found", "no MASQUE endpoint passed data",
		"no endpoint landed on ", "every endpoint was excluded by ", "every matching endpoint was torn down mid-stream")
}

func containsAny(s string, patterns ...string) bool {
	return slices.ContainsFunc(patterns, func(p string) bool { return strings.Contains(s, p) })
}

func (s *Service) accountPath() string {
	return filepath.Join(s.dir, accountFile)
}

func (s *Service) registered() bool {
	if !isPrivateDir(s.dir) {
		return false
	}
	data, err := readPrivate(s.accountPath(), maxAccountSize)
	return err == nil && validAccount(bytes.TrimSpace(data))
}
