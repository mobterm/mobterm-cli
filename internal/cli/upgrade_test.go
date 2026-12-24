package cli

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func buildInfoFixture(t *testing.T) []byte {
	t.Helper()
	info := map[string]any{"version": "v1.2.3", "os": platformOS, "arch": platformArch, "install_index": 1, "runtime_install": 1}
	if platformOS == "linux" {
		info["runtime_system_upgrade"] = 1
	}
	if platformArch == "armv7" {
		info["goarch"] = "arm"
		info["goarm"] = "7"
	}
	raw, err := json.Marshal(info)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func archiveFixture(t *testing.T, name string, content []byte) []byte {
	t.Helper()
	var b bytes.Buffer
	g, err := gzip.NewWriterLevel(&b, gzip.BestSpeed)
	if err != nil {
		t.Fatal(err)
	}
	w := tar.NewWriter(g)
	if err := w.WriteHeader(&tar.Header{Name: name, Mode: 0755, Size: int64(len(content)), Typeflag: tar.TypeReg}); err != nil {
		t.Fatal(err)
	}
	_, _ = w.Write(content)
	info := buildInfoFixture(t)
	if err := w.WriteHeader(&tar.Header{Name: "build-info.json", Mode: 0644, Size: int64(len(info)), Typeflag: tar.TypeReg}); err != nil {
		t.Fatal(err)
	}
	_, _ = w.Write(info)
	_ = w.Close()
	_ = g.Close()
	return b.Bytes()
}

type releaseTransport func(*http.Request) (*http.Response, error)

func (f releaseTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }
func releaseFixture(t *testing.T, filename string) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("..", "..", "testdata", filename))
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func TestDistributionRequiresCompleteRelease(t *testing.T) {
	var release map[string]any
	if err := interactionJSON([]byte(releaseFixture(t, "release-stable.json")), &release); err != nil {
		t.Fatal(err)
	}
	const base = repositoryAPI + "example-org/renamed-cli/releases/"
	if _, err := parseReleaseAssets(release, base, "v1.2.3"); err != nil {
		t.Fatal(err)
	}
	all := release["assets"].([]any)
	for i := range all {
		release["assets"] = append(all[:i:i], all[i+1:]...)
		if _, err := parseReleaseAssets(release, base, "v1.2.3"); err == nil {
			t.Fatal("accepted incomplete release", i)
		}
	}
	for _, arch := range []string{"arm", "armv6", "386", "mips"} {
		if _, ok := releaseTarget("linux", arch); ok {
			t.Fatalf("unexpected distribution for linux/%s", arch)
		}
	}
}

func releaseResponse(status int, data []byte) *http.Response {
	return &http.Response{StatusCode: status, Body: io.NopCloser(bytes.NewReader(data)), Header: make(http.Header)}
}

// Serve the repository lookup, canonical Release API, ID-based asset downloads and
// CDN redirect as separate routes. Unknown requests fail the test before any I/O.
type releaseRoute struct {
	body     []byte
	redirect string
	status   int
}

func (routes releaseRoutes) transport(t *testing.T) releaseTransport {
	t.Helper()
	return func(r *http.Request) (*http.Response, error) {
		route, ok := routes[r.URL.String()]
		if !ok {
			t.Fatalf("unexpected endpoint %s", r.URL)
		}
		media := githubMetadata
		if strings.Contains(r.URL.Path, "/releases/assets/") || r.URL.Host != "api.github.com" {
			media = githubAsset
		}
		if r.Header.Get("Accept") != media {
			t.Fatalf("unexpected media type at %s", r.URL.Path)
		}
		status := route.status
		if status == 0 {
			status = http.StatusOK
		}
		response := releaseResponse(status, route.body)
		if route.redirect != "" {
			response.StatusCode = http.StatusFound
			response.Header.Set("Location", route.redirect)
		}
		return response, nil
	}
}

type releaseRoutes map[string]releaseRoute

