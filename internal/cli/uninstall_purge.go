package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"golang.org/x/sys/unix"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
)

const (
	purgeManifestFile  = "purge-manifest.json"
	purgeCursorFile    = "purge-cursor.json"
	purgeManifestLimit = 4 << 20
)

type purgeDirectory struct {
	Path     string            `json:"path"`
	Identity string            `json:"identity"`
	Retain   map[string]string `json:"retain,omitempty"`
}
type purgeItem struct {
	Directory int    `json:"dir"`
	Name      string `json:"name"`
	Stamp     string `json:"stamp"`
}
type purgeManifest struct {
	V           int              `json:"v"`
	Plan        uninstallPlan    `json:"plan"`
	Roots       []string         `json:"roots"`
	Index       string           `json:"index"`
	Directories []purgeDirectory `json:"directories"`
	Items       []purgeItem      `json:"items"`
}
type purgeCursor struct {
	Operation string `json:"operation_id"`
	Manifest  string `json:"manifest"`
	Next      int    `json:"next"`
	Staged    bool   `json:"staged"`
}
type purgeRecovery struct {
	Manifest purgeManifest
	Cursor   purgeCursor
}

var errPurgeChanged = errors.New("purge_data_changed")

func purgeIndexStamp(meta string) (string, error) {
	var parts []string
	for _, name := range []string{"scopes.json", "scopes-v2.json"} {
		path := filepath.Join(meta, name)
		if _, e := os.Lstat(path); errors.Is(e, os.ErrNotExist) {
			parts = append(parts, "absent")
			continue
		}
		if e := nativeMigrationNode(path, true); e != nil {
			return "", e
		}
		raw, e := secureRead(path, 512<<10)
		if e != nil {
			return "", e
		}
		parts = append(parts, nativeDigest(raw))
	}
	return digest(strings.Join(parts, "/")), nil
}
func (r *purgeRecovery) paths(i int) (string, string) {
	item := r.Manifest.Items[i]
	dir := r.Manifest.Directories[item.Directory].Path
	return filepath.Join(dir, item.Name), filepath.Join(dir, fmt.Sprintf(".mobterm-purge-%s-%d", r.Cursor.Operation, i))
}

func freezePurge(ctx context.Context, p *uninstallInventory, last uninstallInventory, configs []Store) (*purgeRecovery, error) {
	meta := installMetadataDir(p.Binary)
	index, e := purgeIndexStamp(meta)
	if e != nil {
		return nil, e
	}
	m := purgeManifest{V: 1, Plan: p.uninstallPlan, Index: index}
	for _, s := range configs {
		m.Roots = append(m.Roots, s.Dir)
		for _, name := range []string{"", "runtime-v1", "outbox-v1", "message-bodies-v1"} {
			path := filepath.Join(s.Dir, name)
			if _, e := os.Lstat(path); errors.Is(e, os.ErrNotExist) {
				if name == "" {
					return nil, errPurgeChanged
				}
				continue
			}
			id, e := scopeDirectoryID(path)
			if e != nil {
				return nil, e
			}
			d := purgeDirectory{Path: path, Identity: id, Retain: map[string]string{}}
			names, e := doctorRecordNames(ctx, path, 4096, func(string) bool { return true })
			if e != nil {
				return nil, e
			}
			for _, n := range names {
				if strings.HasPrefix(n, ".mobterm-purge-") {
					return nil, errPurgeChanged
				}
				file := filepath.Join(path, n)
				if stamp, ok := last.remove[file]; ok {
					m.Items = append(m.Items, purgeItem{len(m.Directories), n, stamp})
				} else {
					switch {
					case name == "" && slices.Contains([]string{"outbox-v1", "runtime-v1", "message-bodies-v1"}, n):
						if _, e = scopeDirectoryID(file); e != nil {
							return nil, e
						}
						d.Retain[n] = "directory"
					case name == "" && (n == ".lock" || n == uninstallFence) || name == "runtime-v1" && n == ".control":
						stamp, e := privateDataStamp(file)
						if e != nil {
							return nil, e
						}
						d.Retain[n] = stamp
					default:
						return nil, errPurgeChanged
					}
				}
			}
			m.Directories = append(m.Directories, d)
		}
	}
	if len(m.Items) != len(last.remove) || len(m.Items) > 16384 {
		return nil, errors.New("purge_manifest_capacity")
	}
	raw, e := json.Marshal(m)
	if e != nil || len(raw) > purgeManifestLimit {
		return nil, errors.New("purge_manifest_capacity")
	}
	r := purgeRecovery{Manifest: m, Cursor: purgeCursor{Operation: p.Operation, Manifest: nativeDigest(raw)}}
	// Publish the manifest last; no data changes before this commit point.
	if e = r.saveCursor(meta); e == nil {
		e = atomicWrite(filepath.Join(meta, purgeManifestFile), raw, 0600)
	}
	return &r, e
}

