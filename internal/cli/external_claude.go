package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"time"
)

// The JSON inventory includes both foreground and background sessions.
// Never parse the terminal display or the supervisor's private job files.
type claudeSessionStatus struct {
	SessionID, Kind, Cwd, Status, State, WaitingFor string
	StartedAt                                       int64
	PID                                             int
}

func (v claudeSessionStatus) phase() string {
	if v.Kind == "background" {
		switch v.State {
		case "done":
			return "idle"
		case "failed", "stopped":
			return ""
		case "working":
			return "busy"
		case "blocked":
			if v.Status != "waiting" {
				return ""
			}
		default:
			return ""
		}
	} else if v.Kind != "interactive" {
		return ""
	}
	if v.PID <= 1 {
		return ""
	}
	switch v.Status {
	case "waiting":
		switch v.WaitingFor {
		case "permission prompt", "sandbox request":
			return "waiting_approval"
		case "input needed", "worker request":
			return "waiting_input"
		}
	case "idle", "busy":
		return v.Status
	}
	return ""
}

func listClaudeSessions(ctx context.Context, s Store, l agentLaunch) (map[string]claudeSessionStatus, bool) {
	query, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	cmd := exec.CommandContext(query, l.executable, append(l.args, "agents", "--json", "--all")...)
	cmd.Dir = "/"
	cmd.Env = append(runtimeEnvironment(s), "PATH="+l.path, "PWD=/", "DISABLE_AUTOUPDATER=1", "CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC=1", "NO_COLOR=1")
	budget := 2 << 20
	data, err := probeCommand(cmd, &budget)
	var rows []claudeSessionStatus
	if err != nil || json.Unmarshal(data, &rows) != nil || rows == nil || len(rows) > 8192 {
		return nil, false
	}
	result := map[string]claudeSessionStatus{}
	for _, v := range rows {
		if !validConversationID("claude", v.SessionID) || v.StartedAt <= 0 || !filepath.IsAbs(v.Cwd) || !sessionDirectoryValid(v.Cwd) {
			continue
		}
		if _, dup := result[v.SessionID]; dup {
			result[v.SessionID] = claudeSessionStatus{}
			continue
		}
		result[v.SessionID] = v
	}
	return result, true
}

// Require one matching transcript and the original working directory.
func claudeExternalPath(ctx context.Context, v claudeSessionStatus) string {
	root := workspaceProviderRoot("claude")
	if root == "" || !validConversationID("claude", v.SessionID) {
		return ""
	}
	dir, err := os.OpenRoot(root)
	if err != nil {
		return ""
	}
	defer dir.Close()
	projects, err := workspaceOpenChild(dir, "projects", true)
	if err != nil {
		return ""
	}
	defer projects.Close()
	entries, err := projects.ReadDir(2049)
	if err != nil || len(entries) > 2048 {
		return ""
	}
	var path string
	for _, entry := range entries {
		if ctx.Err() != nil {
			return ""
		}
		if !entry.IsDir() {
			continue
		}
		rel := filepath.Join("projects", entry.Name(), v.SessionID+".jsonl")
		if _, err := dir.Lstat(rel); err != nil {
			continue
		}
		if path != "" {
			return ""
		}
		candidate := filepath.Join(root, rel)
		w, err := inspectWorkspaceFile("claude", candidate)
		if err != nil || w.NativeID != v.SessionID || w.Directory != filepath.Clean(v.Cwd) {
			return ""
		}
		path = candidate
	}
	return path
}

// busy -> idle is not proof of completion. Require a new root assistant
// record with an explicit final stop reason. No text is retained.
func claudeFinalTurn(path, id string, since int64) string {
	f, fi, err := workspaceNativeLog("claude", path)
	if err != nil {
		return ""
	}
	defer f.Close()
	n := min(int64(2<<20), fi.Size())
	data := make([]byte, n)
	if _, err = f.ReadAt(data, fi.Size()-n); err != nil || len(data) == 0 || data[len(data)-1] != '\n' {
		return ""
	}
	for lines := 0; lines < 256 && len(data) > 0; lines++ {
		data = bytes.TrimSpace(data)
		pos := bytes.LastIndexByte(data, '\n')
		line := data[pos+1:]
		var item struct {
			SessionID, UUID, Type                  string
			Timestamp                              time.Time
			IsSidechain, IsMeta, IsApiErrorMessage bool
			Message                                struct {
				StopReason string `json:"stop_reason"`
			}
		}
		if json.Unmarshal(line, &item) != nil || item.IsSidechain || item.SessionID != "" && item.SessionID != id {
			return ""
		}
		if item.Type == "user" {
			return ""
		}
		if item.Type == "assistant" {
			if item.SessionID != id || item.IsApiErrorMessage || item.IsMeta || !validHostTurn(item.UUID) ||
				item.Timestamp.Unix() < since || item.Timestamp.Unix() > time.Now().Unix()+5 {
				return ""
			}
			switch item.Message.StopReason {
			case "end_turn", "stop_sequence", "max_tokens":
				return item.UUID
			}
			return ""
		}
		if pos < 0 {
			break
		}
		data = data[:pos]
	}
	return ""
}

