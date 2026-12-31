package cli

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestTmuxExactInactiveAndAmbiguity(t *testing.T) {
	id := fixtureLocator().InstallationID
	out := "/tmp/sock\t123:10:11\t$1\t@2\t%3\n/tmp/sock\t123:10:11\t$1\t@2\t%4\n"
	l, err := parseTmux(id, "/tmp/sock", "%3", out)
	if err != nil || l.PaneID != "%3" {
		t.Fatal("explicit inactive pane failed")
	}
	for _, bad := range []string{out + "/tmp/sock\t123:10:12\t$2\t@2\t%3\n", strings.ReplaceAll(out, "/tmp/sock", "/tmp/other"), strings.ReplaceAll(out, "%3", "%9")} {
		if _, err = parseTmux(id, "/tmp/sock", "%3", bad); err == nil {
			t.Fatal("ambiguous/wrong/missing target accepted")
		}
	}
}
func TestLiveTmuxIdentity(t *testing.T) {
	binary, err := exec.LookPath("tmux")
	if err != nil {
		if os.Getenv("MOBTERM_REQUIRE_TMUX") == "1" {
			t.Fatal("tmux required but unavailable; live fixture must execute")
		}
		t.Skip("tmux unavailable; live fixture not executed")
	}
	socket := filepath.Join(t.TempDir(), "tmux.sock")
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	run := func(args ...string) string {
		t.Helper()
		cmd := exec.CommandContext(ctx, binary, append([]string{"-S", socket}, args...)...)
		b, err := cmd.Output()
		if err != nil {
			t.Fatalf("tmux fixture: %v", err)
		}
		return strings.TrimSpace(string(b))
	}
	pane := run("new-session", "-d", "-s", "fixture", "-P", "-F", "#{pane_id}")
	defer exec.Command(binary, "-S", socket, "kill-server").Run()
	run("split-window", "-t", pane, "-d")
	l, err := captureTmux(ctx, fixtureLocator().InstallationID, socket, pane)
	if err != nil {
		t.Fatal(err)
	}
	run("rename-session", "-t", l.WorkspaceID, "renamed")
	current, err := captureTmux(ctx, l.InstallationID, socket, pane)
	if err != nil || current != l {
		t.Fatal("rename changed stable locator")
	}
	run("kill-pane", "-t", pane)
	if _, err = captureTmux(ctx, l.InstallationID, socket, pane); err == nil {
		t.Fatal("deleted pane accepted")
	}
}
func TestHerdrNamespaceSocketReplacementAndMembership(t *testing.T) {
	dir, err := os.MkdirTemp("/tmp", "mt-herdr-")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)
	t.Setenv("XDG_CONFIG_HOME", dir)
	socket, err := herdrSocket("work")
	if err != nil {
		t.Fatal(err)
	}
	if err = os.MkdirAll(filepath.Dir(socket), 0700); err != nil {
		t.Fatal(err)
	}
	listener, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	serve := func() {
		c, e := listener.Accept()
		if e != nil {
			return
		}
		defer c.Close()
		_, _ = bufio.NewReader(c).ReadString('\n')
		printJSON(c, map[string]any{"id": "mobterm_snapshot", "result": map[string]any{"type": "session_snapshot", "snapshot": herdrSnapshot{Version: "0.9.5", Protocol: new(uint32(22)), Panes: []herdrPaneRecord{{PaneID: "w1:p1", TerminalID: "term_123", WorkspaceID: "w1", TabID: "w1:t1"}}}}})
	}
	go serve()
	l, err := captureHerdr(context.Background(), fixtureLocator().InstallationID, "work", "w1:p1")
	if err != nil {
		t.Fatal(err)
	}
	if l.Namespace != "work" || l.OccupantID != "term_123" || !strings.HasPrefix(l.ServerIdentity, "socket-v1:") {
		t.Fatal("bad Herdr identity")
	}
	first := l.ServerIdentity
	// Retain the old inode: unlink/rebind can reuse both inode and ctime on
	// filesystems with coarse timestamps. This fixture requires a distinct socket.
	if err = os.Rename(socket, socket+".old"); err != nil {
		t.Fatal(err)
	}
	if err = listener.Close(); err != nil {
		t.Fatal(err)
	}
	next, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	defer next.Close()
	second, err := socketIdentity(socket)
	if err != nil {
		t.Fatal(err)
	}
	if second == first {
		t.Fatal("socket replacement not detected")
	}
	snapshot := herdrSnapshot{Version: "0.9.5", Protocol: new(uint32(22)), Panes: []herdrPaneRecord{{"w1:p1", "term_123", "w1", "w1:t1", ""}, {"w1:p2", "term_123", "w1", "w1:t1", ""}}}
	if _, err = locatorFromHerdr(l.InstallationID, "work", "w1:p1", first, snapshot); err == nil {
		t.Fatal("duplicated occupant accepted")
	}
	snapshot.Version = "0.9.0"
	snapshot.Panes = snapshot.Panes[:1]
	if _, err = locatorFromHerdr(l.InstallationID, "work", "w1:p1", first, snapshot); err == nil {
		t.Fatal("below-minimum version accepted")
	}
}

