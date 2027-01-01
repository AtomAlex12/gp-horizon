package warpscout

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"nuxk.dev/horizon/core/internal/logbuf"
)

func TestPreviewValidatesBeforeLaunching(t *testing.T) {
	service := New("", "")
	got, err := service.Preview(Options{
		Protocol: "awg", IPv6: true, TunPing: true, Speed: true, Full: true,
		Node: "FRA,ams", Country: "de", ExcludeNode: "DME", ExcludeCountry: "RU",
		Target: "2001:db8::1,2001:db8::2/128", SweepPorts: "open",
		PingTarget: "ping.example.org", TunPingCount: 7, Timeout: 8, TunnelJobs: 4,
		GenI1: "dns", I1SNI: "example.org", GenJunk: true,
	})
	want := []string{"scan", "-plain", "-p", "awg", "-6", "-P", "-speed", "-full",
		"-node", "FRA,AMS", "-country", "DE", "-exclude-node", "DME", "-exclude-country", "RU",
		"-target", "2001:db8::1,2001:db8::2/128", "-sweep-ports", "open", "-ping-target", "ping.example.org",
		"-tun-ping-count", "7", "-t", "8", "-jt", "4", "-gen-junk", "-gen-i1", "dns", "-i1-sni", "example.org"}
	if err != nil || !slices.Equal(got, want) {
		t.Fatalf("Preview = %q, %v", got, err)
	}
	for _, options := range []Options{
		{Protocol: "http"}, {Target: "--conf=/tmp/secret"}, {Target: "198.51.100.0/19"}, {Target: "198.51.100.1,[2001:db8::1]"},
		{IPv6: true, Target: "198.51.100.2"}, {PingTarget: "example.org"}, {TunPingCount: 4},
		{Port: 500, SweepPorts: "all"}, {Protocol: "masque-h2", ExcludeNode: "FRA"},
		{Protocol: "wg", GenJunk: true}, {I1: "none", GenI1: "dns"}, {GenI1: "bad"},
		{Protocol: "masque", MasqueSNI: "https://test.invalid"}, {Protocol: "wg", MasqueAttempts: 1},
		{Country: "RUS"}, {Node: "FRA;-full"}, {I1: "<r 99999>"}, {Full: true, Sample: 20},
	} {
		if _, err := service.Preview(options); !errors.Is(err, ErrInvalidOptions) {
			t.Errorf("invalid options %+v returned %v", options, err)
		}
	}
}

func TestScanSavesExactEndpointAndKeepsSecretsPrivate(t *testing.T) {
	s := fixtureService(t)
	if err := s.Start(t.Context(), Options{}); !errors.Is(err, ErrNotRegistered) {
		t.Fatalf("scan before register: %v", err)
	}
	register(t, s)
	// Closing an HTTP request's context must not terminate a background job.
	ctx, cancel := context.WithCancel(t.Context())
	if err := s.Start(ctx, Options{Protocol: "awg", SweepPorts: "all"}); err != nil {
		t.Fatal(err)
	}
	cancel()
	job := waitJob(t, s, "done")
	if len(job.Results) != 3 || !job.Results[0].OK || !job.Results[1].OK || job.Results[2].OK {
		t.Fatalf("results: %+v", job.Results)
	}
	if row := job.Results[1]; row.Endpoint != "198.51.100.24:500" || row.Node != "FRA" ||
		row.NodeLocation != "Frankfurt, DE" || row.SpeedMbps == nil || *row.SpeedMbps != 25.5 ||
		row.TunnelPingMS == nil || *row.TunnelPingMS != 0.55 || row.LossPercent == nil || *row.LossPercent != 20 {
		t.Fatalf("metrics: %+v", row)
	}
	if _, err := s.Save(job.ID, job.Results[2].Endpoint, "torn"); !errors.Is(err, ErrInvalidSelection) {
		t.Fatalf("accepted torn row: %v", err)
	}
	if _, err := s.Save("another-run", job.Results[1].Endpoint, "stale"); !errors.Is(err, ErrInvalidSelection) {
		t.Fatalf("accepted stale job: %v", err)
	}
	if _, err := s.Save(job.ID, job.Results[1].Endpoint, strings.Repeat("я", 49)); !errors.Is(err, ErrInvalidName) {
		t.Fatalf("accepted a 49-character name: %v", err)
	}
	p, err := s.Save(job.ID, job.Results[1].Endpoint, strings.Repeat("я", 48))
	if err != nil {
		t.Fatal(err)
	}
	s = New(s.command, s.dir)
	status := s.Status()
	if !status.Registered || len(status.Profiles) != 1 || !reflect.DeepEqual(status.Profiles[0], p) {
		t.Fatalf("restarted: %+v", status)
	}
	p, data, err := s.Config(p.ID)
	want := strings.Replace(testWGConfig, "198.51.100.24:2408", "198.51.100.24:500", 1)
	if err != nil || string(data) != want || p.Endpoint != "198.51.100.24:500" {
		t.Fatalf("saved exact config: %v, %+v", err, p)
	}
	if _, _, err := s.Config("../account"); !errors.Is(err, ErrProfileNotFound) {
		t.Fatalf("accepted traversal: %v", err)
	}
	safe, err := json.Marshal(status)
	if err != nil || strings.Contains(string(safe), "fixture-token") || strings.Contains(string(safe), "private_key") ||
		strings.Contains(string(safe), "Endpoint =") || strings.Contains(string(safe), "account.json") {
		t.Fatal("status leaked credentials or private paths")
	}
}

