package cli

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"golang.org/x/sys/unix"
)

// Discovery is bounded and confined to the configured user's native session
// stores. A directory name, mtime or process name is never a conversation ID.
func workspaceProviderRoot(agent string) string {
	var path string
	switch agent {
	case "codex", "claude":
		config, err := configPath(agent)
		if err != nil {
			return ""
		}
		path = filepath.Dir(config)
	case "pi":
		config, err := nativeConfigPath(agent)
		if err != nil {
			return ""
		}
		path = filepath.Dir(filepath.Dir(config))
	case "omp":
		sessions, err := ompSessionsDirectory()
		if err != nil {
			return ""
		}
		path = filepath.Dir(sessions)
	case "antigravity":
		home, err := os.UserHomeDir()
		if err != nil {
			return ""
		}
		path = filepath.Join(home, ".gemini", "antigravity-cli")
	case "opencode":
		path = os.Getenv("XDG_DATA_HOME")
		if path == "" {
			h, err := os.UserHomeDir()
			if err != nil {
				return ""
			}
			path = filepath.Join(h, ".local", "share")
		}
		path = filepath.Join(path, "opencode")
	}
	if !filepath.IsAbs(path) {
		return ""
	}
	resolved, err := filepath.EvalSymlinks(path)
	if err != nil || resolved == "/" {
		return ""
	}
	return resolved
}

func workspaceNativeLog(agent, path string) (*os.File, os.FileInfo, error) {
	root := workspaceProviderRoot(agent)
	if root == "" || !filepath.IsAbs(path) || filepath.Clean(path) != path || filepath.Ext(path) != ".jsonl" {
		return nil, nil, errProviderTarget
	}
	rel, err := filepath.Rel(root, path)
	if err != nil {
		return nil, nil, errProviderTarget
	}
	parts := strings.Split(rel, "/")
	switch agent {
	case "codex":
		if len(parts) != 5 || parts[0] != "sessions" || !metadataDatePart(parts[1], 0) || !metadataDatePart(parts[2], 1) || !metadataDatePart(parts[3], 2) {
			return nil, nil, errProviderTarget
		}
	case "claude":
		if len(parts) != 3 || parts[0] != "projects" {
			return nil, nil, errProviderTarget
		}
	case "pi", "omp":
		if len(parts) != 3 || parts[0] != "sessions" {
			return nil, nil, errProviderTarget
		}
	default:
		return nil, nil, errProviderTarget
	}
	dir, err := os.OpenRoot(root)
	if err != nil {
		return nil, nil, errProviderTarget
	}
	defer dir.Close()
	f, err := workspaceOpenChild(dir, rel, false)
	if err != nil {
		return nil, nil, errProviderTarget
	}
	fi, err := f.Stat()
	st, statErr := os.Lstat(path)
	if err != nil || statErr != nil || fi.Size() == 0 || !os.SameFile(fi, st) || workspaceFileIdentity(path) == "" {
		f.Close()
		return nil, nil, errProviderTarget
	}
	return f, fi, nil
}

func (scan *workspaceProviderScan) discoverWorkspaceFiles(ctx context.Context, agent string) []workspaceSession {
	root := workspaceProviderRoot(agent)
	if root == "" {
		scan.incomplete = true
		return nil
	}
	sub, depth := "sessions", 1
	if agent == "claude" {
		sub = "projects"
	}
	if agent == "codex" {
		depth = 3
	}
	dir, err := os.OpenRoot(root)
	if err != nil {
		scan.incomplete = true
		return nil
	}
	defer dir.Close()
	type candidate struct {
		path    string
		updated int64
	}
	var files []candidate
	budget := 8192
	var walk func(string, int)
	walk = func(rel string, level int) {
		if budget <= 0 || ctx.Err() != nil {
			scan.skip(filepath.Join(root, rel))
			return
		}
		f, err := workspaceOpenChild(dir, rel, true)
		if err != nil {
			scan.skip(filepath.Join(root, rel))
			return
		}
		entries, err := f.ReadDir(budget)
		f.Close()
		if err != nil && err != io.EOF {
			scan.skip(filepath.Join(root, rel))
			return
		}
		budget -= len(entries)
		if budget == 0 {
			scan.skip(filepath.Join(root, rel))
		}
		if agent == "codex" {
			slices.SortFunc(entries, func(a, b os.DirEntry) int { return strings.Compare(b.Name(), a.Name()) })
		}
		for _, e := range entries {
			if ctx.Err() != nil {
				return
			}
			if e.Type()&os.ModeSymlink != 0 || !workspaceSafePath(e.Name()) {
				continue
			}
			path := filepath.Join(rel, e.Name())
			if level < depth {
				if e.IsDir() && (agent != "codex" || metadataDatePart(e.Name(), level)) {
					walk(path, level+1)
				}
				continue
			}
			if !strings.HasSuffix(e.Name(), ".jsonl") || e.IsDir() {
				continue
			}
			fi, err := dir.Lstat(path)
			if err == nil && fi.Mode().IsRegular() {
				files = append(files, candidate{filepath.Join(root, path), fi.ModTime().UnixNano()})
			} else if err != nil {
				scan.skip(filepath.Join(root, path))
			}
		}
	}
	walk(sub, 0)
	slices.SortFunc(files, func(a, b candidate) int {
		if a.updated > b.updated {
			return -1
		}
		if b.updated > a.updated {
			return 1
		}
		return strings.Compare(a.path, b.path)
	})
	// The previous immutable scan is scoped to the daemon and provider.
	// Bound memory to one generation of the 256 discovery candidates.
	var previous map[string]workspaceHeader
	next := make(map[string]workspaceHeader)
	srv, _ := ctx.Value(sessionServiceKey{}).(*agentSessionService)
	if srv != nil {
		srv.board.mu.Lock()
		previous = srv.board.headers[agent]
		srv.board.mu.Unlock()
		defer func() {
			if ctx.Err() != nil {
				return
			}
			srv.board.mu.Lock()
			defer srv.board.mu.Unlock()
			if srv.board.headers == nil {
				srv.board.headers = make(map[string]map[string]workspaceHeader)
			}
			srv.board.headers[agent] = next
		}()
	}
	var rows []workspaceSession
	byID := map[string]int{}
	// Large inline media in a Claude header must not multiply the scan
	// budget by the number of candidates. Reserve ordinary reads for all.
	extra := int64(64 << 20)
	for _, v := range files[:min(len(files), workspaceDiscoveryLimit)] {
		if ctx.Err() != nil {
			break
		}
		row, err := workspaceFileSummary(ctx, agent, v.path, &extra, previous, next)
		if err != nil {
			scan.skip(v.path)
			continue
		}
		if index, ok := byID[row.NativeID]; ok {
			// A reverted or copied transcript is readable but not an unambiguous
			// CLI resume target.
			rows[index].Actions = nil
			row.Actions = nil
		}
		byID[row.NativeID] = len(rows)
		rows = append(rows, row)
	}
	return rows
}

