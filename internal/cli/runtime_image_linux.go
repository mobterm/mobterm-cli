package cli

import (
	"context"
	"fmt"
	"os"
	"syscall"

	"golang.org/x/sys/unix"
)

func runtimeProcessImage(_ context.Context, pid int, executable string) bool {
	dir := fmt.Sprintf("/proc/%d", pid)
	info, err := os.Stat(dir)
	if err != nil {
		return false
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok || int(st.Uid) != os.Geteuid() {
		return false
	}
	parent, err := os.Stat(executable)
	if err != nil {
		return false
	}
	image, err := os.Stat(dir + "/exe")
	return err == nil && os.SameFile(image, parent)
}

// Swap the two names atomically. A hard link would temporarily invalidate
// the single-link installation identity, including after a power failure.
func exchangeSystemImage(candidate, dest string) error {
	return unix.Renameat2(unix.AT_FDCWD, candidate, unix.AT_FDCWD, dest, unix.RENAME_EXCHANGE)
}