type claudeObservation struct {
	row   claudeSessionStatus
	since int64
}

func claudeChanges(ctx context.Context, s Store, l agentLaunch, previous map[string]claudeObservation,
	rows map[string]claudeSessionStatus, now int64, emit func(externalEvent)) map[string]claudeObservation {
	next := make(map[string]claudeObservation)
	for id, v := range rows {
		if ctx.Err() != nil {
			break
		}
		phase := v.phase()
		if phase == "" {
			continue
		}
		old := previous[id]
		same := old.row.StartedAt == v.StartedAt && old.row.Kind == v.Kind && old.row.Cwd == v.Cwd &&
			(old.row.PID == v.PID || v.Kind == "background")
		before := old.row.phase()
		since := now
		if same && before != "idle" {
			since = old.since
		}
		next[id] = claudeObservation{v, since}
		if same && before == phase {
			continue
		}
		if phase == "busy" || phase == "idle" && !same {
			continue
		}
		if v.PID > 1 {
			if _, err := classicProcessImage(ctx, v.PID, claudeBinaryName); err != nil {
				continue
			}
		}
		path := claudeExternalPath(ctx, v)
		if path == "" {
			continue
		}
		e := externalEvent{Agent: "claude", Session: id, Storage: path, At: now, State: phase}
		if phase == "idle" {
			e.Run = claudeFinalTurn(path, id, since)
			if e.Run == "" {
				continue
			}
			// When UserPromptSubmit and Stop were loaded, share the
			// idle_prompt hook's stable cycle identity for deduplication.
			cycles := map[string]claudeCycle{}
			key, err := claudeCycleKey(id, path)
			if err == nil && s.readJSON("claude-cycles.json", &cycles) == nil {
				cycle := cycles[key]
				if cycle.Updated >= since-10 && cycle.StopID != "" && cycle.Cycle != "" {
					e.Run, e.EventID = cycle.Cycle, "hook-cycle"
				}
			}
			e.State = "turn_completed"
		} else {
			e.RequestID = randomID()
			e.Live = func(ctx context.Context) bool {
				current, ok := listClaudeSessions(ctx, s, l)
				return ok && current[id] == v && current[id].phase() == phase
			}
		}
		emit(e)
	}
	return next
}

// An empty inventory is common on a host with Claude installed. Use only
// the registration directory's timestamp to wake the poller sooner. It
// cannot supply a session, its state, or any notification evidence.
type claudePoller struct {
	next, registered, expires time.Time
	launcher                  agentLaunch
	previous                  map[string]claudeObservation
}

func (p *claudePoller) poll(ctx context.Context, s Store, emit func(externalEvent)) {
	root := workspaceProviderRoot("claude")
	if root == "" {
		return
	}
	if projects, err := os.Stat(filepath.Join(root, "projects")); err != nil || !projects.IsDir() {
		p.previous = nil
		return
	}
	var stamp time.Time
	if fi, err := os.Lstat(filepath.Join(root, "sessions")); err == nil && fi.IsDir() {
		stamp = fi.ModTime()
	}
	now := time.Now()
	if now.Before(p.next) && stamp.Equal(p.registered) {
		return
	}
	p.next, p.registered = now.Add(2*time.Minute), stamp
	if now.After(p.expires) {
		probe, cancel := context.WithTimeout(ctx, 6*time.Second)
		l, ok := conversationLauncher(probe, "claude")
		cancel()
		if !ok {
			p.previous = nil
			return
		}
		p.launcher, p.expires = l, now.Add(5*time.Minute)
	}
	rows, ok := listClaudeSessions(ctx, s, p.launcher)
	if !ok {
		p.expires = time.Time{}
		return
	}
	p.previous = claudeChanges(ctx, s, p.launcher, p.previous, rows, now.Unix(), emit)
	for _, v := range p.previous {
		if v.row.phase() != "idle" {
			p.next = now.Add(5 * time.Second)
			return
		}
		if v.row.Kind == "interactive" {
			p.next = now.Add(15 * time.Second)
		}
	}
}

func observeClaude(ctx context.Context, s Store, emit func(externalEvent)) {
	var poller claudePoller
	for ctx.Err() == nil {
		poller.poll(ctx, s, emit)
		select {
		case <-ctx.Done():
			return
		case <-time.After(5 * time.Second):
		}
	}
}
