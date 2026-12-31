package cli

import (
	"bufio"
	"context"
	"io"
	"os"
	"strconv"
	"strings"
)

func terminalScript(_ context.Context, pid int) string {
	f, err := os.Open("/proc/" + strconv.Itoa(pid) + "/cmdline")
	if err != nil {
		return ""
	}
	defer f.Close()
	r := bufio.NewReader(io.LimitReader(f, 8192))
	image, err := r.ReadString(0)
	if err != nil || !terminalLauncher(strings.TrimSuffix(image, "\x00")) {
		return ""
	}
	script, err := r.ReadString(0)
	if err != nil {
		return ""
	}
	return strings.TrimSuffix(script, "\x00")
}

func terminalProcessDirectory(_ context.Context, pid int) string {
	path, _ := os.Readlink("/proc/" + strconv.Itoa(pid) + "/cwd")
	return path
}

// Linux comm may be truncated or show only a versioned Claude binary.
func terminalImageName(pid int, comm string) string {
	if path, err := linuxProcessImageName(pid); err == nil && terminalImageAgent(path) != "" {
		return path
	}
	return comm
}
