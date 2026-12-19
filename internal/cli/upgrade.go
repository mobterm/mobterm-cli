package cli

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"debug/buildinfo"
	"debug/elf"
	"debug/macho"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"syscall"
	"time"
)

var releaseVersion = regexp.MustCompile(`^v(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)$`)

const (
	releaseRepo    = "mobterm/mobterm-cli"
	githubMetadata = "application/vnd.github+json"
	githubAsset    = "application/octet-stream"
)

var (
	errReleaseSource   = errors.New("unexpected release source")
	errReleaseNotFound = errors.New("release resource not found")
)

func trustedReleaseURL(u *url.URL, media string) bool {
	if u.Scheme != "https" || u.User != nil || u.Fragment != "" {
		return false
	}
	host := u.Hostname()
	if u.Host != host && u.Host != host+":443" {
		return false
	}
	if host == "api.github.com" {
		return true
	}
	return media == githubAsset && (host == "github.com" || host == "release-assets.githubusercontent.com" || host == "objects.githubusercontent.com")
}

// GitHub can report a secondary limit with primary quota remaining and no
// Retry-After. Only its API's top-level message can supply that diagnosis.
func secondaryReleaseRateLimit(resp *http.Response, endpoint *url.URL) bool {
	const maxBody = 8 * 1024
	if !trustedReleaseURL(endpoint, githubMetadata) || resp.ContentLength > maxBody {
		return false
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxBody+1))
	var object map[string]any
	if err != nil || len(data) > maxBody || interactionJSON(data, &object) != nil {
		return false
	}
	message, _ := object["message"].(string)
	for _, prefix := range []string{"you have exceeded a secondary rate limit", "you have triggered a secondary rate limit"} {
		if len(message) >= len(prefix) && strings.EqualFold(message[:len(prefix)], prefix) {
			tail := message[len(prefix):]
			return tail == "" || tail[0] == '.' || tail[0] == ' '
		}
	}
	return false
}

func download(ctx context.Context, transport http.RoundTripper, raw, media string, limit int64, progress *upgradeProgress) ([]byte, error) {
	// Retry only a transient GET, starting at the original trusted URL.
	// Both attempts and their redirects share a single download deadline.
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	redirects := 0
	data, retry, err := downloadAttempt(ctx, transport, raw, media, limit, progress, &redirects)
	if !retry {
		return data, err
	}
	if !sleepRuntime(ctx, time.Second) {
		return nil, ctx.Err()
	}
	data, _, err = downloadAttempt(ctx, transport, raw, media, limit, progress, &redirects)
	return data, err
}

func transientReleaseRead(err error) bool {
	var network net.Error
	return errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) ||
		errors.Is(err, syscall.ECONNRESET) || errors.Is(err, syscall.ECONNREFUSED) ||
		errors.Is(err, syscall.EPIPE) || errors.As(err, &network) && network.Timeout()
}

func downloadAttempt(ctx context.Context, transport http.RoundTripper, raw, media string, limit int64, progress *upgradeProgress, redirects *int) ([]byte, bool, error) {
	r, e := http.NewRequestWithContext(ctx, http.MethodGet, raw, nil)
	if e != nil || !trustedReleaseURL(r.URL, media) {
		return nil, false, errReleaseSource
	}
	r.Header.Set("Accept", media)
	endpoint := r.URL
	c := &http.Client{
		Transport: transport,
		CheckRedirect: func(next *http.Request, _ []*http.Request) error {
			*redirects++
			if *redirects > 5 || !trustedReleaseURL(next.URL, media) {
				return errReleaseSource
			}
			endpoint = next.URL
			return nil
		},
	}
	resp, e := c.Do(r)
	if e != nil {
		if ctx.Err() != nil {
			return nil, false, ctx.Err()
		}
		if errors.Is(e, errReleaseSource) {
			return nil, false, errReleaseSource
		}
		return nil, transientReleaseRead(e), errors.New("release download failed")
	}
	defer resp.Body.Close()
	switch {
	case resp.StatusCode == http.StatusNotFound:
		return nil, false, errReleaseNotFound
	case resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode == http.StatusForbidden &&
		(resp.Header.Get("X-RateLimit-Remaining") == "0" || resp.Header.Get("Retry-After") != "" || secondaryReleaseRateLimit(resp, endpoint)):
		return nil, false, errors.New("GitHub rate limit reached; retry later")
	case resp.StatusCode != http.StatusOK:
		retry := resp.Header.Get("Retry-After") == "" && (resp.StatusCode == http.StatusRequestTimeout ||
			resp.StatusCode == http.StatusBadGateway || resp.StatusCode == http.StatusServiceUnavailable ||
			resp.StatusCode == http.StatusGatewayTimeout)
		return nil, retry, fmt.Errorf("release download HTTP %d", resp.StatusCode)
	}
	body := io.LimitReader(resp.Body, limit+1)
	if progress != nil && progress.mode != "never" {
		progress.startBody(resp.ContentLength)
		body = io.TeeReader(body, progress)
	}
	b, e := io.ReadAll(body)
	if e != nil {
		if ctx.Err() != nil {
			return nil, false, ctx.Err()
		}
		return nil, resp.Header.Get("Retry-After") == "" && transientReleaseRead(e), errors.New("release download interrupted")
	}
	if int64(len(b)) > limit {
		return nil, false, errors.New("release asset exceeds limit")
	}
	return b, false, nil
}

