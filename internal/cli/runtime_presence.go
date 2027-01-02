package cli

import (
	"context"
	"encoding/json"
	"errors"
	"math/rand/v2"
	"net"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/coder/websocket"
)

const runtimePresenceLimit = 4096
const runtimeReadGrantHeader = "X-Mobterm-Read-Grant"
const runtimeReadGrantTimeHeader = "X-Mobterm-Read-Grant-Time"

// The outbound socket carries signed presence and separately authorized,
// end-to-end encrypted allowlisted business requests. No arbitrary commands.
func runtimeHTTPClient(s Store) *http.Client {
	return &http.Client{
		Transport:     endpointTransport{store: s, base: http.DefaultTransport},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
}

type runtimeRelayHealth struct {
	deliveryWake chan<- struct{}
	pairWake     chan<- struct{}
	retireWake   chan<- struct{}
	snapshotWake chan struct{}
	connected    atomic.Bool
	reason       atomic.Pointer[string]
	deadlines    [runtimeMaxSlots]atomic.Pointer[time.Time]
	metrics      runtimeTraffic
}

// The socket is shared by multiple Pairs. A refusal or disconnect can
// accelerate a status read but never authorizes a local change.
func (h *runtimeRelayHealth) checkRetirements() {
	select {
	case h.retireWake <- struct{}{}:
	default:
	}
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
	if busy == runtimeBusinessSlots {
		return "busy"
	}
	return "ready"
}

type runtimeRelayRetry struct {
	after      time.Duration
	refusal    string
	status     int
	opaqueAuth bool
	migrated   bool
}

// A matching grant permits a new dial only. The first dial may beat the
// controller's binding PUT. Only that race permits a pending enrollment.
// For opaque gateway denials require a previously confirmed local grant.
func runtimeBindingCommitted(ctx context.Context, s Store, key string, r runtimeRecord, api API, after time.Duration, confirmed bool) bool {
	for pairID, g := range r.Grants {
		if g.KeyDigest == "" || g.Confirmed != confirmed || g.OperationID == "" ||
			!confirmed && g.OperationID != r.LastOperation || !opaqueID.MatchString(pairID) {
			continue
		}
		current := func() bool {
			latest, err := readRuntimeRecord(s, key)
			active := latest.Grants[pairID]
			if err != nil || latest.ID != r.ID || latest.Epoch != r.Epoch || latest.Generation != r.Generation ||
				latest.ManualStop || latest.PendingRotation != nil || latest.Connector != r.Connector ||
				latest.CredentialGeneration != r.CredentialGeneration || latest.RelayConfirmation != r.RelayConfirmation ||
				active.KeyDigest != g.KeyDigest || active.Generation != g.Generation || active.OperationID != g.OperationID ||
				active.Confirmed != confirmed || !slices.Equal(active.Capabilities, g.Capabilities) {
				return false
			}
			p, err := replyPair(s, pairID)
			return err == nil && p.InstallationID == r.Installation && strings.TrimSuffix(p.APIURL, "/") == r.APIURL &&
				g.KeyDigest == digest(p.EncryptionKey) && ctx.Err() == nil
		}
		for {
			if !sleepRuntime(ctx, max(after, 10*time.Second)) {
				return false
			}
			after = 0
			if !current() {
				break
			}
			check, cancel := context.WithTimeout(ctx, 5*time.Second)
			grant, err := readRuntimeCloudGrant(check, api, r, pairID, "")
			cancel()
			if err == nil && grant.GrantGeneration == g.Generation && slices.Equal(grant.Capabilities, g.Capabilities) && current() {
				return true
			}
			var transient *runtimeReadFailure
			if !errors.As(err, &transient) || transient.opaqueAuth && !confirmed {
				// Losing this Pair cannot revoke another Pair's connector.
				break
			}
			after = max(transient.after, 30*time.Second)
		}
	}
	return false
}

func runRuntimePresence(ctx context.Context, s Store, key string, r runtimeRecord, health *runtimeRelayHealth) {
	api, closeIdle := s.ownedAPI()
	defer closeIdle()
	client := runtimeHTTPClient(s)
	client.Transport = api.Client.Transport
	backoff := time.Second
	authBackoff := 10 * time.Second
	seen := make(map[string]int64)
	for first := true; ctx.Err() == nil; first = false {
		reason := "reconnecting"
		health.reason.Store(&reason)
		start := time.Now()
		retry := runtimePresenceConnectionWithAPI(ctx, s, key, r, client, seen, health, api)
		if ctx.Err() != nil {
			return
		}
		if retry.migrated {
			backoff = time.Second
			continue
		}
		if retry.refusal != "" {
			// Never propagate a connector refusal into another Pair's grant.
			// Rotation can temporarily invalidate this particular credential.
			latest, err := readRuntimeRecord(s, key)
			if err == nil && latest.Connector == r.Connector && latest.Epoch == r.Epoch &&
				latest.CredentialGeneration == r.CredentialGeneration && latest.PendingRotation == nil {
				health.reason.Store(&retry.refusal)
				if first && retry.status == http.StatusUnauthorized && runtimeBindingCommitted(ctx, s, key, r, api, retry.after, false) {
					continue
				}
				if retry.opaqueAuth && runtimeBindingCommitted(ctx, s, key, latest, api, max(authBackoff, retry.after), true) {
					authBackoff = min(5*time.Minute, 2*authBackoff)
					continue
				}
				<-ctx.Done()
				return
			}
		}
		authBackoff = 10 * time.Second
		if time.Since(start) > time.Minute {
			backoff = time.Second
		}
		// A restarted connector can meet its previous half-open socket. Keep
		// checking for its release, always respecting the relay's Retry-After.
		if retry.status == http.StatusConflict && retry.after > 0 {
			backoff = min(backoff, 5*time.Second)
		}
		delay := max(retry.after, backoff/2+rand.N(backoff/2))
		if retry.after >= time.Minute {
			cooldown := "cooldown"
			health.reason.Store(&cooldown)
		}
		if retry.status == 0 && retry.after == 0 {
			if !waitRuntimeReconnect(ctx, delay, net.InterfaceAddrs) {
				return
			}
		} else if !sleepRuntime(ctx, delay) {
			return
		}
		backoff = min(20*time.Second, 2*backoff)
	}
}

// Only during a local network backoff, wake early when a usable address
// appears. This needs no external reachability probe or long-lived watcher.
// Recoveries without interface changes use the bounded timer.
func waitRuntimeReconnect(ctx context.Context, delay time.Duration, addrs func() ([]net.Addr, error)) bool {
	const interval = 2 * time.Second
	if delay <= interval {
		return sleepRuntime(ctx, delay)
	}
	end := time.Now().Add(delay)
	var previous map[string]bool
	for {
		list, err := addrs()
		if err != nil {
			return sleepRuntime(ctx, time.Until(end))
		}
		current := make(map[string]bool, len(list))
		for _, address := range list {
			network, ok := address.(*net.IPNet)
			if !ok || !network.IP.IsGlobalUnicast() {
				continue
			}
			if previous != nil && !previous[network.String()] {
				return ctx.Err() == nil
			}
			current[network.String()] = true
		}
		previous = current
		if remaining := time.Until(end); remaining <= interval {
			return sleepRuntime(ctx, remaining)
		}
		if !sleepRuntime(ctx, interval) {
			return false
		}
	}
}

// A connector requires all base protocols and the capacity echo on one authenticated stream.
// Check the complete response before announcing presence or starting workers.
var runtimeRelayProtocols = http.Header{
	quickStreamHeader:            {"1"},
	"X-Mobterm-Events":           {"3"},
	"X-Mobterm-Runtime-Watch":    {"1"},
	"X-Mobterm-Runtime-Snapshot": {"1"},
	"X-Mobterm-Heartbeat":        {"2"},
	"X-Mobterm-Business-Slots":   {strconv.Itoa(runtimeBusinessSlots)},
}

func runtimeRelayAccepted(resp *http.Response) bool {
	if resp == nil || resp.StatusCode != http.StatusSwitchingProtocols {
		return false
	}
	for key, values := range runtimeRelayProtocols {
		if !slices.Equal(resp.Header.Values(key), values) {
			return false
		}
	}
	return true
}

func runtimePresenceConnectionWithAPI(ctx context.Context, s Store, key string, r runtimeRecord, client *http.Client, seen map[string]int64, health *runtimeRelayHealth, api API) (result runtimeRelayRetry) {
	dial, stopDial := context.WithTimeout(ctx, 8*time.Second)
	url := "wss" + strings.TrimPrefix(r.APIURL, "https") + "/runtime/v1/connect/" + r.ID
	headers := runtimeRelayProtocols.Clone()
	// Optional. A relay without an echo still uses the ordinary grant GET.
	headers.Set(runtimeReadGrantHeader, "1")
	headers.Set("Authorization", "Bearer "+r.Connector)
	dialStarted := time.Now()
	c, resp, err := websocket.Dial(dial, url, &websocket.DialOptions{HTTPClient: client, HTTPHeader: headers, CompressionMode: websocket.CompressionDisabled})
	stopDial()
	if err != nil {
		if resp != nil {
			defer resp.Body.Close()
			retry := runtimeRelayRetry{status: resp.StatusCode, after: parseRetryAfter(resp.Header.Get("Retry-After"), time.Now())}
			switch resp.StatusCode {
			case http.StatusUnauthorized, http.StatusForbidden:
				health.checkRetirements()
				retry.refusal = "authorization_required"
				retry.opaqueAuth = runtimeRefusalCode(resp.Body) == ""
			case http.StatusBadRequest:
				if runtimeRefusalCode(resp.Body) == "unsupported_version" {
					retry.refusal = "protocol_rejected"
				}
			case http.StatusUpgradeRequired:
				retry.refusal = "protocol_rejected"
			}
			return retry
		}
		return runtimeRelayRetry{}
	}
	defer c.CloseNow()
	if !runtimeRelayAccepted(resp) {
		return runtimeRelayRetry{refusal: "protocol_rejected"}
	}
	readGrants := slices.Equal(resp.Header.Values(runtimeReadGrantHeader), []string{"1"})
	clock := runtimeGrantClock{}
	if stamps := resp.Header.Values(runtimeReadGrantTimeHeader); readGrants && len(stamps) == 1 {
		if ms, err := strconv.ParseInt(stamps[0], 10, 64); err == nil && ms > 0 && strconv.FormatInt(ms, 10) == stamps[0] {
			clock = runtimeGrantClock{dialStarted: dialStarted, relayStarted: time.UnixMilli(ms)}
		}
	}
	health.connected.Store(true)
	select {
	case health.deliveryWake <- struct{}{}:
	default:
	}
	select {
	case health.pairWake <- struct{}{}:
	default:
	}
	health.checkRetirements()
	c.SetReadLimit(runtimeQuickWireLimit)
	stream, cancel := context.WithCancel(ctx)
	defer cancel()
	writer := newRuntimeRelayWriter(stream, func(ctx context.Context, raw []byte) error {
		return c.Write(ctx, websocket.MessageText, raw)
	})
	var workers sync.WaitGroup
	workers.Go(func() {
		defer cancel()
		writer.run()
	})
	stream = context.WithValue(stream, runtimeJournalIndexKey{}, &runtimeJournalIndex{})
	stream = context.WithValue(stream, quickStreamContextKey{}, &runtimeQuickStreams{write: writer.optional})
	var migrated atomic.Bool
	directories := &runtimeDirectoryCache{}
	defer directories.close()
	stream = context.WithValue(stream, runtimeDirectoryCacheKey{}, directories)
	workspaces := newWorkspaceStreams(writer.optional, &health.metrics)
	stream = context.WithValue(stream, workspaceStreamKey{}, workspaces)
	var lanes runtimeLanes
	rejectSlots := make(chan struct{}, runtimeBusinessSlots)
	defer func() {
		health.connected.Store(false)
		if ctx.Err() == nil {
			health.checkRetirements()
		}
		cancel()
		workers.Wait()
		if migrated.Load() && result.after == 0 && result.refusal == "" {
			result = runtimeRelayRetry{migrated: true}
		}
	}()
	watches := make(chan runtimeWatch, runtimeWatchLimit)
	stream = context.WithValue(stream, runtimeWatchContextKey{}, runtimeWatchSink(watches))
	var route endpointStore
	var host string
	if e, ok := officialEndpoint(r.APIURL); ok && resp.Request != nil {
		route, host = endpointStore{s, e}, resp.Request.URL.Host
		route.observe(host, max(int64(1), time.Since(dialStarted).Milliseconds()), true)
		workers.Go(func() {
			defer cancel()
			migrated.Store(route.watchSocket(stream, host, health))
		})
	}
	workers.Go(func() { watchRuntimeChanges(stream, s, key, r, watches, writer.optional) })
	workers.Go(func() { publishRuntimeSnapshots(stream, s, key, r, health.snapshotWake, writer.optional) })
	pong := make(chan struct{}, 1)
	workers.Go(func() {
		defer cancel()
		runtimeKeepAlive(stream, writer, pong, func(ms int64) {
			if host != "" {
				route.observe(host, ms, true)
			}
		})
	})
	// The relay allows 16 pending challenges on this connection. Keep one
	// serial owner of the replay set without stalling the socket reader on
	// a local store transaction, a signature or a socket write.
	challenges := make(chan runtimePresenceChallenge, 16)
	workers.Go(func() {
		defer cancel()
		for {
			select {
			case <-stream.Done():
				return
			case q := <-challenges:
				receipt, err := answerRuntimePresence(stream, s, key, r, q, seen)
				if err != nil {
					continue
				}
				body, err := json.Marshal(receipt)
				if err != nil {
					return
				}
				write, stop := context.WithTimeout(stream, runtimeRelayReplyWait)
				_ = writer.send(write, runtimeControlWrite, body)
				stop()
			}
		}
	})
	// Apply backpressure before parsing or touching disk. Invalid input can
	// consume the bounded read budget, but one pair cannot disconnect peers.
	window := time.Now()
	frames := 0
	for stream.Err() == nil {
		if frames >= 4*runtimeBusinessSlots && !sleepRuntime(stream, max(0, time.Until(window.Add(time.Second)))) {
			return runtimeRelayRetry{}
		}
		if time.Since(window) >= time.Second {
			window = time.Now()
			frames = 0
		}
		frames++
		kind, raw, err := c.Read(stream)
		if err != nil {
			// A policy close can signal overload. It does not withdraw local grants.
			if websocket.CloseStatus(err) == websocket.StatusPolicyViolation {
				return runtimeRelayRetry{after: time.Minute}
			}
			if host != "" && stream.Err() == nil && websocket.CloseStatus(err) == -1 {
				route.observe(host, 0, true)
			}
			return runtimeRelayRetry{}
		}
		if kind != websocket.MessageText {
			continue
		}
		if string(raw) == `{"type":"pong"}` {
			select {
			case pong <- struct{}{}:
			default:
			}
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
		if messageType == "business_request" || messageType == "authorized_read" {
			request := stream
			if messageType == "authorized_read" {
				if !readGrants || len(raw) > runtimeBusinessLimit+256 {
					continue
				}
				grant, ok := clock.parseRuntimeReadGrant(fields, time.Now())
				if !ok {
					continue
				}
				raw = fields["request"]
				fields = nil
				if json.Unmarshal(raw, &fields) != nil {
					continue
				}
				request = context.WithValue(stream, runtimeReadGrantKey{}, grant)
			}
			// These fields are hints for scheduling only. Admission still checks
			// the authenticated envelope and inner operation before execution.
			var capability, operation string
			if json.Unmarshal(fields["capability"], &capability) != nil || json.Unmarshal(fields["operation"], &operation) != nil {
				continue
			}
			work := runtimeWorkFor(capability, operation)
			lane := lanes.try(work)
			if lane < 0 {
				health.metrics.overload.Add(1)
				select {
				case rejectSlots <- struct{}{}:
				default:
					// Only a peer exceeding the protocol's total in-flight bound
					// can saturate all refusal workers. Never block heartbeats.
					health.metrics.dropped.Add(1)
					continue
				}
			}
			var finishInspection func(bool)
			if lane >= 0 && capability == runtimeAgentWorkspace && operation == "inspect" {
				var pair string
				if json.Unmarshal(fields["pair_id"], &pair) == nil && opaqueID.MatchString(pair) {
					request, finishInspection = workspaces.begin(request, pair)
				}
			}
			workers.Add(1)
			go func() {
				defer workers.Done()
				start := time.Now()
				defer func() {
					health.metrics.handled.Add(1)
					health.metrics.handlingMicros.Add(uint64(time.Since(start).Microseconds()))
				}()
				var onAdmit func(time.Time)
				if lane < 0 {
					defer func() { <-rejectSlots }()
				} else {
					onAdmit = func(deadline time.Time) { health.watch(lane, deadline) }
					onAdmit(time.Now().Add(runtimeBusinessBudget))
					defer func() { health.deadlines[lane].Store(nil); lanes.release(lane) }()
				}
				sent := false
				if finishInspection != nil {
					defer func() { finishInspection(sent) }()
				}
				receipt, err := admitRuntimeBusiness(request, s, key, r, api, raw, lane < 0, onAdmit)
				if err != nil || receipt == nil {
					return
				}
				body, err := json.Marshal(receipt)
				if err != nil {
					return
				}
				priority := runtimeReplyWrite
				if work == runtimeControl {
					priority = runtimeControlWrite
				}
				write, stop := context.WithTimeout(stream, runtimeRelayReplyWait)
				defer stop()
				if lane >= 0 {
					deadline, _ := write.Deadline()
					health.watch(lane, deadline)
				}
				if writer.send(write, priority, body) == nil {
					sent = true
					health.metrics.receipts.Add(1)
				}
			}()
			continue
		}
		var challenge runtimePresenceChallenge
		if len(raw) > runtimePresenceLimit || decodeQuickResultObject(raw, &challenge) != nil {
			continue
		}
		select {
		case challenges <- challenge:
		default:
			health.metrics.dropped.Add(1)
		}
	}
	return runtimeRelayRetry{}
}

// A text heartbeat lets the relay notice a lost connector even
// when its platform still answers protocol pings. Only the socket reader
// consumes replies. A timeout cancels this stream and drains its workers.
func runtimeKeepAlive(ctx context.Context, writer *runtimeRelayWriter, pong <-chan struct{}, observe func(int64)) {
	tick := time.NewTicker(15 * time.Second)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
		ping, done := context.WithTimeout(ctx, runtimeRelayReplyWait)
		// Discard a duplicate left over from the previous interval.
		select {
		case <-pong:
		default:
		}
		err := writer.send(ping, runtimeHeartbeatWrite, []byte(`{"type":"ping"}`))
		done()
		if err == nil {
			// A preceding frame may have used much of the queue budget.
			// Measure the relay response from the completed ping write.
			started := time.Now()
			select {
			case <-ctx.Done():
				return
			case <-pong:
				observe(max(int64(1), time.Since(started).Milliseconds()))
			case <-time.After(8 * time.Second):
				err = context.DeadlineExceeded
			}
		}
		if err != nil {
			if ctx.Err() == nil {
				observe(0)
			}
			return
		}
	}
}

func answerRuntimePresence(ctx context.Context, s Store, key string, connected runtimeRecord, q runtimePresenceChallenge, seen map[string]int64) (runtimePresenceReceipt, error) {
	var out runtimePresenceReceipt
	if q.Type != "presence" || q.InstallationID != connected.Installation || q.RuntimeID != connected.ID || q.CredentialGeneration != connected.CredentialGeneration || !opaqueID.MatchString(q.PairID) {
		return out, errors.New("runtime_scope_mismatch")
	}
	verifyCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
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
