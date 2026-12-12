package main

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

const (
	linkHome = "vless://0e2b3c4d-1111-4a2b-9c3d-5e6f7a8b9c0d@203.0.113.9:443?type=tcp&security=reality&pbk=KEYONE&sni=a.example&flow=xtls-rprx-vision#home"
	linkNL   = "vless://0e2b3c4d-1111-4a2b-9c3d-5e6f7a8b9c0d@198.51.100.7:8443?type=tcp&security=reality&pbk=KEYONE&sni=a.example#nl"
)

// routerXray is the agent's side: it takes a link on PUT /engines/xray/config.
type routerXray struct {
	mu   sync.Mutex
	got  []string
	fail string // a 400 with this message
}

func (x *routerXray) server(t *testing.T) *httptest.Server {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPut || r.URL.Path != "/api/v1/engines/xray/config" || r.Header.Get("Authorization") != "Bearer agent-secret" {
			w.WriteHeader(404)
			return
		}
		var in map[string]string
		_ = json.NewDecoder(r.Body).Decode(&in)
		x.mu.Lock()
		defer x.mu.Unlock()
		if x.fail != "" {
			w.WriteHeader(400)
			_, _ = io.WriteString(w, `{"error":{"code":"bad_config","message":"`+x.fail+`"}}`)
			return
		}
		x.got = append(x.got, in["vless_uri"])
		_, _ = io.WriteString(w, `{"source":"link","servers":[],"active":0}`)
	}))
	t.Cleanup(srv.Close)
	return srv
}

func (x *routerXray) last() string {
	x.mu.Lock()
	defer x.mu.Unlock()
	if len(x.got) == 0 {
		return ""
	}
	return x.got[len(x.got)-1]
}

func (x *routerXray) count() int {
	x.mu.Lock()
	defer x.mu.Unlock()
	return len(x.got)
}

func (x *routerXray) refuse(message string) {
	x.mu.Lock()
	defer x.mu.Unlock()
	x.fail = message
}

// panel is a 3x-ui subscription whose content the test changes.
type panel struct {
	mu    sync.Mutex
	links []string
}

func (p *panel) server(t *testing.T) *httptest.Server {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p.mu.Lock()
		defer p.mu.Unlock()
		w.Header().Set("Profile-Title", "base64:"+base64.StdEncoding.EncodeToString([]byte("Мой VPN")))
		w.Header().Set("Subscription-Userinfo", "upload=10; download=20; total=1000; expire=1893456000")
		w.Header().Set("Profile-Update-Interval", "12")
		_, _ = io.WriteString(w, base64.StdEncoding.EncodeToString([]byte(strings.Join(p.links, "\n")+"\nvless://broken\n")))
	}))
	t.Cleanup(srv.Close)
	return srv
}

func (p *panel) set(links ...string) {
	p.mu.Lock()
	p.links = links
	p.mu.Unlock()
}

