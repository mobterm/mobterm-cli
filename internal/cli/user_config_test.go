package cli

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

func TestUserConfigLinkedLifecyclePreservesAttributes(t *testing.T) {
	root := t.TempDir()
	if err := os.Chmod(root, 0775); err != nil {
		t.Fatal(err)
	}
	config := filepath.Join(root, "config.toml")
	link := filepath.Join(root, "linked.toml")
	original := []byte("model = 'original'\n")
	if err := os.WriteFile(config, original, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(config, 0666); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(config, link); err != nil {
		t.Fatal(err)
	}
	if err := unix.Setxattr(config, "user.mobterm.fixture", []byte("tag"), 0); err != nil {
		t.Fatal(err)
	}
	// Linux stores named access ACL entries in this little-endian xattr.
	var accessACL []byte
	if runtime.GOOS == "linux" {
		accessACL = binary.LittleEndian.AppendUint32(nil, 2)
		for _, entry := range []struct {
			tag, perm uint16
			id        uint32
		}{
			{1, 6, ^uint32(0)}, {2, 4, 12345}, {4, 6, ^uint32(0)}, {16, 6, ^uint32(0)}, {32, 6, ^uint32(0)},
		} {
			accessACL = binary.LittleEndian.AppendUint16(accessACL, entry.tag)
			accessACL = binary.LittleEndian.AppendUint16(accessACL, entry.perm)
			accessACL = binary.LittleEndian.AppendUint32(accessACL, entry.id)
		}
		if err := unix.Setxattr(config, "system.posix_acl_access", accessACL, 0); err != nil {
			t.Fatal(err)
		}
	}
	if runtime.GOOS == "darwin" {
		if out, err := exec.Command("/usr/bin/chflags", "nodump", config).CombinedOutput(); err != nil {
			t.Fatalf("set flag: %v %s", err, out)
		}
		if out, err := exec.Command("/bin/chmod", "+a", "everyone deny execute", config).CombinedOutput(); err != nil {
			t.Fatalf("set ACL: %v %s", err, out)
		}
	}
	var before unix.Stat_t
	if err := unix.Stat(config, &before); err != nil {
		t.Fatal(err)
	}
	s := testStore(t)
	for _, action := range []string{"install", "uninstall"} {
		if err := changeClassicHooks(context.Background(), s, "codex", action, link, "/bin/mobterm-cli", false); err != nil {
			t.Fatal(err)
		}
		var st unix.Stat_t
		if err := unix.Stat(config, &st); err != nil || before.Mode != st.Mode || before.Uid != st.Uid || before.Gid != st.Gid {
			t.Fatalf("changed metadata: %v", err)
		}
		buf := make([]byte, 10)
		n, err := unix.Getxattr(config, "user.mobterm.fixture", buf)
		if err != nil || string(buf[:n]) != "tag" {
			t.Fatalf("lost xattr: %v", err)
		}
		if runtime.GOOS == "linux" {
			got := make([]byte, len(accessACL)+1)
			n, err := unix.Getxattr(config, "system.posix_acl_access", got)
			if err != nil || !bytes.Equal(accessACL, got[:n]) {
				t.Fatalf("lost ACL: %v", err)
			}
		}
		if runtime.GOOS == "darwin" {
			out, err := exec.Command("/bin/ls", "-ledO", config).Output()
			if err != nil || !strings.Contains(string(out), "everyone deny execute") || !strings.Contains(string(out), "nodump") {
				t.Fatalf("lost ACL: %v %s", err, out)
			}
		}
	}
	if b, err := os.ReadFile(link); err != nil || !bytes.Equal(b, original) {
		t.Fatalf("did not restore original: %v", err)
	}
	if target, err := os.Readlink(link); err != nil || target != config {
		t.Fatal("link replaced", err)
	}
}

func TestUserConfigRefusesUnpreservableWriteWithoutPendingOperation(t *testing.T) {
	for _, reason := range []string{"hardlink", "read_only", "read_only_dir", "invalid_toml"} {
		t.Run(reason, func(t *testing.T) {
			if strings.HasPrefix(reason, "read_only") && os.Geteuid() == 0 {
				t.Skip("requires an unprivileged process")
			}
			s, config, _ := codexLayoutEnvironment(t)
			root := filepath.Dir(config)
			original := []byte("model='original'\n")
			want := "config_write_limited"
			if reason == "invalid_toml" {
				original = []byte("[")
				want = ""
			}
			if err := os.WriteFile(config, original, 0600); err != nil {
				t.Fatal(err)
			}
			var err error
			switch reason {
			case "hardlink":
				err = os.Link(config, filepath.Join(root, "other.toml"))
			case "read_only":
				err = os.Chmod(config, 0400)
			case "read_only_dir":
				err = os.Chmod(root, 0500)
				defer os.Chmod(root, 0700)
			}
			if err != nil {
				t.Fatal(err)
			}
			if data, _, err := readHookFile(config); err != nil || !bytes.Equal(original, data) {
				t.Fatalf("read failed: %v", err)
			}
			var out, diag bytes.Buffer
			var receipt struct {
				V                    int
				Agent, Action, Error string
				OK                   *bool
			}
			code := run([]string{"hooks", "install", "--agent", "codex", "--json"}, nil, &out, &diag)
			if code != 1 || json.Unmarshal(out.Bytes(), &receipt) != nil || receipt.V != 1 ||
				receipt.Agent != "codex" || receipt.Action != "install" || receipt.OK == nil ||
				*receipt.OK || receipt.Error != want || strings.Contains(out.String(), config) {
				t.Fatal(code, out.String(), diag.String())
			}
			if data, err := os.ReadFile(config); err != nil || !bytes.Equal(original, data) {
				t.Fatalf("modified input: %v", err)
			}
			for _, name := range []string{hookTransactionName("codex"), "hooks-codex.json"} {
				if _, err := os.Stat(filepath.Join(s.Dir, name)); !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("left %s: %v", name, err)
				}
			}
		})
	}
}

