package cli

import (
	"context"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"syscall"

	"golang.org/x/sys/unix"
)

func runtimeProcessImage(ctx context.Context, pid int, executable string) bool {
	k, err := unix.SysctlKinfoProc("kern.proc.pid", pid)
	if err != nil || k == nil || k.Proc.P_pid != int32(pid) || int(k.Eproc.Ucred.Uid) != os.Geteuid() {
		return false
	}
	info, err := os.Stat(executable)
	if err != nil {
		return false
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return false
	}
	budget := 65536
	b, err := probeCommand(exec.CommandContext(ctx, "/usr/sbin/lsof", "-nP", "-a", "-p", strconv.Itoa(pid), "-d", "txt", "-F", "fDin"), &budget)
	if err != nil {
		return false
	}
	var device, inode uint64
	for _, line := range strings.Split(string(b), "\n") {
		if len(line) < 2 {
			continue
		}
		switch line[0] {
		case 'f':
			device, inode = 0, 0
		case 'D':
			device, _ = strconv.ParseUint(line[1:], 0, 64)
		case 'i':
			inode, _ = strconv.ParseUint(line[1:], 10, 64)
		case 'n':
			if inode != 0 && st.Ino == inode && uint64(st.Dev) == device && sameInstalledPath(line[1:], executable) {
				return true
			}
		}
	}
	return false
}
