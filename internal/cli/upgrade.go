package cli

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"debug/elf"
	"debug/macho"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"time"

	"golang.org/x/sys/unix"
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
	r, e := http.NewRequestWithContext(ctx, http.MethodGet, raw, nil)
	if e != nil || !trustedReleaseURL(r.URL, media) {
		return nil, errReleaseSource
	}
	r.Header.Set("Accept", media)
	endpoint := r.URL
	c := &http.Client{
		Timeout:   30 * time.Second,
		Transport: transport,
		CheckRedirect: func(next *http.Request, via []*http.Request) error {
			if len(via) > 5 || !trustedReleaseURL(next.URL, media) {
				return errReleaseSource
			}
			endpoint = next.URL
			return nil
		},
	}
	resp, e := c.Do(r)
	if e != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if errors.Is(e, errReleaseSource) {
			return nil, errReleaseSource
		}
		return nil, errors.New("release download failed")
	}
	defer resp.Body.Close()
	switch {
	case resp.StatusCode == http.StatusNotFound:
		return nil, errReleaseNotFound
	case resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode == http.StatusForbidden &&
		(resp.Header.Get("X-RateLimit-Remaining") == "0" || resp.Header.Get("Retry-After") != "" || secondaryReleaseRateLimit(resp, endpoint)):
		return nil, errors.New("GitHub rate limit reached; retry later")
	case resp.StatusCode != http.StatusOK:
		return nil, fmt.Errorf("release download HTTP %d", resp.StatusCode)
	}
	body := io.LimitReader(resp.Body, limit+1)
	if progress != nil && progress.mode != "never" {
		progress.startBody(resp.ContentLength)
		body = io.TeeReader(body, progress)
	}
	b, e := io.ReadAll(body)
	if e != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, errors.New("release download interrupted")
	}
	if int64(len(b)) > limit {
		return nil, errors.New("release asset exceeds limit")
	}
	return b, nil
}

func extractBinary(archive []byte) ([]byte, error) { return extractInstallPackage(archive, nil) }

type packageRuntimeFeatures struct {
	Index          int `json:"install_index"`
	RuntimeInstall int `json:"runtime_install"`
}

func extractInstallPackage(archive []byte, features *packageRuntimeFeatures) ([]byte, error) {
	g, e := gzip.NewReader(bytes.NewReader(archive))
	if e != nil {
		return nil, e
	}
	defer g.Close()
	t := tar.NewReader(io.LimitReader(g, 128*1024*1024))
	var binary []byte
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
		switch h.Name {
		case "mobterm-cli":
			if binary != nil {
				return nil, errors.New("duplicate binary")
			}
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
				if e != nil || json.Unmarshal(raw, features) != nil {
					return nil, errors.New("invalid package metadata")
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
	if system == "linux" {
		f, err := elf.NewFile(bytes.NewReader(data))
		if err != nil {
			return errors.New("invalid Linux executable")
		}
		defer f.Close()
		want := elf.EM_X86_64
		if arch == "arm64" {
			want = elf.EM_AARCH64
		}
		if f.Class != elf.ELFCLASS64 || f.Machine != want || (f.Type != elf.ET_EXEC && f.Type != elf.ET_DYN) {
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
func upgrade(ctx context.Context, version, destination string) error {
	return upgradeWithProgress(ctx, version, destination, nil, nil)
}

func upgradeWithProgress(ctx context.Context, version, destination string, progress *upgradeProgress, report *runtimeUpdateReport) error {
	defer progress.finish()
	if !releaseVersion.MatchString(version) {
		return errors.New("upgrade requires explicit --version vX.Y.Z")
	}
	if runtime.GOOS != "darwin" && runtime.GOOS != "linux" {
		return errors.New("unsupported platform")
	}
	if runtime.GOARCH != "amd64" && runtime.GOARCH != "arm64" {
		return errors.New("unsupported architecture")
	}
	destination, e := physicalImagePath(destination)
	if e != nil {
		return e
	}
	prior, e := verifiedUpgradeImage(destination)
	if e != nil {
		return e
	}
	progress.begin("Fetching release metadata", "Release")
	name := "mobterm-cli_" + version + "_" + runtime.GOOS + "_" + runtime.GOARCH + ".tar.gz"
	assets, e := officialReleaseAssets(ctx, version, progress)
	if e != nil {
		return e
	}
	progress.begin("Downloading checksums", "Checksums")
	checks, e := assets["checksums.txt"].download(ctx, 16384, progress)
	if e != nil {
		return e
	}
	progress.begin("Downloading package", "Package")
	archive, e := assets[name].download(ctx, 64*1024*1024, progress)
	if e != nil {
		return e
	}
	progress.begin("Verifying SHA-256", "SHA-256")
	if e = verifyChecksum(archive, checks, name); e != nil {
		return e
	}
	progress.begin("Extracting executable", "Extract")
	var features packageRuntimeFeatures
	binary, e := extractInstallPackage(archive, &features)
	if e != nil {
		return e
	}
	progress.begin("Checking executable platform", "Platform")
	if e = verifyExecutable(binary, runtime.GOOS, runtime.GOARCH); e != nil {
		return e
	}
	if e := ctx.Err(); e != nil {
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
	if report == nil {
		report = &runtimeUpdateReport{}
	}
	replaceErr := replaceRuntimeBinary(ctx, s, destination, binary, info.Mode().Perm(), version, report, prior)
	// A lifecycle transition may report a failed restore after swapping.
	hash, e := runtimeBinaryDigest(destination)
	if report.installedFileID != "" && report.installedFileID == imageFileID(destination) && e == nil && hash == nativeDigest(binary) {
		if features.Index != 1 {
			prior.Generation = "untracked"
		}
		replaceErr = errors.Join(replaceErr, atomicWrite(filepath.Join(installMetadataDir(destination), "image"), []byte(hash+" "+prior.Generation+" "+report.installedFileID+"\n"), 0600))
	}
	if replaceErr == nil && features.RuntimeInstall == 1 {
		return adoptUpgradedScopes(ctx, s, destination)
	}
	return replaceErr
}

func verifiedUpgradeImage(destination string) (installProvenance, error) {
	prior, e := readInstallProvenance(destination)
	if e != nil || !officialInstallPath(destination) {
		return prior, errors.New("unmanaged executable; update it using its original installation method")
	}
	if prior.FileID == "" || imageFileID(destination) != prior.FileID {
		return prior, errors.New("install_image_changed")
	}
	hash, e := runtimeBinaryDigest(destination)
	if e != nil || hash != prior.Hash {
		return prior, errors.New("install_image_changed")
	}
	if err := unix.Access(destination, unix.W_OK); err != nil {
		return prior, errors.New("installed executable is not writable")
	}
	return prior, nil
}
