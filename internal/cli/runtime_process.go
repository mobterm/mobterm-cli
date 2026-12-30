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
	"slices"
	"strings"

	"syscall"
	"time"
)

// An explicit, read-only IPC greeting selects this extension. Passive clients
// continue to receive the original strict status object.
type runtimeLiveBusiness struct {
	Protocol          int      `json:"protocol"`
	Capabilities      []string `json:"capabilities"`
	ConfirmEnrollment bool     `json:"confirm_enrollment"`
}

// Older clients strictly decode the greeting but already ignore unrecognized
// capability names. This IPC-only feature is never a grant or a relay route.
const runtimeIPCPairRetirement = "pair.retirement/v1"

func installedRuntimeBusiness() *runtimeLiveBusiness {
	return &runtimeLiveBusiness{Protocol: 1, Capabilities: runtimeBusinessCapabilities, ConfirmEnrollment: true}
}

type runtimeLive struct {
	Traffic        *runtimeTrafficSnapshot `json:"traffic,omitempty"`
	Business       *runtimeLiveBusiness    `json:"business,omitempty"`
	WorkHealth     string                  `json:"work_health,omitempty"`
	RelayReason    string                  `json:"relay_reason,omitempty"`
	RelayConnected bool                    `json:"relay_connected"`
	ID             string                  `json:"runtime_id"`
	Epoch          string                  `json:"run_epoch"`
	PID            int                     `json:"pid"`
	Birth          string                  `json:"birth"`
	Version        string                  `json:"version"`
}

func runtimeSocket(r runtimeRecord) string {
	// A fixed, short pathname also supports arbitrarily long XDG config paths.
	base := "/tmp"
	if platformOS == "darwin" {
		base = "/private/tmp"
	}
	return filepath.Join(base, fmt.Sprintf("mobterm-rt-%d-%s", os.Geteuid(), digest(r.Owner + "\n" + r.ID)[:32]), "status.sock")
}

func runtimeLockPath(s Store, key string) string {
	return filepath.Join(filepath.Dir(runtimeStateFile(s, key)), key+".lifetime")
}

func runtimeHeld(s Store, key string) (bool, error) {
	f, err := os.OpenFile(runtimeLockPath(s, key), os.O_CREATE|os.O_RDWR|syscall.O_NOFOLLOW, 0600)
	if err != nil {
		return false, err
	}
	defer f.Close()
	switch err = syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err {
	case nil:
		return false, nil
	case syscall.EWOULDBLOCK:
		return true, nil
	default:
		return false, err
	}
}

func runtimeIPC(r runtimeRecord) (*runtimeLive, error) {
	live, err := readRuntimePeer(r)
	// A newly started daemon can miss the first status deadline on slow
	// hosts. Retry only that read against the same authenticated epoch.
	if errors.Is(err, os.ErrDeadlineExceeded) {
		return readRuntimePeer(r)
	}
	return live, err
}

// A peer exiting during identification can cause Darwin to return
// ENOTCONN between LOCAL_PEERCRED and LOCAL_PEERPID. Discard
// that socket and all its data. Nothing has been sent at this point.
func dialRuntimePeer(path string, identify func(*net.UnixConn) (int, int, error)) (*net.UnixConn, int, error) {
	for attempt := 0; attempt < 2; attempt++ {
		if err := doctorDirectory(filepath.Dir(path)); err != nil {
			return nil, 0, err
		}
		conn, err := net.DialTimeout("unix", path, 250*time.Millisecond)
		if err != nil {
			return nil, 0, err
		}
		c := conn.(*net.UnixConn)
		c.SetDeadline(time.Now().Add(500 * time.Millisecond))
		pid, uid, err := identify(c)
		if err == nil && uid == os.Geteuid() {
			return c, pid, nil
		}
		c.Close()
		if !errors.Is(err, syscall.ENOTCONN) {
			break
		}
	}
	return nil, 0, errors.New("runtime_peer_unverified")
}

func readRuntimePeer(r runtimeRecord) (*runtimeLive, error) {
	c, pid, err := dialRuntimePeer(runtimeSocket(r), codexSocketPeer)
	if err != nil {
		return nil, err
	}
	defer c.Close()
	if _, err := c.Write([]byte{1}); err != nil {
		return nil, err
	}
	birth, err := processIdentity(pid)
	if err != nil {
		return nil, errors.New("runtime_peer_unverified")
	}
	raw, err := io.ReadAll(io.LimitReader(c, 2049))
	var live runtimeLive
	if err != nil {
		return nil, err
	}
	if len(raw) > 2048 || interactionJSON(raw, &live) != nil || live.ID != r.ID || live.Epoch != r.Epoch || live.PID != pid || live.Birth != birth || live.Version == "" || live.Business == nil || live.Business.Protocol != 1 {
		return nil, errors.New("runtime_peer_unverified")
	}
	return &live, nil
}