func TestMasqueSaveUsesNativeEndpointAndMetadata(t *testing.T) {
	s := fixtureService(t)
	register(t, s)
	for _, tc := range []struct{ protocol, field, mode string }{
		{"masque", "endpoint_v4", "quic"},
		{"masque-h2", "endpoint_h2_v4", "http2"},
	} {
		if err := s.Start(t.Context(), Options{Protocol: tc.protocol, MasqueSNI: "example.org", MasqueAttempts: 2}); err != nil {
			t.Fatal(err)
		}
		job := waitJob(t, s, "done")
		p, err := s.Save(job.ID, "198.51.100.24:500", tc.protocol)
		if err != nil {
			t.Fatal(err)
		}
		p, data, err := s.Config(p.ID)
		if err != nil || p.Port != 500 || p.SNI != "example.org" || p.Mode != tc.mode {
			t.Fatalf("MASQUE metadata: %+v, %v", p, err)
		}
		var native map[string]string
		if err := json.Unmarshal(data, &native); err != nil {
			t.Fatal(err)
		}
		if native[tc.field] != "198.51.100.24" || native["access_token"] != "fixture-token" {
			t.Fatalf("wrong native MASQUE config for %s", tc.protocol)
		}
	}
}

func TestStopWaitsForRealProcessAndRejectsReportsFromFailedRuns(t *testing.T) {
	s := fixtureService(t)
	register(t, s)
	if err := s.Start(t.Context(), Options{Port: 1}); err != nil {
		t.Fatal(err)
	}
	if err := s.Register(t.Context()); !errors.Is(err, ErrBusy) {
		t.Fatalf("concurrent register: %v", err)
	}
	running := s.Status().Job
	if running == nil || running.State != "running" {
		t.Fatalf("scan should be running: %+v", running)
	}
	runDir := filepath.Join(s.dir, ".run-"+running.ID)
	deadline := time.Now().Add(5 * time.Second)
	for {
		if _, err := os.Stat(filepath.Join(runDir, "report.txt")); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("scan process did not start")
		}
		time.Sleep(5 * time.Millisecond)
	}
	if err := s.Stop(); err != nil {
		t.Fatal(err)
	}
	stopped := waitJob(t, s, "stopped")
	if _, err := s.Save(stopped.ID, "198.51.100.24:500", "stopped"); !errors.Is(err, ErrInvalidSelection) {
		t.Fatalf("accepted stopped scan: %v", err)
	}
	if _, err := os.Stat(runDir); !os.IsNotExist(err) {
		t.Fatalf("stopped scan left private artifacts: %v", err)
	}
	for _, tc := range []struct {
		port        int
		state       string
		resultCount int
	}{{2, "error", 0}, {3, "error", 0}, {4, "error", 0}, {5, "done", 0}, {6, "error", 0}, {7, "done", 1}} {
		if err := s.Start(t.Context(), Options{Port: tc.port}); err != nil {
			t.Fatal(err)
		}
		job := waitJob(t, s, tc.state)
		if (job.State == "error" && job.Error == "") || strings.Contains(job.Error, "fixture-token") {
			t.Fatalf("unsafe or empty error: %q", job.Error)
		}
		if len(job.Results) != tc.resultCount || (len(job.Results) > 0 && job.Results[0].OK) {
			t.Fatalf("unexpected results for port %d: %+v", tc.port, job.Results)
		}
		if _, err := s.Save(job.ID, "198.51.100.24:500", "failed"); !errors.Is(err, ErrInvalidSelection) {
			t.Fatalf("accepted failed scan: %v", err)
		}
	}
}

