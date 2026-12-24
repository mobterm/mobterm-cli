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

func (b *workspaceController) nativeChanges(ctx context.Context) string {
	b.mu.Lock()
	paths := b.files
	b.mu.Unlock()
	values := make([]string, 0, len(paths))
	for _, path := range paths {
		if ctx.Err() != nil {
			break
		}
		if info, err := os.Lstat(path); err == nil {
			values = append(values, path+" "+strconv.FormatInt(info.ModTime().UnixNano(), 10)+" "+strconv.FormatInt(info.Size(), 10))
		}
	}
	return runtimeWatchHash(values)
}