const (
	workspaceHeaderBytes       = 128 << 10
	workspaceClaudeHeaderBytes = 32 << 20
	workspaceHistoryTailBytes  = 32 << 20
)

// A later spelling of the same field must not override the session, project
// or sidechain flag. Do not decode media or take identity from nested fields.
type workspaceHeaderField[T string | bool] struct {
	value T
	seen  bool
}

func (v *workspaceHeaderField[T]) UnmarshalJSON(raw []byte) error {
	if v.seen || len(raw) > 6*4096+2 || bytes.Equal(raw, []byte("null")) {
		return errProviderTarget
	}
	v.seen = true
	return json.Unmarshal(raw, &v.value)
}

func workspaceClaudeHeader(row *workspaceSession, file string, line []byte) error {
	var h struct {
		SessionID, Cwd, Type workspaceHeaderField[string]
		IsSidechain, IsMeta  workspaceHeaderField[bool]
	}
	if json.Unmarshal(line, &h) != nil || h.IsSidechain.value {
		return errProviderTarget
	}
	if id := h.SessionID.value; id != "" {
		if id+".jsonl" != file {
			return errProviderTarget
		}
		if h.Cwd.value != "" && row.NativeID == "" {
			row.NativeID, row.Directory = id, h.Cwd.value
		}
	}
	if row.NativeID != "" && !h.IsMeta.value && h.Type.value == "user" && len(line) <= workspaceHeaderBytes {
		var m struct{ Message struct{ Content string } }
		if json.Unmarshal(line, &m) == nil {
			row.Summary = cleanMessageSummary(m.Message.Content)
		}
	}
	return nil
}

func workspacePiHeader(row *workspaceSession, file string, line []byte) error {
	var h struct {
		Type, ID, Cwd, Origin, ForkTrigger workspaceHeaderField[string]
		AdditionalDirectories              []string
	}
	if json.Unmarshal(line, &h) != nil || h.Type.value != "session" || h.ID.value == "" ||
		!(strings.HasSuffix(file, "_"+h.ID.value+".jsonl") || file == h.ID.value+".jsonl") {
		return errProviderTarget
	}
	if row.Agent == "omp" && (h.Origin.value != "" || h.ForkTrigger.value == "task" || len(h.AdditionalDirectories) != 0) {
		return errProviderTarget
	}
	row.NativeID, row.Directory = h.ID.value, h.Cwd.value
	return nil
}

// During discovery, read only display text. Inline media and tool data
// are decoded separately when the user actually opens a conversation.
func workspacePiSummary(raw json.RawMessage) string {
	var m struct {
		Role    string
		Content json.RawMessage
	}
	if json.Unmarshal(raw, &m) != nil || m.Role != "user" {
		return ""
	}
	var text string
	if json.Unmarshal(m.Content, &text) == nil {
		return cleanMessageSummary(text)
	}
	var parts []struct{ Type, Text string }
	if json.Unmarshal(m.Content, &parts) == nil {
		for _, part := range parts {
			if part.Type == "text" && part.Text != "" {
				return cleanMessageSummary(part.Text)
			}
		}
	}
	return ""
}

func inspectWorkspaceFile(agent, path string) (workspaceSession, error) {
	extra := int64(workspaceClaudeHeaderBytes - workspaceHeaderBytes)
	return inspectWorkspaceFileBudget(context.Background(), agent, path, &extra)
}