func TestVlessSourcesOnThePi(t *testing.T) {
	var x routerXray
	ag := x.server(t)
	var p panel
	p.set(linkHome, linkNL)
	sub := p.server(t)
	subURL := sub.URL + "/sub/s3cr3t-token"

	srv := newCtl(t, t.TempDir(), ag.URL, "agent-secret", "correct horse")
	b := newClient(t, srv)
	if code, _ := b.do("GET", "/ctl/v1/vless", "", ""); code != 401 {
		t.Fatalf("anonymous -> %d", code)
	}
	b.login()
	secret := func(body string) {
		t.Helper()
		for _, s := range []string{"0e2b3c4d", "s3cr3t-token", "KEYONE"} {
			if strings.Contains(body, s) {
				t.Fatalf("a secret (%s) in the answer: %s", s, body)
			}
		}
	}

	// a link and a subscription
	code, body := b.do("POST", "/ctl/v1/vless/sources", `{"kind":"link","url":"`+linkHome+`","name":"мой сервер"}`, "")
	if code != 200 || !strings.Contains(body, `"key":"home@203.0.113.9:443"`) {
		t.Fatalf("add link -> %d %s", code, body)
	}
	secret(body)
	if code, body := b.do("POST", "/ctl/v1/vless/sources", `{"kind":"link","url":"vmess://x"}`, ""); code != 400 || !strings.Contains(body, "vless://") {
		t.Errorf("bad link -> %d %s", code, body)
	}
	code, body = b.do("POST", "/ctl/v1/vless/sources", `{"kind":"subscription","url":"`+subURL+`"}`, "")
	if code != 200 {
		t.Fatalf("add subscription -> %d %s", code, body)
	}
	secret(body)
	var view VlessView
	_ = json.Unmarshal([]byte(body), &view)
	if len(view.Sources) != 2 {
		t.Fatalf("sources: %s", body)
	}
	s := view.Sources[1]
	if s.Title != "Мой VPN" || len(s.Servers) != 2 || s.Skipped != 1 || s.Usage == nil || s.Usage.Total != 1000 || s.RefreshS != 12*3600 {
		t.Errorf("subscription view: %+v", s)
	}
	if code, _ := b.do("POST", "/ctl/v1/vless/sources", `{"kind":"subscription","url":"`+subURL+`"}`, ""); code != 400 {
		t.Errorf("the same subscription twice -> %d", code)
	}

	// to the router: the one link, never the subscription
	code, body = b.do("POST", "/ctl/v1/vless/use", `{"source":"`+s.ID+`","server":"nl@198.51.100.7:8443"}`, "")
	if code != 200 || x.last() != linkNL || !strings.Contains(body, `"key":"nl@198.51.100.7:8443"`) {
		t.Fatalf("use nl -> %d %s; router got %q", code, body, x.last())
	}
	secret(body)
	if code, _ := b.do("POST", "/ctl/v1/vless/use", `{"source":"`+s.ID+`","server":"nope@1.1.1.1:1"}`, ""); code != 404 {
		t.Errorf("unknown server -> %d", code)
	}

	// the panel rotated nl's keys: the router gets the new link on refresh
	rotated := strings.Replace(linkNL, "KEYONE", "KEYTWO", 1)
	p.set(linkHome, rotated)
	if code, body := b.do("POST", "/ctl/v1/vless/sources/"+s.ID+"/refresh", "", ""); code != 200 || x.last() != rotated {
		t.Fatalf("refresh -> %d %s; router got %q", code, body, x.last())
	}
	// nothing new: nothing sent
	n := len(x.got)
	b.do("POST", "/ctl/v1/vless/sources/"+s.ID+"/refresh", "", "")
	if len(x.got) != n {
		t.Error("an unchanged subscription re-sent the link")
	}
	// nl is gone: the router keeps it, the source says so
	p.set(linkHome)
	_, body = b.do("POST", "/ctl/v1/vless/sources/"+s.ID+"/refresh", "", "")
	if len(x.got) != n || !strings.Contains(body, "больше нет в подписке") {
		t.Errorf("server gone: sent=%d body=%s", len(x.got)-n, body)
	}

	// the router refuses a link: its reason, a 400
	x.mu.Lock()
	x.fail = "для Reality нужен sni"
	x.mu.Unlock()
	if code, body := b.do("POST", "/ctl/v1/vless/use", `{"source":"`+view.Sources[0].ID+`","server":"home@203.0.113.9:443"}`, ""); code != 400 || !strings.Contains(body, "нужен sni") {
		t.Errorf("router refuses -> %d %s", code, body)
	}

	// removing the active source forgets which one it was; the router runs on
	if code, body := b.do("DELETE", "/ctl/v1/vless/sources/"+s.ID, "", ""); code != 200 || strings.Contains(body, `"active"`) {
		t.Errorf("delete -> %d %s", code, body)
	}
	if code, _ := b.do("DELETE", "/ctl/v1/vless/sources/nope", "", ""); code != 404 {
		t.Errorf("delete unknown -> %d", code)
	}
	// a write from another site is refused, like every other write here
	if code, _ := b.do("POST", "/ctl/v1/vless/sources", `{"kind":"link","url":"`+linkNL+`"}`, "https://evil.example"); code != 403 {
		t.Errorf("cross-site write -> %d", code)
	}
}

