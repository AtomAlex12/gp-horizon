package keeneticwg

import (
	"context"
	"crypto/rand"
	"errors"
	"net"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
)

var errNativeImportVersion = errors.New("для штатного импорта профиля WARP требуется KeeneticOS 5.2.0 или новее")
var keeneticRelease = regexp.MustCompile(`^([0-9]+)\.([0-9]+)(?:$|[ .-])`)

func (a *Adapter) checkImportVersion(ctx context.Context) error {
	out, err := a.run(ctx, "show version")
	if err != nil {
		return errNativeImportVersion
	}
	for _, line := range strings.Split(out, "\n") {
		release, ok := strings.CutPrefix(strings.TrimSpace(line), "release:")
		if !ok {
			continue
		}
		parts := keeneticRelease.FindStringSubmatch(strings.TrimSpace(release))
		if len(parts) == 3 {
			major, majorErr := strconv.Atoi(parts[1])
			minor, minorErr := strconv.Atoi(parts[2])
			if majorErr == nil && minorErr == nil && (major > 5 || major == 5 && minor >= 2) {
				return nil
			}
		}
		break
	}
	return errNativeImportVersion
}

// importConfig gives the firmware's importer a short-lived URL for the
// tunnel profile. The file is never written out or served on the LAN.
func (a *Adapter) importConfig(ctx context.Context, config []byte) error {
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		return errNativeWrite
	}
	path := "/" + rand.Text() + ".conf"
	done := make(chan struct{})
	reportDownload := sync.OnceFunc(func() { close(done) })
	server := &http.Server{
		ReadHeaderTimeout: 3 * time.Second,
		WriteTimeout:      5 * time.Second,
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != path || (r.Method != http.MethodGet && r.Method != http.MethodHead) {
				http.NotFound(w, r)
				return
			}
			w.Header().Set("Content-Type", "application/octet-stream")
			w.Header().Set("Content-Length", strconv.Itoa(len(config)))
			w.Header().Set("Cache-Control", "no-store")
			if r.Method == http.MethodHead {
				return
			}
			if _, err := w.Write(config); err == nil && http.NewResponseController(w).Flush() == nil {
				reportDownload()
			}
		}),
	}
	go func() { _ = server.Serve(listener) }()
	defer server.Close()
	defer listener.Close()

	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	address := "http://" + listener.Addr().String() + path
	if err := a.writeProfileCommand(ctx, "interface "+a.id+" wireguard import "+address); err != nil {
		return errNativeWrite
	}
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return errNativeWrite
	}
}

func (a *Adapter) applyImportedProfile(ctx context.Context, config []byte, target nativeProfile, originalGlobal string) error {
	if err := a.importConfig(ctx, tunnelImportConfig(config)); err != nil {
		return err
	}
	// An acknowledgement and a completed download can precede the NDMS
	// running-config update. Wait for readback before the mux can start it.
	ctx, cancel := context.WithTimeout(ctx, 4*time.Second)
	defer cancel()
	tick := time.NewTicker(250 * time.Millisecond)
	defer tick.Stop()
	for {
		actual, err := a.readNativeProfile(ctx)
		if err == nil && matchesImportedProfile(target, actual) {
			status, err := a.nativeStatus(ctx)
			if err == nil {
				if !sameNativeRegistration(target, actual, status) {
					return errNativeIdentity
				}
				if err := a.Stop(ctx); err != nil {
					return err
				}
				if actual.global == originalGlobal {
					return nil
				}
				preserved := actual
				preserved.global = originalGlobal
				return a.changeNativeProfile(ctx, actual, preserved)
			}
		}
		select {
		case <-ctx.Done():
			return errNativeSnapshot
		case <-tick.C:
		}
	}
}

// DNS and Table are client routing directives. Domain routing and DNS are
// managed by Horizon, while the firmware imports the tunnel parameters.
func tunnelImportConfig(config []byte) []byte {
	var tunnel strings.Builder
	for _, line := range strings.SplitAfter(string(config), "\n") {
		field, _, _ := strings.Cut(line, "=")
		switch strings.TrimSpace(field) {
		case "DNS", "Table":
			continue
		}
		tunnel.WriteString(line)
	}
	return []byte(tunnel.String())
}