func TestUpgradeTransferredRepository(t *testing.T) {
	const version = "v1.2.3"
	const canonical = repositoryAPI + "example-org/renamed-cli"
	const repoLookup = "https://api.github.com/repositories/1416491919"
	const releaseURL = canonical + "/releases/tags/" + version
	const latestURL = canonical + "/releases/latest"
	const assetBase = canonical + "/releases/assets/"
	const cdn = "https://release-assets.githubusercontent.com:443/fixture"

	repo := releaseFixture(t, "release-repository.json")
	manifest := releaseFixture(t, "release-stable.json")
	platformAsset := "mobterm-cli_" + version + "_" + platformOS + "_" + platformArch + ".tar.gz"
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	native, err := os.ReadFile(executable)
	if err != nil {
		t.Fatal(err)
	}
	archive := archiveFixture(t, "mobterm-cli", native)
	sum := fmt.Sprintf("%x", sha256.Sum256(archive))
	checks := sum + "  " + platformAsset + "\n"

	var release map[string]any
	if err := json.Unmarshal([]byte(manifest), &release); err != nil {
		t.Fatal(err)
	}
	var archiveURL string
	for _, item := range release["assets"].([]any) {
		asset := item.(map[string]any)
		switch asset["name"] {
		case platformAsset:
			archiveURL = asset["url"].(string)
			asset["digest"] = "sha256:" + sum
		case "checksums.txt":
			asset["digest"] = fmt.Sprintf("sha256:%x", sha256.Sum256([]byte(checks)))
		}
	}
	withDigest, err := json.Marshal(release)
	if err != nil || archiveURL == "" {
		t.Fatal("invalid release fixture", err)
	}
	wrongRepo := strings.ReplaceAll(repo, "1416491919", "1416491920")
	foreign := "https://api.github.com/repos/example-org/other-cli/releases/"
	invalidArchive := archiveFixture(t, "mobterm-cli", []byte("wrong format"))
	replace := func(original, old, replacement string) string {
		t.Helper()
		if !strings.Contains(original, old) {
			t.Fatalf("fixture lacks %q", old)
		}
		return strings.Replace(original, old, replacement, 1)
	}
	previous := http.DefaultTransport
	t.Cleanup(func() { http.DefaultTransport = previous })
	for _, test := range []struct {
		name, route, body, failure string
		status                     int
	}{
		{name: "asset-digests", route: releaseURL, body: string(withDigest)},
		{name: "checksums-only"},
		{name: "latest", route: latestURL, body: string(withDigest)},
		{name: "latest-draft", route: latestURL, body: replace(manifest, `"draft": false`, `"draft": true`), failure: "requested stable release unavailable"},
		{name: "latest-prerelease", route: latestURL, body: replace(manifest, `"prerelease": false`, `"prerelease": true`), failure: "requested stable release unavailable"},
		{name: "latest-invalid-tag", route: latestURL, body: strings.ReplaceAll(manifest, version, "v1.2.3-beta"), failure: "requested stable release unavailable"},
		{name: "latest-missing", route: latestURL, status: 404, failure: "requested release unavailable"},
		{name: "latest-mismatched-package", route: latestURL, body: replace(manifest, `"v1.2.3"`, `"v2.0.0"`), failure: "release is incomplete"},
		{name: "different-repo", route: repoLookup, body: wrongRepo, failure: "unexpected release source"},
		{name: "changed-owner-during-lookup", route: canonical, body: wrongRepo, failure: "unexpected release source"},
		{name: "duplicate-repo-id", route: repoLookup, body: `{"id":1416491919,"id":10,"full_name":"example-org/renamed-cli"}`, failure: "invalid GitHub release metadata"},
		{name: "missing-root-id", route: repoLookup, body: `{"owner":{"id":1416491919},"full_name":"example-org/renamed-cli"}`, failure: "invalid GitHub release metadata"},
		{name: "wrong-tag", route: releaseURL, body: replace(manifest, `"v1.2.3"`, `"v1.2.4"`), failure: "requested stable release unavailable"},
		{name: "prerelease", route: releaseURL, body: replace(manifest, `"prerelease": false`, `"prerelease": true`), failure: "requested stable release unavailable"},
		{name: "missing-draft", route: releaseURL, body: replace(manifest, `"draft": false,`, ""), failure: "invalid GitHub release metadata"},
		{name: "string-bool", route: releaseURL, body: replace(manifest, `"draft": false`, `"draft": "false"`), failure: "invalid GitHub release metadata"},
		{name: "missing-release-id", route: releaseURL, body: replace(manifest, `"id": 74,`, ""), failure: "invalid GitHub release metadata"},
		{name: "duplicate-escaped-key", route: releaseURL, body: replace(manifest, `"draft": false`, `"dr\u0061ft": true,"draft":false`), failure: "invalid GitHub release metadata"},
		{name: "wrong-release-url", route: releaseURL, body: replace(manifest, canonical+"/releases/74", foreign+"74"), failure: "unexpected release source"},
		{name: "wrong-asset-url", route: releaseURL, body: replace(manifest, assetBase+"105", foreign+"assets/105"), failure: "unexpected release source"},
		{name: "duplicate-asset-name", route: releaseURL, body: replace(manifest, `"name": "checksums.txt"`, `"name": "`+platformAsset+`"`), failure: "duplicate release asset"},
		{name: "incomplete-platforms", route: releaseURL, body: replace(manifest, platformAsset, "another-package"), failure: "release is incomplete"},
		{name: "oversize", route: releaseURL, body: manifest + strings.Repeat(" ", maxReleaseMetadata), failure: "exceeds limit"},
		{name: "truncated", route: releaseURL, body: "{", failure: "invalid GitHub release metadata"},
		{name: "missing-release", route: releaseURL, status: 404, failure: "requested release unavailable"},
		{name: "repo-unavailable", route: repoLookup, status: 404, failure: "official repository unavailable"},
		{name: "rate-limit", route: repoLookup, status: 429, failure: "rate limit"},
		{name: "invalid-digest", route: releaseURL, body: replace(string(withDigest), "sha256:", "sha1:"), failure: "invalid release asset digest"},
		{name: "bad-archive-digest", route: releaseURL, body: replace(string(withDigest), sum, strings.Repeat("0", 64)), failure: "digest mismatch"},
		{name: "bad-checksum-digest", route: releaseURL, body: replace(string(withDigest), fmt.Sprintf("%x", sha256.Sum256([]byte(checks))), strings.Repeat("0", 64)), failure: "digest mismatch"},
		{name: "bad-checksum", route: assetBase + "105", body: replace(checks, sum, strings.Repeat("0", 64)), failure: "release checksum mismatch"},
		{name: "duplicate-checksum", route: assetBase + "105", body: checks + checks, failure: "ambiguous"},
		{name: "wrong-platform", route: cdn, body: string(invalidArchive), failure: "invalid"},
	} {
		t.Run(test.name, func(t *testing.T) {
			// Exercise download and replacement in a manual installation.
			// The package workflow separately exercises daemon adoption.
			home := t.TempDir()
			t.Setenv("HOME", home)
			t.Setenv("MOBTERM_CONFIG_DIR", filepath.Join(home, ".config", "mobterm"))
			dest := filepath.Join(home, "mobterm-cli")
			if err := os.WriteFile(dest, []byte("manual image"), 0555); err != nil {
				t.Fatal(err)
			}
			old, err := os.ReadFile(dest)
			if err != nil {
				t.Fatal(err)
			}
			routes := releaseRoutes{
				repositoryAPI + releaseRepo: {redirect: repoLookup},
				repoLookup:                  {body: []byte(repo)},
				canonical:                   {body: []byte(repo)},
				releaseURL:                  {body: []byte(manifest)},
				assetBase + "105":           {body: []byte(checks)},
				archiveURL:                  {redirect: cdn},
				cdn:                         {body: archive},
			}
			if test.route != "" {
				routes[test.route] = releaseRoute{body: []byte(test.body), status: test.status}
			}
			if test.name == "wrong-platform" {
				routes[assetBase+"105"] = releaseRoute{body: []byte(fmt.Sprintf("%x  %s\n", sha256.Sum256(invalidArchive), platformAsset))}
			}
			requested := version
			if test.route == latestURL {
				requested = ""
				delete(routes, releaseURL)
			}
			transport := routes.transport(t)
			http.DefaultTransport = releaseTransport(func(r *http.Request) (*http.Response, error) {
				resp, err := transport(r)
				// A second latest lookup could resolve a newer release mid-upgrade.
				if r.URL.String() == latestURL {
					delete(routes, latestURL)
				}
				return resp, err
			})
			var report runtimeUpdateReport
			resolved, err := upgradeWithProgress(t.Context(), requested, dest, nil, &report)
			want := old
			if test.failure == "" {
				if err != nil || resolved != version || report.InstalledVersion != version {
					t.Fatalf("resolved %q, installed %q, error %v", resolved, report.InstalledVersion, err)
				}
				want = native
			} else if err == nil || !strings.Contains(err.Error(), test.failure) {
				t.Fatalf("wanted %q, got %v", test.failure, err)
			}
			got, err := os.ReadFile(dest)
			if err != nil || !bytes.Equal(got, want) {
				t.Fatalf("unexpected binary after upgrade: %v", err)
			}
		})
	}
}

