package cli

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"os"
	"regexp"
	"slices"
	"strings"
	"time"
)

const (
	workspaceGreeting       byte = 4
	workspaceFrameLimit          = 96 << 10
	workspaceFileFrameLimit      = 384 << 10
	workspaceTextLimit           = 16 << 10
)

func workspaceWireLimit(op string, reply bool) int {
	if op == "upload" && !reply || op == "download" && reply {
		return workspaceFileFrameLimit
	}
	return workspaceFrameLimit
}

type workspaceReceipt struct {
	windowBusy bool
	Tasks      []workspaceTaskControl `json:"tasks,omitempty"`

	QueueItems         []workspaceQueueItem    `json:"queue_items,omitempty"`
	TerminalResolution *terminalResolution     `json:"terminal_resolution,omitempty"`
	DirectoryMode      string                  `json:"directory_mode,omitempty"`
	Stream             bool                    `json:"stream,omitempty"`
	FrameSequence      int                     `json:"frame_sequence,omitempty"`
	BlobHeader         string                  `json:"blob_header,omitempty"`
	BufferedOffsets    []int64                 `json:"buffered_offsets,omitempty"`
	SourceSHA256       string                  `json:"source_sha256,omitempty"`
	ClaimFound         bool                    `json:"claim_found,omitempty"`
	NextRequestCursor  string                  `json:"next_request_cursor,omitempty"`
	DirectoryDigest    string                  `json:"directory_digest,omitempty"`
	DirectoryBase      string                  `json:"directory_base,omitempty"`
	DirectoryWindow    *int                    `json:"directory_window,omitempty"`
	RemovedIDs         []string                `json:"removed_ids,omitempty"`
	ActivityBase       string                  `json:"activity_base,omitempty"`
	ActivityRemovedIDs []string                `json:"activity_removed_ids,omitempty"`
	ActivityDigest     string                  `json:"activity_digest,omitempty"`
	Activities         *[]workspaceActivityRow `json:"activities,omitempty"`
	RunningCount       *int                    `json:"running_count,omitempty"`
	AttentionCount     *int                    `json:"attention_count,omitempty"`
	*WorkspaceWatermark
	BaseSequence *int64 `json:"base_sequence,omitempty"`
	Delta        bool   `json:"delta,omitempty"`
	agentSessionID
	State           string                 `json:"state"`
	Error           string                 `json:"error,omitempty"`
	Session         *workspaceSession      `json:"session,omitempty"`
	NativeID        string                 `json:"native_id,omitempty"`
	ReferenceText   string                 `json:"reference_text,omitempty"`
	ReferenceRecent string                 `json:"reference_recent,omitempty"`
	Locator         *Locator               `json:"locator,omitempty"`
	Shell           string                 `json:"shell,omitempty"`
	Sessions        []workspaceSession     `json:"sessions,omitempty"`
	Messages        []workspaceMessage     `json:"messages,omitempty"`
	Requests        []workspaceRequest     `json:"requests,omitempty"`
	Followups       []workspaceRequest     `json:"followups,omitempty"`
	Next            string                 `json:"next_cursor,omitempty"`
	Catalog         []workspaceModelChoice `json:"catalog,omitempty"`
	Providers       []workspaceProvider    `json:"providers,omitempty"`
	AttachmentID    string                 `json:"attachment_id,omitempty"`
	Offset          int64                  `json:"offset"`
	Bytes           int64                  `json:"bytes,omitempty"`
	Name            string                 `json:"name,omitempty"`
	MIME            string                 `json:"mime,omitempty"`
	Data            string                 `json:"data,omitempty"`
	Project         json.RawMessage        `json:"project,omitempty"`
}

type workspaceProvider struct {
	Agent     string   `json:"agent"`
	Available bool     `json:"available"`
	Version   string   `json:"version,omitempty"`
	Models    []string `json:"models,omitempty"`
}

func (q workspaceRequestFrame) result(state, reason string) workspaceReceipt {
	return workspaceReceipt{agentSessionID: q.agentSessionID, State: state, Error: reason}
}

// A failure before finding the original claim says nothing about the
// outcome of that operation.
func (q workspaceRequestFrame) lookupFailure(op, reason string) workspaceReceipt {
	if op == "status" {
		return q.result("unknown", reason)
	}
	return q.result("failed", reason)
}

