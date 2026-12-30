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
	"time"
)

func seedUninstallEndpoints(t *testing.T, s Store) {
	t.Helper()
	for _, origin := range endpointOrigins {
		if _, err := (endpointStore{s, origin}).selectMode(t.Context(), origin.primary); err != nil {
			t.Fatal(err)
		}
	}
}

func TestUninstallEndpointState(t *testing.T) {
	for mode, want := range map[string]string{"standard": "standard_removed", "purge": "purged"} {
		t.Run(mode, func(t *testing.T) {
			s, bin := testUninstallInstall(t)
			ctx := t.Context()
			if err := registerInstallScope(ctx, installMetadataDir(bin), s); err != nil {
				t.Fatal(err)
			}
			seedUninstallEndpoints(t, s)
			lock := filepath.Join(s.Dir, endpointLock)
			before, err := privateDataStamp(lock)
			if err != nil {
				t.Fatal(err)
			}
			p := uninstallPreview(ctx, s, bin, mode, newRuntimeUUID())
			if len(p.Blockers) != 0 || p.remove[lock] != "" {
				t.Fatal(p.Blockers, p.remove)
			}
			result := executeUninstall(ctx, s, bin, confirmUninstall(p))
			if result.State != want {
				t.Fatal(result.State, result.Blockers)
			}
			for _, origin := range endpointOrigins {
				store := endpointStore{s, origin}
				if _, err := store.selectMode(ctx, ""); err == nil {
					t.Fatal("late endpoint update crossed the uninstall fence")
				}
				if mode == "purge" {
					if _, err := os.Lstat(filepath.Join(s.Dir, origin.file())); !errors.Is(err, os.ErrNotExist) {
						t.Fatal("endpoint cache survived purge", err)
					}
				} else if !store.read().Manual {
					t.Fatal("standard removal lost the endpoint preference")
				}
			}
			if after, err := privateDataStamp(lock); err != nil || after != before {
				t.Fatal("endpoint lock changed", err)
			}
		})
	}
}

func TestUninstallPurgeRejectsUnsafeEndpointLockAtPreview(t *testing.T) {
	s, bin := testUninstallInstall(t)
	ctx := t.Context()
	if err := registerInstallScope(ctx, installMetadataDir(bin), s); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("installation.json", filepath.Join(s.Dir, endpointLock)); err != nil {
		t.Fatal(err)
	}
	p := uninstallPreview(ctx, s, bin, "purge", newRuntimeUUID())
	if !slices.Contains(p.Blockers, "configuration_unverified") {
		t.Fatal(p.Blockers)
	}
	if result := executeUninstall(ctx, s, bin, confirmUninstall(p)); result.State != "blocked" {
		t.Fatal(result.State, result.Blockers)
	}
	if _, err := os.Lstat(filepath.Join(s.Dir, uninstallFence)); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("unsafe lock detected only after fencing", err)
	}
}

func TestUninstallPurgeDrainsEndpointWriterBeforeFencing(t *testing.T) {
	s, bin := testUninstallInstall(t)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	if err := registerInstallScope(ctx, installMetadataDir(bin), s); err != nil {
		t.Fatal(err)
	}
	lock := filepath.Join(s.Dir, endpointLock)
	unlock, err := lockFileWait(ctx, lock, true)
	if err != nil {
		t.Fatal(err)
	}
	p := uninstallPreview(ctx, s, bin, "purge", newRuntimeUUID())
	done := make(chan uninstallPlan, 1)
	go func() { done <- executeUninstall(ctx, s, bin, confirmUninstall(p)) }()
	for {
		storeQueues.Lock()
		queued := storeQueues.paths[lock].users > 1
		storeQueues.Unlock()
		if queued {
			break
		}
		select {
		case result := <-done:
			unlock()
			t.Fatal("uninstall passed an admitted endpoint writer", result.State, result.Blockers)
		case <-ctx.Done():
			unlock()
			<-done
			t.Fatal("uninstall did not reach the endpoint lock")
		case <-time.After(time.Millisecond):
		}
	}
	_, err = os.Lstat(filepath.Join(s.Dir, uninstallFence))
	unlock()
	result := <-done
	if !errors.Is(err, os.ErrNotExist) || result.State != "purged" {
		t.Fatal("expected fence only after writer handoff", err, result.State, result.Blockers)
	}
}

func purgeTestCheckpoint(t *testing.T, endpoints bool) (Store, string, *purgeRecovery) {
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
	if endpoints {
		seedUninstallEndpoints(t, s)
	}
	if e := s.prepareOutbox(); e != nil {
		t.Fatal(e)
	}
	idx := outboxIndex{V: 1, Pairs: map[string]outboxCount{}, Shards: map[string]int{"ab": 0}}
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
			// Also resume a legacy journal with no endpoint lock.
			withEndpoints := mode != "renamed"
			s, bin, r := purgeTestCheckpoint(t, withEndpoints)
			lock := filepath.Join(s.Dir, endpointLock)
			before, err := optionalDataStamp(lock)
			if err != nil || (before != "") != withEndpoints {
				t.Fatal("unexpected endpoint lock in checkpoint", err)
			}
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
			if after, err := optionalDataStamp(lock); err != nil || after != before {
				t.Fatal("recovery changed endpoint lock", err)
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
	for _, mode := range []string{"replaced", "replaced_lock", "foreign_stage", "missing", "extra", "substituted_parent"} {
		t.Run(mode, func(t *testing.T) {
			s, bin, r := purgeTestCheckpoint(t, mode == "replaced_lock")
			src, stage := r.paths(0)
			var protected string
			switch mode {
			case "replaced", "replaced_lock":
				protected = src
				if mode == "replaced_lock" {
					protected = filepath.Join(s.Dir, endpointLock)
				}
				if e := atomicWrite(protected, []byte("keep"), 0600); e != nil {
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