func TestVlessRefreshRetriesAfterRouterRefusal(t *testing.T) {
	for _, restart := range []bool{false, true} {
		name := "same process"
		if restart {
			name = "after restart with port rotation"
		}
		t.Run(name, func(t *testing.T) {
			var x routerXray
			ag := x.server(t)
			var p panel
			p.set(linkHome, linkNL)
			sub := p.server(t)
			dir := t.TempDir()
			srv := newCtl(t, dir, ag.URL, "agent-secret", "correct horse")
			b, source := addVlessTestSubscription(t, srv, sub.URL)
			useVlessTestServer(t, b, source, "nl@198.51.100.7:8443")
			if x.last() != linkNL {
				t.Fatal("router did not accept initial selection")
			}

			rotated := strings.Replace(linkNL, "KEYONE", "KEYTWO", 1)
			if restart {
				rotated = strings.Replace(linkNL, ":8443", ":9443", 1)
			}
			p.set(linkHome, rotated)
			x.refuse("temporarily unavailable")
			path := "/ctl/v1/vless/sources/" + source + "/refresh"
			code, _ := b.do("POST", path, "", "")
			if code != 400 || x.last() != linkNL || x.count() != 1 {
				t.Fatalf("failed refresh did not retain the old applied server: status=%d", code)
			}
			if restart {
				srv.Close()
				b = newClient(t, newCtl(t, dir, ag.URL, "agent-secret", ""))
				b.login()
			}
			code, body := b.do("GET", "/ctl/v1/vless", "", "")
			view := decodeVlessTestView(t, body)
			server, _ := parseVless(rotated)
			if code != 200 || view.Active == nil || view.Active.Key != "nl@198.51.100.7:8443" ||
				len(view.Sources[0].Servers) != 2 || view.Sources[0].Servers[1].Key != server.Key ||
				!strings.Contains(view.Sources[0].Error, "роутер не принял") {
				t.Fatalf("failed refresh did not retain the downloaded list and the old active server: %s", body)
			}
			for _, secret := range []string{"KEYONE", "KEYTWO", "0e2b3c4d"} {
				if strings.Contains(body, secret) {
					t.Fatal("VLESS view disclosed downloaded or applied credentials")
				}
			}
			x.refuse("")
			code, body = b.do("POST", path, "", "")
			if code != 200 {
				t.Fatalf("retry refresh status=%d", code)
			}
			if x.last() != rotated || x.count() != 2 {
				t.Fatal("retry refresh returned 200 but router still has the old link")
			}
			view = decodeVlessTestView(t, body)
			if view.Active == nil || view.Active.Source != source || view.Active.Key != server.Key || view.Sources[0].Error != "" {
				t.Fatalf("retry view did not reflect the applied server: %s", body)
			}
			b.do("POST", path, "", "")
			if x.count() != 2 {
				t.Fatal("unchanged refresh repeated a confirmed update")
			}
		})
	}
}

func TestVlessRefreshAfterManualSelection(t *testing.T) {
	var x routerXray
	ag := x.server(t)
	var p panel
	p.set(linkHome, linkNL)
	sub := p.server(t)
	b, source := addVlessTestSubscription(t, newCtl(t, t.TempDir(), ag.URL, "agent-secret", "correct horse"), sub.URL)
	useVlessTestServer(t, b, source, "nl@198.51.100.7:8443")
	p.set(linkHome, strings.Replace(linkNL, "KEYONE", "KEYTWO", 1))
	x.refuse("temporarily unavailable")
	path := "/ctl/v1/vless/sources/" + source + "/refresh"
	if code, _ := b.do("POST", path, "", ""); code != 400 {
		t.Fatalf("initial refresh status=%d", code)
	}
	x.refuse("")
	useVlessTestServer(t, b, source, "home@203.0.113.9:443")
	code, body := b.do("POST", path, "", "")
	view := decodeVlessTestView(t, body)
	if code != 200 || x.last() != linkHome || x.count() != 2 || view.Active == nil ||
		view.Active.Key != "home@203.0.113.9:443" || view.Sources[0].Error != "" {
		t.Fatalf("refresh replayed a superseded selection: status=%d %s", code, body)
	}
}

