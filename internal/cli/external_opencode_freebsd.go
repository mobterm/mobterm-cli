package cli

import (
	"context"
	"encoding/binary"
	"net/netip"

	"golang.org/x/sys/unix"
)

func openCodeTCPPeer(ctx context.Context, pid int, server, client netip.AddrPort) bool {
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
	return freeBSDFiles(ctx, pid, func(f freeBSDFile) bool {
		return f.kind() == 2 && f.fd() >= 0 && binary.NativeEndian.Uint32(f[40:]) == unix.SOCK_STREAM &&
			binary.NativeEndian.Uint32(f[44:]) == unix.IPPROTO_TCP && endpoint(f[48:]) == server && endpoint(f[176:]) == client
	})
}