func workspaceMessageID(v string) bool {
	return bodyHashPattern.MatchString(v) || runtimeBusinessUUID(v)
}

var workspaceModelName = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._:/+-]{0,191}$`)

func parseAgentWorkspace(raw []byte, op string) (workspaceRequestFrame, error) {
	var q workspaceRequestFrame
	var fields map[string]json.RawMessage
	invalid := errors.New("invalid_request")
	if len(raw) > workspaceWireLimit(op, false) || decodeQuickResultObject(raw, &q) != nil || q.V != 1 || !q.agentSessionID.valid() || json.Unmarshal(raw, &fields) != nil {
		return q, invalid
	}
	for _, name := range []string{"v", "api_url", "installation_id", "pair_id", "operation_id"} {
		delete(fields, name)
	}
	if op == "status" {
		if len(fields) != 0 {
			return q, invalid
		}
		return q, nil
	}
	delete(fields, "action")
	if q.Limit < 0 || q.Limit > 100 || q.Offset < 0 || q.Offset > workspaceFileLimit || len(q.Cursor) > 256 ||
		q.Model != "" && !workspaceModelName.MatchString(q.Model) || len(q.Text) > workspaceTextLimit || cleanTerminalText(q.Text) != q.Text ||
		q.Agent != "" && !registeredAgent(q.Agent) || q.Directory != "" && !sessionDirectoryValid(q.Directory) || len(q.Attachments) > 4 {
		return q, invalid
	}
	for _, id := range q.Attachments {
		if !runtimeBusinessUUID(id) {
			return q, invalid
		}
	}
	required := "send"
	session, turn := true, false
	var keys []string
	switch q.Action {
	case "list", "history":
		required, session = "inspect", q.Action == "history"
		keys = []string{"limit", "cursor"}
		if q.Action == "list" {
			if len(q.Query) > 512 || cleanTerminalText(q.Query) != q.Query {
				return q, invalid
			}
			keys = append(keys, "query")
			if _, window := fields["directory_window"]; window {
				if q.DirectoryWindow < 1 || q.DirectoryWindow > workspaceSessionCount || q.Query != "" ||
					q.Cursor != "" || q.DirectoryMode == "picker" {
					return q, invalid
				}
				keys = append(keys, "directory_window", "after_digest")
				if _, after := fields["after_digest"]; after && !bodyHashPattern.MatchString(q.AfterDigest) {
					return q, invalid
				}
			}
			if _, present := fields["directory_mode"]; present {
				switch {
				case q.DirectoryMode == "picker" && !q.Stream,
					q.DirectoryMode == "ambient" && q.Query == "",
					q.DirectoryMode == "live" && (q.Stream || q.DirectoryWindow > 0) && q.Query == "":
				default:
					return q, invalid
				}
				keys = append(keys, "directory_mode")
			}
		} else if _, present := fields["request_cursor"]; present {
			if !bodyHashPattern.MatchString(q.RequestCursor) {
				return q, invalid
			}
			keys = []string{"request_cursor"}
		} else if _, present := fields["after_epoch"]; present || q.AfterSequence != nil {
			if _, paging := fields["cursor"]; paging || !runtimeBusinessUUID(q.AfterEpoch) ||
				q.AfterSequence == nil || *q.AfterSequence < 0 || *q.AfterSequence > 1<<53-1 {
				return q, invalid
			}
			keys = []string{"limit", "after_epoch", "after_sequence"}
		}
		if _, wantsStream := fields["stream"]; wantsStream {
			if _, paging := fields["cursor"]; !q.Stream || q.Query != "" || paging || q.RequestCursor != "" {
				return q, invalid
			}
			keys = append(keys, "stream")
		}
	case "activity_index":
		required, session = "inspect", false
		keys = []string{"cursor", "limit"}
		if q.Cursor != "" && !bodyHashPattern.MatchString(q.Cursor) {
			return q, invalid
		}
	case "models":
		required, session = "inspect", false
		keys = []string{"agent", "cursor"}
		if q.Agent == "" || q.Cursor != "" && !bodyHashPattern.MatchString(q.Cursor) {
			return q, invalid
		}
	case "providers":
		required, session = "inspect", false
	case "task_list", "terminal_interrupt_target", "task_history", "stop_task", "interrupt_terminal":
		if !bodyHashPattern.MatchString(q.Revision) {
			return q, invalid
		}
		if q.Action != "stop_task" && q.Action != "interrupt_terminal" {
			required = "inspect"
		}
		if q.Action != "task_list" && q.Action != "terminal_interrupt_target" {
			if !bodyHashPattern.MatchString(q.TaskID) {
				return q, invalid
			}
			keys = []string{"task_id"}
		}
	case "terminal_resolve":
		required = "inspect"
		keys = []string{"fresh"}
	case "session_reference":
		required = "inspect"
		if _, present := fields["revision"]; present && !bodyHashPattern.MatchString(q.Revision) {
			return q, invalid
		}
	case "terminal":
		required = "inspect"
	case "resolve":
		required, session = "inspect", false
		keys = []string{"agent", "notification_session"}
		if q.Agent == "" || !bodyHashPattern.MatchString(q.NotificationSession) {
			return q, invalid
		}
	case "upload_status":
		required, session = "inspect", false
		if !runtimeBusinessUUID(q.AttachmentID) || !bodyHashPattern.MatchString(q.SourceSHA256) {
			return q, invalid
		}
		keys = []string{"attachment_id", "source_sha256"}
	case "attachment":
		required = "download"
		if !bodyHashPattern.MatchString(q.AttachmentID) {
			return q, invalid
		}
		keys = []string{"attachment_id", "offset"}
	case "project", "search", "file", "diff", "preview", "service", "worktree":
		if q.Action != "worktree" {
			required = "inspect"
		}
		session = q.Action != "project" || q.SessionID != ""
		if len(q.Project) > 0 && q.Project[0] != '{' {
			return q, invalid
		}
		keys = []string{"project"}
	case "create", "fork", "handoff", "reply", "resume", "queue":
		turn, session = true, q.Action != "create"
		if _, hasRequest := fields["request_id"]; hasRequest {
			if q.Action != "reply" && q.Action != "queue" && q.Action != "resume" ||
				!bodyHashPattern.MatchString(q.RequestID) || len(q.Answers) < 1 || len(q.Answers) > 64 {
				return q, invalid
			}
			keys, turn = []string{"request_id", "answers"}, false
			break
		}
		keys = []string{"text", "attachments", "model", "options"}
		if raw, ok := fields["options"]; ok && (q.Model == "" || !validWorkspaceOptions(raw)) {
			return q, invalid
		}
		if q.Action == "create" || q.Action == "fork" || q.Action == "handoff" {
			if q.Agent == "" && q.Action != "fork" || q.Action == "create" && q.Directory == "" {
				return q, invalid
			}
			keys = append(keys, "directory", "agent")
			if q.Action != "create" {
				if _, present := fields["through_message_id"]; present && !workspaceMessageID(q.Through) {
					return q, invalid
				}
				keys = append(keys, "through_message_id")
			}
		}
	case "native_fork", "edit_retry", "rewind", "rewind_files":
		if !workspaceMessageID(q.Through) {
			return q, invalid
		}
		keys = []string{"through_message_id"}
		if q.Action == "edit_retry" {
			turn = true
			keys = append(keys, "text")
		}
	case "respond":
		if q.RequestID == "" || len(q.RequestID) > 512 || q.Decision == "" || len(q.Decision) > 64 {
			return q, invalid
		}
		keys = []string{"request_id", "decision", "answers"}
	case "queue_list":
		required = "inspect"
		keys = []string{"cursor"}
		if q.Cursor != "" && !bodyHashPattern.MatchString(q.Cursor) {
			return q, invalid
		}
		if _, exists := fields["revision"]; exists && !bodyHashPattern.MatchString(q.Revision) {
			return q, invalid
		}
	case "queue_edit", "queue_remove", "queue_move", "queue_now":
		if !runtimeBusinessUUID(q.QueueID) {
			return q, invalid
		}
		keys = []string{"queue_id"}
		if q.Action == "queue_move" {
			if q.QueueIndex == nil || *q.QueueIndex < 0 || *q.QueueIndex >= workspaceQueueLimit {
				return q, invalid
			}
			keys = append(keys, "queue_index")
		}
		if q.Action == "queue_edit" {
			turn = true
			keys = append(keys, "text")
		}
	case "steer", "interrupt_send":
		turn = true
		keys = []string{"text"}
	case "interrupt", "close", "interrupt_hold", "queue_pause", "queue_resume":
	case "rename":
		if strings.TrimSpace(q.Title) == "" || len(q.Title) > 512 || cleanTerminalText(q.Title) != q.Title {
			return q, invalid
		}
		keys = []string{"title"}
	case "pin", "mute", "read", "archive":
		if q.Enabled == nil {
			return q, invalid
		}
		keys = []string{"enabled"}
	case "upload":
		required, session = "upload", false
		if !bodyHashPattern.MatchString(q.SourceSHA256) || !runtimeBusinessUUID(q.AttachmentID) || q.Bytes < 1 || q.Bytes > workspaceFileLimit || q.Data == "" || q.Name == "" || q.MIME == "" {
			return q, invalid
		}
		keys = []string{"attachment_id", "bytes", "name", "mime", "offset", "data", "source_sha256"}
	default:
		return q, invalid
	}
	if op != required || turn && strings.TrimSpace(q.Text) == "" {
		return q, invalid
	}
	if session {
		if !bodyHashPattern.MatchString(q.SessionID) {
			return q, invalid
		}
		keys = append(keys, "session_id", "revision")
		if op == "send" && !bodyHashPattern.MatchString(q.Revision) {
			return q, invalid
		}
	}
	for key, v := range fields {
		if !slices.Contains(keys, key) || string(v) == "null" {
			return q, invalid
		}
	}
	return q, nil
}

// A verified SSH command forwards a bounded frame to the identical daemon.
// Only terminal inspection can also run against an existing index while the
// service is absent. Both paths need a confirmed workspace enrollment.
type workspaceIPC struct {
	Operation string          `json:"operation"`
	Request   json.RawMessage `json:"request"`
}

func agentWorkspaceCommand(ctx context.Context, s Store, op string, in io.Reader) (workspaceReceipt, error) {
	var raw json.RawMessage
	if readStrictFrame(ctx, in, &raw, uint32(workspaceWireLimit(op, false))) != nil {
		return workspaceReceipt{}, errors.New("invalid_request")
	}
	q, err := parseAgentWorkspace(raw, op)
	if err != nil {
		return workspaceReceipt{}, err
	}
	c, reason := dialAgentService(ctx, s, q.agentSessionID, workspaceGreeting)
	if reason != "" {
		if reason == "runtime_busy" && (op == "send" || op == "upload") {
			// Even an IPC refusal can race a relay submission of the same
			// ID. Claim only a locally authorized, unclaimed operation.
			r, err := readRuntimeRecord(s, digest(q.Origin))
			if err == nil {
				srv := agentSessionService{store: s, runtime: r}
				if gate, e := srv.localWorkspaceGate(ctx, q, op); e == nil {
					return refuseWorkspaceWrite(gate, s, q, reason), nil
				}
			}
			return q.result("unknown", "outcome_unknown"), nil
		}
		if reason == "runtime_unavailable" && op == "inspect" && (q.Action == "terminal" || q.Action == "terminal_resolve") {
			api, done := s.ownedAPI()
			defer done()
			return inspectOfflineTerminal(ctx, s, api, q), nil
		}
		return q.lookupFailure(op, reason), nil
	}
	defer c.Close()
	if _, err = c.Write(interactionFrameBytes(workspaceIPC{op, raw})); err == nil && c.CloseWrite() == nil {
		limit := workspaceWireLimit(op, true)
		b, e := io.ReadAll(io.LimitReader(c, int64(limit)+1))
		var out workspaceReceipt
		if e == nil && len(b) <= limit && interactionJSON(b, &out) == nil && out.agentSessionID == q.agentSessionID {
			return out, nil
		}
	}
	return q.result("unknown", "outcome_unknown"), nil
}

func (srv *agentSessionService) serveWorkspace(ctx context.Context, c *net.UnixConn) {
	var ipc workspaceIPC
	if readStrictFrame(ctx, c, &ipc, 6*workspaceFrameLimit+1024) != nil {
		return
	}
	q, err := parseAgentWorkspace(ipc.Request, ipc.Operation)
	if err != nil {
		return
	}
	api, done := srv.store.ownedAPI()
	defer done()
	ctx = context.WithValue(ctx, sessionServiceKey{}, srv)
	out, err := runAgentWorkspace(ctx, srv.store, api, ipc.Operation, q)
	if err != nil {
		out = q.lookupFailure(ipc.Operation, safeCode(err.Error()))
	}
	c.SetWriteDeadline(time.Now().Add(time.Second))
	_ = json.NewEncoder(c).Encode(out)
}

// The local gate captures the same installation, grant, stop and credential
// generations as WSS. A queued turn revalidates that original generation.
func (srv *agentSessionService) localWorkspaceGate(ctx context.Context, q workspaceRequestFrame, op string) (context.Context, error) {
	r, e := readRuntimeRecord(srv.store, digest(q.Origin))
	p, err := replyPair(srv.store, q.Pair)
	if e != nil || err != nil || r.ID != srv.runtime.ID || r.Epoch != srv.runtime.Epoch || r.Installation != q.Installation || r.APIURL != q.Origin || p.InstallationID != q.Installation || strings.TrimSuffix(p.APIURL, "/") != q.Origin {
		return ctx, errors.New("pair_unavailable")
	}
	gate := &runtimeBusinessGate{Key: digest(q.Origin), Pair: p, TrustedLocal: true, Capability: runtimeAgentWorkspace,
		Envelope: runtimeBusinessEnvelope{RuntimeID: r.ID, InstallationID: q.Installation, PairID: q.Pair, RunEpoch: r.Epoch, GrantGeneration: r.Grants[q.Pair].Generation, StopGeneration: r.Generation, CredentialGeneration: r.CredentialGeneration, Capability: runtimeAgentWorkspace, Operation: op, Deadline: time.Now().Unix() + 30}}
	return context.WithValue(ctx, runtimeBusinessContextKey{}, gate), nil
}

func (srv *agentSessionService) workspaceAllowed(ctx context.Context, q workspaceRequestFrame) bool {
	g, ok := ctx.Value(runtimeBusinessContextKey{}).(*runtimeBusinessGate)
	return ok && srv.ctx.Err() == nil && q.Installation == srv.runtime.Installation &&
		q.Origin == srv.runtime.APIURL && g.Envelope.RunEpoch == srv.runtime.Epoch &&
		workspaceAccessAllowed(ctx, srv.store, q.Pair, q.Installation)
}

func workspaceAccessAllowed(ctx context.Context, s Store, pair, installation string) bool {
	g, ok := ctx.Value(runtimeBusinessContextKey{}).(*runtimeBusinessGate)
	if !ok || os.Geteuid() == 0 || g.Capability != runtimeAgentWorkspace || pair != g.Pair.PairID ||
		runtimeBusinessLocalCheck(ctx, s) != nil || checkUninstallFence(s) != nil {
		return false
	}
	access, err := readAccess(s)
	row, exists := access[pair]
	return err == nil && (!exists || row.grants(g.Pair, pair, installation))
}

func runAgentWorkspace(ctx context.Context, s Store, api API, op string, q workspaceRequestFrame) (workspaceReceipt, error) {
	srv, ok := ctx.Value(sessionServiceKey{}).(*agentSessionService)
	if !ok || srv.store.Dir != s.Dir {
		return workspaceReceipt{}, errors.New("runtime_unavailable")
	}
	if ctx.Value(runtimeBusinessContextKey{}) == nil {
		// Relay requests already acquired capacity before journal admission.
		release, err := srv.load.acquire(ctx, runtimeWorkFor(runtimeAgentWorkspace, op))
		if err != nil {
			return workspaceReceipt{}, errors.New("runtime_request_expired")
		}
		defer release()
		if ctx, err = srv.localWorkspaceGate(ctx, q, op); err != nil {
			return workspaceReceipt{}, err
		}
	}
	if !srv.workspaceAllowed(ctx, q) {
		return workspaceReceipt{}, errors.New("runtime_capability_not_authorized")
	}
	if q.Action == "terminal_resolve" {
		// A relay admission stamp covers only the outer workspace operation.
		ctx.Value(runtimeBusinessContextKey{}).(*runtimeBusinessGate).readGrantAt = time.Time{}
	}
	if err := refreshRuntimeBusinessGrant(ctx, s, api); err != nil {
		if op == "send" || op == "upload" {
			return refuseWorkspaceWrite(ctx, s, q, err.Error()), nil
		}
		return workspaceReceipt{}, err
	}
	ctx = withWorkspaceAPI(ctx, api)
	var out workspaceReceipt
	// A picker reads one page without taking ownership of any stream, change
	// watch or native prompt observer, even for its initial unfiltered list.
	observe := q.Action == "history" || q.Action == "list" && q.DirectoryMode != "picker"
	if op == "inspect" || op == "download" {
		if observe && (q.DirectoryMode != "ambient" || q.Cursor == "") {
			g := ctx.Value(runtimeBusinessContextKey{}).(*runtimeBusinessGate)
			fingerprints := watchWorkspaceDirectory(ctx, s, g.Key)
			g.watchDigest = fingerprints.history
			if q.Action == "history" {
				g.watchHistory = fingerprints.historyHint(digest(q.SessionID))
			}
			if q.Action == "list" && (q.Stream || q.DirectoryMode == "ambient" || q.DirectoryWindow != 0) {
				g.watchDigest = fingerprints.directory
				g.watchHistory = fingerprints.historyHint("")
			}
		}
		out = srv.inspectWorkspace(ctx, q)
		if out.State == "completed" {
			out.DirectoryMode = q.DirectoryMode
		}
	} else {
		out = srv.changeWorkspace(ctx, op, q)
	}
	if !srv.workspaceAllowed(ctx, q) {
		return q.result("unknown", "authorization_changed"), nil
	}
	if op == "inspect" && observe && out.State == "completed" {
		g := ctx.Value(runtimeBusinessContextKey{}).(*runtimeBusinessGate)
		// An offscreen refresh must not make a native hook wait for the phone.
		if q.DirectoryMode != "ambient" {
			noteWorkspaceObserver(s, g.Pair)
		}
		if hub, ok := ctx.Value(workspaceStreamKey{}).(*workspaceStreams); ok {
			out.Stream = hub.subscribe(ctx, q, out)
		}
	}
	if raw, e := json.Marshal(out); e != nil || len(raw) > workspaceWireLimit(op, true)-1 {
		return q.result("unknown", "result_too_large"), nil
	}
	return out, nil
}

// Provider version checks, history reads and queue probes may outlast the
// original grant window. Recheck the captured Pair and runtime generations
// at the last point before native submission. Provider-only local probes have
// no runtime envelope and do not acquire an authorization through this helper.
func workspaceBeforeNative(ctx context.Context) error {
	return workspaceBeforeProvider(ctx, "send", false)
}

// Use only for setup and a prompt that has not crossed the provider's
// submission boundary. Control messages keep their own independent gate.
func workspaceBeforePrompt(ctx context.Context) error {
	turn, _ := ctx.Value(workspaceQueuedTurnKey{}).(*workspaceQueuedTurn)
	return workspaceBeforeProvider(ctx, "send", turn != nil && turn.publish != nil)
}

func workspaceBeforeCatalog(ctx context.Context) error {
	return workspaceBeforeProvider(ctx, "inspect", false)
}

func workspaceBeforeProvider(ctx context.Context, operation string, queued bool) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	original, ok := ctx.Value(runtimeBusinessContextKey{}).(*runtimeBusinessGate)
	if !ok {
		return nil
	}
	srv, ok := ctx.Value(sessionServiceKey{}).(*agentSessionService)
	api, hasAPI := ctx.Value(workspaceAPIKey{}).(API)
	denied := errors.New("authorization_changed")
	if !ok || !hasAPI || original.Capability != runtimeAgentWorkspace || original.Envelope.Operation != operation {
		return denied
	}
	g := *original
	ctx = context.WithValue(ctx, runtimeBusinessContextKey{}, &g)
	q := workspaceRequestFrame{agentSessionID: agentSessionID{V: 1, Origin: srv.runtime.APIURL, Installation: g.Pair.InstallationID, Pair: g.Pair.PairID}}
	if !srv.workspaceAllowed(ctx, q) {
		return denied
	}
	if queued {
		q.Action = "queue"
		if err := srv.checkWorkspaceTurnGrant(ctx, api, q); err != nil {
			return err
		}
	} else if !g.cloudGrantFresh() && refreshRuntimeBusinessGrant(ctx, srv.store, api) != nil {
		return denied
	}
	if runtimeBusinessClaim(ctx, srv.store) != nil || !srv.workspaceAllowed(ctx, q) {
		return denied
	}
	if agent, ok := ctx.Value(workspaceReplyAgent{}).(string); ok && !workspaceReplyAllowed(srv.store, g.Pair, agent) {
		return denied
	}
	return nil
}
