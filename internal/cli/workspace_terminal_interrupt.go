package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"golang.org/x/sys/unix"
)

func (srv *agentSessionService) controlTerminalInterrupt(ctx context.Context, q workspaceRequestFrame, r *workspaceRow) workspaceReceipt {
	refused := q.result("failed", "target_unverified")
	gate, ok := ctx.Value(runtimeBusinessContextKey{}).(*runtimeBusinessGate)
	if !ok || r.Active != "" || r.Session.Source != "external" || slices.Contains(r.Session.Actions, "interrupt") {
		return refused
	}
	var owner sessionProcess
	remote := srv.locateWorkspaceTerminal(ctx, gate.Pair, q, r, &owner)
	if remote.Locator == nil || remote.Locator.Backend != "tmux" || remote.Shell != "" || !owner.alive() {
		return refused
	}
	l := *remote.Locator
	executable, _, err := workspaceTmux(srv.store)
	if err != nil {
		return refused
	}
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	if q.Action == "interrupt_terminal" {
		ctx = context.WithValue(ctx, workspaceReplyAgent{}, r.Session.Agent)
		if err := workspaceBeforeNative(ctx); err != nil {
			return q.result("failed", "authorization_changed")
		}
	}
	// Bind the same terminal session, live owner and running turn on both
	// reads. A completion while the confirmation is open retires the handle.
	sid, err := unix.Getsid(owner.PID)
	if err != nil || sid <= 1 {
		return refused
	}
	w := r.native()
	turn := workspaceTerminalTurn(srv.store, w, l)
	if turn == "" {
		return refused
	}
	tmux := workspaceQuery{V: 1, Executable: executable, Socket: l.Namespace}
	raw, err := tmux.run(ctx, "-N", "display-message", "-p", "-t", l.PaneID, "#{pane_current_command}")
	command := strings.TrimSpace(string(raw))
	if err != nil || !terminalAgentCommand(w.Agent, command) {
		return refused
	}
	condition := terminalInterruptCondition(l, sid, command)
	if condition == "" {
		return refused
	}
	target, _ := json.Marshal([]any{"workspace/terminal/1", q.Pair, q.SessionID, w.Binding, owner, turn, l, sid, command})
	id := digest(string(target))
	if q.Action == "terminal_interrupt_target" {
		out := q.result("completed", "")
		out.Tasks = []workspaceTaskControl{{ID: id, StopID: id, Title: "tmux · " + l.PaneID, Kind: "terminal", State: "working"}}
		return out
	}
	if q.Action != "interrupt_terminal" || q.TaskID != id || !currentTaskClaim(ctx, q, w) ||
		!nativeForeground(ctx, owner.PID) || !owner.alive() || ctx.Err() != nil {
		return refused
	}
	// if-shell -F only evaluates the format. All command arguments are
	// constants except a previously parsed numeric tmux pane handle. A lost
	// reply after a possible keypress cannot safely authorize another press.
	return sendTerminalEscape(ctx, tmux, q, l.PaneID, condition)
}

func sendTerminalEscape(ctx context.Context, tmux workspaceQuery, q workspaceRequestFrame, pane, condition string) workspaceReceipt {
	if !tmuxPane.MatchString(pane) || condition == "" || tmux.Socket == "" {
		return q.result("failed", "target_unverified")
	}
	out, err := tmux.run(ctx, "-N", "if-shell", "-F", "-t", pane, condition, "send-keys -t "+pane+" Escape ; display-message -p sent", "display-message -p changed")
	if err == nil {
		switch strings.TrimSpace(string(out)) {
		case "sent":
			return q.result("accepted", "")
		case "changed":
			return q.result("failed", "session_changed")
		}
	}
	return q.result("unknown", "outcome_unknown")
}

var terminalServerInstance = regexp.MustCompile(`^[0-9]+:[0-9]+:[0-9]+$`)
var terminalCommandName = regexp.MustCompile(`^[a-zA-Z0-9._-]{1,80}$`)

