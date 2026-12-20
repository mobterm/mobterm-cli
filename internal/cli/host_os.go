package cli

import (
	"io"
	"os"
	"strings"
	"sync"
	"syscall"
)

// Display metadata only. Release selection and image checks use platformOS.
// Sample lazily once per CLI or daemon process, never on a version-only read.
var hostOS = sync.OnceValue(func() string {
	if platformOS == "linux" {
		return linuxHostOS("/etc/os-release", "/usr/lib/os-release")
	}
	return platformOS
})

func linuxHostOS(primary, fallback string) string {
	// /etc/os-release is commonly a symlink. Never execute its contents or
	// return free-form fields such as PRETTY_NAME, variant, or version.
	f, err := os.OpenFile(primary, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if os.IsNotExist(err) {
		f, err = os.OpenFile(fallback, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	}
	if err != nil {
		return "linux"
	}
	defer f.Close()
	if info, err := f.Stat(); err != nil || !info.Mode().IsRegular() {
		return "linux"
	}
	const limit = 16 << 10
	data, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err != nil || len(data) > limit {
		return "linux"
	}
	for line := range strings.SplitSeq(string(data), "\n") {
		id, ok := strings.CutPrefix(strings.TrimSpace(line), "ID=")
		if !ok {
			continue
		}
		if len(id) >= 2 && (id[0] == '"' || id[0] == '\'') && id[len(id)-1] == id[0] {
			id = id[1 : len(id)-1]
		}
		if len(id) > 0 && len(id) <= 32 && strings.Trim(id, "abcdefghijklmnopqrstuvwxyz0123456789._-") == "" {
			return id
		}
		return "linux"
	}
	return "linux"
}
