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
func runRuntimePresence(ctx context.Context, s Store, key string, r runtimeRecord, connected *atomic.Bool) {
	client := runtimeHTTPClient()
	backoff := time.Second
	seen := make(map[string]int64)
	for ctx.Err() == nil {
		start := time.Now()
		retry := runtimePresenceConnection(ctx, s, key, r, client, seen, connected)
		if time.Since(start) > 60*time.Second {
			backoff = time.Second
		}
		delay := max(retry, backoff/2+rand.N(backoff/2))
		if !sleepRuntime(ctx, delay) {
			return
		}
		backoff = min(60*time.Second, 2*backoff)
	}
}

func runtimePresenceConnection(ctx context.Context, s Store, key string, r runtimeRecord, client *http.Client, seen map[string]int64, connected *atomic.Bool) time.Duration {
	return runtimePresenceConnectionWithAPI(ctx, s, key, r, client, seen, connected, newAPI())
}

func runtimePresenceConnectionWithAPI(ctx context.Context, s Store, key string, r runtimeRecord, client *http.Client, seen map[string]int64, connected *atomic.Bool, api API) time.Duration {
	dial, stopDial := context.WithTimeout(ctx, 8*time.Second)
	url := "wss" + strings.TrimPrefix(r.APIURL, "https") + "/runtime/v1/connect/" + r.ID
	c, resp, err := websocket.Dial(dial, url, &websocket.DialOptions{HTTPClient: client, HTTPHeader: http.Header{"Authorization": []string{"Bearer " + r.Connector}}, CompressionMode: websocket.CompressionDisabled})
	stopDial()
	if err != nil {
		if resp != nil {
			defer resp.Body.Close()
			return parseRetryAfter(resp.Header.Get("Retry-After"), time.Now())
		}
		return 0
	}
	connected.Store(true)
	defer connected.Store(false)
	defer c.CloseNow()
	c.SetReadLimit(runtimeBusinessLimit)
	stream, cancel := context.WithCancel(ctx)
	defer cancel()
	var workers sync.WaitGroup
	slots := make(chan struct{}, 4)
	defer func() { cancel(); workers.Wait() }()
	go func() {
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
			return 0
		}
		if time.Since(window) >= time.Second {
			window = time.Now()
			frames = 0
		}
		frames++
		kind, raw, err := c.Read(stream)
		if err != nil {
			return 0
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
			select {
			case slots <- struct{}{}:
				workers.Add(1)
				go func(raw []byte) {
					defer workers.Done()
					defer func() { <-slots }()
					receipt, err := handleRuntimeBusiness(stream, s, key, r, api, raw)
					if err != nil || receipt == nil {
						return
					}
					body, err := json.Marshal(receipt)
					if err != nil {
						return
					}
					write, stop := context.WithTimeout(stream, 2*time.Second)
					defer stop()
					_ = c.Write(write, websocket.MessageText, body)
				}(raw)
			default:
				// No unbounded goroutine or queue: the relay retains uncertainty.
				// A controller never interprets an absent receipt as safe to resend.
			}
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
			return 0
		}
		write, stop := context.WithTimeout(stream, 2*time.Second)
		err = c.Write(write, websocket.MessageText, body)
		stop()
		if err != nil {
			return 0
		}
	}
	return 0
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
