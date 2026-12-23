package cli

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

const (
	quickOutputPage    = 64 << 10
	quickOutputLimit   = 8 << 20
	quickArchiveLimit  = 128 << 20
	quickArchiveHeader = 512
	quickArchiveSuffix = ".pages"
)

var errQuickOutput = errors.New("result_unavailable")

// One ordering for both streams. Grows on demand in 64 KiB blocks.
// Access is serialized by the existing tail mutex, including live samples.
type quickHistory struct {
	blocks [quickOutputLimit / quickOutputPage]*quickOutputBlock
	seen   int64
}
type quickOutputBlock struct {
	data [quickOutputPage]byte
	mask [quickOutputPage / 8]byte
}

func (h *quickHistory) append(p []byte, stderr bool) {
	if len(p) > quickOutputLimit {
		h.seen += int64(len(p) - quickOutputLimit)
		p = p[len(p)-quickOutputLimit:]
	}
	for len(p) > 0 {
		index := h.seen % quickOutputLimit
		slot := &h.blocks[index/quickOutputPage]
		if *slot == nil {
			*slot = new(quickOutputBlock)
		}
		b := *slot
		at := int(index % quickOutputPage)
		n := copy(b.data[at:], p)
		for i := at; i < at+n; i++ {
			bit := byte(1 << uint(i%8))
			if stderr {
				b.mask[i/8] |= bit
			} else {
				b.mask[i/8] &^= bit
			}
		}
		h.seen += int64(n)
		p = p[n:]
	}
}

type quickPage struct {
	Offset int64  `json:"offset"`
	Seen   int64  `json:"bytes_seen"`
	Output []byte `json:"output"`
	Mask   []byte `json:"stderr_mask"`
}

func (h *quickHistory) page(requested int64) (quickPage, error) {
	if requested < 0 || requested > h.seen {
		return quickPage{}, errors.New("invalid_offset")
	}
	start := max(requested, h.seen-quickOutputLimit)
	n := min(int64(quickOutputPage), h.seen-start)
	page := quickPage{start, h.seen, make([]byte, n), make([]byte, (n+7)/8)}
	for i := range page.Output {
		index := (start + int64(i)) % quickOutputLimit
		block := h.blocks[index/quickOutputPage]
		j := index % quickOutputPage
		page.Output[i] = block.data[j]
		if block.mask[j/8]&(1<<uint(j%8)) != 0 {
			page.Mask[i/8] |= 1 << uint(i%8)
		}
	}
	return page, nil
}

func quickPageCipher(key []byte) (cipher.AEAD, error) {
	block, err := aes.NewCipher(key)
	if err != nil || len(key) != 32 {
		return nil, errQuickOutput
	}
	return cipher.NewGCMWithRandomNonce(block)
}

func (id quickResultIdentity) pageAAD(kind string, offset, seen int64) []byte {
	return fmt.Appendf(nil, "mobterm/quick-command-page/1/%s\n%s\n%s\n%s\n%s\n%d\n%d", kind, id.InstallationID, id.JobID, id.CommandID, id.RequestDigest, offset, seen)
}

type quickArchive struct {
	quickResultIdentity
	Seen       int64 `json:"bytes_seen"`
	OccurredAt int64 `json:"occurred_at"`
}

func (id quickResultIdentity) archiveName() string {
	return "quick-output-" + id.JobID + quickArchiveSuffix
}
func quickArchiveName(name string) bool {
	id, ok := strings.CutSuffix(name, quickArchiveSuffix)
	return ok && quickStoreName(id+".json", "quick-output-")
}

// Fixed-size independently sealed records make an arbitrary seek one bounded
// read. The last record can be short. No plaintext output or key is stored.
func (h *quickHistory) archive(id quickResultIdentity, occurred int64, key []byte) ([]byte, error) {
	a, err := quickPageCipher(key)
	if err != nil {
		return nil, err
	}
	header, err := json.Marshal(quickArchive{id, h.seen, occurred})
	if err != nil || len(header) > quickArchiveHeader {
		return nil, errQuickOutput
	}
	raw := make([]byte, quickArchiveHeader, quickArchiveHeader+min(h.seen, quickOutputLimit)*9/8+4096)
	copy(raw, header)
	for offset := max(0, h.seen-quickOutputLimit); ; {
		p, err := h.page(offset)
		if err != nil {
			return nil, err
		}
		raw = a.Seal(raw, nil, append(p.Output, p.Mask...), id.pageAAD("archive", offset, h.seen))
		offset += int64(len(p.Output))
		if offset == h.seen {
			break
		}
	}
	return raw, nil
}

