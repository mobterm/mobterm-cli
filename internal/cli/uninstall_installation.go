package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"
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
	return sameInstalledPath(want, bin)
}

// Installation-directory aliases name the same slot. A link at the executable
// itself is a separate installation layout and grants no replacement authority.
func physicalImagePath(bin string) (string, error) {
	if !safeUninstallPath(bin) {
		return "", errors.New("invalid_executable_path")
	}
	parent, err := filepath.EvalSymlinks(filepath.Dir(bin))
	if err != nil {
		return "", err
	}
	return filepath.Join(parent, filepath.Base(bin)), nil
}

func sameInstalledPath(a, b string) bool {
	if a == b {
		return true
	}
	actual, err := physicalImagePath(a)
	other, e := physicalImagePath(b)
	return err == nil && e == nil && actual == other
}

func runningInstallImage() (string, error) {
	bin, err := os.Executable()
	if err != nil {
		return "", err
	}
	return physicalImagePath(bin)
}

type installProvenance struct {
	Hash, Generation, FileID string
	// Only an explicit local upgrade can select an image independently
	// of the installer record. Never persist this temporary evidence.
	liveID, liveHash string
}

// Installation records use the same access rules as the binary. Keep reads
// bounded and reject redirected paths without imposing a mode on the user.
func readInstallMetadata(path string, limit int64) ([]byte, error) {
	if filepath.Base(filepath.Dir(path)) != installMetadata {
		return nil, errors.New("invalid_install_record")
	}
	if err := nativeRealParents(path); err != nil {
		return nil, err
	}
	return secureRead(path, limit)
}

func openInstallDirectory(meta string) (*os.File, error) {
	return os.OpenFile(meta, os.O_RDONLY|syscall.O_DIRECTORY|syscall.O_NOFOLLOW, 0)
}

func readInstallJSON(path string, limit int64, out any) error {
	raw, err := readInstallMetadata(path, limit)
	if err != nil {
		return err
	}
	return json.Unmarshal(raw, out)
}

func readInstallProvenance(bin string) (installProvenance, error) {
	var p installProvenance
	raw, err := readInstallMetadata(filepath.Join(installMetadataDir(bin), "image"), 255)
	if err != nil {
		return p, err
	}
	fields := strings.Fields(string(raw))
	if (len(fields) != 2 && len(fields) != 3) || !bodyHashPattern.MatchString(fields[0]) || fields[1] != "untracked" && !strings.HasPrefix(fields[1], ".mobterm-cli-install.") || len(fields[1]) > 90 {
		return p, errors.New("invalid_install_record")
	}
	p.Hash, p.Generation = fields[0], fields[1]
	if len(fields) == 3 {
		p.FileID = fields[2]
	}
	return p, nil
}

func safeUninstallPath(path string) bool {
	return len(path) <= 1024 && filepath.IsAbs(path) && path == filepath.Clean(path) && !strings.ContainsAny(path, "\x00\r\n") && path != "/"
}

const scopeOwnerFile = "scopes-v2.json"

// A path-only index cannot establish ownership or prove an installation
// is exclusive. Refuse it without opening it, even beside a current index.
func scopeOwnerPath(meta string) (string, error) {
	if _, err := os.Lstat(filepath.Join(meta, "scopes.json")); err == nil {
		return "", errors.New("scope_ownership_unverified")
	} else if !errors.Is(err, os.ErrNotExist) {
		return "", errors.New("scope_index_unverified")
	}
	return filepath.Join(meta, scopeOwnerFile), nil
}

type installScopeOwner struct {
	Directory    string `json:"directory_id"`
	Installation string `json:"installation_id"`
	Generation   string `json:"generation"`
}

func readScopeOwners(meta string) (map[string]installScopeOwner, error) {
	path, err := scopeOwnerPath(meta)
	if err != nil {
		return nil, err
	}
	owners := map[string]installScopeOwner{}
	err = readInstallJSON(path, 64<<10, &owners)
	if errors.Is(err, os.ErrNotExist) {
		return map[string]installScopeOwner{}, nil
	}
	if err != nil || owners == nil || len(owners) > 32 {
		return nil, errors.New("scope_index_unverified")
	}
	for path, entry := range owners {
		if !safeUninstallPath(path) || entry.Directory == "" || !opaqueID.MatchString(entry.Installation) || entry.Generation == "" {
			return nil, errors.New("scope_index_unverified")
		}
	}
	return owners, nil
}

func scopeDirectoryID(path string) (string, error) {
	if err := doctorDirectory(path); err != nil {
		return "", err
	}
	info, err := os.Lstat(path)
	if err != nil {
		return "", err
	}
	st := info.Sys().(*syscall.Stat_t)
	return fmt.Sprintf("%d:%d", st.Dev, st.Ino), nil
}

