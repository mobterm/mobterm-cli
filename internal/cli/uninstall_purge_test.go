package cli

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"testing"
)

func purgeTestCheckpoint(t *testing.T) (Store, string, *purgeRecovery) {
	t.Helper()
	s, bin := testUninstallInstall(t)
	ctx := context.Background()
	meta := installMetadataDir(bin)
	if _, e := s.installation(); e != nil {
		t.Fatal(e)
	}
	if e := registerInstallScope(ctx, meta, s); e != nil {
		t.Fatal(e)
	}
	if e := s.prepareOutbox(); e != nil {
		t.Fatal(e)
	}
	idx := outboxIndex{V: 1, Pairs: map[string]outboxCount{}, Legacy: map[string]string{}, Shards: map[string]int{"ab": 0}}
	if e := s.outboxWrite("index.json", idx, 1<<20); e != nil {
		t.Fatal(e)
	}
	if e := s.outboxWrite("ab.json", outboxShard{V: 1, Records: map[string]delivery{}}, 1<<20); e != nil {
		t.Fatal(e)
	}
	p := inventoryUninstall(ctx, s, bin, "purge", newRuntimeUUID())
	if len(p.Blockers) > 0 {
		t.Fatal(p.Blockers)
	}
	if e := s.writeJSON(uninstallFence, maintenanceFence{bin, p.InstallGeneration, p.Operation}); e != nil {
		t.Fatal(e)
	}
	p.State = "running"
	p.Steps = []string{"admission_stopped", "runtimes_stopped", "integrations_removed"}
	b, e := json.Marshal(p.uninstallPlan)
	if e != nil {
		t.Fatal(e)
	}
	if e = atomicWrite(p.Receipt, b, 0600); e != nil {
		t.Fatal(e)
	}
	if e = atomicWrite(filepath.Join(meta, "maintenance"), []byte(p.Operation+"\n"), 0600); e != nil {
		t.Fatal(e)
	}
	r, e := freezePurge(ctx, &p, p, []Store{s})
	if e != nil {
		t.Fatal(e)
	}
	if e = r.inspect(ctx, s, bin); e != nil {
		t.Fatal(e)
	}
	return s, bin, r
}

