package cli

import (
	"syscall"
	"unsafe"

	"golang.org/x/sys/unix"
)

func localRuntimeMachineID() string {
	var id [16]byte
	timeout := syscall.Timespec{Nsec: 100000000}
	_, _, errno := syscall.Syscall(unix.SYS_GETHOSTUUID, uintptr(unsafe.Pointer(&id[0])), uintptr(unsafe.Pointer(&timeout)), 0)
	if errno != 0 || id == [16]byte{} {
		return ""
	}
	return string(id[:])
}
