package cli

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestUserConfigDarwinDirectoryACL(t *testing.T) {
	userName, err := exec.Command("/usr/bin/id", "-un").Output()
	if err != nil {
		t.Fatal(err)
	}
	self := "user:" + strings.TrimSpace(string(userName))
	for _, tc := range []struct {
		name      string
		rules     []string
		blocked   bool
		plainFile bool
	}{
		{"current_user", []string{self + " allow add_file,delete_child"}, false, false},
		{"inherited_current_user", []string{self + " allow add_file,delete_child,directory_inherit,file_inherit"}, false, false},
		{"inherited_current_user_plain_file", []string{self + " allow add_file,delete_child,directory_inherit,file_inherit"}, false, true},
		{"external", []string{"everyone allow add_file,delete_child"}, true, false},
		{"effective_only_on_stage", []string{"everyone allow add_file,directory_inherit,only_inherit"}, true, false},
		{"inherit_only", []string{"everyone allow add_file,file_inherit,only_inherit"}, false, false},
		{"earlier_deny", []string{"user:nobody deny delete_child", "user:nobody allow delete_child"}, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, "config.toml")
			original := []byte("model='keep'\n")
			if err := os.WriteFile(path, original, 0644); err != nil {
				t.Fatal(err)
			}
			// An independent file ACL must survive the temporary directory's
			// inherited ACL, even when they name different principals.
			chmod := func(path, acl string) {
				t.Helper()
				if out, err := exec.Command("/bin/chmod", "+a", acl, path).CombinedOutput(); err != nil {
					t.Fatalf("set ACL: %s %v", out, err)
				}
			}
			if !tc.plainFile {
				chmod(path, "everyone deny execute")
			}
			for _, acl := range tc.rules {
				chmod(dir, acl)
			}
			fileSecurity := func() []byte {
				t.Helper()
				f, err := os.Open(path)
				if err != nil {
					t.Fatal(err)
				}
				defer f.Close()
				value, err := configFileSecurity(int(f.Fd()))
				if err != nil {
					t.Fatal(err)
				}
				return value
			}
			before := fileSecurity()
			if _, _, err := readHookFile(path); err != nil {
				t.Fatal(err)
			}
			s := testStore(t)
			err := changeClassicHooks(context.Background(), s, "codex", "install", path, "/bin/mobterm-cli", false, nil)
			if tc.blocked {
				if err == nil {
					t.Fatal("writable external directory ACL accepted")
				}
			} else {
				if err != nil {
					t.Fatal(err)
				}
				if !bytes.Equal(before, fileSecurity()) {
					t.Fatal("install changed the file ACL")
				}
				if err = changeClassicHooks(context.Background(), s, "codex", "uninstall", path, "/bin/mobterm-cli", false, nil); err != nil {
					t.Fatal(err)
				}
			}
			if !bytes.Equal(before, fileSecurity()) {
				t.Fatal("file ACL changed")
			}
			data, err := os.ReadFile(path)
			if err != nil || !bytes.Equal(data, original) {
				t.Fatal("configuration was not preserved", err)
			}
		})
	}
}
