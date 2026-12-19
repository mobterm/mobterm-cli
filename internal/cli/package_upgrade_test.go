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
			image, err := extractBinary(raw)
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
	manifest := strings.ReplaceAll(distributionFixture(t), "v1.2.3", version)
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

	s, dest := testUninstallInstall(t)
	t.Setenv("MOBTERM_CONFIG_DIR", s.Dir)
	const origin = "https://api.mobterm.app"
	system := os.Getenv("MOBTERM_TEST_SYSTEMD_INSTALL") == "1"
	if system {
		if platformOS != "linux" || os.Geteuid() == 0 {
			t.Fatal("system service upgrade requires an unprivileged Linux account")
		}
		t.Cleanup(func() { cleanupUpgradeUnit(t, s, dest, origin) })
	} else if platformOS == "linux" {
		if _, err := os.Stat("/run/systemd/system"); !os.IsNotExist(err) {
			t.Fatal("systemd upgrade requires MOBTERM_TEST_SYSTEMD_INSTALL=1 on a disposable host")
		}
	}
	if err := upgrade(t.Context(), "", dest); err != nil {
		t.Fatal(err)
	}
	if os.Geteuid() != 0 {
		policy := "install"
		if system {
			policy = "administrator"
		} else {
			t.Cleanup(func() {
				ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
				defer cancel()
				if _, code := installedCLI(ctx, dest, "daemon", "stop", "--origin", origin, "--json"); code != 0 {
					t.Errorf("stopping upgraded test installation: exit %d", code)
				}
			})
		}
		raw, code := installedCLI(t.Context(), dest, "daemon", "status", "--origin", origin, "--json")
		var status runtimeStatus
		if code != 0 || json.Unmarshal(raw, &status) != nil || status.State != "running" || status.PolicySource != policy || status.RunningVersion != version {
			t.Fatalf("upgraded runtime: exit %d, state %q, policy %q, version %q", code, status.State, status.PolicySource, status.RunningVersion)
		}
		if system && (status.ServiceLevel != "boot" || status.SupervisionBackend != "systemd") {
			t.Fatalf("upgraded service: level %q, backend %q", status.ServiceLevel, status.SupervisionBackend)
		}
	}
	got, err := exec.CommandContext(t.Context(), dest, "version").CombinedOutput()
	want := fmt.Sprintf("mobterm-cli %s %s %s/%s", version, commit, platformOS, platformArch)
	if err != nil || strings.TrimSpace(string(got)) != want {
		t.Fatalf("upgraded image version: %s, error %v; want %s", got, err, want)
	}
}

// A system unit belongs to the administrator. Only retire the exact unit
// generated for this test's temporary binary, configuration and account.
func cleanupUpgradeUnit(t *testing.T, s Store, dest, origin string) {
	t.Helper()
	key := digest(origin)
	r, err := readRuntimeRecord(s, key)
	if err != nil || r.Executable != dest || r.PolicySource != "administrator" || r.Definition == nil {
		t.Fatalf("cannot identify upgraded test service: %v", err)
	}
	d := r.Definition
	unit, err := serviceUnit(s, key, r)
	if err != nil || !d.System || d.Token != r.ServiceToken || d.Path != linuxSystemUnitPath(r.ServiceToken) || d.Hash != digest(string(unit)) {
		t.Fatal("unexpected test service definition")
	}
	if _, err := verifyRuntimeDefinition(d); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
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
