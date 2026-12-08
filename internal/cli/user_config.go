package cli

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"golang.org/x/sys/unix"
)

// A journal records the target selected while reading the logical Agent path.
// Replacing the file changes its inode, so after-state recovery checks the route
// and contents, while a before-state write also requires the original generation.
type userConfigIdentity struct {
	Target    string `json:"target"`
	Directory string `json:"directory"`
	Links     string `json:"links,omitempty"`
	File      string `json:"file,omitempty"`
}

func userConfigRoute(path string, maintenance bool) (userConfigIdentity, error) {
	var identity userConfigIdentity
	if !filepath.IsAbs(path) {
		return identity, errors.New("agent configuration path must be absolute")
	}
	parts := strings.Split(path, "/")
	current := "/"
	redirectable := false
	var links, ancestors []string
	for len(parts) != 0 {
		part := parts[0]
		parts = parts[1:]
		switch part {
		case "", ".":
			continue
		case "..":
			current = filepath.Dir(current)
			continue
		}
		parent := current
		current = filepath.Join(parent, part)
		var st unix.Stat_t
		err := unix.Lstat(current, &st)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return identity, err
		}
		if maintenance {
			var dir unix.Stat_t
			if err = unix.Lstat(parent, &dir); err != nil {
				return identity, err
			}
			ancestors = append(ancestors, parent)
			trustedOwner := st.Uid == 0 || st.Uid == uint32(os.Geteuid())
			protectedEntry := dir.Mode&0022 == 0 || dir.Mode&unix.S_ISVTX != 0 && trustedOwner
			redirectable = redirectable || !(dir.Uid == 0 || dir.Uid == uint32(os.Geteuid())) || !protectedEntry
		}
		if st.Mode&unix.S_IFMT != unix.S_IFLNK {
			continue
		}
		if len(links) >= 40 {
			return identity, errors.New("too many configuration links")
		}
		if maintenance && (redirectable || st.Uid != 0 && st.Uid != uint32(os.Geteuid())) {
			return identity, errors.New("configuration link can be redirected by another account")
		}
		if _, err := os.Stat(current); err != nil {
			if errors.Is(err, os.ErrNotExist) {
				return identity, errors.New("configuration link has no target")
			}
			return identity, err
		}
		if maintenance {
			for _, ancestor := range ancestors {
				if err := userConfigLinkParent(ancestor); err != nil {
					return identity, err
				}
			}
			ancestors = nil
		}
		target, err := os.Readlink(current)
		if err != nil {
			return identity, err
		}
		links = append(links, userConfigGeneration(st)+":"+target)
		current = parent
		if filepath.IsAbs(target) {
			current = "/"
		}
		parts = append(strings.Split(target, "/"), parts...)
	}
	identity.Target = current
	if len(links) > 0 {
		identity.Links = digest(strings.Join(links, "\x00"))
	}
	var parent unix.Stat_t
	if err := unix.Stat(filepath.Dir(current), &parent); err == nil {
		identity.Directory = fmt.Sprintf("%d.%d", parent.Dev, parent.Ino)
	} else if !errors.Is(err, os.ErrNotExist) {
		return identity, err
	}
	return identity, nil
}

func userConfigTarget(path string, maintenance bool) (string, error) {
	route, err := userConfigRoute(path, maintenance)
	return route.Target, err
}
func sameUserConfigPath(a, b string) bool {
	if a == b {
		return true
	}
	x, err := userConfigTarget(a, false)
	if err != nil {
		return false
	}
	y, err := userConfigTarget(b, false)
	return err == nil && x == y
}

