package cli

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const (
	workspaceStoreDir       = "agent-workspace-v1"
	workspaceIndexLimit     = 16 << 20
	workspaceHistoryLimit   = 12 << 20
	workspaceHistoryCount   = 4096
	workspaceSessionCount   = 2048
	workspaceDiscoveryLimit = 256
	workspaceClaimLimit     = 8192
)

var errWorkspaceStore = errors.New("workspace_store_unavailable")

// One daemon per account and origin. The store lock serializes all changes
// with Pair retirement and uninstall. Only the active stream lives in memory.
// A previous daemon's in-flight turns are never submitted by its successor.
type workspaceController struct {
	directories       workspaceDirectoryCache
	terminalHints     terminalHintCache
	headers           map[string]map[string]workspaceHeader
	timelines         workspaceTimelines
	files             []string
	mu                sync.Mutex
	urgent            chan struct{}
	active            map[string]*workspaceJob
	abandoned         map[string]workspaceAbandoned
	generation        atomic.Uint64
	indexGeneration   atomic.Uint64
	contentGeneration atomic.Uint64
	previewGeneration atomic.Uint64
	searchMu          sync.Mutex
	search            map[string]workspaceSearchEntry
	searchBytes       int
}
type workspaceJob struct {
	uncertainStop string
	queueStamp    string
	replacement   *workspaceQueued
	stopping      chan struct{}
	lastActivity  int64
	preview       workspacePreview
	previewSample int64
	op            string
	selection     *workspaceModelSelection
	output        uint64
	cancel        context.CancelFunc
	messages      []workspaceMessage
	pending       []workspaceQueued
	stop          string
	finishing     bool
}

// Only retain the identities of operations whose worker could not start
// or commit its final state. A pending message never reached a provider.
type workspaceAbandoned struct {
	session string
	queued  bool
}

// Caller holds b.mu. A failed directory sync can leave a renamed index
// visible. Only the original operation and session may be recovered.
func (b *workspaceController) markAbandoned(session, operation string, queued bool) {
	if b.abandoned == nil {
		b.abandoned = make(map[string]workspaceAbandoned)
	}
	b.abandoned[operation] = workspaceAbandoned{session: session, queued: queued}
}

type workspaceQueued struct {
	q    workspaceRequestFrame
	gate runtimeBusinessGate
}

type workspaceIndex struct {
	V            int                        `json:"v"`
	Installation string                     `json:"installation"`
	Origin       string                     `json:"origin"`
	Rows         map[string]*workspaceRow   `json:"sessions"`
	Claims       map[string]workspaceClaim  `json:"claims"`
	Uploads      map[string]workspaceUpload `json:"uploads"`
}

type workspaceRow struct {
	queueStamp    string
	History       []workspaceHistoryTurn `json:"history_turns,omitempty"`
	Held          []workspaceHeld        `json:"held,omitempty"`
	queueOwner    string
	AnswerSample  workspaceActivitySample `json:"answer_sample,omitzero"`
	Followups     []workspaceFollowup     `json:"followups,omitempty"`
	lastActivity  int64
	livePreview   workspacePreview
	nextSelection *workspaceModelSelection
	Activity      workspaceActivity `json:"activity,omitzero"`

	Session          workspaceSession `json:"session"`
	NativeID         string           `json:"native_id,omitempty"`
	NativeRevision   string           `json:"native_revision,omitempty"`
	Binding          string           `json:"binding,omitempty"`
	Storage          string           `json:"storage,omitempty"`
	Project          string           `json:"project,omitempty"`
	Legacy           string           `json:"legacy,omitempty"`
	Name             string           `json:"name,omitempty"`
	Logical          string           `json:"logical,omitempty"`
	Stamp            string           `json:"stamp"`
	Epoch            string           `json:"epoch,omitempty"`
	Active           string           `json:"active,omitempty"`
	Closed           bool             `json:"closed,omitempty"`
	DiscoveryPending bool             `json:"discovery_pending,omitempty"`
	Resume           bool             `json:"resuming,omitempty"`
}

