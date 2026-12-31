package cli

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"time"
)

var tmuxPane = regexp.MustCompile(`^%[0-9]+$`)
var tmuxSession = regexp.MustCompile(`^\$[0-9]+$`)
var tmuxWindow = regexp.MustCompile(`^@[0-9]+$`)

const tmuxMinimumVersion = "3.2"

var herdrMinimumVersion = stableVersion{0, 9, 1}
var tmuxVersionToken = regexp.MustCompile(`^(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)[a-z]?$`)
var herdrSession = regexp.MustCompile(`^[A-Za-z0-9_.-]{1,64}$`)

// tmux release letters are patch revisions of the numeric major.minor release.
func checkTmuxVersion(token string) error {
	m := tmuxVersionToken.FindStringSubmatch(token)
	if m == nil {
		return targetFailure{"target_version_unknown", "unrecognized tmux version"}
	}
	minimum := strings.Split(tmuxMinimumVersion, ".")
	for i, floor := range minimum {
		n := m[i+1]
		if len(n) < len(floor) || len(n) == len(floor) && n < floor {
			return targetFailure{"target_version_below_minimum", "tmux " + tmuxMinimumVersion + " or later is required"}
		}
		if n != floor {
			break
		}
	}
	return nil
}

func checkHerdrVersion(token string) error {
	m := agentVersionToken.FindStringSubmatch(token)
	if m != nil && !strings.HasPrefix(token, "v") {
		switch compareMinimum(m, herdrMinimumVersion) {
		case "":
			return nil
		case "below_minimum":
			return targetFailure{"target_version_below_minimum", "Herdr " + herdrMinimumVersion.String() + " or later is required"}
		}
	}
	return targetFailure{"target_version_unknown", "unrecognized Herdr version"}
}

type targetFailure struct{ code, reason string }

func (e targetFailure) Error() string   { return e.reason }
func invalidTarget(reason string) error { return targetFailure{"target_invalid", reason} }

func targetSocketInfo(path string) (os.FileInfo, error) {
	i, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, invalidTarget("terminal socket missing")
	}
	if err != nil {
		return nil, err
	}
	if i.Mode()&os.ModeSocket == 0 {
		return nil, invalidTarget("terminal socket replaced")
	}
	return i, nil
}

type limitBuffer struct {
	data     []byte
	limit    int
	exceeded bool
}

// Keep io.Copy on the bounded Write path (embedding bytes.Buffer promotes
// ReadFrom, which can bypass Write when collecting subprocess output).
func (b *limitBuffer) Bytes() []byte  { return b.data }
func (b *limitBuffer) Len() int       { return len(b.data) }
func (b *limitBuffer) String() string { return string(b.data) }

func (b *limitBuffer) Write(p []byte) (int, error) {
	if b.Len()+len(p) > b.limit {
		b.exceeded = true
		return 0, errors.New("command output limit")
	}
	b.data = append(b.data, p...)
	return len(p), nil
}

var errTmuxQuery = errors.New("target query failed")

func commandOutput(ctx context.Context, name string, args ...string) ([]byte, error) {
	c := exec.CommandContext(ctx, name, args...)
	out := &limitBuffer{limit: 2 * 1024 * 1024}
	c.Stdout = out
	c.Stderr = io.Discard
	if err := c.Run(); err != nil {
		var exited *exec.ExitError
		if ctx.Err() == nil && errors.As(err, &exited) {
			return nil, errTmuxQuery
		}
		return nil, errors.New("could not execute target query")
	}
	return out.Bytes(), nil
}
func captureTarget(ctx context.Context, id string) (Locator, error) {
	return captureHookTarget(ctx, id, "", false)
}