// Cache only header fields and a bounded public preview. Never cache access
// checks, project bindings, provider ownership, actions or transcript bodies.
// Direct history, resume and terminal operations parse their own fresh header.
type workspaceHeaderStamp struct {
	dev, inode        uint64
	size              int64
	modified, changed unix.Timespec
}

func workspaceHeaderIdentity(f *os.File) (workspaceHeaderStamp, bool) {
	var st unix.Stat_t
	if unix.Fstat(int(f.Fd()), &st) != nil {
		return workspaceHeaderStamp{}, false
	}
	return workspaceHeaderStamp{uint64(st.Dev), uint64(st.Ino), st.Size, st.Mtim, st.Ctim}, true
}

type workspaceHeader struct {
	stamp                        workspaceHeaderStamp
	nativeID, directory, summary string
	ompSlot                      bool
	preview, projectPreview      workspacePreview
}

func inspectWorkspaceFileBudget(ctx context.Context, agent, path string, extra *int64) (workspaceSession, error) {
	return workspaceFileSummary(ctx, agent, path, extra, nil, nil)
}

func workspaceFileSummary(ctx context.Context, agent, path string, extra *int64, previous, next map[string]workspaceHeader) (workspaceSession, error) {
	row := workspaceSession{Source: "external", State: "stopped", Agent: agent, Storage: path}
	f, fi, err := workspaceNativeLog(agent, path)
	if err != nil {
		return row, err
	}
	defer f.Close()
	row.Updated = fi.ModTime().Unix()
	var stamp workspaceHeaderStamp
	var available bool
	if next != nil {
		stamp, available = workspaceHeaderIdentity(f)
	}
	cached, ok := previous[path]
	if ok && available && cached.stamp == stamp {
		row.NativeID, row.Directory, row.Summary = cached.nativeID, cached.directory, cached.summary
	} else {
		if err := readWorkspaceHeader(ctx, agent, f, fi, extra, &row, &cached.ompSlot); err != nil {
			return row, err
		}
		cached = workspaceHeader{stamp: stamp, nativeID: row.NativeID, directory: row.Directory, summary: row.Summary, ompSlot: cached.ompSlot}
		if available {
			cached.preview, cached.projectPreview = workspaceFilePreviews(ctx, f, fi.Size(), row)
			after, valid := workspaceHeaderIdentity(f)
			available = valid && after == stamp
		}
	}
	if available {
		row.setPreview(cached.preview)
		row.projectPreview = cached.projectPreview
		next[path] = cached
	}
	if dir, ok := sessionDirectory(row.Directory); ok {
		row.Directory = dir
	}
	row.Title = providerTitle(row.Summary, row.Directory)
	row.sample = &workspaceActivitySample{Stamp: fi.ModTime().UnixNano(), Size: fi.Size()}
	project := conversationWorkspace(row.Directory)
	row.Binding = workspaceProviderBinding(row, project)
	if current, e := os.Lstat(path); row.Binding == "" || e != nil || !os.SameFile(fi, current) {
		return row, errProviderTarget
	}
	row.Revision = digest(fmt.Sprintf("%s/%d/%d", row.Binding, fi.ModTime().UnixNano(), fi.Size()))
	if agent == "omp" {
		// In a shared store only the OMP title slot distinguishes the
		// otherwise compatible Pi v3 journal from an OMP session.
		if !cached.ompSlot && workspaceProviderRoot("pi") == workspaceProviderRoot("omp") {
			return row, errProviderTarget
		}
		row.State = "unknown"
	} else if project != "" {
		row.Actions = []string{"resume"}
	}
	return row, nil
}

