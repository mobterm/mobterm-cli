package cli

import (
	"bufio"
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"time"
)

// An embedded TUI owns the rollout. The private app-server can only inspect
// persisted metadata and the queue for the verified thread. It never loads,
// resumes, starts or interrupts a turn. The TUI consumes the native queue.
type codexStdio struct {
	cmd               *exec.Cmd
	cancel            context.CancelFunc
	input, output     *os.File
	image, path, turn string
	queue             os.FileInfo
	target            sessionCloseTarget
	request           agentSessionRequest
}

func (h *codexStdio) matchesTurn(t codexLatestTurn) bool {
	now := time.Now().Unix()
	return t.ID == h.turn && t.Status == "completed" && t.CompletedAt > now-embeddedAppendTTL && t.CompletedAt <= now+1
}

func (c *codexRPC) close() {
	if c.stdio == nil {
		_ = c.conn.Close()
		return
	}
	stdio := c.stdio
	_ = stdio.input.Close()
	_ = stdio.output.Close()
	timer := time.AfterFunc(500*time.Millisecond, stdio.cancel)
	_ = stdio.cmd.Wait()
	timer.Stop()
	stdio.cancel()
}

func embeddedCodexHome() string {
	config, err := configPath("codex")
	if err != nil || !filepath.IsAbs(config) {
		return ""
	}
	home, err := filepath.EvalSymlinks(filepath.Dir(config))
	if err != nil {
		return ""
	}
	return home
}

func registerEmbeddedAppend(s Store, installation string, process sessionProcess, a Activity, now int64) string {
	source := codexRuntimeSource{Embedded: true, Installation: installation, Home: embeddedCodexHome(),
		UID: os.Geteuid(), PeerPID: process.PID, PeerBirth: process.Birth}
	id, _ := registerAppendSource(s, source, a.Session, a.Run, now, now)
	return id
}

var errEmbeddedSource = errors.New("codex_thread_identity_unverified")

// A custom sqlite_home can give two processes the same transcript directory
// but independent queues. Both tested releases use this file for submissions.
// Check only descriptor ownership and file identity. Never read SQLite data
// or synthesize a queue if a newer release changes its storage.
func embeddedQueue(ctx context.Context, home string, pids ...int) os.FileInfo {
	path := filepath.Join(home, "queue_1.sqlite")
	before, err := os.Lstat(path)
	if err != nil || !before.Mode().IsRegular() {
		return nil
	}
	for _, pid := range pids {
		if !nativeOpenDatabase(ctx, pid, path) {
			return nil
		}
	}
	after, err := os.Lstat(path)
	if err != nil || !os.SameFile(before, after) {
		return nil
	}
	return before
}

func dialEmbeddedAppend(ctx context.Context, s Store, p Pair, f replyFrame, r *appendSource) (*codexRPC, error) {
	source := r.Runtime
	logical, err := logicalSession("codex", r.Thread)
	if err != nil || !source.Embedded || source.Socket != "" || source.UID != os.Geteuid() ||
		source.Home == "" || source.Home != embeddedCodexHome() || !codexRolloutUUID.MatchString(r.Turn) {
		return nil, errEmbeddedSource
	}
	q := agentSessionRequest{agentSessionID: agentSessionID{V: 1, Installation: source.Installation, Pair: p.PairID, Origin: f.Origin},
		Agent: "codex", Session: audienceSession(p, logical), Event: f.Event, Envelope: f.Envelope}
	target, ok := closeTarget(s, p, q, nil)
	if !ok || target.codexThread != r.Thread || target.process != (sessionProcess{source.PeerPID, source.PeerBirth}) ||
		!target.verify(ctx, s, p, q) {
		return nil, errEmbeddedSource
	}
	// Never select a PATH launcher, a hook-supplied executable or a project
	// config. Prove the original image before starting and the child image
	// before trusting a response. No environment or argv carries user input.
	image, err := classicProcessImage(ctx, target.process.PID, codexExecutable)
	queue := embeddedQueue(ctx, source.Home, target.process.PID)
	if err != nil || queue == nil || !runtimeProcessImage(ctx, target.process.PID, image) || !target.process.alive() {
		return nil, errEmbeddedSource
	}
	childIn, input, err := os.Pipe()
	if err != nil {
		return nil, errEmbeddedSource
	}
	output, childOut, err := os.Pipe()
	if err != nil {
		childIn.Close()
		input.Close()
		return nil, errEmbeddedSource
	}
	childCtx, cancel := context.WithTimeout(ctx, 12*time.Second)
	cmd := exec.CommandContext(childCtx, image, "app-server", "--listen", "stdio://")
	cmd.Args[0] = "codex"
	cmd.Stdin, cmd.Stdout, cmd.Dir = childIn, childOut, "/"
	cmd.Env = append(runtimeEnvironment(s), "CODEX_HOME="+source.Home, "OTEL_SDK_DISABLED=true")
	err = cmd.Start()
	childIn.Close()
	childOut.Close()
	if err != nil {
		cancel()
		input.Close()
		output.Close()
		return nil, errEmbeddedSource
	}
	const limit = 2 << 20
	client := &codexRPC{reader: bufio.NewReaderSize(output, limit+1), frameLimit: limit, remainingRead: 2 * limit,
		stdio: &codexStdio{cmd: cmd, cancel: cancel, input: input, output: output,
			image: image, queue: queue, turn: r.Turn, target: target, request: q}}
	if !runtimeProcessImage(ctx, cmd.Process.Pid, image) {
		client.close()
		return nil, errEmbeddedSource
	}
	return client.initialize(ctx, &source)
}

// The same native session must still be selected after network and RPC I/O.
// Re-read the retained event before the durable append claim so a SessionEnd
// or a conversation switch cannot grant a new write to a replacement host.
func (c *codexRPC) checkAppendOwner(ctx context.Context, s Store, p Pair, source codexRuntimeSource) error {
	if c.stdio == nil {
		return c.checkRuntimeOwner(ctx, source)
	}
	helper := c.stdio
	target, ok := closeTarget(s, p, helper.request, nil)
	if !ok || target != helper.target || !target.process.alive() || c.home != source.Home || c.home != embeddedCodexHome() ||
		!runtimeProcessImage(ctx, target.process.PID, helper.image) || !nativeForeground(ctx, target.process.PID) ||
		helper.path == "" || inspectCodexRollout(ctx, target.codexThread, target.process.PID, helper.path) != codexOriginRoot {
		return errEmbeddedSource
	}
	queue := embeddedQueue(ctx, c.home, target.process.PID, helper.cmd.Process.Pid)
	if queue == nil || !os.SameFile(queue, helper.queue) {
		return errEmbeddedSource
	}
	log, err := sessionLog(s, source.Installation)
	if err != nil {
		return errEmbeddedSource
	}
	for _, prior := range log {
		if prior.Target == target.process && (prior.State == "closing" || prior.State == "closed" || prior.State == "unknown") {
			return errEmbeddedSource
		}
	}
	return nil
}