func mockLatestUpgradeRelease(t *testing.T) {
	t.Helper()
	const base = repositoryAPI + "example-org/renamed-cli"
	repo := []byte(releaseFixture(t, "release-repository.json"))
	previous, build := http.DefaultTransport, version
	t.Cleanup(func() { http.DefaultTransport, version = previous, build })
	http.DefaultTransport = releaseRoutes{
		repositoryAPI + releaseRepo: {body: repo},
		base:                        {body: repo},
		base + "/releases/latest":   {body: []byte(releaseFixture(t, "release-stable.json"))},
	}.transport(t)
}

func TestUpgradeLatestKeepsCurrentOrNewerRelease(t *testing.T) {
	mockLatestUpgradeRelease(t)
	for _, current := range []string{"v1.2.3", "v1.2.10", "v1.10.0", "v2.0.0"} {
		_, dest := testUninstallInstall(t)
		version = current
		before := imageFileID(dest)
		var report runtimeUpdateReport
		got, err := upgradeWithProgress(t.Context(), "", dest, nil, &report)
		if err != nil || got != current || report.InstalledVersion != "" || before != imageFileID(dest) {
			t.Fatalf("current %s, got %q, report %+v, error %v", current, got, report, err)
		}
	}
	if releaseAtLeast("v1.9.9", "v1.10.0") || releaseAtLeast("v1.2.3", "v1.2.10") {
		t.Fatal("newer release skipped")
	}
}

