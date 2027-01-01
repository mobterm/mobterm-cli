package cli

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"
)

const workspaceCodexFrameLimit = 24 << 20

type workspaceCodex struct {
	*codexRPC
	events []workspaceCodexPacket
}

type workspaceCodexPacket struct {
	change json.RawMessage
	ID     json.RawMessage
	Method string
	Params json.RawMessage
	Result json.RawMessage
	Error  json.RawMessage
}

type workspaceThread struct {
	ID, SessionID, Path, Cwd, Preview, Name, Model, ParentThreadID string
	Originator, ReasoningEffort, ServiceTier                       string
	Source                                                         json.RawMessage
	Ephemeral                                                      bool
	CanAcceptDirectInput                                           *bool
	CreatedAt, UpdatedAt                                           int64
	Status                                                         struct {
		Type        string
		ActiveFlags []string
	}
}

type workspaceTurn struct {
	ID, Status             string
	StartedAt, CompletedAt int64
	Items                  []json.RawMessage
	Error                  struct{ Message string }
}

func openWorkspaceCodex(ctx context.Context) (*workspaceCodex, error) {
	home := embeddedCodexHome()
	if home == "" {
		return nil, errProviderUnavailable
	}
	c, err := dialCodexSocket(ctx, home, nil, true)
	if err != nil {
		return nil, err
	}
	c.frameLimit = workspaceCodexFrameLimit
	c.remainingRead = 64 << 20
	return &workspaceCodex{codexRPC: c}, nil
}

// Passive session discovery never starts Codex. Explicit turns and model
// catalog requests use separate authorization checks for a private child.
func startWorkspaceCodex(ctx context.Context, s Store, dir string) (*workspaceCodex, error) {
	l, ok := conversationLauncher(ctx, "codex")
	if !ok {
		return nil, errProviderUnavailable
	}
	return startWorkspaceCodexChild(ctx, s, dir, l)
}

func startWorkspaceCodexChild(ctx context.Context, s Store, dir string, l agentLaunch) (*workspaceCodex, error) {
	return launchWorkspaceCodexChild(ctx, s, dir, l, workspaceBeforeNative)
}

func launchWorkspaceCodexChild(ctx context.Context, s Store, dir string, l agentLaunch, beforeStart func(context.Context) error) (*workspaceCodex, error) {
	childIn, input, err := os.Pipe()
	if err != nil {
		return nil, errProviderUnavailable
	}
	defer childIn.Close()
	output, childOut, err := os.Pipe()
	if err != nil {
		input.Close()
		return nil, errProviderUnavailable
	}
	defer childOut.Close()
	run, cancel := context.WithCancel(ctx)
	cmd := exec.CommandContext(run, l.executable, append(l.args, "app-server", "--listen", "stdio://")...)
	cmd.Dir = dir
	cmd.Env = append(runtimeEnvironment(s), "PATH="+l.path, "PWD="+dir, "NO_COLOR=1")
	cmd.Stdin, cmd.Stdout = childIn, childOut
	if err := beforeStart(ctx); err != nil {
		cancel()
		input.Close()
		output.Close()
		return nil, err
	}
	if cmd.Start() != nil {
		cancel()
		input.Close()
		output.Close()
		return nil, errProviderUnavailable
	}
	c := &codexRPC{reader: bufio.NewReaderSize(output, workspaceCodexFrameLimit+1), frameLimit: workspaceCodexFrameLimit, remainingRead: 64 << 20,
		stdio: &codexStdio{cmd: cmd, cancel: cancel, input: input, output: output}}
	if _, err := c.initialize(ctx, nil); err != nil {
		return nil, errProviderUnavailable
	}
	if c.home == "" || c.home != embeddedCodexHome() {
		c.close()
		return nil, errProviderTarget
	}
	return &workspaceCodex{codexRPC: c}, nil
}

func (c *workspaceCodex) deadline(ctx context.Context, duration time.Duration) {
	deadline := time.Now().Add(duration)
	if at, ok := ctx.Deadline(); ok && at.Before(deadline) {
		deadline = at
	}
	if c.conn != nil {
		_ = c.conn.SetDeadline(deadline)
	} else {
		_ = c.stdio.output.SetReadDeadline(deadline)
		_ = c.stdio.input.SetWriteDeadline(deadline)
	}
}

