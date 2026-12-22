package cli

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

func fixtureUserManager(backend string, paths []string, linger bool) runtimeUserManager {
	return runtimeUserManager{
		backend:   func() string { return backend },
		unitPaths: func() []string { return paths },
		linger:    func() (bool, error) { return linger, nil },
	}
}

func TestRuntimeInstallServiceUnavailable(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("requires an unprivileged account")
	}
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))
	if fixtureUserManager("unavailable", nil, false).canRegister() {
		t.Fatal("registered a service without a user manager")
	}
	if entries, err := os.ReadDir(home); err != nil || len(entries) != 0 {
		t.Fatal("missing manager must not create service directories", err)
	}
	if platformOS == "freebsd" {
		return
	}
	path, err := (runtimeServiceDefinition{ConfigHome: filepath.Join(home, ".config"), Token: newRuntimeUUID()}).userPath()
	if err != nil {
		t.Fatal(err)
	}
	if platformOS == "linux" {
		path = runtimeEnableLink(path)
	}
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dir, 0555); err != nil {
		t.Fatal(err)
	}
	if fixtureUserManager("systemd", nil, false).canRegister() {
		t.Fatal("read-only service directory accepted")
	}

	// Older installers could persist the automatic policy even though the
	// definition was never installed. A fresh SSH start can still run locally.
	s, q, status := runtimeFixture(t, "https://fallback.invalid")
	key := digest(q.APIURL)
	r, err := readRuntimeRecord(s, key)
	if err != nil {
		t.Fatal(err)
	}
	r.PolicySource, r.SupervisionRevision = "install", newRuntimeUUID()
	r.ManualStop = true
	if err := saveRuntimeRecord(s, key, r); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if _, err := manageRuntime(ctx, s, "stop", q, true); err != nil {
			t.Error(err)
		}
	})
	if got, err := manageRuntime(t.Context(), s, "ensure", q, true); err != nil || got.State != "stopped" || !got.ManualStop {
		t.Fatal("automatic ensure lost the manual stop", got, err)
	}
	q.OperationID, q.Generation = newRuntimeUUID(), &status.Generation
	started, err := manageRuntime(t.Context(), s, "start", q, false)
	if err != nil || started.State != "running" || started.SupervisionMode != "detached" || started.ManualStop || started.PolicySource != "install" {
		t.Fatal("manual start after unavailable install service", started, err)
	}
	observed, err := manageRuntime(t.Context(), s, "status", q, false)
	if err != nil || observed.Epoch != started.Epoch || observed.Health != "ready" || observed.ServiceLevel != "manual" {
		t.Fatal("failed to verify local process", observed, err)
	}
	if info, err := os.Stat(dir); err != nil || info.Mode().Perm() != 0555 {
		t.Fatal("changed user directory permissions", err)
	}
}

