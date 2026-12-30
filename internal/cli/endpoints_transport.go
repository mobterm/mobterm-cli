package cli

import (
	"context"
	"errors"
	"io"
	"net/http"
	"slices"
	"time"
)

// Bind the transport to the configuration passed to this CLI or service.
// Never substitute another user's default store, including during upgrades.
type endpointTransport struct {
	store      Store
	base       http.RoundTripper
	readOnly   bool
	standalone bool
}

func (t endpointTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	e, ok := officialEndpoint(r.URL.Scheme + "://" + r.URL.Host)
	if !ok || t.store.Dir == "" || r.URL.User != nil {
		return t.base.RoundTrip(r)
	}
	s := endpointStore{t.store, e}
	cache := s.read()
	// A standalone CLI has no persistent timer. Use the caller's spare
	// budget on first contact or when the daemon has not refreshed recently.
	// Relay dials and short-lived grant checks never wait for discovery.
	end, bounded := r.Context().Deadline()
	if t.standalone && !t.readOnly && (!bounded || time.Until(end) > 10*time.Second) && cache.needsRefresh(time.Now().Unix()) {
		budget := 9 * time.Second
		if cache.Manifest.fresh(time.Now().Unix()) && !cache.needsProbe(time.Now().Unix()) {
			budget = 2 * time.Second
		}
		// Do not attach the authenticated request's httptrace callbacks to
		// parallel anonymous probes. Still propagate cancellation immediately.
		ctx, cancel := context.WithTimeout(context.Background(), budget)
		stop := context.AfterFunc(r.Context(), cancel)
		if r.Context().Err() == nil {
			_, _ = s.client().refresh(ctx, false, false)
		}
		stop()
		cancel()
		cache = s.read()
	}

	// net/http selects SNI from URL.Host and writes Request.Host. Do not
	// mutate the signed logical request, change its path or replay its body.
	req := r.Clone(r.Context())
	req.URL.Host, req.Host = cache.Active, cache.Active
	started := time.Now()
	resp, err := t.base.RoundTrip(req)
	// The Worker authenticates the regional proxy before dispatching to
	// Pair or Runtime. Expose that specific failure as a gateway error to
	// every HTTP and WebSocket caller, keeping the body and Retry-After.
	if err == nil && cache.Active != e.primary && resp.StatusCode == http.StatusForbidden && proxyRejected(resp) {
		resp.StatusCode, resp.Status = http.StatusBadGateway, "502 Bad Gateway"
	}
	if t.readOnly {
		return resp, err
	}
	socket := req.Header.Get("Upgrade") == "websocket"
	ms := max(int64(1), time.Since(started).Milliseconds())
	// 503 can carry an APNs delivery receipt or a Runtime availability result.
	if err != nil || resp.StatusCode == http.StatusBadGateway || resp.StatusCode == http.StatusGatewayTimeout ||
		(resp.StatusCode >= 520 && resp.StatusCode <= 526) {
		if !errors.Is(req.Context().Err(), context.Canceled) {
			s.observe(cache.Active, 0, socket)
		}
	} else if !socket && resp.StatusCode >= 200 && resp.StatusCode < 300 {
		// Only count a completed business response. Application errors such
		// as quota, authorization and grant rejections are not route failures.
		resp.Body = &endpointBody{ReadCloser: resp.Body, report: func(readErr error) {
			if readErr == io.EOF {
				s.observe(cache.Active, ms, false)
			} else if !errors.Is(req.Context().Err(), context.Canceled) {
				s.observe(cache.Active, 0, false)
			}
		}}
	}
	return resp, err
}

// Inspect only a small, complete error envelope. Preserve the original
// response stream (including a read failure) for all other denials.
func proxyRejected(resp *http.Response) bool {
	const limit = 1024
	if resp.Body == nil || resp.ContentLength > limit {
		return false
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	resp.Body = &endpointRefusalBody{resp.Body, data, err}
	var fields map[string]string
	return err == nil && len(data) <= limit && interactionJSON(data, &fields) == nil &&
		len(fields) == 1 && fields["error"] == "proxy_rejected"
}

type endpointRefusalBody struct {
	io.ReadCloser
	prefix []byte
	err    error
}

func (b *endpointRefusalBody) Read(p []byte) (int, error) {
	if len(b.prefix) > 0 {
		n := copy(p, b.prefix)
		b.prefix = b.prefix[n:]
		return n, nil
	}
	if err := b.err; err != nil {
		b.err = nil
		return 0, err
	}
	return b.ReadCloser.Read(p)
}

type endpointBody struct {
	io.ReadCloser
	report func(error)
}

func (b *endpointBody) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	if err != nil && b.report != nil {
		b.report(err)
		b.report = nil
	}
	return n, err
}

// Coalesce routine successes, but keep failures so a series of timeouts
// brings the next full probe forward without switching on uncorroborated data.
func (s endpointStore) observe(host string, ms int64, socket bool) {
	now := time.Now().Unix()
	ctx, cancel := context.WithTimeout(context.Background(), 75*time.Millisecond)
	defer cancel()
	_, _ = s.update(ctx, func(c *endpointCache) bool {
		if !slices.Contains(c.hosts(s.endpointOrigin, now), host) {
			return false
		}
		h := c.Health[host]
		if ms == 0 {
			if now-h.LastError > 120 {
				h.Pending = 0
			}
			h.LastError, h.Pending = now, min(2, h.Pending+1)
			c.Health[host] = h
			return true
		}
		if !c.Offline && h.Failures == 0 && h.Observed > now-60 && (!socket || h.SocketOK > now-60) {
			return false
		}
		c.Health[host] = h.sample(now, min(ms, 4000), socket)
		c.Offline = false
		return true
	})
}

// A signed withdrawal or a new local preference also applies to an open
// connector. Give admitted business work a short window to finish before
// ending this stream. The outer reconnect loop owns the next dial.
func (s endpointStore) watchSocket(ctx context.Context, host string, health *runtimeRelayHealth) bool {
	tick := time.NewTicker(2 * time.Second)
	defer tick.Stop()
	var pending time.Time
	for {
		select {
		case <-ctx.Done():
			return false
		case now := <-tick.C:
			if s.read().Active == host {
				pending = time.Time{}
				continue
			}
			if pending.IsZero() {
				pending = now
			}
			busy := false
			for i := range health.deadlines {
				if health.deadlines[i].Load() != nil {
					busy = true
					break
				}
			}
			if !busy || now.Sub(pending) >= 10*time.Second {
				return true
			}
		}
	}
}