func readWorkspaceHeader(ctx context.Context, agent string, f *os.File, fi os.FileInfo, extra *int64, row *workspaceSession, ompSlot *bool) error {
	limit := min(fi.Size(), workspaceHeaderBytes)
	if agent == "claude" {
		limit = min(fi.Size(), workspaceClaudeHeaderBytes, workspaceHeaderBytes+*extra)
	}
	input := &io.LimitedReader{R: f, N: limit}
	defer func() { *extra -= max(0, limit-input.N-workspaceHeaderBytes) }()
	scan := bufio.NewScanner(input)
	scan.Buffer(make([]byte, 8<<10), int(limit)+1)
	scan.Split(func(data []byte, eof bool) (int, []byte, error) {
		if ctx.Err() != nil {
			return 0, nil, ctx.Err()
		}
		// Hitting a byte budget in the middle of a row is never an EOF.
		return bufio.ScanLines(data, eof && limit == fi.Size())
	})
	*ompSlot = false
headers:
	for scan.Scan() {
		line := scan.Bytes()
		var h struct {
			Type             string
			Message, Payload json.RawMessage
		}
		if agent != "claude" && json.Unmarshal(line, &h) != nil {
			break
		}
		switch agent {
		case "claude":
			if workspaceClaudeHeader(row, fi.Name(), line) != nil {
				// The writer may still be appending the next record.
				// Its partial bytes cannot supply identity or a title.
				if row.NativeID != "" && !json.Valid(line) {
					break headers
				}
				return errProviderTarget
			}
		case "pi", "omp":
			if row.NativeID == "" {
				if err := workspacePiHeader(row, fi.Name(), line); err != nil {
					return err
				}
			} else if h.Type == "session" {
				return errProviderTarget
			} else if h.Type == "title" {
				// OMP v3 writes a fixed title slot after the session header.
				// Pi and OMP can both inherit PI_CODING_AGENT_DIR.
				if agent == "pi" {
					return errProviderTarget
				}
				var slot struct {
					V     int
					Title string
				}
				if json.Unmarshal(line, &slot) != nil || slot.V != 1 {
					return errProviderTarget
				}
				*ompSlot = true
				row.Summary = cleanMessageSummary(slot.Title)
			} else if h.Type == "message" {
				row.Summary = workspacePiSummary(h.Message)
			}
		case "codex":
			switch h.Type {
			case "session_meta":
				var p struct {
					ID, Cwd, Source string
					Parent          string `json:"parent_thread_id"`
					Session         string `json:"session_id"`
				}
				if json.Unmarshal(h.Payload, &p) != nil || !codexRolloutForThread(fi.Name(), p.ID) || p.Parent != "" ||
					p.Session != "" && p.Session != p.ID || !slices.Contains([]string{"cli", "vscode", "exec", "appServer"}, p.Source) {
					return errProviderTarget
				}
				row.NativeID, row.Directory = p.ID, p.Cwd
			case "event_msg":
				if event := workspaceCodexFileMessage("", row.NativeID, h.Type, h.Payload, 0, nil); event.Role == "user" {
					for _, block := range event.Blocks {
						if block.Text != "" {
							row.Summary = cleanMessageSummary(codexPreview(block.Text))
							break
						}
					}
				}
			}
		}
		if row.NativeID != "" {
			// Extra bytes serve only to establish identity. Keep title
			// discovery inside the ordinary prefix for every provider.
			used := limit - input.N
			if row.Summary != "" || used >= workspaceHeaderBytes && limit > workspaceHeaderBytes {
				break
			}
			if limit > workspaceHeaderBytes {
				limit, input.N = workspaceHeaderBytes, workspaceHeaderBytes-used
			}
		}
	}
	if scan.Err() != nil || !validConversationID(agent, row.NativeID) || !filepath.IsAbs(row.Directory) || !sessionDirectoryValid(row.Directory) {
		return errProviderTarget
	}
	return nil
}

func checkWorkspaceHistory(ctx context.Context, session workspaceSession) error {
	if session.Agent == "opencode" {
		for _, r := range new(workspaceProviderScan).discoverOpenCodeWorkspace(ctx) {
			if r.NativeID == session.NativeID && r.Revision == session.Revision && r.Binding == session.Binding {
				return nil
			}
		}
		return errProviderChanged
	}
	row, err := inspectWorkspaceFile(session.Agent, session.Storage)
	if err != nil || row.NativeID != session.NativeID || row.Binding != session.Binding || row.Revision != session.Revision {
		return errProviderChanged
	}
	return nil
}

func readWorkspaceFile(ctx context.Context, session workspaceSession) ([]workspaceMessage, error) {
	extra := int64(workspaceClaudeHeaderBytes - workspaceHeaderBytes)
	header, err := inspectWorkspaceFileBudget(ctx, session.Agent, session.Storage, &extra)
	if err != nil || header.NativeID != session.NativeID || header.Directory != session.Directory || header.Binding != session.Binding {
		return nil, errProviderTarget
	}
	f, fi, err := workspaceNativeLog(session.Agent, session.Storage)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	if !workspaceBindingMatches(session, conversationWorkspace(session.Directory)) {
		return nil, errProviderChanged
	}
	// Keep a bounded tail for large transcripts. Ignore the first partial row.
	raw, start, err := workspaceReadTail(f, fi)
	if err != nil {
		return nil, errProviderTarget
	}
	if session.firstPrompt != nil && start > 0 && (session.Agent == "claude" || session.Agent == "codex") {
		// A small independent head read can recover the original request
		// even after tool output pushed it out of the history window.
		// Pi and OMP need the active branch, which a prefix cannot prove.
		head := make([]byte, 1<<20)
		if _, err := f.ReadAt(head, 0); err == nil {
			if _, err := workspaceFileMessages(ctx, session, head[:bytes.LastIndexByte(head, '\n')+1], 0); err != nil {
				return nil, err
			}
		}
	}
	out, err := workspaceFileMessages(ctx, session, raw, start)
	if err == nil && session.sample != nil && session.sample.Stamp == 0 {
		*session.sample = workspaceActivitySample{Stamp: fi.ModTime().UnixNano(), Size: fi.Size()}
	}
	return out, err
}

