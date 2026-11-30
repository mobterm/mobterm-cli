package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
)

const installMetadata = ".mobterm-install-v1"
const uninstallReceipt = "uninstall-receipt.json"
const uninstallFence = ".uninstall-v1.json"

func installMetadataDir(bin string) string { return filepath.Join(filepath.Dir(bin), installMetadata) }

// Only the installer creates this record. A PATH lookup, a matching filename,
// or the runtime's short-lived manager marker is not proof of an installation.
func officialInstallPath(bin string) bool {
	home, err := os.UserHomeDir()
	if err != nil || !filepath.IsAbs(home) {
		return false
	}
	want := filepath.Join(home, ".local", "bin", "mobterm-cli")
	if bin == want {
		return true
	}
	parent, err := filepath.EvalSymlinks(filepath.Dir(want))
	return err == nil && bin == filepath.Join(parent, filepath.Base(want))
}

type installProvenance struct{ Hash, Generation, FileID string }

func readInstallProvenance(bin string) (installProvenance, error) {
	var p installProvenance

	f, err := doctorPrivateFile(filepath.Join(installMetadataDir(bin), "image"))
	if err != nil {
		return p, err
	}
	defer f.Close()
	raw, err := io.ReadAll(io.LimitReader(f, 256))
	fields := strings.Fields(string(raw))
	if err != nil || len(raw) >= 256 || (len(fields) != 2 && len(fields) != 3) || !bodyHashPattern.MatchString(fields[0]) || fields[1] != "untracked" && !strings.HasPrefix(fields[1], ".mobterm-cli-install.") || len(fields[1]) > 90 {
		return p, errors.New("invalid_install_record")
	}
	p.Hash, p.Generation = fields[0], fields[1]
	if len(fields) == 3 {
		p.FileID = fields[2]
	}
	return p, nil
}

func installScopes(meta string) ([]string, error) {
	var dirs []string
	err := doctorReadJSON(filepath.Join(meta, "scopes.json"), 32<<10, &dirs)
	if errors.Is(err, os.ErrNotExist) {
		return []string{}, nil
	}
	if err != nil || len(dirs) > 32 {
		return nil, errors.New("scope_index_unverified")
	}
	for _, dir := range dirs {
		if !safeUninstallPath(dir) {
			return nil, errors.New("scope_index_unverified")
		}
	}
	return dirs, nil
}

func safeUninstallPath(path string) bool {
	return len(path) <= 1024 && filepath.IsAbs(path) && path == filepath.Clean(path) && !strings.ContainsAny(path, "\x00\r\n") && path != "/"
}

func registerInstallScope(ctx context.Context, meta string, s Store) error {
	dirs, err := installScopes(meta)
	if err != nil || slices.Contains(dirs, s.Dir) {
		return err
	}
	unlock, err := lockFile(ctx, filepath.Join(meta, ".scopes-lock"))
	if err != nil {
		return err
	}
	defer unlock()
	dirs, err = installScopes(meta)
	if err != nil || slices.Contains(dirs, s.Dir) {
		return err
	}
	if len(dirs) >= 32 || !safeUninstallPath(s.Dir) {
		return errors.New("scope_index_capacity")
	}
	dirs = append(dirs, s.Dir)
	slices.Sort(dirs)
	return (Store{meta}).writeJSON("scopes.json", dirs)
}

type maintenanceFence struct {
	Binary     string `json:"binary"`
	Generation string `json:"generation"`
	Operation  string `json:"operation_id"`
}

func checkUninstallFence(s Store) error {
	var f maintenanceFence
	// Fast path for legacy installations. A symlink, invalid contents or an
	// unreadable fence fails closed even if its target no longer exists.
	path := filepath.Join(s.Dir, uninstallFence)
	if _, err := os.Lstat(path); errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if doctorReadJSON(path, 2048, &f) == nil && officialInstallPath(f.Binary) && notificationUUID.MatchString(f.Operation) {
		if p, err := readInstallProvenance(f.Binary); err == nil && p.Generation != f.Generation {
			return nil
		}
	}
	return errors.New("uninstall_in_progress")
}

