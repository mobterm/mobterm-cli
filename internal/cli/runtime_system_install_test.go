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
	if _, err = adoptSystemRuntime(t.Context(), s, key, r, bin, denied); err != errAdoptUserService {
		t.Fatalf("default to user service when sudo is unavailable: %v", err)
	}
	if !slices.Equal(calls, []string{"/usr/bin/systemctl --system show --property=Version", "/usr/bin/sudo -n -v"}) {
		t.Fatalf("unexpected probe: %v", calls)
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
	for _, mutate := range []func(*runtimeRecord){
		func(r *runtimeRecord) { r.SystemInstallPending = true },
		func(r *runtimeRecord) { r.PolicySource = "administrator" },
	} {
		prior := r
		mutate(&prior)
		if _, err = adoptSystemRuntime(t.Context(), s, key, prior, bin, denied); err != errSystemInstallPermission {
			t.Fatalf("administrator state must not switch managers: %v", err)
		}
		var hint bytes.Buffer
		systemInstallDiagnostic(&hint, err)
		if !strings.Contains(hint.String(), "sudo -v") || !strings.Contains(hint.String(), "administrator") {
			t.Fatal("missing remediation")
		}
	}
}

func TestRuntimeSystemInstallSelectsUserBeforeSubmission(t *testing.T) {
	s, q, _ := runtimeFixture(t, "https://automatic.invalid")
	key := digest(q.APIURL)
	r, err := readRuntimeRecord(s, key)
	if err != nil {
		t.Fatal(err)
	}
	bin, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	// Manager offline, missing credentials, or any denied command must
	// select user startup without committing or draining the old scope.
	for deny := 1; deny <= 5; deny++ {
		var calls []string
		var path string
		probe := func(_ context.Context, input, cmd string, args ...string) error {
			if input != "" {
				t.Fatal("submitted a unit during preflight")
			}
			if len(calls) == 2 {
				path = args[len(args)-1]
				if !strings.HasPrefix(path, "/etc/systemd/system/com.mobterm.runtime.") {
					t.Fatal("unexpected system unit")
				}
			}
			calls = append(calls, cmd+" "+strings.Join(args, " "))
			if len(calls) == deny {
				return os.ErrPermission
			}
			return nil
		}
		_, err := adoptSystemRuntime(t.Context(), s, key, r, bin, probe)
		want := []string{
			"/usr/bin/systemctl --system show --property=Version",
			"/usr/bin/sudo -n -v",
			"/usr/bin/sudo -n -l -- /bin/sh -c " + publishSystemUnit + " mobterm-install " + path,
			"/usr/bin/sudo -n -l -- /usr/bin/systemctl --system daemon-reload",
			"/usr/bin/sudo -n -l -- /usr/bin/systemctl --system enable --now " + filepath.Base(path),
		}
		if err != errAdoptUserService || !slices.Equal(calls, want[:deny]) {
			t.Fatalf("probe %d: calls %v, error %v", deny, calls, err)
		}
		got, err := readRuntimeRecord(s, key)
		if err != nil || got.Generation != r.Generation || got.PolicySource != "" || got.SystemInstallPending || got.Definition != nil {
			t.Fatal("preflight altered the runtime", err)
		}
	}
	ctx, cancel := context.WithCancel(t.Context())
	canceled := func(context.Context, string, string, ...string) error {
		cancel()
		return context.Canceled
	}
	if _, err = adoptSystemRuntime(ctx, s, key, r, bin, canceled); !errors.Is(err, context.Canceled) {
		t.Fatal("cancellation selected a different manager", err)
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
	var authorizedPath string
	// Simulate a denied root write after sudo credential validation.
	mock := func(_ context.Context, input, path string, args ...string) error {
		if input == "" {
			if path == "/usr/bin/sudo" && len(args) > 4 && args[1] == "-l" && args[3] == "/bin/sh" {
				authorizedPath = args[len(args)-1]
			}
			return nil
		}
		if path != "/usr/bin/sudo" || !strings.Contains(input, "\nUser="+strconv.Itoa(os.Geteuid())+"\n") ||
			!strings.Contains(input, "WantedBy=multi-user.target") || strings.Contains(input, r.Connector) ||
			args[len(args)-1] != authorizedPath || !strings.HasPrefix(authorizedPath, "/etc/systemd/system/com.mobterm.runtime.") {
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