// A legacy Codex notify runs directly under the Agent. Native command hooks can
// have their own process session. Neither is allowed to inherit another TUI's
// target from a detached shared app server.
func captureHookTarget(ctx context.Context, id, source string, nativeCommand bool) (Locator, error) {
	tm := os.Getenv("TMUX")
	hp := os.Getenv("HERDR_PANE_ID")
	if tm != "" && hp != "" {
		return Locator{}, errors.New("nested tmux/Herdr target is ambiguous")
	}
	if hp != "" {
		ns := os.Getenv("HERDR_SESSION")
		if ns == "" {
			ns = "default"
		}
		path, err := herdrSocket(ns)
		if err != nil {
			return Locator{}, err
		}
		if inherited := os.Getenv("HERDR_SOCKET_PATH"); inherited != "" && filepath.Clean(inherited) != path {
			return Locator{}, errors.New("custom Herdr socket cannot be mapped to a saved namespace")
		}
		l, err := captureHerdr(ctx, id, ns, hp)
		if err != nil || source != "codex" {
			return l, err
		}
		pid, err := herdrShellPID(ctx, path, hp)
		if err != nil || !codexPaneOwner(ctx, pid, nativeCommand) {
			return Locator{}, errCodexPaneOwner
		}
		// process_info identifies a pane, not its occupant. Bracket it with the
		// original socket incarnation and terminal membership.
		after, err := queryHerdrTarget(ctx, id, ns, hp, "", l.ServerIdentity)
		if err != nil || after != l {
			return Locator{}, errCodexPaneOwner
		}
		return l, nil
	}
	if tm == "" || os.Getenv("TMUX_PANE") == "" {
		if source == "codex" {
			return Locator{}, errCodexPaneOwner
		}
		return Locator{}, errors.New("no unambiguous agent terminal environment")
	}
	parts := strings.Split(tm, ",")
	if len(parts) < 3 {
		return Locator{}, errors.New("invalid tmux context")
	}
	socket := strings.Join(parts[:len(parts)-2], ",")
	l, pid, err := captureTmuxProof(ctx, id, socket, os.Getenv("TMUX_PANE"))
	if err == nil && source == "codex" && !codexPaneOwner(ctx, pid, nativeCommand) {
		return Locator{}, errCodexPaneOwner
	}
	return l, err
}
func captureTmux(ctx context.Context, id, socket, pane string) (Locator, error) {
	if !filepath.IsAbs(socket) || strings.ContainsAny(socket, "\r\n\t\x00") || !tmuxPane.MatchString(pane) {
		return Locator{}, errors.New("invalid tmux environment")
	}
	l, _, err := captureTmuxProof(ctx, id, socket, pane)
	return l, err
}
func captureTmuxProof(ctx context.Context, id, socket, pane string) (Locator, int, error) {
	return captureTmuxProcess(ctx, "tmux", id, socket, pane, processIdentity)
}
func captureTmuxProcess(ctx context.Context, executable, id, socket, pane string, birth func(int) (string, error)) (Locator, int, error) {
	if !filepath.IsAbs(socket) || strings.ContainsAny(socket, "\r\n\t\x00") || !tmuxPane.MatchString(pane) {
		return Locator{}, 0, errors.New("invalid tmux environment")
	}
	clientVersion, err := commandOutput(ctx, executable, "-V")
	if err != nil {
		return Locator{}, 0, errors.New("could not check tmux version")
	}
	token, ok := strings.CutPrefix(strings.TrimSpace(string(clientVersion)), "tmux ")
	if !ok {
		return Locator{}, 0, targetFailure{"target_version_unknown", "unrecognized tmux version"}
	}
	if err := checkTmuxVersion(token); err != nil {
		return Locator{}, 0, err
	}
	query := func() (Locator, int, error) {
		out, err := commandOutput(ctx, executable, "-u", "-S", socket, "list-panes", "-a", "-F", "#{socket_path}\t#{pid}:#{start_time}:#{session_created}\t#{session_id}\t#{window_id}\t#{pane_id}\t#{pane_pid}\t#{version}")
		if err != nil {
			if errors.Is(err, errTmuxQuery) {
				if _, socketErr := targetSocketInfo(socket); socketErr != nil {
					return Locator{}, 0, socketErr
				}
			}
			return Locator{}, 0, err
		}
		var lines []string
		pid := 0
		for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
			f := strings.Split(line, "\t")
			if len(f) != 7 {
				return Locator{}, 0, errors.New("malformed tmux process query")
			}
			if err := checkTmuxVersion(f[6]); err != nil {
				return Locator{}, 0, err
			}
			if f[4] == pane {
				pid, err = strconv.Atoi(f[5])
				if err != nil || pid <= 0 {
					return Locator{}, 0, errors.New("process_birth_unavailable")
				}
			}
			lines = append(lines, strings.Join(f[:5], "\t"))
		}
		l, err := parseTmux(id, socket, pane, strings.Join(lines, "\n"))
		return l, pid, err
	}
	before, pid, err := query()
	if err != nil {
		return Locator{}, 0, err
	}
	proof, err := birth(pid)
	if err != nil {
		return Locator{}, 0, err
	}
	after, nextPID, err := query()
	if err != nil {
		return Locator{}, 0, err
	}
	nextProof, err := birth(nextPID)
	if err != nil {
		return Locator{}, 0, err
	}
	// A pane may move between windows while its identity is sampled.
	before.ViewID = after.ViewID
	if before != after || pid != nextPID || proof != nextProof {
		return Locator{}, 0, invalidTarget("terminal_target_changed")
	}
	after.OccupantID = proof
	return after, pid, nil
}