func (c *workspaceCodex) current(ctx context.Context) bool {
	if ctx.Err() != nil || c.home != embeddedCodexHome() {
		return false
	}
	if c.stdio != nil {
		return true
	}
	return (codexRuntimeSource{Home: c.home, Socket: c.socket, UID: os.Geteuid(), PeerPID: c.peerPID, PeerBirth: c.peerBirth}).checkOwner(ctx) == nil
}

func (c *workspaceCodex) packet() (workspaceCodexPacket, error) {
	b, err := c.read()
	var p workspaceCodexPacket
	if err != nil {
		return p, err
	}
	if json.Unmarshal(b, &p) != nil {
		return p, errProviderTarget
	}
	return p, nil
}

// Commands may be interleaved with notifications and replayed server requests.
// A numeric server ID can equal our client ID. Match both method and direction.
func (c *workspaceCodex) call(ctx context.Context, method string, params any, result any) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	c.deadline(ctx, 5*time.Second)
	c.next++
	id := strconv.Itoa(c.next)
	payload, err := json.Marshal(map[string]any{"id": c.next, "method": method, "params": params})
	if err != nil {
		return errProviderInvalid
	}
	if _, err = c.writeFrame(1, payload); err != nil {
		return errProviderUnknown
	}
	for range 512 {
		p, err := c.packet()
		if err != nil {
			return err
		}
		if p.Method != "" {
			if len(c.events) >= 512 {
				return errProviderTarget
			}
			c.events = append(c.events, p)
			continue
		}
		if string(p.ID) != id || len(p.Error) > 0 || len(p.Result) == 0 {
			return errProviderTarget
		}
		if result != nil && json.Unmarshal(p.Result, result) != nil {
			return errProviderTarget
		}
		return nil
	}
	return errProviderTarget
}

func (c *workspaceCodex) thread(ctx context.Context, id string, resume bool) (workspaceThread, error) {
	var response struct {
		Thread             workspaceThread
		Model, ServiceTier string
	}
	method := "thread/read"
	params := map[string]any{"threadId": id}
	if resume {
		method = "thread/resume"
		params["excludeTurns"] = true
	}
	if err := c.call(ctx, method, params, &response); err != nil {
		return workspaceThread{}, err
	}
	if !response.Thread.root() || response.Thread.ID != id {
		return workspaceThread{}, errProviderTarget
	}
	if response.Thread.Model == "" {
		response.Thread.Model = response.Model
	}
	response.Thread.ServiceTier = response.ServiceTier
	return response.Thread, nil
}

func (t workspaceThread) root() bool {
	var source string
	return validConversationID("codex", t.ID) && t.SessionID == t.ID && !t.Ephemeral && t.ParentThreadID == "" &&
		json.Unmarshal(t.Source, &source) == nil && slices.Contains([]string{"cli", "vscode", "exec", "appServer"}, source) &&
		sessionDirectoryValid(t.Cwd) && filepath.IsAbs(t.Cwd)
}

func (t workspaceThread) currentRow(ctx context.Context, c *workspaceCodex) workspaceSession {
	var turn workspaceTurn
	if t.Status.Type == "active" && t.CanAcceptDirectInput != nil && *t.CanAcceptDirectInput {
		turn, _ = c.latest(ctx, t.ID)
	}
	return t.row(c, turn)
}

