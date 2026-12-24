package cli

import (
	"context"
	"net/netip"
	"os"
	"os/exec"
	"strconv"
	"strings"
)

func openCodeTCPPeer(ctx context.Context, pid int, server, client netip.AddrPort) bool {
	budget := 128 << 10
	cmd := exec.CommandContext(ctx, "/usr/sbin/lsof", "-nP", "-a", "-u", strconv.Itoa(os.Geteuid()), "-p", strconv.Itoa(pid), "-iTCP", "-sTCP:ESTABLISHED", "-Fpn")
	cmd.Env = []string{"PATH=/usr/bin:/bin", "HOME=/", "LC_ALL=C"}
	b, err := probeCommand(cmd, &budget)
	return err == nil && strings.HasPrefix(string(b), "p"+strconv.Itoa(pid)+"\n") && strings.Contains(string(b), "\nn"+server.String()+"->"+client.String()+"\n")
}