func TestWGPatchRejectsAnotherPeerAndMissingKey(t *testing.T) {
	chosen := netip.MustParseAddrPort("198.51.100.24:500")
	for _, data := range []string{
		testWGConfig + "[Peer]\nEndpoint = 198.51.100.8:500\n",
		strings.Replace(testWGConfig, "PrivateKey", "Unrecognized", 1),
		strings.Replace(testWGConfig, "198.51.100.24:2408", "broken", 1),
	} {
		if _, err := patchWG([]byte(data), chosen); err == nil {
			t.Fatal("invalid template accepted")
		}
	}
}

func TestScanDeadlineFailsJobAndAllowsNextJob(t *testing.T) {
	s := fixtureService(t)
	register(t, s)
	options, args, err := prepareOptions(Options{Port: 1})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.launch(t.Context(), "scan", args, &options, 150*time.Millisecond); err != nil {
		t.Fatal(err)
	}
	job := waitJob(t, s, "error")
	if !strings.Contains(job.Error, "лимит времени") || len(job.Results) != 0 {
		t.Fatalf("deadline: %+v", job)
	}
	if err := s.Start(t.Context(), Options{Port: 5}); err != nil {
		t.Fatal(err)
	}
	waitJob(t, s, "done")
}

func TestScanProgressIsPublicWhileProcessRuns(t *testing.T) {
	logs := logbuf.NewRing(100)
	previous := slog.Default()
	slog.SetDefault(slog.New(logbuf.NewHandler(io.Discard, logs, slog.LevelInfo, slog.LevelInfo)))
	t.Cleanup(func() { slog.SetDefault(previous) })
	s := fixtureService(t)
	register(t, s)
	if progress := publicScanProgress(t, *s.Status().Job); len(progress) != 0 {
		t.Fatal("registration published scan progress")
	}
	started := time.Now().Unix()
	if err := s.Start(t.Context(), Options{Port: 8}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if s.Stop() == nil {
			waitJob(t, s, "stopped")
		}
	})
	var running *Job
	var progress []scanProgressOnWire
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		running = s.Status().Job
		progress = publicScanProgress(t, *running)
		if running.State != "running" || len(progress) >= 10 {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	if running.State != "running" || len(progress) != 10 {
		t.Fatalf("expected the lifecycle and nine allowlisted events while running, state=%s progress=%+v", running.State, progress)
	}
	for i, event := range progress {
		if event.Seq != i+1 || event.At < started || event.At > time.Now().Unix() || event.Message == "" {
			t.Fatalf("malformed public event: %+v", event)
		}
		for _, secret := range []string{"fixture-token", s.accountPath(), "198.51.100.24", "7/15", "4/14", "15/15", "0/15"} {
			if strings.Contains(event.Message, secret) {
				t.Fatalf("unapproved progress payload: %q", event.Message)
			}
		}
	}
	for _, i := range []int{2, 5, 8} {
		if !strings.Contains(progress[i].Message, "2/15") {
			t.Fatalf("counter missing from phase event: %+v", progress[i])
		}
	}
	for range 3 {
		s.Status()
	}
	assertScanLogs(t, logs.Since(0, 100), running.ID, progress, "info")
	if err := s.Stop(); err != nil {
		t.Fatal(err)
	}
	stopped := waitJob(t, s, "stopped")
	ended := publicScanProgress(t, stopped)
	if len(ended) != len(progress)+1 || ended[len(progress)].Seq != len(progress)+1 ||
		!reflect.DeepEqual(ended[:len(progress)], progress) || stopped.Error != "" || len(stopped.Results) != 0 {
		t.Fatalf("stop did not preserve the running journal and append a terminal event: %+v", stopped)
	}
	assertScanLogs(t, logs.Since(0, 100), stopped.ID, ended, "info")
	if err := s.Start(t.Context(), Options{Port: 5}); err != nil {
		t.Fatal(err)
	}
	next := waitJob(t, s, "done")
	newProgress := publicScanProgress(t, next)
	if next.ID == stopped.ID || len(newProgress) != 2 || newProgress[0].Seq != 1 || newProgress[1].Seq != 2 {
		t.Fatalf("next scan retained events from a previous job: %+v", next)
	}
	assertScanLogs(t, logs.Since(0, 100)[len(ended):], next.ID, newProgress, "info")
	if err := s.Start(t.Context(), Options{Port: 2}); err != nil {
		t.Fatal(err)
	}
	failed := waitJob(t, s, "error")
	assertScanLogs(t, logs.Since(0, 100)[len(ended)+len(newProgress):], failed.ID, publicScanProgress(t, failed), "warn")
}

