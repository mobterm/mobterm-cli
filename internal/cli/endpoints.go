package cli

import (
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"
)

// The Pair, Runtime registry and all signed frames continue to use the
// original API URL. Only these two origins participate in route selection.
type endpointOrigin struct {
	name, primary, publicKey string
}

// Base64url-encoded Ed25519 public keys for verifying endpoint manifests.
const (
	productionManifestVerifier = "OgXp0ZrAJtZENSZI0bAyNXnMawrRrHGXvm7fk-E0IkM"
	sandboxManifestVerifier    = "b0O9pjBE1oTyyLCkmlTA8upkg2fxACTlWEYXZQxx92w"
)

var endpointOrigins = []endpointOrigin{
	{name: "production", primary: "api.mobterm.app", publicKey: productionManifestVerifier},
	{name: "sandbox", primary: "api-sandbox.mobterm.app", publicKey: sandboxManifestVerifier},
}

func officialEndpoint(origin string) (endpointOrigin, bool) {
	for _, e := range endpointOrigins {
		if origin == "https://"+e.primary {
			return e, true
		}
	}
	return endpointOrigin{}, false
}

func (e endpointOrigin) file() string {
	return "api-endpoints-" + e.name + "-v1.json"
}

func (e endpointOrigin) bootstrap() []string {
	label, _, _ := strings.Cut(e.primary, ".")
	return []string{e.primary, label + "-us-1.mobterm.app", label + "-us-2.mobterm.app"}
}

var endpointSuffix = regexp.MustCompile(`^[a-z0-9]+(-[a-z0-9]+)*$`)

func (e endpointOrigin) proxy(host string) bool {
	label, domain, _ := strings.Cut(host, ".")
	if len(label) > 63 || domain != "mobterm.app" {
		return false
	}
	prefix, _, _ := strings.Cut(e.primary, ".")
	suffix, ok := strings.CutPrefix(label, prefix+"-")
	first, _, _ := strings.Cut(suffix, "-")
	return ok && endpointSuffix.MatchString(suffix) && (e.name == "sandbox" || first != "sandbox")
}

type endpointManifest struct {
	Schema      int      `json:"schema_version"`
	Environment string   `json:"environment"`
	Revision    int64    `json:"revision"`
	Issued      int64    `json:"issued_at"`
	Expires     int64    `json:"expires_at"`
	Hosts       []string `json:"hosts"`
	Signature   string   `json:"signature"`
}

func (m endpointManifest) payload() []byte {
	return []byte(fmt.Sprintf("mobterm-endpoints-v1\n%s\n%d\n%d\n%d\n%s",
		m.Environment, m.Revision, m.Issued, m.Expires, strings.Join(m.Hosts, "\n")))
}

// Check the signed envelope separately from freshness. An expired cache can
// still establish a revision floor, but cannot authorize a transport host.
func (m endpointManifest) authentic(e endpointOrigin) bool {
	if m.Schema != 1 || m.Environment != e.name || m.Revision <= 0 || m.Revision > 1<<53-1 ||
		m.Issued < 0 || m.Expires > 1<<53-1 || m.Expires <= m.Issued || m.Expires-m.Issued > 366*86400 ||
		len(m.Hosts) == 0 || len(m.Hosts) > 16 || m.Hosts[0] != e.primary {
		return false
	}
	for i, host := range m.Hosts {
		if i > 0 && (!e.proxy(host) || slices.Contains(m.Hosts[:i], host)) {
			return false
		}
	}
	key, err := base64.RawURLEncoding.DecodeString(e.publicKey)
	sig, sigErr := base64.RawURLEncoding.Strict().DecodeString(m.Signature)
	return err == nil && len(key) == ed25519.PublicKeySize && sigErr == nil && len(m.Signature) == 86 &&
		ed25519.Verify(key, m.payload(), sig)
}

func (m endpointManifest) fresh(now int64) bool {
	return m.Issued <= now+300 && now < m.Expires
}