func registeredScopeCurrent(s Store, owner installScopeOwner) bool {
	dir, e := scopeDirectoryID(s.Dir)
	id, err := s.existingInstallation()
	return e == nil && err == nil && dir == owner.Directory && id == owner.Installation
}

func registerInstallScope(ctx context.Context, meta string, s Store) error {
	owners, err := readScopeOwners(meta)
	if err != nil {
		return err
	}
	if owner, ok := owners[s.Dir]; ok && registeredScopeCurrent(s, owner) {
		return nil
	}
	unlock, err := lockFile(ctx, filepath.Join(meta, ".scopes-lock"))
	if err != nil {
		return err
	}
	defer unlock()
	owners, err = readScopeOwners(meta)
	if err != nil {
		return err
	}
	bin := filepath.Join(filepath.Dir(meta), "mobterm-cli")
	image, err := readInstallProvenance(bin)
	if err != nil {
		return err
	}
	if owner, ok := owners[s.Dir]; ok {
		if registeredScopeCurrent(s, owner) {
			return nil
		}
		// A verified purge removed this identity intentionally. Only a
		// subsequent installation may initialize the same pinned directory.
		var prior uninstallPlan
		dir, e := scopeDirectoryID(s.Dir)
		_, idErr := s.existingInstallation()
		if e != nil || dir != owner.Directory || !errors.Is(idErr, os.ErrNotExist) || owner.Generation == image.Generation ||
			readInstallJSON(filepath.Join(meta, uninstallReceipt), 64<<10, &prior) != nil || prior.State != "purged" ||
			prior.InstallGeneration == image.Generation || !slices.Contains(prior.Installations, owner.Installation) || !slices.Contains(prior.Configs, s.Dir) {
			return errors.New("scope_identity_changed")
		}
	} else if len(owners) >= 32 || !safeUninstallPath(s.Dir) {
		return errors.New("scope_index_capacity")
	}
	id, err := s.installation()
	if err != nil {
		return err
	}
	directory, err := scopeDirectoryID(s.Dir)
	if err != nil {
		return err
	}
	owner := installScopeOwner{directory, id, image.Generation}
	if !registeredScopeCurrent(s, owner) {
		return errors.New("scope_identity_changed")
	}
	owners[s.Dir] = owner
	return (Store{meta}).writeJSON(scopeOwnerFile, owners)
}

type maintenanceFence struct {
	Binary     string `json:"binary"`
	Generation string `json:"generation"`
	Operation  string `json:"operation_id"`
}

