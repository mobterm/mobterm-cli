package cli

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"
)

// A non-remote TUI may be the sole writer of a rollout. Never resume that
// thread in a second process. Its persisted native queue is the only input
// path here. The rollout handle identifies a candidate, not write authority.
func workspaceCodexOwners(ctx context.Context, rows []workspaceSession) map[string]sessionProcess {
	paths := map[string]bool{}
	for _, w := range rows {
		if w.State == "stopped" && w.Storage != "" && w.Agent == "codex" {
			paths[w.Storage] = true
		}
	}
	if len(paths) == 0 {
		return nil
	}
	owners := map[string]sessionProcess{}
	cache := map[int]sessionProcess{}
	note := func(pid int, path string) {
		if pid <= 1 || !paths[path] || ctx.Err() != nil {
			return
		}
		p, seen := cache[pid]
		if !seen {
			if birth, err := processIdentity(pid); err == nil && codexDaemonImage(ctx, pid) {
				p = sessionProcess{PID: pid, Birth: birth}
			}
			cache[pid] = p
		}
		if !p.valid() {
			return
		}
		if old, ok := owners[path]; ok && old != p {
			owners[path] = sessionProcess{}
			return
		}
		owners[path] = p
	}
	switch platformOS {
	case "darwin":
		// Limit lsof to rollout names already validated inside this account's
		// native store. Never parse command lines, terminal text or environments.
		args := []string{"-nP", "-a", "-u", strconv.Itoa(os.Geteuid()), "-Fpn", "--"}
		var batch []string
		size := 0
		flush := func() {
			if len(batch) == 0 || ctx.Err() != nil {
				return
			}
			cmd := exec.CommandContext(ctx, "/usr/sbin/lsof", append(args, batch...)...)
			cmd.Env = []string{"HOME=/", "PATH=/usr/bin:/bin", "LC_ALL=C"}
			out := &limitBuffer{limit: 1 << 20}
			cmd.Stdout = out
			// A nonzero exit can mean some files had no owners.
			_ = cmd.Run()
			pid := 0
			for line := range strings.SplitSeq(out.String(), "\n") {
				if len(line) < 2 {
					continue
				}
				switch line[0] {
				case 'p':
					pid, _ = strconv.Atoi(line[1:])
				case 'n':
					note(pid, line[1:])
				}
			}
			batch = nil
			size = 0
		}
		for path := range paths {
			if size+len(path) > 96<<10 {
				flush()
			}
			batch = append(batch, path)
			size += len(path) + 1
		}
		flush()
	default:
		// Linux and FreeBSD select native images via process metadata only.
		// ps emits PIDs and comm, never a command line or environment.
		cmd := exec.CommandContext(ctx, "/bin/ps", "-U", strconv.Itoa(os.Geteuid()), "-o", "pid=", "-o", "comm=")
		cmd.Env = []string{"PATH=/usr/bin:/bin", "LC_ALL=C"}
		budget := 1 << 20
		lines, err := probeCommand(cmd, &budget)
		if err != nil {
			return nil
		}
		for line := range strings.SplitSeq(string(lines), "\n") {
			fields := strings.Fields(line)
			if len(fields) != 2 || !codexShortExecutable(filepath.Base(fields[1])) {
				continue
			}
			pid, _ := strconv.Atoi(fields[0])
			if pid <= 1 || !codexDaemonImage(ctx, pid) {
				continue
			}
			if platformOS == "linux" {
				// Visit each Linux descriptor once, independent of history size.
				dir := filepath.Join("/proc", strconv.Itoa(pid), "fd")
				entries, err := os.ReadDir(dir)
				if err != nil {
					continue
				}
				for _, entry := range entries {
					if ctx.Err() != nil {
						return owners
					}
					path, err := os.Readlink(filepath.Join(dir, entry.Name()))
					if err == nil && paths[path] {
						note(pid, path)
					}
				}
				continue
			}
			for path := range paths {
				if ctx.Err() != nil {
					return owners
				}
				if nativeOpenDatabase(ctx, pid, path) {
					note(pid, path)
				}
			}
		}
	}
	return owners
}

func workspaceMarkEmbeddedCodex(ctx context.Context, rows []workspaceSession) {
	if embeddedCodexHome() == "" {
		return
	}
	owners := workspaceCodexOwners(ctx, rows)
	for i := range rows {
		row := &rows[i]
		if row.State != "stopped" {
			continue
		}
		p, ok := owners[row.Storage]
		if !ok {
			continue
		}
		mayReply := slices.Contains(row.Actions, "resume")
		row.Actions = nil
		row.State = "working"
		if !p.valid() {
			continue
		}
		_, terminal := codexProcessRole(ctx, p.PID)
		if mayReply && terminal && nativeForeground(ctx, p.PID) && workspaceFileIdentity(filepath.Join(embeddedCodexHome(), "queue_1.sqlite")) != "" {
			row.State = "idle"
			row.Actions = []string{"reply"}
			row.TextOnly = true
		}
		row.Revision = workspaceEmbeddedRevision(*row, p)
	}
}