type endpointHealth struct {
	Latency   int64 `json:"latency_ms,omitempty"`
	Loss      int64 `json:"loss_permille,omitempty"`
	Failures  int   `json:"consecutive_failures,omitempty"`
	Observed  int64 `json:"observed_at,omitempty"`
	SocketOK  int64 `json:"wss_at,omitempty"`
	Pending   int   `json:"pending_errors,omitempty"`
	LastError int64 `json:"last_error_at,omitempty"`
}

type endpointCache struct {
	Version  int                       `json:"v"`
	Manifest endpointManifest          `json:"manifest"`
	ETag     string                    `json:"etag,omitempty"`
	Fetched  int64                     `json:"fetched_at,omitempty"`
	Attempt  int64                     `json:"attempted_at,omitempty"`
	Probed   int64                     `json:"probed_at,omitempty"`
	Switched int64                     `json:"switched_at,omitempty"`
	Active   string                    `json:"active"`
	Manual   bool                      `json:"manual"`
	Offline  bool                      `json:"offline,omitempty"`
	Health   map[string]endpointHealth `json:"health"`
}

func (c endpointCache) hosts(e endpointOrigin, now int64) []string {
	if c.Manifest.fresh(now) {
		return c.Manifest.Hosts
	}
	return []string{e.primary}
}

func (c *endpointCache) reconcile(e endpointOrigin, now int64) {
	hosts := c.hosts(e, now)
	if !slices.Contains(hosts, c.Active) {
		// A withdrawal can arrive while the primary is already degraded.
		// Prefer a recent, verified survivor during the new probe round.
		c.Active, c.Manual, c.Switched = e.primary, false, 0
		best := c.best(e, now, func(host string) bool {
			h := c.Health[host]
			return h.Failures == 0 && h.Pending == 0 && h.Latency > 0 && h.SocketOK > now-3600
		})
		if best != "" {
			c.Active = best
		}
	}
	if c.Health == nil {
		c.Health = make(map[string]endpointHealth)
	}
	for host := range c.Health {
		if !slices.Contains(hosts, host) {
			delete(c.Health, host)
		}
	}
}

const endpointLock = ".api-endpoints.lock"
const endpointCacheLimit = 32 << 10

type endpointStore struct {
	Store
	endpointOrigin
}

func (s endpointStore) read() endpointCache {
	var c endpointCache
	b, err := secureRead(filepath.Join(s.Dir, s.file()), endpointCacheLimit)
	if err != nil || json.Unmarshal(b, &c) != nil || c.Version != 1 ||
		(c.Manifest.Revision != 0 && !c.Manifest.authentic(s.endpointOrigin)) ||
		(c.Manifest.Revision == 0 && c.Manifest.Expires != 0) {
		c = endpointCache{Version: 1}
	}
	c.reconcile(s.endpointOrigin, time.Now().Unix())
	return c
}

// Refreshes, on-demand selection and passive transport observations can race
// across processes. Merge under an independent lock, never across network I/O
// or under a nested Pair store lock. The file contains no Pair or device data.
func (s endpointStore) update(ctx context.Context, change func(*endpointCache) bool) (endpointCache, error) {
	if err := ensureDir(s.Dir, true); err != nil {
		return endpointCache{}, err
	}
	unlock, err := lockFileWait(ctx, filepath.Join(s.Dir, endpointLock), true)
	if err != nil {
		return endpointCache{}, err
	}
	defer unlock()
	if err := checkUninstallFence(s.Store); err != nil {
		return endpointCache{}, err
	}
	c := s.read()
	if !change(&c) {
		return c, nil
	}
	c.reconcile(s.endpointOrigin, time.Now().Unix())
	return c, s.writeJSON(s.file(), c)
}

func (s endpointStore) selectMode(ctx context.Context, host string) (endpointCache, error) {
	found := false
	c, err := s.update(ctx, func(c *endpointCache) bool {
		if host != "" && !slices.Contains(c.hosts(s.endpointOrigin, time.Now().Unix()), host) {
			return false
		}
		found = true
		c.Manual, c.Switched = host != "", 0
		if c.Manual {
			c.Active = host
		} else {
			// Re-evaluate immediately even when the manual route is healthy.
			c.Probed = 0
		}
		return true
	})
	if err == nil && !found {
		err = errors.New("endpoint unavailable, choose a host from endpoints list")
	}
	return c, err
}