func TestUpgradeSkipsIntegrationsInAutomation(t *testing.T) {
	// The upgrade command requires an actual executable named mobterm-cli.
	// Run the dispatcher under that name with the release lookup stubbed.
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	if filepath.Base(exe) != "mobterm-cli" {
		copyPath := filepath.Join(t.TempDir(), "mobterm-cli")
		image, err := os.ReadFile(exe)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(copyPath, image, 0700); err != nil {
			t.Fatal(err)
		}
		cmd := exec.CommandContext(t.Context(), copyPath, "-test.run=^TestUpgradeSkipsIntegrationsInAutomation$")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("%s: %v", out, err)
		}
		return
	}
	mockLatestUpgradeRelease(t)
	s, _ := discoveryEnvironment(t)
	version = "v1.2.3"
	for _, args := range [][]string{{"upgrade"}, {"upgrade", "--json"}, {"upgrade", "--agents", "none"}} {
		var out, diag bytes.Buffer
		var receipt map[string]any
		if run(args, forbiddenHelpInput{}, &out, &diag) != 0 || diag.Len() != 0 ||
			json.Unmarshal(out.Bytes(), &receipt) != nil || receipt["upgraded"] != false ||
			receipt["integration_state"] != "skipped" || receipt["integrations"] != nil {
			t.Fatalf("%v: %s / %s", args, &out, &diag)
		}
		if _, err := os.Lstat(s.Dir); !errors.Is(err, os.ErrNotExist) {
			t.Fatal("unattended upgrade initialized settings", err)
		}
	}
}