// A terminal receipt proves the old image was unlinked. A file put back
// afterwards can run ordinary commands without inheriting removal authority.
func (r uninstallPlan) replacedAfterRemoval(bin string) bool {
	if r.Binary != bin || (r.State != "standard_removed" && r.State != "purged") ||
		!slices.Contains(r.Steps, "binary_removed") || imageFileID(bin) == "" {
		return false
	}
	for _, name := range []string{"maintenance", "removing-image"} {
		if _, err := os.Lstat(filepath.Join(installMetadataDir(bin), name)); !errors.Is(err, os.ErrNotExist) {
			return false
		}
	}
	info, err := os.Lstat(bin)
	return err == nil && info.Mode().Perm()&0111 != 0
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
		var r uninstallPlan
		if readInstallJSON(filepath.Join(installMetadataDir(f.Binary), uninstallReceipt), 64<<10, &r) == nil &&
			r.Operation == f.Operation && r.InstallGeneration == f.Generation && r.replacedAfterRemoval(f.Binary) {
			// An old daemon may still have the removed image mapped.
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			if runtimeProcessImage(ctx, os.Getpid(), f.Binary) {
				return nil
			}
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
		return len(args) > 1 && args[1] == "submit"
	case "daemon":
		return len(args) > 1 && !slices.Contains([]string{"status", "stop", "revoke", "serve", "supervised", "disable-supervision", "install-update", "install-system-update"}, args[1])
	case "access":
		return len(args) > 1 && args[1] == "apply"
	case "interaction":
		return len(args) > 1 && args[1] != "pi-gate" && args[1] != "status" && args[1] != "inspect"
	case "reply", "approval":
		return len(args) > 1 && args[1] != "status" && args[1] != "inspect"
	case "pairs", "outbox":
		return false
	case "hooks":
		if len(args) > 1 && args[1] == "reconcile" {
			check, _, _, valid := reconcileOptions(args[2:])
			return valid && !check
		}
		return len(args) > 1 && args[1] != "uninstall"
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
	bin, err := runningInstallImage()
	if err != nil {
		return nil, err
	}
	return admitImageCommand(ctx, s, args, bin)
}

func admitImageCommand(ctx context.Context, s Store, args []string, bin string) (func(), error) {
	locks, err := lockImageCommand(ctx, args, bin)
	if err != nil || filepath.Base(bin) != "mobterm-cli" {
		return locks.release, err
	}
	// Registration describes potential future cleanup. Don't let a restored
	// store or a busy index veto a command or consume its admission budget.
	if _, e := readInstallProvenance(bin); e == nil {
		indexCtx, cancel := context.WithTimeout(ctx, 100*time.Millisecond)
		_ = registerInstallScope(indexCtx, installMetadataDir(bin), s)
		cancel()
	}
	return locks.release, nil
}

// The directory lock precedes the exclusive upgrade lock. An admitted
// worker passes both descriptors to the replacement process in this order.
type imageCommandLocks []*os.File

func (locks imageCommandLocks) release() {
	for i := len(locks) - 1; i >= 0; i-- {
		_ = locks[i].Close()
	}
}

// An online worker can lock an existing installation, but must never add
// its own configuration to the ownership index it is about to verify.
func lockImageCommand(ctx context.Context, args []string, bin string) (imageCommandLocks, error) {
	if filepath.Base(bin) != "mobterm-cli" {
		return nil, nil
	}
	meta := installMetadataDir(bin)
	var err error
	if _, err = os.Lstat(meta); errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	// The directory inode remains stable when an upgrade replaces the image.
	d, err := openInstallDirectory(meta)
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
	deferOnError := func(err error) (imageCommandLocks, error) { d.Close(); return nil, err }
	if _, e := os.Lstat(filepath.Join(meta, "maintenance")); !errors.Is(e, os.ErrNotExist) {
		return deferOnError(errors.New("uninstall_in_progress"))
	}
	var r uninstallPlan
	err = readInstallJSON(filepath.Join(meta, uninstallReceipt), 64<<10, &r)
	if err == nil && !r.replacedAfterRemoval(bin) {
		p, e := readInstallProvenance(bin)
		if e != nil || r.InstallGeneration == p.Generation && r.State != "blocked" && r.State != "plan_changed" && !r.retainedInstallation() {
			return deferOnError(errors.New("uninstall_in_progress"))
		}
	} else if err != nil && !errors.Is(err, os.ErrNotExist) {
		return deferOnError(err)
	}
	locks := imageCommandLocks{d}
	if args[0] == "upgrade" {
		// Keep the installed image and its provenance in the same upgrade
		// transaction. The shared directory lock still lets this upgrader
		// call the verified replacement to reconcile Agent integrations.
		lock, e := os.OpenFile(filepath.Join(meta, ".upgrade-lock"), os.O_CREATE|os.O_RDWR|syscall.O_NOFOLLOW, 0600)
		if e != nil {
			return deferOnError(errors.New("installation_busy"))
		}
		if waitFlock(ctx, lock, syscall.LOCK_EX, 20*time.Millisecond) != nil {
			lock.Close()
			return deferOnError(errors.New("installation_busy"))
		}
		locks = append(locks, lock)
	}
	return locks, nil
}

// The last field is mtime. It is useful for detecting changes within a
// confirmation, but touching the same file doesn't change its ownership.
// Callers also verify the content hash before authorizing a write.
func sameImageNode(recorded, current string) bool {
	a, b := strings.Split(recorded, ":"), strings.Split(current, ":")
	return len(a) == 4 && len(b) == 4 && slices.Equal(a[:3], b[:3])
}

func (p installProvenance) matchesImageHint(path string) bool {
	current := imageFileID(path)
	if !sameImageNode(p.FileID, current) {
		return false
	}
	if p.FileID == current {
		return true
	}
	hash, err := runtimeBinaryDigest(path)
	return err == nil && hash == p.Hash
}

func imageFileID(path string) string {
	i, err := os.Lstat(path)
	if err != nil || !i.Mode().IsRegular() {
		return ""
	}
	st, ok := i.Sys().(*syscall.Stat_t)
	if !ok || st.Nlink != 1 {
		return ""
	}
	return fmt.Sprintf("%d:%d:%d:%d", st.Dev, st.Ino, i.Size(), i.ModTime().Unix())
}

// A point-in-time hint for clients that have independently authenticated the
// same host/path. Full content verification still gates destructive operations.
func addInstallGeneration(result map[string]any) {
	bin, e := runningInstallImage()
	if e != nil || !officialInstallPath(bin) {
		return
	}
	p, e := readInstallProvenance(bin)
	if e == nil && p.Generation != "untracked" && p.matchesImageHint(bin) {
		result["install_generation"] = p.Generation
	}
}