func TestVlessRefreshReadsLegacyStore(t *testing.T) {
	var x routerXray
	ag := NewAgent(x.server(t).URL, "agent-secret")
	var p panel
	rotated := strings.Replace(linkNL, "KEYONE", "KEYTWO", 1)
	p.set(linkHome, rotated)
	sub := p.server(t)
	dir := t.TempDir()
	st := writeLegacyVlessStore(t, dir, sub.URL, linkHome, rotated)
	v := NewVless(st, ag)
	ctx := context.Background()
	if err := v.send(ctx, linkNL); err != nil {
		t.Fatal(err)
	}
	x.refuse("temporarily unavailable")
	if err := v.refresh(ctx, "legacy"); err == nil || x.last() != linkNL || x.count() != 1 {
		t.Fatalf("legacy refresh did not attempt to confirm the cached rotation: err=%v", err)
	}
	st, err := OpenStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	if book := st.Vless(); book.Applied != nil || book.Active.At != 1 {
		t.Fatal("an unsuccessful legacy refresh recorded an applied profile")
	}
	view, err := json.Marshal(st.Vless().view())
	if err != nil || strings.Contains(string(view), "KEYTWO") || strings.Contains(string(view), "0e2b3c4d") {
		t.Fatal("legacy refresh view exposed private credentials")
	}
	x.refuse("")
	v = NewVless(st, ag)
	if err := v.refresh(ctx, "legacy"); err != nil || x.last() != rotated || x.count() != 2 {
		t.Fatalf("legacy refresh did not confirm the rotated key after restart: err=%v", err)
	}
	if err := v.refresh(ctx, "legacy"); err != nil || x.count() != 2 {
		t.Fatalf("confirmed legacy refresh was replayed: err=%v", err)
	}
}

func TestVlessRefreshLegacyPortIdentity(t *testing.T) {
	for _, cached := range []bool{false, true} {
		name := "no previous identity"
		if cached {
			name = "cached previous identity"
		}
		t.Run(name, func(t *testing.T) {
			var x routerXray
			ag := NewAgent(x.server(t).URL, "agent-secret")
			var p panel
			rotated := strings.Replace(linkNL, ":8443", ":9443", 1)
			links := []string{linkHome, rotated}
			if cached {
				links = []string{linkHome, linkNL}
			}
			p.set(linkHome, rotated)
			sub := p.server(t)
			dir := t.TempDir()
			st := writeLegacyVlessStore(t, dir, sub.URL, links...)
			v := NewVless(st, ag)
			ctx := context.Background()
			if !cached {
				if err := v.refresh(ctx, "legacy"); err != nil || x.count() != 0 {
					t.Fatalf("legacy port change guessed credentials: err=%v", err)
				}
				book := st.Vless()
				if book.Active.Key != "nl@198.51.100.7:8443" || !strings.Contains(book.Sources[0].Error, "больше нет в подписке") {
					t.Fatal("legacy refresh did not preserve the old profile or record a diagnostic")
				}
				return
			}
			x.refuse("temporarily unavailable")
			if err := v.refresh(ctx, "legacy"); err == nil || x.count() != 0 {
				t.Fatalf("legacy port refresh did not observe ordinary refusal: err=%v", err)
			}
			st, err := OpenStore(dir)
			if err != nil {
				t.Fatal(err)
			}
			if st.Vless().Applied != nil {
				t.Fatal("a cached legacy port identity was recorded as confirmed")
			}
			x.refuse("")
			v = NewVless(st, ag)
			if err := v.refresh(ctx, "legacy"); err != nil || x.last() != rotated || x.count() != 1 {
				t.Fatalf("known legacy identity did not retry port rotation after restart: err=%v", err)
			}
		})
	}
}