func TestUpgradeLatestFailureReceipt(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("MOBTERM_CONFIG_DIR", t.TempDir())
	for _, args := range [][]string{{"upgrade"}, {"upgrade", "--json"}, {"upgrade", "--agents", "codex,pi"}} {
		var out, diag bytes.Buffer
		code := run(args, nil, &out, &diag)
		var receipt map[string]any
		if code != 1 || json.Unmarshal(out.Bytes(), &receipt) != nil || receipt["upgraded"] != false ||
			receipt["version"] != "" || !strings.Contains(diag.String(), "unmanaged executable") {
			t.Fatalf("%v: exit %d, %s / %s", args, code, &out, &diag)
		}
	}
	for _, args := range [][]string{{"upgrade", "--version="}, {"upgrade", "--version", ""}, {"upgrade", "--version"}} {
		var out, diag bytes.Buffer
		if run(args, nil, &out, &diag) != 1 || !strings.Contains(diag.String(), "invalid upgrade arguments") {
			t.Fatalf("empty explicit tag selected latest: %q, %s / %s", args, &out, &diag)
		}
	}
}

func TestUpgradeSecondaryRateLimit(t *testing.T) {
	const exceeded = `{"message":"You have exceeded a secondary rate limit. Please wait a few minutes."}`
	const api = "https://api.github.com/repos/example/project/releases/assets/123"
	const cdn = "https://objects.githubusercontent.com/fixture"
	for _, test := range []struct {
		name, body        string
		redirect, limited bool
	}{
		{name: "exceeded", body: exceeded, limited: true},
		{name: "triggered", body: `{"message":"You have triggered a secondary rate limit"}`, limited: true},
		{name: "case and trailing words", body: `{"message":"YOU HAVE EXCEEDED A SECONDARY RATE LIMIT for now"}`, limited: true},
		{name: "permission", body: `{"message":"Resource not accessible by integration"}`},
		{name: "nested", body: `{"error":` + exceeded + `}`},
		{name: "duplicate", body: `{"message":"denied","mess\u0061ge":"You have exceeded a secondary rate limit."}`},
		{name: "wrong type", body: `{"message":[{"reason":"You have triggered a secondary rate limit."}]}`},
		{name: "incidental", body: `{"message":"Access denied. You have exceeded a secondary rate limit."}`},
		{name: "different word", body: `{"message":"You have exceeded a secondary rate limitation."}`},
		{name: "malformed", body: exceeded + "!"},
		{name: "over limit", body: exceeded + strings.Repeat(" ", 9*1024)},
		{name: "CDN", body: exceeded, redirect: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			body := strings.NewReader(test.body)
			transport := releaseTransport(func(r *http.Request) (*http.Response, error) {
				if test.redirect && r.URL.String() == api {
					resp := releaseResponse(http.StatusFound, nil)
					resp.Header.Set("Location", cdn)
					return resp, nil
				}
				resp := releaseResponse(http.StatusForbidden, nil)
				resp.ContentLength = -1
				resp.Body = io.NopCloser(body)
				resp.Header.Set("X-RateLimit-Remaining", "19")
				return resp, nil
			})
			_, err := download(context.Background(), transport, api, githubAsset, 64*1024, nil)
			want := "release download HTTP 403"
			if test.limited {
				want = "GitHub rate limit reached; retry later"
			}
			if err == nil || err.Error() != want {
				t.Fatalf("expected %q, got %v", want, err)
			}
			read := len(test.body) - body.Len()
			if read > 8*1024+1 || test.redirect && read != 0 {
				t.Fatalf("read %d bytes of 403 response", read)
			}
		})
	}
}

func TestUpgradeRedirectBoundary(t *testing.T) {
	for _, test := range []struct{ name, media, target string }{
		{"metadata-CDN", githubMetadata, "https://objects.githubusercontent.com/path"},
		{"asset-http", githubAsset, "http://github.com/path"},
		{"asset-foreign", githubAsset, "https://other.example/path"},
		{"asset-userinfo", githubAsset, "https://example@github.com/path"},
		{"asset-port", githubAsset, "https://github.com:444/path"},
		{"asset-empty-port", githubAsset, "https://github.com:/path"},
		{"asset-fragment", githubAsset, "https://github.com/path#fragment"},
		{"metadata-loop", githubMetadata, "https://api.github.com/loop"},
	} {
		t.Run(test.name, func(t *testing.T) {
			calls := 0
			transport := releaseTransport(func(r *http.Request) (*http.Response, error) {
				calls++
				response := releaseResponse(302, nil)
				response.Header.Set("Location", test.target)
				return response, nil
			})
			_, err := download(context.Background(), transport, "https://api.github.com/start", test.media, 256, nil)
			wantCalls := 1
			if test.name == "metadata-loop" {
				wantCalls = 6
			}
			if !errors.Is(err, errReleaseSource) || calls != wantCalls {
				t.Fatalf("requests %d, err %v", calls, err)
			}
		})
	}
}