func extractBinary(archive []byte) ([]byte, error) { return extractInstallPackage(archive, "", nil) }

type packageRuntimeFeatures struct {
	Index, RuntimeInstall bool
}

// Build information is part of the checked archive. Older packages may
// lack individual fields or the whole file. Do not infer capabilities from
// unrelated keys, nor silently pick the last value of a duplicate key.
func (features *packageRuntimeFeatures) read(raw []byte, version string) error {
	var fields map[string]any
	if interactionJSON(raw, &fields) != nil || fields == nil {
		return errors.New("invalid package metadata")
	}
	expected := map[string]any{"schema": json.Number("1"), "version": version, "os": platformOS, "arch": platformArch, "goarch": runtime.GOARCH}
	if platformArch == "armv7" {
		expected["goarm"] = "7"
	} else if _, ok := fields["goarm"]; ok {
		return errors.New("unexpected package ARM variant")
	}
	for key, value := range expected {
		if reported, ok := fields[key]; ok && reported != value {
			return errors.New("release package metadata mismatch")
		}
	}
	features.Index = fields["install_index"] == json.Number("1")
	features.RuntimeInstall = fields["runtime_install"] == json.Number("1")
	return nil
}

func extractInstallPackage(archive []byte, version string, features *packageRuntimeFeatures) ([]byte, error) {
	g, e := gzip.NewReader(bytes.NewReader(archive))
	if e != nil {
		return nil, e
	}
	defer g.Close()
	t := tar.NewReader(io.LimitReader(g, 128*1024*1024))
	var binary []byte
	seen := make(map[string]bool)
	for {
		h, e := t.Next()
		if e == io.EOF {
			break
		}
		if e != nil {
			return nil, e
		}
		if h.Typeflag != tar.TypeReg || h.Name == "" || strings.Contains(h.Name, "/") || h.Size < 0 || h.Size > 64*1024*1024 {
			return nil, errors.New("unsafe release archive")
		}
		if seen[h.Name] {
			return nil, errors.New("duplicate release entry")
		}
		seen[h.Name] = true
		switch h.Name {
		case "mobterm-cli":
			binary, e = io.ReadAll(t)
			if e != nil {
				return nil, e
			}
		case "build-info.json":
			if features != nil {
				if h.Size > 4096 {
					return nil, errors.New("invalid package metadata")
				}
				raw, e := io.ReadAll(t)
				if e != nil {
					return nil, e
				}
				if e = features.read(raw, version); e != nil {
					return nil, e
				}
			}
		case "LICENSE", "README.md", "THIRD_PARTY.md":
		default:
			return nil, errors.New("unexpected release entry")
		}
	}
	if len(binary) == 0 {
		return nil, errors.New("release lacks executable")
	}
	return binary, nil
}
func verifyChecksum(data, checks []byte, name string) error {
	if bytes.IndexByte(checks, 0) >= 0 {
		return errors.New("invalid release checksums")
	}
	sum := sha256.Sum256(data)
	want := hex.EncodeToString(sum[:])
	count := 0
	for _, line := range strings.Split(string(checks), "\n") {
		fields := strings.Fields(line)
		if len(fields) == 2 && strings.TrimPrefix(fields[1], "*") == name {
			count++
			if fields[0] != want {
				return errors.New("release checksum mismatch")
			}
		}
	}
	if count != 1 {
		return errors.New("release checksum missing or ambiguous")
	}
	return nil
}