type workspaceClaim struct {
	Followup     string          `json:"followup,omitempty"`
	Created      int64           `json:"created"`
	Binding      string          `json:"binding"`
	Hash         string          `json:"hash"`
	Epoch        string          `json:"epoch,omitempty"`
	SessionID    string          `json:"session_id,omitempty"`
	State        string          `json:"state"`
	Error        string          `json:"error,omitempty"`
	Project      json.RawMessage `json:"project,omitempty"`
	AttachmentID string          `json:"attachment_id,omitempty"`
	Offset       int64           `json:"offset,omitempty"`
}

func (r *workspaceRow) native() workspaceSession {
	w := r.Session
	w.NativeID, w.Storage, w.Binding = r.NativeID, r.Storage, r.Binding
	return w
}

func (r *workspaceRow) setNative(w workspaceSession) {
	w.onRequest, w.onBind = nil, nil
	w.SyncID, w.ActivitySeq = "", 0
	w.sample, w.firstPrompt = nil, nil
	w.projectPreview = workspacePreview{}
	r.NativeID, r.Storage, r.Binding = w.NativeID, w.Storage, w.Binding
	w.NativeID, w.Storage, w.Binding = "", "", ""
	r.Session = w
}

func (r *workspaceRow) notificationSession(p Pair) string {
	if r.Session.Source == "managed" {
		return audienceSession(p, r.Session.ID)
	}
	if r.Logical != "" {
		return audienceSession(p, r.Logical)
	}
	return ""
}

func (r *workspaceRow) public(p Pair) workspaceSession {
	w := r.native()
	w.HasFollowups = !r.Closed && slices.ContainsFunc(r.Followups, func(f workspaceFollowup) bool { return f.Reservation == "" })
	if r.Active != "" && r.lastActivity > w.Updated {
		w.LastActivityAt = r.lastActivity
	}
	if r.Active != "" && r.livePreview.text != "" {
		w.setPreview(r.livePreview)
	}
	w.LastMessageAt = min(w.LastMessageAt, max(w.Updated, w.LastActivityAt))
	if w.LastMessageAt <= 0 {
		w.setPreview(workspacePreview{})
	}
	// The original opaque handle is already scoped by origin and installation.
	w.SyncID, w.ActivitySeq = w.ID, r.activityPosition()
	w.Revision = digest(w.ID + "\x00" + w.Revision + "\x00" + r.Stamp)
	if r.Active == "" && r.NativeRevision != "" {
		w.Revision = digest(w.Revision + "\x00" + r.NativeRevision)
	}
	// A running Codex turn keeps its reply revision across new output.
	// Read markers also cover the latest timestamp observed by the host.
	w.ReadRevision = digest("mobterm/workspace/read/1\x00" + w.Revision + "\x00" + strconv.FormatInt(w.Updated, 10))
	w.Actions = slices.Clone(w.Actions)
	w.NotificationSession = r.notificationSession(p)
	if w.Source == "managed" {
		if r.Active != "" {
			w.Actions = []string{"interrupt", "close", "queue"}
			w.includeRequests(liveWorkspaceRequests(w))
		} else if w.NativeID != "" && !r.Closed && w.State != "working" && w.State != "unknown" {
			if w.State == "idle" {
				w.Actions = []string{"reply", "close"}
			} else {
				w.Actions = []string{"resume", "close"}
			}
		} else {
			w.Actions = nil
		}
	}
	if w.Source == "external" && r.Active != "" {
		w.Actions = []string{}
		if w.Agent == "codex" || r.Resume {
			w.Actions = append(w.Actions, "interrupt")
			if r.Resume {
				w.Actions = append(w.Actions, "queue")
			}
			w.includeRequests(liveWorkspaceRequests(w))
		}
	}
	if r.Closed {
		w.Actions = nil
		w.State = "stopped"
	} else if r.mayHaveTerminal() {
		// A read-only lookup is available. This does not imply a live PTY.
		w.Actions = append(w.Actions, "terminal")
	}
	if !r.Closed && registeredAgent(w.Agent) {
		w.Actions = append(w.Actions, "terminal_resolve")
	}
	if w.Agent == "codex" {
		w.Summary = codexPreview(w.Summary)
		if title := codexPreview(w.Title); title != w.Title {
			w.Title = providerTitle(title, w.Directory)
		}
	}
	if r.Name != "" {
		w.Title = r.Name
	}
	if r.Active != "" && (w.Source == "managed" || r.Resume) {
		w.NextSelection = r.nextSelection
	}
	w.Actions = append(w.Actions, "rename", "pin", "mute", "read", "archive", "fork", "handoff", "session_reference")
	w.Actions = append(w.Actions, r.historyActions(w)...)
	w.Actions = append(w.Actions, r.taskActions(w)...)
	r.addQueueActions(&w, p)
	if r.DiscoveryPending {
		w.Revision = digest(w.Revision + "\x00discovery_pending")
		w.Actions = []string{}
		w.HasFollowups = false
	}
	w.NativeID, w.Storage, w.Binding = "", "", ""
	return w
}

