package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

const (
	conversationFile    = "agent-conversations-v2.json"
	conversationLimit   = 16 << 20
	sessionReceiptLimit = 96 << 10
)

func (q agentSessionRequest) validConversation(op string) bool {
	if op == "status" || op == "inspect" {
		return q == (agentSessionRequest{agentSessionID: q.agentSessionID})
	}
	if !registeredAgent(q.Agent) {
		return false
	}
	if op != "close" && (len(q.Text) > 4096 || strings.TrimSpace(q.Text) == "" || cleanTerminalText(q.Text) != q.Text) {
		return false
	}
	empty := q.Event == "" && q.Envelope == "" && q.Session == ""
	switch op {
	case "start":
		return q.Start == "" && q.Previous == "" && empty && sessionDirectoryValid(q.Directory)
	case "reply", "close":
		return empty && q.Directory == "" && (op != "close" || q.Text == "") &&
			runtimeBusinessUUID(q.Start) && runtimeBusinessUUID(q.Previous) &&
			q.Start != q.Operation && q.Previous != q.Operation
	}
	return false
}

// Pin the original project across turns, including directory replacement.
func conversationWorkspace(path string) string {
	physical, ok := sessionDirectory(path)
	if !ok || physical != path {
		return ""
	}
	info, err := os.Stat(path)
	if err != nil || !info.IsDir() {
		return ""
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok || st.Ino == 0 {
		return ""
	}
	return digest(fmt.Sprintf("%s\x00%d:%d", path, st.Dev, st.Ino))
}

// No prompt, raw event stream or command line is stored. A Next link is the
// compare-and-set fence for both a reply and a close of this exact turn.
type conversationTurn struct {
	agentSessionReceipt
	Created   int64          `json:"created_at"`
	Binding   string         `json:"binding"`
	Request   string         `json:"request_digest"`
	Workspace string         `json:"workspace"`
	Native    string         `json:"native,omitempty"`
	Next      string         `json:"next,omitempty"`
	Target    sessionProcess `json:"target,omitzero"`
}
type conversationLog map[string]conversationTurn

func readConversations(s Store, installation string) (conversationLog, error) {
	log := conversationLog{}
	err := doctorReadJSON(filepath.Join(s.Dir, conversationFile), conversationLimit, &log)
	if errors.Is(err, os.ErrNotExist) {
		return log, nil
	}
	invalid := errors.New("storage_unavailable")
	if err != nil || log == nil || len(log) > 1024 {
		return nil, invalid
	}
	for id, r := range log {
		if id != r.Operation || !r.agentSessionID.valid() || r.V != 2 || r.Installation != installation ||
			r.Created <= 0 || !bodyHashPattern.MatchString(r.Binding) || !bodyHashPattern.MatchString(r.Request) ||
			!registeredAgent(r.Agent) || !runtimeBusinessUUID(r.Start) || r.Next != "" && !runtimeBusinessUUID(r.Next) ||
			r.Native != "" && !validConversationID(r.Agent, r.Native) || r.Locator != nil ||
			!sessionDirectoryValid(r.Directory) || !filepath.IsAbs(r.Directory) || !bodyHashPattern.MatchString(r.Workspace) {
			return nil, invalid
		}
		switch r.State {
		case "ready":
			if r.Native == "" || r.Answer == "" {
				return nil, invalid
			}
		case "working", "closing":
			if !r.Target.valid() {
				return nil, invalid
			}
		case "unknown", "failed", "closed", "turn_failed":
		default:
			return nil, invalid
		}
	}
	return log, nil
}

func (log conversationLog) save(s Store) error {
	raw, err := json.Marshal(log)
	if err != nil || len(log) > 1024 || len(raw) > conversationLimit {
		return errors.New("storage_unavailable")
	}
	return atomicWrite(filepath.Join(s.Dir, conversationFile), raw, 0600)
}

func (r conversationTurn) matches(p Pair, q agentSessionRequest) bool {
	return r.Installation == q.Installation && r.Origin == q.Origin && r.Pair == q.Pair &&
		r.Binding == accessBinding(p)
}

func (srv *agentSessionService) turnResult(r conversationTurn, op string) agentSessionReceipt {
	out := r.agentSessionReceipt
	// A recovery grant is only authority to check the original outcome.
	if op != "inspect" {
		out.Answer, out.Truncated = "", false
	}
	if r.State == "working" {
		// Wait can reap the child before the result parser finishes. Only
		// this live worker can still commit a receipt for that exact child.
		if target, ok := srv.turns.Load(r.Operation); ok && target == r.Target {
			return out
		}
	}
	if r.State == "working" || r.State == "closing" {
		if r.Target.gone() {
			if r.State == "closing" {
				out.State = "closed"
			} else {
				out.State, out.Error = "unknown", "outcome_unknown"
			}
		} else if !r.Target.alive() {
			out.State, out.Error = "unknown", "outcome_unknown"
		}
	}
	return out
}

func (srv *agentSessionService) conversation(ctx context.Context, api API, p Pair, op string, q agentSessionRequest) agentSessionReceipt {
	fail := func(code string) agentSessionReceipt { return q.failure(op, code) }
	s := srv.store
	read := op == "inspect" || op == "status"
	raw, _ := json.Marshal(q)
	hash := digest(op + "\n" + string(raw))
	// Check host and service consent independently of Runtime enrollment.
	var consent sessionConsent
	if op != "status" {
		var ok bool
		consent, ok = verifySessionConsent(ctx, s, api, p)
		if !ok {
			return fail("pair_unavailable")
		}
	}
	// A duplicated action can read only the original claim. In particular, it
	// cannot re-run the process after the daemon restarts or the phone roams.
	lookup := func(log conversationLog) (agentSessionReceipt, bool) {
		if r, ok := log[q.Operation]; ok {
			if !r.matches(p, q) || !read && r.Request != hash {
				return fail("operation_conflict"), true
			}
			return srv.turnResult(r, op), true
		}
		if read {
			return fail("operation_not_found"), true
		}
		return agentSessionReceipt{}, false
	}
	authorized := func() bool {
		if srv.ctx.Err() != nil || !srv.authorized(ctx, q, p) {
			return false
		}
		if op == "status" {
			return true
		}
		return consent.current(s, p)
	}
	if refreshRuntimeBusinessGrant(ctx, s, api) != nil {
		return fail("pair_unavailable")
	}
	unlock, err := s.lock(ctx)
	if err != nil {
		return fail("storage_unavailable")
	}
	if !authorized() {
		unlock()
		return fail("pair_unavailable")
	}
	log, err := readConversations(s, q.Installation)
	if err != nil {
		unlock()
		return fail("storage_unavailable")
	}
	outcome, done := lookup(log)
	unlock()
	if done {
		return outcome
	}
	var launch agentLaunch
	var dir, workspace string
	if op == "start" || op == "reply" {
		var ok bool
		launch, ok = conversationLauncher(ctx, q.Agent)
		if !ok {
			return fail("agent_unavailable")
		}
		if op == "start" {
			dir, ok = sessionDirectory(q.Directory)
			if ok {
				workspace = conversationWorkspace(dir)
			}
			if workspace == "" {
				return fail("directory_unavailable")
			}
		}
	}
	if op != "close" && refreshRuntimeBusinessGrant(ctx, s, api) != nil {
		return fail("pair_unavailable")
	}
	unlock, err = s.lock(ctx)
	if err != nil {
		return fail("storage_unavailable")
	}
	defer unlock()
	if !authorized() {
		return fail("pair_unavailable")
	}
	log, err = readConversations(s, q.Installation)
	if err != nil {
		return fail("storage_unavailable")
	}
	if out, done := lookup(log); done {
		return out
	}
	now := time.Now().Unix()
	active := 0
	for id, entry := range log {
		if (entry.State == "working" || entry.State == "closing") && !entry.Target.gone() {
			active++
			continue
		}
		if entry.Created <= now-outboxRetention && id != q.Previous {
			delete(log, id)
		}
	}
	if op != "close" && active >= 8 {
		return fail("session_busy")
	}
	r := conversationTurn{agentSessionReceipt: agentSessionReceipt{agentSessionID: q.agentSessionID, Start: q.Start, Agent: q.Agent,
		Directory: dir, State: "unknown", Error: "outcome_unknown"}, Binding: accessBinding(p), Created: now, Request: hash, Workspace: workspace}
	prev := log[q.Previous]
	if op == "start" {
		r.Start = q.Operation
	} else {
		if !prev.matches(p, q) || prev.Agent != q.Agent || prev.Start != q.Start || prev.Next != "" || workspaceOwnsConversation(s, q) ||
			(prev.State != "ready" && !(op == "close" && (prev.State == "working" || prev.State == "turn_failed"))) {
			return fail("target_unverified")
		}
		r.Directory, r.Workspace, r.Native = prev.Directory, prev.Workspace, prev.Native
		prev.Next = q.Operation
		log[q.Previous] = prev
	}
	if op != "close" {
		if conversationWorkspace(r.Directory) != r.Workspace {
			return fail("directory_unavailable")
		}
	}
	log[q.Operation] = r
	if log.save(s) != nil {
		return fail("storage_unavailable")
	}
	if op == "close" {
		r.State, r.Error = "closed", ""
		if prev.State == "working" && !prev.Target.gone() {
			r.State, r.Target = "closing", prev.Target
			log[r.Operation] = r
			if log.save(s) != nil {
				return fail("outcome_unknown")
			}
			proc, err := os.FindProcess(prev.Target.PID)
			if err != nil {
				return fail("outcome_unknown")
			}
			defer proc.Release()
			if !authorized() || !prev.Target.alive() || proc.Signal(syscall.SIGTERM) != nil {
				return fail("outcome_unknown")
			}
		}
		log[r.Operation] = r
		if log.save(s) != nil {
			return fail("outcome_unknown")
		}
		return srv.turnResult(r, op)
	}
	if !authorized() {
		return fail("outcome_unknown")
	}
	// Do not bind the model process to an HTTP or SSH request's lifetime.
	run, cancel := context.WithTimeout(srv.ctx, time.Hour)
	cmd := launch.conversationCommand(run, s, &r)
	out := &limitBuffer{limit: 16 << 20}
	cmd.Stdout = out
	pipe, err := cmd.StdinPipe()
	if err != nil || cmd.Start() != nil {
		cancel()
		if pipe != nil {
			pipe.Close()
		}
		r.State, r.Error = "failed", "agent_unavailable"
		if op == "reply" {
			prev.Next = ""
			log[q.Previous] = prev
		}
		log[r.Operation] = r
		if log.save(s) != nil {
			return fail("outcome_unknown")
		}
		return srv.turnResult(r, op)
	}
	birth, err := processIdentity(cmd.Process.Pid)
	r.Target = sessionProcess{cmd.Process.Pid, birth}
	r.State, r.Error = "working", ""
	log[r.Operation] = r
	if err != nil || !r.Target.valid() || log.save(s) != nil || !authorized() || conversationWorkspace(r.Directory) != r.Workspace {
		cancel()
		pipe.Close()
		_ = cmd.Wait()
		return fail("outcome_unknown")
	}
	srv.jobs.Add(1)
	srv.turns.Store(r.Operation, r.Target)
	go func() {
		defer srv.jobs.Done()
		defer srv.turns.Delete(r.Operation)
		defer cancel()
		_, writeErr := pipe.Write(conversationInput(q.Agent, q.Text))
		_ = pipe.Close()
		srv.completeTurn(r, cmd, out, writeErr)
	}()
	return r.agentSessionReceipt
}

func (srv *agentSessionService) completeTurn(r conversationTurn, cmd *exec.Cmd, out *limitBuffer, writeErr error) {
	err := cmd.Wait()
	var answer conversationOutput
	ok := false
	if err == nil && writeErr == nil && !out.exceeded {
		answer, ok = conversationAnswer(r.Agent, r.Native, out.Bytes())
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	unlock, err := srv.store.lock(ctx)
	if err != nil {
		return
	}
	defer unlock()
	log, err := readConversations(srv.store, r.Installation)
	current := log[r.Operation]
	if err != nil || current.Request != r.Request || current.Target != r.Target || checkUninstallFence(srv.store) != nil {
		return
	}
	current.State = "turn_failed"
	if current.Next != "" {
		current.State = "closed"
		close := log[current.Next]
		if close.State == "closing" {
			close.State = "closed"
			log[close.Operation] = close
		}
	} else if ok {
		current.State, current.Native, current.Answer, current.Truncated = "ready", answer.id, answer.text, answer.truncated
	}
	log[current.Operation] = current
	if log.save(srv.store) != nil && current.State == "ready" {
		current.State, current.Answer, current.Truncated = "turn_failed", "", false
		log[current.Operation] = current
		_ = log.save(srv.store)
	}
}
