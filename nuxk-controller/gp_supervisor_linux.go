//go:build linux

package main

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

func gpStableVersion(ref string) bool {
	return ref == "v0.5.0-alpha.5" || ref == "0f05cf164d6ab9bcb25b330ccb56ae9988732f2f"
}

func gpAPI2Version(ref string) bool {
	return gpStableVersion(ref) || ref == "v0.5.0-alpha.4" || ref == "8748e6c39248ddda5ee8ce7f32d3b5049f2432b8"
}

type gpServiceStatus struct {
	CoreVersion string `json:"core_version"`
	APIVersion  string `json:"api_version"`
	Storage     string `json:"storage"`
	Busy        *bool  `json:"busy"`
	Operation   string `json:"operation"`
	Idempotent  bool   `json:"backup_restore_idempotency"`
	State       string `json:"state"` // API 1
}

var gpLoopbackTransport = &http.Transport{}
var errGPUnready = errors.New("GP не подтвердил готовность")

func (s *Supervisor) gpProbeClient() *http.Client {
	client := *s.http
	if client.Transport == nil {
		client.Transport = gpLoopbackTransport
	}
	client.CheckRedirect = func(_ *http.Request, _ []*http.Request) error { return http.ErrUseLastResponse }
	return &client
}

// gpStatus uses the same credentials as the proxy, without changing them.
func (s *Supervisor) gpStatus(ctx context.Context, p *pluginProc, ref string) (gpServiceStatus, error) {
	var status gpServiceStatus
	st, err := OpenStore(s.DataDir)
	if err != nil {
		return status, fmt.Errorf("чтение сохранённого доступа GP: %w", err)
	}
	c := NewGPClient("http://"+p.m.Listen, st, nil)
	// Match the isolated Core instance, even if the host has a proxy configured.
	c.HTTP = s.gpProbeClient()
	c.v2 = gpAPI2Version(ref)
	passwords := []string{st.PluginSecret("gp"), st.PluginNext("gp")}
	if passwords[0] == "" {
		passwords = append(passwords, "admin")
	}
	var token string
	for _, password := range passwords {
		if password == "" {
			continue
		}
		bearer, code, err := c.login(ctx, password)
		if err != nil {
			return status, fmt.Errorf("вход в GP: %w", err)
		}
		if code == http.StatusOK && bearer.Token != "" {
			token = bearer.Token
			break
		}
	}
	if token == "" {
		return status, errors.New("GP не принял сохранённый пароль контроллера")
	}
	path := "/api/core/status"
	if c.v2 {
		path = "/api/v2/service/status"
	}
	code, err := c.authRequest(ctx, http.MethodGet, path, token, nil, &status)
	if err != nil {
		return status, fmt.Errorf("состояние GP: %w", err)
	}
	if code != http.StatusOK {
		return status, fmt.Errorf("состояние GP: HTTP %d", code)
	}
	if c.v2 {
		if status.APIVersion != "2" || status.Storage != "ready" || status.Busy == nil {
			return status, fmt.Errorf("GP не готов: API %q, хранилище %q", status.APIVersion, status.Storage)
		}
		if gpStableVersion(ref) && (status.CoreVersion != "0.5.0" || !status.Idempotent) {
			return status, fmt.Errorf("GP: Core %q не подтвердил возможности сборки %s", status.CoreVersion, ref)
		}
	} else if status.State != "idle" && status.State != "running" {
		return status, fmt.Errorf("неизвестное состояние GP: %q", status.State)
	}
	return status, nil
}