func verifyExecutable(data []byte, system, arch string) error {
	if _, ok := releaseTarget(system, arch); !ok {
		return errors.New("unsupported executable platform")
	}
	if system == "linux" || system == "freebsd" {
		f, err := elf.NewFile(bytes.NewReader(data))
		if err != nil {
			return errors.New("invalid ELF executable")
		}
		defer f.Close()
		abi := elf.ELFOSABI_NONE
		if system == "freebsd" {
			abi = elf.ELFOSABI_FREEBSD
		}
		class, machine := elf.ELFCLASS64, elf.EM_X86_64
		switch arch {
		case "arm64":
			machine = elf.EM_AARCH64
		case "armv7":
			class, machine = elf.ELFCLASS32, elf.EM_ARM
			// e_flags marks EABI5, but not the GOARM level.
			if len(data) < 40 || data[39] != 5 || !armv7Build(data) {
				return errors.New("invalid ARMv7 executable")
			}
		}
		if f.Class != class || f.Machine != machine || f.Data != elf.ELFDATA2LSB || f.OSABI != abi ||
			(f.Type != elf.ET_EXEC && f.Type != elf.ET_DYN) {
			return errors.New("release executable platform mismatch")
		}
		return nil
	}
	if system == "darwin" {
		f, err := macho.NewFile(bytes.NewReader(data))
		if err != nil {
			return errors.New("invalid macOS executable")
		}
		defer f.Close()
		want := macho.CpuAmd64
		if arch == "arm64" {
			want = macho.CpuArm64
		}
		if f.Cpu != want || f.Type != macho.TypeExec {
			return errors.New("release executable platform mismatch")
		}
		return nil
	}
	return errors.New("unsupported executable platform")
}
func armv7Build(data []byte) bool {
	info, err := buildinfo.Read(bytes.NewReader(data))
	if err != nil {
		return false
	}
	for _, setting := range info.Settings {
		if setting.Key == "GOARM" {
			return setting.Value == "7"
		}
	}
	return false
}

func upgrade(ctx context.Context, version, destination string) error {
	_, err := upgradeWithProgress(ctx, version, destination, nil, &runtimeUpdateReport{})
	return err
}

// Stable components have no leading zeroes. Compare them without narrowing
// an arbitrarily long release number to a machine integer.
func releaseAtLeast(current, target string) bool {
	a, b := releaseVersion.FindStringSubmatch(current), releaseVersion.FindStringSubmatch(target)
	if a == nil || b == nil {
		return false
	}
	for i := 1; i < len(a); i++ {
		if len(a[i]) != len(b[i]) {
			return len(a[i]) > len(b[i])
		}
		if a[i] != b[i] {
			return a[i] > b[i]
		}
	}
	return true
}

func upgradeWithProgress(ctx context.Context, requested, destination string, progress *upgradeProgress, report *runtimeUpdateReport) (string, error) {
	defer progress.finish()
	if requested != "" && !releaseVersion.MatchString(requested) {
		return requested, errors.New("upgrade --version requires a stable tag in vX.Y.Z form")
	}
	target, supported := releaseTarget(platformOS, platformArch)
	if !supported {
		return requested, errors.New("unsupported platform")
	}
	destination, e := physicalImagePath(destination)
	if e != nil {
		return requested, e
	}
	prior, e := localUpgradeImage(destination)
	if e != nil {
		return requested, e
	}
	progress.begin("Fetching release metadata", "Release")
	release, e := officialRelease(ctx, requested, progress)
	if e != nil {
		return requested, e
	}
	if requested == "" && releaseAtLeast(version, release.version) {
		// --with-integrations can run this image even when no swap is needed.
		if current, err := localUpgradeImage(destination); err != nil || current != prior {
			return version, errors.New("install_image_changed")
		}
		return version, nil
	}
	return release.version, release.install(ctx, destination, target.archive(release.version), prior, progress, report)
}

func (release *selectedRelease) verifiedPackage(ctx context.Context, name string, progress *upgradeProgress) ([]byte, packageRuntimeFeatures, error) {
	var features packageRuntimeFeatures
	progress.begin("Downloading checksums", "Checksums")
	checks, e := release.assets["checksums.txt"].download(ctx, 16384, progress)
	if e != nil {
		return nil, features, e
	}
	progress.begin("Downloading package", "Package")
	archive, e := release.assets[name].download(ctx, 64*1024*1024, progress)
	if e != nil {
		return nil, features, e
	}
	progress.begin("Verifying SHA-256", "SHA-256")
	if e = verifyChecksum(archive, checks, name); e != nil {
		return nil, features, e
	}
	progress.begin("Extracting executable", "Extract")
	binary, e := extractInstallPackage(archive, release.version, &features)
	if e != nil {
		return nil, features, e
	}
	progress.begin("Checking executable platform", "Platform")
	if e = verifyExecutable(binary, platformOS, platformArch); e != nil {
		return nil, features, e
	}
	if e := ctx.Err(); e != nil {
		return nil, features, e
	}
	return binary, features, nil
}