func TestReleaseVerification(t *testing.T) {
	data := archiveFixture(t, "mobterm-cli", []byte("binary"))
	sum := sha256.Sum256(data)
	line := []byte(fmt.Sprintf("%x  package.tar.gz\n", sum))
	if err := verifyChecksum(data, line, "package.tar.gz"); err != nil {
		t.Fatal(err)
	}
	if err := verifyChecksum(data, append(line, 0), "package.tar.gz"); err == nil {
		t.Fatal("invalid checksums file accepted")
	}
	if err := verifyChecksum(append(data, 1), line, "package.tar.gz"); err == nil {
		t.Fatal("corrupt archive accepted")
	}
	if _, err := extractInstallPackage(archiveFixture(t, "../mobterm-cli", []byte("binary")), "v1.2.3", distributionTarget{platformOS, platformArch}); err == nil {
		t.Fatal("unsafe archive accepted")
	}
	b, err := extractInstallPackage(data, "v1.2.3", distributionTarget{platformOS, platformArch})
	if err != nil || string(b) != "binary" {
		t.Fatal("binary extraction failed")
	}
}

func TestUpgradePackageRequiresCurrentMetadata(t *testing.T) {
	platform := distributionTarget{platformOS, platformArch}
	raw := buildInfoFixture(t)
	if err := verifyPackageMetadata(raw, "v1.2.3", platform); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"version", "os", "arch", "install_index", "runtime_install", "runtime_system_upgrade", "goarch", "goarm"} {
		var fields map[string]any
		if err := json.Unmarshal(raw, &fields); err != nil {
			t.Fatal(err)
		}
		if _, ok := fields[name]; ok {
			delete(fields, name)
			bad, _ := json.Marshal(fields)
			if verifyPackageMetadata(bad, "v1.2.3", platform) == nil {
				t.Fatal("accepted missing package field", name)
			}
		}
		fields[name] = "mismatch"
		bad, _ := json.Marshal(fields)
		if verifyPackageMetadata(bad, "v1.2.3", platform) == nil {
			t.Fatal("accepted wrong package field", name)
		}
	}
	for _, bad := range []string{`{"runtime_install":1,"runtime_install":0}`, `{"install_index":1,"future":{"runtime_install":1}}`} {
		if verifyPackageMetadata([]byte(bad), "v1.2.3", platform) == nil {
			t.Fatal("accepted invalid package fields", bad)
		}
	}
}

func TestUpgradeRecordAfterFailedRuntimeRestore(t *testing.T) {
	_, bin := testUninstallInstall(t)
	prior, err := verifiedUpgradeImage(bin)
	if err != nil {
		t.Fatal(err)
	}
	next := []byte("installed before restore failed")
	if err = atomicWrite(bin, next, 0755); err != nil {
		t.Fatal(err)
	}
	id, hash := imageFileID(bin), nativeDigest(next)
	if recordUpgradeImage(bin, prior, hash, prior.FileID) == nil ||
		recordUpgradeImage(bin, prior, prior.Hash, id) == nil {
		t.Fatal("claimed a different file or digest")
	}
	if err = recordUpgradeImage(bin, prior, hash, id); err != nil {
		t.Fatal(err)
	}
	got, err := verifiedUpgradeImage(bin)
	if err != nil || got.FileID != id || got.Hash != hash || got.Generation != prior.Generation {
		t.Fatalf("unrecoverable install: %+v, %v", got, err)
	}
	if recordUpgradeImage(bin, prior, hash, id) == nil {
		t.Fatal("overwrote newer metadata")
	}
}
