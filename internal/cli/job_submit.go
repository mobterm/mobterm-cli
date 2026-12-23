package cli

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unicode/utf8"
)

const quickJobFrameLimit = 2 << 20
const quickCommandLimit = 1 << 20
const quickNativeBackend = "quick_command_native_v1"

type quickStart struct {
	quickResultIdentity
	Mode                  string                      `json:"mode,omitempty"`
	WorkingDirectory      *string                     `json:"working_directory,omitempty"`
	LoadLoginEnvironment  *bool                       `json:"load_login_environment,omitempty"`
	Environment           *map[string]string          `json:"environment,omitempty"`
	SubmitProtocol        int                         `json:"submit_protocol"`
	NotificationAuthority *quickNotificationAuthority `json:"notification_authority,omitempty"`
	PairID                string                      `json:"pair_id,omitempty"`
	EventID               string                      `json:"event_id,omitempty"`
	CommandName           string                      `json:"command_name"`
	CommandB64            string                      `json:"command_b64"`
	ResultKey             string                      `json:"result_key"`
	TimeoutSeconds        int                         `json:"timeout_seconds"`
	SubmitUntil           int64                       `json:"submit_until"`
	Challenge             string                      `json:"challenge"`
}

type quickJobReply struct {
	quickResultIdentity
	State      string `json:"state"`
	Error      string `json:"error,omitempty"`
	StartedAt  int64  `json:"started_at,omitempty"`
	OccurredAt int64  `json:"occurred_at,omitempty"`
	ExitCode   *int   `json:"exit_code,omitempty"`
	Signal     *int   `json:"signal,omitempty"`
}

func quickScript(encoded string) (string, error) {
	if encoded == "" || len(encoded) > base64.StdEncoding.EncodedLen(quickCommandLimit) {
		return "", errors.New("invalid_command")
	}
	raw, err := base64.StdEncoding.Strict().DecodeString(encoded)
	if err != nil || len(raw) > quickCommandLimit || !utf8.Valid(raw) || bytes.IndexByte(raw, 0) >= 0 ||
		base64.StdEncoding.EncodeToString(raw) != encoded {
		return "", errors.New("invalid_command")
	}
	return string(raw), nil
}
func (q quickStart) digest() string {
	parts := []string{"mobterm/quick-command-start/2", q.InstallationID, q.JobID, q.CommandID, q.PairID, q.EventID,
		base64.StdEncoding.EncodeToString([]byte(q.CommandName)), strconv.Itoa(q.TimeoutSeconds), q.CommandB64}
	if a := q.NotificationAuthority; a != nil {
		parts = append(parts, a.Origin, strconv.FormatInt(a.CapabilityGeneration, 10), strconv.FormatInt(a.PolicyGeneration, 10))
	}
	parts = append(parts, q.ResultKey)
	if q.SubmitProtocol == 3 && q.WorkingDirectory != nil && q.LoadLoginEnvironment != nil && q.Environment != nil {
		parts[0] = "mobterm/quick-command-start/3"
		login := "0"
		if *q.LoadLoginEnvironment {
			login = "1"
		}
		parts = append(parts, q.Mode, base64.StdEncoding.EncodeToString([]byte(*q.WorkingDirectory)), login)
		for _, name := range slices.Sorted(maps.Keys(*q.Environment)) {
			parts = append(parts, name+"="+base64.StdEncoding.EncodeToString([]byte((*q.Environment)[name])))
		}
	}
	return digest(strings.Join(parts, "\n"))
}

func (q quickStart) validate() error {
	hasTarget := opaqueID.MatchString(q.PairID) && opaqueID.MatchString(q.EventID)
	if !q.validExecution() || q.NotificationAuthority == nil && (q.PairID != "" || q.EventID != "") || q.NotificationAuthority != nil && !hasTarget {
		return errors.New("invalid_request")
	}
	if !q.quickResultIdentity.valid() || !validQuickCommandName(q.CommandName) ||
		q.NotificationAuthority != nil && !q.NotificationAuthority.valid() ||
		q.TimeoutSeconds < 1 || q.TimeoutSeconds > 604800 || q.RequestDigest != q.digest() {
		return errors.New("invalid_request")
	}
	if _, err := decode64(q.ResultKey, 32); err != nil {
		return errors.New("invalid_request")
	}
	_, err := quickScript(q.CommandB64)
	return err
}

type quickAccount struct {
	name, home, shell string
	launch            *quickLaunch
}

func quickAccountShell(ctx context.Context) (string, error) {
	account, err := lookupQuickAccount(ctx)
	return account.shell, err
}