func (q workspaceRequestFrame) indexPath(s Store) string {
	return filepath.Join(s.Dir, workspaceStoreDir, digest(q.Origin)+".index")
}

func readWorkspaceIndex(s Store, q workspaceRequestFrame) (workspaceIndex, error) {
	idx := workspaceIndex{V: 1, Origin: q.Origin, Installation: q.Installation, Rows: map[string]*workspaceRow{}, Claims: map[string]workspaceClaim{}, Uploads: map[string]workspaceUpload{}}
	err := doctorReadJSON(q.indexPath(s), workspaceIndexLimit, &idx)
	if errors.Is(err, os.ErrNotExist) {
		return idx, nil
	}
	if err != nil || idx.V != 1 || idx.Installation != q.Installation || idx.Origin != q.Origin || idx.Rows == nil || idx.Claims == nil || idx.Uploads == nil || len(idx.Rows) > workspaceSessionCount || len(idx.Claims) > workspaceClaimLimit {
		return idx, errWorkspaceStore
	}
	for id, r := range idx.Rows {
		if r == nil || r.Activity.Sequence < 0 || r.Activity.Sequence > maxWorkspaceActivity || !bodyHashPattern.MatchString(id) || r.Session.ID != id || !registeredAgent(r.Session.Agent) || r.NativeID != "" && !validConversationID(r.Session.Agent, r.NativeID) || r.Session.Source != "external" && r.Session.Source != "managed" {
			return idx, errWorkspaceStore
		}
	}
	for id, u := range idx.Uploads {
		if u.PreviousOffset != 0 {
			if len(u.BufferedOffsets) != 0 {
				return idx, errWorkspaceStore
			}
			u.BufferedOffsets, u.PreviousOffset = []int64{u.PreviousOffset}, 0
			idx.Uploads[id] = u
		}
		previous := u.Next
		for _, offset := range u.BufferedOffsets {
			if offset <= previous || offset >= u.Bytes || offset%workspaceChunk != 0 || offset-u.Next >= workspaceUploadWindow*workspaceChunk {
				return idx, errWorkspaceStore
			}
			previous = offset
		}
	}
	for id, a := range idx.Claims {
		if !runtimeBusinessUUID(id) || !bodyHashPattern.MatchString(a.Hash) || !bodyHashPattern.MatchString(a.Binding) || a.Created <= 0 {
			return idx, errWorkspaceStore
		}
	}
	return idx, nil
}

func (r *workspaceRow) abandon() {
	// A reserved answer has not crossed the native submission boundary.
	// Preserve resume only in that proven case. The interrupted predecessor
	// of a still-queued answer may have run and stays unknown.
	state := "unknown"
	if r.Session.Source == "managed" && r.Active != "" && slices.ContainsFunc(r.Followups, func(f workspaceFollowup) bool { return f.Reservation == r.Active }) {
		state = "stopped"
	}
	r.Active, r.Epoch, r.Session.State, r.Session.Queued = "", "", state, len(r.Held)
	r.Resume, r.Legacy, r.Session.Actions = false, "", nil
	r.Stamp = digest(r.Stamp + "interrupted")
}