func TestLiveTmuxMoveRespawnAndProcessProof(t *testing.T) {
	binary, err := exec.LookPath("tmux")
	if err != nil {
		t.Fatal("real tmux is required for strong identity verification")
	}
	dir, e := os.MkdirTemp("/tmp", "mt-proof-")
	if e != nil {
		t.Fatal(e)
	}
	defer os.RemoveAll(dir)
	socket := filepath.Join(dir, "move.sock")
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	run := func(args ...string) string {
		t.Helper()
		out, err := exec.CommandContext(ctx, binary, append([]string{"-S", socket}, args...)...).Output()
		if err != nil {
			t.Fatal(err)
		}
		return strings.TrimSpace(string(out))
	}
	pane := run("new-session", "-d", "-s", "proof", "-P", "-F", "#{pane_id}")
	defer exec.Command(binary, "-S", socket, "kill-server").Run()
	s := testStore(t)
	id, _ := s.installation()
	original, err := captureTmux(ctx, id, socket, pane)
	if err != nil {
		t.Fatal(err)
	}
	calls := 0
	if _, _, err := captureTmuxProcess(ctx, binary, id, socket, pane, func(pid int) (string, error) {
		calls++
		if calls == 1 {
			return "tmux-proc-v1:" + strings.Repeat("a", 64), nil
		}
		return "tmux-proc-v1:" + strings.Repeat("b", 64), nil
	}); err == nil {
		t.Fatal("same PID with changed birth accepted")
	}
	calls = 0
	if _, _, err := captureTmuxProcess(ctx, binary, id, socket, pane, func(pid int) (string, error) {
		calls++
		if calls == 2 {
			return "", errors.New("temporary birth lookup failure")
		}
		return original.OccupantID, nil
	}); err == nil || targetErrorCode(err) != "target_query_unavailable" {
		t.Fatal("temporary second birth lookup was treated as replacement", err)
	}
	if !strongTmuxOccupant.MatchString(original.OccupantID) {
		t.Fatal("missing strong occupant")
	}
	run("new-window", "-d", "-t", original.WorkspaceID, "-n", "destination")
	destination := run("list-windows", "-t", original.WorkspaceID, "-F", "#{window_id}")
	windows := strings.Split(destination, "\n")
	run("join-pane", "-s", pane, "-t", windows[len(windows)-1], "-d")
	response, err := resolveTarget(ctx, s, bytes.NewReader(framed(original)))
	if err != nil {
		t.Fatal("same-session move rejected", err)
	}
	moved := response["locator"].(Locator)
	if moved.ViewID == original.ViewID || moved.OccupantID != original.OccupantID || response["tmux_pane_pid"] == nil {
		t.Fatal("move proof lost")
	}
	if _, err = verifyTarget(ctx, s, bytes.NewReader(framed(original))); err == nil {
		t.Fatal("strict verify followed a move")
	}
	if _, err = verifyTarget(ctx, s, bytes.NewReader(framed(moved))); err != nil {
		t.Fatal(err)
	}
	run("respawn-pane", "-k", "-t", pane)
	if _, err = resolveTarget(ctx, s, bytes.NewReader(framed(original))); err == nil {
		t.Fatal("respawn reused occupant")
	}
	current, err := captureTmux(ctx, id, socket, pane)
	if err != nil {
		t.Fatal(err)
	}
	if current.PaneID != original.PaneID || current.OccupantID == original.OccupantID {
		t.Fatal("respawn identity not detected")
	}
	// A different session must never be followed, even with the same process.
	other := run("new-session", "-d", "-s", "other", "-P", "-F", "#{pane_id}")
	run("join-pane", "-s", pane, "-t", other, "-d")
	if _, err = resolveTarget(ctx, s, bytes.NewReader(framed(current))); err == nil {
		t.Fatal("cross-session move accepted")
	}
	legacy := original
	legacy.OccupantID = ""
	if _, err = resolveTarget(ctx, s, bytes.NewReader(framed(legacy))); err == nil {
		t.Fatal("legacy identity upgraded from live state")
	}
}
func TestMultiplexerReleaseFloors(t *testing.T) {
	for token, code := range map[string]string{
		"3.1": "target_version_below_minimum", "3.2": "", "3.2a": "", "3.7c": "", "3.8b": "", "4.0": "", "10.0": "",
		"3.2.0": "target_version_unknown", "3.2bad": "target_version_unknown",
	} {
		err := checkTmuxVersion(token)
		if (err == nil) != (code == "") || err != nil && targetErrorCode(err) != code {
			t.Errorf("tmux %q: %v, want %q", token, err, code)
		}
	}
	for token, code := range map[string]string{
		"0.9.0": "target_version_below_minimum", "0.9.1-rc.1": "target_version_below_minimum",
		"0.9.1": "", "0.9.3": "", "0.9.5": "", "1.0.0": "", "1.0.0-rc.1+fixture": "",
		"0.9": "target_version_unknown", "0.09.1": "target_version_unknown", "0.9.5-beta.01": "target_version_unknown",
	} {
		s := herdrSnapshot{Version: token, Protocol: new(uint32(23)), Panes: []herdrPaneRecord{{"p1", "term_fixture", "w1", "view1", ""}}}
		_, err := locateHerdr(fixtureLocator().InstallationID, "work", "p1", "", "socket-v1:instance", s)
		if (err == nil) != (code == "") || err != nil && targetErrorCode(err) != code {
			t.Errorf("herdr %q: %v, want %q", token, err, code)
		}
	}
}

