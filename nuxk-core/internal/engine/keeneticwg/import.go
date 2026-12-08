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

// CheckVersion checks that the current KeeneticOS release supports native WARP.
func CheckVersion(ctx context.Context) error {
	return checkVersion(ctx, command)
}

func (a *Adapter) checkImportVersion(ctx context.Context) error {
	return checkVersion(ctx, a.run)
}

func checkVersion(ctx context.Context, run func(context.Context, string) (string, error)) error {
	out, err := run(ctx, "show version")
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
func (a *Adapter) importConfig(ctx context.Context, config []byte, managed bool) error {
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		return errNativeWrite
	}
	nonce := rand.Text()
	path := "/" + nonce + ".conf"
	if managed {
		// NDMS uses the configuration filename as the interface description.
		// Keep the ownership marker stable and the private URL unguessable.
		path = "/" + nonce + "/" + managedDescription + ".conf"
	}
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
	// NDMS accepts URL imports in the CLI but rejects them through RCI parse.
	// The CLI sees only the short-lived loopback URL, never profile contents.
	if _, err := a.run(ctx, "interface "+a.id+" wireguard import "+address); err != nil {
		return errNativeWrite
	}
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return errNativeWrite
	}
}

func (a *Adapter) applyImportedProfile(ctx context.Context, config []byte, target nativeProfile, stagedGlobal string, managed bool) error {
	if err := a.importConfig(ctx, tunnelImportConfig(config), managed); err != nil {
		return err
	}
	// An acknowledgement and a completed download can precede the NDMS
	// running-config update. Wait for readback before the mux can start it.
	readbackCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	tick := time.NewTicker(250 * time.Millisecond)
	defer tick.Stop()
	for {
		actual, err := a.readNativeProfile(readbackCtx)
		if err == nil && matchesImportedProfile(target, actual) {
			status, err := a.nativeStatus(readbackCtx)
			if err == nil {
				if !sameNativeRegistration(target, actual, status) {
					return errNativeIdentity
				}
				if err := a.Stop(ctx); err != nil {
					return err
				}
				if actual.global == stagedGlobal {
					return nil
				}
				desired := actual
				desired.global = stagedGlobal
				return a.changeNativeProfile(ctx, actual, desired)
			}
		}
		select {
		case <-readbackCtx.Done():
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