func quickArchiveMetadata(f *os.File) (quickArchive, error) {
	var m quickArchive
	buf := make([]byte, quickArchiveHeader)
	if _, err := f.ReadAt(buf, 0); err != nil || decodeQuickResultObject(bytes.TrimRight(buf, "\x00"), &m) != nil || !m.quickResultIdentity.valid() ||
		m.Seen < 0 || m.Seen > 1<<53-1 || m.OccurredAt <= 0 || filepath.Base(f.Name()) != m.archiveName() {
		return m, errQuickOutput
	}
	return m, nil
}

func readQuickArchive(s Store, r quickJobRecord, key []byte, requested int64) (quickPage, error) {
	f, err := doctorPrivateFile(filepath.Join(s.Dir, r.archiveName()))
	if err != nil {
		return quickPage{}, errQuickOutput
	}
	defer f.Close()
	m, err := quickArchiveMetadata(f)
	if err != nil || m.quickResultIdentity != r.quickResultIdentity || m.OccurredAt != r.OccurredAt || m.OccurredAt <= time.Now().Add(-quickResultLifetime).Unix() {
		return quickPage{}, errQuickOutput
	}
	if requested < 0 || requested > m.Seen {
		return quickPage{}, errors.New("invalid_offset")
	}
	a, err := quickPageCipher(key)
	if err != nil {
		return quickPage{}, err
	}
	first := max(0, m.Seen-quickOutputLimit)
	start := max(requested, first)
	// Even an empty end-of-stream read authenticates the last record.
	block := max(0, min(start, m.Seen-1)-first) / quickOutputPage
	at := first + block*quickOutputPage
	n := min(int64(quickOutputPage), m.Seen-at)
	raw := make([]byte, n+(n+7)/8+int64(a.Overhead()))
	pos := quickArchiveHeader + block*(quickOutputPage*9/8+int64(a.Overhead()))
	if _, err = f.ReadAt(raw, pos); err != nil {
		return quickPage{}, errQuickOutput
	}
	body, err := a.Open(nil, nil, raw, m.pageAAD("archive", at, m.Seen))
	if err != nil {
		return quickPage{}, errQuickOutput
	}
	skip := start - at
	p := quickPage{start, m.Seen, body[skip:n], make([]byte, (n-skip+7)/8)}
	for i := range p.Output {
		j := skip + int64(i)
		if body[n+j/8]&(1<<uint(j%8)) != 0 {
			p.Mask[i/8] |= 1 << uint(i%8)
		}
	}
	return p, nil
}

// Called with the store lock. Eviction never deletes identity, terminal state,
// the original 4 KiB receipt or the replay fence.
func saveQuickArchive(s Store, id quickResultIdentity, raw []byte, now int64) error {
	entries, err := os.ReadDir(s.Dir)
	if err != nil {
		return err
	}
	type item struct {
		name       string
		when, size int64
	}
	var items []item
	total := int64(len(raw))
	for _, entry := range entries {
		if !quickArchiveName(entry.Name()) {
			continue
		}
		f, err := doctorPrivateFile(filepath.Join(s.Dir, entry.Name()))
		if err != nil {
			return err
		}
		m, err := quickArchiveMetadata(f)
		info, statErr := f.Stat()
		f.Close()
		if err != nil || statErr != nil || m.InstallationID != id.InstallationID || m.JobID == id.JobID {
			return errQuickOutput
		}
		items = append(items, item{entry.Name(), m.OccurredAt, info.Size()})
		total += info.Size()
	}
	slices.SortFunc(items, func(a, b item) int {
		if a.when < b.when {
			return -1
		}
		if a.when > b.when {
			return 1
		}
		return strings.Compare(a.name, b.name)
	})
	for i, f := range items {
		if f.when > now-int64(quickResultLifetime/time.Second) && total <= quickArchiveLimit && len(items)-i < 500 {
			break
		}
		if err := os.Remove(filepath.Join(s.Dir, f.name)); err != nil {
			return err
		}
		total -= f.size
	}
	return atomicWrite(filepath.Join(s.Dir, id.archiveName()), raw, 0600)
}