func terminalAgentCommand(agent, name string) bool {
	if !terminalCommandName.MatchString(name) {
		return false
	}
	switch agent {
	case "codex":
		return codexShortExecutable(name)
	case "pi", "claude", "opencode":
		return name == agent || name == "node" || name == "bun"
	}
	return false
}

// Synchronization could deliver an input to several panes. Pane modes can
// consume Escape as a UI instruction. Missing format variables must fail.
func terminalInterruptCondition(l Locator, sid int, command string) string {
	if l.Backend != "tmux" || l.validate() != nil || !strongTmuxOccupant.MatchString(l.OccupantID) ||
		!terminalServerInstance.MatchString(l.ServerIdentity) || sid <= 1 || !terminalCommandName.MatchString(command) {
		return ""
	}
	checks := [][2]string{
		{"#{pid}:#{start_time}:#{session_created}", l.ServerIdentity},
		{"#{session_id}", l.WorkspaceID}, {"#{window_id}", l.ViewID}, {"#{pane_id}", l.PaneID},
		{"#{pane_pid}", strconv.Itoa(sid)}, {"#{pane_current_command}", command},
		{"#{synchronize-panes}", "0"}, {"#{pane_in_mode}", "0"}, {"#{pane_dead}", "0"}, {"#{pane_input_off}", "0"},
	}
	cond := "1"
	for _, check := range checks {
		cond = "#{&&:" + cond + ",#{==:" + check[0] + "," + check[1] + "}}"
	}
	return cond
}

func workspaceTerminalTurn(s Store, w workspaceSession, l Locator) string {
	if w.Agent == "codex" {
		f, fi, err := workspaceNativeLog(w.Agent, w.Storage)
		if err != nil {
			return ""
		}
		defer f.Close()
		raw, _, err := workspaceReadTail(f, fi)
		if err != nil || !workspaceBindingMatches(w, conversationWorkspace(w.Directory)) {
			return ""
		}
		return terminalCodexTurn(raw, w.NativeID)
	}
	db, err := loadRuns(s)
	_, logical := workspaceNativeOwner(w)
	if err != nil || logical == "" {
		return ""
	}
	scope := replyScope(l.InstallationID, logical)
	head := db.ReplyHeads[scope]
	if head.Run == "" || head.Cursor == "" || head.Until <= time.Now().Unix() || head.Request != "" ||
		head.SessionHint != digest(w.Agent+"\x00"+w.NativeID) || db.retiredReplyScope(scope) {
		return ""
	}
	key := activityInstanceKey(w.Agent, w.NativeID, head.Instance, logical, l)
	run, ok := db.Runs[digest(key+"\x00"+head.Run)]
	if !ok || db.Current[key] != head.Run || run.Agent != w.Agent || run.Session != w.NativeID || run.LogicalSession != logical || run.Run != head.Run ||
		run.ChildWait != nil || len(run.Requests) > 0 || nativeTargetIdentity("", run.Locator) != nativeTargetIdentity("", l) ||
		!slices.Contains([]string{"running", "tool_running", "tool_pending"}, run.State) {
		return ""
	}
	return key + "/" + run.Run
}

func terminalCodexTurn(raw []byte, thread string) string {
	if len(raw) == 0 || raw[len(raw)-1] != '\n' {
		return ""
	}
	var active string
	for line := range bytes.Lines(raw) {
		if !bytes.Contains(line, []byte(`"event_msg"`)) {
			continue
		}
		var event struct {
			Type    string
			Payload struct {
				Type   string
				Thread string `json:"thread_id"`
				Turn   string `json:"turn_id"`
			}
		}
		if json.Unmarshal(line, &event) != nil {
			return ""
		}
		p := event.Payload
		if event.Type != "event_msg" || p.Thread != "" && p.Thread != thread {
			continue
		}
		switch p.Type {
		case "task_started", "turn_started":
			if !nativeInteractionID(p.Turn) {
				return ""
			}
			active = p.Turn
		case "task_complete", "turn_complete", "turn_aborted", "turn_completed", "shutdown_complete":
			active = ""
		}
	}
	return active
}
