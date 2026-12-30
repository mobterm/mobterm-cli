package cli

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"testing/iotest"
	"testing/synctest"
	"time"
)

func proxyFixture(t *testing.T) endpointStore {
	t.Helper()
	s, key := endpointFixture(t)
	now := time.Now().Unix()
	m := signedEndpoints(key, 1, now, s.bootstrap())
	_, err := s.update(t.Context(), func(c *endpointCache) bool {
		c.Manifest, c.Active, c.Fetched, c.Probed = m, m.Hosts[1], now, now
		return true
	})
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func TestEndpointProxyRejectionKeepsOutboxAndPairCredentials(t *testing.T) {
	ctx := t.Context()
	s := proxyFixture(t)
	id, err := s.installation()
	if err != nil {
		t.Fatal(err)
	}
	p := testPair(id, "https://"+s.primary)
	pending := p
	pending.PairID, pending.Status = randomID(), "pending"
	for _, pair := range []Pair{p, pending} {
		if err := s.savePair(ctx, pair); err != nil {
			t.Fatal(err)
		}
	}
	var posts atomic.Int32
	endpointServer(t, func(w http.ResponseWriter, req *http.Request) {
		if req.Host != s.bootstrap()[1] {
			t.Error("unexpected route")
		}
		if req.Method == http.MethodPost {
			posts.Add(1)
		}
		w.Header().Set("Retry-After", "90")
		w.WriteHeader(http.StatusForbidden)
		printJSON(w, map[string]string{"error": "proxy_rejected"})
	})
	api, release := s.ownedAPI()
	defer release()
	locator := fixtureLocator()
	locator.InstallationID = id
	d, err := enqueueDelivery(ctx, s.Store, p, "turn_completed", "source", locator, "codex")
	if err != nil {
		t.Fatal(err)
	}
	start := time.Now().Unix()
	if _, err := deliverOne(ctx, s.Store, api, d); err == nil {
		t.Fatal("delivery reported success after a proxy rejection")
	}
	records, err := outboxRecords(ctx, s.Store, p.PairID, false)
	if err != nil || len(records) != 1 || records[0].State != "pending" || records[0].Next < start+90 ||
		records[0].Envelope == nil || records[0].Envelope.Ciphertext != d.Envelope.Ciphertext || posts.Load() != 1 {
		t.Fatal("lost or replayed the delivery, or ignored Retry-After", err)
	}
	report, err := reconcilePairs(ctx, s.Store, api, "")
	if err == nil {
		t.Fatal("proxy could not attest to either Pair")
	}
	for _, row := range report["pairs"].([]map[string]any) {
		if row["status"] != "api_unavailable" {
			t.Error("reported a credential failure during a gateway outage")
		}
	}
	pairs, err := s.pairs()
	if err != nil || pairs[p.PairID] != p || pairs[pending.PairID] != pending {
		t.Fatal("proxy rejection changed the Pair", err)
	}
	_, err = runtimeCredentialRequest(ctx, api.Client, http.MethodGet, p.APIURL+"/runtime/v1/connect/fixture/credential", "fixture", nil)
	var read *runtimeReadFailure
	if !errors.As(err, &read) || read.opaqueAuth || read.after != 90*time.Second {
		t.Fatal("lost the retryable grant check or Retry-After", err)
	}
	if s.read().Health[s.bootstrap()[1]].Pending != 2 {
		t.Fatal("repeated proxy failures did not schedule a check")
	}
}

func TestEndpointProxyHandshakeResumesAndHonorsDenials(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := proxyFixture(t)
		id, err := s.installation()
		if err != nil {
			t.Fatal(err)
		}
		origin := "https://" + s.primary
		key := digest(origin)
		if err := ensureRuntimeRecord(t.Context(), s.Store, key, runtimeRequest{V: 1, InstallationID: id, APIURL: origin}); err != nil {
			t.Fatal(err)
		}
		r, err := readRuntimeRecord(s.Store, key)
		if err != nil {
			t.Fatal(err)
		}
		old := http.DefaultTransport
		defer func() { http.DefaultTransport = old }()
		start := time.Now()
		dials := 0
		http.DefaultTransport = releaseTransport(func(req *http.Request) (*http.Response, error) {
			dials++
			if req.Header.Get("Upgrade") != "websocket" || req.URL.Path != "/runtime/v1/connect/"+r.ID {
				t.Fatal("unexpected credential request")
			}
			w := httptest.NewRecorder()
			w.Header().Set("Retry-After", "13")
			w.WriteHeader(http.StatusForbidden)
			switch dials {
			case 1:
				if req.Host != s.bootstrap()[1] {
					t.Fatal("incorrect original route")
				}
				printJSON(w, map[string]string{"error": "proxy_rejected"})
				if _, err := s.selectMode(t.Context(), s.bootstrap()[2]); err != nil {
					t.Fatal(err)
				}
			case 2:
				if req.Host != s.bootstrap()[2] || time.Since(start) != 13*time.Second {
					t.Fatal("missed the route change or ignored Retry-After")
				}
				printJSON(w, map[string]string{"error": "unauthorized"})
			default:
				t.Fatal("repeated a rejected credential")
			}
			return w.Result(), nil
		})
		ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
		defer cancel()
		health := &runtimeRelayHealth{}
		runRuntimePresence(ctx, s.Store, key, r, health)
		c := s.read()
		if dials != 2 || health.Reason() != "authorization_required" ||
			c.Health[s.bootstrap()[1]].Pending != 1 || c.Health[s.bootstrap()[2]].Pending != 0 {
			t.Fatal("proxy rejection and genuine credential refusal must be distinct")
		}
	})
}

