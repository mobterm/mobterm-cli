package cli

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
)

func TestRuntimeSystemInstallPreflight(t *testing.T) {
	s, q, _ := runtimeFixture(t, "https://system-install.invalid")
	key := digest(q.APIURL)
	r, err := readRuntimeRecord(s, key)
	if err != nil {
		t.Fatal(err)
	}
	bin, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	var calls []string
	denied := func(_ context.Context, input, path string, args ...string) error {
		if input != "" {
			t.Fatal("unexpected privileged write")
		}
		calls = append(calls, path+" "+strings.Join(args, " "))
		if path == "/usr/bin/sudo" {
			return os.ErrPermission
		}
		return nil
	}
	if _, err = adoptSystemRuntime(t.Context(), s, key, r, bin, denied); !errors.Is(err, errSystemInstallPermission) {
		t.Fatalf("permission diagnostic: %v", err)
	}
	if !slices.Equal(calls, []string{"/usr/bin/systemctl --system show --property=Version", "/usr/bin/sudo -n -v"}) {
		t.Fatalf("unexpected probe: %v", calls)
	}
	var hint bytes.Buffer
	systemInstallDiagnostic(&hint, err)
	if !strings.Contains(hint.String(), "sudo -v") || !strings.Contains(hint.String(), "administrator") {
		t.Fatal("missing remediation")
	}
	current, err := readRuntimeRecord(s, key)
	if err != nil || current.Generation != r.Generation || current.ManualStop || current.Definition != nil || current.ServiceToken != "" || current.SystemInstallPending {
		t.Fatal("changed lifecycle before authorization", err)
	}
	for _, mutate := range []func(*runtimeRecord){
		func(r *runtimeRecord) { r.ManualStop = true },
		func(r *runtimeRecord) { r.PolicySource = "disabled" },
		func(r *runtimeRecord) { r.PolicySource = "explicit" },
		func(r *runtimeRecord) { r.Recovery.CooldownUntil = 123 },
		func(r *runtimeRecord) { r.Retirement = &runtimeRetirement{} },
	} {
		prior := r
		mutate(&prior)
		if _, err = adoptSystemRuntime(t.Context(), s, key, prior, bin, denied); err != nil || len(calls) != 2 {
			t.Fatal("ignored saved stop or policy", err)
		}
	}
}

func TestRuntimeSystemInstallEnable(t *testing.T) {
	token := newRuntimeUUID()
	path := linuxSystemUnitPath(token)
	def := runtimeServiceDefinition{System: true, Token: token, Path: path}
	var calls []string
	record := func(_ context.Context, input, path string, args ...string) error {
		if input != "" {
			t.Fatal("unexpected input")
		}
		calls = append(calls, path+" "+strings.Join(args, " "))
		return nil
	}
	if err := enableSystemUnit(t.Context(), record, def); err != nil {
		t.Fatal(err)
	}
	prefix := "/usr/bin/sudo -n -- /usr/bin/systemctl --system "
	if !slices.Equal(calls, []string{prefix + "daemon-reload", prefix + "enable --now " + filepath.Base(path)}) {
		t.Fatal(calls)
	}
	def.Path = "/etc/systemd/system/other.service"
	if enableSystemUnit(t.Context(), record, def) == nil || len(calls) != 2 {
		t.Fatal("accepted unrelated unit")
	}
	def.Path = path
	def.System = false
	if enableSystemUnit(t.Context(), record, def) == nil || len(calls) != 2 {
		t.Fatal("accepted user unit")
	}
}

func TestRuntimeSystemInstallPending(t *testing.T) {
	if platformOS != "linux" {
		t.Skip("Linux unit generation")
	}
	s, q, _ := runtimeFixture(t, "https://pending.invalid")
	key := digest(q.APIURL)
	r, err := readRuntimeRecord(s, key)
	if err != nil {
		t.Fatal(err)
	}
	bin, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	var units []string
	// Simulate a denied root write after sudo credential validation.
	mock := func(_ context.Context, input, path string, args ...string) error {
		if input == "" {
			return nil
		}
		if path != "/usr/bin/sudo" || !strings.Contains(input, "\nUser="+strconv.Itoa(os.Geteuid())+"\n") ||
			!strings.Contains(input, "WantedBy=multi-user.target") || strings.Contains(input, r.Connector) ||
			!strings.HasPrefix(args[len(args)-1], "/etc/systemd/system/com.mobterm.runtime.") {
			t.Fatal("unexpected publication")
		}
		units = append(units, input)
		return os.ErrPermission
	}
	for i := 0; i < 2; i++ {
		if _, err := adoptSystemRuntime(t.Context(), s, key, r, bin, mock); !errors.Is(err, errSystemInstallPermission) {
			t.Fatal(err)
		}
		r, err = readRuntimeRecord(s, key)
		if err != nil || !r.SystemInstallPending || r.ManualStop || r.Definition == nil || !r.Definition.System {
			t.Fatal("unrecoverable system plan", err)
		}
	}
	if len(units) != 2 || units[0] != units[1] {
		t.Fatal("retry changed definition")
	}
	r.PolicySource = ""
	if _, err = adoptSystemRuntime(t.Context(), s, key, r, bin, mock); err == nil || len(units) != 2 {
		t.Fatal("published unit without user binding")
	}
	r.fenceService()
	if r.SystemInstallPending {
		t.Fatal("fenced install still pending")
	}
}

func TestRuntimeSystemInstallRejectsFrames(t *testing.T) {
	for _, op := range []string{"adopt-install", "adopt-system"} {
		if _, err := runtimeCommand(t.Context(), Store{}, []string{op, "--stdin-frame", "--json"}, strings.NewReader("")); err == nil || err.Error() != "invalid_runtime_operation" {
			t.Fatalf("exposed %s via frame", op)
		}
	}
}
