package cli

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode/utf8"
)

var (
	errProviderTarget      = errors.New("target_unverified")
	errProviderAction      = errors.New("unsupported_action")
	errProviderUnknown     = errors.New("outcome_unknown")
	errProviderInvalid     = errors.New("invalid_request")
	errProviderUnavailable = errors.New("agent_unavailable")
	errProviderChanged     = errors.New("session_changed")
)

type workspaceAPIKey struct{}

func withWorkspaceAPI(ctx context.Context, api API) context.Context {
	return context.WithValue(ctx, workspaceAPIKey{}, api)
}

// Missing rows only establish deletion after a complete scan. An unreadable
// log must not suppress the successful discovery of other sessions.
type workspaceProviderScan struct {
	agent      string
	rows       []workspaceSession
	incomplete bool
	unreadable map[string]bool
}

func (s *workspaceProviderScan) skip(path string) {
	if s.unreadable == nil {
		s.unreadable = make(map[string]bool)
	}
	s.unreadable[path] = true
}

func (s workspaceProviderScan) pending(r *workspaceRow) bool {
	if s.incomplete || s.unreadable[r.NativeID] || s.unreadable[r.Storage] {
		return true
	}
	// A directory that could not be enumerated leaves only its own
	// descendants uncertain. Other projects can still confirm removals.
	if len(s.unreadable) > 0 && filepath.IsAbs(r.Storage) {
		for path := filepath.Dir(r.Storage); path != "/"; path = filepath.Dir(path) {
			if s.unreadable[path] {
				return true
			}
		}
	}
	return false
}

// All identifiers used in a write came from a native read on this host. Pair
// authorization, the operation journal and the per-session fence live above us.
func discoverWorkspaceSessions(ctx context.Context, s Store) ([]workspaceSession, map[string]workspaceProviderScan, error) {
	agents := []string{"codex", "pi", "claude", "opencode", "antigravity", "omp"}
	ch := make(chan workspaceProviderScan, len(agents))
	for _, agent := range agents {
		go func() {
			batch := workspaceProviderScan{agent: agent}
			switch agent {
			case "opencode":
				batch.rows = batch.discoverOpenCodeWorkspace(ctx)
			case "antigravity":
				batch.rows = batch.discoverAntigravityWorkspace(ctx)
			default:
				batch.rows = batch.discoverWorkspaceFiles(ctx, agent)
			}
			if agent == "codex" {
				batch.rows = batch.discoverCodexWorkspace(ctx, batch.rows)
				workspaceMarkEmbeddedCodex(ctx, batch.rows)
			}
			ch <- batch
		}()
	}
	var rows []workspaceSession
	issues := make(map[string]workspaceProviderScan)
	for range agents {
		select {
		case <-ctx.Done():
			return nil, nil, ctx.Err()
		case batch := <-ch:
			if batch.agent != "codex" {
				markWorkspaceOwners(s, batch.rows)
			}
			rows = append(rows, batch.rows...)
			if batch.incomplete || len(batch.unreadable) > 0 {
				batch.rows = nil
				issues[batch.agent] = batch
			}
		}
	}
	slices.SortFunc(rows, func(a, b workspaceSession) int {
		if a.Updated != b.Updated {
			if a.Updated > b.Updated {
				return -1
			}
			return 1
		}
		return strings.Compare(a.Binding, b.Binding)
	})
	return rows, issues, ctx.Err()
}

func readWorkspaceSession(ctx context.Context, observation *codexObservation, session workspaceSession) ([]workspaceMessage, []workspaceRequest, error) {
	if !validConversationID(session.Agent, session.NativeID) {
		return nil, nil, errProviderTarget
	}
	switch session.Agent {
	case "codex":
		if c, err := openWorkspaceCodex(ctx); err == nil {
			defer c.close()
			messages, requests, err := c.history(ctx, session, observation)
			if err == nil {
				return messages, requests, nil
			}
		}
	case "antigravity":
		msgs, err := readAntigravityWorkspace(ctx, session)
		return msgs, nil, err
	case "opencode":
		msgs, err := readOpenCodeWorkspace(ctx, session)
		return msgs, nil, err
	}
	msgs, err := readWorkspaceFile(ctx, session)
	return msgs, nil, err
}

