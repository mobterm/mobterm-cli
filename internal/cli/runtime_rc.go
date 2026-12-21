package cli

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
)

func rcServiceName(token string) string { return "mobterm_" + digest(token)[:32] }

// Generate a definition for independent installation by a system administrator.
// Never feed account values to rc.subr's command_args (evaluated by the shell).
// daemon(8) drops privileges before env(1) receives the account environment.
// Its -R option also retries clean exits, so the unprivileged start script
// retries only failures and leaves the existing admission budget in charge.
func serviceRC(s Store, key string, r runtimeRecord) ([]byte, error) {
	return serviceBytes(s, key, r, rcServiceScript)
}

func rcServiceScript(key string, r runtimeRecord, environment []string, _ bool) ([]byte, error) {
	user, err := systemServiceUser()
	if err != nil {
		return nil, err
	}
	return rcDefinition(user, os.Geteuid(), key, r.ServiceToken, r.Executable, environment)
}

func rcDefinition(user string, uid int, key, token, bin string, env []string) ([]byte, error) {
	if uid <= 0 || user == "" || user == "root" || strings.HasPrefix(user, "-") || !filepath.IsAbs(bin) || !bodyHashPattern.MatchString(key) || !opaqueID.MatchString(token) {
		return nil, errors.New("runtime_service_user_unverified")
	}
	name := rcServiceName(token)
	quote := func(x string) string { return "'" + strings.ReplaceAll(x, "'", "'\\''") + "'" }
	for _, v := range append([]string{user, bin, token}, env...) {
		if strings.IndexFunc(v, func(c rune) bool { return c < 32 || c == 127 }) >= 0 {
			return nil, errors.New("runtime_service_path_invalid")
		}
	}
	var b strings.Builder
	fmt.Fprintf(&b, "#!/bin/sh\n# PROVIDE: %s\n# REQUIRE: LOGIN NETWORKING\n# KEYWORD: shutdown\n\n", name)
	fmt.Fprintf(&b, `if [ "$1" = monitor ]; then
    [ "$(/usr/bin/id -u)" = %d ] || exit 1
    stopping=no
    child=
    trap 'stopping=yes; [ -z "$child" ] || kill -TERM "$child" 2>/dev/null' TERM INT
    while [ "$stopping" = no ]; do
        %s daemon supervised %s %s &
        child=$!
        wait "$child"
        result=$?
        if [ "$stopping" = yes ]; then
            wait "$child" 2>/dev/null
            exit 0
        fi
        child=
        case "$result" in 0|126|127) exit "$result" ;; esac
        /bin/sleep 5
    done
    exit 0
fi

. /etc/rc.subr
name=%s
rcvar=${name}_enable
command=/usr/sbin/daemon
pidfile=/var/run/${name}.pid
start_cmd=mobterm_start

mobterm_start() {
    [ "$(/usr/bin/id -u %s)" = %d ] || return 1
    /usr/sbin/daemon -cf -P "$pidfile" -u %s -- /usr/bin/env -i`, uid, quote(bin), quote(key), quote(token), name, quote(user), uid, quote(user))
	for _, field := range env {
		b.WriteByte(' ')
		b.WriteString(quote(field))
	}
	fmt.Fprintf(&b, ` /bin/sh /usr/local/etc/rc.d/%s monitor || return 1
    /bin/chmod 0644 "$pidfile"
}

load_rc_config "$name"
: ${%s_enable:=NO}
run_rc_command "$1"
`, name, name)
	return []byte(b.String()), nil
}

// service(8) and the selected rc.d script each load the host configuration.
// A slow host can take over a second even with the service already running.
const rcProbeTimeout = 5 * time.Second

func rcServiceEnabled(ctx context.Context, d *runtimeServiceDefinition) (bool, error) {
	c, cancel := context.WithTimeout(ctx, rcProbeTimeout)
	defer cancel()
	// A jail cannot prove it will be started by the host at boot.
	jailed, err := runtimeManagerCommand(c, "/sbin/sysctl", "-n", "security.jail.jailed").Output()
	if err != nil || strings.TrimSpace(string(jailed)) != "0" || !d.System {
		return false, errors.New("runtime_service_unverified")
	}
	cmd := runtimeManagerCommand(c, "/usr/sbin/service", filepath.Base(d.Path), "enabled")
	cmd.Dir = "/"
	cmd.Env = []string{"PATH=/sbin:/bin:/usr/sbin:/usr/bin", "HOME=/", "LC_ALL=C"}
	if err := cmd.Run(); err != nil {
		if cmd.ProcessState != nil && cmd.ProcessState.ExitCode() == 1 {
			return false, nil
		}
		return false, errors.New("runtime_service_unverified")
	}
	return true, nil
}

func inspectRCService(ctx context.Context, s Store, key string, r runtimeRecord, d *runtimeServiceDefinition) (serviceInspection, error) {
	var result serviceInspection
	unverified := errors.New("runtime_service_unverified")
	if d == nil || !d.System {
		return result, unverified
	}
	// daemon(8) keeps the root-owned supervisor PID file locked until
	// termination. The account never sends a signal based on this file.
	path := filepath.Join("/var/run", rcServiceName(d.Token)+".pid")
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if errors.Is(err, os.ErrNotExist) {
		return result, nil
	}
	if err != nil {
		return result, unverified
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm()&0022 != 0 || info.Size() > 32 || info.Sys().(*syscall.Stat_t).Uid != 0 {
		return result, unverified
	}
	if !errors.Is(syscall.Flock(int(f.Fd()), syscall.LOCK_SH|syscall.LOCK_NB), syscall.EWOULDBLOCK) {
		return result, unverified
	}
	var buf [32]byte
	n, err := f.Read(buf[:])
	if err != nil {
		return result, unverified
	}
	supervisor, err := strconv.Atoi(strings.TrimSpace(string(buf[:n])))
	if err != nil || supervisor <= 1 {
		return result, unverified
	}
	live, err := observeRuntime(s, key, r)
	if err != nil || live == nil || !runtimeProcessImage(ctx, live.PID, r.Executable) {
		return result, unverified
	}
	monitor, err := codexProcessParent(live.PID)
	if err != nil || monitor <= 1 {
		return result, unverified
	}
	parent, err := codexProcessParent(monitor)
	if err != nil || parent != supervisor {
		return result, unverified
	}
	return serviceInspection{exists: true, pid: live.PID}, nil
}