func (release *selectedRelease) install(ctx context.Context, destination, name string, prior installProvenance, progress *upgradeProgress, report *runtimeUpdateReport) error {
	binary, features, e := release.verifiedPackage(ctx, name, progress)
	if e != nil {
		return e
	}
	progress.begin("Replacing executable", "Replace")
	info, e := os.Lstat(destination)
	if e != nil || !info.Mode().IsRegular() {
		return errors.New("upgrade destination must be current regular executable")
	}
	s, e := defaultStore()
	if e != nil {
		return e
	}
	replaceErr := replaceRuntimeBinary(ctx, s, destination, binary, info.Mode().Perm(), release.version, report, prior)
	// A lifecycle transition may report a failed restore after swapping.
	if report.installedFileID != "" || replaceErr == nil {
		replaceErr = errors.Join(replaceErr, recordUpgradeImage(destination, prior, nativeDigest(binary), report.installedFileID, features.Index))
	}
	if replaceErr == nil && features.RuntimeInstall && prior.Generation != "" && officialInstallPath(destination) {
		return adoptUpgradedScopes(ctx, s, destination)
	}
	return replaceErr
}

func recordUpgradeImage(dest string, prior installProvenance, hash, installedID string, indexed bool) error {
	if installedID == "" {
		return errors.New("install_image_changed")
	}
	actual, err := runtimeBinaryDigest(dest)
	if err != nil || actual != hash || imageFileID(dest) != installedID {
		return errors.New("install_image_changed")
	}
	current, err := readInstallProvenance(dest)
	if prior.liveID != "" {
		if prior.Generation == "" && errors.Is(err, os.ErrNotExist) {
			// Manual installations stay manual. An upgrade alone cannot
			// establish ownership of other configuration directories.
			return nil
		}
		expected := prior
		expected.liveID, expected.liveHash = "", ""
		if err != nil || current != expected {
			return errors.New("install_image_changed")
		}
		if prior.Generation != "untracked" && (prior.liveHash != prior.Hash || !sameImageNode(prior.FileID, prior.liveID)) {
			prior.Generation = ".mobterm-cli-install." + newRuntimeUUID()
		}
	} else if err != nil || current != prior {
		return errors.New("install_image_changed")
	}
	if !indexed {
		prior.Generation = "untracked"
	}
	return atomicWrite(filepath.Join(installMetadataDir(dest), "image"), []byte(hash+" "+prior.Generation+" "+installedID+"\n"), 0600)
}

// Pin the executable selected by the local upgrade command. Remote
// lifecycle requests continue to require a verified installer record.
func localUpgradeImage(dest string) (installProvenance, error) {
	var prior installProvenance
	if filepath.Base(dest) != "mobterm-cli" {
		return prior, errors.New("unmanaged executable; run upgrade from mobterm-cli")
	}
	prior, err := readInstallProvenance(dest)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return prior, err
	}
	id := imageFileID(dest)
	if id == "" {
		return prior, errors.New("install_image_changed")
	}
	hash, err := runtimeBinaryDigest(dest)
	if err != nil || imageFileID(dest) != id {
		return prior, errors.New("install_image_changed")
	}
	prior.liveID, prior.liveHash = id, hash
	return prior, nil
}

func verifiedUpgradeImage(destination string) (installProvenance, error) {
	prior, e := readInstallProvenance(destination)
	if e != nil || !officialInstallPath(destination) {
		return prior, errors.New("unmanaged executable; update it using its original installation method")
	}
	if prior.FileID == "" || !sameImageNode(prior.FileID, imageFileID(destination)) {
		return prior, errors.New("install_image_changed")
	}
	hash, e := runtimeBinaryDigest(destination)
	if e != nil || hash != prior.Hash {
		return prior, errors.New("install_image_changed")
	}
	// Replacement uses an atomic rename in the parent directory. The
	// running executable itself does not need to be openable for writing.
	return prior, nil
}