func (t workspaceThread) row(c *workspaceCodex, turn workspaceTurn) workspaceSession {
	name := codexPreview(t.Name)
	session := workspaceSession{Agent: "codex", Source: "external", NativeID: t.ID, Directory: t.Cwd, Storage: t.Path, Model: providerText(t.Model, 192),
		Updated: max(t.CreatedAt, t.UpdatedAt), Summary: cleanMessageSummary(codexPreview(t.Preview)), Title: providerTitle(name, t.Cwd), State: "unknown"}
	if workspaceModelName.MatchString(t.Model) && workspaceOptionID.MatchString(t.ReasoningEffort) {
		session.Options = &workspaceModelOptions{Effort: t.ReasoningEffort}
	}
	if name == "" {
		session.Title = providerTitle(session.Summary, t.Cwd)
	}
	if dir, ok := sessionDirectory(t.Cwd); ok {
		session.Directory = dir
	}
	project := conversationWorkspace(session.Directory)
	session.Binding = workspaceProviderBinding(session, project)
	// A live thread exposes seconds and a stable reply fence during streaming.
	// Use its bound regular transcript for same-second append evidence.
	if session.Storage != "" && session.Binding != "" {
		if fi, err := os.Lstat(session.Storage); err == nil && fi.Mode().IsRegular() {
			session.sample = &workspaceActivitySample{Stamp: fi.ModTime().UnixNano(), Size: fi.Size()}
		}
	}
	switch t.Status.Type {
	case "active":
		session.State = "working"
		session.Actions = []string{"interrupt"}
		if t.CanAcceptDirectInput != nil && *t.CanAcceptDirectInput && turn.Status == "inProgress" && nativeInteractionID(turn.ID) {
			session.Actions = append(session.Actions, "reply")
			session.TextOnly = true
		}
		for _, v := range t.Status.ActiveFlags {
			if v == "waitingOnUserInput" || v == "waitingOnApproval" {
				session.State = "waiting"
				session.Actions = []string{"interrupt", "respond"}
				session.TextOnly = false
				break
			}
		}
	case "idle":
		session.State = "idle"
		if t.CanAcceptDirectInput == nil || *t.CanAcceptDirectInput {
			session.Actions = []string{"reply"}
		}
	case "notLoaded":
		session.State = "stopped"
		session.Actions = []string{"resume"}
	}
	if session.Binding == "" || project == "" {
		session.Actions = nil
	}
	// Tool output changes updatedAt while a reply is being composed. Fence
	// queue submissions to the exact running turn instead of its clock.
	version := strconv.FormatInt(session.Updated, 10)
	if session.TextOnly {
		version = "turn/" + digest(turn.ID)
	}
	session.Revision = digest(fmt.Sprintf("%s/%s/%s/%s/%s", session.Binding, c.peerBirth, version, session.State, strings.Join(t.Status.ActiveFlags, ",")))
	return session
}

func (scan *workspaceProviderScan) discoverCodexWorkspace(ctx context.Context, files []workspaceSession) []workspaceSession {
	c, err := openWorkspaceCodex(ctx)
	if err != nil {
		// A thread without a bound transcript depends entirely on the
		// live socket. Its absence here cannot establish deletion.
		scan.skip("")
		return files
	}
	defer c.close()
	loaded := map[string]bool{}
	cursor := ""
	for range 4 {
		var page struct {
			Data       []string
			NextCursor string
		}
		params := map[string]any{"limit": 64}
		if cursor != "" {
			params["cursor"] = cursor
		}
		if c.call(ctx, "thread/loaded/list", params, &page) != nil {
			scan.incomplete = true
			return files
		}
		for _, id := range page.Data {
			if !validConversationID("codex", id) || loaded[id] {
				continue
			}
			loaded[id] = true
		}
		if page.NextCursor == "" || page.NextCursor == cursor {
			break
		}
		cursor = page.NextCursor
	}
	var rows []workspaceSession
	byBinding := make(map[string]workspacePreview, len(files))
	for _, f := range files {
		byBinding[f.Binding] = f.preview()
	}
	for id := range loaded {
		if ctx.Err() != nil {
			break
		}
		t, err := c.thread(ctx, id, false)
		if err != nil {
			scan.skip(id)
			continue
		}
		row := t.currentRow(ctx, c)
		if row.Binding != "" {
			row.setPreview(byBinding[row.Binding])
			rows = append(rows, row)
		} else {
			scan.skip(id)
		}
	}
	for _, file := range files {
		if !loaded[file.NativeID] {
			rows = append(rows, file)
		}
	}
	return rows
}

