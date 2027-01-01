package cli

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"time"
)

// A native hook should not hold the computer's prompt for an absent phone.
// Presence only decides whether to wait. It cannot authorize a response.
type workspaceObserver struct {
	Binding string `json:"binding"`
	Expires int64  `json:"expires"`
}

func workspaceObserverPath(s Store, p Pair) string {
	return filepath.Join(s.Dir, workspaceStoreDir, digest(p.APIURL+"\x00"+p.InstallationID+"\x00"+p.PairID)+".observer")
}

func observingWorkspace(s Store, p Pair, margin int64) bool {
	var v workspaceObserver
	now := time.Now().Unix()
	return doctorReadJSON(workspaceObserverPath(s, p), 1024, &v) == nil && v.Binding == accessBinding(p) &&
		v.Expires > now+margin && v.Expires <= now+int64(runtimeWatchLease/time.Second)
}

func noteWorkspaceObserver(s Store, p Pair) {
	if observingWorkspace(s, p, 60) || checkUninstallFence(s) != nil {
		return
	}
	path := workspaceObserverPath(s, p)
	if ensureDir(filepath.Dir(path), true) != nil {
		return
	}
	data, err := json.Marshal(workspaceObserver{accessBinding(p), time.Now().Add(runtimeWatchLease).Unix()})
	if err == nil {
		_ = atomicWrite(path, data, 0600)
	}
}

// A native session can grow without a notification hook, for example when
// the daemon first sees a historical transcript. Watch just metadata for the
// most recent providers and their directories while the App has a lease.
func (b *workspaceController) observeNativeFiles(rows []workspaceSession) {
	set := map[string]bool{}
	for _, agent := range []string{"pi", "omp", "codex", "claude"} {
		root := workspaceProviderRoot(agent)
		if root == "" {
			continue
		}
		sub := "sessions"
		if agent == "claude" {
			sub = "projects"
		}
		dir := filepath.Join(root, sub)
		set[dir] = true
		if agent == "codex" {
			set[filepath.Join(dir, time.Now().Format("2006/01/02"))] = true
		}
	}
	if root := workspaceProviderRoot("antigravity"); root != "" {
		path := filepath.Join(root, "conversation_summaries.db")
		set[path], set[path+"-wal"] = true, true
	}
	if path := workspaceOpenCodeDB(); path != "" {
		set[path], set[path+"-wal"] = true, true
	}
	for _, row := range rows {
		if row.Storage != "" {
			set[row.Storage] = true
			set[filepath.Dir(row.Storage)] = true
		}
		if len(set) >= 512 {
			break
		}
	}
	paths := make([]string, 0, len(set))
	for path := range set {
		paths = append(paths, path)
	}
	slices.Sort(paths)
	b.mu.Lock()
	b.files = paths
	b.mu.Unlock()
}

// A phone can reopen history directly from a persisted session ID before
// discovery has run. Track the selected transcript with its bounded timeline
// even when the recent-files scan skips it or a later list replaces the scan.
func (c *workspaceTimelines) observeHistory(t *workspaceTimeline, r *workspaceRow) {
	c.mu.Lock()
	t.watchFile = r.Storage
	t.watchWAL = r.Session.Agent == "opencode"
	// These providers have one authoritative file per transcript. Shared
	// databases, live RPC threads and multi-chunk logs still require the
	// broad fingerprint when any of their sources changes.
	switch r.Session.Agent {
	case "claude", "pi", "omp":
		t.watchRow = runtimeWatchHash(r)
	}
	c.mu.Unlock()
}

// Discovery can change ownership, actions or followups without a file edit.
// Keep a fingerprint for just the recently observed timelines, so a directory
// commit affecting another session does not force a full transcript reread.
func (b *workspaceController) indexChanged(idx workspaceIndex) {
	b.timelines.mu.Lock()
	for id, t := range b.timelines.entries {
		if t.watchRow != "" {
			t.watchRow = runtimeWatchHash(idx.Rows[id])
		}
	}
	b.indexGeneration.Add(1)
	b.timelines.mu.Unlock()
}

func (b *workspaceController) nativeChanges(ctx context.Context) (string, map[string]string) {
	b.mu.Lock()
	paths := slices.Clone(b.files)
	b.mu.Unlock()
	b.timelines.mu.Lock()
	type target struct{ id, row string }
	selected := map[string][]target{}
	for id, t := range b.timelines.entries {
		if t.watchFile != "" {
			paths = append(paths, t.watchFile)
			if t.watchRow != "" {
				selected[t.watchFile] = append(selected[t.watchFile], target{digest(id), t.watchRow})
			}
			if t.watchWAL {
				paths = append(paths, t.watchFile+"-wal")
			}
		}
	}
	b.timelines.mu.Unlock()
	slices.Sort(paths)
	paths = slices.Compact(paths)
	values := make([]string, 0, len(paths))
	var transcripts map[string]string
	if len(selected) > 0 {
		transcripts = make(map[string]string, len(selected))
	}
	for _, path := range paths {
		if ctx.Err() != nil {
			break
		}
		var stamp string
		if info, err := os.Lstat(path); err == nil {
			stamp = path + " " + strconv.FormatInt(info.ModTime().UnixNano(), 10) + " " + strconv.FormatInt(info.Size(), 10)
			values = append(values, stamp)
		}
		for _, t := range selected[path] {
			transcripts[t.id] = t.row + stamp
		}
	}
	return runtimeWatchHash(values), transcripts
}
