package cli

import (
	"context"
	"fmt"
	"os"
	"syscall"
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
