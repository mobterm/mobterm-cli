package cli

import (
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// Serve the downloaded distribution through the same offline GitHub routes as
// the failure fixtures, then execute the image installed by the Go upgrader.
func TestUpgradeDistributionPackage(t *testing.T) {
	dir := os.Getenv("MOBTERM_TEST_DIST")
	if dir == "" {
		t.Skip("requires the package workflow's built distribution")
	}
	version, commit := os.Getenv("MOBTERM_TEST_VERSION"), os.Getenv("MOBTERM_TEST_COMMIT")
	t.Setenv("HOME", t.TempDir())
	t.Setenv("MOBTERM_CONFIG_DIR", t.TempDir())
	manifest := strings.ReplaceAll(releaseFixture(t, "release-stable.json"), "v1.2.3", version)
	const base = repositoryAPI + "example-org/renamed-cli"
	var release map[string]any
	if err := interactionJSON([]byte(manifest), &release); err != nil {
		t.Fatal(err)
	}
	assets, err := parseReleaseAssets(release, base+"/releases/", version)
	if err != nil {
		t.Fatal(err)
	}
	repo := []byte(releaseFixture(t, "release-repository.json"))
	routes := releaseRoutes{
		repositoryAPI + releaseRepo:        {body: repo},
		base:                               {body: repo},
		base + "/releases/tags/" + version: {body: []byte(manifest)},
	}
	name := fmt.Sprintf("mobterm-cli_%s_%s_%s.tar.gz", version, runtime.GOOS, runtime.GOARCH)
	for _, file := range []string{name, "checksums.txt"} {
		data, err := os.ReadFile(filepath.Join(dir, file))
		if err != nil {
			t.Fatal(err)
		}
		routes[assets[file].url] = releaseRoute{body: data}
	}
	previous := http.DefaultTransport
	t.Cleanup(func() { http.DefaultTransport = previous })
	http.DefaultTransport = routes.transport(t)

	dest := filepath.Join(t.TempDir(), "mobterm-cli")
	if err := os.WriteFile(dest, []byte("previous executable"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := upgrade(t.Context(), version, dest); err != nil {
		t.Fatal(err)
	}
	got, err := exec.CommandContext(t.Context(), dest, "version").CombinedOutput()
	want := fmt.Sprintf("mobterm-cli %s %s %s/%s", version, commit, runtime.GOOS, runtime.GOARCH)
	if err != nil || strings.TrimSpace(string(got)) != want {
		t.Fatalf("upgraded image version: %s, error %v; want %s", got, err, want)
	}
}
