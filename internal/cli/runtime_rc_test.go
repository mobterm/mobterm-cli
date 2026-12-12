package cli

import (
	"bytes"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

func TestRuntimeFreeBSDServiceDefinition(t *testing.T) {
	key, token := digest("fixture"), newRuntimeUUID()
	root := t.TempDir()
	uid := os.Geteuid()
	if uid == 0 {
		uid = 501
	}
	bin := filepath.Join(root, "bin '$(touch SHOULD_NOT_RUN)")
	if err := os.WriteFile(bin, []byte("#!/bin/sh\nprintf '%s\\n' \"$@\"\n"), 0700); err != nil {
		t.Fatal(err)
	}
	plan, err := rcDefinition("test", uid, key, token, bin, []string{"HOME=/home/test", "PATH=/bin:/usr/local/bin:'$(touch SHOULD_NOT_RUN)"})
	if err != nil {
		t.Fatal(err)
	}
	name := rcServiceName(token)
	for _, part := range []string{"# PROVIDE: " + name, "name=" + name, "/usr/sbin/daemon -cf -P \"$pidfile\" -u 'test' -- /usr/bin/env -i", "/usr/local/etc/rc.d/" + name + " monitor", "/usr/bin/id -u 'test')\" = " + strconv.Itoa(uid)} {
		if !bytes.Contains(plan, []byte(part)) {
			t.Fatalf("service lacks %s", part)
		}
	}
	check := exec.CommandContext(t.Context(), "/bin/sh", "-n")
	check.Stdin = bytes.NewReader(plan)
	if out, e := check.CombinedOutput(); e != nil {
		t.Fatalf("invalid rc.d: %v %s", e, out)
	}
	if os.Geteuid() != 0 {
		// Exercise the monitor outside rc.subr. A clean stop must run
		// the exact image once even if the configured path contains shell syntax.
		run := exec.CommandContext(t.Context(), "/bin/sh", "-c", string(plan), "fixture", "monitor")
		run.Dir = root
		out, e := run.CombinedOutput()
		if e != nil || string(out) != strings.Join([]string{"daemon", "supervised", key, token, ""}, "\n") {
			t.Fatalf("monitor: %v %q", e, out)
		}
		if _, e = os.Stat(filepath.Join(root, "SHOULD_NOT_RUN")); !errors.Is(e, os.ErrNotExist) {
			t.Fatal("shell expanded account input")
		}
	}
	if _, err = rcDefinition("root", 0, key, token, bin, nil); err == nil {
		t.Fatal("accepted root launch")
	}
	if _, err = rcDefinition("test", uid, key, token, bin+"\nexit 0", nil); err == nil {
		t.Fatal("accepted newline")
	}
}