func (srv *agentSessionService) loadWorkspace(q workspaceRequestFrame) (workspaceIndex, error) {
	return srv.loadWorkspaceIndex(q, false)
}

// Inspections project the same recovery as writes. Only an authorized caller
// holding the store lock can persist it and retire the in-memory markers.
func (srv *agentSessionService) loadWorkspaceIndex(q workspaceRequestFrame, persistRecovery bool) (workspaceIndex, error) {
	idx, err := readWorkspaceIndex(srv.store, q)
	if err != nil {
		return idx, err
	}
	changed := false
	for _, r := range idx.Rows {
		if r.Active != "" && r.Epoch != srv.runtime.Epoch {
			changed = true
			r.abandon()
		}
	}
	for id, a := range idx.Claims {
		if a.Epoch != "" && a.Epoch != srv.runtime.Epoch {
			changed = true
			// A durable reservation proves turn/start was never attempted.
			// Previous builds have no such evidence for an active operation.
			if r := idx.Rows[a.SessionID]; r != nil && r.releaseFollowup(id) {
				a.State, a.Error, a.Epoch = "failed", "queue_cancelled", ""
			} else {
				a.State, a.Error, a.Epoch = "unknown", "outcome_unknown", ""
			}
			idx.Claims[id] = a
		}
	}
	srv.board.mu.Lock()
	defer srv.board.mu.Unlock()
	for id, exit := range srv.board.abandoned {
		a, ok := idx.Claims[id]
		if !ok || a.Epoch != srv.runtime.Epoch || a.SessionID != exit.session || a.State != "working" && a.State != "queued" {
			continue
		}
		if r := idx.Rows[a.SessionID]; r != nil && r.Epoch == a.Epoch {
			if r.Active == id {
				r.abandon()
			} else if exit.queued && a.State == "queued" && r.Session.Queued > 0 {
				// A failed enqueue may have incremented the durable count.
				// Leave the actual worker and its other messages intact.
				r.Session.Queued--
			}
		}
		a.State, a.Error, a.Epoch = "unknown", "outcome_unknown", ""
		if r := idx.Rows[a.SessionID]; r != nil && r.releaseFollowup(id) || exit.queued {
			a.State, a.Error = "failed", "queue_cancelled"
		}
		idx.Claims[id] = a
		changed = true
	}
	// An active queue stays in memory. A deliberately held queue remains
	// sealed on disk and can resume only on a fresh, authorized request.
	for id, job := range srv.board.active {
		if r := idx.Rows[id]; r != nil && r.Active == job.op && r.Active != "" {
			r.queueStamp = job.queueStamp
			r.nextSelection = job.nextSelection(r.Session.Queued)
			if len(job.pending) > 0 {
				r.queueOwner = accessBinding(job.pending[0].gate.Pair)
			}
			r.lastActivity = job.lastActivity
			r.livePreview = job.preview
		}
	}
	if persistRecovery && (!changed || idx.save(srv.store) == nil) {
		clear(srv.board.abandoned)
	}
	return idx, nil
}

func (idx workspaceIndex) save(s Store) error {
	if checkUninstallFence(s) != nil || len(idx.Rows) > workspaceSessionCount || len(idx.Claims) > workspaceClaimLimit {
		return errWorkspaceStore
	}
	b, e := json.Marshal(idx)
	dir := filepath.Join(s.Dir, workspaceStoreDir)
	if e != nil || len(b) > workspaceIndexLimit || ensureDir(dir, true) != nil || atomicWrite(filepath.Join(dir, digest(idx.Origin)+".index"), b, 0600) != nil {
		return errWorkspaceStore
	}
	return nil
}

func workspaceHistoryPath(s Store, id string) string {
	return filepath.Join(s.Dir, workspaceStoreDir, id+".messages")
}
func loadWorkspaceHistory(s Store, id string) ([]workspaceMessage, error) {
	if !bodyHashPattern.MatchString(id) {
		return nil, errWorkspaceStore
	}
	var m []workspaceMessage
	if err := doctorReadJSON(workspaceHistoryPath(s, id), workspaceHistoryLimit, &m); err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, errWorkspaceStore
	}
	return m, nil
}

