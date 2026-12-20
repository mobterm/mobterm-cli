package cli

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestLinuxHostOS(t *testing.T) {
	dir := t.TempDir()
	primary, fallback := filepath.Join(dir, "os-release"), filepath.Join(dir, "vendor")
	write := func(path, data string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
	}
	check := func(want string) {
		t.Helper()
		if got := linuxHostOS(primary, fallback); got != want {
			t.Fatalf("got %q, want %q", got, want)
		}
	}
	check("linux")
	write(fallback, "ID=debian\n")
	check("debian")
	for _, tc := range []struct{ file, want string }{
		{"# ID=ignore\nVERSION_ID=12\nID_LIKE=debian\nID=ubuntu\n", "ubuntu"},
		{"ID=\"opensuse-tumbleweed\"\r\n", "opensuse-tumbleweed"},
		{"ID='almalinux'", "almalinux"},
		{"NAME=Debian\nID_LIKE=debian", "linux"},
		{"ID=\"\"", "linux"},
		{"ID=\"ubuntu'", "linux"},
		{"ID=$(echo ubuntu)", "linux"},
		{"ID=../untrusted", "linux"},
		{"ID=" + strings.Repeat("a", 33), "linux"},
		{"ID=ubuntu\n" + strings.Repeat("#", 16<<10), "linux"},
	} {
		write(primary, tc.file)
		check(tc.want)
	}
	link := filepath.Join(dir, "link")
	if err := os.Symlink(fallback, link); err != nil {
		t.Fatal(err)
	}
	if linuxHostOS(link, dir) != "debian" || linuxHostOS(dir, fallback) != "linux" {
		t.Fatal("expected only regular files, including symlink targets")
	}
}

func TestHostOSInstallationProbe(t *testing.T) {
	t.Setenv("MOBTERM_CONFIG_DIR", testStore(t).Dir)
	if hostOS() == "" || (platformOS != "linux" && hostOS() != platformOS) {
		t.Fatal("missing platform")
	}
	for _, args := range [][]string{{"status", "--installation-json"}, {"status", "--installation-json", "--read-only"}} {
		var out, diag bytes.Buffer
		var fields map[string]any
		if run(args, nil, &out, &diag) != 0 || json.Unmarshal(out.Bytes(), &fields) != nil || fields["host_os"] != hostOS() {
			t.Fatal("missing installation host_os", args)
		}
	}
}