func TestHerdrTerminalMoveAndDuplicate(t *testing.T) {
	id := fixtureLocator().InstallationID
	s := herdrSnapshot{Version: "0.9.5", Protocol: new(uint32(22)), Panes: []herdrPaneRecord{{PaneID: "new:p", TerminalID: "term_123", WorkspaceID: "new", TabID: "new:t"}}}
	moved, err := locateHerdr(id, "work", "old:p", "term_123", "socket-v1:instance", s)
	if err != nil || moved.WorkspaceID != "new" || moved.TerminalID != "term_123" {
		t.Fatal("terminal relocation failed", err)
	}
	s.Panes = append(s.Panes, s.Panes[0])
	if _, err = locateHerdr(id, "work", "old:p", "term_123", "socket-v1:instance", s); err == nil {
		t.Fatal("duplicate terminal accepted")
	}
	s.Panes = s.Panes[:1]
	s.Panes[0].TerminalID = "replacement"
	if _, err = locateHerdr(id, "work", "old:p", "term_123", "socket-v1:instance", s); err == nil {
		t.Fatal("replacement terminal accepted")
	}
}

func TestReadOnlyQueriesNeverInitialize(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "absent")
	t.Setenv("MOBTERM_CONFIG_DIR", dir)
	l := fixtureLocator()
	l.OccupantID = "tmux-proc-v1:" + strings.Repeat("a", 64)
	for _, args := range [][]string{{"status", "--installation-json", "--read-only"}, {"target", "resolve", "--stdin-frame", "--read-only"}, {"status", "--read-only", "--json"}, {"status", "--installation-json", "--read-only=false"}} {
		var out, diag bytes.Buffer
		if run(args, bytes.NewReader(framed(l)), &out, &diag) == 0 {
			t.Fatal(args, "accepted missing store")
		}
		if _, err := os.Lstat(dir); !errors.Is(err, os.ErrNotExist) {
			t.Fatal(args, "created store")
		}
	}
	id, err := (Store{dir}).installation()
	if err != nil {
		t.Fatal(err)
	}
	var out, diag bytes.Buffer
	if run([]string{"status", "--installation-json", "--read-only"}, nil, &out, &diag) != 0 ||
		!strings.Contains(out.String(), id) || !strings.Contains(out.String(), `"read_only_target_protocols":[1]`) {
		t.Fatal("invalid read-only capability receipt", out.String())
	}
}