func upsertWorkspaceMessage(messages []workspaceMessage, m workspaceMessage) []workspaceMessage {
	if m.ID == "" || len(m.Blocks) == 0 {
		return messages
	}
	for i := len(messages) - 1; i >= 0; i-- {
		if messages[i].ID == m.ID {
			messages[i] = m
			return messages
		}
	}
	return append(messages, m)
}

const workspaceTurnLimit = 1024

// Keep a rolling window for both the provider's final snapshot and the live
// stream. Drop in batches, protecting the prompt and last text reply even
// when an unusually long tail of tool updates follows that reply.
func trimWorkspaceTurn(messages []workspaceMessage) []workspaceMessage {
	first := 0
	if len(messages) > 0 && messages[0].Role == "user" {
		first++
	}
	if len(messages)-first <= workspaceTurnLimit {
		return messages
	}
	notice := messages[first]
	if !turnTruncationNotice(notice) {
		notice = providerMsg(notice.ID+"\x00truncated", "system", notice.Created,
			workspaceBlock{Kind: "text", State: "truncated", Text: "Some intermediate steps from this turn were omitted."})
	}
	keep, cut := first+1, first+workspaceTurnLimit/4
	if i, _ := latestWorkspaceReply(messages); i >= first && i < cut {
		messages[keep] = messages[i]
		keep++
	}
	messages[first] = notice
	return slices.Delete(messages, keep, cut)
}

func turnTruncationNotice(m workspaceMessage) bool {
	return m.Role == "system" && len(m.Blocks) > 0 && m.Blocks[0].State == "truncated"
}

func mergeWorkspaceTurn(live, final []workspaceMessage) []workspaceMessage {
	// A truncated provider snapshot supersedes earlier streamed items,
	// including previews with provisional IDs. Keep the original prompt.
	if len(final) > 0 && turnTruncationNotice(final[0]) {
		if len(live) > 0 && live[0].Role == "user" {
			return append(live[:1], final...)
		}
		return final
	}
	// A final snapshot can fill gaps in the stream (e.g. a Codex custom
	// call between two replies). Keep that order when every streamed item
	// is accounted for. Otherwise retain the incremental merge below.
	first := 0
	if len(live) > 0 && live[0].Role == "user" {
		first = 1
	}
	if len(final) > len(live)-first {
		next := first
		for _, m := range final {
			if next < len(live) && live[next].ID == m.ID {
				next++
			}
		}
		if next == len(live) {
			return trimWorkspaceTurn(append(live[:first], final...))
		}
	}
	for _, item := range final {
		live = trimWorkspaceTurn(upsertWorkspaceMessage(live, item))
	}
	return live
}

func saveWorkspaceHistory(s Store, id string, messages []workspaceMessage) error {
	if !bodyHashPattern.MatchString(id) || checkUninstallFence(s) != nil || ensureDir(filepath.Join(s.Dir, workspaceStoreDir), true) != nil {
		return errWorkspaceStore
	}
	messages = slices.Clone(messages)
	for i, m := range messages {
		messages[i] = projectWorkspaceBodies(s, workspaceSession{ID: id}, m, false, nil)
	}
	if len(messages) > workspaceHistoryCount {
		messages = messages[len(messages)-workspaceHistoryCount:]
	}
	raw, e := json.Marshal(messages)
	if e == nil && len(raw) > workspaceHistoryLimit {
		// Preserve the conversation before trimming a history filled by
		// large tool results. Only overflow uses expiring attachment storage.
		for i, message := range messages {
			message = projectWorkspaceBodies(s, workspaceSession{ID: id}, message, true, nil)
			messages[i] = message
			if !slices.ContainsFunc(message.Blocks, largeWorkspaceTool) {
				continue
			}
			messages[i].Blocks = slices.Clone(message.Blocks)
			for j, b := range message.Blocks {
				messages[i].Blocks[j] = projectWorkspaceTool(s, workspaceSession{ID: id}, b, nil)
			}
		}
		raw, e = json.Marshal(messages)
	}
	for e == nil && len(raw) > workspaceHistoryLimit && len(messages) > 1 {
		messages = messages[max(1, len(messages)/4):]
		raw, e = json.Marshal(messages)
	}
	if e != nil || len(raw) > workspaceHistoryLimit || atomicWrite(workspaceHistoryPath(s, id), raw, 0600) != nil {
		return errWorkspaceStore
	}
	return nil
}

