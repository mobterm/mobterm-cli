package cli

import (
	"bufio"
	"context"
	"encoding/binary"
	"fmt"
	"io"
	"net/netip"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

func openCodeTCPPeer(ctx context.Context, pid int, server, client netip.AddrPort) bool {
	// procfs represents address words in host order and ports in network order.
	endpoint := func(a netip.AddrPort) string {
		b := a.Addr().AsSlice()
		for i := 0; i < len(b); i += 4 {
			binary.BigEndian.PutUint32(b[i:], binary.NativeEndian.Uint32(b[i:]))
		}
		return fmt.Sprintf("%X:%04X", b, a.Port())
	}
	base := fmt.Sprintf("/proc/%d", pid)
	protocol := "tcp"
	if server.Addr().Is6() {
		protocol = "tcp6"
	}
	f, err := os.Open(filepath.Join(base, "net", protocol))
	if err != nil {
		return false
	}
	defer f.Close()
	local, remote, uid := endpoint(server), endpoint(client), strconv.Itoa(os.Geteuid())
	scan := bufio.NewScanner(io.LimitReader(f, 4<<20))
	for scan.Scan() && ctx.Err() == nil {
		fields := strings.Fields(scan.Text())
		if len(fields) < 10 || fields[1] != local || fields[2] != remote || fields[3] != "01" || fields[7] != uid {
			continue
		}
		dir := filepath.Join(base, "fd")
		fds, err := os.ReadDir(dir)
		if err != nil {
			return false
		}
		for _, fd := range fds {
			path, err := os.Readlink(filepath.Join(dir, fd.Name()))
			if err == nil && path == "socket:["+fields[9]+"]" {
				return true
			}
		}
	}
	return false
}