func assertScanLogs(t *testing.T, logs []logbuf.Entry, runID string, progress []scanProgressOnWire, lastLevel string) {
	t.Helper()
	if len(logs) != len(progress) {
		t.Fatalf("expected %d scan entries in the common log, got %+v", len(progress), logs)
	}
	for i, entry := range logs {
		level := "info"
		if i == len(logs)-1 {
			level = lastLevel
		}
		if entry.Level != level || entry.Msg != "WARPSCOUT: "+progress[i].Message ||
			entry.Attrs != "component=warpscout run_id="+runID {
			t.Fatalf("unexpected common log entry: %+v", entry)
		}
	}
}

func TestScanProgressKeepsBoundedTail(t *testing.T) {
	s := fixtureService(t)
	register(t, s)
	if err := s.Start(t.Context(), Options{Port: 9}); err != nil {
		t.Fatal(err)
	}
	job := waitJob(t, s, "done")
	progress := publicScanProgress(t, job)
	if len(progress) != 30 || progress[0].Seq != 14 || progress[len(progress)-1].Seq != 43 {
		t.Fatalf("expected the last 30 of 43 events: %+v", progress)
	}
	for i, event := range progress {
		if event.Seq != 14+i {
			t.Fatalf("tail is out of order: %+v", progress)
		}
	}
}

type scanProgressOnWire struct {
	Seq     int    `json:"seq"`
	At      int64  `json:"at"`
	Message string `json:"message"`
}

func publicScanProgress(t *testing.T, job Job) []scanProgressOnWire {
	t.Helper()
	payload, err := json.Marshal(job)
	if err != nil {
		t.Fatal(err)
	}
	var status struct {
		Progress []scanProgressOnWire `json:"progress"`
	}
	if err := json.Unmarshal(payload, &status); err != nil {
		t.Fatal(err)
	}
	return status.Progress
}

func TestReport019(t *testing.T) {
	const header = "ENDPOINT NODE SEEN AS ENDPOINT PING TUNNEL PING LOSS Mbps LOCATION\n"
	const row = "198.51.100.1:2408 HEL FI 18ms 21ms 0% 125 Vantaa, FI\n"
	const summary = "# WARP endpoints: 2 working / 70 probed\n"
	const picks = "# Best endpoint per node (lowest in-tunnel loss, then in-tunnel ping)\n"
	report := summary + header + row + "198.51.100.2:500 HEL FI ? ? - - Vantaa, FI\n" + picks + header
	got, err := parseReport([]byte(report+row), false)
	if err != nil || len(got) != 2 || got[0].Node != "HEL" || got[0].SeenAs != "FI" ||
		got[0].SpeedMbps == nil || *got[0].SpeedMbps != 125 || got[1].SpeedMbps != nil {
		t.Fatalf("unexpected report: %+v, %v", got, err)
	}
	if _, err := parseReport([]byte(report), false); !errors.Is(err, errMalformedReport) {
		t.Fatal("accepted truncated node picks")
	}
}

func fixtureService(t *testing.T) *Service {
	t.Helper()
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	s := New(executable, filepath.Join(t.TempDir(), "private"))
	report, err := filepath.Abs(filepath.Join("testdata", "report-0.16.1.txt"))
	if err != nil {
		t.Fatal(err)
	}
	s.commandContext = func(ctx context.Context, name string, args ...string) *exec.Cmd {
		helperArgs := append([]string{"-test.run=^TestWARPSCOUTFixtureProcess$", "--", report}, args...)
		return exec.CommandContext(ctx, name, helperArgs...)
	}
	return s
}

func register(t *testing.T, s *Service) {
	t.Helper()
	if err := s.Register(t.Context()); err != nil {
		t.Fatal(err)
	}
	waitJob(t, s, "done")
	if !s.Status().Registered {
		t.Fatal("registration did not persist")
	}
}