func workspaceClaimReceipt(q workspaceRequestFrame, idx workspaceIndex, p Pair, a workspaceClaim) workspaceReceipt {
	out := q.result(a.State, a.Error)
	out.Project, out.AttachmentID, out.Offset = a.Project, a.AttachmentID, a.Offset
	if r := idx.Rows[a.SessionID]; r != nil {
		session := r.public(p)
		out.Session = &session
	}
	return out
}

// Do not emit a hint just for a read. The index is atomically replaced only
// when session state changed. Active requests and stream deltas need no disk
// rewrite or token-by-token notification.
func watchWorkspaceSessions(ctx context.Context, s Store, key string) string {
	return watchWorkspaceDirectory(ctx, s, key).history
}

// Sample native metadata once for all observers. A token edit advances only
// the timeline. It must not cause another scan of every provider on the host.
type workspaceFingerprints struct {
	structure, directory, history string
	transcripts                   map[string]string
	output                        map[string]uint64
}

// A history fallback can outlive a visit to a conversation. While a
// negotiated directory is also active, other turns' text alone need not
// wake this Pair. Still include all metadata and pending request changes.
type workspaceHistoryHint struct {
	target, directory string
	output            uint64
}

func (f workspaceFingerprints) historyHint(target string) workspaceHistoryHint {
	if selected := f.transcripts[target]; selected != "" {
		return workspaceHistoryHint{target, selected, f.output[target]}
	}
	return workspaceHistoryHint{target, f.structure, f.output[target]}
}

func watchWorkspaceDirectory(ctx context.Context, s Store, key string) workspaceFingerprints {
	fields := []any{}
	var output map[string]uint64
	var native string
	var transcripts map[string]string
	var generation, preview uint64
	srv, _ := ctx.Value(sessionServiceKey{}).(*agentSessionService)
	files := []string{filepath.Join(s.Dir, conversationFile), filepath.Join(s.Dir, "runs-v2.json"), filepath.Join(s.Dir, nativeHostsFile)}
	if srv == nil {
		files = append(files, filepath.Join(s.Dir, workspaceStoreDir, key+".index"))
	}
	for _, file := range files {
		if st, err := os.Lstat(file); err == nil {
			fields = append(fields, st.ModTime().UnixNano(), st.Size())
		}
	}
	if srv != nil {
		native, transcripts = srv.board.nativeChanges(ctx)
		fields = append(fields, srv.board.generation.Load())
		srv.board.mu.Lock()
		var pending []string
		generation = srv.board.contentGeneration.Load()
		preview = srv.board.previewGeneration.Load()
		if len(srv.board.active) > 0 {
			output = make(map[string]uint64, len(srv.board.active))
		}
		for id, job := range srv.board.active {
			output[digest(id)] = job.output
			for _, r := range liveWorkspaceRequests(workspaceSession{ID: id}) {
				pending = append(pending, id+r.ID)
			}
		}
		srv.board.mu.Unlock()
		slices.Sort(pending)
		fields = append(fields, pending)
		if len(transcripts) > 0 {
			shared := runtimeWatchHash(fields)
			for id, stamp := range transcripts {
				transcripts[id] = digest(shared + stamp)
			}
		}
		fields = append(fields, native, srv.board.indexGeneration.Load())
	}
	structure := runtimeWatchHash(fields)
	directory, history := structure, structure
	if srv != nil {
		directory = runtimeWatchHash([]any{structure, preview})
		history = runtimeWatchHash([]any{structure, generation})
	}
	return workspaceFingerprints{structure, directory, history, transcripts, output}
}

func (r *workspaceRow) customized() bool {
	return r.Name != "" || r.Session.Archived || r.Session.Pinned || r.Session.Muted
}