func (r *purgeRecovery) saveCursor(meta string) error {
	raw, e := json.Marshal(r.Cursor)
	if e != nil {
		return e
	}
	return atomicWrite(filepath.Join(meta, purgeCursorFile), raw, 0600)
}

func loadPurge(meta string) (*purgeRecovery, error) {
	r := &purgeRecovery{}
	path := filepath.Join(meta, purgeManifestFile)
	if e := nativeMigrationNode(path, true); e != nil {
		return nil, e
	}
	raw, e := secureRead(path, purgeManifestLimit)
	if e != nil {
		return nil, e
	}
	if json.Unmarshal(raw, &r.Manifest) != nil || r.Manifest.V != 1 {
		return nil, errPurgeChanged
	}
	if e = doctorReadJSON(filepath.Join(meta, purgeCursorFile), 4096, &r.Cursor); e != nil {
		return nil, e
	}
	m, c := r.Manifest, r.Cursor
	if c.Manifest != nativeDigest(raw) || c.Operation != m.Plan.Operation || c.Next < 0 || c.Next > len(m.Items) || c.Next == len(m.Items) && c.Staged ||
		len(m.Roots) > 32 || len(m.Directories) > 128 || len(m.Items) > 16384 || m.Plan.Mode != "purge" || !notificationUUID.MatchString(c.Operation) {
		return nil, errPurgeChanged
	}
	return r, nil
}
func validPurgeName(n string) bool {
	return n != "" && n == filepath.Base(n) && n != "." && n != ".." && !strings.ContainsAny(n, "/\x00")
}