func workspaceFileMessages(ctx context.Context, session workspaceSession, raw []byte, start int64) ([]workspaceMessage, error) {
	var out []workspaceMessage
	captureFirst := start == 0 && session.firstPrompt != nil
	// Results can arrive out of order. Resolve only IDs from this
	// transcript and turn, preserving the original call's position.
	calls := make(map[string]*workspaceBlock)
	if session.Agent == "pi" || session.Agent == "omp" {
		raw = workspacePiBranch(raw, session.Agent == "omp")
	}
	for line := range bytes.Lines(raw) {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		key := fmt.Sprintf("%s/%d", session.NativeID, start)
		start += int64(len(line))
		var e struct {
			SessionID, Type, UUID, ID, Timestamp, Cwd string
			IsSidechain, IsMeta                       bool
			Message, Payload                          json.RawMessage
		}
		if json.Unmarshal(line, &e) != nil || e.IsMeta || e.IsSidechain || e.SessionID != "" && e.SessionID != session.NativeID {
			continue
		}
		at := session.Updated
		if t, err := time.Parse(time.RFC3339Nano, e.Timestamp); err == nil {
			at = t.Unix()
		}
		complete := func(result workspaceBlock) {
			if tool := calls[result.ToolID]; tool != nil {
				tool.State, tool.Text = result.State, result.Text
				tool.delegation(session.Agent, tool.ToolID, at)
				tool.taskResults(session.Agent, tool.ToolID, e.Message, at)
				delete(calls, result.ToolID)
			}
		}
		var m workspaceMessage
		switch session.Agent {
		case "claude":
			if e.Type != "user" && e.Type != "assistant" {
				continue
			}
			if (session.Source == "managed" || session.firstPrompt != nil) && e.Cwd != "" && e.Cwd != session.Directory {
				// Do not splice a different project (or its later, unscoped
				// messages) into the managed conversation.
				if dir, ok := sessionDirectory(e.Cwd); !filepath.IsAbs(e.Cwd) || !ok || dir != session.Directory {
					return out, nil
				}
			}
			if e.UUID != "" {
				key = session.NativeID + "/" + e.UUID
			}
			var media workspaceMessage
			m, media = providerConversationParts(key, e.Message, at, complete)
			if media.ID != "" {
				out = append(out, media)
			}
		case "pi", "omp":
			if e.Type != "message" {
				continue
			}
			if e.ID != "" {
				key = session.NativeID + "/" + e.ID
			}
			m = providerConversationMessage(key, e.Message, at, complete)
		case "codex":
			m = projectCodexReplies(workspaceCodexFileMessage(key, session.NativeID, e.Type, e.Payload, at, calls))
		}
		if m.Role == "user" && len(m.Blocks) != 0 {
			if captureFirst {
				session.captureFirstPrompt([]workspaceMessage{m})
				captureFirst = false
			}
			clear(calls)
		}
		for i, b := range m.Blocks {
			if b.ToolID != "" {
				m.Blocks[i].delegation(session.Agent, b.ToolID, at)
				calls[b.ToolID] = &m.Blocks[i]
			}
		}
		if m.Usage != nil && len(m.Blocks) == 0 && len(out) > 0 {
			for i := len(out) - 1; i >= 0; i-- {
				if out[i].Role != "system" {
					out[i].Usage = m.Usage
					break
				}
			}
		}
		if len(m.Blocks) > 0 {
			// A rollout can include both the Responses summary and the
			// public Reasoning item for one step. Don't repeat adjacent copies.
			if len(out) > 0 && m.Blocks[0].Category == "reasoning" {
				previous := out[len(out)-1].Blocks[0]
				if previous.Category == "reasoning" && previous.Text == m.Blocks[0].Text && !previous.Partial && !m.Blocks[0].Partial {
					continue
				}
			}
			out = append(out, m)
		}
		if len(out) > 4096 {
			// Drop references to trimmed calls too. A late result should
			// never create an attachment without its original tool row.
			for _, old := range out[:1024] {
				for i, b := range old.Blocks {
					if b.ToolID != "" && calls[b.ToolID] == &old.Blocks[i] {
						delete(calls, b.ToolID)
					}
				}
			}
			out = out[1024:]
		}
	}
	return out, nil
}

func workspaceReadTail(f *os.File, fi os.FileInfo) ([]byte, int64, error) {
	start := max(0, fi.Size()-workspaceHistoryTailBytes)
	// The exact bounded size is known. Avoid growing and copying the entire
	// buffer repeatedly on each history sample, and reject a concurrent shrink.
	raw := make([]byte, fi.Size()-start)
	_, err := f.ReadAt(raw, start)
	if start > 0 {
		_, raw, _ = bytes.Cut(raw, []byte("\n"))
		start = fi.Size() - int64(len(raw))
	}
	return raw, start, err
}

func workspacePiBranch(raw []byte, omp bool) []byte {
	type link struct {
		ID, ParentID string
		ActiveLeafID json.RawMessage
		Line         []byte
	}
	nodes := map[string]link{}
	last := ""
	for line := range bytes.Lines(raw) {
		var n link
		if json.Unmarshal(line, &n) == nil && n.ID != "" {
			n.Line = line
			nodes[n.ID] = n
			last = n.ID
			// OMP can append late usage for a different branch without
			// selecting it. An explicit null clears the active leaf.
			if omp && n.ActiveLeafID != nil {
				last = ""
				if json.Unmarshal(n.ActiveLeafID, &last) != nil {
					return nil
				}
			}
		}
	}
	var branch [][]byte
	for last != "" {
		node, ok := nodes[last]
		if !ok {
			break
		}
		branch = append(branch, node.Line)
		delete(nodes, last)
		last = node.ParentID
	}
	slices.Reverse(branch)
	return bytes.Join(branch, nil)
}

