package cli

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"
)

func TestInstallAccessRestoredStore(t *testing.T) {
	s, bin := testUninstallInstall(t)
	id, err := s.installation()
	if err != nil {
		t.Fatal(err)
	}
	meta := installMetadataDir(bin)
	if err = registerInstallScope(t.Context(), meta, s); err != nil {
		t.Fatal(err)
	}
	if err = os.Rename(s.Dir, s.Dir+".bak"); err != nil {
		t.Fatal(err)
	}
	if err = os.Mkdir(s.Dir, 0700); err != nil {
		t.Fatal(err)
	}
	if err = s.writeJSON("installation.json", storedInstallation{1, id}); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{{"hooks", "install"}, {"status", "--installation-json"}, {"daemon", "start"}, {"upgrade"}} {
		release, err := admitImageCommand(t.Context(), s, args, bin)
		if err != nil {
			t.Fatal(args, err)
		}
		release()
	}
	if p := inventoryUninstall(t.Context(), s, bin, "purge", newRuntimeUUID()); !slices.Contains(p.Blockers, "scope_identity_changed") {
		t.Fatal("inherited purge permission", p.Blockers)
	}
	p := inventoryUninstall(t.Context(), s, bin, "standard", newRuntimeUUID())
	if len(p.Blockers) > 0 {
		t.Fatal(p.Blockers)
	}
	if err = os.WriteFile(filepath.Join(meta, "maintenance"), []byte("active"), 0600); err != nil {
		t.Fatal(err)
	}
	if release, err := admitImageCommand(t.Context(), s, []string{"hooks", "install"}, bin); err == nil {
		release()
		t.Fatal("missed active removal")
	}
	if err = os.Remove(filepath.Join(meta, "maintenance")); err != nil {
		t.Fatal(err)
	}
	if r := executeUninstall(t.Context(), s, bin, confirmUninstall(p)); r.State != "standard_removed" {
		t.Fatal(r.State, r.Blockers)
	}
	if current, err := s.existingInstallation(); err != nil || current != id {
		t.Fatal("modified store", err)
	}
}

func TestInstallAccessOnlyTimestampChanged(t *testing.T) {
	s, bin := testUninstallInstall(t)
	now := time.Now().Add(time.Minute)
	if err := os.Chtimes(bin, now, now); err != nil {
		t.Fatal(err)
	}
	prior, err := verifiedUpgradeImage(bin)
	if err != nil || !prior.matchesImageHint(bin) {
		t.Fatal("lost install after touch", err)
	}
	p := inventoryUninstall(t.Context(), s, bin, "standard", newRuntimeUUID())
	if len(p.Blockers) > 0 {
		t.Fatal(p.Blockers)
	}
	if err = os.WriteFile(bin, []byte("test executable other"), 0700); err != nil {
		t.Fatal(err)
	}
	if _, err = verifiedUpgradeImage(bin); err == nil {
		t.Fatal("accepted modified image as trusted")
	}
	if r := executeUninstall(t.Context(), s, bin, confirmUninstall(p)); r.State == "standard_removed" {
		t.Fatal("removed another image")
	}
}

func TestInstallAccessLocalUpgrade(t *testing.T) {
	for _, manual := range []bool{true, false} {
		s, bin := testUninstallInstall(t)
		if manual {
			if err := os.Remove(filepath.Join(installMetadataDir(bin), "image")); err != nil {
				t.Fatal(err)
			}
		}
		if err := atomicWrite(bin, []byte("replacement"), 0700); err != nil {
			t.Fatal(err)
		}
		if _, err := verifiedUpgradeImage(bin); err == nil {
			t.Fatal("unexpected remote authority")
		}
		prior, err := localUpgradeImage(bin)
		if err != nil {
			t.Fatal(err)
		}
		if err = atomicWrite(bin, []byte("changed after confirmation"), 0700); err != nil {
			t.Fatal(err)
		}
		data := []byte("candidate")
		var report runtimeUpdateReport
		if replaceRuntimeBinary(t.Context(), s, bin, data, 0700, "dev", &report, prior) == nil {
			t.Fatal("stale confirmation")
		}
		prior, err = localUpgradeImage(bin)
		if err != nil {
			t.Fatal(err)
		}
		if err = replaceRuntimeBinary(t.Context(), s, bin, data, 0700, "dev", &report, prior); err != nil {
			t.Fatal(err)
		}
		if err = recordUpgradeImage(bin, prior, nativeDigest(data), report.installedFileID, true); err != nil {
			t.Fatal(err)
		}
		got, err := verifiedUpgradeImage(bin)
		if manual && err == nil || !manual && (err != nil || prior.Generation == got.Generation) {
			t.Fatal("incorrect authority after upgrade", err)
		}
	}
}

func TestInstallAccessConfigParentAlias(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("MOBTERM_CONFIG_DIR", "")
	target := t.TempDir()
	if err := os.Symlink(target, filepath.Join(home, ".config")); err != nil {
		t.Fatal(err)
	}
	s, err := defaultStore()
	if err != nil {
		t.Fatal(err)
	}
	if _, err = s.installation(); err != nil {
		t.Fatal(err)
	}
	if err = doctorDirectory(s.Dir); err != nil {
		t.Fatal(err)
	}
	if _, err = os.Stat(filepath.Join(target, "mobterm", "installation.json")); err != nil {
		t.Fatal(err)
	}
	if err = os.Chmod(s.Dir, 0755); err != nil {
		t.Fatal(err)
	}
	if _, err = s.installation(); err == nil {
		t.Fatal("accepted public store")
	}
}

func TestInstallAccessReinstalledAfterRemoval(t *testing.T) {
	s, bin := testUninstallInstall(t)
	meta := installMetadataDir(bin)
	if err := registerInstallScope(t.Context(), meta, s); err != nil {
		t.Fatal(err)
	}
	p := inventoryUninstall(t.Context(), s, bin, "standard", newRuntimeUUID())
	r := executeUninstall(t.Context(), s, bin, confirmUninstall(p))
	if r.State != "standard_removed" || r.replacedAfterRemoval(bin) {
		t.Fatal(r.State, r.Blockers)
	}
	if err := os.WriteFile(bin, []byte("manual reinstall"), 0700); err != nil {
		t.Fatal(err)
	}
	release, err := admitImageCommand(t.Context(), s, []string{"hooks", "install"}, bin)
	if err != nil {
		t.Fatal(err)
	}
	release()
	if _, err := verifiedUpgradeImage(bin); err == nil {
		t.Fatal("manual replacement inherited managed upgrade")
	}
	r.State = "ready_to_remove"
	if err := (Store{meta}).writeJSON(uninstallReceipt, r); err != nil {
		t.Fatal(err)
	}
	if release, err = admitImageCommand(t.Context(), s, []string{"hooks", "install"}, bin); err == nil {
		release()
		t.Fatal("accepted an unfinished removal")
	}
}

func TestInstallAccessBusyIndex(t *testing.T) {
	s, bin := testUninstallInstall(t)
	unlock, err := lockFile(t.Context(), filepath.Join(installMetadataDir(bin), ".scopes-lock"))
	if err != nil {
		t.Fatal(err)
	}
	defer unlock()
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	release, err := admitImageCommand(ctx, s, []string{"upgrade"}, bin)
	if err != nil {
		t.Fatal(err)
	}
	release()
	if ctx.Err() != nil {
		t.Fatal("optional scope registration consumed the command budget")
	}
}
