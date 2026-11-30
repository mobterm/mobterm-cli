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
	"strings"
	"sync/atomic"
	"syscall"
	"time"
)

type runtimeLive struct {
	RelayConnected bool   `json:"relay_connected"`
	ID             string `json:"runtime_id"`
	Epoch          string `json:"run_epoch"`
	PID            int    `json:"pid"`
	Birth          string `json:"birth"`
	Version        string `json:"version"`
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

// Connecting is the only local IPC request. The daemon reloads its private
// intent and either exits, or sends its own status. The client supplies no data.
func runtimeIPC(s Store, key string, r runtimeRecord) (*runtimeLive, error) {
	path := runtimeSocket(r)
	if err := doctorDirectory(filepath.Dir(path)); err != nil {
		return nil, err
	}
	c, err := net.DialTimeout("unix", path, 250*time.Millisecond)
	if err != nil {
		return nil, err
	}
	defer c.Close()
	c.SetDeadline(time.Now().Add(500 * time.Millisecond))
	pid, uid, err := codexSocketPeer(c.(*net.UnixConn))
	if err != nil || uid != os.Geteuid() {
		return nil, errors.New("runtime_peer_unverified")
	}
	birth, err := processIdentity(pid)
	if err != nil {
		return nil, errors.New("runtime_peer_unverified")
	}
	raw, err := io.ReadAll(io.LimitReader(c, 2049))
	var live runtimeLive
	if err != nil || len(raw) > 2048 || interactionJSON(raw, &live) != nil || live.ID != r.ID || live.Epoch != r.Epoch || live.PID != pid || live.Birth != birth || live.Version == "" {
		return nil, errors.New("runtime_peer_unverified")
	}
	return &live, nil
}

func observeRuntime(s Store, key string, r runtimeRecord) (*runtimeLive, error) {
	held, err := runtimeHeld(s, key)
	if err != nil || !held {
		return nil, err
	}
	return runtimeIPC(s, key, r)
}

func waitRuntimeExit(ctx context.Context, s Store, key string, old runtimeRecord) error {
	_, _ = runtimeIPC(s, key, old)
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
	cmd.Env = []string{"MOBTERM_CONFIG_DIR=" + s.Dir}
	// Native handlers need the trusted account's tool search and home paths.
	// Do not inherit terminal selectors, Agent hooks, arbitrary debug variables,
	// or SSH secrets; targets still come exclusively from verified source records.
	for _, name := range []string{"HOME", "PATH", "USER", "LOGNAME", "XDG_CONFIG_HOME", "SSL_CERT_FILE", "SSL_CERT_DIR"} {
		if v := os.Getenv(name); v != "" {
			cmd.Env = append(cmd.Env, name+"="+v)
		}
	}
	// Go on macOS uses the platform verifier by default. Keep an explicit
	// custom CA opt-in, without inheriting unrelated runtime debug settings.
	for _, opt := range strings.Split(os.Getenv("GODEBUG"), ",") {
		if opt == "x509sslcertoverrideplatform=1" {
			cmd.Env = append(cmd.Env, "GODEBUG="+opt)
			break
		}
	}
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

func runtimeServe(ctx context.Context, s Store, key, epoch string) error {
	if os.Geteuid() == 0 || !bodyHashPattern.MatchString(key) || !opaqueID.MatchString(epoch) {
		return errors.New("runtime_scope_invalid")
	}
	// Startup is only valid with the parent's readiness pipe.
	ready := os.NewFile(3, "runtime-ready")
	info, err := ready.Stat()
	if err != nil || info.Mode()&os.ModeNamedPipe == 0 {
		return errors.New("runtime_start_unverified")
	}
	defer ready.Close()
	life, err := os.OpenFile(runtimeLockPath(s, key), os.O_CREATE|os.O_RDWR|syscall.O_NOFOLLOW, 0600)
	if err != nil {
		return err
	}
	defer life.Close()
	if err = syscall.Flock(int(life.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		return errors.New("runtime_busy")
	}
	r, err := readRuntimeRecord(s, key)
	if err != nil || r.Epoch != epoch || r.ManualStop {
		return errors.New("runtime_start_superseded")
	}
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
	var connected atomic.Bool
	if _, err = ready.WriteString("ready\n"); err != nil {
		return err
	}
	ready.Close()
	runCtx, cancel := context.WithCancel(ctx)
	var networkDone chan struct{}
	var closeNetwork context.CancelFunc
	var networkCredential string
	// Consent changes wake the server over local IPC. A changed grant set
	// only reopens the network if its first grant appears or its last goes away.
	refresh := func(r runtimeRecord) {
		wanted := false
		for _, g := range r.Grants {
			if g.KeyDigest != "" {
				wanted = true
				break
			}
		}
		if closeNetwork != nil && (!wanted || networkCredential != r.Connector) {
			closeNetwork()
			<-networkDone
			closeNetwork = nil
		}
		if wanted && closeNetwork == nil {
			networkCredential = r.Connector
			var netCtx context.Context
			netCtx, closeNetwork = context.WithCancel(runCtx)
			networkDone = make(chan struct{})
			go func() { defer close(networkDone); runRuntimePresence(netCtx, s, key, r, &connected) }()
		}
	}
	defer func() {
		cancel()
		if closeNetwork != nil {
			<-networkDone
		}
	}()
	stopAccept := context.AfterFunc(runCtx, func() { listener.Close() })
	defer stopAccept()
	refresh(r)
	for {
		// A dead management process after persisting a stop cannot leave the
		// daemon running indefinitely even if it missed the wakeup.
		listener.SetDeadline(time.Now().Add(30 * time.Second))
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
		if e != nil || current.Epoch != epoch || current.ManualStop {
			if c != nil {
				c.Close()
			}
			return nil
		}
		if c != nil {
			_, uid, e := codexSocketPeer(c)
			if e == nil && uid == os.Geteuid() {
				c.SetWriteDeadline(time.Now().Add(250 * time.Millisecond))
				live.RelayConnected = connected.Load()
				_ = json.NewEncoder(c).Encode(live)
			}
			c.Close()
		}
		refresh(current)
	}
}