type codexRolloutItem struct {
	ID       string
	Metadata struct {
		Turn string `json:"turn_id"`
	} `json:"internal_chat_message_metadata_passthrough"`
	Type, Name, Message, Result, Status string
	Arguments, Input, Output, Summary   json.RawMessage
	CallID                              string `json:"call_id"`
	Thread                              string `json:"thread_id"`
	Turn                                string `json:"turn_id"`
	Item                                struct {
		ID, Type, Kind, Delivery, Text, Query string
		Summary                               json.RawMessage `json:"summary_text"`
		Action, Results                       json.RawMessage
		Questions                             json.RawMessage
		Moderation                            *codexQuestionModeration
		Content                               []struct{ Type, Text, URL string }
	}
	Info struct {
		Total struct {
			Input  int64 `json:"input_tokens"`
			Output int64 `json:"output_tokens"`
		} `json:"total_token_usage"`
		Last struct {
			Total int64 `json:"total_tokens"`
		} `json:"last_token_usage"`
		Window int64 `json:"model_context_window"`
	}
}

func (p *codexRolloutItem) webSearch() bool {
	return p.Item.Type == "WebSearch" || p.Item.Type == "Extension" && p.Item.Kind == "web.search"
}

func workspaceCodexFileMessage(key, thread, kind string, raw json.RawMessage, at int64, calls map[string]*workspaceBlock) workspaceMessage {
	var p codexRolloutItem
	if json.Unmarshal(raw, &p) != nil {
		return workspaceMessage{}
	}
	if kind == "event_msg" && p.Type == "item_completed" && p.Item.Type == "SubAgentActivity" && p.Thread == thread && nativeInteractionID(p.Turn) && nativeInteractionID(p.Item.ID) {
		return codexStoredActivity(thread, p.Turn, p.Item.ID, raw, at)
	}
	return p.message(key, thread, kind, at, calls)
}

func (p *codexRolloutItem) message(key, thread, kind string, at int64, calls map[string]*workspaceBlock) workspaceMessage {
	if kind == "event_msg" {
		switch p.Type {
		case "task_started", "task_complete", "turn_aborted":
			clear(calls)
		case "item_completed":
			if p.Thread != thread || !nativeInteractionID(p.Turn) || !nativeInteractionID(p.Item.ID) {
				return workspaceMessage{}
			}
			itemKey := thread + "/" + p.Turn + "/" + p.Item.ID
			switch p.Item.Type {
			case "Plan":
				if p.Item.Text != "" {
					return providerMsg(itemKey, "system", at, providerBody("markdown", "plan", p.Item.Text, providerBodyLimit))
				}
			case "Reasoning":
				if summary := codexReasoningSummary(p.Item.Summary); summary != "" {
					return providerMsg(itemKey, "system", at, providerBody("markdown", "reasoning", summary, providerBodyLimit))
				}
			}
			if p.webSearch() {
				b := workspaceBlock{Kind: "tool", Name: "webSearch", State: "completed"}
				b.codexSearch(p.Item.Query, p.Item.Action, p.Item.Results)
				if b.ToolInput != "" || b.Text != "" {
					return providerMsg(itemKey, "tool", at, b)
				}
			}
			role := map[string]string{"UserMessage": "user", "AgentMessage": "assistant"}[p.Item.Type]
			if role == "" {
				return workspaceMessage{}
			}
			m := providerMsg(itemKey, role, at)
			if role == "user" {
				m.TurnID = codexHistoryTurn(thread, p.Turn)
			}
			for _, part := range p.Item.Content {
				switch part.Type {
				case "text", "Text":
					if part.Text != "" {
						m.Blocks = append(m.Blocks, providerTextBlock(role, part.Text))
					}
				case "image", "Image":
					if b, ok := providerInlineImage(part.URL); ok {
						m.Blocks = append(m.Blocks, b)
					}
				}
			}
			if role == "assistant" && p.Item.Delivery == "async" && len(m.Blocks) == 0 {
				if text := codexQuestionFallback(p.Item.Questions, p.Item.Moderation); text != "" {
					m.Blocks = append(m.Blocks, providerTextBlock(role, text))
				}
			}
			return m
		case "user_message":
			return providerMsg(key, "user", at, providerTextBlock("user", p.Message))
		case "agent_message":
			return providerMsg(key, "assistant", at, providerTextBlock("assistant", p.Message))
		case "token_count":
			if p.Info.Total.Input > 0 {
				return workspaceMessage{Usage: &workspaceUsage{Input: p.Info.Total.Input, Output: p.Info.Total.Output, Context: p.Info.Last.Total, Limit: p.Info.Window}}
			}
		}
	}
	if kind == "response_item" && (p.Thread == "" || p.Thread == thread) {
		switch p.Type {
		case "reasoning":
			if summary := codexReasoningSummary(p.Summary); summary != "" {
				return providerMsg(key, "system", at, providerBody("markdown", "reasoning", summary, providerBodyLimit))
			}
		case "function_call", "custom_tool_call":
			input := p.Arguments
			if p.Type == "custom_tool_call" {
				input = p.Input
			}
			tool := workspaceBlock{Kind: "tool", Name: providerText(p.Name, 128),
				State: providerText(p.Status, 64), ToolInput: workspaceToolValue(input)}
			if nativeInteractionID(p.CallID) {
				tool.ToolID = p.Type + "/" + p.CallID
			}
			return providerMsg(key, "tool", at, tool)
		case "function_call_output", "custom_tool_call_output":
			// Parallel calls can finish in any order. The bounded tail may
			// also start after the invocation, leaving an orphan result.
			id := strings.TrimSuffix(p.Type, "_output") + "/" + p.CallID
			if call := calls[id]; call != nil {
				delete(calls, id)
				var media []workspaceBlock
				call.Text, media = workspaceConversationContent(p.Output)
				if p.Type == "function_call_output" {
					call.codexAgentResult(thread, at)
				}
				if len(media) != 0 {
					return providerMsg(key, "tool", at, media...)
				}
			}
		case "image_generation_call":
			if b, ok := providerInlineImage(p.Result); ok {
				return providerMsg(key, "assistant", at, b)
			}
		}
	}
	return workspaceMessage{}
}