func observeRuntime(s Store, key string, r runtimeRecord) (*runtimeLive, error) {
	held, err := runtimeHeld(s, key)
	if err != nil || !held {
		return nil, err
	}
	return runtimeIPC(r)
}

func waitRuntimeExit(ctx context.Context, s Store, key string, old runtimeRecord) error {
	_, _ = runtimeIPC(old)
	for {
		held, err := runtimeHeld(s, key)
		if err != nil || !held {
			return err
		}
		if !sleepRuntime(ctx, 25*time.Millisecond) {
			return errors.New("runtime_stop_unconfirmed")
		}
	}
}

func startRuntimeProcess(ctx context.Context, s Store, key string, r runtimeRecord) (*runtimeLive, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if os.Geteuid() == 0 {
		return nil, errors.New("privileged_user")
	}
	binary := r.Executable
	if !filepath.IsAbs(binary) {
		return nil, errors.New("runtime_executable_unverified")
	}
	read, write, err := os.Pipe()
	if err != nil {
		return nil, err
	}
	defer read.Close()
	cmd := exec.Command(binary, "daemon", "serve", key, r.Epoch)
	// Only configuration needed for the runtime follows it out of the SSH
	// session. Closed stdio is connected to the OS null device by os/exec.
	cmd.Env = runtimeEnvironment(s)
	cmd.Dir = "/"
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	cmd.ExtraFiles = []*os.File{write}
	err = cmd.Start()
	write.Close()
	if err != nil {
		return nil, errors.New("runtime_spawn_failed")
	}
	go cmd.Wait()
	if d, ok := ctx.Deadline(); ok {
		read.SetReadDeadline(d)
	}
	line, err := bufio.NewReaderSize(io.LimitReader(read, 16), 16).ReadString('\n')
	if err != nil || line != "ready\n" {
		return nil, errors.New("runtime_start_unconfirmed")
	}
	return observeRuntime(s, key, r)
}

func runtimeEnvironment(s Store) []string {
	environment := []string{"MOBTERM_CONFIG_DIR=" + s.Dir}
	// Native handlers need the trusted account's tool search and home paths.
	// Do not inherit terminal selectors, Agent hooks, arbitrary debug variables,
	// or SSH secrets; targets still come exclusively from verified source records.
	for _, name := range []string{"HOME", "PATH", "USER", "LOGNAME", "XDG_CONFIG_HOME", "SSL_CERT_FILE", "SSL_CERT_DIR"} {
		if v := os.Getenv(name); v != "" {
			environment = append(environment, name+"="+v)
		}
	}
	// A supervised integration resolves the same account-selected Agent roots
	// as its installer. Relative roots would acquire a new meaning under /.
	for _, name := range []string{"CODEX_HOME", "CLAUDE_CONFIG_DIR", "OPENCODE_CONFIG_DIR", "XDG_DATA_HOME", "XDG_STATE_HOME", "PI_CODING_AGENT_DIR", "PI_PACKAGE_DIR"} {
		if path := os.Getenv(name); safeUninstallPath(path) && strings.IndexFunc(path, func(c rune) bool { return c < 32 || c == 127 }) < 0 {
			environment = append(environment, name+"="+path)
		}
	}
	// OMP config names are relative to HOME. Named profiles ignore the
	// shared PI_CODING_AGENT_DIR override. Keep the resolved precedence.
	if root := os.Getenv("PI_CONFIG_DIR"); validOMPConfig(root) {
		environment = append(environment, "PI_CONFIG_DIR="+root)
	}
	if _, err := ompAgentDirectory(); err != nil {
		// Pass a rejected profile instead of selecting another account
		// when the configured location cannot be safely forwarded.
		environment = append(environment, "OMP_PROFILE=.")
	} else if profile, _ := ompProfile(); profile != "" {
		environment = append(environment, "OMP_PROFILE="+profile)
	} else if legacy, _ := normalizeOMPProfile(os.Getenv("PI_PROFILE")); legacy != "" {
		// Retain the legacy name so OMP can recognize and ignore a
		// PI_CODING_AGENT_DIR inherited from this now-inactive profile.
		environment = append(environment, "OMP_PROFILE=default", "PI_PROFILE="+legacy)
	}
	// Named databases are relative to OpenCode's data root. Never let
	// an unsupported selection silently select the user's default database.
	if db := os.Getenv("OPENCODE_DB"); db != "" {
		if !safeUninstallPath(db) && !(filepath.Base(db) == db && workspaceSafePath(db) && filepath.Ext(db) == ".db") ||
			strings.IndexFunc(db, func(c rune) bool { return c < 32 || c == 127 }) >= 0 {
			db = ":memory:"
		}
		environment = append(environment, "OPENCODE_DB="+db)
	}
	// Go on macOS uses the platform verifier by default. Keep an explicit
	// custom CA opt-in, without inheriting unrelated runtime debug settings.
	for _, opt := range strings.Split(os.Getenv("GODEBUG"), ",") {
		if opt == "x509sslcertoverrideplatform=1" {
			environment = append(environment, "GODEBUG="+opt)
			break
		}
	}
	return environment
}

