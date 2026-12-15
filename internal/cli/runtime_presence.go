package cli

import (
	"context"
	"encoding/json"
	"errors"
	"math/rand/v2"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/coder/websocket"
)

const runtimePresenceLimit = 4096

// The outbound socket carries signed presence and separately authorized,
// end-to-end encrypted allowlisted business requests. No arbitrary commands.
func runtimeHTTPClient() *http.Client {
	return &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
}

type runtimeRelayHealth struct {
	connected atomic.Bool
	reason    atomic.Pointer[string]
	deadlines [4]atomic.Pointer[time.Time]
}

func (h *runtimeRelayHealth) Reason() string {
	if h.connected.Load() {
		return "connected"
	}
	if reason := h.reason.Load(); reason != nil {
		return *reason
	}
	return "offline"
}

// Start with the ordinary budget. Only admitted requests can replace it with
// their effective host deadline. Keep a monotonic cutoff and allow time to
// persist native and transport receipts, write the socket and schedule work.
func (h *runtimeRelayHealth) watch(lane int, deadline time.Time) {
	now := time.Now()
	cutoff := now.Add(deadline.Sub(now) + 3*runtimeReceiptBudget + 2*time.Second)
	h.deadlines[lane].Store(&cutoff)
}

func (h *runtimeRelayHealth) WorkHealth() string {
	busy := 0
	now := time.Now()
	for i := range h.deadlines {
		if deadline := h.deadlines[i].Load(); deadline != nil {
			if now.After(*deadline) {
				return "stalled"
			}
			busy++
		}
	}
	if busy == len(h.deadlines) {
		return "busy"
	}
	return "ready"
}

type runtimeRelayRetry struct {
	after   time.Duration
	refusal string
}

func runRuntimePresence(ctx context.Context, s Store, key string, r runtimeRecord, health *runtimeRelayHealth) {
	api, closeIdle := newOwnedAPI()
	defer closeIdle()
	client := runtimeHTTPClient()
	client.Transport = api.Client.Transport
	backoff := time.Second
	seen := make(map[string]int64)
	for ctx.Err() == nil {
		reason := "reconnecting"
		health.reason.Store(&reason)
		start := time.Now()
		retry := runtimePresenceConnectionWithAPI(ctx, s, key, r, client, seen, health, api)
		if ctx.Err() != nil {
			return
		}
		if retry.refusal != "" {
			// Never propagate a connector refusal into another Pair's grant.
			// Rotation can temporarily invalidate this particular credential.
			latest, err := readRuntimeRecord(s, key)
			if err == nil && latest.Connector == r.Connector && latest.Epoch == r.Epoch &&
				latest.CredentialGeneration == r.CredentialGeneration && latest.PendingRotation == nil {
				health.reason.Store(&retry.refusal)
				<-ctx.Done()
				return
			}
		}
		if time.Since(start) > time.Minute {
			backoff = time.Second
		}
		delay := max(retry.after, backoff/2+rand.N(backoff/2))
		if backoff >= time.Minute || retry.after >= time.Minute {
			cooldown := "cooldown"
			health.reason.Store(&cooldown)
		}
		if !sleepRuntime(ctx, delay) {
			return
		}
		backoff = min(5*time.Minute, 2*backoff)
	}
}

