package cli

import (
	"bytes"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestWorkspaceTerminalReadContract(t *testing.T) {
	f := newWorkspaceFixture(t)
	f.claudeLog(t, "no terminal")
	items := f.call(t, "inspect", f.frame("list", nil)).Sessions
	if len(items) != 1 || !slices.Contains(items[0].Actions, "terminal") {
		t.Fatal("missing terminal lookup")
	}
	q := f.frame("terminal", &items[0])
	q.Revision = ""
	result := f.relay(t, "inspect", q)
	if result.Error != "target_unverified" || result.Locator != nil || result.Shell != "" {
		t.Fatal("an inactive transcript identified a live window")
	}
	raw, _ := json.Marshal(q)
	if _, err := parseAgentWorkspace(raw, "send"); err == nil {
		t.Fatal("accepted a terminal mutation")
	}
	for _, extra := range []string{`"pane_id":"%1"`, `"shell":1`, `"agent":"codex"`, `"stream":true`} {
		if _, err := parseAgentWorkspace(append(raw[:len(raw)-1:len(raw)-1], ","+extra+"}"...), "inspect"); err == nil {
			t.Fatal("accepted client target override")
		}
	}
	q.SessionID = ""
	raw, _ = json.Marshal(q)
	if _, err := parseAgentWorkspace(raw, "inspect"); err == nil {
		t.Fatal("accepted unscoped lookup")
	}
}

func TestWorkspaceTerminalShellHint(t *testing.T) {
	// Shared with AgentJumpTargetTests on iOS.
	const expected = "89c112e8cf743492ffef6442b802111d053abba3e2c950ddf90dd4696673cae9"
	if workspaceShellHint("pair-test-00000001", "session-demo", 17, 21) != expected {
		t.Fatal("shell hint is incompatible with the client")
	}
}

func TestWorkspaceTerminalManagedContinuation(t *testing.T) {
	f, _, continued, _ := workspaceContinuationFixture(t)
	if !slices.Contains(continued.Actions, "terminal") {
		t.Fatal("missing lookup for the native continuation")
	}
	idx, err := f.srv.loadWorkspace(f.frame("list", nil))
	if err != nil {
		t.Fatal(err)
	}
	row := idx.Rows[continued.ID]
	row.Active = newRuntimeUUID()
	if slices.Contains(row.public(f.pair[0]).Actions, "terminal") {
		t.Fatal("a headless managed turn advertised a terminal")
	}
}

func TestWorkspaceTerminalHerdrNamespaces(t *testing.T) {
	root := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", root)
	for _, name := range []string{"studio", "work", "default", "bad space"} {
		if err := os.MkdirAll(filepath.Join(root, "herdr", "sessions", name), 0700); err != nil {
			t.Fatal(err)
		}
	}
	names, issue := workspaceHerdrNamespaces([]string{"work"})
	if issue != "" || !slices.Equal(names, []string{"work", "default", "studio"}) {
		t.Fatal("failed to discover a named session without a previous run")
	}
}

// A disposable foreground process with an exact, open synthetic rollout.
// No real provider, network, hook or notification is involved.
func TestWorkspaceTerminalFixture(t *testing.T) {
	path := os.Getenv("MOBTERM_TEST_TERMINAL_ROLLOUT")
	if path == "" {
		t.Skip("invoked in the isolated PTY fixture")
	}
	file, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	if os.WriteFile(path+".ready", []byte("ready"), 0600) != nil {
		t.Fatal("failed to signal fixture readiness")
	}
	time.Sleep(25 * time.Second)
}

func TestWorkspaceTerminalLiveCodex(t *testing.T) {
	tmux, err := exec.LookPath("tmux")
	if err != nil {
		if os.Getenv("MOBTERM_REQUIRE_TMUX") == "1" {
			t.Fatal(err)
		}
		t.Skip("tmux unavailable")
	}
	f := newWorkspaceFixture(t)
	root, err := os.MkdirTemp("/tmp", "mt-jump-")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(root)
	t.Setenv("TMUX_TMPDIR", root)
	t.Setenv("XDG_CONFIG_HOME", root)
	t.Setenv("PATH", filepath.Dir(tmux)+":"+os.Getenv("PATH"))
	path := writeCodexMetadata(t, os.Getenv("CODEX_HOME"), revertedThread, map[string]any{"source": "cli", "cwd": f.dir})
	rows := f.call(t, "inspect", f.frame("list", nil)).Sessions
	if len(rows) != 1 || rows[0].Agent != "codex" {
		t.Fatal("failed to index fixture")
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	image := filepath.Join(root, "codex")
	if err := exec.Command("cp", exe, image).Run(); err != nil {
		t.Fatal(err)
	}
	socket := filepath.Join(root, "fixture.sock")
	t.Setenv("MOBTERM_TEST_TERMINAL_ROLLOUT", path)
	run := func(args ...string) string {
		t.Helper()
		out, err := exec.CommandContext(t.Context(), tmux, append([]string{"-S", socket, "-f", "/dev/null"}, args...)...).Output()
		if err != nil {
			t.Fatal("fixture tmux", err)
		}
		return strings.TrimSpace(string(out))
	}
	run("new-session", "-d", "-s", "fixture", "--", "/bin/sleep", "30")
	defer exec.Command(tmux, "-S", socket, "kill-server").Run()
	pane := run("new-window", "-d", "-P", "-F", "#{pane_id}", "--", image, "-test.run=^TestWorkspaceTerminalFixture$")
	f.until(t, func() bool { _, err := os.Stat(path + ".ready"); return err == nil })
	// The private socket has not yet been configured. A PTY hint can never
	// select another phone's shell or infer a tmux target.
	first := f.call(t, "inspect", f.frame("terminal", &rows[0]))
	if first.Locator != nil || !bodyHashPattern.MatchString(first.Shell) {
		t.Fatal("expected a scoped shell hint", first.State, first.Error)
	}
	enhanced := f.call(t, "inspect", f.frame("terminal_resolve", &rows[0]))
	if enhanced.Shell != "" || enhanced.Locator != nil || enhanced.TerminalResolution == nil ||
		enhanced.TerminalResolution.Reason != "directory_denied" {
		t.Fatal("hidden multiplexer incorrectly produced a direct shell or bypassed directory consent")
	}
	if err := f.srv.store.writeJSON("workspace-tools.json", workspaceTools{TmuxSockets: []string{socket}}); err != nil {
		t.Fatal(err)
	}
	read := func() workspaceReceipt { return f.relay(t, "inspect", f.frame("terminal", &rows[0])) }
	resolved := read()
	if resolved.Session == nil || resolved.Session.ID != rows[0].ID || resolved.Shell != "" || resolved.Locator == nil ||
		resolved.Locator.PaneID != pane || resolved.Locator.Namespace != socket || !strongTmuxOccupant.MatchString(resolved.Locator.OccupantID) {
		t.Fatal("missing exact inactive terminal", resolved.Error)
	}
	if run("display-message", "-p", "#{pane_id}") == pane {
		t.Fatal("lookup selected a window")
	}
	// A service may have another (or no) tmux on PATH. Use the configured
	// binary for the scan, version, both process proofs and final resolve.
	if err := os.WriteFile(filepath.Join(root, "tmux"), []byte("#!/bin/sh\nexit 1\n"), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", root+":"+os.Getenv("PATH"))
	if err := f.srv.store.writeJSON("workspace-tools.json", workspaceTools{Tmux: tmux, TmuxSockets: []string{socket}}); err != nil {
		t.Fatal(err)
	}
	if bound := read(); bound.Locator == nil || *bound.Locator != *resolved.Locator {
		t.Fatal("bound tmux did not identify the same terminal", bound.Error)
	}
	target, err := checkTarget(t.Context(), f.srv.store, bytes.NewReader(framed(*resolved.Locator)), targetResolveReadOnly)
	if err != nil || target["locator"] != *resolved.Locator {
		t.Fatal("could not resolve the bound terminal", err)
	}
	run("respawn-pane", "-k", "-t", pane, "--", "/bin/sleep", "20")
	if replaced := read(); replaced.Error != "target_unverified" || replaced.Locator != nil || replaced.Shell != "" {
		t.Fatal("replacement inherited the original navigation")
	}
}
