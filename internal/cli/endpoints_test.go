package cli

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/coder/websocket"
)

func endpointFixture(t *testing.T) (endpointStore, ed25519.PrivateKey) {
	t.Helper()
	key, private, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	old := endpointOrigins[0]
	t.Cleanup(func() { endpointOrigins[0] = old })
	endpointOrigins[0].publicKey = base64.RawURLEncoding.EncodeToString(key)
	return endpointStore{testStore(t), endpointOrigins[0]}, private
}

func signedEndpoints(key ed25519.PrivateKey, rev int64, from int64, hosts []string) endpointManifest {
	m := endpointManifest{1, "production", rev, from, from + 3600, hosts, ""}
	m.Signature = base64.RawURLEncoding.EncodeToString(ed25519.Sign(key, m.payload()))
	return m
}

// Exercise the real HTTP and WebSocket transports against one HTTPS fixture.
// Preserve the outgoing Host header while overriding only the dial target.
func endpointServer(t *testing.T, h http.HandlerFunc) {
	t.Helper()
	server := httptest.NewTLSServer(h)
	tr := server.Client().Transport.(*http.Transport).Clone()
	tr.TLSClientConfig.ServerName = "example.com"
	tr.DialContext = func(ctx context.Context, network, _ string) (net.Conn, error) {
		return new(net.Dialer).DialContext(ctx, network, server.Listener.Addr().String())
	}
	old := http.DefaultTransport
	http.DefaultTransport = tr
	t.Cleanup(func() {
		http.DefaultTransport = old
		tr.CloseIdleConnections()
		server.Close()
	})
}

func replyEndpointProbe(w http.ResponseWriter, r *http.Request, message string) {
	if r.Header.Get("Upgrade") == "websocket" {
		c, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer c.CloseNow()
		_ = c.Write(r.Context(), websocket.MessageText, []byte(message))
		return
	}
	w.Header().Set("X-Mobterm-Environment", "production")
	w.WriteHeader(http.StatusNoContent)
}

func TestEndpointManifestTrustAndExpiry(t *testing.T) {
	s, key := endpointFixture(t)
	e := s.endpointOrigin
	now := time.Now().Unix()
	hosts := s.bootstrap()
	m := signedEndpoints(key, 5, now, hosts)
	if !m.authentic(e) || m.authentic(endpointOrigins[1]) || !m.fresh(now-300) || m.fresh(now-301) || m.fresh(m.Expires) {
		t.Fatal("invalid environment or clock boundary")
	}
	tampered := m
	tampered.Revision++
	if tampered.authentic(e) {
		t.Fatal("revision absent from signature")
	}
	for _, host := range []string{"api-us.mobterm.app:443", "api-us.mobterm.app/", "api-us.mobterm.app.attacker.test", "api-us.mobterm.app@other.test",
		"api-.mobterm.app", "api-sandbox-us-1.mobterm.app", "api-sandbox.mobterm.app", hosts[0], "api-us--1.mobterm.app", "api-" + strings.Repeat("x", 60) + ".mobterm.app"} {
		if signedEndpoints(key, 5, now, []string{hosts[0], host}).authentic(e) {
			t.Error("forbidden host accepted", host)
		}
	}
	if !endpointOrigins[1].proxy("api-sandbox-jp-1.mobterm.app") || endpointOrigins[1].proxy(hosts[2]) {
		t.Fatal("sandbox namespace")
	}
	if signedEndpoints(key, 5, now, []string{hosts[1], hosts[0]}).authentic(e) || signedEndpoints(key, 0, now, hosts).authentic(e) {
		t.Fatal("origin ordering or revision validation")
	}
	cache := endpointCache{Version: 1, Manifest: signedEndpoints(key, 5, now-4000, hosts), Active: hosts[1], Manual: true}
	if err := ensureDir(s.Dir, true); err != nil {
		t.Fatal(err)
	}
	if err := s.writeJSON(s.file(), cache); err != nil {
		t.Fatal(err)
	}
	current := s.read()
	if current.Active != e.primary || current.Manual || current.Manifest.Revision != 5 {
		t.Fatal("expired cache lost revision or routed to proxy")
	}
	for _, candidate := range []endpointManifest{
		signedEndpoints(key, 4, now, hosts), signedEndpoints(key, 5, now, hosts),
		signedEndpoints(key, 6, now-3601, hosts), signedEndpoints(key, 6, now+320, hosts), tampered,
	} {
		client := s.client()
		client.client.Transport = releaseTransport(func(*http.Request) (*http.Response, error) {
			body, _ := json.Marshal(candidate)
			return &http.Response{StatusCode: 200, Body: io.NopCloser(bytes.NewReader(body))}, nil
		})
		if doc := client.fetch(t.Context(), s.primary, current); doc.manifest.Revision != 0 {
			t.Fatal("accepted stale, conflicting or modified manifest")
		}
	}
	cache.Manifest = m
	cache.Active = "attacker.test"
	if err := s.writeJSON(s.file(), cache); err != nil {
		t.Fatal(err)
	}
	if got := s.read(); got.Active != e.primary || got.Manual {
		t.Fatal("local preference escaped signed list")
	}
}