// The child aborts after real filesystem operations, before it can advance the
// next cursor. No crash switches or test hooks are compiled into the CLI.
func TestUninstallPurgeCrashChild(t *testing.T) {
	mode := os.Getenv("MOBTERM_TEST_PURGE_CRASH")
	if mode == "" {
		return
	}
	bin := filepath.Join(os.Getenv("HOME"), ".local", "bin", "mobterm-cli")
	meta := installMetadataDir(bin)
	r, e := loadPurge(meta)
	if e != nil {
		t.Fatal(e)
	}
	for i, item := range r.Manifest.Items {
		src, stage := r.paths(i)
		d := r.Manifest.Directories[item.Directory]
		dir, e := os.Open(d.Path)
		if e != nil {
			t.Fatal(e)
		}
		if item.Name != "ab.json" {
			if e = r.removeItem(dir, d, item, src, stage); e != nil {
				t.Fatal(e)
			}
			r.Cursor.Next++
			r.Cursor.Staged = false
			if e = r.saveCursor(meta); e != nil {
				t.Fatal(e)
			}
			dir.Close()
			continue
		}
		name, e := stagePurgeItem(int(dir.Fd()), filepath.Base(src), filepath.Base(stage), item.Stamp, false)
		if e != nil || name == "" {
			t.Fatalf("staging: %v, %s", e, name)
		}
		if mode == "renamed" {
			os.Exit(42)
		}
		if e = dir.Sync(); e != nil {
			t.Fatal(e)
		}
		r.Cursor.Staged = true
		if e = r.saveCursor(meta); e != nil {
			t.Fatal(e)
		}
		if mode == "staged" {
			os.Exit(42)
		}
		if e = unlinkPurgeItem(int(dir.Fd()), name, item.Stamp); e != nil {
			t.Fatal(e)
		}
		if mode == "unlinked" {
			os.Exit(42)
		}
		t.Fatal("unexpected crash checkpoint")
	}
	t.Fatal("missing test shard")
}
func TestUninstallPurgeResumesFrozenManifest(t *testing.T) {
	for _, mode := range []string{"renamed", "staged", "unlinked"} {
		t.Run(mode, func(t *testing.T) {
			s, bin, r := purgeTestCheckpoint(t)
			child := exec.Command(os.Args[0], "-test.run=^TestUninstallPurgeCrashChild$")
			child.Env = append(os.Environ(), "MOBTERM_TEST_PURGE_CRASH="+mode)
			out, e := child.CombinedOutput()
			var exit *exec.ExitError
			if !errors.As(e, &exit) || exit.ExitCode() != 42 {
				t.Fatalf("child: %v %s", e, out)
			}
			if _, e = os.Stat(filepath.Join(s.Dir, "installation.json")); !errors.Is(e, os.ErrNotExist) {
				t.Fatalf("installation ID was not purged before crash: %v", e)
			}
			p := uninstallPreview(context.Background(), s, bin, "purge", r.Cursor.Operation)
			if p.purge == nil || len(p.Blockers) != 0 || p.Digest == r.Manifest.Plan.Digest {
				t.Fatalf("missing recovery preview: %+v", p.uninstallPlan)
			}
			// Preview has no recovery side effects. A different operation cannot
			// repurpose the frozen deletion list.
			again := uninstallPreview(context.Background(), s, bin, "purge", p.Operation)
			if again.Digest != p.Digest {
				t.Fatal("preview altered the checkpoint")
			}
			other := uninstallPreview(context.Background(), s, bin, "standard", newRuntimeUUID())
			if !slices.Contains(other.Blockers, "purge_recovery_required") {
				t.Fatal(other.Blockers)
			}
			res := executeUninstall(context.Background(), s, bin, confirmUninstall(p))
			if res.State != "purged" || res.Operation != r.Cursor.Operation || res.Digest != p.Digest {
				t.Fatalf("resume failed: %+v", res)
			}
			for _, path := range []string{bin, filepath.Join(installMetadataDir(bin), purgeManifestFile), filepath.Join(installMetadataDir(bin), purgeCursorFile), filepath.Join(s.Dir, "outbox-v1", "index.json")} {
				if _, e = os.Lstat(path); !errors.Is(e, os.ErrNotExist) {
					t.Fatalf("remaining %s: %v", path, e)
				}
			}
			entries, e := os.ReadDir(filepath.Join(s.Dir, "outbox-v1"))
			if e != nil || len(entries) != 0 {
				t.Fatalf("staging residual: %v %v", entries, e)
			}
		})
	}
}
func TestUninstallPurgeRejectsReplacementAndUnknownEntries(t *testing.T) {
	for _, mode := range []string{"replaced", "foreign_stage", "missing", "extra", "substituted_parent"} {
		t.Run(mode, func(t *testing.T) {
			s, bin, r := purgeTestCheckpoint(t)
			src, stage := r.paths(0)
			var protected string
			switch mode {
			case "replaced":
				protected = src
				if e := atomicWrite(src, []byte("keep"), 0600); e != nil {
					t.Fatal(e)
				}
			case "foreign_stage":
				protected = stage
				if e := os.WriteFile(stage, []byte("keep"), 0600); e != nil {
					t.Fatal(e)
				}
			case "extra":
				protected = filepath.Join(s.Dir, "user-note")
				if e := os.WriteFile(protected, []byte("keep"), 0600); e != nil {
					t.Fatal(e)
				}
			case "missing":
				if e := os.Remove(src); e != nil {
					t.Fatal(e)
				}
			case "substituted_parent":
				path := filepath.Join(s.Dir, "outbox-v1")
				if e := os.Rename(path, path+"-moved"); e != nil {
					t.Fatal(e)
				}
				if e := os.Mkdir(path, 0700); e != nil {
					t.Fatal(e)
				}
			}
			ctx := context.Background()
			p := uninstallPreview(ctx, s, bin, "purge", r.Cursor.Operation)
			if !slices.Contains(p.Blockers, "purge_data_changed") {
				t.Fatal(p.Blockers)
			}
			result := executeUninstall(ctx, s, bin, confirmUninstall(p))
			if result.State != "blocked" {
				t.Fatal(result)
			}
			if _, e := os.Stat(bin); e != nil {
				t.Fatal("binary lost")
			}
			if protected != "" {
				if data, e := os.ReadFile(protected); e != nil || string(data) != "keep" {
					t.Fatal("replacement changed")
				}
			}
		})
	}
}
