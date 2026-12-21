package cli

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
	"unicode"
)

// This operation requires a trusted SSH exec and the matching local daemon.
// It is deliberately absent from the relay's capabilities and dispatch table.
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
}

type agentSessionReceipt struct {
	agentSessionID
	State     string   `json:"state"`
	Error     string   `json:"error,omitempty"`
	Agent     string   `json:"agent,omitempty"`
	Start     string   `json:"start_id,omitempty"`
	Directory string   `json:"directory,omitempty"`
	Locator   *Locator `json:"locator,omitempty"`
}

func (id agentSessionID) valid() bool {
	return id.V == 1 && validRuntimeOrigin(id.Origin) && opaqueID.MatchString(id.Installation) &&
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
	if op == "status" || reason == "outcome_unknown" {
		state = "unknown"
	}
	return agentSessionReceipt{agentSessionID: id, State: state, Error: reason}
}

// The two-byte negotiation is separate from the legacy passive and read-only
// status greetings. Never submit a frame to a daemon that did not acknowledge.
const agentSessionGreeting = 2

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
	var fields map[string]json.RawMessage
	if json.Unmarshal(raw, &fields) != nil {
		return q.failure(op, "invalid_request"), nil
	}
	for _, v := range fields {
		if string(v) == "null" || string(v) == `""` {
			return q.failure(op, "invalid_request"), nil
		}
	}
	if !q.valid(op) {
		return q.failure(op, "invalid_request"), nil
	}
	key := digest(q.Origin)
	r, err := readRuntimeRecord(s, key)
	if err != nil || r.Installation != q.Installation || r.APIURL != q.Origin || r.ManualStop {
		return q.failure(op, "runtime_unavailable"), nil
	}
	live, err := observeRuntime(s, key, r)
	if err != nil || live == nil {
		return q.failure(op, "runtime_unavailable"), nil
	}
	c, pid, err := dialRuntimePeer(runtimeSocket(r), codexSocketPeer)
	if err != nil {
		return q.failure(op, "runtime_unavailable"), nil
	}
	defer c.Close()
	if pid != live.PID || !sameQuickProcess(pid, live.Birth) {
		return q.failure(op, "runtime_unavailable"), nil
	}
	c.SetDeadline(time.Now().Add(2 * time.Second))
	if _, err = c.Write([]byte{agentSessionGreeting}); err != nil {
		return q.failure(op, "runtime_unavailable"), nil
	}
	var ok [1]byte
	if _, err = io.ReadFull(c, ok[:]); err != nil || ok[0] != agentSessionGreeting {
		return q.failure(op, "runtime_upgrade_required"), nil
	}
	if ctx.Err() != nil || !sameQuickProcess(pid, live.Birth) || !runtimeProcessImage(ctx, pid, r.Executable) {
		return q.failure(op, "runtime_upgrade_required"), nil
	}
	if deadline, ok := ctx.Deadline(); ok {
		c.SetDeadline(deadline)
	}
	unknown := q.failure(op, "outcome_unknown")
	if _, err = c.Write(interactionFrameBytes(agentSessionIPC{op, q})); err != nil || c.CloseWrite() != nil {
		return unknown, nil
	}
	reply, err := io.ReadAll(io.LimitReader(c, maxFrame+1))
	var result agentSessionReceipt
	if err != nil || len(reply) > maxFrame || interactionJSON(reply, &result) != nil || result.agentSessionID != q.agentSessionID {
		return unknown, nil
	}
	return result, nil
}

type agentSessionService struct {
	ctx     context.Context
	store   Store
	runtime runtimeRecord
	slots   chan struct{}
	jobs    sync.WaitGroup
}

func (srv *agentSessionService) drain() <-chan struct{} {
	done := make(chan struct{})
	go func() { srv.jobs.Wait(); close(done) }()
	return done
}

// Runtime liveness checks, control and shutdown remain independent of slow
// pair lookups or native session challenges.
func (srv *agentSessionService) accept(c *net.UnixConn, pid int) {
	select {
	case srv.slots <- struct{}{}:
	default:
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
		if _, err := c.Write([]byte{agentSessionGreeting}); err != nil {
			return
		}
		var frame agentSessionIPC
		if readStrictFrame(ctx, c, &frame, maxFrame+1024) != nil || !frame.Request.valid(frame.Operation) {
			return
		}
		api, release := newOwnedAPI()
		defer release()
		result := srv.execute(ctx, api, frame.Operation, frame.Request)
		c.SetWriteDeadline(time.Now().Add(time.Second))
		_ = json.NewEncoder(c).Encode(result)
	}()
}

func (srv *agentSessionService) authorized(ctx context.Context, q agentSessionRequest, p Pair) bool {
	if ctx.Err() != nil || os.Geteuid() == 0 || checkUninstallFence(srv.store) != nil {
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