func parseTmux(id, socket, pane, out string) (Locator, error) {
	matches := []Locator{}
	for _, line := range strings.Split(strings.TrimSpace(out), "\n") {
		f := strings.Split(line, "\t")
		if len(f) != 5 {
			return Locator{}, errors.New("malformed tmux query")
		}
		parts := strings.Split(f[1], ":")
		if len(parts) != 3 || !intText(parts[0]) || !intText(parts[1]) || !intText(parts[2]) || !tmuxSession.MatchString(f[2]) || !tmuxWindow.MatchString(f[3]) || !filepath.IsAbs(f[0]) || !tmuxPane.MatchString(f[4]) {
			return Locator{}, errors.New("invalid tmux identity")
		}
		if filepath.Clean(f[0]) != filepath.Clean(socket) {
			return Locator{}, errors.New("tmux socket identity mismatch")
		}
		if f[4] != pane {
			continue
		}
		matches = append(matches, Locator{V: 1, InstallationID: id, Backend: "tmux", Namespace: f[0], ServerIdentity: f[1], WorkspaceID: f[2], ViewID: f[3], PaneID: f[4]})
	}
	if len(matches) != 1 {
		return Locator{}, invalidTarget("tmux pane missing or has ambiguous membership")
	}
	return matches[0], nil
}
func herdrSocket(ns string) (string, error) {
	if !herdrSession.MatchString(ns) || ns == "." || ns == ".." {
		return "", errors.New("invalid Herdr namespace")
	}
	h, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	base := os.Getenv("XDG_CONFIG_HOME")
	if base == "" {
		base = filepath.Join(h, ".config")
	}
	p := filepath.Join(base, "herdr")
	if ns != "default" {
		p = filepath.Join(p, "sessions", ns)
	}
	return filepath.Join(p, "herdr.sock"), nil
}

type herdrPaneRecord struct {
	PaneID      string `json:"pane_id"`
	TerminalID  string `json:"terminal_id"`
	WorkspaceID string `json:"workspace_id"`
	TabID       string `json:"tab_id"`
	Title       string `json:"title,omitempty"`
}
type herdrSnapshot struct {
	Version  string            `json:"version"`
	Protocol *uint32           `json:"protocol"`
	Panes    []herdrPaneRecord `json:"panes"`
}

func captureHerdr(ctx context.Context, id, namespace, pane string) (Locator, error) {
	return captureHerdrTarget(ctx, id, namespace, pane, "")
}
func captureHerdrTarget(ctx context.Context, id, namespace, pane, terminal string) (Locator, error) {
	return queryHerdrTarget(ctx, id, namespace, pane, terminal, "")
}
func queryHerdrTarget(ctx context.Context, id, namespace, pane, terminal, expectedSocket string) (Locator, error) {
	snapshot, instance, err := readHerdrSnapshot(ctx, namespace, expectedSocket)
	if err != nil {
		return Locator{}, err
	}
	return locateHerdr(id, namespace, pane, terminal, instance, snapshot)
}

