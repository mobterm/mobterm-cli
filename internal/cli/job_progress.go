package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// A running sample is never a completion receipt, even for the same key and job.
func (i quickResultIdentity) progressAAD() []byte {
	return []byte(strings.Join([]string{"mobterm/quick-command-progress/1", i.InstallationID, i.JobID, i.CommandID, i.RequestDigest}, "\n"))
}

type quickProgressPlain struct {
	State      string `json:"state"`
	StartedAt  int64  `json:"started_at"`
	OccurredAt int64  `json:"occurred_at"`
	Truncated  bool   `json:"truncated"`
	Output     []byte `json:"output"`
	StderrMask []byte `json:"stderr_mask"`
	BytesSeen  int64  `json:"bytes_seen"`
}

// Keep the socket name short, independent of the config path and unique to
// this worker incarnation. No command, plaintext tail or key goes to disk.
func quickProgressSocket(r quickJobRecord) string {
	base := "/tmp"
	if platformOS == "darwin" {
		base = "/private/tmp"
	}
	name := digest(string(r.progressAAD()) + "\n" + r.WorkerBirth)
	return filepath.Join(base, fmt.Sprintf("mobterm-job-%d-%s", os.Geteuid(), name[:32]), "live.sock")
}

// Only for a worker known to be gone. Normally Close unlinks the socket.
func removeStaleQuickProgress(r quickJobRecord) {
	if r.WorkerBirth == "" || r.Owner != os.Geteuid() {
		return
	}
	path := quickProgressSocket(r)
	if doctorDirectory(filepath.Dir(path)) == nil {
		for _, socket := range []string{path, quickPageSocket(r)} {
			if fi, err := os.Lstat(socket); err == nil && fi.Mode()&os.ModeSocket != 0 {
				_ = os.Remove(socket)
			}
		}
		_ = os.Remove(filepath.Dir(path))
	}
}

// Best effort. One passive, same-user client at a time, with a bounded write.
// Neither a disconnected reader nor an unavailable socket changes the job.
func serveQuickProgress(r quickJobRecord, key []byte, tail *quickOutputTail) func() {
	noop := func() {}
	path := quickProgressSocket(r)
	dir := filepath.Dir(path)
	if os.Mkdir(dir, 0700) != nil {
		return noop
	}
	if doctorDirectory(dir) != nil {
		_ = os.Remove(dir)
		return noop
	}
	l, err := net.ListenUnix("unix", &net.UnixAddr{Name: path, Net: "unix"})
	if err != nil {
		_ = os.Remove(dir)
		return noop
	}
	if os.Chmod(path, 0600) != nil {
		l.Close()
		_ = os.Remove(dir)
		return noop
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		var cached []byte
		var next time.Time
		var seen int64
		for {
			c, err := l.AcceptUnix()
			if err != nil {
				return
			}
			if _, uid, err := codexSocketPeer(c); err != nil || uid != r.Owner || c.SetWriteDeadline(time.Now().Add(100*time.Millisecond)) != nil {
				c.Close()
				continue
			}
			// A stable ciphertext also lets the connector coalesce changes
			// without opening the output or keeping a result key.
			if now := time.Now(); !now.Before(next) {
				next = now.Add(250 * time.Millisecond)
				b, mask, truncated, count := tail.snapshotWithCount()
				if count != seen || cached == nil {
					p := quickProgressPlain{"running", r.StartedAt, max(now.Unix(), r.StartedAt), truncated, b, mask, count}
					live, err := sealQuickPayload(key, r.quickResultIdentity, p.OccurredAt, r.progressAAD(), p)
					if err == nil {
						cached, _ = json.Marshal(live)
						seen = count
					}
				}
			}
			_, _ = c.Write(cached)
			c.Close()
		}
	}()
	return func() {
		l.Close()
		<-done // No further access to the job key before the worker clears it.
		_ = os.Remove(dir)
	}
}

func readQuickProgress(ctx context.Context, r quickJobRecord) (quickResultReceipt, bool) {
	var live quickResultReceipt
	path := quickProgressSocket(r)
	if r.State != "running" || r.Owner != os.Geteuid() || doctorDirectory(filepath.Dir(path)) != nil {
		return live, false
	}
	deadline := time.Now().Add(150 * time.Millisecond)
	d := net.Dialer{Deadline: deadline}
	c, err := d.DialContext(ctx, "unix", path)
	if err != nil {
		return live, false
	}
	defer c.Close()
	pid, uid, err := codexSocketPeer(c.(*net.UnixConn))
	if err != nil || uid != r.Owner || pid != r.Worker || !sameQuickProcess(pid, r.WorkerBirth) || c.SetReadDeadline(deadline) != nil {
		return live, false
	}
	const limit = 16 << 10
	body, err := io.ReadAll(io.LimitReader(c, limit+1))
	if err != nil || len(body) > limit || decodeQuickResultObject(body, &live) != nil || live.quickResultIdentity != r.quickResultIdentity ||
		live.OccurredAt < r.StartedAt || live.OccurredAt > time.Now().Unix() || ctx.Err() != nil {
		return quickResultReceipt{}, false
	}
	return live, true
}