func runtimeServe(ctx context.Context, s Store, key, epoch string) error {
	if !opaqueID.MatchString(epoch) {
		return errors.New("runtime_scope_invalid")
	}
	ready := os.NewFile(3, "runtime-ready")
	info, err := ready.Stat()
	if err != nil || info.Mode()&os.ModeNamedPipe == 0 {
		return errors.New("runtime_start_unverified")
	}
	defer ready.Close()
	return serveRuntimeLoop(ctx, s, key, epoch, "", ready)
}

func serveRuntimeLoop(ctx context.Context, s Store, key, epoch, service string, ready *os.File) error {
	if os.Geteuid() == 0 || !bodyHashPattern.MatchString(key) {
		return errors.New("runtime_scope_invalid")
	}

	// An OS restart contends with management before acquiring the lifetime
	// lock. The initial launch already has a parent holding the management lock.
	if service != "" {
		initial, e := readRuntimeRecord(s, key)
		if e != nil {
			return serviceRecordError(e)
		}
		if initial.ServiceToken != service || initial.ManualStop {
			return errServiceInactive
		}
		// A cold boot can lose the entire executable inventory. Serialize its
		// reconstruction with upgrades before taking the scope management lock.
		// The original launch already published a session registration while
		// its parent holds these locks and waits for readiness.
		cold := false
		if serviceDefinition(initial, service) != nil {
			dir, e := runtimeRegistryPath(initial.Executable)
			if e != nil {
				return errServiceInactive
			}
			_, e = os.Lstat(filepath.Join(dir, "session-"+service))
			cold = errors.Is(e, os.ErrNotExist)
		}
		if initial.Recovery.StartedAt != 0 || cold {
			check, cancel := context.WithTimeout(ctx, 3*time.Second)
			releaseRegistry := func() {}
			if cold {
				_, release, e := lockRuntimeRegistry(check, initial.Executable)
				if e != nil {
					cancel()
					return errServiceAdmissionPending
				}
				releaseRegistry = release
			}
			unlock, e := lockFile(check, filepath.Join(filepath.Dir(runtimeStateFile(s, key)), ".control"))
			cancel()
			if e != nil {
				releaseRegistry()
				return errServiceAdmissionPending
			}
			return startAndServeRuntime(ctx, s, key, epoch, service, ready, func() { unlock(); releaseRegistry() })
		}
	}
	return startAndServeRuntime(ctx, s, key, epoch, service, ready, func() {})
}

