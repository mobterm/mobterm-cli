package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

// Check every actual release image with the updater, even on a host which
// cannot run it. The guest tests exercise native execution separately.
func TestUpgradeDistributionImages(t *testing.T) {
	dir := os.Getenv("MOBTERM_TEST_DIST")
	if dir == "" {
		t.Skip("requires the full built distribution")
	}
	for _, target := range distributionTargets() {
		t.Run(target.OS+"/"+target.Arch, func(t *testing.T) {
			path := filepath.Join(dir, target.archive(os.Getenv("MOBTERM_TEST_VERSION")))
			raw, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			image, err := extractInstallPackage(raw, os.Getenv("MOBTERM_TEST_VERSION"), target)
			if err != nil {
				t.Fatal(err)
			}
			if err = verifyExecutable(image, target.OS, target.Arch); err != nil {
				t.Fatal(err)
			}
			if target.Arch == "armv7" {
				other := bytes.ReplaceAll(image, []byte("build\tGOARM=7\n"), []byte("build\tGOARM=6\n"))
				if verifyExecutable(other, target.OS, target.Arch) == nil {
					t.Error("accepted ARMv6 build settings")
				}
			}
			if target.OS == "freebsd" && verifyExecutable(image, "linux", target.Arch) == nil {
				t.Error("accepted FreeBSD image on Linux")
			}
		})
	}
}

// Serve the downloaded distribution through the same offline GitHub routes as
// the failure fixtures, then execute the image installed by the Go upgrader.
func TestUpgradeDistributionPackage(t *testing.T) {
	dir := os.Getenv("MOBTERM_TEST_DIST")
	if dir == "" {
		t.Skip("requires the package workflow's built distribution")
	}
	version, commit := os.Getenv("MOBTERM_TEST_VERSION"), os.Getenv("MOBTERM_TEST_COMMIT")
	manifest := strings.ReplaceAll(releaseFixture(t, "release-stable.json"), "v1.2.3", version)
	const base = repositoryAPI + "example-org/renamed-cli"
	var release map[string]any
	if err := interactionJSON([]byte(manifest), &release); err != nil {
		t.Fatal(err)
	}
	selected, err := parseReleaseAssets(release, base+"/releases/", version)
	if err != nil {
		t.Fatal(err)
	}
	repo := []byte(releaseFixture(t, "release-repository.json"))
	routes := releaseRoutes{
		repositoryAPI + releaseRepo: {body: repo},
		base:                        {body: repo},
		base + "/releases/latest":   {body: []byte(manifest)},
	}
	name := fmt.Sprintf("mobterm-cli_%s_%s_%s.tar.gz", version, platformOS, platformArch)
	for _, file := range []string{name, "checksums.txt"} {
		data, err := os.ReadFile(filepath.Join(dir, file))
		if err != nil {
			t.Fatal(err)
		}
		routes[selected.assets[file].url] = releaseRoute{body: data}
	}
	previous := http.DefaultTransport
	t.Cleanup(func() { http.DefaultTransport = previous })
	http.DefaultTransport = routes.transport(t)

	system := os.Getenv("MOBTERM_TEST_SYSTEMD_INSTALL") == "1"
	if system {
		if platformOS != "linux" || os.Geteuid() == 0 {
			t.Fatal("system service upgrade requires an unprivileged Linux account")
		}
		testLiveSystemUpgrade(t, version, routes[selected.assets[name].url].body)
	} else if platformOS == "linux" {
		if _, err := os.Stat("/run/systemd/system"); !os.IsNotExist(err) {
			t.Fatal("systemd upgrade requires MOBTERM_TEST_SYSTEMD_INSTALL=1 on a disposable host")
		}
	}
	s, dest := testUninstallInstall(t)
	t.Setenv("MOBTERM_CONFIG_DIR", s.Dir)
	wantPolicy := "administrator"
	if system {
		// This fixture has no prior registration. A persistent user unit
		// with linger can provide boot startup without administrator access.
		if newRuntimeUserManager(t.Context()).preferBootService(t.Context(), runtimeRecord{}) {
			wantPolicy = "install"
		}
		t.Cleanup(func() { cleanupUpgradeUnit(t, s, dest, upgradeOrigin) })
	}
	if err := upgrade(t.Context(), "", dest); err != nil {
		t.Fatal(err)
	}
	if system {
		checkBootService(t, s, dest, version, wantPolicy)
	} else if os.Geteuid() != 0 {
		t.Cleanup(func() {
			ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
			defer cancel()
			if _, code := installedCLI(ctx, dest, "daemon", "stop", "--origin", upgradeOrigin, "--json"); code != 0 {
				t.Errorf("stopping upgraded test installation: exit %d", code)
			}
		})
		raw, code := installedCLI(t.Context(), dest, "daemon", "status", "--origin", upgradeOrigin, "--json")
		var status runtimeStatus
		if code != 0 || json.Unmarshal(raw, &status) != nil || status.State != "running" || status.PolicySource != "install" || status.RunningVersion != version {
			t.Fatalf("upgraded runtime: exit %d, state %q, policy %q, version %q", code, status.State, status.PolicySource, status.RunningVersion)
		}
	}
	got, err := exec.CommandContext(t.Context(), dest, "version").CombinedOutput()
	want := fmt.Sprintf("mobterm-cli %s %s %s/%s", version, commit, platformOS, platformArch)
	if err != nil || strings.TrimSpace(string(got)) != want {
		t.Fatalf("upgraded image version: %s, error %v; want %s", got, err, want)
	}
}

