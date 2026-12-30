package cli

import (
	"context"
	"io"
	"maps"
	"net"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/coder/websocket"
)

const endpointPath = "/v1/endpoints"
const endpointSocketPath = "/runtime/v1/connect/probe"

type endpointClient struct {
	endpointStore
	client *http.Client
}

// Anonymous discovery has no access to bearer headers, cookies, redirects
// or the routing transport. Start probes on equal footing with a fresh pool.
func (s endpointStore) client() endpointClient {
	tr := http.DefaultTransport
	if base, ok := tr.(*http.Transport); ok {
		tr = base.Clone()
	}
	return endpointClient{s, &http.Client{Transport: tr, CheckRedirect: func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}}}
}

type endpointDocument struct {
	manifest endpointManifest
	etag     string
}

// Cloudflare may weaken a compressed 200's validator and send its strong
// form on 304. If-None-Match compares the opaque values in either form.
func sameEndpointTag(request, response string) bool {
	tag := strings.TrimPrefix(request, "W/")
	return len(tag) >= 2 && tag[0] == '"' && tag[len(tag)-1] == '"' && tag == strings.TrimPrefix(response, "W/")
}

func (a endpointClient) fetch(ctx context.Context, host string, c endpointCache) endpointDocument {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://"+host+endpointPath, nil)
	if err != nil {
		return endpointDocument{}
	}
	if c.Manifest.fresh(time.Now().Unix()) && len(c.ETag) <= 256 && c.ETag != "" {
		req.Header.Set("If-None-Match", c.ETag)
	}
	resp, err := a.client.Do(req)
	if err != nil {
		return endpointDocument{}
	}
	defer resp.Body.Close()
	etag := resp.Header.Get("ETag")
	if resp.StatusCode == http.StatusNotModified && sameEndpointTag(req.Header.Get("If-None-Match"), etag) && c.Manifest.fresh(time.Now().Unix()) {
		return endpointDocument{c.Manifest, etag}
	}
	if resp.StatusCode != http.StatusOK || len(etag) > 256 {
		return endpointDocument{}
	}
	var m endpointManifest
	data, err := io.ReadAll(io.LimitReader(resp.Body, 8193))
	if err != nil || len(data) > 8192 || decodeQuickResultObject(data, &m) != nil || !m.authentic(a.endpointOrigin) ||
		!m.fresh(time.Now().Unix()) || m.Revision < c.Manifest.Revision ||
		(m.Revision == c.Manifest.Revision && m.Signature != c.Manifest.Signature) {
		return endpointDocument{}
	}
	return endpointDocument{m, etag}
}

// Give the current route a head start. If it stalls, race the other listed
// hosts. Bootstrap proxies receive anonymous discovery only, and are never
// consulted while a current signed list excludes them.
func (a endpointClient) discover(ctx context.Context, c endpointCache) endpointDocument {
	hosts := c.Manifest.Hosts
	if !c.Manifest.fresh(time.Now().Unix()) {
		hosts = a.bootstrap()
	}
	run, cancel := context.WithTimeout(ctx, 4*time.Second)
	defer cancel()
	results := make(chan endpointDocument, len(hosts))
	start := func(host string) { go func() { results <- a.fetch(run, host, c) }() }
	start(c.Active)
	hedge := time.NewTimer(450 * time.Millisecond)
	defer hedge.Stop()
	pending := 1
	for pending > 0 {
		select {
		case <-run.Done():
			return endpointDocument{}
		case result := <-results:
			if result.manifest.Revision > 0 {
				return result
			}
			pending--
		case <-hedge.C:
		}
		for _, host := range hosts {
			if host != c.Active {
				start(host)
				pending++
			}
		}
		hosts = nil
	}
	return endpointDocument{}
}