// gpIdle must be called while holding gpSwitch. It excludes both a mutation
// in transit and a search or other operation already admitted by Core.
func (s *Supervisor) gpIdle(p *pluginProc) error {
	s.mu.Lock()
	ref, phase := p.st.Version, p.phase
	s.mu.Unlock()
	if phase == "starting" {
		return errors.New("GP ещё запускается")
	}
	if phase != "running" {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	status, err := s.gpStatus(ctx, p, ref)
	if err != nil {
		return err
	}
	if status.State == "running" || (status.Busy != nil && *status.Busy) {
		return errGPBusy
	}
	return nil
}

func (s *Supervisor) handleGPLifecycle(p *pluginProc, req supReq) supResp {
	reject := func(err error) supResp {
		return supResp{Error: err.Error(), Busy: errors.Is(err, errGPBusy)}
	}
	if !p.gpLifecycle.TryLock() {
		return reject(errGPBusy)
	}
	staging := false
	defer func() {
		if !staging {
			p.gpLifecycle.Unlock()
		}
	}()
	if !p.gpSwitch.TryLock() {
		return reject(errGPBusy)
	}
	defer p.gpSwitch.Unlock()

	s.mu.Lock()
	st, phase := p.st, p.phase
	s.mu.Unlock()
	ok := supResp{OK: true}
	if req.Op == "enable" && st.Enabled && phase == "running" {
		return ok
	}
	if err := s.gpIdle(p); err != nil {
		return reject(err)
	}
	switch req.Op {
	case "install":
		target := req.Version
		if target == "" {
			target = p.m.DefaultVersion
		}
		if !versionRe.MatchString(target) {
			return reject(fmt.Errorf("недопустимая версия: %s", target))
		}
		if _, err := s.gpSchema(p, target, false); err != nil {
			return reject(err)
		}
		s.mu.Lock()
		p.installing, p.notice = true, ""
		if st.Version == "" {
			s.setPhase(p, "installing", "")
		}
		s.mu.Unlock()
		staging = true
		go s.install(p, target)
	case "rollback":
		if err := s.rollback(p, ""); err != nil {
			return reject(err)
		}
	case "restart", "enable", "disable":
		if st.Version == "" {
			return reject(errors.New("плагин не установлен"))
		}
		if req.Op == "restart" && !st.Enabled {
			return ok
		}
		if req.Op != "disable" {
			if err := s.recoverGP(p, nil); err != nil {
				return reject(err)
			}
		}
		if req.Op != "restart" {
			st.Enabled = req.Op == "enable"
			if err := s.writeState(p.m.Name, st); err != nil {
				return reject(err)
			}
		}
		s.stopAndWait(p)
		s.mu.Lock()
		p.st, p.restarts = st, 0
		if st.Enabled {
			s.startLocked(p)
		}
		s.mu.Unlock()
	}
	return ok
}

func (s *Supervisor) serveGPLease(conn net.Conn) {
	s.mu.Lock()
	p := s.procs["gp"]
	s.mu.Unlock()
	if p == nil {
		jsonReply(conn, supResp{Error: "нет плагина GP"})
		return
	}
	if !p.gpSwitch.TryLock() {
		jsonReply(conn, supResp{Busy: true, Error: errGPBusy.Error()})
		return
	}
	defer p.gpSwitch.Unlock()
	s.mu.Lock()
	running := p.phase == "running"
	s.mu.Unlock()
	if !running {
		jsonReply(conn, supResp{Error: "плагин GP не запущен"})
		return
	}
	if jsonReply(conn, supResp{OK: true}) != nil {
		return
	}
	conn.SetDeadline(time.Time{})
	var closeSignal [1]byte
	conn.Read(closeSignal[:])
}

func (s *Supervisor) gpSchema(p *pluginProc, target string, rollback bool) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	guard := filepath.Join(p.m.dir, "check-state.py")
	args := []string{"/usr/bin/python3", guard, s.pluginDir("gp"), target}
	if rollback {
		args = append(args, "rollback")
	}
	cmd := s.command(args, nil)
	cmd.Env = []string{"PATH=/usr/sbin:/usr/bin:/sbin:/bin", "LANG=C.UTF-8"}
	// As with recipes, the trusted guard is a child with no capabilities.
	result := make(chan error, 1)
	var output strings.Builder
	cmd.Stdout, cmd.Stderr = &output, &output
	if err := cmd.Start(); err != nil {
		return "", fmt.Errorf("не запустилась проверка базы GP: %w", err)
	}
	go func() { result <- cmd.Wait() }()
	select {
	case err := <-result:
		if err != nil {
			return "", fmt.Errorf("проверка базы GP: %s (%w)", strings.TrimSpace(output.String()), err)
		}
		mode := strings.TrimSpace(output.String())
		switch mode {
		case "fresh", "legacy", "reuse":
			return mode, nil
		default:
			return "", errors.New("проверка базы GP: неизвестный режим данных")
		}
	case <-ctx.Done():
		killGroup(cmd, result)
		return "", errors.New("истекло время проверки базы GP")
	}
}

func (s *Supervisor) gpRollbackAllowed(p *pluginProc, target string) error {
	if target == "" {
		return nil
	}
	_, err := s.gpSchema(p, target, true)
	s.mu.Lock()
	p.rollbackBlocked = ""
	if err != nil {
		p.rollbackBlocked = err.Error()
	}
	s.mu.Unlock()
	return err
}

// GP writes state.json before starting a new executable. On restart the
// recorded version is authoritative, including after an interrupted switch.
func (s *Supervisor) recoverGP(p *pluginProc, stateErr error) error {
	if stateErr != nil {
		if !errors.Is(stateErr, os.ErrNotExist) {
			return fmt.Errorf("чтение состояния GP: %w", stateErr)
		}
		_, err := os.Lstat(filepath.Join(s.pluginDir("gp"), "current"))
		if !errors.Is(err, os.ErrNotExist) {
			return errors.New("отсутствует состояние GP, хотя цель запуска существует")
		}
		return nil
	}
	ref := p.st.Version
	if ref == "" {
		return nil
	}
	if !versionRe.MatchString(ref) {
		return fmt.Errorf("сохранена недопустимая версия GP: %q", ref)
	}
	final := filepath.Join(s.pluginDir("gp"), "versions", ref)
	if _, err := os.Stat(final); errors.Is(err, os.ErrNotExist) {
		// Replacing the same version moves the previous directory aside first.
		if err := os.Rename(final+".old", final); err != nil {
			return fmt.Errorf("восстановление каталога версии GP %s: %w", ref, err)
		}
	} else if err != nil {
		return err
	}
	if _, err := s.gpSchema(p, ref, false); err != nil {
		return err
	}
	if err := s.point("gp", ref); err != nil {
		return fmt.Errorf("восстановление ссылки GP %s: %w", ref, err)
	}
	s.gpRollbackAllowed(p, p.st.Previous)
	return nil
}

func (s *Supervisor) verifyGPHealth(ctx context.Context, p *pluginProc, header http.Header, ref string, pid int) error {
	if gpStableVersion(ref) &&
		(header.Get("X-GP-Core-Version") != "0.5.0" || header.Get("X-GP-Core-Pid") != strconv.Itoa(pid)) {
		return errors.New("адрес GP не подтвердил версию и PID запущенного процесса")
	}
	_, err := s.gpStatus(ctx, p, ref)
	return err
}
