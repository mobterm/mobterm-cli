package cli

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const (
	workspaceStoreDir     = "agent-workspace-v1"
	workspaceIndexLimit   = 16 << 20
	workspaceHistoryLimit = 12 << 20
	workspaceSessionCount = 2048
	workspaceClaimLimit   = 8192
)

var errWorkspaceStore = errors.New("workspace_store_unavailable")

// One daemon per account and origin. The store lock serializes all changes
// with Pair retirement and uninstall. Only the active stream lives in memory.
// A previous daemon's in-flight turns are never submitted by its successor.
type workspaceController struct {
	files       []string
	mu          sync.Mutex
	active      map[string]*workspaceJob
	generation  atomic.Uint64
	searchMu    sync.Mutex
	search      map[string]workspaceSearchEntry
	searchBytes int
}
type workspaceJob struct {
	op       string
	cancel   context.CancelFunc
	messages []workspaceMessage
	pending  []workspaceQueued
	stop     string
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
	Session  workspaceSession `json:"session"`
	NativeID string           `json:"native_id,omitempty"`
	Binding  string           `json:"binding,omitempty"`
	Storage  string           `json:"storage,omitempty"`
	Project  string           `json:"project,omitempty"`
	Legacy   string           `json:"legacy,omitempty"`
	Name     string           `json:"name,omitempty"`
	Logical  string           `json:"logical,omitempty"`
	Stamp    string           `json:"stamp"`
	Epoch    string           `json:"epoch,omitempty"`
	Active   string           `json:"active,omitempty"`
	Closed   bool             `json:"closed,omitempty"`
	Resume   bool             `json:"resuming,omitempty"`
}

type workspaceClaim struct {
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
	r.NativeID, r.Storage, r.Binding = w.NativeID, w.Storage, w.Binding
	w.NativeID, w.Storage, w.Binding = "", "", ""
	r.Session = w
}

func (r *workspaceRow) public(p Pair) workspaceSession {
	w := r.native()
	w.Revision = digest(w.ID + "\x00" + w.Revision + "\x00" + r.Stamp)
	w.Actions = slices.Clone(w.Actions)
	if w.Source == "managed" {
		w.NotificationSession = audienceSession(p, w.ID)
		if r.Active != "" {
			w.Actions = []string{"interrupt", "close", "queue"}
			if len(liveWorkspaceRequests(w)) > 0 {
				w.State = "waiting"
				w.Actions = append(w.Actions, "respond")
			}
		} else if w.NativeID != "" && !r.Closed && w.State != "working" && w.State != "unknown" {
			if w.State == "idle" {
				w.Actions = []string{"reply", "close"}
			} else {
				w.Actions = []string{"resume", "close"}
			}
		} else {
			w.Actions = nil
		}
	} else if r.Logical != "" {
		w.NotificationSession = audienceSession(p, r.Logical)
	}
	if w.Source == "external" && r.Active != "" {
		w.Actions = []string{}
		if w.Agent == "codex" || r.Resume {
			w.Actions = append(w.Actions, "interrupt")
			if r.Resume {
				w.Actions = append(w.Actions, "queue")
			}
			if len(liveWorkspaceRequests(w)) > 0 {
				w.State = "waiting"
				w.Actions = append(w.Actions, "respond")
			}
		}
	}
	if r.Closed {
		w.Actions = nil
		w.State = "stopped"
	}
	if r.Name != "" {
		w.Title = r.Name
	}
	w.Actions = append(w.Actions, "rename", "pin", "mute", "read", "archive", "fork", "handoff")
	w.NativeID, w.Storage, w.Binding = "", "", ""
	return w
}

func (q workspaceRequestFrame) indexPath(s Store) string {
	return filepath.Join(s.Dir, workspaceStoreDir, digest(q.Origin)+".index")
}

func (srv *agentSessionService) loadWorkspace(q workspaceRequestFrame) (workspaceIndex, error) {
	idx := workspaceIndex{V: 1, Origin: q.Origin, Installation: q.Installation, Rows: map[string]*workspaceRow{}, Claims: map[string]workspaceClaim{}, Uploads: map[string]workspaceUpload{}}
	err := doctorReadJSON(q.indexPath(srv.store), workspaceIndexLimit, &idx)
	if errors.Is(err, os.ErrNotExist) {
		return idx, nil
	}
	if err != nil || idx.V != 1 || idx.Installation != q.Installation || idx.Origin != q.Origin || idx.Rows == nil || idx.Claims == nil || idx.Uploads == nil || len(idx.Rows) > workspaceSessionCount || len(idx.Claims) > workspaceClaimLimit {
		return idx, errWorkspaceStore
	}
	for id, r := range idx.Rows {
		if r == nil || !bodyHashPattern.MatchString(id) || r.Session.ID != id || !interactionAgent(r.Session.Agent) || r.NativeID != "" && !validConversationID(r.Session.Agent, r.NativeID) || r.Session.Source != "external" && r.Session.Source != "managed" {
			return idx, errWorkspaceStore
		}
		if r.Active != "" && r.Epoch != srv.runtime.Epoch {
			r.Active, r.Epoch, r.Session.State, r.Session.Queued = "", "", "unknown", 0
			r.Resume = false
			r.Legacy = ""
			r.Stamp = digest(r.Stamp + "interrupted")
		}
	}
	for id, a := range idx.Claims {
		if !runtimeBusinessUUID(id) || !bodyHashPattern.MatchString(a.Hash) || !bodyHashPattern.MatchString(a.Binding) || a.Created <= 0 {
			return idx, errWorkspaceStore
		}
		if a.Epoch != "" && a.Epoch != srv.runtime.Epoch {
			a.State, a.Error, a.Epoch = "unknown", "outcome_unknown", ""
			idx.Claims[id] = a
		}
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

func saveWorkspaceHistory(s Store, id string, messages []workspaceMessage) error {
	if !bodyHashPattern.MatchString(id) || checkUninstallFence(s) != nil || ensureDir(filepath.Join(s.Dir, workspaceStoreDir), true) != nil {
		return errWorkspaceStore
	}
	if len(messages) > 4096 {
		messages = messages[len(messages)-4096:]
	}
	raw, e := json.Marshal(messages)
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
	fields := []any{}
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
		fields = append(fields, srv.board.generation.Load(), srv.board.nativeChanges(ctx))
		srv.board.mu.Lock()
		var pending []string
		for id := range srv.board.active {
			for _, r := range liveWorkspaceRequests(workspaceSession{ID: id}) {
				pending = append(pending, id+r.ID)
			}
		}
		srv.board.mu.Unlock()
		slices.Sort(pending)
		fields = append(fields, pending)
	}
	return runtimeWatchHash(fields)
}

func (idx *workspaceIndex) gc(now int64) {
	for id, u := range idx.Uploads {
		if now-u.Created > 86400 {
			delete(idx.Uploads, id)
		}
	}
	for id, a := range idx.Claims {
		if a.Epoch == "" && a.Created < now-7*86400 {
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