func waitJob(t *testing.T, s *Service, state string) Job {
	t.Helper()
	deadline := time.Now().Add(8 * time.Second)
	for time.Now().Before(deadline) {
		if job := s.Status().Job; job != nil && job.State != "running" {
			if job.State != state {
				t.Fatalf("wanted %s, got %+v", state, job)
			}
			return *job
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("job did not finish")
	return Job{}
}

const fixtureAccount = `{"id":"fixture","token":"fixture-token","private_key":"AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA=","peer_public_key":"CQAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA=","masque":{"id":"fixture"}}`

const testWGConfig = `[Interface]
Address = 172.16.0.2/32
PrivateKey = AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA=
Jc = 6
Jmin = 10
Jmax = 50
I1 = <r 2>

[Peer]
PublicKey = CQAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA=
Endpoint = 198.51.100.24:2408
AllowedIPs = 0.0.0.0/0
PersistentKeepalive = 25
`

const testMasqueConfig = `{"private_key":"fixture-key","endpoint_v4":"198.51.100.24","endpoint_v6":"2001:db8::1","endpoint_h2_v4":"198.51.100.24","endpoint_pub_key":"fixture-pub","id":"fixture","access_token":"fixture-token","ipv4":"172.16.0.2","ipv6":"2001:db8::2"}`

func TestWARPSCOUTFixtureProcess(t *testing.T) {
	start := slices.Index(os.Args, "--")
	if start == -1 {
		return
	}
	fixture, kind, args := os.Args[start+1], os.Args[start+2], os.Args[start+3:]
	value := func(key string) string {
		i := slices.Index(args, key)
		if i < 0 || i+1 == len(args) {
			t.Fatalf("missing flag %s", key)
		}
		return args[i+1]
	}
	write := func(path string, contents []byte) {
		if abs, _ := filepath.Abs(path); path == "" || abs != path {
			t.Fatal("expected absolute private path")
		}
		if err := os.WriteFile(path, contents, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	account := value("-a")
	if kind == "register" {
		write(account, []byte(fixtureAccount))
		return
	}
	if _, err := os.ReadFile(account); err != nil {
		t.Fatal(err)
	}
	if kind != "scan" || !slices.Contains(args, "-plain") {
		t.Fatal("invalid invocation")
	}
	report, err := os.ReadFile(fixture)
	if err != nil {
		t.Fatal(err)
	}
	config := testWGConfig
	if strings.HasPrefix(value("-p"), "masque") {
		config = testMasqueConfig
	}
	write(value("-conf"), []byte(config))
	if slices.Contains(args, "-port") {
		switch value("-port") {
		case "1":
			write(value("-o"), report)
			time.Sleep(time.Minute)
		case "2":
			write(value("-o"), report)
			fmt.Fprintln(os.Stderr, "unexpected fixture-token")
			os.Exit(1)
		case "3":
			report = report[:len(report)/2]
		case "4":
			report = nil
		case "5":
			fmt.Fprintln(os.Stderr, "no working endpoints found - try -gen-i1 quic")
			os.Exit(1)
		case "6":
			content := strings.TrimSpace(string(report))
			report = []byte(content[:strings.LastIndexByte(content, '\n')+1])
		case "7":
			const marker = "# 1 torn down"
			content := string(report)
			body := content[strings.Index(content, marker):strings.Index(content, "# Best endpoint")]
			write(value("-o"), []byte("# WARP endpoints: 0 working / 1 probed\n"+body))
			fmt.Fprintln(os.Stderr, "every matching endpoint was torn down mid-stream")
			os.Exit(1)
		case "8":
			fmt.Fprint(os.Stderr, "Phase 1: probing reachable WARP")
			time.Sleep(25 * time.Millisecond)
			fmt.Fprint(os.Stderr, " ports: 15...\r\n  2/15\n  2/15\n  1/15\n  4/14\n  0/15\n  15/15\n")
			fmt.Fprint(os.Stderr, "PrivateKey = fixture-token\n  node: DE FRA (198.51.100.24:2408)\n")
			fmt.Fprintf(os.Stderr, "awg config for 198.51.100.24:2408 written to %s\n", value("-conf"))
			fmt.Fprint(os.Stderr, strings.Repeat("fixture-token", 10000)+"  7/15\n")
			fmt.Fprint(os.Stderr, "Phase 1: probing reachable WARP ports: reachable ports [2408]\n")
			fmt.Fprint(os.Stderr, "Phase 2: verifying tunnels (proto=fixture-token): 15...\n")
			fmt.Fprint(os.Stderr, "Phase 2: verifying tunnels (proto=awg): 15...\n  2/15\nPhase 2: verifying tunnels (proto=awg): done\n")
			fmt.Fprint(os.Stderr, "Speedtest phase: measuring picked endpoints one at a time: 15...\n  2/15\n")
			fmt.Fprintln(os.Stderr, "Speedtest phase: measuring picked endpoints one at a time: fastest 1 Mbps at 198.51.100.24:2408")
			time.Sleep(time.Minute)
		case "9":
			fmt.Fprintln(os.Stderr, "Phase 1: sweeping alternate WARP ports: 41...")
			for i := 1; i < 41; i++ {
				fmt.Fprintf(os.Stderr, "  %d/41\n", i)
			}
		}
	}
	write(value("-o"), report)
}