func actWorkspaceSession(ctx context.Context, s Store, session workspaceSession, q workspaceRequestFrame, emit func(workspaceMessage)) (workspaceProviderResult, error) {
	out := workspaceProviderResult{Session: session}
	if err := ctx.Err(); err != nil {
		return out, err
	}
	if q.Action == "respond" || q.Action == "interrupt" {
		if live := currentWorkspaceRun(session); live != nil {
			return live.act(ctx, session, q)
		}
		if session.Agent == "codex" && session.Source == "external" {
			return actExternalCodex(ctx, session, q)
		}
		return out, errProviderAction
	}
	if q.Action != "create" && q.Action != "reply" && q.Action != "resume" {
		return out, errProviderAction
	}
	if q.Action == "create" {
		if session.NativeID != "" {
			return out, errProviderTarget
		}
		session.Source, session.Agent, session.Directory = "managed", q.Agent, q.Directory
	} else if !validConversationID(session.Agent, session.NativeID) {
		return out, errProviderTarget
	}
	dir, ok := sessionDirectory(session.Directory)
	if !ok {
		return out, errors.New("directory_unavailable")
	}
	session.Directory = dir
	project := conversationWorkspace(dir)
	if project == "" {
		return out, errors.New("directory_unavailable")
	}
	if q.Action != "create" {
		if !workspaceBindingMatches(session, project) {
			return out, errProviderTarget
		}
		if session.Source == "external" && session.Agent == "omp" {
			// A second writer can silently fork the OMP journal. Only a
			// managed ACP session may receive input under the same ID.
			return out, errProviderAction
		}
		if session.Source == "external" && session.Agent != "codex" {
			if q.Action == "reply" {
				return replyWorkspaceNative(ctx, s, session, q)
			}
			if hasWorkspaceOwner(s, session) {
				return out, errors.New("session_busy")
			}
			if err := checkWorkspaceHistory(ctx, session); err != nil {
				return out, err
			}
		}
	}
	if session.Agent == "codex" {
		return runWorkspaceCodex(ctx, s, session, q, emit)
	}
	return runWorkspaceCLI(ctx, s, session, q, emit)
}