func TestEndpointSelectionNeedsIndependentEvidence(t *testing.T) {
	e := endpointOrigins[0]
	hosts := e.bootstrap()
	now := time.Now().Unix()
	start := func(active string) endpointCache {
		return endpointCache{Manifest: endpointManifest{Hosts: hosts, Issued: now, Expires: now + 600}, Active: active, Health: make(map[string]endpointHealth)}
	}
	assess := func(c *endpointCache, direct, a, b int64) string {
		samples := map[string]endpointSample{hosts[0]: {direct, true}, hosts[1]: {a, true}, hosts[2]: {b, true}}
		c.measure(now, samples)
		return c.preferred(e, now, samples, false)
	}
	for _, ms := range []int64{0, 2900} {
		c := start(e.primary)
		if assess(&c, ms, 85, 120) != hosts[1] || assess(&c, 85, 85, 120) != e.primary {
			t.Error("single outlier counted twice", ms)
		}
	}
	for _, pair := range [][2]int64{{170, 70}, {750, 600}} {
		c := start(hosts[2])
		if assess(&c, pair[0], pair[1], pair[1]) != e.primary {
			t.Error("did not prefer direct route on close result", pair)
		}
	}
	c := start(hosts[2])
	if assess(&c, 650, 120, 150) != hosts[2] {
		t.Error("switched between equivalent proxies")
	}
	c = start(e.primary)
	c.Switched = now - 100
	if assess(&c, 900, 100, 200) != e.primary {
		t.Error("cooldown ignored")
	}
	c.Manual = true
	if assess(&c, 0, 100, 200) != e.primary {
		t.Error("overrode manual preference")
	}
	c.Manual = false
	if assess(&c, 0, 100, 200) != hosts[1] || c.Health[e.primary].Failures != 2 {
		t.Error("repeated failure did not bypass cooldown")
	}
	c = start(e.primary)
	c.Health[hosts[1]] = endpointHealth{Observed: now, Loss: 500, Latency: 50}
	if assess(&c, 450, 50, 600) != e.primary {
		t.Error("frequent packet loss outweighed by latency")
	}
	s := endpointStore{testStore(t), e}
	s.observe(e.primary, 0, true)
	s.observe(e.primary, 0, false)
	c = s.read()
	if c.Health[e.primary].Pending != 2 || c.Health[e.primary].Loss != 0 {
		t.Error("unverified failures harmed endpoint")
	}
	if assess(&c, 0, 0, 0) != e.primary || c.Health[e.primary].Loss != 0 || c.Health[e.primary].Pending != 0 || !c.Offline {
		t.Error("shared outage harmed cached route")
	}
}

