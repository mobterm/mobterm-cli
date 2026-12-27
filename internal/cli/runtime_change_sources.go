package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"syscall"
	"time"
)

// An immutable process version does not need polling. Only inspect the
// installed slot and local policy that can change within this run epoch.
// Full image checks and service manager probes stay on the managed read.
func seedRuntimeHostWatch(ctx context.Context, r runtimeRecord) {
	if g, ok := ctx.Value(runtimeBusinessContextKey{}).(*runtimeBusinessGate); ok && ctx.Value(runtimeWatchContextKey{}) != nil {
		g.watchDigest = runtimeHostDigest(r, g.Capability)
	}
}

func runtimeHostDigest(r runtimeRecord, capability string) string {
	var generation string
	if officialInstallPath(r.Executable) {
		p, err := readInstallProvenance(r.Executable)
		if err == nil && p.Generation != "untracked" && sameImageNode(p.FileID, imageFileID(r.Executable)) {
			generation = p.Generation
		}
	}
	// Observe registration class, never token values or probe timestamps.
	d := serviceDefinition(r, r.ServiceToken)
	fields := []any{generation, r.PolicySource, r.ServiceToken != "", d != nil, d != nil && d.System}
	if capability == runtimeLifecycleCapability {
		fields = append(fields, r.SupervisionRevision != "", r.Recovery.Count)
	}
	return runtimeWatchHash(fields)
}

// Ignore changing terminal activity, output size, titles and Agent revisions.
// Hash the same topology projection for the initial read and later samples.
func runtimeDirectoryDigest(result map[string]any) string {
	var rows []string
	appendRow := func(fields ...any) {
		body, _ := json.Marshal(fields)
		rows = append(rows, string(body))
	}
	if panes, ok := result["panes"].([]discoveryPane); ok {
		for _, p := range panes {
			appendRow(p.ServerIdentity, p.SessionID, p.SessionName, p.WindowID, p.WindowName, p.WindowIndex, p.PaneID, p.PaneIndex)
		}
	}
	if sessions, ok := result["sessions"].([]directorySession); ok {
		for _, s := range sessions {
			appendRow(s.Name, s.Running)
		}
		if status, ok := result["status"].(directoryStatus); ok {
			appendRow(status.Session, status.Running)
		}
	}
	if snapshot, ok := result["snapshot"].(map[string]any); ok {
		appendRow(result["server_identity"])
		for _, group := range []string{"workspaces", "tabs", "panes"} {
			items, _ := snapshot[group].([]map[string]json.RawMessage)
			for _, row := range items {
				appendRow(group, row["workspace_id"], row["tab_id"], row["pane_id"], row["terminal_id"], row["number"], row["label"])
			}
		}
	}
	slices.Sort(rows)
	b, _ := json.Marshal(rows)
	return nativeDigest(b)
}

func watchDirectory(ctx context.Context, s Store, f runtimeWorkspaceFrame) string {
	tools, err := readWorkspaceTools(s)
	if err != nil {
		return "unavailable"
	}
	q, err := f.query(tools)
	if err != nil {
		return "unavailable"
	}
	ctx, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	result, err := q.discover(ctx, f.Operation)
	if ctx.Err() != nil {
		return ""
	}
	if err != nil {
		return "unavailable"
	}
	if raw, ok := result["snapshot"].(json.RawMessage); ok {
		result["snapshot"], err = directorySnapshot(raw)
		if err != nil {
			return "unavailable"
		}
	}
	return runtimeDirectoryDigest(result)
}

// Record metadata before the managed inspection so a concurrent installation
// cannot slip between the returned snapshot and the first scheduled poll.
func seedAgentWatch(ctx context.Context, s Store, selected string) {
	if g, ok := ctx.Value(runtimeBusinessContextKey{}).(*runtimeBusinessGate); ok && ctx.Value(runtimeWatchContextKey{}) != nil {
		g.watchDigest = watchAgentDigest(s, selected)
	}
}

// Inspect metadata only. Do not execute Agent/version probes, load config
// contents or run repairs in the background. The next managed read provides
// the actual health and version under its own fresh grant.
func watchAgentDigest(s Store, selected string) string {
	search, _ := absoluteProbePath(os.Getenv("PATH"))
	exe, _ := os.Executable()
	var fields []string
	for _, spec := range agentAdapters {
		agent := spec.name
		if selected != "" && agent != selected {
			continue
		}
		paths, _ := integrationPaths(s, exe, agent)
		if path, err := agentEntry(agent, search); err == nil {
			paths = append(paths, path)
		} else if !errors.Is(err, exec.ErrNotFound) {
			// Discovery distinguishes a broken launcher from an absent one.
			fields = append(fields, agent, "unusable_launcher")
		}
		// A Pi launcher can stay unchanged while its selected package is
		// replaced. Observe the metadata only, just as for the executable.
		if pkg := os.Getenv("PI_PACKAGE_DIR"); agent == "pi" && pkg != "" {
			if path, err := absolutePiPackageDir(pkg); err == nil {
				paths = append(paths, filepath.Join(path, "package.json"))
			}
		}
		for _, path := range paths {
			info, err := os.Stat(path)
			if err != nil {
				continue
			}
			st := info.Sys().(*syscall.Stat_t)
			fields = append(fields, path, fmt.Sprint(st.Dev, st.Ino, info.Mode(), info.Size(), info.ModTime().UnixNano()))
		}
	}
	b, _ := json.Marshal(fields)
	return nativeDigest(b)
}

func (w runtimeWatch) accessDigest(s Store) string {
	rows, err := readAccess(s)
	if err != nil {
		return ""
	}
	var data any
	if row, ok := rows[w.pair]; ok {
		if row.Binding != w.binding {
			return ""
		}
		data = []any{row.Generation, row.Revision, row.Enabled, row.PiGate}
	} else {
		legacy := map[string]any{}
		if legacyAccessSnapshot(s, w.pair, legacy) != nil {
			return ""
		}
		data = []any{legacy["legacy_approvals"], legacy["legacy_interactions"], legacy["legacy_replies"]}
	}
	return runtimeWatchHash(data)
}

func runtimeWatchHash(data any) string {
	b, _ := json.Marshal(data)
	return nativeDigest(b)
}

func (w runtimeWatch) jobDigest(ctx context.Context, s Store, key string, connected runtimeRecord) (string, bool) {
	row, err := getQuickJob(s, w.job)
	if err != nil || row.KeyDigest != w.jobKeyDigest || !row.permitsRuntimePair(w.pair) {
		return "", true
	}
	if row.State != "running" || goneQuickProcess(row.Worker, row.WorkerBirth) {
		return "finished", true
	}
	streams := quickStreams(ctx)
	if w.jobStateOnly || w.streamRequest != "" && !streams.allowed(w, false) {
		return w.digest, false
	}
	live, ok := readQuickProgress(ctx, row)
	if !ok {
		return "", false
	}
	current := "running:" + live.Nonce
	if w.streamRequest != "" && current != w.digest {
		streams.push(ctx, s, key, connected, w, live)
	}
	return current, false
}