func readUserConfig(path string) ([]byte, hookFileChange, error) {
	route, err := userConfigRoute(path, false)
	if err != nil {
		return nil, hookFileChange{}, err
	}
	file := hookFileChange{Path: path, Identity: &route, Mode: 0600}
	var entry unix.Stat_t
	err = unix.Lstat(route.Target, &entry)
	var data []byte
	if err == nil {
		if entry.Mode&unix.S_IFMT != unix.S_IFREG {
			return nil, file, diagnosticError("unsafe_file_type", errors.New("configuration is not a regular file"))
		}
		f, err := os.OpenFile(route.Target, os.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK, 0)
		if err != nil {
			return nil, file, err
		}

		defer f.Close()
		var st unix.Stat_t
		if err = unix.Fstat(int(f.Fd()), &st); err != nil {
			return nil, file, err
		}
		if st.Mode&unix.S_IFMT != unix.S_IFREG || st.Dev != entry.Dev || st.Ino != entry.Ino {
			return nil, file, diagnosticError("unsafe_file_type", errors.New("configuration entry changed before opening"))
		}
		data, err = io.ReadAll(io.LimitReader(f, 2*1024*1024+1))
		if err != nil {
			return nil, file, err
		}
		if len(data) > 2*1024*1024 {
			return nil, file, diagnosticError("config_too_large", errors.New("configuration exceeds size limit"))
		}
		route.File = userConfigGeneration(st)
		file.Mode = uint32(st.Mode & 0777)
		file.BeforeExists, file.AfterExists = true, true
		var now unix.Stat_t
		if err = unix.Lstat(route.Target, &now); err != nil || userConfigGeneration(now) != route.File {
			return nil, file, errors.New("configuration changed during read")
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, file, err
	}
	if route.Links != "" {
		current, e := userConfigRoute(path, false)
		if e != nil || !sameConfigRoute(&route, &current) {
			return nil, file, errors.New("configuration link changed during read")
		}
	}
	file.After = data
	file.BeforeSHA = digest(string(data))
	file.AfterSHA = file.BeforeSHA
	return data, file, nil
}

func userConfigGeneration(st unix.Stat_t) string {
	return fmt.Sprintf("%d.%d.%d.%d", st.Dev, st.Ino, st.Ctim.Sec, st.Ctim.Nsec)
}

// Open every physical directory without following links. The final descriptor
// anchors temporary creation and publication even if an ancestor is renamed.
func openUserConfigDir(target string, create bool) (*os.File, error) {
	fd, err := unix.Open("/", unix.O_DIRECTORY|unix.O_RDONLY|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, err
	}
	for _, part := range strings.Split(filepath.Dir(target), "/") {
		if part == "" {
			continue
		}
		flags := unix.O_DIRECTORY | unix.O_RDONLY | unix.O_NOFOLLOW | unix.O_CLOEXEC
		next, e := unix.Openat(fd, part, flags, 0)
		if errors.Is(e, unix.ENOENT) && create {
			if e = unix.Mkdirat(fd, part, 0700); e == nil || errors.Is(e, unix.EEXIST) {
				next, e = unix.Openat(fd, part, flags, 0)
			}
		}
		unix.Close(fd)
		if e != nil {
			return nil, e
		}
		fd = next
	}
	return os.NewFile(uintptr(fd), filepath.Dir(target)), nil
}

func lockUserConfig(ctx context.Context, path string) (func(), error) {
	target, err := userConfigTarget(path, true)
	if err != nil {
		return nil, err
	}
	return lockUserConfigTarget(ctx, path, target)
}

func lockUserConfigTarget(ctx context.Context, path, target string) (func(), error) {
	current, err := userConfigTarget(path, true)
	if err != nil || current != target {
		return nil, errors.New("configuration target changed before locking")
	}
	selected, err := userConfigTarget(path, true)
	if err != nil {
		return nil, err
	}
	if selected != target {
		return nil, errors.New("configuration target changed before locking")
	}
	dir, err := openUserConfigDir(target, true)
	if err != nil {
		return nil, err
	}
	defer dir.Close()
	fd, err := unix.Openat(int(dir.Fd()), filepath.Base(target)+".mobterm-lock", unix.O_RDWR|unix.O_CREAT|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, 0600)
	if err != nil {
		return nil, err
	}
	f := os.NewFile(uintptr(fd), target+".mobterm-lock")
	var held unix.Stat_t
	err = unix.Fstat(fd, &held)
	if err == nil && (held.Mode&unix.S_IFMT != unix.S_IFREG || held.Nlink != 1) {
		err = errors.New("configuration lock must be a single regular file")
	}
	if err == nil {
		err = waitFlock(ctx, f, unix.LOCK_EX, 20*time.Millisecond)
	}
	current, e := userConfigTarget(path, true)
	var visible unix.Stat_t
	if err == nil && (e != nil || current != target || unix.Lstat(target+".mobterm-lock", &visible) != nil || visible.Dev != held.Dev || visible.Ino != held.Ino) {
		err = errors.New("configuration target changed while locking")
	}
	if err != nil {
		f.Close()
		return nil, err
	}
	return func() { f.Close() }, nil
}

func sameConfigRoute(a, b *userConfigIdentity) bool {
	return a != nil && b != nil && a.Target == b.Target && a.Directory == b.Directory && a.Links == b.Links
}

// Legacy journals never followed user links and carry no target identity.
func legacyConfigRoute(path string) error {
	if err := nativeRealParents(path); err != nil {
		return err
	}
	info, err := os.Lstat(path)
	if err == nil && info.Mode()&os.ModeSymlink != 0 {
		return errors.New("legacy hook journal cannot establish the configuration link target")
	}
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return err
}

// Only mutation needs these checks. Reading a regular file, including through
// a shared directory, does not imply authority to rename its directory entry.
func publishUserConfig(change hookFileChange, preflight bool) error {
	route, err := userConfigRoute(change.Path, true)
	if err != nil {
		return err
	}
	if !sameConfigRoute(change.Identity, &route) {
		return errors.New("configuration target changed before write")
	}
	dir, err := openUserConfigDir(route.Target, false)
	if err != nil {
		return err
	}
	defer dir.Close()
	dfd := int(dir.Fd())
	var parent unix.Stat_t
	if err = unix.Fstat(dfd, &parent); err != nil {
		return err
	}
	if route.Directory != fmt.Sprintf("%d.%d", parent.Dev, parent.Ino) {
		return errors.New("configuration directory changed before write")
	}
	if parent.Uid != 0 && parent.Uid != uint32(os.Geteuid()) || parent.Mode&0022 != 0 && parent.Mode&unix.S_ISVTX == 0 {
		return errors.New("cannot safely replace a configuration entry in a directory writable by another account")
	}
	if err = userConfigDirPermissions(dfd); err != nil {
		return err
	}
	base := filepath.Base(route.Target)
	var orig *os.File
	var st unix.Stat_t
	if change.BeforeExists {
		fd, e := unix.Openat(dfd, base, unix.O_RDWR|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
		if e != nil {
			return e
		}
		orig = os.NewFile(uintptr(fd), route.Target)
		defer orig.Close()
		if err = unix.Fstat(fd, &st); err != nil {
			return err
		}
		if st.Mode&unix.S_IFMT != unix.S_IFREG || userConfigGeneration(st) != change.Identity.File {
			return errors.New("configuration changed before write")
		}
		if st.Nlink != 1 || st.Mode&07000 != 0 {
			return errors.New("cannot preserve configuration hard links or special mode during replacement")
		}
		if parent.Mode&0022 != 0 && st.Uid != uint32(os.Geteuid()) && st.Uid != 0 {
			return errors.New("another account can replace the configuration in this sticky directory")
		}
	}
	verify := func() error {
		current, e := userConfigRoute(change.Path, true)
		if e != nil || !sameConfigRoute(change.Identity, &current) {
			return errors.New("configuration route changed during write")
		}
		var currentStat unix.Stat_t
		e = unix.Fstatat(dfd, base, &currentStat, unix.AT_SYMLINK_NOFOLLOW)
		if change.BeforeExists && e == nil && userConfigGeneration(currentStat) == change.Identity.File {
			// Some filesystems have coarse timestamps. Revalidate the bounded
			// preimage through the same handle used to authorize replacement.
			data, readErr := io.ReadAll(io.NewSectionReader(orig, 0, 2*1024*1024+1))
			if readErr != nil {
				return readErr
			}
			if digest(string(data)) == change.BeforeSHA {
				return nil
			}
		}
		if !change.BeforeExists && errors.Is(e, os.ErrNotExist) {
			return nil
		}
		return errors.New("configuration changed during write")
	}
	if !change.AfterExists {
		if err = verify(); err != nil {
			return err
		}
		if preflight {
			return nil
		}
		if err = unix.Unlinkat(dfd, base, 0); err != nil {
			return err
		}
		return dir.Sync()
	}
	// Configure replacement metadata inside a private staging directory. A
	// deliberately group-writable destination must not expose unfinished bytes.
	stageName := ".mobterm-write-" + randomID()
	if err = unix.Mkdirat(dfd, stageName, 0700); err != nil {
		return err
	}
	defer unix.Unlinkat(dfd, stageName, unix.AT_REMOVEDIR)
	sfd, err := unix.Openat(dfd, stageName, unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_RDONLY|unix.O_CLOEXEC, 0)
	if err != nil {
		return err
	}
	defer unix.Close(sfd)
	if err = userConfigPrivateStage(sfd); err != nil {
		return err
	}
	const tempName = "config"
	fd, err := unix.Openat(sfd, tempName, unix.O_RDWR|unix.O_CREAT|unix.O_EXCL|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0600)
	if err != nil {
		return err
	}
	temp := os.NewFile(uintptr(fd), tempName)
	defer temp.Close()
	defer unix.Unlinkat(sfd, tempName, 0)
	if !preflight {
		if _, err = temp.Write(change.After); err != nil {
			return err
		}
	}
	if orig != nil {
		if err = copyUserConfigAttributes(orig, temp, st); err != nil {
			return fmt.Errorf("cannot preserve configuration attributes: %w", err)
		}
	} else if err = temp.Chmod(0600); err != nil {
		return err
	}
	if preflight {
		return verify()
	}
	if err = temp.Sync(); err != nil {
		return err
	}
	if err = verify(); err != nil {
		return err
	}
	if change.BeforeExists {
		err = unix.Renameat(sfd, tempName, dfd, base)
	} else {
		// A file created by another editor between verification and commit
		// must survive. Linkat is an atomic create-if-absent on both systems.
		err = unix.Linkat(sfd, tempName, dfd, base, 0)
	}
	if err != nil {
		return err
	}
	return dir.Sync()
}

func copyUserConfigAttributes(source, dest *os.File, st unix.Stat_t) error {
	sfd, dfd := int(source.Fd()), int(dest.Fd())
	var dst unix.Stat_t
	if err := unix.Fstat(dfd, &dst); err != nil {
		return err
	}
	if dst.Uid != st.Uid || dst.Gid != st.Gid {
		if err := dest.Chown(int(st.Uid), int(st.Gid)); err != nil {
			return err
		}
	}
	if err := dest.Chmod(os.FileMode(st.Mode & 0777)); err != nil {
		return err
	}
	if err := preserveConfigPlatformAttributes(sfd, dfd); err != nil {
		return err
	}
	// Preserve visible xattrs, including Linux access ACLs. Unknown protected
	// namespaces cannot be silently lost or granted to replacement content.
	names := make([]byte, 64*1024)
	n, err := unix.Flistxattr(sfd, names)
	if errors.Is(err, unix.ENOTSUP) {
		return nil
	}
	if err != nil {
		return err
	}
	values := map[string][]byte{}
	totalSize := 0
	for _, name := range strings.Split(string(names[:n]), "\x00") {
		if name == "" {
			continue
		}
		size, e := unix.Fgetxattr(sfd, name, nil)
		if e != nil {
			return e
		}
		totalSize += size
		if totalSize > 2*1024*1024 {
			return errors.New("extended attribute exceeds copy limit")
		}
		value := make([]byte, size)
		n, e := unix.Fgetxattr(sfd, name, value)
		if e != nil || n != size {
			return errors.New("extended attribute changed while copying")
		}
		values[name] = value
	}
	n, err = unix.Flistxattr(dfd, names)
	if err != nil {
		return err
	}
	for _, name := range strings.Split(string(names[:n]), "\x00") {
		if name == "" {
			continue
		}
		if _, ok := values[name]; !ok {
			return errors.New("replacement inherits different extended attributes")
		}
	}
	for name, value := range values {
		got := make([]byte, len(value)+1)
		n, e := unix.Fgetxattr(dfd, name, got)
		if e == nil && bytes.Equal(got[:n], value) {
			continue
		}
		if strings.HasPrefix(name, "security.") || strings.HasPrefix(name, "trusted.") {
			return errors.New("cannot transfer privileged extended attribute")
		}
		if e = unix.Fsetxattr(dfd, name, value, 0); e != nil {
			return e
		}
	}
	if err = unix.Fstat(dfd, &dst); err != nil {
		return err
	}
	if dst.Mode&07777 != st.Mode&07777 || dst.Uid != st.Uid || dst.Gid != st.Gid {
		return errors.New("replacement file permissions differ")
	}
	return nil
}
