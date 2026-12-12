package cli

import (
	"context"
	"encoding/binary"
	"net/netip"
	"os"
	"path/filepath"
	"unsafe"

	"golang.org/x/sys/unix"
)

// FreeBSD sys/sys/user.h: kern.proc.filedesc returns packed kinfo_file
// records with kf_path at byte 368 and variable, 8-byte aligned lengths.
type freeBSDFile []byte

func (f freeBSDFile) kind() uint32 { return binary.NativeEndian.Uint32(f[4:]) }
func (f freeBSDFile) fd() int32    { return int32(binary.NativeEndian.Uint32(f[8:])) }

func (f freeBSDFile) sameVnode(path string) bool {
	var st unix.Stat_t
	return unix.Stat(path, &st) == nil && st.Mode&unix.S_IFMT == unix.S_IFREG && st.Ino != 0 &&
		binary.NativeEndian.Uint64(f[288:]) == st.Dev && binary.NativeEndian.Uint64(f[304:]) == st.Ino
}

// A process may have a very large number of descriptors. Limit the
// kernel response before allocating or traversing records.
func freeBSDFiles(ctx context.Context, pid int, match func(freeBSDFile) bool) bool {
	proc, err := freeBSDProc(pid)
	if err != nil || proc.uid != uint32(os.Geteuid()) {
		return false
	}
	mib := [4]int32{1, 14, 33, int32(pid)} // CTL_KERN, KERN_PROC, KERN_PROC_FILEDESC
	for size := 64 << 10; size <= 4<<20 && ctx.Err() == nil; size *= 2 {
		data := make([]byte, size)
		length := uintptr(size)
		_, _, errno := unix.Syscall6(unix.SYS___SYSCTL, uintptr(unsafe.Pointer(&mib[0])), 4, uintptr(unsafe.Pointer(&data[0])), uintptr(unsafe.Pointer(&length)), 0, 0)
		if errno == unix.ENOMEM {
			continue
		}
		if errno != 0 || length > uintptr(size) {
			return false
		}
		for data = data[:length]; len(data) >= 376; {
			n := int(binary.NativeEndian.Uint32(data))
			if n < 376 || n > 1392 || n > len(data) || n%8 != 0 {
				return false
			}
			if match(data[:n]) {
				return true
			}
			data = data[n:]
		}
		return false
	}
	return false
}

func nativeOpenDatabase(ctx context.Context, pid int, path string) bool {
	return pid > 1 && filepath.IsAbs(path) && freeBSDFiles(ctx, pid, func(f freeBSDFile) bool {
		return f.kind() == 1 && f.fd() >= 0 && f.sameVnode(path)
	})
}

// Only match a reverse pair of connected TCP endpoints in the two
// processes. sockaddr has a one-byte length and family on FreeBSD.
func nativeLoopbackConnection(ctx context.Context, host, server int) bool {
	type pair struct{ local, peer netip.AddrPort }
	endpoint := func(b []byte) netip.AddrPort {
		var addr netip.Addr
		switch {
		case b[0] == unix.SizeofSockaddrInet4 && b[1] == unix.AF_INET:
			addr = netip.AddrFrom4([4]byte(b[4:]))
		case b[0] == unix.SizeofSockaddrInet6 && b[1] == unix.AF_INET6:
			addr = netip.AddrFrom16([16]byte(b[8:])).Unmap()
		}
		return netip.AddrPortFrom(addr, binary.BigEndian.Uint16(b[2:]))
	}
	clients := map[pair]bool{}
	scan := func(pid int, client bool) bool {
		return freeBSDFiles(ctx, pid, func(f freeBSDFile) bool {
			if f.kind() != 2 || binary.NativeEndian.Uint32(f[40:]) != unix.SOCK_STREAM || binary.NativeEndian.Uint32(f[44:]) != unix.IPPROTO_TCP {
				return false
			}
			a, b := endpoint(f[48:]), endpoint(f[176:])
			if !a.Addr().IsLoopback() || !b.Addr().IsLoopback() || a.Port() == 0 || b.Port() == 0 {
				return false
			}
			if client {
				clients[pair{a, b}] = true
				return false
			}
			return clients[pair{b, a}]
		})
	}
	scan(host, true)
	return len(clients) > 0 && scan(server, false)
}