// Give a recent failure a larger cost than typical geographic RTT differences.
// Age out observations following a long offline interval.
func (h endpointHealth) sample(now int64, ms int64, socket bool) endpointHealth {
	if now-h.Observed > 3600 {
		h = endpointHealth{Pending: h.Pending, LastError: h.LastError}
	}
	h.Observed = now
	if ms <= 0 {
		h.Failures++
		h.Loss = (2*h.Loss + 1000) / 3
		if socket {
			h.SocketOK = 0
		}
	} else {
		h.Failures = 0
		h.Loss = 2 * h.Loss / 3
		if h.Latency == 0 {
			h.Latency = ms
		} else {
			h.Latency = (h.Latency + ms) / 2
		}
		if socket {
			h.SocketOK = now
		}
	}
	return h
}

func (h endpointHealth) score() int64 { return h.Latency + 3*h.Loss }

type endpointSample struct {
	ms     int64
	socket bool
}

func (c *endpointCache) measure(now int64, samples map[string]endpointSample) bool {
	c.Probed = now
	c.Offline = true
	for _, sample := range samples {
		if sample.ms > 0 {
			c.Offline = false
			break
		}
	}
	for host, sample := range samples {
		h := c.Health[host]
		if !c.Offline {
			// A local outage cannot identify a bad endpoint. Promote a
			// business failure only after a successful comparison and
			// another failure on the same route.
			if h.LastError >= now-120 && (sample.ms == 0 || h.Pending >= 2) {
				for range min(h.Pending, 2) {
					h = h.sample(now, 0, false)
				}
			}
			h = h.sample(now, sample.ms, sample.socket)
		}
		h.Pending, h.LastError = 0, 0
		if h.Observed != 0 {
			c.Health[host] = h
		} else {
			delete(c.Health, host)
		}
	}
	return !c.Offline
}

// Remember independent business evidence across both comparison rounds.
// Its loss penalty enters the EWMA exactly once, during the first sample.
func (c endpointCache) repeatedBusinessFailures(now int64) bool {
	h := c.Health[c.Active]
	return !c.Offline && h.Pending >= 2 && h.LastError >= now-120
}

// Prefer direct access within 100 ms or 25%, whichever is greater.
func (c endpointCache) best(e endpointOrigin, now int64, eligible func(string) bool) string {
	best := ""
	for _, host := range c.hosts(e, now) {
		if eligible(host) && (best == "" || c.Health[host].score() < c.Health[best].score()) {
			best = host
		}
	}
	if best != "" && eligible(e.primary) {
		score := c.Health[best].score()
		if c.Health[e.primary].score() <= score+max(int64(100), score/4) {
			return e.primary
		}
	}
	return best
}

// Only select a host that just responded successfully. A material change
// is checked independently a second time before moving a healthy connector.
func (c endpointCache) preferred(e endpointOrigin, now int64, samples map[string]endpointSample, businessLoss bool) string {
	if c.Manual || c.Offline {
		return c.Active
	}
	best := c.best(e, now, func(host string) bool { return samples[host].ms > 0 })
	if best == "" || best == c.Active {
		return c.Active
	}
	score := c.Health[best].score()
	margin := max(int64(100), score/4)
	current := c.Health[c.Active]
	if current.Failures == 0 && best != e.primary && current.score() <= score+margin {
		return c.Active
	}
	if current.Failures == 0 && !businessLoss {
		// EWMA determines ranking. Separately require the raw observation
		// to justify moving in this round. One slow response cannot count
		// again through the smoothed score on the confirmation round.
		a, b := samples[c.Active].ms, samples[best].ms
		if c.Switched > now-300 ||
			(best != e.primary && a <= b+max(int64(100), b/4)) ||
			(best == e.primary && b > a+max(int64(100), a/4)) {
			return c.Active
		}
	}
	return best
}