// Inspect only the frozen transaction after deletion begins. Re-parsing normal
// business state here would require records this operation legitimately removed.
func (r *purgeRecovery) inspect(ctx context.Context, s Store, bin string) error {
	m, c := &r.Manifest, &r.Cursor
	meta := installMetadataDir(bin)
	pr, e := readInstallProvenance(bin)
	if e != nil || !officialInstallPath(bin) || pr.Generation != m.Plan.InstallGeneration || pr.FileID == "" || pr.FileID != imageFileID(bin) || !strings.HasPrefix(m.Plan.Image, pr.Hash+":") || m.Plan.Binary != bin || m.Plan.Receipt != filepath.Join(meta, uninstallReceipt) {
		return errPurgeChanged
	}
	id, e := uninstallImageIdentity(bin)
	if e != nil || id != m.Plan.Image {
		return errPurgeChanged
	}
	idx, e := purgeIndexStamp(meta)
	if e != nil || idx != m.Index {
		return errPurgeChanged
	}
	if !slices.ContainsFunc(m.Plan.Configs, func(path string) bool { return sameInstallScope(s.Dir, path) }) {
		return errPurgeChanged
	}
	var receipt uninstallPlan
	if doctorReadJSON(m.Plan.Receipt, 64<<10, &receipt) != nil || receipt.Operation != c.Operation || receipt.Image != m.Plan.Image || receipt.Mode != "purge" || !slices.Contains([]string{"running", "partial", "ready_to_remove"}, receipt.State) {
		return errPurgeChanged
	}
	marker, e := secureRead(filepath.Join(meta, "maintenance"), 1024)
	if e != nil || string(marker) != c.Operation+"\n" && !strings.HasPrefix(string(marker), "ready "+c.Operation+" ") {
		return errPurgeChanged
	}
	for _, root := range m.Roots {
		if !safeUninstallPath(root) || !slices.Contains(m.Plan.Configs, root) {
			return errPurgeChanged
		}
		var f maintenanceFence
		if doctorReadJSON(filepath.Join(root, uninstallFence), 4096, &f) != nil || f.Binary != bin || f.Generation != pr.Generation || f.Operation != c.Operation {
			return errPurgeChanged
		}
	}
	// A previously absent scope must remain absent. Only system-verified
	// spellings of an existing root may share its entries.
	for _, path := range m.Plan.Configs {
		if !slices.ContainsFunc(m.Roots, func(root string) bool { return sameInstallScope(root, path) }) {
			if _, e := os.Lstat(path); !errors.Is(e, os.ErrNotExist) {
				return errPurgeChanged
			}
		}
	}
	expected := make([]map[string]bool, len(m.Directories))
	for i, d := range m.Directories {
		root := slices.Contains(m.Roots, d.Path)
		if !root && !(slices.Contains(m.Roots, filepath.Dir(d.Path)) && slices.Contains([]string{"runtime-v1", "outbox-v1", "message-bodies-v1"}, filepath.Base(d.Path))) {
			return errPurgeChanged
		}
		id, e := scopeDirectoryID(d.Path)
		if e != nil || id != d.Identity {
			return errPurgeChanged
		}
		expected[i] = map[string]bool{}
		for name, stamp := range d.Retain {
			if !validPurgeName(name) {
				return errPurgeChanged
			}
			if stamp == "directory" {
				if !slices.ContainsFunc(m.Directories, func(child purgeDirectory) bool { return child.Path == filepath.Join(d.Path, name) }) {
					return errPurgeChanged
				}
			} else if got, e := privateDataStamp(filepath.Join(d.Path, name)); e != nil || got != stamp {
				return errPurgeChanged
			}
			expected[i][name] = true
		}
	}
	for i, item := range m.Items {
		if e := ctx.Err(); e != nil {
			return e
		}
		if !validPurgeName(item.Name) || strings.HasPrefix(item.Name, ".mobterm-purge-") || item.Directory < 0 || item.Directory >= len(m.Directories) {
			return errPurgeChanged
		}
		src, stage := r.paths(i)
		// Probe current/remaining entries. Completed entries must be absent,
		// including their staging name, in the frozen directory enumeration.
		if i < c.Next {
			continue
		}
		source, e := optionalDataStamp(src)
		if e != nil {
			return e
		}
		staged, e := optionalDataStamp(stage)
		if e != nil {
			return e
		}
		switch {
		case source == item.Stamp && staged == "" && !(i == c.Next && c.Staged):
			expected[item.Directory][item.Name] = true
		case i == c.Next && source == "" && staged == item.Stamp:
			expected[item.Directory][filepath.Base(stage)] = true
		case i == c.Next && c.Staged && source == "" && staged == "":
		default:
			return errPurgeChanged
		}
	}
	for i, d := range m.Directories {
		names, e := doctorRecordNames(ctx, d.Path, 4096, func(string) bool { return true })
		if e != nil {
			return e
		}
		if len(names) != len(expected[i]) {
			return errPurgeChanged
		}
		for _, n := range names {
			if !expected[i][n] {
				return errPurgeChanged
			}
		}
	}
	return nil
}
func optionalDataStamp(path string) (string, error) {
	if _, e := os.Lstat(path); errors.Is(e, os.ErrNotExist) {
		return "", nil
	}
	return privateDataStamp(path)
}

func uninstallPreview(ctx context.Context, s Store, bin, mode, id string) uninstallInventory {
	return previewUninstallPlan(ctx, s, bin, mode, id, false)
}

func previewUninstallPlan(ctx context.Context, s Store, bin, mode, id string, allowPartial bool) uninstallInventory {
	meta := installMetadataDir(bin)
	if _, e := os.Lstat(filepath.Join(meta, purgeManifestFile)); errors.Is(e, os.ErrNotExist) {
		if plan, ok := retainedUninstallPreview(s, bin, mode, id, allowPartial); ok {
			return plan
		}
		return inventoryUninstallPlan(ctx, s, bin, mode, id, allowPartial)
	}
	r, e := loadPurge(meta)
	if e == nil {
		// An explicitly reinstalled image has a new generation. An orphaned
		// terminal journal can no longer authorize work on that installation.
		if p, err := readInstallProvenance(bin); err == nil && p.Generation != r.Manifest.Plan.InstallGeneration {
			return inventoryUninstallPlan(ctx, s, bin, mode, id, allowPartial)
		}
		if r.Cursor.Operation == id && mode == "purge" {
			p := uninstallInventory{uninstallPlan: r.Manifest.Plan, purge: r}
			p.State = "preview"
			for _, root := range r.Manifest.Roots {
				p.stores = append(p.stores, Store{root})
			}
			if r.inspect(ctx, s, bin) != nil {
				p.block("purge_data_changed")
			}
			raw, _ := json.Marshal(r.Cursor)
			p.Digest = digest("resume:" + string(raw))
			return p
		}
	}
	p := inventoryUninstallPlan(ctx, s, bin, mode, id, allowPartial)
	p.block("purge_recovery_required")
	return p
}