// Resolve the actual UID's account shell through the platform account database.
// Do not consult mutable shell or user environment hints.
func lookupQuickAccount(ctx context.Context) (quickAccount, error) {
	if os.Getuid() != os.Geteuid() || os.Getgid() != os.Getegid() {
		return quickAccount{}, errors.New("unsupported_shell")
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	uid := strconv.Itoa(os.Getuid())
	var cmd *exec.Cmd
	switch runtime.GOOS {
	case "darwin":
		cmd = exec.CommandContext(ctx, "/usr/bin/dscacheutil", "-q", "user", "-a", "uid", uid)
	case "linux", "freebsd":
		cmd = exec.CommandContext(ctx, "/usr/bin/getent", "passwd", uid)
	default:
		return quickAccount{}, errors.New("unsupported_shell")
	}
	pipe, err := cmd.StdoutPipe()
	if err != nil || cmd.Start() != nil {
		return quickAccount{}, errors.New("unsupported_shell")
	}
	raw, err := io.ReadAll(io.LimitReader(pipe, 8193))
	pipe.Close()
	if waitErr := cmd.Wait(); err != nil || waitErr != nil || len(raw) > 8192 {
		return quickAccount{}, errors.New("unsupported_shell")
	}
	var account quickAccount
	if runtime.GOOS == "darwin" {
		gotUID := ""
		for line := range strings.SplitSeq(strings.TrimSpace(string(raw)), "\n") {
			key, value, ok := strings.Cut(line, ": ")
			if !ok {
				continue
			}
			switch key {
			case "uid":
				if gotUID != "" {
					return quickAccount{}, errors.New("unsupported_shell")
				}
				gotUID = value
			case "name":
				account.name = value
			case "dir":
				account.home = value
			case "shell":
				if account.shell != "" {
					return quickAccount{}, errors.New("unsupported_shell")
				}
				account.shell = value
			}
		}
		if gotUID != uid {
			return quickAccount{}, errors.New("unsupported_shell")
		}
	} else {
		fields := strings.Split(strings.TrimSpace(string(raw)), ":")
		if len(fields) != 7 || fields[2] != uid {
			return quickAccount{}, errors.New("unsupported_shell")
		}
		account.name, account.home, account.shell = fields[0], fields[5], fields[6]
	}
	account.shell, err = quickSupportedShell(account.shell)
	return account, err
}

func quickSupportedShell(shell string) (string, error) {
	switch filepath.Base(shell) {
	case "bash":
		// BASH_ENV explicitly requests an additional startup script for every
		// non-interactive invocation. Re-entering it can repeat side effects
		// already performed by sshd's outer account shell.
		if os.Getenv("BASH_ENV") != "" {
			return "", errors.New("unsupported_shell")
		}
	case "zsh", "sh", "dash":
	default:
		return "", errors.New("unsupported_shell")
	}
	info, err := os.Stat(shell)
	if !filepath.IsAbs(shell) || err != nil || !info.Mode().IsRegular() || syscall.Access(shell, 1) != nil {
		return "", errors.New("unsupported_shell")
	}
	return shell, nil
}

func readQuickFrame(ctx context.Context, in io.Reader, target any) error {
	var raw json.RawMessage
	if readStrictFrame(ctx, in, &raw, quickJobFrameLimit) != nil || decodeQuickResultObject(raw, target) != nil {
		return errors.New("invalid_request")
	}
	return nil
}

func quickSpawnError(err error) error {
	if errors.Is(err, syscall.E2BIG) {
		return errors.New("argument_too_large")
	}
	return errors.New("spawn_failed")
}

func submitQuickJob(ctx context.Context, s Store, in io.Reader, out io.Writer) (any, error) {
	if _, err := quickAccountShell(ctx); err != nil {
		return nil, err
	}
	id, err := s.existingInstallation()
	if err != nil {
		return nil, errors.New("installation_unavailable")
	}
	now := time.Now().Unix()
	until, challenge := now+120, randomID()
	if err := json.NewEncoder(out).Encode(map[string]any{"v": 1, "state": "prepared", "installation_id": id, "quick_command_submit_protocols": []int{2},
		"server_time": now, "submit_until": until, "challenge": challenge}); err != nil {
		return nil, errors.New("prepare_failed")
	}
	var q quickStart
	if readQuickFrame(ctx, in, &q) != nil || q.SubmitProtocol != 2 || q.validate() != nil ||
		q.InstallationID != id || q.Challenge != challenge || q.SubmitUntil != until {
		return nil, errors.New("invalid_request")
	}
	exe, err := os.Executable()
	if err != nil {
		return nil, errors.New("worker_unavailable")
	}
	reply, err := handoffQuickJob(ctx, exe, q)
	if err != nil {
		return nil, err
	}
	return reply, nil
}

// Both inherited descriptors are private pipes. The worker never inherits
// SSH stdio, its PTY, its cancellation scope, or a shell command in argv/env.
func handoffQuickJob(ctx context.Context, exe string, q quickStart) (quickJobReply, error) {
	return handoffQuickWorker(ctx, exec.Command(exe, "job", "worker"), quickWorkerPacket{quickStart: q})
}

type quickWorkerPacket struct {
	quickStart
	Launch  *quickLaunch       `json:"launch,omitempty"`
	Runtime *runtimeQuickProof `json:"runtime,omitempty"`
}

func handoffQuickWorker(ctx context.Context, cmd *exec.Cmd, q quickWorkerPacket) (quickJobReply, error) {
	var reply quickJobReply
	request, send, err := os.Pipe()
	if err != nil {
		return reply, errors.New("worker_unavailable")
	}
	defer request.Close()
	defer send.Close()
	recv, ready, err := os.Pipe()
	if err != nil {
		return reply, errors.New("worker_unavailable")
	}
	defer recv.Close()
	defer ready.Close()
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	cmd.ExtraFiles = []*os.File{request, ready}
	if err := cmd.Start(); err != nil {
		return reply, errors.New("worker_unavailable")
	}
	request.Close()
	ready.Close()
	go func() { _ = cmd.Wait() }()
	if deadline, ok := ctx.Deadline(); ok {
		_ = send.SetWriteDeadline(deadline)
		_ = recv.SetReadDeadline(deadline)
	}
	if err := ctx.Err(); err != nil {
		return reply, err
	}
	if err := json.NewEncoder(send).Encode(q); err != nil {
		return reply, errors.New("handoff_unknown")
	}
	send.Close()
	raw, err := io.ReadAll(io.LimitReader(recv, 4097))
	if err != nil || len(raw) > 4096 || interactionJSON(raw, &reply) != nil || reply.quickResultIdentity != q.quickResultIdentity {
		return quickJobReply{}, errors.New("handoff_unknown")
	}
	if reply.State == "error" {
		return quickJobReply{}, errors.New(safeCode(reply.Error))
	}
	return reply, nil
}