func TestEndpointWithdrawalUsesHealthySurvivorImmediately(t *testing.T) {
	e := endpointOrigins[0]
	now := time.Now().Unix()
	hosts := e.bootstrap()
	c := endpointCache{
		Manifest: endpointManifest{Issued: now, Expires: now + 3600, Hosts: hosts[:2]},
		Active:   hosts[2], Manual: true,
		Health: map[string]endpointHealth{
			hosts[0]: {Failures: 2, Observed: now},
			hosts[1]: {Latency: 220, Observed: now, SocketOK: now},
			hosts[2]: {Latency: 50, Observed: now, SocketOK: now},
		},
	}
	c.reconcile(e, now)
	if c.Manual || c.Active != hosts[1] || len(c.Health) != 2 {
		t.Fatal("withdrawal bounced through an already failing primary")
	}
	c.Manifest.Hosts = hosts
	c.reconcile(e, now)
	if c.Manual || c.Active != hosts[1] {
		t.Fatal("restoring a host resurrected a manual choice")
	}
}

func TestEndpointStandaloneBootstrapAndWithdrawal(t *testing.T) {
	s, key := endpointFixture(t)
	t.Setenv("MOBTERM_CONFIG_DIR", s.Dir)
	now := time.Now().Unix()
	hosts := s.bootstrap()
	first := signedEndpoints(key, 1, now, hosts)
	second := signedEndpoints(key, 2, now, []string{hosts[0], hosts[2]})
	var revision, posts, conditional, directProbes atomic.Int32
	revision.Store(1)
	endpointServer(t, func(w http.ResponseWriter, r *http.Request) {
		if (strings.HasPrefix(r.URL.Path, endpointPath) || r.URL.Path == endpointSocketPath) && r.Header.Get("Authorization") != "" {
			t.Error("credential on anonymous discovery")
		}
		switch r.URL.Path {
		case endpointPath:
			if r.Host == s.primary && revision.Load() == 1 {
				<-r.Context().Done()
				return
			}
			w.Header().Set("ETag", `W/"revision-1"`)
			if revision.Load() == 2 {
				w.Header().Set("ETag", `"revision-2"`)
				printJSON(w, second)
				return
			}
			if r.Header.Get("If-None-Match") == `W/"revision-1"` {
				w.Header().Set("ETag", `"revision-1"`)
				conditional.Add(1)
				w.WriteHeader(http.StatusNotModified)
				return
			}
			printJSON(w, first)
		case endpointPath + "/probe", "/runtime/v1/connect/probe":
			if (r.Header.Get("Upgrade") == "websocket") != (r.URL.Path == "/runtime/v1/connect/probe") {
				t.Error("incorrect WebSocket path")
			}
			if r.Host == s.primary && revision.Load() == 1 {
				if r.URL.Path == endpointPath+"/probe" {
					directProbes.Add(1)
				}
				<-r.Context().Done()
				return
			}
			if r.Host == hosts[2] {
				replyEndpointProbe(w, r, "mobterm-sandbox")
			} else {
				replyEndpointProbe(w, r, "mobterm-production")
			}
		case "/fixture":
			posts.Add(1)
			if r.Method != "POST" || r.Host != hosts[1] || r.URL.RawQuery != "v=1" || r.Header.Get("Authorization") == "" {
				t.Error("transport did not preserve business request")
			}
			printJSON(w, map[string]bool{"ok": true})
		}
	})
	p := testPair("installation_fixture_00000000", "https://"+s.primary)
	response, err := s.Store.api().request(t.Context(), p, "POST", "/fixture?v=1", map[string]int{"a": 1})
	if err != nil || response["ok"] != true || posts.Load() != 1 || directProbes.Load() != 2 {
		t.Fatal("standalone proxy bootstrap or direct confirmation", err, posts.Load(), directProbes.Load())
	}
	if c := s.read(); c.Active != hosts[1] || c.Manual || c.Health[hosts[2]].Failures == 0 || c.Health[hosts[2]].SocketOK != 0 {
		t.Fatal("HTTP-only or wrong-environment WSS route chosen")
	}
	if info, err := os.Stat(filepath.Join(s.Dir, s.file())); err != nil || info.Mode().Perm() != 0600 {
		t.Fatal("private endpoint cache", err)
	}
	command := func(args ...string) endpointReport {
		t.Helper()
		var out, diagnostic bytes.Buffer
		code := run(append([]string{"endpoints"}, args...), nil, &out, &diagnostic)
		var result endpointReport
		if code != 0 || json.Unmarshal(out.Bytes(), &result) != nil || out.String() == "" || strings.Contains(out.String(), "\x1b") {
			t.Fatalf("endpoints command %q failed %d %s", args, code, diagnostic.String())
		}
		return result
	}
	r := command("use", hosts[1], "--json")
	if r.Mode != "manual" || r.Current != hosts[1] || len(command("list").Endpoints) != 3 {
		t.Fatal("manual selection was not retained")
	}
	if _, err := s.selectMode(t.Context(), "api-unknown.mobterm.app"); err == nil {
		t.Fatal("unlisted route accepted")
	}
	if (endpointStore{s.Store, endpointOrigins[1]}).read().Active != endpointOrigins[1].primary {
		t.Error("sandbox inherited production route")
	}
	c := s.read()
	doc := s.client().fetch(t.Context(), hosts[1], c)
	if conditional.Load() != 1 || doc.manifest.Revision != 1 || doc.etag != `"revision-1"` || sameEndpointTag(`"old"`, `W/"new"`) {
		t.Fatal("ETag refresh")
	}
	revision.Store(2)
	r = command("probe", "--json")
	if r.Mode != "auto" || r.Current != s.primary || r.Revision != 2 || len(r.Endpoints) != 2 || !slices.Equal(s.read().Manifest.Hosts, second.Hosts) {
		t.Fatal("manual endpoint survived signed withdrawal")
	}
	if r := command("use", hosts[0], "--environment", "production"); r.Mode != "manual" || command("auto").Mode != "auto" {
		t.Fatal("manual primary or automatic mode not persisted")
	}
}