const upgradeOrigin = "https://api.mobterm.app"

// A lingering user manager can legitimately win a fresh install. Isolate
// only the baseline adoption from both user bus discovery routes. The
// system manager, sudo and all subsequent upgrade checks remain real.
func startUpgradeSystemBaseline(t *testing.T, dest, origin string) error {
	t.Helper()
	dir := t.TempDir()
	cmd := exec.CommandContext(t.Context(), dest, "daemon", "adopt-install", "--origin", origin, "--json")
	cmd.Env = append(cmd.Environ(), deferIntegrationEnv+"=1", "XDG_RUNTIME_DIR="+dir, "DBUS_SESSION_BUS_ADDRESS=unix:path="+filepath.Join(dir, "bus"))
	return cmd.Run()
}

func TestUpgradeSystemBaselineIsolatesUserBus(t *testing.T) {
	dir := t.TempDir()
	bus := "unix:path=" + filepath.Join(dir, "bus")
	t.Setenv("XDG_RUNTIME_DIR", dir)
	t.Setenv("DBUS_SESSION_BUS_ADDRESS", bus)
	t.Setenv("MOBTERM_CONFIG_DIR", dir)
	probe := filepath.Join(dir, "mobterm-cli")
	const script = `#!/bin/sh
set -eu
[ "$1" = daemon ] && [ "$2" = adopt-install ] && [ "$#" = 5 ] || exit 1
[ "$XDG_RUNTIME_DIR" != "$MOBTERM_CONFIG_DIR" ]
[ -d "$XDG_RUNTIME_DIR" ]
[ "$DBUS_SESSION_BUS_ADDRESS" = "unix:path=$XDG_RUNTIME_DIR/bus" ]
[ ! -e "$XDG_RUNTIME_DIR/bus" ]
`
	if err := os.WriteFile(probe, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	if err := startUpgradeSystemBaseline(t, probe, upgradeOrigin); err != nil {
		t.Fatal("baseline inherited the runner's session", err)
	}
	if os.Getenv("XDG_RUNTIME_DIR") != dir || os.Getenv("DBUS_SESSION_BUS_ADDRESS") != bus {
		t.Fatal("baseline changed the session used for subsequent upgrade checks")
	}
}

func testLiveSystemUpgrade(t *testing.T, version string, archive []byte) {
	t.Helper()
	baselineVersion := os.Getenv("MOBTERM_TEST_SYSTEMD_BASELINE_VERSION")
	if baselineVersion == "" || baselineVersion == version {
		t.Fatal("expected a distinct system service baseline version")
	}
	old, err := os.ReadFile(os.Getenv("MOBTERM_TEST_SYSTEMD_BASELINE"))
	if err != nil {
		t.Fatal(err)
	}
	for _, mode := range []string{"go", "installer"} {
		t.Run("live-systemd/"+mode, func(t *testing.T) {
			s, dest := testUninstallInstall(t)
			t.Setenv("MOBTERM_CONFIG_DIR", s.Dir)
			previous, err := verifiedUpgradeImage(dest)
			if err != nil {
				t.Fatal(err)
			}
			if err = atomicWrite(dest, old, 0755); err != nil {
				t.Fatal(err)
			}
			if err = recordUpgradeImage(dest, previous, nativeDigest(old), imageFileID(dest)); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { cleanupUpgradeUnit(t, s, dest, upgradeOrigin) })
			if err := startUpgradeSystemBaseline(t, dest, upgradeOrigin); err != nil {
				t.Fatal("starting baseline system service", err)
			}
			// Preserve an explicit revocation through a live restart without
			// enrolling a real Pair or contacting an external relay.
			const revokedPair = "revoked_pair_fixture_0000001"
			unlock, err := s.lock(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			record, err := readRuntimeRecord(s, digest(upgradeOrigin))
			if err == nil {
				record.Grants[revokedPair] = runtimeGrant{Generation: 2}
				err = saveRuntimeRecord(s, digest(upgradeOrigin), record)
			}
			unlock()
			if err != nil {
				t.Fatal(err)
			}
			before := checkBootService(t, s, dest, baselineVersion, "administrator")
			if mode == "go" {
				if err := upgrade(t.Context(), "", dest); err != nil {
					t.Fatal(err)
				}
			} else {
				candidate, err := extractInstallPackage(archive, version, distributionTarget{platformOS, platformArch})
				if err != nil {
					t.Fatal(err)
				}
				upgradeViaInstaller(t, s, dest, version, baselineVersion, candidate, before)
			}
			after := checkBootService(t, s, dest, version, "administrator")
			if after.Installation != before.Installation || after.ID != before.ID || after.Epoch == before.Epoch ||
				after.Connector != before.Connector || after.Grants[revokedPair].Generation != 2 ||
				after.Grants[revokedPair].Confirmed || *after.Definition != *before.Definition {
				t.Fatal("upgrade must restart the original service without replacing its definition or identity")
			}
		})
	}
}

func checkBootService(t *testing.T, s Store, dest, version, wantPolicy string) runtimeRecord {
	t.Helper()
	if _, err := verifiedUpgradeImage(dest); err != nil {
		t.Fatal(err)
	}
	raw, code := installedCLI(t.Context(), dest, "daemon", "status", "--origin", upgradeOrigin, "--json")
	var status runtimeStatus
	if code != 0 || json.Unmarshal(raw, &status) != nil || status.State != "running" ||
		status.InstalledVersion != version || status.RunningVersion != version || status.PolicySource != wantPolicy ||
		status.ServiceLevel != "boot" || status.SupervisionBackend != "systemd" {
		t.Fatalf("expected %s systemd boot service with policy %q, got exit %d, state %q, policy %q, backend %q, level %q, installed %q, running %q",
			version, wantPolicy, code, status.State, status.PolicySource, status.SupervisionBackend, status.ServiceLevel, status.InstalledVersion, status.RunningVersion)
	}
	r, err := readRuntimeRecord(s, digest(upgradeOrigin))
	if err != nil || r.Definition == nil || r.Definition.System != (wantPolicy == "administrator") ||
		r.PolicySource != wantPolicy || r.Executable != dest || r.ID != status.ID || r.Definition.Token != r.ServiceToken {
		t.Fatal("missing matching boot service record", err)
	}
	if _, err = verifyRuntimeDefinition(r.Definition); err != nil {
		t.Fatal(err)
	}
	return r
}

// Reproduce the installer's exclusive metadata lock, live FIFO and verified
// candidate descriptor while the prior manager still owns the destination.
func upgradeViaInstaller(t *testing.T, s Store, dest, version, baselineVersion string, candidate []byte, before runtimeRecord) {
	t.Helper()
	previous, err := verifiedUpgradeImage(dest)
	if err != nil {
		t.Fatal(err)
	}
	meta, err := openInstallDirectory(installMetadataDir(dest))
	if err != nil {
		t.Fatal(err)
	}
	defer meta.Close()
	if err = syscall.Flock(int(meta.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		t.Fatal(err)
	}
	staged := filepath.Join(filepath.Dir(dest), ".mobterm-cli-install.fixture2")
	if err = atomicWrite(staged, candidate, 0755); err != nil {
		t.Fatal(err)
	}
	if err = syscall.Mkfifo(staged+".runtime-guard", 0600); err != nil {
		t.Fatal(err)
	}
	guard, err := os.OpenFile(staged+".runtime-guard", os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer guard.Close()
	hash := nativeDigest(candidate)
	raw, code := installedCLI(t.Context(), dest, "daemon", "install-update", staged, version, hash)
	// An explicit user-service upgrade cannot modify an administrator-managed service.
	const denied = `{"error":"runtime_service_administrator_required","ok":false,"v":1}` + "\n"
	if code != 1 || string(raw) != denied {
		t.Fatalf("expected user-scoped request to reject system service replacement, got exit %d", code)
	}
	image, err := os.Open(staged)
	if err != nil {
		t.Fatal(err)
	}
	defer image.Close()
	args := []string{"/proc/self/fd/3", "daemon", "install-system-update", dest, version, hash}
	// Suppress only this process tree's sudo permissions. The installation
	// and its live system service must survive denied authorization unchanged.
	restricted := exec.CommandContext(t.Context(), "/usr/bin/setpriv", append([]string{"--no-new-privs", "--"}, args...)...)
	restricted.ExtraFiles = []*os.File{image}
	raw, err = restricted.Output()
	if err == nil || restricted.ProcessState == nil || restricted.ProcessState.ExitCode() != 1 || string(raw) != denied {
		t.Fatalf("staged upgrade without sudo: expected explicit denial, got %v", err)
	}
	if unchanged := checkBootService(t, s, dest, baselineVersion, "administrator"); unchanged.Epoch != before.Epoch || unchanged.Generation != before.Generation {
		t.Fatal("denied upgrade disrupted the active system service")
	}
	cmd := exec.CommandContext(t.Context(), args[0], args[1:]...)
	cmd.ExtraFiles = []*os.File{image}
	if err = cmd.Run(); err != nil {
		t.Fatal("staged system service upgrade:", err)
	}
	if err = recordUpgradeImage(dest, previous, hash, imageFileID(dest)); err != nil {
		t.Fatal(err)
	}
}

// Only retire the exact unit generated for this test's temporary binary,
// configuration and account. User units never require sudo.
func cleanupUpgradeUnit(t *testing.T, s Store, dest, origin string) {
	t.Helper()
	key := digest(origin)
	r, err := readRuntimeRecord(s, key)
	if err != nil || r.Executable != dest || r.Definition == nil {
		t.Fatalf("cannot identify upgraded test service: %v", err)
	}
	d := r.Definition
	unit, err := serviceUnit(s, key, r)
	if err != nil || d.Token != r.ServiceToken || d.Hash != digest(string(unit)) {
		t.Fatal("unexpected test service definition")
	}
	if _, err := verifyRuntimeDefinition(d); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if !d.System {
		if r.PolicySource != "install" {
			t.Fatal("unexpected user service policy")
		}
		if _, code := installedCLI(ctx, dest, "daemon", "stop", "--origin", origin, "--json"); code != 0 {
			t.Fatalf("retiring upgraded user service: exit %d", code)
		}
		for _, path := range []string{d.Path, d.enableLink()} {
			if _, err := os.Lstat(path); !os.IsNotExist(err) {
				t.Fatal("user service file retirement unconfirmed", err)
			}
		}
		return
	}
	if r.PolicySource != "administrator" || d.Path != linuxSystemUnitPath(r.ServiceToken) {
		t.Fatal("unexpected administrator service definition")
	}
	for _, args := range [][]string{
		{"/usr/bin/systemctl", "--system", "disable", "--now", filepath.Base(d.Path)},
		{"/usr/bin/unlink", d.Path},
		{"/usr/bin/systemctl", "--system", "daemon-reload"},
	} {
		if err := runSystemInstallCommand(ctx, "", "/usr/bin/sudo", append([]string{"-n", "--"}, args...)...); err != nil {
			t.Fatalf("retiring upgraded test service: %v", err)
		}
	}
}
