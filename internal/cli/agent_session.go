package cli

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode"
)

// Both transports terminate in the same account daemon and operation journal.
type agentSessionID struct {
	V            int    `json:"v"`
	Origin       string `json:"api_url"`
	Installation string `json:"installation_id"`
	Pair         string `json:"pair_id"`
	Operation    string `json:"operation_id"`
}

type agentSessionRequest struct {
	agentSessionID
	Agent     string `json:"agent,omitempty"`
	Directory string `json:"directory,omitempty"`
	Start     string `json:"start_id,omitempty"`
	Event     string `json:"event_id,omitempty"`
	Envelope  string `json:"envelope_digest,omitempty"`
	Session   string `json:"source_session,omitempty"`
	Text      string `json:"text,omitempty"`
	Previous  string `json:"previous_turn_id,omitempty"`
}

type agentSessionReceipt struct {
	agentSessionID
	State     string   `json:"state"`
	Error     string   `json:"error,omitempty"`
	Agent     string   `json:"agent,omitempty"`
	Start     string   `json:"start_id,omitempty"`
	Directory string   `json:"directory,omitempty"`
	Locator   *Locator `json:"locator,omitempty"`
	Answer    string   `json:"answer,omitempty"`
	Truncated bool     `json:"truncated,omitempty"`
}

func (id agentSessionID) valid() bool {
	return (id.V == 1 || id.V == 2) && validRuntimeOrigin(id.Origin) && opaqueID.MatchString(id.Installation) &&
		opaqueID.MatchString(id.Pair) && runtimeBusinessUUID(id.Operation)
}

func sessionDirectoryValid(path string) bool {
	if !(path == "~" || strings.HasPrefix(path, "~/") || filepath.IsAbs(path)) || len(path) > 4096 ||
		strings.IndexFunc(path, unicode.IsControl) >= 0 || strings.ContainsAny(path, "\u2028\u2029") || cleanTerminalText(path) != path {
		return false
	}
	for part := range strings.SplitSeq(path, "/") {
		if part == "." || part == ".." {
			return false
		}
	}
	return true
}

func (q agentSessionRequest) valid(op string) bool {
	if !q.agentSessionID.valid() {
		return false
	}
	if q.V == 2 {
		return q.validConversation(op)
	}
	if q.Text != "" || q.Previous != "" {
		return false
	}
	if op == "status" {
		return q == (agentSessionRequest{agentSessionID: q.agentSessionID})
	}
	if !interactionAgent(q.Agent) {
		return false
	}
	emptySource := q.Event == "" && q.Envelope == "" && q.Session == ""
	switch op {
	case "start":
		return sessionDirectoryValid(q.Directory) && q.Start == "" && emptySource
	case "close":
		managed := q.Start != "" && q.Start != q.Operation && runtimeBusinessUUID(q.Start)
		source := opaqueID.MatchString(q.Event) && bodyHashPattern.MatchString(q.Envelope) && bodyHashPattern.MatchString(q.Session)
		return q.Directory == "" && (managed || q.Start == "") && (source || managed && emptySource)
	}
	return false
}

func (id agentSessionID) failure(op, reason string) agentSessionReceipt {
	state := "failed"
	if op == "status" || op == "inspect" || reason == "outcome_unknown" {
		state = "unknown"
	}
	return agentSessionReceipt{agentSessionID: id, State: state, Error: reason}
}

// The two-byte negotiation is separate from the read-only status greeting.
// Never submit a frame to a daemon that did not acknowledge.
const (
	agentSessionBusy     byte = 0
	agentSessionGreeting byte = 2
	conversationGreeting byte = 3
)

func (q agentSessionRequest) greeting() byte {
	if q.V == 2 {
		return conversationGreeting
	}
	return agentSessionGreeting
}

type agentSessionIPC struct {
	Operation string              `json:"operation"`
	Request   agentSessionRequest `json:"request"`
}

