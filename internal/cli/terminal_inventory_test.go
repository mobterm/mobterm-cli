package cli

import (
	"context"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestTerminalInventoryAgentNames(t *testing.T) {
	for image, agent := range map[string]string{
		"/opt/codex":                            "codex",
		"/bin/codex-aarch64-unknown-linux-musl": "codex",
		"/usr/local/claude/versions/2.1.358":    "claude",
		"/bin/opencode":                         "opencode", "/bin/opencode2": "opencode",
		"/opt/pi": "pi", "/bin/agy": "antigravity", "/opt/omp": "omp",
		"/opt/agent-codex": "", "node": "", "claude-agent": "", "/bin/bash": "",
	} {
		if terminalImageAgent(image) != agent {
			t.Errorf("unexpected image classification: %s", image)
		}
	}
	for script, agent := range map[string]string{
		"/opt/@earendil-works/pi-coding-agent/dist/bundle/cli.js": "pi",
		"/opt/@oh-my-pi/pi-coding-agent/src/cli.ts":               "omp",
		"/opt/@earendil-works/pi-coding-agent/dist/cli.js":        "pi",
		"/opt/@anthropic-ai/claude-code/cli.js":                   "claude",
		"/usr/bin/opencode":                                       "opencode",
		"/tmp/cli.js":                                             "", "pi": "", "": "", "--eval": "",
	} {
		if terminalScriptAgent(script) != agent {
			t.Errorf("unexpected launcher classification: %s", script)
		}
	}
}

func TestTerminalInventorySockets(t *testing.T) {
	root, err := os.MkdirTemp("/tmp", "mt-inv-")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(root)
	t.Setenv("TMUX_TMPDIR", root)
	dir := filepath.Join(root, "tmux-"+strconv.Itoa(os.Geteuid()))
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	named := filepath.Join(dir, "dev")
	custom := filepath.Join(root, "custom")
	unobserved := filepath.Join(root, "unknown")
	for _, path := range []string{named, custom, unobserved} {
		l, err := net.Listen("unix", path)
		if err != nil {
			t.Fatal(err)
		}
		defer l.Close()
	}
	if err := os.Symlink(unobserved, filepath.Join(dir, "unsafe")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "regular"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	got, limited := inventoryTmuxSockets([]string{custom, custom})
	if limited || !slices.Equal(got, []string{custom, named}) {
		t.Fatalf("discovery must restrict sockets to account and hints: %d", len(got))
	}
	if inventorySameSocket(named, custom) || !inventorySameSocket(named, named) || inventorySameSocket(named, filepath.Join(dir, "unsafe")) {
		t.Fatal("did not verify the tmux response's socket")
	}
	if err := os.Chmod(dir, 0777); err != nil {
		t.Fatal(err)
	}
	got, _ = inventoryTmuxSockets([]string{custom})
	if !slices.Equal(got, []string{custom}) {
		t.Fatal("accepted unsafe named socket directory")
	}
}

func TestTerminalInventoryLiveTmux(t *testing.T) {
	tmux, err := exec.LookPath("tmux")
	if err != nil {
		if os.Getenv("MOBTERM_REQUIRE_TMUX") == "1" {
			t.Fatal(err)
		}
		t.Skip("tmux unavailable")
	}
	root, err := os.MkdirTemp("/tmp", "mt-inv-")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(root)
	t.Setenv("TMUX_TMPDIR", root)
	t.Setenv("XDG_CONFIG_HOME", root)
	t.Setenv("TMUX", "")
	t.Setenv("TMUX_PANE", "")
	path := filepath.Join(root, "synthetic")
	if err := os.WriteFile(path, []byte("fixture"), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("MOBTERM_TEST_TERMINAL_ROLLOUT", path)
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	image := filepath.Join(root, "codex")
	if err := exec.Command("cp", exe, image).Run(); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	run := func(args ...string) string {
		t.Helper()
		out, err := exec.CommandContext(ctx, tmux, append([]string{"-L", "manual", "-f", "/dev/null"}, args...)...).Output()
		if err != nil {
			t.Fatal("tmux command failed", err)
		}
		return strings.TrimSpace(string(out))
	}
	run("new-session", "-s", "work", "-d", "--", "/bin/sleep", "25")
	defer exec.Command(tmux, "-L", "manual", "kill-server").Run()
	pane := run("new-window", "-d", "-P", "-F", "#{pane_id}", "-c", root, "--", image, "-test.run=^TestWorkspaceTerminalFixture$")
	run("select-pane", "-t", pane, "-T", "fixture-title")
	for {
		if _, e := os.Stat(path + ".ready"); e == nil {
			break
		}
		if ctx.Err() != nil {
			t.Fatal("timed out waiting for fixture")
		}
		time.Sleep(20 * time.Millisecond)
	}
	s := Store{Dir: root}
	id := fixtureLocator().InstallationID
	// A server that has exited may leave a socket alongside a healthy
	// named server. Its absence should not hide or downgrade the result.
	stale := filepath.Join(root, "tmux-"+strconv.Itoa(os.Geteuid()), "stale")
	listener, err := net.ListenUnix("unix", &net.UnixAddr{Name: stale, Net: "unix"})
	if err != nil {
		t.Fatal(err)
	}
	listener.SetUnlinkOnClose(false)
	if err := listener.Close(); err != nil {
		t.Fatal(err)
	}
	if inventory := discoverTerminalInventory(ctx, s, id); inventory.Partial || len(inventory.Panes) != 1 || inventory.Panes[0].Locator.PaneID != pane {
		t.Errorf("stale socket affected the live pane: %d %v", len(inventory.Panes), inventory.Issues)
	}
	// An unusable namespace cannot suppress a valid tmux candidate.
	broken, err := herdrSocket("broken")
	if err != nil || os.MkdirAll(filepath.Dir(broken), 0700) != nil || os.WriteFile(broken, nil, 0600) != nil {
		t.Fatal("failed to prepare broken namespace")
	}
	inventory := discoverTerminalInventory(ctx, s, id)
	if len(inventory.Panes) != 1 || !inventory.Partial || !slices.Contains(inventory.Issues, "herdr_unavailable") {
		t.Fatalf("expected one agent pane: %d %v", len(inventory.Panes), inventory.Issues)
	}
	p := inventory.Panes[0]
	wantDir, _ := filepath.EvalSymlinks(root)
	gotDir, _ := filepath.EvalSymlinks(p.Directory)
	if p.Locator.PaneID != pane || p.Locator.validate() != nil || p.Locator.OccupantID == "" || p.Agent != "codex" ||
		!strongTmuxOccupant.MatchString(p.Birth) || p.Title != "fixture-title" || !strings.HasPrefix(p.Label, "work · ") || gotDir != wantDir {
		t.Fatalf("agent metadata or locator unavailable: label=%t directory=%t title=%t", p.Label != "", p.Directory != "", p.Title != "")
	}
	loc := workspaceCodexPane(ctx, s, id, "fixture", sessionProcess{p.PID, p.Birth})
	if loc != p.Locator {
		t.Fatal("exact lookup missed unregistered named socket")
	}
	if run("display-message", "-p", "#{pane_id}") == pane {
		t.Fatal("read changed the selected pane")
	}
	run("respawn-pane", "-k", "-t", pane, "--", "/bin/sleep", "20")
	if next := discoverTerminalInventory(ctx, s, id); len(next.Panes) != 0 {
		t.Fatal("replaced job retained the agent")
	}
}

// Invoked by the isolated manual Agent test driver after the actual TUIs
// have started. Verify pane-specific identity without reading their screen.
func TestTerminalInventoryManualAgents(t *testing.T) {
	if os.Getenv("MOBTERM_INVENTORY_MANUAL_AGENTS") != "1" {
		t.Skip("requires an isolated manual Agent fixture")
	}
	root := os.Getenv("HOME")
	if !strings.HasPrefix(filepath.Base(root), "mt-agents-") || root != os.Getenv("TMUX_TMPDIR") || filepath.Join(root, "config") != os.Getenv("XDG_CONFIG_HOME") || os.Geteuid() == 0 {
		t.Fatal("invalid Agent fixture")
	}
	d := discoverTerminalInventory(t.Context(), Store{Dir: filepath.Join(root, "empty")}, fixtureLocator().InstallationID)
	seen := map[string]bool{}
	for _, p := range d.Panes {
		if p.Locator.Backend != "tmux" || p.Locator.validate() != nil || !strongTmuxOccupant.MatchString(p.Birth) {
			t.Fatal("invalid terminal evidence")
		}
		if p.Agent == "claude" || p.Agent == "pi" {
			if p.Locator.PaneID != os.Getenv("MOBTERM_"+strings.ToUpper(p.Agent)+"_PANE") {
				t.Fatal("wrong pane", p.Agent)
			}
			seen[p.Agent] = true
		}
	}
	for _, agent := range []string{"claude", "pi"} {
		if !seen[agent] {
			t.Errorf("%s not detected, issues %v", agent, d.Issues)
		}
	}
}