func TestRuntimeInstallSharedServiceDirectories(t *testing.T) {
	if platformOS == "freebsd" {
		t.Skip("no user service manager")
	}
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))
	s, _, key, r := supervisedFixture(t)
	path, err := (runtimeServiceDefinition{ConfigHome: filepath.Join(home, ".config"), Token: r.ServiceToken}).userPath()
	if err != nil {
		t.Fatal(err)
	}
	backend := "launchd"
	dirs := []string{filepath.Dir(filepath.Dir(path)), filepath.Dir(path)}
	if platformOS == "linux" {
		backend = "systemd"
		dirs = append(dirs, filepath.Dir(runtimeEnableLink(path)))
	}
	if err = os.MkdirAll(dirs[len(dirs)-1], 0700); err != nil {
		t.Fatal(err)
	}
	for _, parent := range dirs {
		if err = os.Chmod(parent, 0775); err != nil {
			t.Fatal(err)
		}
	}
	manager := fixtureUserManager(backend, nil, false)
	if !manager.canRegister() {
		t.Fatal("writable service directories rejected")
	}
	// Never claim a service file or enablement link already in use.
	slots := []string{path}
	if platformOS == "linux" {
		slots = append(slots, runtimeEnableLink(path))
	}
	for _, slot := range slots {
		if err = os.WriteFile(slot, []byte("unrelated"), 0600); err != nil {
			t.Fatal(err)
		}
		if err = manager.installRuntimeDefinition(t.Context(), s, key, &r); err == nil || r.Definition != nil {
			t.Fatal("accepted occupied service path")
		}
		if got, err := os.ReadFile(slot); err != nil || string(got) != "unrelated" {
			t.Fatal("changed preexisting entry", err)
		}
		if err = os.Remove(slot); err != nil {
			t.Fatal(err)
		}
	}
	if err = manager.installRuntimeDefinition(t.Context(), s, key, &r); err != nil {
		t.Fatal(err)
	}
	if platformOS == "linux" {
		if enabled, err := serviceEnabled(t.Context(), r.Definition); err != nil || !enabled {
			t.Fatal("cannot verify enabled service", err)
		}
	}
	if _, err = admitSupervisedRuntime(t.Context(), s, key, r.ServiceToken); err != nil {
		t.Fatal("service was not admitted", err)
	}
	// Stop, maintenance and uninstall use the same ownership check.
	files, err := verifiedRuntimeServiceFiles(s, key, r, r.ServiceToken)
	if err != nil || files.definition != path || files.definitionStamp == "" {
		t.Fatal("cannot verify service for cleanup", err)
	}
	for _, parent := range dirs {
		if info, err := os.Stat(parent); err != nil || info.Mode().Perm() != 0775 {
			t.Fatal("changed service directory permissions", err)
		}
	}
	if err = os.Chmod(path, 0644); err != nil {
		t.Fatal(err)
	}
	if _, err = verifyRuntimeDefinition(r.Definition); err == nil {
		t.Fatal("accepted non-private service definition")
	}
	if err = os.Chmod(path, 0600); err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(path, []byte("edited"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err = verifiedRuntimeServiceFiles(s, key, r, r.ServiceToken); err == nil {
		t.Fatal("edited definition accepted for removal")
	}
}

func TestRuntimeEnableLinkInSharedDirectory(t *testing.T) {
	path := filepath.Join(t.TempDir(), "fixture.service")
	link := runtimeEnableLink(path)
	if err := os.Mkdir(filepath.Dir(link), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(filepath.Dir(link), 0775); err != nil {
		t.Fatal(err)
	}
	for _, target := range []string{"../fixture.service", path, "../other.service", "/../fixture.service"} {
		if err := os.Symlink(target, link); err != nil {
			t.Fatal(err)
		}
		enabled, err := verifyEnableLink(&runtimeServiceDefinition{Path: path})
		want := target == "../fixture.service" || target == path
		if enabled != want || (err == nil) != want {
			t.Fatalf("target %q enabled=%t err=%v", target, enabled, err)
		}
		if err := os.Remove(link); err != nil {
			t.Fatal(err)
		}
	}
}

func TestRuntimeInstallDistinguishesLegacyDisable(t *testing.T) {
	r := runtimeRecord{V: 1, Generation: 4, Installation: newRuntimeUUID(), ID: newRuntimeUUID(), LastOperation: newRuntimeUUID(), APIURL: "https://fixture.invalid"}
	g := r.Generation - 1
	q := runtimeRequest{V: 1, APIURL: r.APIURL, InstallationID: r.Installation, RuntimeID: r.ID, OperationID: r.LastOperation, Generation: &g}
	raw, _ := json.Marshal(q)
	r.LastDigest = digest("disable-supervision\n" + string(raw))
	if !legacyDisabledSupervision(r) {
		t.Fatal("lost explicit opt-out")
	}
	r.LastDigest = digest("enable-supervision\n" + string(raw))
	if legacyDisabledSupervision(r) {
		t.Fatal("adopted missing revision as opt-out")
	}
}

func TestRuntimeAdministratorSelectionRemainsUnprivileged(t *testing.T) {
	s, q, _ := runtimeFixture(t, "https://admin.invalid")
	key := digest(q.APIURL)
	r, err := readRuntimeRecord(s, key)
	if err != nil {
		t.Fatal(err)
	}
	bin, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := prepareSystemRuntime(t.Context(), s, key, r, bin, newRuntimeUUID()); err == nil {
		t.Fatal("changed policy without explicit stop")
	}
	r.ManualStop = true
	if err := saveRuntimeRecord(s, key, r); err != nil {
		t.Fatal(err)
	}
	status, err := prepareSystemRuntime(t.Context(), s, key, r, bin, newRuntimeUUID())
	if err != nil {
		t.Fatal(err)
	}
	plan := status.SystemService
	if plan == nil || plan.UID != os.Geteuid() || status.ServiceLevel != "manual" || status.ServiceReason != "administrator_registration_required" || strings.Contains(plan.Definition, r.Connector) || plan.Hash != digest(plan.Definition) {
		t.Fatal("invalid administrator plan")
	}
	if _, err = os.Lstat(plan.Path); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("unexpected system file", err)
	}
	current, err := readRuntimeRecord(s, key)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = admitSupervisedRuntime(t.Context(), s, key, current.ServiceToken); !errors.Is(err, errServiceInactive) {
		t.Fatal("missing administrator-approved file admitted")
	}
	repeat, err := prepareSystemRuntime(t.Context(), s, key, current, bin, newRuntimeUUID())
	if err != nil || repeat.Generation != status.Generation || repeat.SystemService.Hash != plan.Hash {
		t.Fatal("replaced pending service", err)
	}
	unit, err := serviceUnit(s, key, current)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(unit), "\nUser="+strconv.Itoa(os.Geteuid())+"\n") || !strings.Contains(string(unit), "WantedBy=multi-user.target\n") {
		t.Fatal("system service account or target missing")
	}
	if platformOS == "darwin" && (!strings.HasPrefix(plan.Path, "/Library/LaunchDaemons/") || !strings.Contains(plan.Definition, "<key>UserName</key>")) {
		t.Fatal("unbound system domain")
	}
	current.Executable = filepath.Join(s.Dir, "bin with space", "%user$test")
	unit, err = serviceUnit(s, key, current)
	if err != nil || !strings.Contains(string(unit), `bin with space/%%user$$test" daemon supervised`) {
		t.Fatal("unit expansion", err)
	}
	current.Executable += "\nRestart=always"
	if _, err = serviceUnit(s, key, current); err == nil {
		t.Fatal("invalid multiline unit")
	}
}

