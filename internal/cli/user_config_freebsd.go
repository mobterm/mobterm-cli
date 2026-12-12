package cli

import (
	"errors"
	"os"
	"unsafe"

	"golang.org/x/sys/unix"
)

// FreeBSD extattr_list_fd returns one-byte length prefixed names without
// their namespace. ACLs are handled separately through the descriptor API.
func configXattrNames(fd int) ([]string, error) {
	const ns = unix.EXTATTR_NAMESPACE_USER
	data := make([]byte, 64*1024)
	n, err := unix.FlistxattrNS(fd, ns, data)
	if err != nil {
		return nil, err
	}
	if n >= len(data) {
		return nil, errors.New("extended attribute list exceeds copy limit")
	}
	var names []string
	for data = data[:n]; len(data) > 0; {
		size := int(data[0])
		if size == 0 || size >= len(data) {
			return nil, errors.New("invalid extended attribute name")
		}
		names = append(names, "user."+string(data[1:size+1]))
		data = data[size+1:]
	}
	return names, nil
}

// sys/sys/acl.h. __acl_get_fd requires the caller to initialize acl_maxcnt.
type freeBSDACL struct {
	Max, Count uint32
	_          [4]int32
	Entries    [254]struct {
		Tag, ID, Perm uint32
		Type, Flags   uint16
	}
}

const (
	aclAccess = 2
	aclNFS4   = 4
)

func configACL(fd int) (*freeBSDACL, int, error) {
	// _PC_ACL_NFS4 and _PC_ACL_EXTENDED in sys/sys/unistd.h.
	for _, c := range []struct{ key, kind int }{{64, aclNFS4}, {59, aclAccess}} {
		supported, err := unix.Fpathconf(fd, c.key)
		if err != nil {
			return nil, 0, err
		}
		if supported != 1 {
			continue
		}
		acl := &freeBSDACL{Max: 254}
		_, _, e := unix.Syscall(unix.SYS___ACL_GET_FD, uintptr(fd), uintptr(c.kind), uintptr(unsafe.Pointer(acl)))
		if e != 0 {
			return nil, 0, e
		}
		if acl.Count > 254 || acl.Max != 254 {
			return nil, 0, errors.New("invalid configuration ACL")
		}
		return acl, c.kind, nil
	}
	return nil, 0, nil
}

func userConfigLinkParent(path string) error {
	fd, err := unix.Open(path, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return err
	}
	defer unix.Close(fd)
	return userConfigDirPermissions(fd)
}

func userConfigPrivateStage(fd int) error   { return checkFreeBSDDir(fd, true) }
func userConfigDirPermissions(fd int) error { return checkFreeBSDDir(fd, false) }

func checkFreeBSDDir(fd int, private bool) error {
	var st unix.Stat_t
	if err := unix.Fstat(fd, &st); err != nil {
		return err
	}
	if private && (st.Uid != uint32(os.Geteuid()) || st.Mode&0077 != 0) {
		return errors.New("staging directory is not private")
	}
	acl, kind, err := configACL(fd)
	if err != nil || kind != aclNFS4 {
		// POSIX.1e grants are covered by the group mode mask.
		return err
	}
	const (
		owner       = 1
		user        = 2
		allow       = 0x100
		inheritOnly = 0x8
		create      = 0x10 | 0x20
		remove      = 0x100 | 0x800
		control     = 0x400 | 0x2000 | 0x4000
		traverse    = 0x1 | 0x8
	)
	mask := uint32(create | remove | control)
	if private {
		mask |= traverse
	} else if st.Mode&unix.S_ISVTX != 0 {
		// Sticky public parents (e.g. /tmp) allow creating new
		// children but protect existing entries owned by this account.
		mask = control
	}
	for _, e := range acl.Entries[:acl.Count] {
		if e.Type != allow || e.Flags&inheritOnly != 0 || e.Tag == owner || e.Tag == user && (e.ID == 0 || e.ID == uint32(os.Geteuid())) {
			continue
		}
		if e.Perm&mask != 0 {
			return errors.New("external directory ACL grant")
		}
	}
	return nil
}

func preserveConfigPlatformAttributes(src, dst int) error {
	var a, b unix.Stat_t
	if err := unix.Fstat(src, &a); err != nil {
		return err
	}
	if err := unix.Fstat(dst, &b); err != nil {
		return err
	}
	if a.Flags != b.Flags {
		const nodump = 1
		if (a.Flags^b.Flags)&^uint32(nodump) != 0 {
			return errors.New("file has non-inherited filesystem flags")
		}
		if err := unix.Fchflags(dst, int(a.Flags)); err != nil {
			return err
		}
	}
	acl, kind, err := configACL(src)
	if err != nil || acl == nil {
		return err
	}
	got, targetKind, err := configACL(dst)
	if err != nil || targetKind != kind {
		return errors.New("cannot verify replacement ACL")
	}
	if *acl == *got {
		return nil
	}
	_, _, e := unix.Syscall(unix.SYS___ACL_SET_FD, uintptr(dst), uintptr(kind), uintptr(unsafe.Pointer(acl)))
	if e != 0 {
		return e
	}
	got, targetKind, err = configACL(dst)
	if err != nil || kind != targetKind || *acl != *got {
		return errors.New("replacement file ACL differs")
	}
	return nil
}