func agentSessionCommand(ctx context.Context, s Store, op string, in io.Reader) (agentSessionReceipt, error) {
	var raw json.RawMessage
	var q agentSessionRequest
	if readStrictFrame(ctx, in, &raw, maxFrame) != nil || decodeQuickResultObject(raw, &q) != nil || !q.agentSessionID.valid() {
		return agentSessionReceipt{}, errors.New("invalid_request")
	}
	// All wire fields are nonempty when supplied. In particular, explicit
	// null or empty source fields must never downgrade a close to start-only.
	if !validSessionFields(raw) || !q.valid(op) {
		return q.failure(op, "invalid_request"), nil
	}
	c, reason := dialAgentService(ctx, s, q.agentSessionID, q.greeting())
	if reason != "" {
		if reason == "runtime_busy" {
			// Existing agent-session clients already recognize this
			// pre-submission capacity refusal on both protocol versions.
			reason = "session_busy"
		}
		return q.failure(op, reason), nil
	}
	defer c.Close()
	unknown := q.failure(op, "outcome_unknown")
	if _, err := c.Write(interactionFrameBytes(agentSessionIPC{op, q})); err != nil || c.CloseWrite() != nil {
		return unknown, nil
	}
	reply, err := io.ReadAll(io.LimitReader(c, sessionReceiptLimit+1))
	var result agentSessionReceipt
	if err != nil || len(reply) > sessionReceiptLimit || interactionJSON(reply, &result) != nil || result.agentSessionID != q.agentSessionID {
		return unknown, nil
	}
	return result, nil
}

// Pin the account daemon, its birth and the installed executable before
// sending a protocol frame on the verified SSH fallback.
func dialAgentService(ctx context.Context, s Store, q agentSessionID, greeting byte) (*net.UnixConn, string) {
	key := digest(q.Origin)
	r, err := readRuntimeRecord(s, key)
	if err != nil || r.Installation != q.Installation || r.APIURL != q.Origin || r.ManualStop {
		return nil, "runtime_unavailable"
	}
	live, err := observeRuntime(s, key, r)
	if err != nil || live == nil {
		return nil, "runtime_unavailable"
	}
	capability := runtimeSessionCapability
	if greeting == workspaceGreeting {
		capability = runtimeAgentWorkspace
	}
	if !slices.Contains(live.Business.Capabilities, capability) {
		return nil, "runtime_upgrade_required"
	}
	// Only retry the one-byte negotiation. No operation frame has been
	// written yet. Pin both attempts to the original verified process.
	for attempt := 0; ; attempt++ {
		if ctx.Err() != nil {
			return nil, "runtime_unavailable"
		}
		c, reason, retry := greetAgentService(ctx, r, live, greeting)
		if !retry || attempt > 0 || !sleepRuntime(ctx, 100*time.Millisecond) {
			return c, reason
		}
	}
}

func greetAgentService(ctx context.Context, r runtimeRecord, live *runtimeLive, greeting byte) (*net.UnixConn, string, bool) {
	c, pid, err := dialRuntimePeer(runtimeSocket(r), codexSocketPeer)
	if err != nil {
		return nil, "runtime_unavailable", false
	}
	ready := false
	defer func() {
		if !ready {
			_ = c.Close()
		}
	}()
	if pid != live.PID || !sameQuickProcess(pid, live.Birth) {
		return nil, "runtime_unavailable", false
	}
	deadline := time.Now().Add(2 * time.Second)
	if end, ok := ctx.Deadline(); ok && end.Before(deadline) {
		deadline = end
	}
	c.SetDeadline(deadline)
	if _, err = c.Write([]byte{greeting}); err != nil {
		return nil, "runtime_unavailable", true
	}
	var ok [1]byte
	if _, err = io.ReadFull(c, ok[:]); err != nil {
		return nil, "runtime_unavailable", true
	}
	if ctx.Err() != nil || !sameQuickProcess(pid, live.Birth) || !runtimeProcessImage(ctx, pid, r.Executable) {
		return nil, "runtime_unavailable", false
	}
	if ok[0] == agentSessionBusy {
		return nil, "runtime_busy", true
	}
	if ok[0] != greeting {
		return nil, "runtime_upgrade_required", false
	}
	if deadline, ok := ctx.Deadline(); ok {
		c.SetDeadline(deadline)
	}
	ready = true
	return c, "", false
}