// A persisted staged cursor proves we verified the moved inode before unlink.
// If the process dies between unlink and cursor advance, both absent paths can
// then be reconciled. Any unexpected replacement remains untouched.
func (r *purgeRecovery) run(ctx context.Context, s Store, bin string) error {
	meta := installMetadataDir(bin)
	if e := r.inspect(ctx, s, bin); e != nil {
		return e
	}
	for r.Cursor.Next < len(r.Manifest.Items) {
		if e := ctx.Err(); e != nil {
			return e
		}
		i := r.Cursor.Next
		item := r.Manifest.Items[i]
		src, stage := r.paths(i)
		parent := r.Manifest.Directories[item.Directory]
		dir, e := os.Open(parent.Path)
		if e != nil {
			return e
		}
		e = r.removeItem(dir, parent, item, src, stage)
		if closeErr := dir.Close(); e == nil {
			e = closeErr
		}
		if e != nil {
			return e
		}
		r.Cursor.Next++
		r.Cursor.Staged = false
		if e := r.saveCursor(meta); e != nil {
			return e
		}
	}
	return r.inspect(ctx, s, bin)
}

// Walk only names relative to the pinned parent descriptor, including after
// rename. The pathname of a directory may change independently of its inode.
func purgeStampAt(fd int, name string) (string, error) {
	child, e := unix.Openat(fd, name, unix.O_RDONLY|unix.O_CLOEXEC|unix.O_NOFOLLOW|unix.O_NONBLOCK, 0)
	if errors.Is(e, unix.ENOENT) {
		return "", nil
	}
	if e != nil {
		return "", e
	}
	f := os.NewFile(uintptr(child), name)
	defer f.Close()
	info, e := f.Stat()
	if e != nil {
		return "", e
	}
	st := info.Sys().(*syscall.Stat_t)
	if !info.Mode().IsRegular() || info.Mode().Perm()&0077 != 0 || st.Uid != uint32(os.Geteuid()) || st.Nlink != 1 {
		return "", errPurgeChanged
	}
	return fmt.Sprintf("%d:%d:%d:%d", st.Dev, st.Ino, info.Size(), info.ModTime().UnixNano()), nil
}
func (r *purgeRecovery) removeItem(dir *os.File, parent purgeDirectory, item purgeItem, src, stage string) error {
	i, e := dir.Stat()
	if e != nil {
		return e
	}
	st := i.Sys().(*syscall.Stat_t)
	if fmt.Sprintf("%d:%d", st.Dev, st.Ino) != parent.Identity {
		return errPurgeChanged
	}
	source, e := purgeStampAt(int(dir.Fd()), filepath.Base(src))
	if e != nil {
		return e
	}
	staged, e := purgeStampAt(int(dir.Fd()), filepath.Base(stage))
	if e != nil {
		return e
	}
	if source == item.Stamp && staged == "" && !r.Cursor.Staged {
		if e = purgeRename(int(dir.Fd()), filepath.Base(src), filepath.Base(stage)); e != nil {
			return e
		}
		staged, e = purgeStampAt(int(dir.Fd()), filepath.Base(stage))
		if e != nil || staged != item.Stamp {
			// Restore the raced-in entry only if its original name is free.
			_ = purgeRename(int(dir.Fd()), filepath.Base(stage), filepath.Base(src))
			return errPurgeChanged
		}
		source = ""
	}
	if source != "" || staged != "" && staged != item.Stamp || staged == "" && !r.Cursor.Staged {
		return errPurgeChanged
	}
	if !r.Cursor.Staged {
		if e = dir.Sync(); e != nil {
			return e
		}
		r.Cursor.Staged = true
		if e = r.saveCursor(installMetadataDir(r.Manifest.Plan.Binary)); e != nil {
			return e
		}
	}
	if staged != "" {
		if got, e := purgeStampAt(int(dir.Fd()), filepath.Base(stage)); e != nil || got != item.Stamp {
			return errPurgeChanged
		}
		if e = unix.Unlinkat(int(dir.Fd()), filepath.Base(stage), 0); e != nil {
			return e
		}
	}
	return dir.Sync()
}
