package cli

import (
	"bytes"
	"context"

	"golang.org/x/sys/unix"
)

func terminalScript(_ context.Context, pid int) string {
	raw, err := unix.SysctlRaw("kern.proc.args", pid)
	if err != nil {
		return ""
	}
	image, rest, ok := bytes.Cut(raw, []byte{0})
	if !ok || !terminalLauncher(string(image)) {
		return ""
	}
	script, _, ok := bytes.Cut(rest, []byte{0})
	if !ok || len(script) > 4096 {
		return ""
	}
	return string(script)
}

func terminalProcessDirectory(ctx context.Context, pid int) string {
	var path string
	freeBSDFiles(ctx, pid, func(f freeBSDFile) bool {
		if f.kind() != 1 || f.fd() != -1 {
			return false
		} // KF_FD_TYPE_CWD
		path = unix.ByteSliceToString(f[368:])
		return true
	})
	return path
}

func terminalImageName(_ int, comm string) string { return comm }