func TestEndpointRuntimeSocketFollowsManualChangeAndWithdrawal(t *testing.T) {
	s, key := endpointFixture(t)
	hosts := s.bootstrap()
	manifest := signedEndpoints(key, 8, time.Now().Unix(), hosts)
	_, err := s.update(t.Context(), func(c *endpointCache) bool {
		c.Manifest, c.Active, c.Manual = manifest, hosts[1], true
		return true
	})
	if err != nil {
		t.Fatal(err)
	}
	withdrawal := signedEndpoints(key, 9, time.Now().Unix(), hosts[:1])
	connected := make(chan string, 3)
	endpointServer(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case endpointPath:
			if r.Host != hosts[2] || r.Header.Get("Authorization") != "" {
				t.Error("manifest request did not use the current route anonymously")
			}
			printJSON(w, withdrawal)
			return
		case endpointPath + "/probe", endpointSocketPath:
			if r.Host != hosts[0] {
				t.Error("probed a withdrawn host")
			}
			replyEndpointProbe(w, r, "mobterm-production")
			return
		}
		echoRelayProtocols(t, w, r)
		ws, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer ws.CloseNow()
		connected <- r.Host
		_, _, _ = ws.Read(r.Context())
	})
	ctx, cancel := context.WithTimeout(t.Context(), 12*time.Second)
	defer cancel()
	r := runtimeRecord{APIURL: "https://" + s.primary, ID: randomID(), Connector: randomID()}
	done := make(chan struct{})
	var health runtimeRelayHealth
	go func() {
		defer close(done)
		runRuntimePresence(ctx, s.Store, digest(r.APIURL), r, &health)
	}()
	for i, want := range []string{hosts[1], hosts[2], hosts[0]} {
		select {
		case <-ctx.Done():
			t.Fatal("live runtime did not migrate", i)
		case host := <-connected:
			if host != want {
				t.Fatal("wrong WSS route", host)
			}
		}
		switch i {
		case 0:
			if _, err := s.selectMode(ctx, hosts[2]); err != nil {
				t.Fatal(err)
			}
		case 1:
			cache, err := s.client().refresh(ctx, true, false)
			if err != nil || cache.Manual || cache.Active != hosts[0] || cache.Manifest.Revision != 9 {
				t.Fatal("live withdrawal did not supersede a pin", err)
			}
		}
	}
	cancel()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("runtime did not stop")
	}
}

