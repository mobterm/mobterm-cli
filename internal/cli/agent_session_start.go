package cli

import (
	"context"
	"errors"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
)

func sessionDirectory(path string) (string, bool) {
	if !sessionDirectoryValid(path) {
		return "", false
	}
	if path == "~" || strings.HasPrefix(path, "~/") {
		home, err := os.UserHomeDir()
		if err != nil || !filepath.IsAbs(home) {
			return "", false
		}
		path = filepath.Join(home, path[1:])
	}
	physical, err := filepath.EvalSymlinks(path)
	if err != nil || !sessionDirectoryValid(physical) || !filepath.IsAbs(physical) {
		return "", false
	}
	stat, err := os.Stat(physical)
	return physical, err == nil && stat.IsDir()
}

// A dedicated socket means the server inherits the daemon's account,
// configuration and PATH, never another user's tmux environment. Launch in
// argv mode (at least two words) and pass the directory only as the process
// cwd. Verify tmux didn't fall back to HOME or / if the directory vanished.
// The shell fragment is fixed. No user text enters the command or format.
func (srv *agentSessionService) start(ctx context.Context, p Pair, q agentSessionRequest, r *agentSessionRecord, consent sessionConsent) {
	r.State, r.Error = "failed", "directory_unavailable"
	dir, ok := sessionDirectory(q.Directory)
	if !ok {
		return
	}
	r.Error = "agent_unavailable"
	budget := 16384
	launch, err := resolveAgentLaunch(ctx, q.Agent, &budget)
	if err != nil {
		return
	}
	r.Error = "tmux_unavailable"
	out, err := commandOutput(ctx, "tmux", "-V")
	v, ok := strings.CutPrefix(strings.TrimSpace(string(out)), "tmux ")
	if err != nil || !ok || checkTmuxVersion(v) != nil {
		return
	}
	base := filepath.Dir(runtimeSocket(srv.runtime))
	socket := filepath.Join(base, "a-"+digest(q.Operation)[:20])
	if _, err = os.Lstat(socket); !os.IsNotExist(err) || doctorDirectory(base) != nil {
		return
	}
	args := []string{"-u", "-f", "/dev/null", "-S", socket, "new-session", "-d", "-s", "mobterm-" + q.Agent,
		"-x", "100", "-y", "32", "-P", "-F", "#{pane_id}", "--", "/bin/sh", "-c",
		`[ . -ef "$MOBTERM_AGENT_CWD" ] || exit 1; unset MOBTERM_AGENT_CWD; exec "$@"`, "mobterm", launch.executable}
	args = append(args, launch.args...)
	if q.Agent == "codex" {
		// A shared app-server has no one-to-one relationship to this pane.
		args = append(args, "--no-daemon")
	}
	cmd := exec.CommandContext(ctx, "tmux", args...)
	cmd.Dir = dir
	cmd.Env = append(runtimeEnvironment(srv.store), "PATH="+launch.path, "PWD="+dir, "MOBTERM_AGENT_CWD="+dir)
	cmd.WaitDelay = 250 * time.Millisecond
	pane := &limitBuffer{limit: 128}
	cmd.Stdout = pane
	unlock, err := srv.store.lock(ctx)
	if err != nil {
		r.Error = "storage_unavailable"
		return
	}
	if !srv.authorized(ctx, q, p) || !consent.current(srv.store, p) {
		unlock()
		r.Error = "runtime_unavailable"
		return
	}
	err = cmd.Start()
	unlock()
	if err != nil {
		return
	}
	r.State, r.Error = "unknown", "outcome_unknown"
	if cmd.Wait() != nil {
		return
	}
	id := strings.TrimSpace(pane.String())
	if !tmuxPane.MatchString(id) {
		return
	}
	l, pid, err := captureTmuxProof(ctx, q.Installation, socket, id)
	if err != nil || l.validate() != nil {
		return
	}
	r.Target = sessionProcess{pid, l.OccupantID}
	r.State, r.Error = "running", ""
	r.Locator, r.Directory = &l, dir
}

// tmux can leave an inert socket after its last client and pane are gone.
// Only collect our exact private path when its server has also exited.
func removeExitedSessionSocket(rt runtimeRecord, r agentSessionRecord) {
	if r.Locator == nil || r.Start != r.Operation || r.Origin != rt.APIURL || !r.Target.gone() {
		return
	}
	socket := filepath.Join(filepath.Dir(runtimeSocket(rt)), "a-"+digest(r.Operation)[:20])
	server, _, _ := strings.Cut(r.Locator.ServerIdentity, ":")
	pid, err := strconv.Atoi(server)
	if err != nil || pid <= 1 || !errors.Is(syscall.Kill(pid, 0), syscall.ESRCH) || r.Locator.Namespace != socket || doctorDirectory(filepath.Dir(socket)) != nil {
		return
	}
	before, err := targetSocketInfo(socket)
	if err != nil {
		return
	}
	conn, err := net.DialTimeout("unix", socket, 50*time.Millisecond)
	if err == nil {
		conn.Close()
		return
	}
	if errors.Is(err, syscall.ECONNREFUSED) {
		if after, e := targetSocketInfo(socket); e == nil && os.SameFile(before, after) {
			_ = os.Remove(socket)
		}
	}
}
