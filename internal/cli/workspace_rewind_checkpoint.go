package cli

import (
	"context"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"time"
)

func validHistoryCheckpoint(value string) bool {
	if len(value) != 40 && len(value) != 64 {
		return false
	}
	_, err := hex.DecodeString(value)
	return err == nil && value == strings.ToLower(value)
}

// Never save a patch, copy an untracked file, create a stash, touch the
// index, move a branch or run a user-supplied checkout filter. This is only
// a pointer to a Git commit that already exists on the host.
func historyRepository(ctx context.Context, dir string) bool {
	if home, _ := sessionDirectory("~"); dir == home || dir == "/" {
		return false
	}
	if info, err := os.Lstat(filepath.Join(dir, ".git")); err != nil || info.Mode()&os.ModeSymlink != 0 {
		return false
	}
	top, err := workspaceGit(ctx, dir, "rev-parse", "--show-toplevel")
	if err != nil || top != dir {
		return false
	}
	names, err := workspaceGitRaw(ctx, dir, "config", "--name-only", "-z", "--list")
	if err != nil {
		return false
	}
	for name := range strings.SplitSeq(strings.ToLower(names), "\x00") {
		if strings.HasPrefix(name, "filter.") || (strings.HasPrefix(name, "submodule.") && name != "submodule.recurse") || name == "extensions.partialclone" || name == "core.sparsecheckout" {
			return false
		}
	}
	return true
}

func historyCommit(ctx context.Context, dir string) string {
	oid, err := workspaceGit(ctx, dir, "--no-replace-objects", "rev-parse", "--verify", "HEAD^{commit}")
	if err != nil || !validHistoryCheckpoint(oid) {
		return ""
	}
	return oid
}

func (srv *agentSessionService) captureHistoryCheckpoint(ctx context.Context, w workspaceSession, q workspaceRequestFrame) string {
	if w.Source != "managed" || w.Agent != "codex" || q.RequestID != "" {
		return ""
	}
	ctx, cancel := context.WithTimeout(ctx, 1200*time.Millisecond)
	defer cancel()
	dir := w.Directory
	if !historyRepository(ctx, dir) {
		return ""
	}
	oid := historyCommit(ctx, dir)
	if oid == "" {
		return ""
	}
	entries, err := workspaceGitRaw(ctx, dir, "ls-files", "-v", "-z", "--stage")
	if err != nil {
		return ""
	}
	for entry := range strings.SplitSeq(entries, "\x00") {
		if entry != "" && (!strings.HasPrefix(entry, "H ") || strings.HasPrefix(entry, "H 160000 ")) {
			return ""
		}
	}
	status, err := workspaceGitRaw(ctx, dir, "status", "--porcelain=v1", "-z", "--untracked-files=normal", "--ignore-submodules=none")
	if err != nil || status != "" || historyCommit(ctx, dir) != oid {
		return ""
	}
	return oid
}

func rewindDirectory(dir, operation string) string {
	return filepath.Join(filepath.Dir(dir), filepath.Base(dir)+"-mobterm-"+operation)
}

func restoreHistoryCheckpoint(ctx context.Context, dir, project, operation, oid string) (string, error) {
	if !runtimeBusinessUUID(operation) || !validHistoryCheckpoint(oid) || project == "" || conversationWorkspace(dir) != project || !historyRepository(ctx, dir) {
		return "", errProviderTarget
	}
	current, err := workspaceGit(ctx, dir, "--no-replace-objects", "rev-parse", "--verify", oid+"^{commit}")
	if err != nil || current != oid {
		return "", errProviderTarget
	}
	if err = workspaceBeforeNative(ctx); err != nil {
		return "", err
	}
	path := rewindDirectory(dir, operation)
	if conversationWorkspace(dir) != project || os.Mkdir(path, 0700) != nil {
		return "", errWorkspaceFile
	}
	reserved, err := os.Lstat(path)
	if err != nil || !reserved.IsDir() || conversationWorkspace(dir) != project {
		return "", errWorkspaceFile
	}
	// An interrupted checkout can leave a worktree. Never clean or reuse
	// that path automatically, even after the sender lost the receipt.
	if _, err = workspaceGit(ctx, dir, "--no-replace-objects", "worktree", "add", "--detach", "--", path, oid); err != nil {
		return "", errors.New("worktree_failed")
	}
	after, err := os.Lstat(path)
	if err != nil || conversationWorkspace(dir) != project || !os.SameFile(reserved, after) || conversationWorkspace(path) == "" || historyCommit(ctx, path) != oid {
		return "", errProviderUnknown
	}
	return path, nil
}

// Only a verified fork can move the newly created session to a sibling worktree.
func bindRewoundProject(r *workspaceRow, w *workspaceSession, m workspaceSession, q workspaceRequestFrame) {
	if m.ID != w.ID || m.Parent != q.SessionID || m.Agent != "codex" || w.Agent != "codex" || m.NativeID == "" ||
		m.Directory != rewindDirectory(w.Directory, q.Operation) || !workspaceProjectRoot(r) {
		return
	}
	project := conversationWorkspace(m.Directory)
	if project != "" && workspaceBindingMatches(m, project) {
		r.Project, w.Directory = project, m.Directory
	}
}