func TestEndpointBusiness503PreservesReceiptAndRoute(t *testing.T) {
	s := proxyFixture(t)
	p := testPair(randomID(), "https://"+s.primary)
	endpointServer(t, func(w http.ResponseWriter, req *http.Request) {
		w.Header().Set("Retry-After", "21")
		w.WriteHeader(http.StatusServiceUnavailable)
		printJSON(w, map[string]any{"state": "retryable_failed", "event_id": "fixture", "outbox_handoff": true, "error": "apns_unavailable"})
	})
	api, release := s.ownedAPI()
	defer release()
	for range 2 {
		response, err := api.request(t.Context(), p, "GET", "/v1/pairs/"+p.PairID+"/events/fixture", nil)
		var failure *APIError
		if !errors.As(err, &failure) || failure.Status != 503 || failure.RetryAfter != 21*time.Second ||
			response["outbox_handoff"] != true || response["state"] != "retryable_failed" {
			t.Fatal("lost service receipt or retry policy", err)
		}
	}
	if c := s.read(); len(c.Health) != 0 || c.needsProbe(time.Now().Unix()+31) {
		t.Fatal("business 503s counted against route quality")
	}
}

func TestEndpointProxyRejectionRequiresCompleteUnambiguousDenial(t *testing.T) {
	for _, body := range []string{
		`{"error":"unauthorized"}`, `{"error":"unauthorized","error":"proxy_rejected"}`,
		`{"error":"proxy_rejected","other":true}`, `{"error":"proxy_rejected"}` + strings.Repeat(" ", 1200),
		"<html>Forbidden</html>", "",
	} {
		resp := &http.Response{Body: io.NopCloser(strings.NewReader(body)), ContentLength: -1}
		if proxyRejected(resp) {
			t.Error("misclassified an ambiguous denial")
		}
		got, err := io.ReadAll(resp.Body)
		resp.Body.Close()
		if err != nil || string(got) != body {
			t.Fatal("changed a denial response", err)
		}
	}
	truncated := io.MultiReader(strings.NewReader(`{"error":"proxy_rejected"}`), iotest.ErrReader(io.ErrUnexpectedEOF))
	resp := &http.Response{Body: io.NopCloser(truncated)}
	if proxyRejected(resp) {
		t.Fatal("accepted an interrupted error body")
	}
	data, err := io.ReadAll(resp.Body)
	resp.Body.Close()
	if err != io.ErrUnexpectedEOF || !json.Valid(data) {
		t.Fatal("dropped the original response error", err)
	}
}