func startAndServeRuntime(ctx context.Context, s Store, key, epoch, service string, ready *os.File, releaseControl func()) (result error) {
	defer func() {
		if releaseControl != nil {
			releaseControl()
		}
	}()
	life, err := os.OpenFile(runtimeLockPath(s, key), os.O_CREATE|os.O_RDWR|syscall.O_NOFOLLOW, 0600)
	if err != nil {
		if service != "" {
			return serviceRecordError(err)
		}
		return err
	}
	defer life.Close()
	if err = syscall.Flock(int(life.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		if service != "" {
			return errServiceAdmissionPending
		}
		return errors.New("runtime_busy")
	}
	r, err := readRuntimeRecord(s, key)
	if service != "" {
		r, err = admitSupervisedRuntime(ctx, s, key, service)
		if err != nil {
			return err
		}
		epoch = r.Epoch
	}
	if err != nil || r.Epoch != epoch || r.ManualStop || r.ServiceToken != service || checkUninstallFence(s) != nil {
		return errors.New("runtime_start_superseded")
	}
	releaseControl()
	releaseControl = nil
	unregister, err := registerRuntimeProcess(s, key, r)
	if err != nil {
		return err
	}
	defer unregister()
	path := runtimeSocket(r)
	dir := filepath.Dir(path)
	if err = ensureDir(dir, true); err != nil {
		return err
	}
	if err = doctorDirectory(dir); err != nil {
		return err
	}
	if old, e := os.Lstat(path); e == nil {
		if old.Mode()&os.ModeSocket == 0 {
			return errors.New("runtime_socket_conflict")
		}
		if err = os.Remove(path); err != nil {
			return err
		}
	} else if !errors.Is(e, os.ErrNotExist) {
		return e
	}
	listener, err := net.ListenUnix("unix", &net.UnixAddr{Name: path, Net: "unix"})
	if err != nil {
		return err
	}
	defer func() { listener.Close(); _ = os.Remove(dir) }()
	if err = os.Chmod(path, 0600); err != nil {
		return err
	}
	birth, err := processIdentity(os.Getpid())
	if err != nil {
		return err
	}
	live := runtimeLive{ID: r.ID, Epoch: epoch, PID: os.Getpid(), Birth: birth, Version: version}
	wake := make(chan struct{}, 1)
	pairWake := make(chan struct{}, 1)
	retireWake := make(chan struct{}, 1)
	connected := runtimeRelayHealth{deliveryWake: wake, pairWake: pairWake, retireWake: retireWake, snapshotWake: make(chan struct{}, 1)}
	// A running version describes this file only. An installer must restore a
	// fresh process before that process can describe a replacement image.
	ctx = context.WithValue(ctx, runtimeStartedImageKey{}, imageFileID(r.Executable))
	if ready != nil {
		if _, err = ready.WriteString("ready\n"); err != nil {
			return err
		}
		ready.Close()
	}
	if service != "" {
		notifyRuntimeManager("READY=1")
	}
	runCtx, cancel := context.WithCancel(ctx)
	sessions := agentSessionService{ctx: runCtx, store: s, runtime: r, slots: make(chan struct{}, runtimeBusinessSlots)}
	runCtx = context.WithValue(runCtx, sessionServiceKey{}, &sessions)
	endpointsDone := make(chan struct{})
	go func() {
		defer close(endpointsDone)
		runRuntimeEndpoints(runCtx, s, r)
	}()
	rotationDone := make(chan struct{})
	rotationWake := make(chan struct{}, 1)
	go func() {
		defer close(rotationDone)
		maintainRuntimeConnector(runCtx, s, key, r, rotationWake)
	}()
	journalDone := make(chan struct{})
	go func() { defer close(journalDone); runRuntimeJournalCleanup(runCtx, s, key) }()
	quickDone := make(chan struct{})
	go func() { defer close(quickDone); runRuntimeQuickCompletions(runCtx, s, r) }()
	pairDone := make(chan struct{})
	go func() {
		defer close(pairDone)
		runRuntimePairRecovery(runCtx, s, r, pairWake, reconcilePendingPairs)
	}()
	retireDone := make(chan struct{})
	go func() {
		defer close(retireDone)
		var sweep runtimePairRetirement
		runRuntimePairRecovery(runCtx, s, r, retireWake, sweep.reconcile)
	}()
	externalDone := make(chan struct{})
	go func() { defer close(externalDone); sessions.watchExternal(runCtx, wake) }()
	agentDone := make(chan struct{})
	go func() {
		defer close(agentDone)
		api, closeIdle := s.ownedAPI()
		defer closeIdle()
		runRuntimeAgentRecovery(runCtx, s, r, api, wake)
	}()
	var networkDone chan struct{}
	var closeNetwork context.CancelFunc
	var networkCredential string
	var networkGeneration int64
	var networkConfirmation string
	// Consent changes wake the server over local IPC. A changed grant set
	// only reopens the network if its first grant appears or its last goes away.
	waitForDrain := func(done <-chan struct{}) bool {
		timer := time.NewTimer(3 * time.Second)
		defer timer.Stop()
		select {
		case <-done:
			return true
		case <-timer.C:
			return false
		}
	}
	refresh := func(r runtimeRecord, peer *net.UnixConn) error {
		if r.PendingRotation != nil {
			select {
			case rotationWake <- struct{}{}:
			default:
			}
		}
		wanted := false
		for _, g := range r.Grants {
			if g.KeyDigest != "" {
				wanted = true
				break
			}
		}
		// A refusal from a dial in flight may arrive after confirmation. Drain
		// the old dial before using the committed binding, but leave a healthy
		// shared connection serving its other Pairs.
		reason := connected.Reason()
		confirmedWhileOffline := networkConfirmation != r.RelayConfirmation && reason != "connected"
		networkConfirmation = r.RelayConfirmation
		refused := reason == "authorization_required" || reason == "protocol_rejected"
		replace := networkCredential != r.Connector || confirmedWhileOffline || networkGeneration != r.Generation && refused
		if peer != nil {
			// Report the connector for this grant snapshot. Reply before draining
			// workers, which may take longer than the authenticated IPC deadline.
			if !wanted {
				reason = "offline"
			} else if closeNetwork == nil || replace {
				reason = "reconnecting"
			}
			live.RelayReason, live.RelayConnected = reason, reason == "connected"
			live.WorkHealth = connected.WorkHealth()
			live.Traffic = connected.metrics.snapshot()
			replyRuntimeStatus(peer, live, &sessions, retireDone)
		}
		if closeNetwork != nil && (!wanted || replace) {
			closeNetwork()
			if !waitForDrain(networkDone) {
				return errors.New("runtime_worker_drain_timeout")
			}
			closeNetwork = nil
		}
		if wanted && closeNetwork != nil {
			// Reuse IPC wakeups and the existing stop/consent check. Neither
			// disk sampling nor socket writes belong in the IPC loop.
			select {
			case connected.snapshotWake <- struct{}{}:
			default:
			}
		}
		if wanted && closeNetwork == nil {
			networkCredential, networkGeneration = r.Connector, r.Generation
			reconnecting := "reconnecting"
			connected.reason.Store(&reconnecting)
			var netCtx context.Context
			netCtx, closeNetwork = context.WithCancel(runCtx)
			networkDone = make(chan struct{})
			go func() { defer close(networkDone); runRuntimePresence(netCtx, s, key, r, &connected) }()
		}
		return nil
	}
	defer func() {
		cancel()
		// This loop is the daemon's process entry. A worker that cannot drain
		// after cancellation must not keep a stuck service alive indefinitely.
		// A relay request may still be registering its native worker.
		// Stop producers before waiting on the session WaitGroup.
		if closeNetwork != nil && !waitForDrain(networkDone) || !waitForDrain(sessions.drain()) || !waitForDrain(rotationDone) || !waitForDrain(endpointsDone) ||
			!waitForDrain(journalDone) || !waitForDrain(quickDone) || !waitForDrain(agentDone) || !waitForDrain(externalDone) || !waitForDrain(pairDone) || !waitForDrain(retireDone) {
			result = errors.New("runtime_worker_drain_timeout")
		}
		if service != "" && result == nil && ctx.Err() != nil {
			recordRuntimeShutdown(s, key, service, epoch)
		}
	}()
	stopAccept := context.AfterFunc(runCtx, func() { listener.Close() })
	defer stopAccept()
	if err := refresh(r, nil); err != nil {
		return err
	}
	for {
		// A dead management process after persisting a stop cannot leave the
		// daemon running indefinitely even if it missed the wakeup.
		interval := 30 * time.Second
		if service != "" {
			interval = 5 * time.Second
		}
		listener.SetDeadline(time.Now().Add(interval))
		c, e := listener.AcceptUnix()
		if e != nil && runCtx.Err() != nil {
			return nil
		}
		if e != nil {
			var ne net.Error
			if !errors.As(e, &ne) || !ne.Timeout() {
				return e
			}
		}
		current, e := readRuntimeRecord(s, key)
		if e != nil || current.Epoch != epoch || current.ManualStop || current.ServiceToken != service || checkUninstallFence(s) != nil {
			if c != nil {
				c.Close()
			}
			return nil
		}
		if err := refresh(current, c); err != nil {
			return err
		}
		// The same control loop that serves IPC, reloads consent and synchronizes
		// the network workers must make progress before notifying the manager.
		if service != "" {
			if connected.WorkHealth() == "stalled" {
				return errors.New("runtime_worker_stalled")
			}
			notifyRuntimeManager("WATCHDOG=1")
		}
	}
}

func replyRuntimeStatus(c *net.UnixConn, status runtimeLive, sessions *agentSessionService, retireDone <-chan struct{}) {
	pid, uid, err := codexSocketPeer(c)
	if err != nil || uid != os.Geteuid() {
		c.Close()
		return
	}
	c.SetWriteDeadline(time.Now().Add(250 * time.Millisecond))
	var greeting [1]byte
	c.SetReadDeadline(time.Now().Add(50 * time.Millisecond))
	if _, err := io.ReadFull(c, greeting[:]); err == nil {
		switch greeting[0] {
		case 1:
			status.Business = installedRuntimeBusiness()
			select {
			case <-retireDone:
			default:
				status.Business.Capabilities = append(slices.Clone(status.Business.Capabilities), runtimeIPCPairRetirement)
			}
			_ = json.NewEncoder(c).Encode(status)
		case agentSessionGreeting, conversationGreeting, workspaceGreeting:
			sessions.accept(c, pid, greeting[0])
			return
		}
	}
	c.Close()
}
