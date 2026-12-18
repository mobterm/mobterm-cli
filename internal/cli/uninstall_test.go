package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"slices"
	"syscall"
	"testing"
	"time"
)

func testUninstallInstall(t *testing.T) (Store, string) {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	bin := filepath.Join(home, ".local", "bin", "mobterm-cli")
	meta := installMetadataDir(bin)
	if err := os.MkdirAll(meta, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(bin, []byte("test executable image"), 0700); err != nil {
		t.Fatal(err)
	}
	hash, err := runtimeBinaryDigest(bin)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(meta, "image"), []byte(hash+" .mobterm-cli-install.fixture1 "+imageFileID(bin)+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	return Store{filepath.Join(home, ".config", "mobterm")}, bin
}

func confirmUninstall(p uninstallInventory) uninstallConfirm {
	return uninstallConfirm{V: 1, Mode: p.Mode, Operation: p.Operation, Digest: p.Digest, Confirm: true, AllowPartial: p.AllowPartial, RetireRoutes: p.RetireRoutes}
}

// A readable image can be renamed from a writable bin even when the
// directory and installer records use a shared group's umask.
func sharedInstallPermissions(t *testing.T, bin string) {
	t.Helper()
	meta := installMetadataDir(bin)
	for path, mode := range map[string]os.FileMode{
		filepath.Dir(bin): 0775, bin: 0555, meta: 0775, filepath.Join(meta, "image"): 0664,
	} {
		if err := os.Chmod(path, mode); err != nil {
			t.Fatal(err)
		}
	}
}

func TestUninstallGroupWritableBin(t *testing.T) {
	for mode, want := range map[string]string{"standard": "standard_removed", "purge": "purged"} {
		t.Run(mode, func(t *testing.T) {
			s, bin := testUninstallInstall(t)
			sharedInstallPermissions(t, bin)
			if _, err := s.installation(); err != nil {
				t.Fatal(err)
			}
			if err := registerInstallScope(t.Context(), installMetadataDir(bin), s); err != nil {
				t.Fatal(err)
			}
			plan := inventoryUninstall(t.Context(), s, bin, mode, newRuntimeUUID())
			if len(plan.Blockers) != 0 {
				t.Fatal(plan.Blockers)
			}
			result := executeUninstall(t.Context(), s, bin, confirmUninstall(plan))
			if result.State != want {
				t.Fatal(result.State, result.Blockers)
			}
			if _, err := os.Lstat(bin); !os.IsNotExist(err) {
				t.Fatal("binary still present", err)
			}
			if info, err := os.Stat(filepath.Dir(bin)); err != nil || info.Mode().Perm() != 0775 {
				t.Fatal("bin permissions changed", err)
			}
		})
	}
}

func TestUninstallDryRunAndStandard(t *testing.T) {
	s, bin := testUninstallInstall(t)
	ctx := context.Background()
	q := inventoryUninstall(ctx, s, bin, "standard", newRuntimeUUID())
	if len(q.Blockers) > 0 {
		t.Fatalf("preview blockers %v", q.Blockers)
	}
	if _, err := os.Lstat(s.Dir); !os.IsNotExist(err) {
		t.Fatal("empty preview created state")
	}
	names, _ := os.ReadDir(installMetadataDir(bin))
	if len(names) != 1 {
		t.Fatal("preview wrote metadata")
	}
	if _, err := s.installation(); err != nil {
		t.Fatal(err)
	}
	if err := registerInstallScope(ctx, installMetadataDir(bin), s); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(s.Dir, "user-note"), []byte("keep"), 0600); err != nil {
		t.Fatal(err)
	}
	id := newRuntimeUUID()
	p := inventoryUninstall(ctx, s, bin, "standard", id)
	r := executeUninstall(ctx, s, bin, confirmUninstall(p))
	if r.State != "standard_removed" {
		t.Fatalf("standard: %+v", r)
	}
	if b, err := os.ReadFile(filepath.Join(s.Dir, "user-note")); err != nil || string(b) != "keep" {
		t.Fatal("user data lost")
	}
	if _, err := s.existingInstallation(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(bin); !os.IsNotExist(err) {
		t.Fatal("image still present")
	}
	if _, err := os.Lstat(filepath.Join(installMetadataDir(bin), "removing-image")); !os.IsNotExist(err) {
		t.Fatal("quarantine still present")
	}
	var got uninstallPlan
	if err := doctorReadJSON(r.Receipt, 64<<10, &got); err != nil || got.State != r.State || got.Operation != id || got.Digest != p.Digest {
		t.Fatal("independent receipt mismatch", err, got)
	}
	if checkUninstallFence(s) == nil {
		t.Fatal("old binary can accept work")
	}
}

func TestUninstallPurgeAndDrift(t *testing.T) {
	s, bin := testUninstallInstall(t)
	ctx := context.Background()
	id, err := s.installation()
	if err != nil {
		t.Fatal(err)
	}
	if err := registerInstallScope(ctx, installMetadataDir(bin), s); err != nil {
		t.Fatal(err)
	}
	if err := s.writeJSON("codex-hook-version.json", classicVersionCache{id, digest("verified-image"), "0.171.0"}); err != nil {
		t.Fatal(err)
	}
	p := inventoryUninstall(ctx, s, bin, "purge", newRuntimeUUID())
	if len(p.Blockers) > 0 {
		t.Fatal(p.Blockers)
	}
	foreign := filepath.Join(s.Dir, "foreign.json")
	if err = os.WriteFile(foreign, []byte("{}"), 0600); err != nil {
		t.Fatal(err)
	}
	r := executeUninstall(ctx, s, bin, confirmUninstall(p))
	if r.State != "blocked" && r.State != "plan_changed" {
		t.Fatal(r)
	}
	if _, err = os.Stat(bin); err != nil {
		t.Fatal(err)
	}
	if err = os.Remove(foreign); err != nil {
		t.Fatal(err)
	}
	pair := "pair_1234567890abcdef"
	if err = s.writeJSON("pairs.json", map[string]Pair{pair: {SetupPacket: SetupPacket{PairID: pair, InstallationID: id, APIURL: "https://example.org"}}}); err != nil {
		t.Fatal(err)
	}
	p = inventoryUninstall(ctx, s, bin, "purge", newRuntimeUUID())
	if !slices.Contains(p.Blockers, "pair_revocation_required") {
		t.Fatal(p.Blockers)
	}
	if err = os.Remove(filepath.Join(s.Dir, "pairs.json")); err != nil {
		t.Fatal(err)
	}
	p = inventoryUninstall(ctx, s, bin, "purge", newRuntimeUUID())
	r = executeUninstall(ctx, s, bin, confirmUninstall(p))
	if r.State != "purged" {
		t.Fatalf("purge: %+v", r)
	}
	if _, err = s.existingInstallation(); !os.IsNotExist(err) {
		t.Fatal("purge retained identity")
	}
}

func TestUninstallSharedScopesAndBusy(t *testing.T) {
	s, bin := testUninstallInstall(t)
	ctx := context.Background()
	other := Store{filepath.Join(os.Getenv("HOME"), "another")}
	for _, scope := range []Store{s, other} {
		if _, err := scope.installation(); err != nil {
			t.Fatal(err)
		}
		if err := registerInstallScope(ctx, installMetadataDir(bin), scope); err != nil {
			t.Fatal(err)
		}
	}
	p := inventoryUninstall(ctx, s, bin, "standard", newRuntimeUUID())
	if len(p.Configs) != 2 || len(p.Installations) != 2 || len(p.Blockers) > 0 {
		t.Fatal(p.uninstallPlan)
	}
	d, err := os.Open(installMetadataDir(bin))
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	if err = syscall.Flock(int(d.Fd()), syscall.LOCK_SH|syscall.LOCK_NB); err != nil {
		t.Fatal(err)
	}
	r := executeUninstall(ctx, s, bin, confirmUninstall(p))
	if !slices.Contains(r.Blockers, "active_command") {
		t.Fatal(r)
	}
	if err = syscall.Flock(int(d.Fd()), syscall.LOCK_UN); err != nil {
		t.Fatal(err)
	}
	before, err := os.Stat(bin)
	if err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(bin)
	if err != nil {
		t.Fatal(err)
	}
	if err = atomicWrite(bin, b, 0700); err != nil {
		t.Fatal(err)
	}
	after, _ := os.Stat(bin)
	if os.SameFile(before, after) {
		t.Fatal("test failed to replace image")
	}
	r = executeUninstall(ctx, s, bin, confirmUninstall(p))
	if r.State != "blocked" || !slices.Contains(r.Blockers, "binary_changed") {
		t.Fatal(r)
	}
	os.Remove(bin)
	os.Symlink(filepath.Join(s.Dir, "installation.json"), bin)
	r = executeUninstall(ctx, s, bin, confirmUninstall(p))
	if r.State != "blocked" {
		t.Fatal(r)
	}
	if _, err := other.existingInstallation(); err != nil {
		t.Fatal(err)
	}
}
func TestUninstallWireAndUnmanaged(t *testing.T) {
	s, bin := testUninstallInstall(t)
	if err := os.Remove(filepath.Join(installMetadataDir(bin), "image")); err != nil {
		t.Fatal(err)
	}
	p := inventoryUninstall(context.Background(), s, bin, "standard", newRuntimeUUID())
	raw, err := json.Marshal(p.uninstallPlan)
	if err != nil {
		t.Fatal(err)
	}
	var shape map[string]any
	if json.Unmarshal(raw, &shape) != nil || shape["pair_ids"] == nil || !slices.Contains(p.Blockers, "unmanaged_installation") {
		t.Fatal(string(raw))
	}
	r := executeUninstall(context.Background(), s, bin, confirmUninstall(p))
	if r.State != "blocked" {
		t.Fatal(r)
	}
}

func TestUninstallHookOwnershipAndCapturedRoot(t *testing.T) {
	s, bin := testUninstallInstall(t)
	ctx := context.Background()
	if _, e := s.installation(); e != nil {
		t.Fatal(e)
	}
	if e := registerInstallScope(ctx, installMetadataDir(bin), s); e != nil {
		t.Fatal(e)
	}
	path := filepath.Join(os.Getenv("HOME"), "agent-profile", "config.toml")
	if e := os.MkdirAll(filepath.Dir(path), 0700); e != nil {
		t.Fatal(e)
	}
	original := []byte("# user comment\nnotify = [\"original\", \"argument\"]\n")
	if e := os.WriteFile(path, original, 0600); e != nil {
		t.Fatal(e)
	}
	if e := changeClassicHooks(ctx, s, "codex", "install", path, bin, false); e != nil {
		t.Fatal(e)
	}
	managed, e := os.ReadFile(path)
	if e != nil {
		t.Fatal(e)
	}
	edited := bytes.Replace(managed, []byte("--mobterm-chain"), []byte("--custom"), 1)
	if e = os.WriteFile(path, edited, 0600); e != nil {
		t.Fatal(e)
	}
	blocked := inventoryUninstall(ctx, s, bin, "standard", newRuntimeUUID())
	if !slices.Contains(blocked.Blockers, "hook_edited") {
		t.Fatal(blocked.Blockers)
	}
	r := executeUninstall(ctx, s, bin, confirmUninstall(blocked))
	if r.State != "blocked" {
		t.Fatal(r)
	}
	if data, _ := os.ReadFile(path); !bytes.Equal(data, edited) {
		t.Fatal("edited hook changed")
	}
	// The preview and confirmed removal must both recognize a reformatted
	// wrapper and preserve the unrelated setting added after installation.
	managed = bytes.ReplaceAll(managed, []byte("\n"), []byte("\r\n"))
	managed = append(managed, []byte("model = 'after-install'\r\n")...)
	if e = os.WriteFile(path, managed, 0600); e != nil {
		t.Fatal(e)
	}
	t.Setenv("CODEX_HOME", filepath.Join(os.Getenv("HOME"), "unrelated-profile"))
	p := inventoryUninstall(ctx, s, bin, "standard", newRuntimeUUID())
	r = executeUninstall(ctx, s, bin, confirmUninstall(p))
	if r.State != "standard_removed" {
		t.Fatal(r)
	}
	expected := "# user comment\r\nnotify = [\"original\", \"argument\"]\nmodel = 'after-install'\r\n"
	if raw, e := os.ReadFile(path); e != nil || string(raw) != expected {
		t.Fatalf("original config not preserved: %q (%v)", raw, e)
	}

	if _, e = os.Lstat(os.Getenv("CODEX_HOME")); !os.IsNotExist(e) {
		t.Fatal("unrelated profile changed")
	}
}

func TestPartialCleanupRetainsInstallationAndReleasesAdmission(t *testing.T) {
	s, bin := testUninstallInstall(t)
	ctx := t.Context()
	if err := registerInstallScope(ctx, installMetadataDir(bin), s); err != nil {
		t.Fatal(err)
	}
	root := filepath.Join(os.Getenv("HOME"), "profiles")
	if err := os.Mkdir(root, 0700); err != nil {
		t.Fatal(err)
	}
	codex := filepath.Join(root, "config.toml")
	claude := filepath.Join(root, "settings.json")
	if err := changeClassicHooks(ctx, s, "codex", "install", codex, bin, false); err != nil {
		t.Fatal(err)
	}
	if err := changeClassicHooks(ctx, s, "claude", "install", claude, bin, false); err != nil {
		t.Fatal(err)
	}
	original, err := os.ReadFile(codex)
	if err != nil {
		t.Fatal(err)
	}
	changed := bytes.Replace(original, []byte("--mobterm-chain"), []byte("--custom"), 1)
	if err = os.WriteFile(codex, changed, 0600); err != nil {
		t.Fatal(err)
	}
	op := newRuntimeUUID()
	legacy := inventoryUninstall(ctx, s, bin, "standard", op)
	p := previewUninstallPlan(ctx, s, bin, "standard", op, true)
	if !slices.Contains(legacy.Blockers, "hook_edited") || legacy.Digest == p.Digest || len(p.Blockers) != 0 || !slices.Contains(p.Retained, "binary") || len(p.hooks) != 1 {
		t.Fatal(legacy.uninstallPlan, p.uninstallPlan)
	}
	r := executeUninstall(ctx, s, bin, confirmUninstall(p))
	if !r.retainedInstallation() || slices.Contains(r.Steps, "integrations_removed") || !slices.Contains(r.Steps, "removed claude "+claude) {
		t.Fatal(r)
	}
	if e := checkUninstallFence(s); e != nil {
		t.Fatal(e)
	}
	if _, e := os.Stat(bin); e != nil {
		t.Fatal(e)
	}
	if _, e := os.Lstat(filepath.Join(installMetadataDir(bin), "maintenance")); !os.IsNotExist(e) {
		t.Fatal("installation maintenance fence", e)
	}
	if _, e := os.Lstat(filepath.Join(s.Dir, "hooks-claude.json")); !os.IsNotExist(e) {
		t.Fatal("independent hook retained", e)
	}
	if raw, e := os.ReadFile(codex); e != nil || !bytes.Equal(raw, changed) {
		t.Fatal("user edit changed", e)
	}
	stalled := previewUninstallPlan(ctx, s, bin, "standard", op, true)
	if !slices.Contains(stalled.Blockers, "no_independent_cleanup") {
		t.Fatal(stalled.uninstallPlan)
	}
	// Once the operator resolves the content conflict, only the remaining
	// integration and binary belong to the newly confirmed impact.
	if e := os.WriteFile(codex, original, 0600); e != nil {
		t.Fatal(e)
	}
	next := previewUninstallPlan(ctx, s, bin, "standard", op, true)
	if next.Digest == p.Digest || len(next.hooks) != 1 || next.hooks[0].agent != "codex" {
		t.Fatal(next.uninstallPlan)
	}
	result := executeUninstall(ctx, s, bin, confirmUninstall(next))
	if result.State != "standard_removed" || result.Operation != op {
		t.Fatal(result)
	}
}

func TestInterruptedPartialOnlyReleasesItsFences(t *testing.T) {
	for _, stage := range []string{"all_fenced", "store_released", "marker_released", "foreign_fence"} {
		t.Run(stage, func(t *testing.T) {
			ctx := t.Context()
			s, bin := testUninstallInstall(t)
			meta := installMetadataDir(bin)
			if err := registerInstallScope(ctx, meta, s); err != nil {
				t.Fatal(err)
			}
			p := inventoryUninstallPlan(ctx, s, bin, "purge", newRuntimeUUID(), true).uninstallPlan
			p.State = "partial"
			p.Retained = append(p.Retained, "binary", "required_configuration")
			p.Steps = []string{"admission_stopped", "runtimes_stopped", "releasing_fences"}
			if err := (Store{meta}).writeJSON(uninstallReceipt, p); err != nil {
				t.Fatal(err)
			}
			f := maintenanceFence{p.Binary, p.InstallGeneration, p.Operation}
			if stage == "foreign_fence" {
				f.Operation = newRuntimeUUID()
			}
			if stage == "all_fenced" || stage == "foreign_fence" {
				if err := s.writeJSON(uninstallFence, f); err != nil {
					t.Fatal(err)
				}
			}
			if stage != "marker_released" {
				if err := atomicWrite(filepath.Join(meta, "maintenance"), []byte(p.Operation+"\n"), 0600); err != nil {
					t.Fatal(err)
				}
			}
			// This data was never approved for purge and must not be
			// inventoried as part of release-only recovery.
			note := filepath.Join(s.Dir, "new-user-file")
			if err := os.WriteFile(note, []byte("retain"), 0600); err != nil {
				t.Fatal(err)
			}
			resume := previewUninstallPlan(ctx, s, bin, p.Mode, p.Operation, true)
			if !resume.releaseOnly || len(resume.Blockers) != 0 || resume.Digest == p.Digest {
				t.Fatal(resume.uninstallPlan)
			}
			if legacy := previewUninstallPlan(ctx, s, bin, p.Mode, p.Operation, false); len(legacy.Blockers) == 0 {
				t.Fatal("legacy plan claimed checkpoint")
			}
			result := executeUninstall(ctx, s, bin, confirmUninstall(resume))
			if stage == "foreign_fence" {
				if result.retainedInstallation() || !slices.Contains(result.Blockers, "fence_release_incomplete") {
					t.Fatal(result)
				}
				var actual maintenanceFence
				if err := doctorReadJSON(filepath.Join(s.Dir, uninstallFence), 4096, &actual); err != nil || actual != f {
					t.Fatal(actual, err)
				}
			} else if !result.retainedInstallation() || checkUninstallFence(s) != nil || result.Digest != resume.Digest {
				t.Fatal(result)
			}
			if data, err := os.ReadFile(note); err != nil || string(data) != "retain" {
				t.Fatal(err)
			}
			if _, err := os.Stat(bin); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestUninstallAfterManualHookRemoval(t *testing.T) {
	s, bin := testUninstallInstall(t)
	ctx := t.Context()
	if err := registerInstallScope(ctx, installMetadataDir(bin), s); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(os.Getenv("HOME"), "profiles", "config.toml")
	if err := changeClassicHooks(ctx, s, "codex", "install", path, bin, false); err != nil {
		t.Fatal(err)
	}
	replacement := []byte("notify = ['my-replacement']\n")
	writeLayoutFile(t, path, replacement, 0600)
	p := inventoryUninstall(ctx, s, bin, "standard", newRuntimeUUID())
	if len(p.Blockers) != 0 {
		t.Fatal(p.Blockers)
	}
	if r := executeUninstall(ctx, s, bin, confirmUninstall(p)); r.State != "standard_removed" {
		t.Fatal(r)
	}
	data, err := os.ReadFile(path)
	if err != nil || !bytes.Equal(data, replacement) {
		t.Fatal("lost current notifier")
	}
}

func TestUninstallTerminalCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	r, w := io.Pipe()
	defer r.Close()
	defer w.Close()
	result := make(chan bool, 1)
	go func() { result <- confirmTerminalUninstall(ctx, r, "standard") }()
	if _, err := io.WriteString(w, "standard"); err != nil {
		t.Fatal(err)
	}
	cancel()
	select {
	case confirmed := <-result:
		if confirmed {
			t.Fatal("accepted interrupted terminal input")
		}
	case <-time.After(time.Second):
		t.Fatal("still waiting for terminal input")
	}
	if !confirmTerminalUninstall(t.Context(), bytes.NewBufferString("standard\n"), "standard") ||
		confirmTerminalUninstall(t.Context(), bytes.NewBufferString("standard\n"), "purge") {
		t.Fatal("terminal confirmation lost the selected mode")
	}
	s, bin := testUninstallInstall(t)
	p := inventoryUninstall(t.Context(), s, bin, "standard", newRuntimeUUID())
	got := executeUninstall(ctx, s, bin, confirmUninstall(p))
	if got.State != "blocked" || !slices.Contains(got.Blockers, "cancelled") {
		t.Fatal("cancelled plan advanced", got)
	}
	entries, err := os.ReadDir(installMetadataDir(bin))
	if err != nil || len(entries) != 1 || entries[0].Name() != "image" {
		t.Fatal("cancelled plan changed installation metadata", err)
	}
}

func TestUninstallPartialResumeHint(t *testing.T) {
	p := uninstallPlan{State: "partial", AllowPartial: true, Operation: newRuntimeUUID()}
	var terminal bytes.Buffer
	printUninstall(&terminal, p, false)
	if !bytes.Contains(terminal.Bytes(), []byte("uninstall --resume "+p.Operation+" --dry-run")) {
		t.Fatal("missing operation-bound preview", terminal.String())
	}
	p.Steps = []string{"installation_retained"}
	terminal.Reset()
	printUninstall(&terminal, p, false)
	if bytes.Contains(terminal.Bytes(), []byte("--resume")) {
		t.Fatal("settled retained installation suggested resume")
	}
}