func TestUserConfigAliasLockAndJournalIdentity(t *testing.T) {
	root := t.TempDir()
	logical := filepath.Join(root, "config.toml")
	a := filepath.Join(root, "a")
	b := filepath.Join(root, "b")
	for _, path := range []string{a, b} {
		if err := os.WriteFile(path, []byte("before"), 0600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(path, 0664); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink(a, logical); err != nil {
		t.Fatal(err)
	}
	unlock, err := lockUserConfig(context.Background(), a)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 75*time.Millisecond)
	defer cancel()
	if second, e := lockUserConfig(ctx, logical); e == nil {
		second()
		t.Fatal("separate locks for same target")
	}
	unlock()
	_, change, err := readHookFile(logical)
	if err != nil {
		t.Fatal(err)
	}
	s := testStore(t)
	if err = ensureDir(s.Dir, true); err != nil {
		t.Fatal(err)
	}
	record := &HookRecord{Agent: "codex", Path: logical, Managed: "record"}
	tx := hookTransaction{V: 4, Agent: "codex", Path: logical, Identity: change.Identity, Action: "install", BeforeSHA: change.BeforeSHA, BeforeExists: true, After: []byte("after"), AfterSHA: digest("after"), Mode: change.Mode, AfterRecord: record}
	if err := writeHookTransaction(s, tx); err != nil {
		t.Fatal(err)
	}
	tx, err = readHookTransaction(s, "codex")
	if err != nil || tx.V != 4 {
		t.Fatalf("read journal: %v", err)
	}
	if err = os.Remove(logical); err != nil {
		t.Fatal(err)
	}
	if err = os.Symlink(b, logical); err != nil {
		t.Fatal(err)
	}
	if err = finishHookTransaction(s, tx); err == nil {
		t.Fatal("applied journal to changed link")
	}
	for _, p := range []string{a, b} {
		data, err := os.ReadFile(p)
		if err != nil || string(data) != "before" {
			t.Fatalf("changed %s: %v", p, err)
		}
	}
}

func TestUserConfigJournalRecoversSharedFileModes(t *testing.T) {
	for _, tc := range []struct {
		name    string
		version int
		mode    os.FileMode
		after   bool
	}{
		{"legacy_before", 1, 0664, false}, {"bound_before", 4, 0666, false}, {"bound_after", 4, 0666, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, path, before, after, record := classicFixture(t, "codex")
			if err := os.WriteFile(path, before, 0600); err != nil {
				t.Fatal(err)
			}
			if err := os.Chmod(path, tc.mode); err != nil {
				t.Fatal(err)
			}
			_, file, err := readHookFile(path)
			if err != nil {
				t.Fatal(err)
			}
			tx := hookTransaction{V: tc.version, Path: path, Agent: "codex", Action: "install", BeforeExists: true, BeforeSHA: file.BeforeSHA, After: after, AfterSHA: digest(string(after)), Mode: file.Mode, AfterRecord: &record}
			if tc.version == 4 {
				tx.Identity = file.Identity
			}
			if err = writeHookTransaction(s, tx); err != nil {
				t.Fatal(err)
			}
			mode := tc.mode
			if tc.after {
				if err = os.WriteFile(path, after, 0600); err != nil {
					t.Fatal(err)
				}
				mode = 0640
				if err = os.Chmod(path, mode); err != nil {
					t.Fatal(err)
				}
			}
			tx, err = readHookTransaction(s, "codex")
			if err != nil {
				t.Fatal(err)
			}
			if err = finishHookTransaction(s, tx); err != nil {
				t.Fatal(err)
			}
			info, err := os.Stat(path)
			if err != nil || info.Mode().Perm() != mode {
				t.Fatalf("unexpected final mode: %v", err)
			}
			if b, err := os.ReadFile(path); err != nil || !bytes.Equal(b, after) {
				t.Fatalf("unexpected final content: %v", err)
			}
			if _, err = readHookTransaction(s, "codex"); !errors.Is(err, os.ErrNotExist) {
				t.Fatal("pending journal remains", err)
			}
		})
	}
}