func TestEndpointTransportDoesNotReplayOrRedirectCustomOrigins(t *testing.T) {
	s, key := endpointFixture(t)
	hosts := s.bootstrap()
	m := signedEndpoints(key, 8, time.Now().Unix(), hosts)
	_, err := s.update(t.Context(), func(c *endpointCache) bool {
		c.Manifest, c.Active = m, hosts[1]
		return true
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, origin := range []string{"https://" + s.primary, "https://custom.invalid", "https://" + s.primary + ":8443"} {
		var count int
		want := strings.TrimPrefix(origin, "https://")
		if want == s.primary {
			want = hosts[1]
		}
		tr := endpointTransport{store: s.Store, base: releaseTransport(func(req *http.Request) (*http.Response, error) {
			count++
			if req.Host != want || req.URL.Host != want {
				t.Fatal("wrong Host or SNI target", req.Host)
			}
			return nil, io.ErrUnexpectedEOF
		})}
		request, _ := http.NewRequestWithContext(t.Context(), http.MethodPost, origin+"/command", strings.NewReader("body"))
		if _, err := tr.RoundTrip(request); err == nil || request.URL.String() != origin+"/command" || count != 1 {
			t.Error("request replay or origin mutation")
		}
	}
}

func TestEndpointRuntimeActivatesAfterPairing(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, key := endpointFixture(t)
		id, err := s.installation()
		if err != nil {
			t.Fatal(err)
		}
		r := runtimeRecord{APIURL: "https://" + s.primary, Installation: id}
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		var calls atomic.Int32
		previous := http.DefaultTransport
		defer func() { http.DefaultTransport = previous }()
		http.DefaultTransport = releaseTransport(func(req *http.Request) (*http.Response, error) {
			if req.URL.Path != endpointPath || req.Header.Get("Authorization") != "" {
				t.Error("unexpected probe traffic")
			}
			calls.Add(1)
			return &http.Response{StatusCode: 304, Header: http.Header{"Etag": {`W/"latest"`}}, Body: http.NoBody}, nil
		})
		done := make(chan struct{})
		go func() { defer close(done); runRuntimeEndpoints(ctx, s.Store, r) }()
		time.Sleep(25 * time.Second)
		if calls.Load() != 0 {
			t.Fatal("unpaired daemon attempted discovery")
		}
		now := time.Now().Unix()
		m := signedEndpoints(key, 1, now, s.bootstrap())
		_, err = s.update(ctx, func(c *endpointCache) bool {
			c.Manifest, c.ETag, c.Probed = m, `"latest"`, now
			c.Active, c.Manual = m.Hosts[1], true
			return true
		})
		if err != nil {
			t.Fatal(err)
		}
		if err = s.savePair(ctx, testPair(id, r.APIURL)); err != nil {
			t.Fatal(err)
		}
		time.Sleep(12 * time.Second)
		if calls.Load() != 1 || s.read().Fetched == 0 {
			t.Error("first pairing did not start discovery", calls.Load())
		}
		time.Sleep(130 * time.Second)
		if calls.Load() != 2 {
			t.Error("conditional check interval", calls.Load())
		}
		cancel()
		<-done
	})
}

func TestEndpointConcurrentUpdatePreservesNewerPreferenceAndRevision(t *testing.T) {
	s, key := endpointFixture(t)
	hosts := s.bootstrap()
	now := time.Now().Unix()
	one := signedEndpoints(key, 1, now, hosts)
	two := signedEndpoints(key, 2, now, hosts[:2])
	_, err := s.update(t.Context(), func(c *endpointCache) bool {
		c.Manifest, c.Probed, c.Fetched = one, now, now-121
		c.Active, c.Manual = hosts[2], true
		return true
	})
	if err != nil {
		t.Fatal(err)
	}
	started := make(chan struct{}, 1)
	release := make(chan struct{})
	a := s.client()
	a.client.Transport = releaseTransport(func(r *http.Request) (*http.Response, error) {
		if r.URL.Host != hosts[2] || r.Header.Get("Authorization") != "" {
			t.Error("refresh did not start on the current endpoint")
		}
		started <- struct{}{}
		<-release
		data, _ := json.Marshal(one)
		return &http.Response{StatusCode: 200, Body: io.NopCloser(bytes.NewReader(data))}, nil
	})
	done := make(chan error, 1)
	go func() {
		_, err := a.refresh(t.Context(), false, false)
		done <- err
	}()
	<-started
	_, err = s.update(t.Context(), func(c *endpointCache) bool {
		c.Manifest = two
		c.Active, c.Manual = hosts[1], true
		return true
	})
	close(release)
	if err != nil || <-done != nil {
		t.Fatal("concurrent publication")
	}
	current := s.read()
	if current.Manifest.Revision != 2 || !current.Manual || current.Active != hosts[1] || slices.Contains(current.Manifest.Hosts, hosts[2]) {
		t.Fatal("old network result restored removed route")
	}
}