// A permanently unreadable subtree must not fill the installation index.
// Keep at most one recent discovery window of ordinary pending rows and
// give verified sessions and explicit creations priority over that cache.
func (idx *workspaceIndex) trimPending(reserve int) bool {
	var pending []*workspaceRow
	for _, r := range idx.Rows {
		if r.DiscoveryPending && r.Session.Source == "external" && r.Active == "" && !r.customized() {
			pending = append(pending, r)
		}
	}
	drop := max(len(pending)-workspaceDiscoveryLimit, len(idx.Rows)+reserve-workspaceSessionCount)
	if drop > 0 {
		slices.SortFunc(pending, func(a, b *workspaceRow) int {
			if c := cmp.Compare(a.Session.Updated, b.Session.Updated); c != 0 {
				return c
			}
			return strings.Compare(a.Session.ID, b.Session.ID)
		})
		for _, r := range pending[:min(drop, len(pending))] {
			delete(idx.Rows, r.Session.ID)
		}
	}
	return len(idx.Rows)+reserve <= workspaceSessionCount
}

func (idx *workspaceIndex) gc(now int64) {
	for id, u := range idx.Uploads {
		if now-u.Created > 86400 {
			delete(idx.Uploads, id)
		}
	}
	for id, a := range idx.Claims {
		if a.Epoch == "" && a.State != "queued" && a.Created < now-7*86400 {
			delete(idx.Claims, id)
		}
	}
}

func workspaceProjectRoot(r *workspaceRow) bool {
	return r.Project != "" && conversationWorkspace(r.Session.Directory) == r.Project
}

func workspaceRecordName(name string) bool {
	key, suffix, ok := strings.Cut(name, ".")
	return ok && bodyHashPattern.MatchString(key) && slices.Contains([]string{"index", "messages", "observer", "blob", "upload", "upload.png", "upload.jpg", "upload.webp", "upload.gif", "upload.pdf", "upload.txt", "upload.csv", "upload.md", "upload.json"}, suffix)
}

func (p *uninstallInventory) scanWorkspace(ctx context.Context, s Store, installation string) error {
	dir := filepath.Join(s.Dir, workspaceStoreDir)
	names, err := doctorRecordNames(ctx, dir, 8192, func(string) bool { return true })
	if err != nil {
		return err
	}
	for _, name := range names {
		if !workspaceRecordName(name) {
			if p.Mode == "purge" {
				p.block("unknown_data")
			}
			continue
		}
		path := filepath.Join(dir, name)
		if strings.HasSuffix(name, ".index") {
			var idx workspaceIndex
			if doctorReadJSON(path, workspaceIndexLimit, &idx) != nil || idx.V != 1 || idx.Installation != installation || digest(idx.Origin)+".index" != name {
				return errWorkspaceStore
			}
			r, _ := readRuntimeRecord(s, digest(idx.Origin))
			for id, a := range idx.Claims {
				if a.Epoch != "" && a.Epoch == r.Epoch && a.Created > time.Now().Unix()-3600 {
					p.block("outstanding_job")
					p.ActiveJobs = append(p.ActiveJobs, id)
				}
			}
		}
		if err := p.purgeCandidate(path); err != nil {
			return err
		}
	}
	return nil
}

// Called with the same store lock as both mutation paths. A workspace may
// import an old conversation for display without disabling an old client.
// Its first claimed turn or explicit close fences further v2 writes.
func workspaceOwnsConversation(s Store, q agentSessionRequest) bool {
	req := workspaceRequestFrame{agentSessionID: q.agentSessionID}
	var idx workspaceIndex
	err := doctorReadJSON(req.indexPath(s), workspaceIndexLimit, &idx)
	if errors.Is(err, os.ErrNotExist) {
		return false
	}
	if err != nil || idx.V != 1 || idx.Installation != q.Installation || idx.Origin != q.Origin || idx.Rows == nil {
		return true
	}
	id := digest(q.Origin + "\x00" + q.Installation + "\x00legacy\x00" + q.Start)
	r := idx.Rows[id]
	return r != nil && (r.Active != "" || r.Closed || r.Legacy == "")
}
