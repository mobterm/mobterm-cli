package cli

import (
	"bytes"
	"context"
	"encoding/base64"
	"io"
	"net"
	"net/http"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"
)

// Expose a read-only document preview, never a general reverse proxy. Only
// offer loopback TCP listeners owned by this user in this exact project.
// Systems without lsof still support ordinary project file previews.
func workspaceDevPorts(ctx context.Context, dir string) []int {
	home, _ := sessionDirectory("~")
	if dir == home || dir == "/" {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, 1800*time.Millisecond)
	defer cancel()
	raw, _ := commandOutput(ctx, "lsof", "-nP", "-a", "-u", strconv.Itoa(os.Geteuid()), "-iTCP", "-sTCP:LISTEN", "-Fpn")
	byPID := map[string][]int{}
	ids := []string{}
	pid := ""
	for line := range bytes.Lines(raw) {
		key := strings.TrimSpace(string(line))
		if strings.HasPrefix(key, "p") {
			pid = key[1:]
			continue
		}
		if pid == "" || !strings.HasPrefix(key, "n127.0.0.1:") {
			continue
		}
		if num, e := strconv.Atoi(pid); e != nil || num < 2 {
			continue
		}
		port, e := strconv.Atoi(strings.TrimPrefix(key, "n127.0.0.1:"))
		if e != nil || port < 1024 || port > 65535 {
			continue
		}
		if _, ok := byPID[pid]; !ok {
			if len(ids) >= 128 {
				break
			}
			ids = append(ids, pid)
		}
		byPID[pid] = append(byPID[pid], port)
	}
	if len(ids) == 0 {
		return nil
	}
	raw, _ = commandOutput(ctx, "lsof", "-nP", "-a", "-p", strings.Join(ids, ","), "-d", "cwd", "-Fpn")
	var ports []int
	for line := range bytes.Lines(raw) {
		key := strings.TrimSuffix(string(line), "\n")
		if strings.HasPrefix(key, "p") {
			pid = key[1:]
		}
		if key == "n"+dir {
			ports = append(ports, byPID[pid]...)
		}
	}
	slices.Sort(ports)
	return slices.Compact(ports)
}

func workspaceServicePreview(ctx context.Context, dir string, opts workspaceProjectInput) (any, error) {
	if opts.Path != "" || !slices.Contains(workspaceDevPorts(ctx, dir), opts.Port) {
		return nil, errWorkspaceFile
	}
	ctx, cancel := context.WithTimeout(ctx, 4*time.Second)
	defer cancel()
	addr := net.JoinHostPort("127.0.0.1", strconv.Itoa(opts.Port))
	// Connect before rechecking the listener to limit port reuse races.
	conn, err := new(net.Dialer).DialContext(ctx, "tcp4", addr)
	if err != nil {
		return nil, errWorkspaceFile
	}
	defer conn.Close()
	if !slices.Contains(workspaceDevPorts(ctx, dir), opts.Port) {
		return nil, errWorkspaceFile
	}
	tr := &http.Transport{DisableKeepAlives: true, DisableCompression: true, MaxResponseHeaderBytes: 16 << 10,
		DialContext: func(context.Context, string, string) (net.Conn, error) { return conn, nil }}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+addr+"/", nil)
	if err != nil {
		return nil, errWorkspaceFile
	}
	req.Header.Set("Accept", "text/html, text/plain")
	response, err := tr.RoundTrip(req)
	if err != nil {
		return nil, errWorkspaceFile
	}
	defer response.Body.Close()
	kind, _, _ := strings.Cut(response.Header.Get("Content-Type"), ";")
	if response.StatusCode != 200 || (kind != "text/html" && kind != "text/plain") {
		return nil, errWorkspaceFile
	}
	body, err := io.ReadAll(io.LimitReader(response.Body, 1<<20+1))
	if err != nil || len(body) > 1<<20 || opts.Offset > int64(len(body)) {
		return nil, errWorkspaceFile
	}
	version := digest(string(body))
	if opts.Offset > 0 && version != opts.Version {
		return nil, errWorkspaceFile
	}
	chunk := body[opts.Offset:]
	return workspaceProjectResult{MIME: kind, Version: version, Bytes: int64(len(body)), More: len(chunk) > 32<<10, Data: base64.StdEncoding.EncodeToString(chunk[:min(len(chunk), 32<<10)])}, nil
}