func TestEndpointManifestRefusesRedirectAndSelectionOutput(t *testing.T) {
	s, _ := endpointFixture(t)
	calls := 0
	a := s.client()
	a.client.Transport = releaseTransport(func(r *http.Request) (*http.Response, error) {
		calls++
		return &http.Response{StatusCode: 302, Header: http.Header{"Location": {"https://other.invalid/"}}, Body: http.NoBody}, nil
	})
	if m := a.fetch(t.Context(), s.primary, s.read()); m.manifest.Revision != 0 || calls != 1 {
		t.Fatal("redirect followed")
	}
	if _, err := endpointsCommand(t.Context(), s.Store, []string{"use", "api-sandbox-us-1.mobterm.app"}); err == nil {
		t.Fatal("sandbox host accepted for production")
	}
	c := s.read()
	now := time.Now().Unix()
	c.Health[c.Active] = endpointHealth{Latency: 50, Observed: now}
	var out bytes.Buffer
	report := c.report(s.endpointOrigin, now)
	report.display(humanResult{&out, terminalCaps{Width: 80}})
	if text := out.String(); !strings.Contains(text, "* "+s.primary) || !strings.Contains(text, "good  50 ms") || strings.Contains(text, "\x1b") {
		t.Fatal("plain output lost selection, latency or status")
	}
	out.Reset()
	report.display(humanResult{&out, terminalCaps{Width: 32, ColorDepth: 8}})
	if !strings.Contains(out.String(), "\x1b[32m") {
		t.Fatal("missing terminal health color")
	}
}

func TestEndpointBusinessLossOutweighsSuccessfulTinyProbes(t *testing.T) {
	s, key := endpointFixture(t)
	hosts := s.bootstrap()[:2]
	now := time.Now().Unix()
	m := signedEndpoints(key, 1, now, hosts)
	var alternativeChecks atomic.Int32
	endpointServer(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Host == hosts[1] && r.URL.Path == endpointPath+"/probe" {
			alternativeChecks.Add(1)
		}
		replyEndpointProbe(w, r, "mobterm-production")
	})
	for failures := 1; failures <= 2; failures++ {
		alternativeChecks.Store(0)
		_, err := s.update(t.Context(), func(c *endpointCache) bool {
			c.Manifest, c.Active, c.Fetched, c.Probed, c.Attempt = m, s.primary, now, now-45, 0
			c.Health = map[string]endpointHealth{
				hosts[0]: {Latency: 32, Observed: now - 45, SocketOK: now - 45},
				hosts[1]: {Latency: 32, Observed: now - 45, SocketOK: now - 45},
			}
			return true
		})
		if err != nil {
			t.Fatal(err)
		}
		for range failures {
			s.observe(s.primary, 0, false)
		}
		current, err := s.client().refresh(t.Context(), false, false)
		if err != nil {
			t.Fatal(err)
		}
		if failures == 1 && current.Active != s.primary {
			t.Fatal("one lost business response forced a switch")
		}
		if failures == 2 && (current.Active != hosts[1] || alternativeChecks.Load() != 2 || current.Health[s.primary].Loss != 246) {
			t.Fatal("repeated business failures hidden by small probes, or counted twice", current.Active, alternativeChecks.Load(), current.Health[s.primary].Loss)
		}
	}
}
