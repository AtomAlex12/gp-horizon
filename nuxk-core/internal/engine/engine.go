// Package engine defines the single contract every managed engine implements.
//
// The controller talks to engines ONLY through the Engine interface. Engines
// never talk to each other or to the web. An adapter is a thin shim over an
// Entware init script (S51nfqws2 / S51usque / S52xray) plus its list files.
//
// This contract is a stability boundary: xray can become sing-box, HydraRoute
// can become an own plane, nfqws strategies churn monthly — none of that
// changes this file or the API above it.
package engine

import (
	"context"
	"errors"
)

// Kind is the stable engine identifier.
type Kind string

const (
	KindNfqws2 Kind = "nfqws2" // DPI desync — no reroute, packet manipulation on egress
	KindUsque  Kind = "usque"  // Cloudflare WARP / MASQUE tunnel — interface opkgtunN
	KindXray   Kind = "xray"   // VLESS-Reality proxy — interface tun-xray
)

// Engine is implemented by every adapter.
type Engine interface {
	Kind() Kind

	// Info returns machine-readable current state. Cheap; safe to poll.
	Info(ctx context.Context) (Info, error)

	// Probe runs an ACTIVE connectivity check through this engine's path
	// (real requests). Has network side effects — not cheap. targets are the
	// sites it should open (nfqws2: sites from the DPI list, one Check
	// each); nil = the engine's own canary. Tunnels ignore them for now.
	Probe(ctx context.Context, targets []string) (Probe, error)

	Start(ctx context.Context) error
	Stop(ctx context.Context) error
	Restart(ctx context.Context) error

	// ApplyRouting hands the engine the set of targets it must act on.
	//   nfqws2: Domains/CIDRs to desync, plus Endpoints — the IPs of the OTHER
	//           engines' tunnels, so their handshakes survive ТСПУ
	//           ("WARP через nfqws"). Strategy names a strategy snippet.
	//   usque / xray: Domains/CIDRs routed into this tunnel (the plane installs
	//           the fwmark rule; the engine just needs to know its own target set
	//           for probing and reporting).
	ApplyRouting(ctx context.Context, r Routing) error
}

// RunIntentAction lets an adapter serialize a user action and its persisted
// run intent with other operations that change the active transport.
type RunIntentAction interface {
	RunAction(ctx context.Context, action string, record func() error) error
}

// Info is the common state shape. Adapters fill Detail with engine-specifics.
type Info struct {
	Kind      Kind              `json:"kind"`
	Running   bool              `json:"running"`
	PID       int               `json:"pid,omitempty"`
	UptimeSec int64             `json:"uptime_sec"`
	Version   string            `json:"version,omitempty"`
	Health    Health            `json:"health"`
	Iface     string            `json:"iface,omitempty"`    // opkgtun0 / tun-xray / ""
	Endpoint  string            `json:"endpoint,omitempty"` // upstream the tunnel dials
	Routes    int               `json:"routes"`             // prefixes currently targeted
	Detail    map[string]string `json:"detail,omitempty"`
}

// Health is a coarse rollup. An adapter reports it from the engine's own
// state; the controller then marks a running engine degraded while its last
// active Probe fails (core.probeFailing).
type Health string

const (
	HealthOK       Health = "ok"
	HealthDegraded Health = "degraded"
	HealthDown     Health = "down"
	HealthUnknown  Health = "unknown"
)

// Probe is the result of an active connectivity check.
type Probe struct {
	OK       bool              `json:"ok"`
	EgressIP string            `json:"egress_ip,omitempty"`
	RTTms    float64           `json:"rtt_ms,omitempty"`
	Detail   map[string]string `json:"detail,omitempty"` // warp=on, colo=DME, ...
	Reason   string            `json:"reason,omitempty"` // set when !OK
	TS       int64             `json:"ts"`               // unix seconds
	// Checks: one per target site, in the order asked (nfqws2). OK is then
	// "at least one opens": the engine does its job; the sites it doesn't
	// open are named here, each with where it broke.
	Checks []ProbeCheck `json:"checks,omitempty"`
}

// ProbeCheck is one site of a probe.
type ProbeCheck struct {
	Domain string  `json:"domain"`
	OK     bool    `json:"ok"`
	RTTms  float64 `json:"rtt_ms,omitempty"`
	Reason string  `json:"reason,omitempty"` // one of the Reason* below, when !OK
}

// Where a site's HTTPS request broke (from curl's exit code and timings).
const (
	ReasonDNS            = "dns"             // the name doesn't resolve
	ReasonConnect        = "connect"         // no TCP connection (refused / unreachable)
	ReasonConnectTimeout = "connect_timeout" // TCP never answers: dropped by IP
	ReasonTLSTimeout     = "tls_timeout"     // TCP up, TLS silently dropped: by name (SNI)
	ReasonReset          = "reset"           // connection reset during TLS: by name
	ReasonCert           = "cert"            // someone else's certificate: a stub or MITM
	ReasonSlow           = "slow"            // TLS up, no HTTP answer in time
)

// Routing is the target set for one engine.
type Routing struct {
	Domains   []string `json:"domains"`
	CIDRs     []string `json:"cidrs"`
	Endpoints []string `json:"endpoints,omitempty"` // nfqws2 only — other tunnels' upstreams
	Strategy  string   `json:"strategy,omitempty"`  // nfqws2 only — strategy snippet id
}

// ErrBadConfig: a runtime config (Configurable.SetConfig) that can't work as
// given — a broken link, an unknown option; the error says why in words.
var ErrBadConfig = errors.New("bad config")

// Configurable is implemented by engines whose runtime target (server URI, subscription, ...)
// is set at runtime rather than fixed at build time — xray today (nfqws2/usque aren't, yet).
// Callers type-assert for it rather than it being part of Engine, so adapters that don't need
// runtime config don't have to implement a no-op.
type Configurable interface {
	// SetConfig applies cfg and says what it now points at — no secrets.
	SetConfig(ctx context.Context, cfg map[string]string) (Upstream, error)
}

// Upstream is what a tunnel engine's config points at, with no secrets in
// it (no user id, no subscription URL): the servers of a link or of a
// subscription, which one is in use, and what the subscription reports.
type Upstream struct {
	Source    string           `json:"source"` // link | subscription; "" = none set
	Title     string           `json:"title,omitempty"`
	Servers   []UpstreamServer `json:"servers"`
	Active    int              `json:"active"` // index into Servers
	Usage     *UpstreamUsage   `json:"usage,omitempty"`
	FetchedAt int64            `json:"fetched_at,omitempty"`
	RefreshS  int64            `json:"refresh_s,omitempty"` // re-read every … s
	Skipped   int              `json:"skipped,omitempty"`   // links of the subscription that don't parse
	Notice    string           `json:"notice,omitempty"`    // e.g. the picked server is gone
	Error     string           `json:"error,omitempty"`     // the last refresh failed: why
}

// UpstreamServer is one server, public parts only.
type UpstreamServer struct {
	Key      string `json:"key"` // name@host:port — stable across refreshes
	Name     string `json:"name"`
	Address  string `json:"address"` // host:port
	Security string `json:"security"`
	Network  string `json:"network"`
	Flow     string `json:"flow,omitempty"`
}

// UpstreamUsage is a subscription's traffic and term, as its panel reports
// it (3x-ui: the subscription-userinfo header). Bytes; unix seconds.
type UpstreamUsage struct {
	Upload   int64 `json:"upload"`
	Download int64 `json:"download"`
	Total    int64 `json:"total"`  // 0 = unlimited
	Expire   int64 `json:"expire"` // 0 = never
}
