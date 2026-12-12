package cli

import (
	"errors"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

func TestFreeBSDProcessClockStep(t *testing.T) {
	bootID := []byte("first-kernel-id1")
	boot := unix.Timeval{Sec: 100, Usec: 950000}
	p := freeBSDProcess{startSec: 103, startUsec: 50000}
	first, err := freeBSDProcessIdentity(bootID, boot, 41, p)
	if err != nil {
		t.Fatal(err)
	}
	// Same uptime (2.1 s), after a step that also crosses a second.
	boot = unix.Timeval{Sec: 141, Usec: 150000}
	p.startSec, p.startUsec = 143, 250000
	if current, err := freeBSDProcessIdentity(bootID, boot, 41, p); err != nil || first != current {
		t.Fatal("clock step changed process identity", err)
	}
	reboot, _ := freeBSDProcessIdentity([]byte("other-kernel-id2"), boot, 41, p)
	other, _ := freeBSDProcessIdentity(bootID, boot, 42, p)
	p.startUsec++
	reused, _ := freeBSDProcessIdentity(bootID, boot, 41, p)
	for _, id := range []string{reboot, other, reused} {
		if id == "" || id == first {
			t.Fatal("different process or kernel reused the original identity")
		}
	}
}

func TestFreeBSDProcessAndFileIdentity(t *testing.T) {
	ctx, pid := t.Context(), os.Getpid()
	p, err := freeBSDProc(pid)
	if err != nil || p.parent != os.Getppid() || p.uid != uint32(os.Geteuid()) {
		t.Fatalf("unexpected kinfo_proc: %+v, %v", p, err)
	}
	birth, err := processIdentity(pid)
	if err != nil || !strings.HasPrefix(birth, "tmux-proc-v1:") {
		t.Fatalf("process birth: %v", err)
	}
	if again, err := processIdentity(pid); err != nil || again != birth {
		t.Fatalf("process birth unstable: %v", err)
	}
	if _, err = processIdentity(-1); err == nil {
		t.Fatal("accepted invalid PID")
	}
	exe, err := os.Executable()
	if err != nil || !runtimeProcessImage(ctx, pid, exe) || runtimeProcessImage(ctx, pid, "/bin/sh") {
		t.Fatalf("process image mismatch: %v", err)
	}
	path := filepath.Join(t.TempDir(), "db")
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if !nativeOpenDatabase(ctx, pid, path) {
		t.Fatal("open database not found")
	}
	if err = os.Rename(path, path+".old"); err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(path, nil, 0600); err != nil {
		t.Fatal(err)
	}
	if nativeOpenDatabase(ctx, pid, path) {
		t.Fatal("replaced file accepted as open")
	}
}

func TestFreeBSDPeerIdentity(t *testing.T) {
	path := filepath.Join(t.TempDir(), "s")
	addr := &net.UnixAddr{Net: "unix", Name: path}
	listener, err := net.ListenUnix("unix", addr)
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	client, err := net.DialUnix("unix", nil, addr)
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	server, err := listener.AcceptUnix()
	if err != nil {
		t.Fatal(err)
	}
	defer server.Close()
	for _, c := range []*net.UnixConn{client, server} {
		pid, uid, err := codexSocketPeer(c)
		if err != nil || pid != os.Getpid() || uid != os.Geteuid() {
			t.Fatalf("wrong local credentials: pid=%d uid=%d err=%v", pid, uid, err)
		}
	}
	if stamp, err := socketIdentity(path); err != nil || stamp == "" {
		t.Fatalf("socket stamp: %v", err)
	}
}

func TestFreeBSDLoopbackPair(t *testing.T) {
	l, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	client, err := net.DialTimeout("tcp4", l.Addr().String(), time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	server, err := l.Accept()
	if err != nil {
		t.Fatal(err)
	}
	defer server.Close()
	if !nativeLoopbackConnection(t.Context(), os.Getpid(), os.Getpid()) {
		t.Fatal("reverse TCP pair missing")
	}
	if err = server.Close(); err != nil {
		t.Fatal(err)
	}
	if nativeLoopbackConnection(t.Context(), os.Getpid(), os.Getpid()) {
		t.Fatal("accepted closed TCP pair")
	}
}

func TestFreeBSDPinnedPurge(t *testing.T) {
	dir, err := os.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer dir.Close()
	fd := int(dir.Fd())
	path := filepath.Join(dir.Name(), "item")
	if err = os.WriteFile(path, []byte("original"), 0600); err != nil {
		t.Fatal(err)
	}
	stamp, err := purgeStampAt(fd, "item")
	if err != nil {
		t.Fatal(err)
	}
	if err = os.Rename(path, path+".old"); err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(path, []byte("replacement"), 0600); err != nil {
		t.Fatal(err)
	}
	if err = unlinkPurgeItem(fd, "item", stamp); !errors.Is(err, errPurgeChanged) {
		t.Fatal("accepted replacement", err)
	}
	if err = unlinkPurgeItem(fd, "item.old", stamp); err != nil {
		t.Fatal(err)
	}
	if data, err := os.ReadFile(path); err != nil || string(data) != "replacement" {
		t.Fatal("replacement changed")
	}
}

func TestFreeBSDFileAttributes(t *testing.T) {
	root := t.TempDir()
	src, err := os.CreateTemp(root, "src")
	if err != nil {
		t.Fatal(err)
	}
	defer src.Close()
	dst, err := os.CreateTemp(root, "dst")
	if err != nil {
		t.Fatal(err)
	}
	defer dst.Close()
	srcFD, dstFD := int(src.Fd()), int(dst.Fd())
	err = unix.Fsetxattr(srcFD, "user.mobterm", []byte("test"), 0)
	if err != nil && !errors.Is(err, unix.ENOTSUP) {
		t.Fatal(err)
	}
	hasAttr := err == nil
	var st unix.Stat_t
	if err = unix.Fstat(srcFD, &st); err != nil {
		t.Fatal(err)
	}
	if err = copyUserConfigAttributes(src, dst, st); err != nil {
		t.Fatal(err)
	}
	if hasAttr {
		var data [8]byte
		n, err := unix.Fgetxattr(dstFD, "user.mobterm", data[:])
		if err != nil || string(data[:n]) != "test" {
			t.Fatalf("attribute lost: %v", err)
		}
	}
}

func TestFreeBSDInstallationVersion(t *testing.T) {
	s := testStore(t)
	id, err := s.installation()
	if err != nil {
		t.Fatal(err)
	}
	initial, err := runtimeOwner(s)
	if err != nil {
		t.Fatal(err)
	}
	// Simulate the ctime-only change UFS can apply after rename.
	path := filepath.Join(s.Dir, "installation.json")
	if err = os.Chmod(path, 0600); err != nil {
		t.Fatal(err)
	}
	if after, err := runtimeOwner(s); err != nil || after != initial {
		t.Fatalf("unstable installation ownership: %v", err)
	}
	if err = s.writeJSON("installation.json", storedInstallation{V: 1, ID: id}); err != nil {
		t.Fatal(err)
	}
	if after, err := runtimeOwner(s); err != nil || after == initial {
		t.Fatalf("installation replacement undetected: %v", err)
	}
}
