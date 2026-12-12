package cli

import (
	"unsafe"

	"golang.org/x/sys/unix"
)

// FreeBSD 13+ funlinkat removes a name only if it still refers to the
// open vnode. The journal checkpoint can therefore pin the original
// name without introducing an intermediate hard link or a clobber race.
const purgeInPlace = true

func stagePurgeItem(fd int, from, to, stamp string, checkpoint bool) (string, error) {
	if extra, err := purgeStampAt(fd, to); err != nil || extra != "" {
		return "", errPurgeChanged
	}
	got, err := purgeStampAt(fd, from)
	if err != nil {
		return "", err
	}
	if got == "" && checkpoint {
		return "", nil
	}
	if got != stamp {
		return "", errPurgeChanged
	}
	return from, nil
}

func unlinkPurgeItem(fd int, name, stamp string) error {
	f, got, err := openPurgeItem(fd, name)
	if err != nil || f == nil {
		return errPurgeChanged
	}
	defer f.Close()
	if got != stamp {
		return errPurgeChanged
	}
	path, err := unix.BytePtrFromString(name)
	if err != nil {
		return err
	}
	const sysFunlinkat = 568 // sys/sys/syscall.h, missing in x/sys/unix.
	_, _, errno := unix.Syscall6(sysFunlinkat, uintptr(fd), uintptr(unsafe.Pointer(path)), f.Fd(), 0, 0, 0)
	if errno != 0 {
		return errno
	}
	return nil
}
