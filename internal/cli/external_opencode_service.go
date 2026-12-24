package cli

import (
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

// The running OpenCode service publishes a private discovery record. Its
// configuration file, the CLI's auto-start commands and remote URLs are
// deliberately outside this observer's discovery scope.
type openCodeRegistration struct {
	PID                        int
	URL, ID, Version, Password string
}

func openCodeServiceRecord() (openCodeRegistration, bool) {
	root := os.Getenv("XDG_STATE_HOME")
	if root == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return openCodeRegistration{}, false
		}
		root = filepath.Join(home, ".local", "state")
	}
	if !filepath.IsAbs(root) || filepath.Clean(root) != root {
		return openCodeRegistration{}, false
	}
	dir := filepath.Join(root, "opencode")
	info, err := os.Lstat(dir)
	if err != nil || !info.IsDir() || info.Mode().Perm()&0022 != 0 || info.Sys().(*syscall.Stat_t).Uid != uint32(os.Geteuid()) {
		return openCodeRegistration{}, false
	}
	f, err := os.OpenFile(filepath.Join(dir, "service.json"), os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return openCodeRegistration{}, false
	}
	defer f.Close()
	info, err = f.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm()&0077 != 0 || info.Size() > 16<<10 {
		return openCodeRegistration{}, false
	}
	st := info.Sys().(*syscall.Stat_t)
	if st.Uid != uint32(os.Geteuid()) || st.Nlink != 1 {
		return openCodeRegistration{}, false
	}
	raw, err := io.ReadAll(io.LimitReader(f, (16<<10)+1))
	var record openCodeRegistration
	if err != nil || len(raw) > 16<<10 || json.Unmarshal(raw, &record) != nil || record.PID <= 1 ||
		!runtimeVersionSupported("opencode", record.Version) || !nativeInteractionID(record.Password) {
		return openCodeRegistration{}, false
	}
	// A canonical literal address also excludes userinfo, proxies, fragments,
	// path prefixes, DNS resolution and arbitrary hosts.
	record.URL = strings.TrimSuffix(record.URL, "/")
	addr, err := netip.ParseAddrPort(strings.TrimPrefix(record.URL, "http://"))
	if err != nil || !addr.Addr().IsLoopback() || addr.Addr().Zone() != "" || addr.Port() == 0 || record.URL != "http://"+addr.String() {
		return openCodeRegistration{}, false
	}
	return record, true
}

type openCodeService struct {
	ctx                    context.Context
	record                 openCodeRegistration
	birth, storage, fileID string
	client                 *http.Client
}

func (c *openCodeService) current() bool {
	if c.ctx.Err() != nil {
		return false
	}
	record, ok := openCodeServiceRecord()
	if !ok || record != c.record || workspaceFileIdentity(c.storage) != c.fileID {
		return false
	}
	birth, err := processIdentity(record.PID)
	return err == nil && birth == c.birth
}

// Check the accepted socket in this exact process before net/http can send
// Authorization. The SSE connection might still be open, so a match against
// ANY connection with the server would not prove this second peer.
func (c *openCodeService) dial(ctx context.Context, network, address string) (net.Conn, error) {
	if network != "tcp" || "http://"+address != c.record.URL {
		return nil, errProviderTarget
	}
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	conn, err := new(net.Dialer).DialContext(ctx, network, address)
	if err != nil {
		return nil, errProviderUnavailable
	}
	pid := c.record.PID
	_, imageErr := classicProcessImage(ctx, pid, func(path string) bool {
		name := filepath.Base(path)
		return name == "opencode" || name == "opencode2"
	})
	if imageErr == nil && nativeOpenDatabase(ctx, pid, c.storage) {
		// connect(2) may finish before the server has called accept(2).
		server, client := conn.RemoteAddr().(*net.TCPAddr).AddrPort(), conn.LocalAddr().(*net.TCPAddr).AddrPort()
		for _, delay := range []time.Duration{0, 10 * time.Millisecond, 50 * time.Millisecond} {
			if delay > 0 {
				select {
				case <-ctx.Done():
					conn.Close()
					return nil, errProviderUnavailable
				case <-time.After(delay):
				}
			}
			if openCodeTCPPeer(ctx, pid, server, client) && c.current() {
				return conn, nil
			}
		}
	}
	conn.Close()
	return nil, errProviderTarget
}

func (c *openCodeService) get(ctx context.Context, path, accept string) (io.ReadCloser, error) {
	if !c.current() {
		return nil, errProviderChanged
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.record.URL+path, nil)
	if err != nil {
		return nil, errProviderTarget
	}
	req.SetBasicAuth("opencode", c.record.Password)
	req.Header.Set("Accept", accept)
	res, err := c.client.Do(req)
	if err != nil {
		return nil, errProviderUnavailable
	}
	media, _, _ := strings.Cut(res.Header.Get("Content-Type"), ";")
	if res.StatusCode != http.StatusOK || !strings.EqualFold(strings.TrimSpace(media), accept) {
		res.Body.Close()
		return nil, errProviderUnavailable
	}
	return res.Body, nil
}

func (c *openCodeService) read(ctx context.Context, path string, out any) bool {
	ctx, cancel := context.WithTimeout(ctx, 4*time.Second)
	defer cancel()
	body, err := c.get(ctx, path, "application/json")
	if err != nil {
		return false
	}
	defer body.Close()
	raw, err := io.ReadAll(io.LimitReader(body, (2<<20)+1))
	return err == nil && len(raw) <= 2<<20 && json.Unmarshal(raw, out) == nil && c.current()
}

func openCodeConnect(ctx context.Context) *openCodeService {
	record, ok := openCodeServiceRecord()
	if !ok {
		return nil
	}
	path := workspaceOpenCodeDB()
	birth, err := processIdentity(record.PID)
	if err != nil || path == "" {
		return nil
	}
	c := &openCodeService{ctx: ctx, record: record, birth: birth, storage: path, fileID: workspaceFileIdentity(path)}
	if c.fileID == "" {
		return nil
	}
	c.client = &http.Client{
		Transport:     &http.Transport{DialContext: c.dial, DisableCompression: true, ResponseHeaderTimeout: 5 * time.Second, IdleConnTimeout: 15 * time.Second, MaxConnsPerHost: 6, MaxResponseHeaderBytes: 32 << 10},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	var info struct {
		PID     int
		Version string
	}
	if !c.read(ctx, "/api/info", &info) || info.PID != record.PID || info.Version != record.Version {
		c.client.CloseIdleConnections()
		return nil
	}
	return c
}