func workspaceFileIdentity(path string) string {
	fi, err := os.Lstat(path)
	if err != nil || !fi.Mode().IsRegular() || !filepath.IsAbs(path) || filepath.Clean(path) != path {
		return ""
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok || st.Ino == 0 || int(st.Uid) != os.Geteuid() || st.Nlink != 1 {
		return ""
	}
	return fmt.Sprintf("%d:%d", st.Dev, st.Ino)
}

func workspaceProviderBinding(session workspaceSession, project string) string {
	storage := ""
	if session.Storage != "" {
		storage = workspaceFileIdentity(session.Storage)
		if storage == "" {
			return ""
		}
	}
	return digest(strings.Join([]string{session.Agent, session.NativeID, session.Storage, storage, project}, "\x00"))
}

func workspaceBindingMatches(session workspaceSession, project string) bool {
	if session.Binding == "" {
		return false
	}
	// Imported v2 managed sessions pinned the project inode, not a storage file.
	if session.Storage == "" && session.Source == "managed" && session.Binding == project {
		return true
	}
	return workspaceProviderBinding(session, project) == session.Binding
}

func providerText(v string, limit int) string {
	if len(v) > limit {
		for limit > 0 && !utf8.RuneStart(v[limit]) {
			limit--
		}
		v = v[:limit]
	}
	return cleanTerminalText(v)
}

func providerTitle(v, dir string) string {
	if t := cleanMessageSummary(v); t != "" {
		return t
	}
	return providerText(filepath.Base(dir), 256)
}

func providerMsg(id, role string, created int64, blocks ...workspaceBlock) workspaceMessage {
	if created <= 0 {
		created = time.Now().Unix()
	}
	return workspaceMessage{ID: digest(id), Role: role, Created: created, Blocks: blocks}
}

func providerTextBlock(role, text string) workspaceBlock {
	kind := "text"
	if role == "assistant" {
		kind = "markdown"
	}
	return providerBody(kind, "", text, providerBodyLimit)
}

func providerInlineImage(encoded string) (workspaceBlock, bool) {
	if strings.HasPrefix(encoded, "data:") {
		header, data, ok := strings.Cut(encoded, ",")
		if !ok || !strings.HasPrefix(header, "data:image/") || !strings.HasSuffix(header, ";base64") {
			return workspaceBlock{}, false
		}
		encoded = data
	}
	if encoded == "" || len(encoded) > base64.StdEncoding.EncodedLen(16<<20) {
		return workspaceBlock{}, false
	}
	raw, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil || len(raw) > 16<<20 {
		return workspaceBlock{}, false
	}
	return providerImageBytes(raw)
}

func providerImageBytes(raw []byte) (workspaceBlock, bool) {
	if len(raw) > 16<<20 {
		return workspaceBlock{}, false
	}
	mime := http.DetectContentType(raw)
	ext := map[string]string{"image/png": "png", "image/jpeg": "jpg", "image/webp": "webp", "image/gif": "gif"}[mime]
	if ext == "" {
		return workspaceBlock{}, false
	}
	return workspaceBlock{Kind: "image", Name: "image." + ext, MIME: mime, Bytes: int64(len(raw)), Data: raw}, true
}

// An active run belongs to the daemon, never to the connection that submitted
// it. Only request IDs bound to this exact native run can cross this boundary.
type workspaceRun struct {
	onRequest func(workspaceRequest)
	notified  map[string]bool
	mu        sync.Mutex
	requests  map[string]workspacePending
	deliver   chan workspaceDelivery
	done      chan struct{}
}

type workspacePending struct {
	request  workspaceRequest
	rpcID    json.RawMessage
	response func(workspaceRequestFrame) (any, error)
}
type workspaceDelivery struct {
	frame workspaceRequestFrame
	done  chan error
	ctx   context.Context
}

var workspaceRuns sync.Map

func newWorkspaceRun(session workspaceSession) (*workspaceRun, func(), error) {
	r := &workspaceRun{onRequest: session.onRequest, notified: map[string]bool{}, requests: make(map[string]workspacePending), deliver: make(chan workspaceDelivery), done: make(chan struct{})}
	if session.ID == "" {
		return nil, nil, errProviderTarget
	}
	if _, loaded := workspaceRuns.LoadOrStore(session.ID, r); loaded {
		return nil, nil, errors.New("session_busy")
	}
	if session.NativeID != "" && session.onBind != nil {
		session.onBind(session)
	}
	return r, func() { workspaceRuns.CompareAndDelete(session.ID, r); close(r.done) }, nil
}
func currentWorkspaceRun(session workspaceSession) *workspaceRun {
	v, _ := workspaceRuns.Load(session.ID)
	r, _ := v.(*workspaceRun)
	return r
}
func liveWorkspaceRequests(session workspaceSession) []workspaceRequest {
	if r := currentWorkspaceRun(session); r != nil {
		r.mu.Lock()
		defer r.mu.Unlock()
		out := make([]workspaceRequest, 0, len(r.requests))
		for _, p := range r.requests {
			out = append(out, p.request)
		}
		slices.SortFunc(out, func(a, b workspaceRequest) int { return strings.Compare(a.ID, b.ID) })
		return out
	}
	return nil
}
func (r *workspaceRun) add(p workspacePending) {
	r.mu.Lock()
	id := p.request.ID
	var notify func(workspaceRequest)
	if len(r.requests) < 32 {
		r.requests[id] = p
		if r.onRequest != nil && !r.notified[id] && len(r.notified) < 128 && bodyHashPattern.MatchString(id) {
			r.notified[id] = true
			notify = r.onRequest
		}
	}
	r.mu.Unlock()
	if notify != nil {
		notify(p.request)
	}
}
func (r *workspaceRun) resolved(id json.RawMessage) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for k, v := range r.requests {
		if string(v.rpcID) == string(id) {
			delete(r.requests, k)
		}
	}
}
func (r *workspaceRun) take(q workspaceRequestFrame) (any, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	p, ok := r.requests[q.RequestID]
	if !ok || !slices.Contains(p.request.Actions, q.Decision) {
		return nil, errProviderChanged
	}
	frame, err := p.response(q)
	if err != nil {
		return nil, err
	}
	delete(r.requests, q.RequestID)
	return frame, nil
}
func (r *workspaceRun) act(ctx context.Context, session workspaceSession, q workspaceRequestFrame) (workspaceProviderResult, error) {
	out := workspaceProviderResult{Session: session}
	d := workspaceDelivery{frame: q, done: make(chan error, 1), ctx: ctx}
	select {
	case <-ctx.Done():
		return out, ctx.Err()
	case <-r.done:
		return out, errProviderChanged
	case r.deliver <- d:
	}
	select {
	case err := <-d.done:
		if err != nil {
			return out, err
		}
		out.State = "accepted"
		return out, nil
	case <-ctx.Done():
		return out, errProviderUnknown
	}
}
