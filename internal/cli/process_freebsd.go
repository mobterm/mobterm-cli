package cli

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"net"
	"path/filepath"
	"unsafe"

	"golang.org/x/sys/unix"
)

// FreeBSD sys/sys/user.h, 64-bit kinfo_proc. The structure size and
// field offsets are part of the kernel ABI on amd64 and arm64.
type freeBSDProcess struct {
	parent              int
	uid                 uint32
	startSec, startUsec uint64
}

func freeBSDProc(pid int) (freeBSDProcess, error) {
	var p freeBSDProcess
	if pid < 1 || pid > 1<<31-1 {
		return p, errors.New("process_birth_unavailable")
	}
	raw, err := unix.SysctlRaw("kern.proc.pid", pid)
	order := binary.NativeEndian
	if err != nil || len(raw) != 1088 || order.Uint32(raw) != 1088 || int(order.Uint32(raw[72:])) != pid {
		return p, errors.New("process_birth_unavailable")
	}
	p.parent = int(order.Uint32(raw[76:]))
	p.uid = order.Uint32(raw[168:])
	p.startSec, p.startUsec = order.Uint64(raw[336:]), order.Uint64(raw[344:])
	if p.startSec == 0 || p.startUsec >= 1e6 {
		return p, errors.New("process_birth_unavailable")
	}
	return p, nil
}

func processIdentity(pid int) (string, error) {
	p, err := freeBSDProc(pid)
	if err != nil {
		return "", err
	}
	boot, err := unix.SysctlTimeval("kern.boottime")
	if err != nil || boot.Sec <= 0 {
		return "", errors.New("process_boot_identity_unavailable")
	}
	return "tmux-proc-v1:" + digest(fmt.Sprintf("freebsd\n%d:%d\n%d\n%d:%d", boot.Sec, boot.Usec, pid, p.startSec, p.startUsec)), nil
}

func codexProcessParent(pid int) (int, error) {
	p, err := freeBSDProc(pid)
	return p.parent, err
}

// LOCAL_PEERCRED includes the PID in the final union of struct xucred
// (sys/sys/ucred.h). x/sys represents that union as an unnamed pointer.
func codexSocketPeer(c *net.UnixConn) (pid, uid int, err error) {
	raw, err := c.SyscallConn()
	if err != nil {
		return 0, 0, err
	}
	var cred [88]byte
	size := uint32(len(cred))
	var errno unix.Errno
	err = raw.Control(func(fd uintptr) {
		_, _, errno = unix.Syscall6(unix.SYS_GETSOCKOPT, fd, unix.SOL_LOCAL, unix.LOCAL_PEERCRED,
			uintptr(unsafe.Pointer(&cred[0])), uintptr(unsafe.Pointer(&size)), 0)
	})
	if err != nil {
		return 0, 0, err
	}
	if errno != 0 {
		return 0, 0, errno
	}
	pid = int(int32(binary.NativeEndian.Uint32(cred[80:])))
	if size != 88 || binary.NativeEndian.Uint32(cred[:]) != 0 || pid <= 0 {
		return 0, 0, errors.New("codex_peer_identity_unavailable")
	}
	return pid, int(binary.NativeEndian.Uint32(cred[4:])), nil
}

func codexDaemonImage(ctx context.Context, pid int) bool {
	_, err := classicProcessImage(ctx, pid, codexExecutable)
	return err == nil
}

func codexProcessRole(ctx context.Context, pid int) (known, terminal bool) {
	image, err := classicProcessImage(ctx, pid, func(string) bool { return true })
	if err != nil {
		return true, false
	}
	if !codexExecutable(image) {
		return !codexHookShell(filepath.Base(image)), false
	}
	args, err := unix.SysctlRaw("kern.proc.args", pid)
	return true, err == nil && codexTerminalArgs(bytes.NewReader(args), true)
}

func runtimeProcessImage(ctx context.Context, pid int, executable string) bool {
	_, err := classicProcessImage(ctx, pid, func(path string) bool { return sameInstalledPath(path, executable) })
	return err == nil
}

func classicProcessImage(ctx context.Context, pid int, matches func(string) bool) (string, error) {
	var image string
	ok := freeBSDFiles(ctx, pid, func(file freeBSDFile) bool {
		if file.kind() != 1 || file.fd() != -5 { // KF_TYPE_VNODE, KF_FD_TYPE_TEXT
			return false
		}
		path := unix.ByteSliceToString(file[368:])
		if !filepath.IsAbs(path) || !matches(path) || !file.sameVnode(path) {
			return false
		}
		image = path
		return true
	})
	if !ok {
		return "", errors.New("agent_host_unverified")
	}
	return image, nil
}
