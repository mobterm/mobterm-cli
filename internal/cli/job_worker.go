package cli

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"
)

// Preserve the legacy combined tail alongside optional paged history.
// Each stream is drained independently
// and carries one bit of provenance per byte in the final serialisation.
type quickOutputTail struct {
	mu           sync.Mutex
	history      *quickHistory
	data         [quickResultTailLimit]byte
	stream       [quickResultTailLimit]bool
	offset, used int
	bytesSeen    int64
	truncated    bool
}
type quickStreamWriter struct {
	tail   *quickOutputTail
	stderr bool
}

func (w quickStreamWriter) Write(p []byte) (int, error) {
	t := w.tail
	t.mu.Lock()
	defer t.mu.Unlock()
	n := len(p)
	if t.history != nil {
		t.history.append(p, w.stderr)
	}
	t.bytesSeen += int64(n)
	if len(p) > len(t.data) {
		p = p[len(p)-len(t.data):]
		t.truncated = true
	}
	for _, b := range p {
		t.data[t.offset] = b
		t.stream[t.offset] = w.stderr
		t.offset = (t.offset + 1) % len(t.data)
		if t.used < len(t.data) {
			t.used++
		} else {
			t.truncated = true
		}
	}
	return n, nil
}
func (t *quickOutputTail) snapshot() ([]byte, []byte, bool) {
	b, mask, truncated, _ := t.snapshotWithCount()
	return b, mask, truncated
}
func (t *quickOutputTail) snapshotWithCount() ([]byte, []byte, bool, int64) {
	t.mu.Lock()
	defer t.mu.Unlock()
	b, mask := make([]byte, t.used), make([]byte, (t.used+7)/8)
	for i := range b {
		idx := (t.offset + len(t.data) - t.used + i) % len(t.data)
		b[i] = t.data[idx]
		if t.stream[idx] {
			mask[i/8] |= 1 << uint(i%8)
		}
	}
	return b, mask, t.truncated, t.bytesSeen
}

type quickChild struct {
	process     *os.Process
	out, stderr *os.File
	drained     chan struct{}
	tail        quickOutputTail
}

func startQuickChild(shell, command string, account *quickAccount) (*quickChild, error) {
	c, err := launchQuickChild(shell, command, account)
	if err == nil {
		if account != nil && account.launch != nil {
			c.tail.history = new(quickHistory)
		}
		c.capture(quickStreamWriter{&c.tail, false}, quickStreamWriter{&c.tail, true})
	}
	return c, err
}

func launchQuickChild(shell, command string, account *quickAccount) (*quickChild, error) {
	rd, out, err := os.Pipe()
	if err != nil {
		return nil, err
	}
	defer out.Close()
	re, stderr, err := os.Pipe()
	if err != nil {
		rd.Close()
		return nil, err
	}
	defer stderr.Close()
	input, err := os.Open(os.DevNull)
	if err != nil {
		rd.Close()
		re.Close()
		return nil, err
	}
	defer input.Close()
	attr := &os.ProcAttr{Files: []*os.File{input, out, stderr}, Sys: &syscall.SysProcAttr{Setpgid: true}}
	if account == nil {
		attr.Env = os.Environ()
	} else if account.launch != nil {
		attr.Env, attr.Dir = account.launch.Env, account.launch.Directory
	} else {
		attr.Dir = account.home
		attr.Env = []string{"HOME=" + account.home, "USER=" + account.name, "LOGNAME=" + account.name,
			"PATH=/usr/local/bin:/usr/bin:/bin:/usr/sbin:/sbin"}
	}
	p, err := os.StartProcess(shell, []string{filepath.Base(shell), "-c", command}, attr)
	if errors.Is(err, syscall.E2BIG) && account != nil && account.launch != nil {
		// execve refused the first attempt before any shell could start. Feed
		// an oversized script on a private pipe while keeping stdin at /dev/null.
		var script, writer *os.File
		script, writer, err = os.Pipe()
		if err == nil {
			attr.Files = append(attr.Files, script)
			p, err = os.StartProcess(shell, []string{filepath.Base(shell), "/dev/fd/3"}, attr)
			script.Close()
			if err != nil {
				writer.Close()
			} else {
				go func() { defer writer.Close(); _, _ = io.WriteString(writer, command) }()
			}
		}
	}
	if err != nil {
		rd.Close()
		re.Close()
		return nil, quickSpawnError(err)
	}
	return &quickChild{process: p, out: rd, stderr: re, drained: make(chan struct{})}, nil
}