func readHerdrSnapshot(ctx context.Context, namespace, expectedSocket string) (herdrSnapshot, string, error) {
	path, err := herdrSocket(namespace)
	if err != nil {
		return herdrSnapshot{}, "", err
	}
	before, err := socketIdentity(path)
	if err != nil {
		return herdrSnapshot{}, "", err
	}
	if ctx.Err() != nil {
		return herdrSnapshot{}, "", ctx.Err()
	}
	if expectedSocket != "" && before != expectedSocket {
		return herdrSnapshot{}, "", invalidTarget("Herdr instance changed")
	}
	data, err := herdrQuery(ctx, path, []byte("{\"id\":\"mobterm_snapshot\",\"method\":\"session.snapshot\",\"params\":{}}\n"))
	if err != nil {
		return herdrSnapshot{}, "", err
	}
	var response struct {
		ID     string `json:"id"`
		Result struct {
			Type     string        `json:"type"`
			Snapshot herdrSnapshot `json:"snapshot"`
		} `json:"result"`
	}
	if json.Unmarshal(data, &response) != nil || response.ID != "mobterm_snapshot" || response.Result.Type != "session_snapshot" {
		return herdrSnapshot{}, "", errors.New("invalid Herdr snapshot")
	}
	after, err := socketIdentity(path)
	if err != nil {
		return herdrSnapshot{}, "", err
	}
	if before != after {
		return herdrSnapshot{}, "", invalidTarget("Herdr instance changed")
	}
	return response.Result.Snapshot, before, nil
}
func herdrQuery(ctx context.Context, path string, request []byte) ([]byte, error) {
	d := net.Dialer{Timeout: 2 * time.Second}
	conn, err := d.DialContext(ctx, "unix", path)
	if err != nil {
		return nil, errors.New("Herdr namespace unavailable")
	}
	defer conn.Close()
	deadline := time.Now().Add(2 * time.Second)
	if end, ok := ctx.Deadline(); ok && end.Before(deadline) {
		deadline = end
	}
	_ = conn.SetDeadline(deadline)
	if _, err = conn.Write(request); err != nil {
		return nil, errors.New("Herdr query failed")
	}
	reader := bufio.NewReader(io.LimitReader(conn, 2*1024*1024+1))
	data, err := reader.ReadBytes('\n')
	if err != nil || len(data) > 2*1024*1024 {
		return nil, errors.New("invalid Herdr response")
	}
	return data, nil
}

func herdrShellPID(ctx context.Context, path, pane string) (int, error) {
	request, err := json.Marshal(map[string]any{
		"id": "mobterm_process", "method": "pane.process_info", "params": map[string]string{"pane_id": pane},
	})
	if err != nil {
		return 0, err
	}
	data, err := herdrQuery(ctx, path, append(request, '\n'))
	if err != nil {
		return 0, err
	}
	var response struct {
		ID     string
		Result struct {
			Type string
			Info struct {
				PaneID   string `json:"pane_id"`
				ShellPID int    `json:"shell_pid"`
			} `json:"process_info"`
		}
	}
	if json.Unmarshal(data, &response) != nil || response.ID != "mobterm_process" ||
		response.Result.Type != "pane_process_info" || response.Result.Info.PaneID != pane || response.Result.Info.ShellPID <= 0 {
		return 0, errCodexPaneOwner
	}
	return response.Result.Info.ShellPID, nil
}

func locatorFromHerdr(id, ns, pane, instance string, s herdrSnapshot) (Locator, error) {
	return locateHerdr(id, ns, pane, "", instance, s)
}
func locateHerdr(id, ns, pane, terminal, instance string, s herdrSnapshot) (Locator, error) {
	if err := checkHerdrVersion(s.Version); err != nil {
		return Locator{}, err
	}
	if s.Panes == nil || s.Protocol == nil {
		return Locator{}, errors.New("incomplete Herdr snapshot")
	}
	var found []Locator
	terminals, panes := map[string]int{}, map[string]int{}
	duplicate := false
	for _, p := range s.Panes {
		l := Locator{V: 1, InstallationID: id, Backend: "herdr", Namespace: ns, ServerIdentity: instance, WorkspaceID: p.WorkspaceID, ViewID: p.TabID, PaneID: p.PaneID, TerminalID: p.TerminalID, OccupantID: p.TerminalID}
		if err := l.validate(); err != nil {
			return Locator{}, err
		}
		terminals[p.TerminalID]++
		panes[p.PaneID]++
		duplicate = duplicate || terminals[p.TerminalID] > 1 || panes[p.PaneID] > 1
		if terminal != "" && p.TerminalID == terminal || terminal == "" && p.PaneID == pane {
			found = append(found, l)
		}
	}
	if len(found) > 1 || len(found) == 1 && (panes[found[0].PaneID] > 1 || terminals[found[0].TerminalID] > 1) {
		return Locator{}, invalidTarget("ambiguous Herdr occupant")
	}
	if duplicate {
		return Locator{}, errors.New("inconsistent Herdr snapshot")
	}
	if len(found) == 0 {
		return Locator{}, invalidTarget("Herdr target missing")
	}
	return found[0], nil
}

