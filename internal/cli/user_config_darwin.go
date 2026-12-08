package cli

import (
	"bytes"
	"encoding/binary"
	"errors"
	"syscall"
	"unsafe"

	"golang.org/x/sys/unix"
)

// Darwin ACLs are extended security attributes, separate from listxattr.
// Request their packed kauth_filesec using the file descriptor exclusively.
func configFileSecurity(fd int) ([]byte, error) {
	attr := unix.Attrlist{Bitmapcount: unix.ATTR_BIT_MAP_COUNT, Commonattr: unix.ATTR_CMN_EXTENDED_SECURITY}
	// Darwin allows up to 128 ACEs, each 24 bytes, plus the filesec header.
	buf := make([]byte, 4096)
	_, _, errno := syscall.Syscall6(unix.SYS_FGETATTRLIST, uintptr(fd), uintptr(unsafe.Pointer(&attr)), uintptr(unsafe.Pointer(&buf[0])), uintptr(len(buf)), 0, 0)
	if errno != 0 {
		return nil, errno
	}
	length := int(binary.NativeEndian.Uint32(buf))
	if length < 12 || length > len(buf) {
		return nil, errors.New("invalid extended security attributes")
	}
	start := 4 + int(int32(binary.NativeEndian.Uint32(buf[4:])))
	size := int(binary.NativeEndian.Uint32(buf[8:]))
	if size == 0 {
		return nil, nil
	}
	if start < 12 || start+size > length || size < 44 {
		return nil, errors.New("invalid file ACL")
	}
	return buf[start : start+size], nil
}

func userConfigLinkParent(path string) error {
	fd, err := unix.Open(path, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return err
	}
	defer unix.Close(fd)
	return userConfigDirPermissions(fd)
}

func userConfigPrivateStage(fd int) error   { return checkConfigDirACL(fd, true) }
func userConfigDirPermissions(fd int) error { return checkConfigDirACL(fd, false) }
func checkConfigDirACL(fd int, private bool) error {
	acl, err := configFileSecurity(fd)
	if err != nil || len(acl) == 0 {
		return err
	}
	count := binary.NativeEndian.Uint32(acl[36:])
	if count == ^uint32(0) {
		return nil
	}
	if count > 128 || len(acl) < 44+int(count)*24 {
		return errors.New("invalid directory ACL")
	}
	for i := 0; i < int(count); i++ {
		ace := acl[44+i*24:]
		flags, rights := binary.NativeEndian.Uint32(ace[16:]), binary.NativeEndian.Uint32(ace[20:])
		// KAUTH_ACE_PERMIT; creation/removal and security-changing rights.
		if flags&0xf == 1 && (private || rights&((1<<2)|(1<<4)|(1<<5)|(1<<6)|(1<<8)|(1<<10)|(1<<12)|(1<<13)|(1<<21)|(1<<23)) != 0) {
			return errors.New("cannot verify exclusive directory entries with a writable directory ACL")
		}
	}
	return nil
}

func preserveConfigPlatformAttributes(src, dst int) error {
	var before, after unix.Stat_t
	if err := unix.Fstat(src, &before); err != nil {
		return err
	}
	if err := unix.Fstat(dst, &after); err != nil {
		return err
	}
	if before.Flags != after.Flags {
		// Hidden and nodump are file metadata and can be applied to a private
		// temporary file. Other flags may change the meaning of its contents
		// or forbid its eventual replacement.
		if (before.Flags^after.Flags)&^(uint32(unix.UF_HIDDEN|unix.UF_NODUMP)) != 0 {
			return errors.New("file has non-inherited filesystem flags")
		}
		if err := unix.Fchflags(dst, int(before.Flags)); err != nil {
			return err
		}
		if err := unix.Fstat(dst, &after); err != nil || before.Flags != after.Flags {
			return errors.New("replacement file flags differ")
		}
	}
	a, err := configFileSecurity(src)
	if err != nil {
		return err
	}
	b, err := configFileSecurity(dst)
	if err != nil {
		return err
	}
	if !bytes.Equal(a, b) {
		// The kernel accepts an attrreference followed by the original
		// kauth_filesec payload. Only the unpublished temporary inode is set.
		attr := unix.Attrlist{Bitmapcount: unix.ATTR_BIT_MAP_COUNT, Commonattr: unix.ATTR_CMN_EXTENDED_SECURITY}
		buf := make([]byte, 8+len(a))
		binary.NativeEndian.PutUint32(buf, 8)
		binary.NativeEndian.PutUint32(buf[4:], uint32(len(a)))
		copy(buf[8:], a)
		_, _, errno := syscall.Syscall6(unix.SYS_FSETATTRLIST, uintptr(dst), uintptr(unsafe.Pointer(&attr)), uintptr(unsafe.Pointer(&buf[0])), uintptr(len(buf)), 0, 0)
		if errno != 0 {
			return errno
		}
		b, err = configFileSecurity(dst)
		if err != nil || !bytes.Equal(a, b) {
			return errors.New("replacement would change the file ACL")
		}
	}
	return nil
}