func writeLegacyVlessStore(t *testing.T, dir, subURL string, links ...string) *Store {
	t.Helper()
	st, err := OpenStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.UpdateVless(func(b *VlessBook) error {
		b.Sources = []VlessSource{{ID: "legacy", Kind: "subscription", URL: subURL, Links: links}}
		b.Active = &VlessActive{Source: "legacy", Key: "nl@198.51.100.7:8443", At: 1}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	st, err = OpenStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	return st
}

func TestVlessRefreshPortRotation(t *testing.T) {
	rotated := strings.Replace(linkNL, ":8443", ":9443", 1)
	otherPort := strings.Replace(linkNL, ":8443", ":10443", 1)
	otherHost := strings.Replace(rotated, "198.51.100.7", "198.51.100.8", 1)
	otherUser := strings.Replace(rotated, "0e2b3c4d", "61b22b5c", 1)
	for _, tc := range []struct {
		name     string
		before   []string
		after    []string
		wantPush bool
	}{
		{name: "unique rotation alongside same name", after: []string{rotated, otherHost}, wantPush: true},
		{name: "two matching replacements", after: []string{rotated, otherPort}},
		{name: "preexisting matching sibling", before: []string{otherPort}, after: []string{otherPort}},
		{name: "removed with same name on another host", after: []string{otherHost}},
		{name: "removed with same name and host but another user", after: []string{otherUser}},
		{name: "removed", after: []string{linkHome}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var x routerXray
			ag := x.server(t)
			var p panel
			p.set(append([]string{linkNL, linkHome}, tc.before...)...)
			sub := p.server(t)
			b, source := addVlessTestSubscription(t, newCtl(t, t.TempDir(), ag.URL, "agent-secret", "correct horse"), sub.URL)
			useVlessTestServer(t, b, source, "nl@198.51.100.7:8443")
			p.set(tc.after...)
			path := "/ctl/v1/vless/sources/" + source + "/refresh"
			for range 2 {
				code, body := b.do("POST", path, "", "")
				if code != 200 {
					t.Fatalf("refresh status=%d: %s", code, body)
				}
				view := decodeVlessTestView(t, body)
				if tc.wantPush {
					if view.Active == nil || view.Active.Key != "nl@198.51.100.7:9443" || x.count() != 2 || x.last() != rotated {
						t.Fatalf("unique port rotation did not update the router and active key: %s", body)
					}
				} else if view.Active == nil || view.Active.Key != "nl@198.51.100.7:8443" || x.count() != 1 || x.last() != linkNL || !strings.Contains(view.Sources[0].Error, "больше нет в подписке") {
					t.Fatalf("missing or ambiguous profile did not preserve the applied server: %s", body)
				}
			}
		})
	}
}

func addVlessTestSubscription(t *testing.T, srv *httptest.Server, subURL string) (*client, string) {
	t.Helper()
	b := newClient(t, srv)
	b.login()
	code, body := b.do("POST", "/ctl/v1/vless/sources", `{"kind":"subscription","url":"`+subURL+`/sub/audit"}`, "")
	if code != 200 {
		t.Fatalf("add subscription status=%d: %s", code, body)
	}
	return b, decodeVlessTestView(t, body).Sources[0].ID
}

func useVlessTestServer(t *testing.T, b *client, source, key string) {
	t.Helper()
	code, body := b.do("POST", "/ctl/v1/vless/use", `{"source":"`+source+`","server":"`+key+`"}`, "")
	if code != 200 {
		t.Fatalf("select server status=%d: %s", code, body)
	}
}

func decodeVlessTestView(t *testing.T, body string) VlessView {
	t.Helper()
	var view VlessView
	if err := json.Unmarshal([]byte(body), &view); err != nil || len(view.Sources) != 1 {
		t.Fatalf("subscription response invalid: %v %s", err, body)
	}
	return view
}