func uninstallAdmissionRequired(args []string) bool {
	switch args[0] {
	case "capabilities", "version", "discovery", "target", "message", "uninstall":
		return false
	case "status":
		return !slices.Contains(args, "--read-only") && !slices.Contains(args, "--agents-json")
	case "doctor":
		return slices.Contains(args, "--fix")
	case "job":
		return len(args) > 1 && (args[1] == "submit" || args[1] == "foreground")
	case "daemon":
		return len(args) > 1 && !slices.Contains([]string{"status", "stop", "revoke", "serve", "supervised", "disable-supervision", "install-update"}, args[1])
	case "reply", "interaction", "approval":
		return len(args) > 1 && args[1] != "status" && args[1] != "inspect"
	case "pairs", "outbox":
		return false
	case "hooks":
		return len(args) > 1 && args[1] != "uninstall" && !slices.Contains(args, "--check")
	}
	return true
}

// Short-lived commands hold a shared lock across admission and any native
// claim. The kernel releases it after exit. Daemon handlers check the store
// fence under the same lock used to commit their native claim.
func beginInstallCommand(ctx context.Context, s Store, args []string) (func(), error) {
	nop := func() {}
	if !uninstallAdmissionRequired(args) {
		return nop, nil
	}
	if err := checkUninstallFence(s); err != nil {
		return nil, err
	}
	bin, err := os.Executable()
	if err != nil {
		return nil, err
	}
	if filepath.Base(bin) != "mobterm-cli" {
		return nop, nil
	}
	meta := installMetadataDir(bin)
	if _, err = os.Lstat(meta); errors.Is(err, os.ErrNotExist) {
		return nop, nil
	}
	if _, err = readInstallProvenance(bin); err != nil {
		return nil, errors.New("install_record_unavailable")
	}
	// The directory inode remains stable when an upgrade replaces the image.
	d, err := os.Open(meta)
	if err != nil {
		return nil, err
	}
	if err = syscall.Flock(int(d.Fd()), syscall.LOCK_SH|syscall.LOCK_NB); err != nil {
		d.Close()
		// Preserve the daemon lifecycle protocol when the official installer
		// owns both this directory lock and a live replacement FIFO.
		if len(args) > 1 && args[0] == "daemon" && slices.Contains([]string{"start", "ensure", "restart"}, args[1]) {
			if e := checkRuntimeInstallerGuard(bin); e != nil && e.Error() == "runtime_update_in_progress" {
				return nil, e
			}
		}
		return nil, errors.New("installation_busy")
	}
	deferOnError := func(err error) (func(), error) { d.Close(); return nil, err }
	if _, e := os.Lstat(filepath.Join(meta, "maintenance")); !errors.Is(e, os.ErrNotExist) {
		return deferOnError(errors.New("uninstall_in_progress"))
	}
	var r uninstallPlan
	err = doctorReadJSON(filepath.Join(meta, uninstallReceipt), 64<<10, &r)
	if err == nil {
		p, e := readInstallProvenance(bin)
		if e != nil || r.InstallGeneration == p.Generation && r.State != "blocked" && r.State != "plan_changed" {
			return deferOnError(errors.New("uninstall_in_progress"))
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return deferOnError(err)
	}
	if err = registerInstallScope(ctx, meta, s); err != nil {
		return deferOnError(err)
	}
	if args[0] == "upgrade" {
		// Keep the installed image and its provenance in the same upgrade
		// transaction. The shared directory lock still lets this upgrader
		// call the verified replacement to reconcile Agent integrations.
		unlock, e := lockFile(ctx, filepath.Join(meta, ".upgrade-lock"))
		if e != nil {
			return deferOnError(errors.New("installation_busy"))
		}
		return func() { unlock(); d.Close() }, nil
	}
	return func() { d.Close() }, nil
}

func imageFileID(path string) string {
	i, err := os.Lstat(path)
	if err != nil || !i.Mode().IsRegular() {
		return ""
	}
	st, ok := i.Sys().(*syscall.Stat_t)
	if !ok || st.Uid != uint32(os.Geteuid()) || st.Nlink != 1 || i.Mode().Perm()&0022 != 0 {
		return ""
	}
	return fmt.Sprintf("%d:%d:%d:%d", st.Dev, st.Ino, i.Size(), i.ModTime().Unix())
}

// A point-in-time hint for clients that have independently authenticated the
// same host/path. Full content verification still gates destructive operations.
func addInstallGeneration(result map[string]any) {
	bin, e := os.Executable()
	if e != nil || !officialInstallPath(bin) {
		return
	}
	p, e := readInstallProvenance(bin)
	if e == nil && p.Generation != "untracked" && p.FileID != "" && p.FileID == imageFileID(bin) {
		result["install_generation"] = p.Generation
	}
}