func workspaceEmbeddedRevision(row workspaceSession, p sessionProcess) string {
	return digest(row.Revision + "/embedded/" + strconv.Itoa(p.PID) + "/" + p.Birth)
}

func workspaceCodexOwner(ctx context.Context, w workspaceSession) (sessionProcess, bool) {
	w.State = "stopped"
	p, ok := workspaceCodexOwners(ctx, []workspaceSession{w})[w.Storage]
	return p, ok
}

func workspaceEmbeddedCurrent(ctx context.Context, w workspaceSession, p sessionProcess) bool {
	header, err := inspectWorkspaceFile("codex", w.Storage)
	return err == nil && header.Binding == w.Binding && header.NativeID == w.NativeID && workspaceEmbeddedRevision(header, p) == w.Revision &&
		p.alive() && nativeForeground(ctx, p.PID) && nativeOpenDatabase(ctx, p.PID, w.Storage)
}

func workspaceReplyEmbedded(ctx context.Context, s Store, w workspaceSession, q workspaceRequestFrame, p sessionProcess) (workspaceProviderResult, error) {
	out := workspaceProviderResult{Session: w}
	if !p.valid() || q.Action != "reply" || w.Source != "external" || w.State != "idle" {
		return out, errors.New("session_busy")
	}
	if len(q.Attachments) > 0 || q.Model != "" || q.Options != nil || strings.TrimSpace(q.Text) == "" {
		return out, errProviderAction
	}
	home := embeddedCodexHome()
	if !workspaceEmbeddedCurrent(ctx, w, p) {
		return out, errProviderChanged
	}
	if _, terminal := codexProcessRole(ctx, p.PID); !terminal {
		return out, errProviderTarget
	}
	image, err := classicProcessImage(ctx, p.PID, codexExecutable)
	queue := embeddedQueue(ctx, home, p.PID)
	if err != nil || queue == nil || !runtimeProcessImage(ctx, p.PID, image) {
		return out, errProviderTarget
	}
	ctx, cancel := context.WithTimeout(ctx, 18*time.Second)
	defer cancel()
	// The private helper queries persisted metadata and appends to the native
	// queue only. It never subscribes, resumes, or starts this thread.
	c, err := startWorkspaceCodexChild(ctx, s, "/", agentLaunch{executable: image, path: "/usr/bin:/bin"})
	if err != nil {
		return out, err
	}
	defer c.close()
	return c.queueInTerminal(ctx, w, q, p, image, queue)
}

func (c *workspaceCodex) queueInTerminal(ctx context.Context, w workspaceSession, q workspaceRequestFrame, p sessionProcess, image string, queue os.FileInfo) (workspaceProviderResult, error) {
	out := workspaceProviderResult{Session: w}
	home := embeddedCodexHome()
	if c.home != home || !runtimeProcessImage(ctx, c.stdio.cmd.Process.Pid, image) {
		return out, errProviderTarget
	}
	thread, err := c.thread(ctx, w.NativeID, false)
	if err != nil || thread.Status.Type != "notLoaded" || string(thread.Source) != `"cli"` || thread.Path != w.Storage || thread.Originator != "codex-tui" {
		return out, errProviderTarget
	}
	last, err := c.latest(ctx, w.NativeID)
	if err != nil || last.Status != "completed" {
		return out, errProviderChanged
	}
	if _, err = c.appendPage(ctx, "thread/queue/list", w.NativeID, "", 1); err != nil {
		return out, errProviderUnavailable
	}
	after := embeddedQueue(ctx, home, p.PID, c.stdio.cmd.Process.Pid)
	if after == nil || !os.SameFile(after, queue) || !workspaceEmbeddedCurrent(ctx, w, p) || !runtimeProcessImage(ctx, p.PID, image) {
		return out, errProviderChanged
	}
	return workspaceQueueCodex(ctx, c, w, q)
}

func workspaceQueueCodex(ctx context.Context, c *workspaceCodex, w workspaceSession, q workspaceRequestFrame) (workspaceProviderResult, error) {
	out := workspaceProviderResult{Session: w}
	if len(q.Attachments) > 0 || q.Model != "" || q.Options != nil || strings.TrimSpace(q.Text) == "" {
		return out, errProviderAction
	}
	if err := workspaceBeforeNative(ctx); err != nil {
		return out, err
	}
	state, _, _ := c.appendOnce(ctx, w.NativeID, q.Operation, q.Text)
	switch state {
	case "queued":
		out.State = "queued"
		out.Session.Queued++
		return out, nil
	case "not_dispatched":
		return out, errProviderChanged
	default:
		return out, errProviderUnknown
	}
}