func providerConversationMessage(key string, raw json.RawMessage, at int64, complete func(workspaceBlock)) workspaceMessage {
	m, _ := providerConversationParts(key, raw, at, complete)
	return m
}

// Claude can wrap a tool result and ordinary user text in the same envelope.
// Keep their ownership distinct and place the tool media in the previous turn.
func providerConversationParts(key string, raw json.RawMessage, at int64, complete func(workspaceBlock)) (workspaceMessage, workspaceMessage) {
	var extra workspaceMessage
	var v struct {
		Role, ToolCallID string
		IsError          bool
		Content          json.RawMessage
		Usage            struct {
			InputTokens                int64 `json:"input_tokens"`
			OutputTokens               int64 `json:"output_tokens"`
			Input, Output, TotalTokens int64
			Cost                       struct{ Total float64 }
		}
	}
	if json.Unmarshal(raw, &v) != nil || v.Role != "user" && v.Role != "assistant" && v.Role != "toolResult" {
		return workspaceMessage{}, extra
	}
	m := providerMsg(key, v.Role, at)
	if v.Role == "toolResult" {
		m.Role = "tool"
		m.Blocks = workspaceConversationResult(v.ToolCallID, v.Content, v.IsError, complete)
		return m, extra
	}
	var text string
	var blocks []struct {
		workspaceInlineMedia
		ID, Text, Name            string
		Content, Input, Arguments json.RawMessage
		ToolUseID                 string `json:"tool_use_id"`
		IsError                   bool   `json:"is_error"`
	}
	if json.Unmarshal(v.Content, &text) == nil && text != "" {
		m.Blocks = append(m.Blocks, providerTextBlock(v.Role, text))
	} else if json.Unmarshal(v.Content, &blocks) == nil {
		var toolMedia []workspaceBlock
		for _, part := range blocks {
			switch part.Type {
			case "text":
				if part.Text != "" {
					m.Blocks = append(m.Blocks, providerTextBlock(v.Role, part.Text))
				}
			case "tool_use", "toolCall":
				if v.Role != "assistant" {
					continue
				}
				input := part.Input
				if part.Type == "toolCall" {
					input = part.Arguments
				}
				call := workspaceBlock{Kind: "tool", Name: providerText(part.Name, 128), ToolInput: workspaceToolValue(input)}
				if nativeInteractionID(part.ID) {
					call.ToolID = part.ID
				}
				m.Blocks = append(m.Blocks, call)
			case "tool_result":
				// Claude wraps a tool result in a user event. Never echo its
				// text as a message from the person using the app.
				if v.Role == "user" {
					media := workspaceConversationResult(part.ToolUseID, part.Content, part.IsError, complete)
					toolMedia = append(toolMedia, media[:min(len(media), 8-len(toolMedia))]...)
				}
			case "image", "audio", "video", "file", "document":
				if b, ok := part.media(); ok {
					m.Blocks = append(m.Blocks, b)
				}
			}
			if len(m.Blocks) >= 128 {
				break
			}
		}
		if len(toolMedia) != 0 {
			if len(m.Blocks) == 0 {
				m.Role, m.Blocks = "tool", toolMedia
			} else {
				extra = providerMsg(key+"\x00media", "tool", m.Created, toolMedia...)
			}
		}
	}
	u := v.Usage
	if u.InputTokens+u.OutputTokens+u.Input+u.Output > 0 {
		m.Usage = &workspaceUsage{Input: max(u.InputTokens, u.Input), Output: max(u.OutputTokens, u.Output), Context: u.TotalTokens, CostUSD: u.Cost.Total}
	}
	return m, extra
}

func workspaceConversationResult(id string, content json.RawMessage, failed bool, complete func(workspaceBlock)) []workspaceBlock {
	text, media := workspaceConversationContent(content)
	if complete != nil && nativeInteractionID(id) {
		result := workspaceBlock{Kind: "tool", ToolID: id, Text: text, State: "completed"}
		if failed {
			result.State = "failed"
		}
		complete(result)
	}
	return media
}