func (a endpointClient) probe(ctx context.Context, host string, socket bool) endpointSample {
	run, cancel := context.WithTimeout(ctx, 4*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(run, http.MethodGet, "https://"+host+endpointPath+"/probe", nil)
	if err != nil {
		return endpointSample{}
	}
	// Time the HTTPS request independently. Both handshakes share a single
	// deadline, so a slow HTTPS route cannot consume the entire WSS budget.
	var upgraded chan bool
	if socket {
		upgraded = make(chan bool, 1)
		go func() { upgraded <- a.probeSocket(run, host) }()
	}
	started := time.Now()
	resp, err := a.client.Do(req)
	ms := max(int64(1), time.Since(started).Milliseconds())
	if err == nil {
		resp.Body.Close()
	}
	if err != nil || resp.StatusCode != http.StatusNoContent || resp.Header.Get("X-Mobterm-Environment") != a.name {
		ms = 0
		cancel()
	}
	if socket && !<-upgraded {
		ms = 0
	}
	return endpointSample{ms, socket}
}

func (a endpointClient) probeSocket(ctx context.Context, host string) bool {
	c, _, err := websocket.Dial(ctx, "wss://"+host+endpointSocketPath, &websocket.DialOptions{HTTPClient: a.client})
	if err != nil {
		return false
	}
	defer c.CloseNow()
	c.SetReadLimit(64)
	kind, packet, err := c.Read(ctx)
	return err == nil && kind == websocket.MessageText && string(packet) == "mobterm-"+a.name
}

func (a endpointClient) probes(ctx context.Context, c endpointCache, hosts []string, full bool) map[string]endpointSample {
	// Bound the tail once a viable route exists. Keep an absolute deadline
	// per host so uniformly slow local networks still get a fair measurement.
	run, cancel := context.WithCancel(ctx)
	defer cancel()
	type result struct {
		host   string
		sample endpointSample
	}
	responses := make(chan result, len(hosts))
	now := time.Now().Unix()
	for _, host := range hosts {
		go func() {
			health := c.Health[host]
			responses <- result{host, a.probe(run, host, full || health.SocketOK < now-3600 || health.Failures > 0 || health.Pending > 0)}
		}()
	}
	out := make(map[string]endpointSample, len(hosts))
	var cutoff *time.Timer
	for range hosts {
		value := <-responses
		if value.sample.ms > 0 && cutoff == nil {
			cutoff = time.AfterFunc(1500*time.Millisecond, cancel)
			defer cutoff.Stop()
		}
		out[value.host] = value.sample
	}
	return out
}

func (c endpointCache) needsProbe(now int64) bool {
	return now-c.Probed >= 1200 || c.Probed > now+300 ||
		(c.Offline || c.Health[c.Active].Failures > 0 || c.Health[c.Active].Pending > 0) && now-c.Probed >= 30
}

func (c endpointCache) needsRefresh(now int64) bool {
	return now-c.Attempt >= 20 && (now-c.Fetched >= 120 || !c.Manifest.fresh(now) || c.needsProbe(now)) ||
		c.Attempt > now+300
}

// Reserve a short attempt window across CLI processes before network I/O.
// No file lock is held during discovery, probing or confirmation.
func (a endpointClient) refresh(ctx context.Context, force, pathChanged bool) (endpointCache, error) {
	defer a.client.CloseIdleConnections()
	now := time.Now().Unix()
	var run bool
	c, err := a.update(ctx, func(c *endpointCache) bool {
		run = force || pathChanged || c.needsRefresh(now)
		if run {
			c.Attempt = now
		}
		return run
	})
	if err != nil || !run {
		return c, err
	}
	if force || pathChanged || now-c.Fetched >= 120 || !c.Manifest.fresh(now) {
		doc := a.discover(ctx, c)
		if ctx.Err() != nil {
			return c, ctx.Err()
		}
		if m := doc.manifest; m.Revision > 0 {
			// Apply withdrawal before waiting for even one network probe.
			c, err = a.update(ctx, func(latest *endpointCache) bool {
				if !m.fresh(time.Now().Unix()) || m.Revision < latest.Manifest.Revision ||
					(m.Revision == latest.Manifest.Revision && m.Signature != latest.Manifest.Signature) {
					return false
				}
				if !slices.Equal(m.Hosts, latest.Manifest.Hosts) {
					latest.Probed = 0
				}
				latest.Manifest, latest.ETag, latest.Fetched = m, doc.etag, time.Now().Unix()
				return true
			})
			if err != nil {
				return c, err
			}
		}
	}
	if !force && !pathChanged && !c.needsProbe(now) {
		return c, nil
	}
	a.client.CloseIdleConnections()
	hosts := c.hosts(a.endpointOrigin, now)
	samples := a.probes(ctx, c, hosts, force || pathChanged)
	if ctx.Err() != nil {
		return c, ctx.Err()
	}
	preview := c
	preview.Health = maps.Clone(c.Health)
	if pathChanged {
		clear(preview.Health)
	}
	businessLoss := preview.repeatedBusinessFailures(now)
	preview.measure(now, samples)
	candidate := preview.preferred(a.endpointOrigin, now, samples, businessLoss)
	var confirmation map[string]endpointSample
	if candidate != c.Active && (preview.Health[c.Active].Failures < 2 || !samples[candidate].socket) {
		// Only contenders need a second sample. Reuse the candidate's
		// successful upgrade from this round when available.
		if !sleepRuntime(ctx, 250*time.Millisecond) {
			return c, ctx.Err()
		}
		confirmation = a.probes(ctx, preview, []string{c.Active, candidate}, !samples[candidate].socket)
		if ctx.Err() != nil {
			return c, ctx.Err()
		}
	}
	return a.update(ctx, func(latest *endpointCache) bool {
		if latest.Manifest.Revision != c.Manifest.Revision || latest.Probed > now {
			return false
		}
		if pathChanged && !preview.Offline {
			clear(latest.Health)
		}
		businessLoss = businessLoss && latest.repeatedBusinessFailures(now)
		if !latest.measure(now, samples) {
			return true
		}
		first := latest.preferred(a.endpointOrigin, now, samples, businessLoss)
		failed := samples[c.Active].ms == 0
		if confirmation != nil {
			latest.measure(now, confirmation)
			// A single missed response that recovers on the next attempt
			// must not move a working connection, even with a loss penalty.
			if failed != (confirmation[c.Active].ms == 0) {
				return true
			}
			samples = confirmation
		}
		if latest.Active == c.Active && candidate != c.Active && first == candidate &&
			latest.preferred(a.endpointOrigin, now, samples, businessLoss) == candidate &&
			(confirmation != nil || latest.Health[c.Active].Failures >= 2) {
			latest.Active, latest.Switched = candidate, now
		}
		return true
	})
}

// Addresses never leave memory. Wait for two matching snapshots to avoid
// reacting to an interface disappearing in the middle of a local handover.
func endpointNetwork() string {
	addresses, _ := net.InterfaceAddrs()
	var current []string
	for _, address := range addresses {
		if network, ok := address.(*net.IPNet); ok && network.IP.IsGlobalUnicast() {
			current = append(current, network.String())
		}
	}
	slices.Sort(current)
	return strings.Join(current, "\n")
}

// Installer-created runtimes stay local until pairing. Recheck on the
// same process so the first claim starts maintenance without a restart.
func (s Store) endpointPaired(r runtimeRecord) bool {
	pairs, err := s.pairs()
	if err != nil {
		return false
	}
	for _, p := range pairs {
		if p.Status == "active" && p.InstallationID == r.Installation && strings.TrimSuffix(p.APIURL, "/") == r.APIURL {
			return true
		}
	}
	return false
}

func runRuntimeEndpoints(ctx context.Context, s Store, r runtimeRecord) {
	e, ok := officialEndpoint(r.APIURL)
	if !ok {
		return
	}
	cache := endpointStore{s, e}
	var previous, pending string
	paired := false
	tick := time.NewTicker(10 * time.Second)
	defer tick.Stop()
	for ctx.Err() == nil {
		active := s.endpointPaired(r)
		if active {
			now := time.Now().Unix()
			current := endpointNetwork()
			if !paired {
				previous = current
			}
			changed := current != "" && current != previous && current == pending
			if changed {
				previous = current
			}
			pending = current
			c := cache.read()
			startup := !paired && now-c.Probed > 60
			if startup || changed || c.needsRefresh(now) {
				_, _ = cache.client().refresh(ctx, startup, changed)
			}
		}
		paired = active
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}