func runtimePresenceConnectionWithAPI(ctx context.Context, s Store, key string, r runtimeRecord, client *http.Client, seen map[string]int64, health *runtimeRelayHealth, api API) runtimeRelayRetry {
	dial, stopDial := context.WithTimeout(ctx, 8*time.Second)
	url := "wss" + strings.TrimPrefix(r.APIURL, "https") + "/runtime/v1/connect/" + r.ID
	headers := http.Header{"Authorization": {"Bearer " + r.Connector}, "X-Mobterm-Events": {"2"}}
	c, resp, err := websocket.Dial(dial, url, &websocket.DialOptions{HTTPClient: client, HTTPHeader: headers, CompressionMode: websocket.CompressionDisabled})
	stopDial()
	if err != nil {
		if resp != nil {
			defer resp.Body.Close()
			retry := runtimeRelayRetry{after: parseRetryAfter(resp.Header.Get("Retry-After"), time.Now())}
			switch resp.StatusCode {
			case http.StatusUnauthorized, http.StatusForbidden:
				retry.refusal = "authorization_required"
			case http.StatusUpgradeRequired:
				retry.refusal = "protocol_rejected"
			}
			return retry
		}
		return runtimeRelayRetry{}
	}
	health.connected.Store(true)
	defer health.connected.Store(false)
	defer c.CloseNow()
	c.SetReadLimit(runtimeBusinessLimit)
	stream, cancel := context.WithCancel(ctx)
	defer cancel()
	var workers sync.WaitGroup
	slots := make(chan int, len(health.deadlines))
	for i := range health.deadlines {
		slots <- i
	}
	rejectSlot := make(chan struct{}, 1)
	defer func() { cancel(); workers.Wait() }()
	if runtimeEventsAccepted(resp) {
		watches := make(chan runtimeWatch, runtimeWatchLimit)
		stream = context.WithValue(stream, runtimeWatchContextKey{}, watches)
		workers.Go(func() { watchRuntimeChanges(stream, s, key, r, watches, c) })
	}
	workers.Add(1)
	go func() {
		defer workers.Done()
		tick := time.NewTicker(time.Minute)
		defer tick.Stop()
		for {
			select {
			case <-stream.Done():
				return
			case <-tick.C:
				ping, done := context.WithTimeout(stream, 5*time.Second)
				err := c.Ping(ping)
				done()
				if err != nil {
					cancel()
					return
				}
			}
		}
	}()
	// Apply backpressure before parsing or touching disk. Invalid input can
	// consume the bounded read budget, but one pair cannot disconnect peers.
	window := time.Now()
	frames := 0
	for stream.Err() == nil {
		if frames >= 32 && !sleepRuntime(stream, max(0, time.Until(window.Add(time.Second)))) {
			return runtimeRelayRetry{}
		}
		if time.Since(window) >= time.Second {
			window = time.Now()
			frames = 0
		}
		frames++
		kind, raw, err := c.Read(stream)
		if err != nil {
			// A v1 policy close can also mean overload or an older relay's
			// storage error. Neither 1008 nor 1011 withdraws local grants.
			if websocket.CloseStatus(err) == websocket.StatusPolicyViolation {
				return runtimeRelayRetry{after: time.Minute}
			}
			return runtimeRelayRetry{}
		}
		if kind != websocket.MessageText {
			continue
		}
		var fields map[string]json.RawMessage
		if interactionJSON(raw, &fields) != nil {
			continue
		}
		var messageType string
		if json.Unmarshal(fields["type"], &messageType) != nil {
			continue
		}
		if messageType == "business_request" {
			lane := -1
			select {
			case lane = <-slots:
			default:
				select {
				case rejectSlot <- struct{}{}:
				default:
					continue
				}
			}
			workers.Add(1)
			go func() {
				defer workers.Done()
				var onAdmit func(time.Time)
				if lane < 0 {
					defer func() { <-rejectSlot }()
				} else {
					onAdmit = func(deadline time.Time) { health.watch(lane, deadline) }
					onAdmit(time.Now().Add(runtimeBusinessBudget))
					defer func() { health.deadlines[lane].Store(nil); slots <- lane }()
				}
				receipt, err := admitRuntimeBusiness(stream, s, key, r, api, raw, lane < 0, onAdmit)
				if err != nil || receipt == nil {
					return
				}
				body, err := json.Marshal(receipt)
				if err != nil {
					return
				}
				write, stop := context.WithTimeout(stream, runtimeReceiptBudget)
				defer stop()
				_ = c.Write(write, websocket.MessageText, body)
			}()
			continue
		}
		var challenge runtimePresenceChallenge
		if len(raw) > runtimePresenceLimit || decodeQuickResultObject(raw, &challenge) != nil {
			continue
		}
		receipt, err := answerRuntimePresence(stream, s, key, r, challenge, seen)
		if err != nil {
			continue
		}
		body, err := json.Marshal(receipt)
		if err != nil {
			return runtimeRelayRetry{}
		}
		write, stop := context.WithTimeout(stream, 2*time.Second)
		err = c.Write(write, websocket.MessageText, body)
		stop()
		if err != nil {
			return runtimeRelayRetry{}
		}
	}
	return runtimeRelayRetry{}
}

func answerRuntimePresence(ctx context.Context, s Store, key string, connected runtimeRecord, q runtimePresenceChallenge, seen map[string]int64) (runtimePresenceReceipt, error) {
	var out runtimePresenceReceipt
	if q.Type != "presence" || q.InstallationID != connected.Installation || q.RuntimeID != connected.ID || q.CredentialGeneration != connected.CredentialGeneration || !opaqueID.MatchString(q.PairID) {
		return out, errors.New("runtime_scope_mismatch")
	}
	verifyCtx, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	unlock, err := s.lock(verifyCtx)
	if err != nil {
		return out, err
	}
	defer unlock()
	r, err := readRuntimeRecord(s, key)
	if err != nil || r.ID != connected.ID || r.Epoch != connected.Epoch || r.ManualStop || r.Connector != connected.Connector || r.CredentialGeneration != q.CredentialGeneration {
		return out, errors.New("runtime_epoch_changed")
	}
	g := r.Grants[q.PairID]
	p, err := replyPair(s, q.PairID)
	if err != nil || p.InstallationID != r.Installation || strings.TrimSuffix(p.APIURL, "/") != r.APIURL || g.Generation != q.GrantGeneration || g.KeyDigest != digest(p.EncryptionKey) {
		return out, errors.New("runtime_grant_changed")
	}
	now := time.Now().Unix()
	k, err := decode64(p.EncryptionKey, 32)
	if err != nil || !verifyRuntimePresenceChallenge(k, r.APIURL, q, now) {
		return out, errors.New("runtime_challenge_invalid")
	}
	for nonce, expires := range seen {
		if expires <= now {
			delete(seen, nonce)
		}
	}
	nonce := q.PairID + "." + q.Nonce
	if _, exists := seen[nonce]; exists || len(seen) >= 128 {
		return out, errors.New("runtime_challenge_reused")
	}
	out, err = signRuntimePresenceReceipt(k, r.APIURL, q, r.Epoch, r.Generation, now)
	if err == nil {
		seen[nonce] = q.Deadline
	}
	return out, err
}