// Pull text and media out of the provider’s content array in order.
func workspaceConversationContent(raw json.RawMessage) (string, []workspaceBlock) {
	var text string
	if json.Unmarshal(raw, &text) == nil {
		return text, nil
	}
	var parts []struct {
		workspaceInlineMedia
		Text  string
		Image string `json:"image_url"`
	}
	if json.Unmarshal(raw, &parts) != nil {
		return "", nil
	}
	var blocks []workspaceBlock
	var lines []string
	for _, part := range parts {
		switch part.Type {
		case "text", "input_text", "output_text", "inputText", "outputText":
			lines = append(lines, part.Text)
			continue
		case "input_image":
			part.Type, part.ImageURL = "inputImage", part.Image
		case "resource":
			if part.Resource.Text != "" {
				lines = append(lines, part.Resource.Text)
			}
		}
		if len(blocks) < 8 {
			if media, ok := part.media(); ok {
				blocks = append(blocks, media)
			}
		}
	}
	return strings.Join(lines, "\n"), blocks
}

// The app server may omit custom calls, generated images or web searches.
// Match the physical session and native turn before merging.
func workspaceCodexStoredItems(ctx context.Context, session workspaceSession) map[string]codexStoredTurn {
	if session.Storage == "" || session.Agent != "codex" {
		return nil
	}
	header, err := inspectWorkspaceFile("codex", session.Storage)
	if err != nil || header.NativeID != session.NativeID || header.Binding != session.Binding {
		return nil
	}
	f, fi, err := workspaceNativeLog("codex", session.Storage)
	if err != nil {
		return nil
	}
	defer f.Close()
	if !workspaceBindingMatches(session, conversationWorkspace(session.Directory)) {
		return nil
	}
	raw, _, err := workspaceReadTail(f, fi)
	if err != nil {
		return nil
	}
	items := map[string]codexStoredTurn{}
	turnID, after := "", ""
	calls := make(map[string]*workspaceBlock)
	for line := range bytes.Lines(raw) {
		if ctx.Err() != nil {
			return nil
		}
		if !bytes.Contains(line, []byte(`"custom_tool_call`)) && !bytes.Contains(line, []byte(`"image_generation_call"`)) &&
			!bytes.Contains(line, []byte(`"task_started"`)) && !bytes.Contains(line, []byte(`"task_complete"`)) &&
			!bytes.Contains(line, []byte(`"turn_aborted"`)) && !bytes.Contains(line, []byte(`"item_completed"`)) {
			continue
		}
		var event struct {
			Type, Timestamp string
			Payload         codexRolloutItem
		}
		if json.Unmarshal(line, &event) != nil {
			continue
		}
		p := event.Payload
		at := session.Updated
		if ts, err := time.Parse(time.RFC3339Nano, event.Timestamp); err == nil {
			at = ts.Unix()
		}
		if event.Type == "event_msg" {
			switch p.Type {
			case "task_started", "task_complete", "turn_aborted":
				clear(calls)
				turnID, after = "", ""
				if p.Type == "task_started" && nativeInteractionID(p.Turn) && (p.Thread == "" || p.Thread == session.NativeID) {
					turnID = p.Turn
				}
			case "item_completed":
				if p.Turn == turnID && p.Thread == session.NativeID && nativeInteractionID(p.Item.ID) && (p.Item.Type == "UserMessage" || p.Item.Type == "AgentMessage") {
					after = digest(session.NativeID + "/" + turnID + "/" + p.Item.ID)
				}
				if p.webSearch() && (turnID == "" || p.Turn == turnID) {
					// A clipped tail can start after task_started. An item with
					// both native IDs still identifies its own thread and turn.
					m := p.message("", session.NativeID, event.Type, at, calls)
					if len(m.Blocks) != 0 {
						saved := items[p.Turn]
						saved.tools = append(saved.tools, codexStoredTool{after, m})
						items[p.Turn] = saved
					}
				}
			}
			continue
		}
		if event.Type != "response_item" || p.Thread != "" && p.Thread != session.NativeID {
			continue
		}
		switch p.Type {
		case "image_generation_call":
			turn := p.Metadata.Turn
			if p.Status != "completed" || !nativeInteractionID(turn) || !nativeInteractionID(p.ID) {
				continue
			}
			if b, ok := providerInlineImage(p.Result); ok {
				saved := items[turn]
				saved.images = append(saved.images, providerMsg(session.NativeID+"/"+turn+"/"+p.ID, "assistant", at, b))
				items[turn] = saved
			}
		case "custom_tool_call", "custom_tool_call_output":
			if turnID == "" || !nativeInteractionID(p.CallID) || p.Metadata.Turn != "" && p.Metadata.Turn != turnID || p.Turn != "" && p.Turn != turnID {
				continue
			}
			key := session.NativeID + "/" + turnID + "/" + p.CallID
			m := p.message(key, session.NativeID, event.Type, at, calls)
			if len(m.Blocks) == 0 {
				continue
			}
			saved := items[turnID]
			if p.Type == "custom_tool_call" {
				calls[m.Blocks[0].ToolID] = &m.Blocks[0]
			} else {
				m.ID = digest(key + "/media")
			}
			saved.tools = append(saved.tools, codexStoredTool{after, m})
			items[turnID] = saved
		}
	}
	return items
}

func workspaceImageIncluded(messages []workspaceMessage, image workspaceMessage) bool {
	for _, m := range messages {
		if m.Role != "assistant" {
			continue
		}
		for _, b := range m.Blocks {
			if b.Kind == "image" && (m.ID == image.ID || bytes.Equal(b.Data, image.Blocks[0].Data)) {
				return true
			}
		}
	}
	return false
}
