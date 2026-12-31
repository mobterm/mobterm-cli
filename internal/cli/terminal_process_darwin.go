package cli

import (
	"bufio"
	"context"
	"io"
	"os/exec"
	"strconv"
	"strings"
)

func terminalScript(ctx context.Context, pid int) string {
	cmd := exec.CommandContext(ctx, "/bin/ps", "-ww", "-p", strconv.Itoa(pid), "-o", "args=")
	stream, err := cmd.StdoutPipe()
	if err != nil || cmd.Start() != nil {
		return ""
	}
	defer cmd.Wait()
	defer stream.Close()
	s := bufio.NewScanner(io.LimitReader(stream, 8192))
	s.Split(bufio.ScanWords)
	if !s.Scan() || !terminalLauncher(s.Text()) || !s.Scan() {
		return ""
	}
	return s.Text()
}

func terminalProcessDirectory(ctx context.Context, pid int) string {
	raw, err := commandOutput(ctx, "/usr/sbin/lsof", "-nP", "-a", "-p", strconv.Itoa(pid), "-d", "cwd", "-F0n")
	if err != nil {
		return ""
	}
	for field := range strings.SplitSeq(string(raw), "\x00") {
		if path, ok := strings.CutPrefix(field, "n/"); ok {
			return "/" + path
		}
	}
	return ""
}

func terminalImageName(_ int, comm string) string { return comm }