func (c *workspaceCodex) latest(ctx context.Context, thread string) (workspaceTurn, error) {
	var page struct{ Data []workspaceTurn }
	if c.call(ctx, "thread/turns/list", map[string]any{"threadId": thread, "limit": 1, "itemsView": "notLoaded", "sortDirection": "desc"}, &page) != nil ||
		len(page.Data) != 1 || !nativeInteractionID(page.Data[0].ID) {
		return workspaceTurn{}, errProviderTarget
	}
	return page.Data[0], nil
}

func (c *workspaceCodex) history(ctx context.Context, session workspaceSession, observation *codexObservation) ([]workspaceMessage, []workspaceRequest, error) {
	t, err := c.thread(ctx, session.NativeID, false)
	if err != nil || (session.Storage != "" && t.Path != session.Storage) || !workspaceBindingMatches(session, conversationWorkspace(session.Directory)) {
		return nil, nil, errProviderTarget
	}
	var turns []workspaceTurn
	cursor := ""
	for range 8 {
		params := map[string]any{"threadId": t.ID, "limit": 32, "sortDirection": "desc", "itemsView": "full", "deferImages": true}
		if cursor != "" {
			params["cursor"] = cursor
		}
		var page struct {
			Data       []workspaceTurn
			NextCursor string
		}
		if err = c.call(ctx, "thread/turns/list", params, &page); err != nil {
			return nil, nil, errProviderTarget
		}
		turns = append(turns, page.Data...)
		if page.NextCursor == "" || page.NextCursor == cursor || c.remainingRead < 32<<20 {
			break
		}
		cursor = page.NextCursor
	}
	slices.Reverse(turns)
	var latest workspaceTurn
	if len(turns) > 0 {
		latest = turns[len(turns)-1]
	}
	row := t.row(c, latest)
	if observation != nil && (t.Status.Type == "active" || t.Status.Type == "idle") {
		if row.Binding == session.Binding && row.Directory == session.Directory && row.Storage == session.Storage {
			observation.row = row
			observation.source = codexRuntimeSource{Home: c.home, Socket: c.socket, UID: os.Geteuid(), PeerPID: c.peerPID, PeerBirth: c.peerBirth, Transcript: t.Path}
		}
	}
	var messages []workspaceMessage
	stored := workspaceCodexStoredItems(ctx, session)
	images := 8
	for _, turn := range turns {
		start := len(messages)
		for _, item := range turn.Items {
			msg, refs := codexWorkspaceMessage(t.ID, turn.ID, item, turn.StartedAt)
			for _, ref := range refs {
				if images <= 0 || c.remainingRead < 24<<20 {
					break
				}
				images--
				if block, ok := c.image(ctx, t.ID, ref); ok {
					msg.Blocks = append(msg.Blocks, block)
				}
			}
			if len(msg.Blocks) > 0 {
				if observation != nil && observation.row.Binding != "" && (turn.CompletedAt == 0 || turn.CompletedAt > time.Now().Unix()-300) {
					observation.observe(msg)
				}
				messages = append(messages, projectCodexReplies(msg))
			}
		}
		if turn.Status == "failed" {
			if m := providerFailure(t.ID+"/"+turn.ID, turn.StartedAt, false, turn.Error.Message); m.ID != "" {
				messages = append(messages, m)
			}
		}
		extras := stored[turn.ID]
		if len(extras.tools) > 0 {
			messages = append(messages[:start], extras.mergeTools(messages[start:])...)
		}
		for _, m := range extras.images {
			if !workspaceImageIncluded(messages[start:], m) {
				messages = append(messages, m)
			}
		}
	}
	if t.Status.Type == "active" && len(turns) > 0 && row.State == "waiting" {
		pending, err := c.replay(ctx, t.ID, turns[len(turns)-1].ID)
		if err != nil {
			return messages, nil, nil
		}
		requests := make([]workspaceRequest, 0, len(pending))
		for _, p := range pending {
			requests = append(requests, p.request)
		}
		return messages, requests, nil
	}
	return messages, nil, nil
}