func TestInstallRetryRespectsExplicitPolicyAndPromotesDetached(t *testing.T) {
	s, q, _ := runtimeFixture(t, "https://retry.invalid")
	key := digest(q.APIURL)
	r, err := readRuntimeRecord(s, key)
	if err != nil {
		t.Fatal(err)
	}
	r.PolicySource = "install"
	check := func(live bool, backend, reason string, wanted bool) {
		t.Helper()
		retry, err := shouldAdoptInstalledService(t.Context(), s, key, r, runtimeStatus{SupervisionBackend: backend, ServiceReason: reason}, live)
		if err != nil || retry != wanted {
			t.Fatalf("source=%s manual_stop=%t backend=%s reason=%s live=%t retry=%t err=%v", r.PolicySource, r.ManualStop, backend, reason, live, retry, err)
		}
	}
	check(true, "unavailable", "manager_unavailable", false)
	check(true, "launchd", "manager_unavailable", true)
	check(false, "unavailable", "manager_unavailable", true)
	r.ServiceToken = newRuntimeUUID()
	r.SupervisionRevision = newRuntimeUUID()
	check(false, "launchd", "service_disabled", false)
	r.ServiceToken = ""
	r.ManualStop = true
	check(false, "launchd", "", false)
	r.ManualStop = false
	r.Recovery.CooldownUntil = 10
	check(false, "launchd", "", false)
	r.Recovery.CooldownUntil = 0
	r.PolicySource = "disabled"
	check(false, "launchd", "", false)
	r.PolicySource = ""
	check(false, "launchd", "service_disabled", false)
	r.ManualStop = true
	check(false, "launchd", "", false)
}

func TestRuntimeInstallServiceDirectoryAlias(t *testing.T) {
	if platformOS == "freebsd" {
		t.Skip("no user service manager")
	}
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))
	s, _, key, r := supervisedFixture(t)
	logical, err := (runtimeServiceDefinition{ConfigHome: filepath.Join(home, ".config"), Token: r.ServiceToken}).userPath()
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Dir(logical)
	if err = os.MkdirAll(filepath.Dir(dir), 0700); err != nil {
		t.Fatal(err)
	}
	actual := t.TempDir()
	if err = os.Symlink(actual, dir); err != nil {
		t.Fatal(err)
	}
	if platformOS == "linux" {
		if err = os.Symlink(t.TempDir(), filepath.Dir(runtimeEnableLink(logical))); err != nil {
			t.Fatal(err)
		}
	}
	manager := fixtureUserManager("available", nil, false)
	if !manager.canRegister() {
		t.Fatal("rejected writable directory alias")
	}
	if err = manager.installRuntimeDefinition(t.Context(), s, key, &r); err != nil {
		t.Fatal(err)
	}
	physical, err := filepath.EvalSymlinks(logical)
	if err != nil || r.Definition.Path != physical {
		t.Fatal("service slot was not pinned", err)
	}
	if _, err = verifiedRuntimeServiceFiles(s, key, r, r.ServiceToken); err != nil {
		t.Fatal(err)
	}
	if platformOS == "linux" {
		if enabled, err := verifyEnableLink(r.Definition); err != nil || !enabled {
			t.Fatal("aliased enablement", err)
		}
	}
	if err = os.Remove(dir); err != nil {
		t.Fatal(err)
	}
	if err = os.Symlink(t.TempDir(), dir); err != nil {
		t.Fatal(err)
	}
	if _, err = verifiedRuntimeServiceFiles(s, key, r, r.ServiceToken); err == nil {
		t.Fatal("retargeted directory authorized old cleanup")
	}
	if _, err = os.Stat(physical); err != nil {
		t.Fatal("damaged original service", err)
	}
}