func TestUserConfigSharedDirectoryLifecycle(t *testing.T) {
	for _, agent := range []string{"codex", "claude", "opencode", "pi"} {
		t.Run(agent, func(t *testing.T) {
			s, _ := discoveryEnvironment(t)
			var path string
			var err error
			if agent == "codex" || agent == "claude" {
				path, err = configPath(agent)
			} else {
				path, err = nativeConfigPath(agent)
			}
			if err != nil {
				t.Fatal(err)
			}
			dir := filepath.Dir(path)
			if err = os.MkdirAll(dir, 0700); err != nil {
				t.Fatal(err)
			}
			for _, d := range []string{os.Getenv("HOME"), dir} {
				if err = os.Chmod(d, 0775); err != nil {
					t.Fatal(err)
				}
			}
			if agent == "codex" {
				writeLayoutFile(t, path, []byte(trustCodexTOML), 0600)
				writeLayoutFile(t, filepath.Join(dir, "hooks.json"), []byte(userCodexJSON), 0644)
			}
			for _, action := range []string{"install", "install", "uninstall"} {
				var out, diag bytes.Buffer
				var receipt struct {
					OK    bool
					Error string
				}
				if run([]string{"hooks", action, "--agent", agent, "--json"}, nil, &out, &diag) != 0 || json.Unmarshal(out.Bytes(), &receipt) != nil || !receipt.OK || receipt.Error != "" {
					t.Fatal(action, out.String(), diag.String())
				}
				if action == "install" {
					if err := doctorDirectory(s.Dir); err != nil {
						t.Fatal(err)
					}
					if _, err := os.Stat(path); err != nil {
						t.Fatal(err)
					}
					for _, row := range runReconcileTest(t, true, 0).Agents {
						if row.Agent == agent && row.Status != "current" {
							t.Fatal(row)
						}
					}
				}
				for _, d := range []string{os.Getenv("HOME"), dir} {
					if info, err := os.Stat(d); err != nil || info.Mode().Perm() != 0775 {
						t.Fatal("directory permissions changed", d, err)
					}
				}
			}
		})
	}
}