type targetCheckMode int

const (
	targetVerify targetCheckMode = iota
	targetResolve
	targetResolveReadOnly
)

func verifyTarget(ctx context.Context, s Store, in io.Reader) (map[string]any, error) {
	return checkTarget(ctx, s, in, targetVerify)
}
func resolveTarget(ctx context.Context, s Store, in io.Reader) (map[string]any, error) {
	return checkTarget(ctx, s, in, targetResolve)
}
func checkTarget(ctx context.Context, s Store, in io.Reader, mode targetCheckMode) (map[string]any, error) {
	var expected Locator
	if err := readFrameContext(ctx, in, &expected); err != nil {
		return nil, err
	}
	if err := expected.validate(); err != nil {
		return nil, err
	}
	installation := s.installation
	if mode == targetResolveReadOnly {
		installation = s.existingInstallation
	}
	id, err := installation()
	if err != nil {
		return nil, err
	}
	if expected.InstallationID != id {
		return nil, targetFailure{"installation_replaced", "installation replaced"}
	}
	var actual Locator
	panePID := 0
	switch expected.Backend {
	case "tmux":
		if !strongTmuxOccupant.MatchString(expected.OccupantID) {
			return nil, targetFailure{"target_upgrade_required", "target_upgrade_required"}
		}
		tmux, _, toolErr := workspaceTmux(s)
		if toolErr != nil {
			return nil, toolErr
		}
		actual, panePID, err = captureTmuxProcess(ctx, tmux, id, expected.Namespace, expected.PaneID, processIdentity)
		// tmux can leave a socket inode after its last session exits. A rejected
		// connection alone is inconclusive; verify the captured server PID is gone.
		if errors.Is(err, errTmuxQuery) && ctx.Err() == nil {
			parts := strings.Split(expected.ServerIdentity, ":")
			if len(parts) == 3 {
				pid, parseErr := strconv.Atoi(parts[0])
				if parseErr == nil && pid > 0 && errors.Is(syscall.Kill(pid, 0), syscall.ESRCH) {
					return nil, invalidTarget("tmux server exited")
				}
			}
		}
	case "herdr":
		actual, err = queryHerdrTarget(ctx, id, expected.Namespace, "", expected.TerminalID, expected.ServerIdentity)
	default:
		return nil, errors.New("test has no terminal target")
	}
	if err != nil {
		return nil, err
	}
	comparison := actual
	comparison.ViewID = expected.ViewID
	if expected.Backend == "herdr" {
		comparison.WorkspaceID = expected.WorkspaceID
		comparison.PaneID = expected.PaneID
	}
	if comparison != expected {
		return nil, invalidTarget("terminal target replaced")
	}
	if mode == targetVerify && actual != expected {
		return nil, errors.New("terminal moved during verification")
	}
	result := map[string]any{"v": 1, "status": "valid", "locator": actual}
	if panePID > 0 {
		result["tmux_pane_pid"] = panePID
	}
	return result, nil
}
func identityText(dev, ino uint64, sec, nsec int64) string {
	return "socket-v1:" + digest(fmt.Sprintf("%d:%d:%d:%d", dev, ino, sec, nsec))
}

func targetErrorCode(err error) string {
	var failure targetFailure
	if errors.As(err, &failure) {
		return failure.code
	}
	return "target_query_unavailable"
}
