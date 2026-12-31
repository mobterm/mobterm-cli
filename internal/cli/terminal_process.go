package cli

import (
	"context"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"golang.org/x/sys/unix"
)

// Candidates only. A foreground executable, launcher or registered adapter
// identifies the type of process to offer, never the thread on its screen.
type terminalJob struct {
	sessionProcess
	image string
	agent string
}

type terminalJobs map[int][]terminalJob

func terminalImageAgent(image string) string {
	name := filepath.Base(image)
	switch {
	case codexExecutable(name), codexShortExecutable(name):
		return "codex"
	case claudeBinaryName(image):
		return "claude"
	}
	for _, a := range agentAdapters {
		if name == a.launcher() || a.alternateCommand != "" && name == a.alternateCommand {
			return a.name
		}
	}
	return ""
}

func terminalLauncher(image string) bool {
	switch filepath.Base(image) {
	case "node", "nodejs", "bun":
		return true
	}
	return false
}

// Examine only the script position of a foreground launcher in a discovered
// pane. Do not match user prompts, a command in a shell or a model argument.
func terminalScriptAgent(script string) string {
	if !filepath.IsAbs(script) {
		return ""
	}
	if name := terminalImageAgent(script); name != "" {
		return name
	}
	switch {
	case strings.HasSuffix(script, "/@earendil-works/pi-coding-agent/dist/bundle/cli.js"),
		strings.HasSuffix(script, "/@mariozechner/pi-coding-agent/dist/cli.js"),
		strings.HasSuffix(script, "/@earendil-works/pi-coding-agent/dist/cli.js"):
		return "pi"
	case strings.HasSuffix(script, "/@oh-my-pi/pi-coding-agent/dist/cli.js"),
		strings.HasSuffix(script, "/@oh-my-pi/pi-coding-agent/src/cli.ts"):
		return "omp"
	case strings.HasSuffix(script, "/@anthropic-ai/claude-code/cli.js"):
		return "claude"
	case strings.HasSuffix(script, "/opencode-ai/bin/opencode"):
		return "opencode"
	}
	return ""
}

func foregroundTerminalJobs(ctx context.Context, s Store) (terminalJobs, error) {
	// Process titles and command lines may contain prompts. Use only the
	// executable name and numeric job-control fields for the account scan.
	uid := strconv.Itoa(os.Geteuid())
	raw, err := commandOutput(ctx, "/bin/ps", "-U", uid, "-ww", "-o", "uid=", "-o", "pid=", "-o", "pgid=", "-o", "tpgid=", "-o", "comm=")
	if err != nil {
		return nil, err
	}
	registered := map[sessionProcess]string{}
	if hosts, err := loadNativeHosts(s); err == nil && len(hosts) <= 256 {
		for _, h := range hosts {
			if nativeCompletionAgent(h.Agent) {
				registered[sessionProcess{h.PID, h.Birth}] = h.Agent
			}
		}
	}
	jobs := terminalJobs{}
	for line := range strings.SplitSeq(string(raw), "\n") {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		f := strings.Fields(line)
		if len(f) < 5 || f[0] != uid || f[2] != f[3] {
			continue
		}
		pid, err := strconv.Atoi(f[1])
		group, _ := strconv.Atoi(f[2])
		if err != nil || pid <= 1 || group <= 1 {
			continue
		}
		sid, err := unix.Getsid(pid)
		if err != nil || sid <= 1 {
			continue
		}
		birth, err := processIdentity(pid)
		if err != nil {
			continue
		}
		p := sessionProcess{pid, birth}
		image := terminalImageName(pid, strings.Join(f[4:], " "))
		agent := registered[p]
		if agent == "" {
			agent = terminalImageAgent(image)
		}
		if agent != "" || terminalLauncher(image) {
			jobs[sid] = append(jobs[sid], terminalJob{p, image, agent})
		}
	}
	return jobs, nil
}

func (jobs terminalJobs) pane(ctx context.Context, sid int) (terminalPane, bool) {
	var pane terminalPane
	// Prefer the native process over its npm parent.
	for _, job := range jobs[sid] {
		agent := job.agent
		if agent == "" && terminalLauncher(job.image) {
			if pane.Agent != "" {
				continue
			}
			agent = terminalScriptAgent(terminalScript(ctx, job.PID))
		}
		if agent == "" || agent == "codex" && !terminalCodexTUI(ctx, job.PID) {
			continue
		}
		if !job.alive() {
			continue
		}
		if pane.Agent != "" && pane.Agent != agent {
			return terminalPane{}, false
		}
		pane = terminalPane{PID: job.PID, Birth: job.Birth, Agent: agent}
	}
	if pane.Agent == "" {
		return terminalPane{}, false
	}
	return pane, true
}

func terminalCodexTUI(ctx context.Context, pid int) bool {
	_, tui := codexProcessRole(ctx, pid)
	return tui
}

func (p *terminalPane) project(ctx context.Context, hint string) {
	// Multiplexer cwd is only a local ranking hint, never an executable path.
	p.Directory = ""
	if filepath.IsAbs(hint) && sessionDirectoryValid(hint) {
		p.Directory = hint
	} else if path := terminalProcessDirectory(ctx, p.PID); filepath.IsAbs(path) && sessionDirectoryValid(path) {
		p.Directory = path
	}
}

func (p terminalPane) alive(ctx context.Context, sid int) bool {
	current, err := unix.Getsid(p.PID)
	return err == nil && current == sid && nativeForeground(ctx, p.PID) && (sessionProcess{p.PID, p.Birth}).alive()
}
