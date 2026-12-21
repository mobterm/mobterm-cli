package cli

import (
	"context"
	"encoding/json"
	"os"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

// Never consume a PID or pane name supplied by a client. A start receipt
// identifies one private pane. An event additionally identifies one native
// conversation in that pane, which may have changed without a PID change.
type sessionCloseTarget struct {
	process     sessionProcess
	locator     Locator
	codexThread string
	owner       navigationOwner
}

// SessionStart removes close authority for other threads on this terminal.
// SessionEnd removes it for the ended thread only. Keep notification history.
func retireCodexTerminal(ctx context.Context, s Store, l Locator, thread string, ended bool) error {
	// All plain shells share the installation-only sentinel. A lifecycle
	// hook in one shell may invalidate only that exact TUI process.
	var shell sessionProcess
	if installationOnly(l) {
		shell = codexTerminalProcess(ctx, os.Getppid(), 0)
		if !shell.valid() {
			return nil
		}
	}
	unlock, err := s.lockActivity(ctx, true)
	if err != nil {
		return err
	}
	defer unlock()
	if id, err := s.existingInstallation(); err != nil || id != l.InstallationID {
		return nil
	}
	db, err := loadRuns(s)
	if err != nil {
		return err
	}
	changed := false
	for k, r := range db.Runs {
		if r.CodexTerminal != nil && r.Agent == "codex" && (r.Session == thread) == ended &&
			(!installationOnly(l) || *r.CodexTerminal == shell) &&
			nativeTargetIdentity("", r.Locator) == nativeTargetIdentity("", l) {
			r.CodexTerminal = nil
			db.Runs[k] = r
			changed = true
		}
	}
	if changed {
		return saveRuns(s, db)
	}
	return nil
}

func currentSessionRun(s Store, p Pair, q agentSessionRequest) (StoredRun, delivery, bool) {
	d, err := boundRuntimeEvent(s, p, q.Event, q.Envelope)
	f := bodyIdentity{Pair: q.Pair, Event: q.Event, Envelope: q.Envelope}
	if err != nil || d.VisibleSession != q.Session || q.Start == "" && d.Expires <= time.Now().Unix() || !visibleSourceCurrent(s, f, q.Session) {
		return StoredRun{}, d, false
	}
	db, err := loadRuns(s)
	if err != nil {
		return StoredRun{}, d, false
	}
	head := db.Visible[q.Session]
	var found StoredRun
	for _, r := range db.Runs {
		installation := r.Locator.InstallationID
		if r.Agent == "codex" && r.CodexRuntime != nil && r.Locator == (Locator{}) {
			// Shared notifications carry the installation on the native
			// source. This identifies the refusal, never a process to signal.
			installation = r.CodexRuntime.Installation
		}
		if r.SourceOrder != head.RunOrder || r.Agent != q.Agent || r.LogicalSession == "" || r.ChildWait != nil ||
			audienceSession(p, r.LogicalSession) != q.Session || installation != q.Installation {
			continue
		}
		l := r.Locator
		if installationOnly(l) {
			l = Locator{}
		}
		wire, _ := json.Marshal(l)
		if digest(string(wire)) != d.LocatorHash || found.Agent != "" {
			return StoredRun{}, d, false
		}
		found = r
	}
	if found.Agent == "" {
		return StoredRun{}, d, false
	}
	// A new conversation may only have sent state updates so far.
	for _, r := range db.Runs {
		if r.SourceOrder <= found.SourceOrder || r.ChildWait != nil || r.LogicalSession == found.LogicalSession {
			continue
		}
		if found.CodexTerminal != nil && r.CodexTerminal != nil && *found.CodexTerminal == *r.CodexTerminal ||
			!installationOnly(found.Locator) && nativeTargetIdentity("", r.Locator) == nativeTargetIdentity("", found.Locator) {
			return StoredRun{}, d, false
		}
	}
	return found, d, true
}

// Called under the store lock before and again after the live native proof.
// Navigation is allowed to find a resumed TUI. Close may never follow it.
func closeTarget(s Store, p Pair, q agentSessionRequest, log agentSessionLog) (sessionCloseTarget, bool) {
	var target sessionCloseTarget
	if q.Start != "" {
		start, ok := log[q.Start]
		expected := q.agentSessionID
		expected.Operation = q.Start
		if !ok || start.agentSessionID != expected || start.State != "running" || start.Agent != q.Agent || start.Start != q.Start || start.Locator == nil {
			return target, false
		}
		target.process, target.locator = start.Target, *start.Locator
	}
	if q.Event == "" {
		return target, target.process.valid()
	}
	run, d, ok := currentSessionRun(s, p, q)
	if !ok || q.Start != "" && nativeTargetIdentity("", target.locator) != nativeTargetIdentity("", run.Locator) {
		return target, false
	}
	target.locator = run.Locator
	if q.Agent == "codex" {
		if !run.CodexRoot || run.CodexTerminal == nil || run.CodexRuntime != nil || !codexRolloutUUID.MatchString(run.Session) ||
			run.Locator.OccupantID == "" && !installationOnly(run.Locator) {
			return target, false
		}
		target.process, target.codexThread = *run.CodexTerminal, run.Session
	} else {
		if installationOnly(run.Locator) {
			if d.Reply == nil || d.Reply.Agent != q.Agent {
				return target, false
			}
			d.Navigation = run.ShellOwner
			if d.Navigation == nil {
				// Older observations only retained the foreground identity in
				// the original native reply registration.
				r, err := readReply(s, d.Reply.SourceID)
				if err != nil || r.Agent != q.Agent || r.LogicalSession != run.LogicalSession || r.Locator != run.Locator || r.Cursor != d.Reply.Cursor {
					return target, false
				}
				d.Navigation = &navigationOwner{Agent: r.Agent, PID: r.ParentPID, Birth: r.ParentBirth, Storage: r.NativeStorage}
			}
			cursor := replyRecord{LogicalSession: run.LogicalSession, Locator: run.Locator, Cursor: d.Reply.Cursor}
			if replyCursorReason(s, cursor) != "" || replySourceID(replyScope(q.Installation, run.LogicalSession),
				run.Run, run.Instance, d.Reply.Cursor, d.Navigation.Birth) != d.Reply.SourceID {
				return target, false
			}
		}
		owner, err := navigationCandidate(s, p, d)
		if err != nil || d.Navigation == nil || owner != *d.Navigation || owner.Agent != q.Agent || owner.Storage == "" {
			return target, false
		}
		target.process = sessionProcess{owner.PID, owner.Birth}
		target.owner = owner
	}
	return target, target.process.valid()
}

func (t sessionCloseTarget) verify(ctx context.Context, s Store, p Pair, q agentSessionRequest) bool {
	if !t.process.alive() || !nativeForeground(ctx, t.process.PID) {
		return false
	}
	if t.owner.Agent != "" {
		l, err := confirmNativeOwner(ctx, s, p, delivery{Navigation: &t.owner, VisibleSession: q.Session}, time.Now().Unix()+5, installationOnly(t.locator))
		if err != nil || nativeTargetIdentity("", l) != nativeTargetIdentity("", t.locator) {
			return false
		}
		if installationOnly(l) {
			return true
		}
	}
	if !installationOnly(t.locator) && approvalTarget(ctx, s, t.locator) != nil {
		return false
	}
	if t.codexThread != "" {
		known, tui := codexProcessRole(ctx, t.process.PID)
		if !known || !tui || codexRolloutOrigin(ctx, t.codexThread, t.process.PID) != codexOriginRoot {
			return false
		}
		if installationOnly(t.locator) {
			return true
		}
		var panePID int
		var err error
		switch t.locator.Backend {
		case "tmux":
			_, panePID, err = captureTmuxProof(ctx, q.Installation, t.locator.Namespace, t.locator.PaneID)
		case "herdr":
			socket, e := herdrSocket(t.locator.Namespace)
			if e != nil {
				return false
			}
			panePID, err = herdrShellPID(ctx, socket, t.locator.PaneID)
		}
		if err != nil || panePID <= 1 {
			return false
		}
		pane, e1 := unix.Getsid(panePID)
		host, e2 := unix.Getsid(t.process.PID)
		return e1 == nil && e2 == nil && pane == host
	}
	return !installationOnly(t.locator)
}

func (srv *agentSessionService) close(ctx context.Context, api API, p Pair, q agentSessionRequest, r *agentSessionRecord, consent sessionConsent) {
	s := srv.store
	r.State, r.Error = "failed", "target_unverified"
	unlock, err := s.lock(ctx)
	if err != nil {
		r.Error = "storage_unavailable"
		return
	}
	log, err := sessionLog(s, q.Installation)
	t, ok := closeTarget(s, p, q, log)
	if err == nil && !ok && q.Agent == "codex" && q.Event != "" && q.Start == "" {
		if run, _, current := currentSessionRun(s, p, q); current && run.CodexRuntime != nil {
			r.Error = "shared_codex"
		}
	}
	unlock()
	if err != nil || !ok {
		return
	}
	if t.process.gone() {
		r.State, r.Error, r.Target = "closed", "", t.process
		return
	}
	// On platforms with process handles this pins the original kernel object.
	proc, err := os.FindProcess(t.process.PID)
	if err != nil {
		return
	}
	defer proc.Release()
	if !t.verify(ctx, s, p, q) || refreshRuntimeBusinessGrant(ctx, s, api) != nil {
		return
	}
	unlock, err = s.lock(ctx)
	if err != nil {
		r.Error = "storage_unavailable"
		return
	}
	defer func() {
		if unlock != nil {
			unlock()
		}
	}()
	log, err = sessionLog(s, q.Installation)
	current, ok := closeTarget(s, p, q, log)
	if err != nil || !ok || current != t || !srv.authorized(ctx, q, p) || !consent.current(srv.store, p) || log[q.Operation].Request != r.Request || !nativeForeground(ctx, proc.Pid) {
		return
	}
	for _, prior := range log {
		if prior.Target == t.process && (prior.State == "closing" || prior.State == "unknown") {
			r.State, r.Error, r.Target = prior.State, prior.Error, t.process
			return
		}
	}
	claim := log[q.Operation]
	claim.Target = t.process
	log[q.Operation] = claim
	if log.save(s) != nil {
		r.Error = "storage_unavailable"
		return
	}
	// Positive PID only. Never kill a process group, tmux server or workspace.
	if ctx.Err() != nil || !t.process.alive() || proc.Signal(syscall.SIGTERM) != nil {
		return
	}
	r.State, r.Error, r.Target = "closing", "", t.process
	unlock()
	unlock = nil
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) && !r.Target.gone() && sleepRuntime(ctx, 40*time.Millisecond) {
	}
	if r.Target.gone() {
		if q.Start != "" {
			removeExitedSessionSocket(srv.runtime, log[q.Start])
		}
		r.State = "closed"
	}
}