// Native requests are scoped to a particular connection. Resume only a
// verified, already loaded, waiting thread. Re-read the very same turn on
// submission and match the replayed request, including its complete body.
func (c *workspaceCodex) replay(ctx context.Context, thread, turn string) ([]workspacePending, error) {
	t, err := c.thread(ctx, thread, true)
	if err != nil || t.Status.Type != "active" {
		return nil, errProviderChanged
	}
	c.deadline(ctx, 650*time.Millisecond)
	var pending []workspacePending
	for range 128 {
		var p workspaceCodexPacket
		if len(c.events) > 0 {
			p = c.events[0]
			c.events = c.events[1:]
		} else {
			p, err = c.packet()
			if err != nil {
				var netErr net.Error
				if errors.As(err, &netErr) && netErr.Timeout() {
					break
				}
				return nil, errProviderChanged
			}
		}
		if p.Method == "serverRequest/resolved" {
			var params struct {
				ThreadID  string
				RequestID json.RawMessage
			}
			if json.Unmarshal(p.Params, &params) == nil && params.ThreadID == thread {
				pending = slices.DeleteFunc(pending, func(v workspacePending) bool { return string(v.rpcID) == string(params.RequestID) })
			}
		}
		if req, ok := c.pending(ctx, thread, turn, p); ok {
			pending = append(pending, req)
			c.deadline(ctx, 70*time.Millisecond)
		} else if p.Method == "item/fileChange/requestApproval" {
			c.deadline(ctx, 70*time.Millisecond)
		}
	}
	return pending, nil
}

func actExternalCodex(ctx context.Context, session workspaceSession, q workspaceRequestFrame) (workspaceProviderResult, error) {
	out := workspaceProviderResult{Session: session}
	c, err := openWorkspaceCodex(ctx)
	if err != nil {
		return out, errProviderUnavailable
	}
	defer c.close()
	t, err := c.thread(ctx, session.NativeID, false)
	if err != nil || t.Status.Type != "active" {
		return out, errProviderChanged
	}
	last, err := c.latest(ctx, t.ID)
	row := t.row(c, last)
	if err != nil || last.Status != "inProgress" || row.Binding != session.Binding || row.Revision != session.Revision || !c.current(ctx) {
		return out, errProviderChanged
	}
	switch q.Action {
	case "interrupt":
		if err := workspaceBeforeNative(ctx); err != nil {
			return out, err
		}
		if err = c.call(ctx, "turn/interrupt", map[string]string{"threadId": t.ID, "turnId": last.ID}, nil); err != nil {
			return out, errProviderUnknown
		}
	case "respond":
		if row.State != "waiting" {
			return out, errProviderChanged
		}
		pending, err := c.replay(ctx, t.ID, last.ID)
		if err != nil {
			return out, err
		}
		idx := slices.IndexFunc(pending, func(v workspacePending) bool { return v.request.ID == q.RequestID })
		if idx < 0 || !slices.Contains(pending[idx].request.Actions, q.Decision) {
			return out, errProviderChanged
		}
		reply, err := pending[idx].response(q)
		if err != nil {
			return out, err
		}
		latest, err := c.latest(ctx, t.ID)
		if err != nil || latest.ID != last.ID || latest.Status != "inProgress" || !c.current(ctx) {
			return out, errProviderChanged
		}
		for _, p := range c.events {
			if p.Method == "serverRequest/resolved" {
				return out, errProviderChanged
			}
		}
		data, _ := json.Marshal(reply)
		if err := workspaceBeforeNative(ctx); err != nil {
			return out, err
		}
		c.deadline(ctx, 2*time.Second)
		if err = c.write(1, data); err != nil {
			return out, errProviderUnknown
		}
		// resolved can also be broadcast for a different client's response.
		// The write only attests submission, not whose answer was consumed.
		c.deadline(ctx, 2*time.Second)
		for range 128 {
			p, err := c.packet()
			if err != nil {
				return out, errProviderUnknown
			}
			if p.Method != "serverRequest/resolved" {
				continue
			}
			var params struct {
				ThreadID  string
				RequestID json.RawMessage
			}
			if json.Unmarshal(p.Params, &params) == nil && params.ThreadID == t.ID && string(params.RequestID) == string(pending[idx].rpcID) {
				out.State = "accepted"
				return out, nil
			}
		}
		return out, errProviderUnknown
	default:
		return out, errProviderAction
	}
	out.State = "accepted"
	return out, nil
}