func (c *quickChild) capture(stdout, stderr io.Writer) {
	var wg sync.WaitGroup
	for i, f := range []*os.File{c.out, c.stderr} {
		output := []io.Writer{stdout, stderr}[i]
		wg.Go(func() { _, _ = io.Copy(output, f) })
	}
	go func() { wg.Wait(); close(c.drained) }()
}

func (c *quickChild) drain() {
	select {
	case <-c.drained:
	case <-time.After(250 * time.Millisecond):
	}
	c.out.Close()
	c.stderr.Close()
	<-c.drained
}

func quickWorker(s Store, api API) error {
	request, ready := os.NewFile(3, "job-packet"), os.NewFile(4, "job-ready")
	defer request.Close()
	defer ready.Close()
	syscall.CloseOnExec(3)
	syscall.CloseOnExec(4)
	for _, f := range []*os.File{request, ready} {
		info, err := f.Stat()
		if err != nil || info.Mode()&os.ModeNamedPipe == 0 {
			return errors.New("invalid_worker_pipe")
		}
	}
	_ = request.SetReadDeadline(time.Now().Add(10 * time.Second))
	raw, err := io.ReadAll(io.LimitReader(request, quickJobFrameLimit+1))
	request.Close()
	var q quickWorkerPacket
	if err != nil || len(raw) > quickJobFrameLimit || interactionJSON(raw, &q) != nil || q.validate() != nil {
		return errors.New("invalid_request")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	r, child, state, code := admitQuickJob(ctx, s, q)
	cancel()
	_ = json.NewEncoder(ready).Encode(quickJobReply{quickResultIdentity: q.quickResultIdentity, State: state, Error: code})
	ready.Close()
	if child == nil {
		return nil
	}
	key, _ := decode64(q.ResultKey, 32)
	// Only bounded metadata and the in-memory result key survive acceptance.
	// Do not retain the original command or wire packet during execution.
	raw = nil
	q.CommandB64 = ""
	q.Environment = nil
	q.Launch = nil
	q.WorkingDirectory = nil
	q.ResultKey = ""
	stopProgress := serveQuickProgress(r, key, &child.tail)
	stopPages := serveQuickPages(r, key, &child.tail)
	result, err := waitQuickChild(context.Background(), s, r, child, time.Duration(q.TimeoutSeconds)*time.Second)
	stopPages()
	stopProgress()
	if err != nil {
		clear(key)
		return err
	}
	result.Output, result.StderrMask, result.Truncated = child.tail.snapshot()
	var archive []byte
	if child.tail.history != nil {
		archive, _ = child.tail.history.archive(r.quickResultIdentity, result.OccurredAt, key)
	}
	receipt, err := sealQuickResult(key, q.quickResultIdentity, result)
	clear(key)
	if err != nil {
		return err
	}
	finish, done := context.WithTimeout(context.Background(), 10*time.Second)
	defer done()
	unlock, err := s.lock(finish)
	if err != nil {
		return err
	}
	current, err := getQuickJob(s, q.quickResultIdentity)
	if err == nil && current.WorkerBirth == r.WorkerBirth && current.Worker == os.Getpid() {
		err = saveQuickReceipt(s, receipt, time.Now().Unix())
		if err == nil {
			// The independent output archive must not suppress native termination
			// or the sealed terminal tail when quota or storage is unavailable.
			if archive != nil {
				_ = saveQuickArchive(s, r.quickResultIdentity, archive, time.Now().Unix())
			}
			current.LeaseUntil = 0
			current.State = result.State
			current.ExitCode = result.ExitCode
			current.Signal = result.Signal
			current.OccurredAt = result.OccurredAt
			current.Child = 0
			current.ChildBirth = ""
			current.Worker = 0
			current.WorkerBirth = ""
			current.Stop = false
			current.Delivery = "policy_unavailable"
			if current.Notification != nil {
				current.Delivery = "pending"
			} else if current.PairID == "" {
				current.Delivery = "not_requested"
			}
			err = current.save(s)
		}
	} else {
		err = errors.New("identity_mismatch")
	}
	unlock()
	if err != nil {
		return err
	}
	notify, stop := context.WithTimeout(withDeliveryRetries(context.Background()), 35*time.Second)
	defer stop()
	return recoverQuickCompletion(notify, s, api, current, true)
}

// Reserve the identity durably before starting the shell. The global lock
// covers just the transaction and exec acknowledgement, never the execution.
func admitQuickJob(ctx context.Context, s Store, q quickWorkerPacket) (quickJobRecord, *quickChild, string, string) {
	account, shellErr := lookupQuickAccount(ctx)
	var isolated *quickAccount
	if q.Runtime != nil {
		isolated = &account
	}
	birth, birthErr := processIdentity(os.Getpid())
	command, _ := quickScript(q.CommandB64)
	unlock, err := s.lock(ctx)
	if err != nil {
		return quickJobRecord{}, nil, "error", "job_store_failed"
	}
	defer unlock()
	var runtimePair string
	if q.Runtime != nil {
		runtimePair = q.Runtime.Envelope.PairID
		if err = q.Runtime.check(ctx, s, q.quickStart); err != nil {
			return quickJobRecord{}, nil, "error", safeCode(err.Error())
		}
	}
	r, err := getQuickJob(s, q.quickResultIdentity)
	if err == nil {
		if r.KeyDigest != digest(q.ResultKey) || runtimePair != "" && r.RuntimePairID != runtimePair {
			return r, nil, "error", "identity_mismatch"
		}
		if r.State == "not_started" {
			return r, nil, r.State, r.Error
		}
		if r.State == "running" && sameQuickProcess(r.Worker, r.WorkerBirth) ||
			r.OccurredAt > 0 && validQuickCommandTermination(r.State, r.ExitCode, r.Signal) {
			return r, nil, "accepted", ""
		}
		return r, nil, "error", "handoff_unknown"
	}
	if !errors.Is(err, os.ErrNotExist) {
		return r, nil, "error", "identity_mismatch"
	}
	if checkUninstallFence(s) != nil {
		return r, nil, "not_started", "uninstall_in_progress"
	}
	if shellErr != nil || isolated != nil && (account.name == "" || !safeUninstallPath(account.home)) {
		return r, nil, "not_started", "unsupported_shell"
	}
	if q.SubmitProtocol == 3 {
		if isolated == nil || q.Launch == nil || q.Launch.Home != account.home || q.Launch.Shell != account.shell || q.Launch.User != account.name || q.Launch.Directory != q.directory(account.home) {
			return r, nil, "not_started", "shell_environment_failed"
		}
		isolated.launch = q.Launch
	}
	if birthErr != nil {
		return r, nil, "not_started", "worker_unavailable"
	}
	now := time.Now().Unix()
	if now >= q.SubmitUntil || q.SubmitUntil > now+120 {
		return r, nil, "not_started", "expired"
	}
	// Completion pushes require the original submission grant. Losing a
	// notification destination cannot prevent local execution.
	var notification *quickNotificationAuthority
	if q.NotificationAuthority != nil {
		pairs, err := s.pairs()
		p := pairs[q.PairID]
		binding := *q.NotificationAuthority
		binding.Origin = strings.TrimSuffix(binding.Origin, "/")
		if err == nil && p.Status == "active" && p.InstallationID == q.InstallationID && p.PairID == q.PairID && binding.Origin == strings.TrimSuffix(p.APIURL, "/") {
			notification = &binding
		}
	}
	if err := makeQuickJobRoom(s, q.InstallationID, now); err != nil {
		return r, nil, "not_started", safeCode(err.Error())
	}
	if q.Runtime != nil {
		// Store scanning can outlive the grant window. Check again at claim.
		if err = q.Runtime.check(ctx, s, q.quickStart); err != nil {
			return r, nil, "error", safeCode(err.Error())
		}
	}
	r = quickJobRecord{RuntimePairID: runtimePair, SubmitProtocol: q.SubmitProtocol, Notification: notification, quickJobReply: quickJobReply{quickResultIdentity: q.quickResultIdentity, State: "accepted", StartedAt: now}, Owner: os.Getuid(),
		PairID: q.PairID, EventID: q.EventID, CommandName: q.CommandName,
		KeyDigest: digest(q.ResultKey), Worker: os.Getpid(), WorkerBirth: birth, SubmitUntil: q.SubmitUntil, Deadline: now + int64(q.TimeoutSeconds)}
	if q.Mode == "foreground" {
		r.LeaseUntil = now + foregroundLeaseSeconds
	}
	if err := r.save(s); err != nil {
		return r, nil, "error", "job_store_failed"
	}
	child, err := startQuickChild(account.shell, command, isolated)
	if err != nil {
		r.State = "not_started"
		r.LeaseUntil = 0
		r.StartedAt = 0
		r.Error = safeCode(err.Error())
		r.OccurredAt = time.Now().Unix()
		r.Worker = 0
		r.WorkerBirth = ""
		if err := r.save(s); err != nil {
			return r, nil, "error", "job_store_failed"
		}
		return r, nil, r.State, r.Error
	}
	r.Child = child.process.Pid
	r.ChildBirth, err = processIdentity(r.Child)
	r.State = "running"
	if saveErr := r.save(s); err != nil || saveErr != nil {
		return r, child, "error", "handoff_unknown"
	}
	return r, child, "accepted", ""
}

// The worker is the sole waiter. During TERM grace it deliberately leaves even
// a zombie child unreaped so its PID/process group cannot be recycled before
// the final group KILL. Remote cancellation only records intent for this worker.
func waitQuickChild(ctx context.Context, s Store, r quickJobRecord, c *quickChild, budget time.Duration) (quickResultPlain, error) {
	defer c.drain()
	defer c.process.Release()
	exitNotice := make(chan os.Signal, 1)
	signal.Notify(exitNotice, syscall.SIGCHLD)
	defer signal.Stop(exitNotice)
	limit := time.NewTimer(budget)
	defer limit.Stop()
	checkStop := time.NewTicker(time.Second)
	defer checkStop.Stop()
	var status syscall.WaitStatus
	reason := ""
	for {
		pid, err := syscall.Wait4(r.Child, &status, syscall.WNOHANG, nil)
		if errors.Is(err, syscall.EINTR) {
			continue
		}
		if err != nil {
			return quickResultPlain{}, err
		}
		if pid == r.Child {
			break
		}
		if reason != "" {
			group, err := syscall.Getpgid(r.Child)
			if err != nil || group != r.Child || !sameQuickProcess(r.Child, r.ChildBirth) {
				// Exit can race the timeout. A waitable direct child belongs to
				// this worker even on systems that hide zombie birth records.
				if pid, waitErr := syscall.Wait4(r.Child, &status, syscall.WNOHANG, nil); waitErr == nil && pid == r.Child {
					reason = ""
					break
				}
				return quickResultPlain{}, errors.New("child_identity_changed")
			}
			if err := syscall.Kill(-group, syscall.SIGTERM); err != nil && !errors.Is(err, syscall.ESRCH) {
				return quickResultPlain{}, err
			}
			// The verified group ID remains reserved by our unreaped child
			// throughout this grace period, including when TERM makes it a zombie.
			time.Sleep(500 * time.Millisecond)
			if err := syscall.Kill(-group, syscall.SIGKILL); err != nil && !errors.Is(err, syscall.ESRCH) {
				// Darwin can return EPERM for a group whose last member is
				// already a zombie. Accept only the actual collected exit.
				if pid, waitErr := syscall.Wait4(r.Child, &status, syscall.WNOHANG, nil); waitErr == nil && pid == r.Child {
					break
				}
				return quickResultPlain{}, err
			}
			// A task stuck in a kernel wait may survive an issued KILL for
			// an unbounded time. Leave its obligation unknown in that case.
			reapLimit := time.Now().Add(2 * time.Second)
			for {
				pid, waitErr := syscall.Wait4(r.Child, &status, syscall.WNOHANG, nil)
				if waitErr == nil && pid == r.Child {
					break
				}
				if waitErr != nil && !errors.Is(waitErr, syscall.EINTR) {
					return quickResultPlain{}, waitErr
				}
				if time.Now().After(reapLimit) {
					return quickResultPlain{}, errors.New("termination_unconfirmed")
				}
				time.Sleep(20 * time.Millisecond)
			}
			break
		}
		select {
		case <-exitNotice:
		case <-ctx.Done():
			reason = "stopped"
		case <-limit.C:
			reason = "timed_out"
		case <-checkStop.C:
			if r.JobID == "" {
				continue
			}
			latest, err := getQuickJob(s, r.quickResultIdentity)
			if r.LeaseUntil != 0 {
				if err == nil && latest.WorkerBirth == r.WorkerBirth && latest.Worker == os.Getpid() && latest.LeaseUntil > r.LeaseUntil {
					r.LeaseUntil = latest.LeaseUntil
				}
				if time.Now().Unix() >= r.LeaseUntil {
					reason = "stopped"
				}
			}
			if err == nil && latest.Stop && latest.Owner == r.Owner && latest.Worker == os.Getpid() &&
				latest.WorkerBirth == r.WorkerBirth && latest.Child == r.Child && latest.ChildBirth == r.ChildBirth {
				reason = "stopped"
			}
		}
	}
	result := quickResultPlain{StartedAt: r.StartedAt, OccurredAt: max(time.Now().Unix(), r.StartedAt), State: reason}
	if status.Exited() {
		code := status.ExitStatus()
		result.ExitCode = &code
		if reason == "" {
			if code == 0 {
				result.State = "succeeded"
			} else {
				result.State = "failed"
			}
		}
	} else if status.Signaled() {
		sig := int(status.Signal())
		result.Signal = &sig
		if reason == "" {
			result.State = "signaled"
		}
	} else {
		return quickResultPlain{}, errors.New("unknown_exit")
	}
	return result, nil
}