type agentSessionService struct {
	board   workspaceController
	ctx     context.Context
	store   Store
	runtime runtimeRecord
	slots   chan struct{}
	load    runtimeLoad
	jobs    sync.WaitGroup
	turns   sync.Map // operation ID -> sessionProcess, until its final receipt is durable
}

func (srv *agentSessionService) drain() <-chan struct{} {
	done := make(chan struct{})
	go func() { srv.jobs.Wait(); close(done) }()
	return done
}

// Runtime liveness checks, control and shutdown remain independent of slow
// pair lookups or native session challenges.
func (srv *agentSessionService) accept(c *net.UnixConn, pid int, greeting byte) {
	select {
	case srv.slots <- struct{}{}:
	default:
		// The peer's UID was verified before reading the greeting. No
		// operation or private data crosses a rejected connection.
		_, _ = c.Write([]byte{agentSessionBusy})
		c.Close()
		return
	}
	srv.jobs.Add(1)
	go func() {
		defer srv.jobs.Done()
		defer func() { <-srv.slots }()
		defer c.Close()
		ctx, cancel := context.WithTimeout(srv.ctx, 14*time.Second)
		defer cancel()
		c.SetDeadline(time.Now().Add(3 * time.Second))
		if !runtimeProcessImage(ctx, pid, srv.runtime.Executable) {
			return
		}
		if _, err := c.Write([]byte{greeting}); err != nil {
			return
		}
		if greeting == workspaceGreeting {
			srv.serveWorkspace(ctx, c)
			return
		}
		var frame agentSessionIPC
		if readStrictFrame(ctx, c, &frame, 6*maxFrame+1024) != nil || frame.Request.greeting() != greeting || !frame.Request.valid(frame.Operation) {
			return
		}
		api, release := srv.store.ownedAPI()
		defer release()
		result := srv.execute(ctx, api, frame.Operation, frame.Request)
		c.SetWriteDeadline(time.Now().Add(time.Second))
		_ = json.NewEncoder(c).Encode(result)
	}()
}

func (srv *agentSessionService) authorized(ctx context.Context, q agentSessionRequest, p Pair) bool {
	if ctx.Err() != nil || os.Geteuid() == 0 || runtimeBusinessClaim(ctx, srv.store) != nil {
		return false
	}
	r, err := readRuntimeRecord(srv.store, digest(q.Origin))
	if err != nil || r.APIURL != q.Origin || r.Installation != q.Installation || r.ID != srv.runtime.ID || r.Epoch != srv.runtime.Epoch ||
		r.ServiceToken != srv.runtime.ServiceToken || r.ManualStop || r.Executable != srv.runtime.Executable {
		return false
	}
	current, err := replyPair(srv.store, q.Pair)
	return err == nil && current == p && current.SetupPacket.validate() == nil &&
		current.InstallationID == q.Installation && strings.TrimSuffix(current.APIURL, "/") == q.Origin
}

// The Runtime capability and SSH trust are transport authorities. Neither
// overrides an explicit disable on a migrated Pair. Keep the local snapshot
// through the final dispatch lock, including a concurrent policy migration.
type sessionConsent struct {
	local   localAccess
	expires int64
}

func verifySessionConsent(ctx context.Context, s Store, api API, p Pair) (sessionConsent, bool) {
	policies, err := readAccess(s)
	if err != nil || checkRemoteReplyPair(ctx, s, api, p) != nil {
		return sessionConsent{}, false
	}
	policy, unified := policies[p.PairID]
	if !unified {
		return sessionConsent{}, true
	}
	if !policy.grants(p, p.PairID, p.InstallationID) {
		return sessionConsent{}, false
	}
	head, err := accessCloudGrant(ctx, s, api, p, accessFrame{Operation: policy.Operation, Generation: &policy.Generation, PiGate: &policy.PiGate})
	return sessionConsent{policy, head.expires}, err == nil && head.notifications
}

func (c sessionConsent) current(s Store, p Pair) bool {
	policies, err := readAccess(s)
	return err == nil && policies[p.PairID] == c.local && (c.expires == 0 || c.expires > time.Now().Unix())
}
