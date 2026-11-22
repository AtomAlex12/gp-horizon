package amneziawg

import (
	"bufio"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
)

const horizonProfile = "# Horizon profile "

var profileRef = regexp.MustCompile(`^[a-zA-Z0-9-]{1,64}$`)

func (a *Adapter) ProfileID() string {
	if !a.ProfileConfigured() {
		return ""
	}
	f, err := os.Open(a.config)
	if err != nil {
		return ""
	}
	defer f.Close()
	scan := bufio.NewScanner(f)
	if !scan.Scan() {
		return ""
	}
	id, ok := strings.CutPrefix(scan.Text(), horizonProfile)
	if !ok || !profileRef.MatchString(id) {
		return ""
	}
	return id
}

// StageProfile reads the installed profile once, validates the replacement and
// returns callbacks for the serialized transport switch and its rollback.
func (a *Adapter) StageProfile(id, config string) (func() error, func() error, error) {
	config = horizonProfile + id + "\n" + config
	if !profileRef.MatchString(id) || len(config) > MaxProfileSize {
		return nil, nil, ErrInvalidProfile
	}
	if _, err := parseProfile(strings.NewReader(config)); err != nil {
		return nil, nil, fmt.Errorf("%w: %s", ErrInvalidProfile, err)
	}
	var old []byte
	info, err := os.Lstat(a.config)
	switch {
	case os.IsNotExist(err):
	case err != nil:
		return nil, nil, ErrProfileUnavailable
	case !info.Mode().IsRegular() || info.Mode().Perm()&0077 != 0 || info.Size() > MaxProfileSize:
		return nil, nil, ErrProfileUnavailable
	default:
		old, err = os.ReadFile(a.config)
		if err != nil {
			return nil, nil, ErrProfileUnavailable
		}
	}
	return func() error { return writePrivateProfile(a.config, config) }, func() error {
		if old == nil {
			return os.Remove(a.config)
		}
		return writePrivateProfile(a.config, string(old))
	}, nil
}

var ErrInvalidProfile = errors.New("недопустимый профиль WG / AWG")

// BundleDir is the private installation location used by nuxk awg.
const BundleDir = "/opt/libexec/nuxk/amneziawg"

func bundledInstalled(dir string) bool {
	if info, err := os.Lstat(dir); err != nil || !info.IsDir() {
		return false
	}
	for _, name := range []string{"amneziawg-go", "awg"} {
		info, err := os.Lstat(filepath.Join(dir, name))
		if err != nil || !info.Mode().IsRegular() || info.Mode().Perm()&0111 == 0 {
			return false
		}
	}
	return true
}

// Bundle reports the privately installed pair and its release marker, when present.
func Bundle() (bool, string) {
	if !bundledInstalled(BundleDir) {
		return false, ""
	}
	data, _ := os.ReadFile(filepath.Join(BundleDir, ".release"))
	return true, strings.TrimSpace(string(data))
}

// Installed checks either complete kit without starting a process.
func Installed() bool { return installed(BundleDir) }

func installed(dir string) bool {
	if bundledInstalled(dir) {
		return true
	}
	_, daemonErr := exec.LookPath("amneziawg-go")
	_, toolErr := exec.LookPath("awg")
	return daemonErr == nil && toolErr == nil
}

func (a *Adapter) Installed() bool { return Installed() }

func (a *Adapter) ProfileConfigured() bool {
	info, err := os.Lstat(a.config)
	return err == nil && info.Mode().IsRegular() && info.Mode().Perm()&0077 == 0 && info.Size() > 0
}

// SaveProfile atomically replaces the private file after validation.
func (a *Adapter) SaveProfile(config string) error {
	if len(config) > MaxProfileSize {
		return fmt.Errorf("%w: файл больше 32 КиБ", ErrInvalidProfile)
	}
	if _, err := parseProfile(strings.NewReader(config)); err != nil {
		return fmt.Errorf("%w: %s", ErrInvalidProfile, err)
	}
	if err := writePrivateProfile(a.config, config); err != nil {
		return errors.New("не удалось сохранить профиль на роутере")
	}
	return nil
}

func writePrivateProfile(path, config string) error {
	file, err := os.CreateTemp(filepath.Dir(path), ".warp-awg-*")
	if err != nil {
		return err
	}
	defer os.Remove(file.Name())
	defer file.Close()
	if _, err := file.WriteString(config); err != nil {
		return err
	}
	if err := file.Sync(); err != nil {
		return err
	}
	if err := file.Close(); err != nil {
		return err
	}
	return os.Rename(file.Name(), path)
}
