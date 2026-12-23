package cli

import (
	"context"
	"crypto/cipher"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"time"
)

// A read never sends the key to a socket. Authenticate the local peer and
// bind the response to the exact job and fresh sealed request.
func quickPageSocket(r quickJobRecord) string {
	return filepath.Join(filepath.Dir(quickProgressSocket(r)), "page.sock")
}

var errQuickProgress = errors.New("progress_unavailable")

func serveQuickPages(r quickJobRecord, key []byte, tail *quickOutputTail) func() {
	noop := func() {}
	if tail.history == nil {
		return noop
	}
	path := quickPageSocket(r)
	a, err := quickPageCipher(key)
	if err != nil || doctorDirectory(filepath.Dir(path)) != nil {
		return noop
	}
	l, err := net.ListenUnix("unix", &net.UnixAddr{Name: path, Net: "unix"})
	if err != nil {
		return noop
	}
	if os.Chmod(path, 0600) != nil {
		l.Close()
		return noop
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			c, err := l.AcceptUnix()
			if err != nil {
				return
			}
			serveQuickPage(c, r, a, tail)
			c.Close()
		}
	}()
	return func() { l.Close(); <-done }
}

func serveQuickPage(c *net.UnixConn, r quickJobRecord, a cipher.AEAD, tail *quickOutputTail) {
	if _, uid, err := codexSocketPeer(c); err != nil || uid != r.Owner || c.SetDeadline(time.Now().Add(250*time.Millisecond)) != nil {
		return
	}
	request := make([]byte, 8+a.Overhead())
	if _, err := io.ReadFull(c, request); err != nil {
		return
	}
	raw, err := a.Open(nil, nil, request, r.pageAAD("request", 0, 0))
	if err != nil {
		return
	}
	offset := int64(binary.BigEndian.Uint64(raw))
	tail.mu.Lock()
	page, err := tail.history.page(offset)
	tail.mu.Unlock()
	if err != nil {
		// A sealed sentinel distinguishes a cursor beyond the current end
		// from a socket that disappeared during handoff.
		page = quickPage{Offset: -1}
	}
	body, err := json.Marshal(page)
	if err != nil {
		return
	}
	_, _ = c.Write(a.Seal(nil, nil, body, append(r.pageAAD("live", offset, 0), request...)))
}

func readQuickLiveOutput(ctx context.Context, r quickJobRecord, key []byte, q quickPageRequest) (quickPage, error) {
	// Keep the original worker protocol. The first authenticated read fixes
	// the snapshot end, even if more output arrives during a local seek.
	block, err := readQuickLivePage(ctx, r, key, q.offset)
	if err != nil {
		return quickPage{}, err
	}
	seen := block.Seen
	if q.maxBytes == 0 {
		return newQuickPage(seen, seen, 0), nil
	}
	start := q.start(seen)
	n := min(int64(q.maxBytes), seen-start)
	if start == block.Offset && n == int64(len(block.Output)) {
		return block, nil
	}
	if q.tail && block.Offset+int64(len(block.Output)) < seen {
		block, err = readQuickLivePage(ctx, r, key, start)
		if err != nil {
			return quickPage{}, err
		}
		// A fast writer may have evicted the snapshot before our second read.
		if block.Offset != start || int64(len(block.Output)) < n {
			return quickPage{}, errQuickProgress
		}
	}
	page := newQuickPage(start, seen, n)
	page.copyBlock(block.Offset, block.Output, block.Mask)
	return page, nil
}

func readQuickLivePage(ctx context.Context, r quickJobRecord, key []byte, offset int64) (quickPage, error) {
	path := quickPageSocket(r)
	a, err := quickPageCipher(key)
	if err != nil || r.Owner != os.Geteuid() || doctorDirectory(filepath.Dir(path)) != nil {
		return quickPage{}, errQuickProgress
	}
	deadline := time.Now().Add(500 * time.Millisecond)
	d := net.Dialer{Deadline: deadline}
	c, err := d.DialContext(ctx, "unix", path)
	if err != nil {
		return quickPage{}, errQuickProgress
	}
	defer c.Close()
	pid, uid, err := codexSocketPeer(c.(*net.UnixConn))
	if err != nil || uid != r.Owner || pid != r.Worker || !sameQuickProcess(pid, r.WorkerBirth) || c.SetDeadline(deadline) != nil {
		return quickPage{}, errQuickProgress
	}
	request := a.Seal(nil, nil, binary.BigEndian.AppendUint64(nil, uint64(offset)), r.pageAAD("request", 0, 0))
	if _, err = c.Write(request); err != nil {
		return quickPage{}, errQuickProgress
	}
	sealed, err := io.ReadAll(io.LimitReader(c, runtimeBusinessInnerLimit))
	if err != nil || ctx.Err() != nil {
		return quickPage{}, errQuickProgress
	}
	raw, err := a.Open(nil, nil, sealed, append(r.pageAAD("live", offset, 0), request...))
	var page quickPage
	if err != nil || decodeQuickResultObject(raw, &page) != nil {
		return quickPage{}, errQuickProgress
	}
	if page.Offset == -1 {
		return quickPage{}, errors.New("invalid_offset")
	}
	if page.Offset != max(offset, page.Seen-quickOutputLimit) ||
		int64(len(page.Output)) != min(quickOutputPage, page.Seen-page.Offset) || len(page.Mask) != (len(page.Output)+7)/8 {
		return quickPage{}, errQuickProgress
	}
	return page, nil
}