func TestReadOnlyTargetServerExitAndTemporaryFailures(t *testing.T) {
	dir, err := os.MkdirTemp("/tmp", "mt-target-exit-")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)
	socket := filepath.Join(dir, "tmux.sock")
	binary, err := exec.LookPath("tmux")
	if err != nil {
		t.Fatal(err)
	}
	s := testStore(t)
	id, err := s.installation()
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	pane, err := exec.CommandContext(ctx, binary, "-S", socket, "new-session", "-d", "-P", "-F", "#{pane_id}").Output()
	if err != nil {
		t.Fatal(err)
	}
	defer exec.Command(binary, "-S", socket, "kill-server").Run()
	loc, err := captureTmux(ctx, id, socket, strings.TrimSpace(string(pane)))
	if err != nil {
		t.Fatal(err)
	}
	if err = exec.CommandContext(ctx, binary, "-S", socket, "kill-session", "-t", loc.WorkspaceID).Run(); err != nil {
		t.Fatal(err)
	}
	for deadline := time.Now().Add(time.Second); ; {
		_, err = checkTarget(ctx, s, bytes.NewReader(framed(loc)), targetResolveReadOnly)
		if err != nil && targetErrorCode(err) == "target_invalid" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("last tmux server disappearance unconfirmed", err)
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Setenv("PATH", dir)
	_, err = checkTarget(ctx, s, bytes.NewReader(framed(loc)), targetResolveReadOnly)
	if err == nil || targetErrorCode(err) != "target_query_unavailable" {
		t.Fatal("missing tmux classified as an ended target", err)
	}
	t.Setenv("XDG_CONFIG_HOME", dir)
	_, err = captureHerdr(ctx, id, "fixture", "p")
	if err == nil || targetErrorCode(err) != "target_invalid" {
		t.Fatal("missing namespace not recognized", err)
	}
}

func TestTargetStructuredFailureClassification(t *testing.T) {
	for err, want := range map[error]string{targetFailure{"target_upgrade_required", "target_upgrade_required"}: "target_upgrade_required", targetFailure{"installation_replaced", "installation replaced"}: "installation_replaced", invalidTarget("pane missing"): "target_invalid", errors.New("terminal target replaced"): "target_query_unavailable", errors.New("target query failed"): "target_query_unavailable"} {
		if got := targetErrorCode(err); got != want {
			t.Fatal(err, got)
		}
	}

	s := testStore(t)
	id, _ := s.installation()
	t.Setenv("MOBTERM_CONFIG_DIR", s.Dir)
	l := fixtureLocator()
	l.InstallationID = id
	var out, diagnostic bytes.Buffer
	code := run([]string{"target", "resolve", "--stdin-frame"}, bytes.NewReader(framed(l)), &out, &diagnostic)
	if code != 1 || !strings.Contains(out.String(), `"error":"target_upgrade_required"`) {
		t.Fatal("structured old-target failure lost", out.String())
	}
}
