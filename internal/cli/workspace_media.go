package cli

import (
	"bytes"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"image"
	_ "image/gif"
	_ "image/jpeg"
	_ "image/png"
	"io"
	"mime"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode"
)

const (
	workspaceFileLimit    = 16 << 20
	workspaceChunk        = 256 << 10
	workspaceUploadWindow = 4
	workspaceMediaLimit   = 256 << 20
)

var workspaceMediaLock sync.Mutex
var errWorkspaceAttachment = errors.New("attachment_unavailable")

type workspaceUpload struct {
	SourceSHA256    string  `json:"source_sha256,omitempty"`
	BufferedOffsets []int64 `json:"buffered_offsets,omitempty"`
	// Stored by releases with a single out-of-order block. Never sent over the wire.
	PreviousOffset int64  `json:"buffered_offset,omitempty"`
	Binding        string `json:"binding"`
	Created        int64  `json:"created"`
	Bytes          int64  `json:"bytes"`
	Next           int64  `json:"next"`
	Name           string `json:"name"`
	MIME           string `json:"mime"`
	Extension      string `json:"extension,omitempty"`
	Hash           string `json:"hash,omitempty"`
}

func workspaceMediaFile(s Store, id string) string {
	return filepath.Join(s.Dir, workspaceStoreDir, id)
}
func workspaceSafeName(name string) bool {
	return name != "" && name != "." && name != ".." && len(name) <= 255 && filepath.Base(name) == name &&
		!strings.Contains(name, "\\") && strings.IndexFunc(name, unicode.IsControl) < 0 && cleanTerminalText(name) == name
}

// The media cache contains only host-generated names, and has independent
// space and lifetime limits. Never evict an in-progress upload to make room.
func workspaceMediaRoom(s Store, add int64) bool {
	dir := workspaceMediaFile(s, "")
	if ensureDir(dir, true) != nil || checkUninstallFence(s) != nil {
		return false
	}
	entries, e := os.ReadDir(dir)
	if e != nil || len(entries) > 8192 {
		return false
	}
	var total int64
	count := 0
	cutoff := time.Now().Add(-7 * 24 * time.Hour)
	for _, entry := range entries {
		if !workspaceRecordName(entry.Name()) || !strings.HasSuffix(entry.Name(), ".blob") && !strings.Contains(entry.Name(), ".upload") {
			continue
		}
		info, err := entry.Info()
		if err != nil || !info.Mode().IsRegular() {
			return false
		}
		if info.ModTime().Before(cutoff) {
			if os.Remove(filepath.Join(dir, entry.Name())) != nil {
				return false
			}
			continue
		}
		total += info.Size()
		count++
	}
	return count < 3072 && total+add <= workspaceMediaLimit
}

func workspaceUploadKey(q workspaceRequestFrame, id string) string {
	return digest(strings.Join([]string{q.Origin, q.Installation, q.Pair, id}, "\x00"))
}

func (idx *workspaceIndex) upload(s Store, q workspaceRequestFrame, binding string) workspaceReceipt {
	fail := func(reason string) workspaceReceipt { return q.result("failed", reason) }
	key := workspaceUploadKey(q, q.AttachmentID)
	data, e := base64.StdEncoding.Strict().DecodeString(q.Data)
	if e != nil || len(data) == 0 || q.Offset < 0 || q.Offset%workspaceChunk != 0 || q.Offset >= q.Bytes || int64(len(data)) != min(workspaceChunk, q.Bytes-q.Offset) ||
		!bodyHashPattern.MatchString(q.SourceSHA256) ||
		base64.StdEncoding.EncodeToString(data) != q.Data || !workspaceSafeName(q.Name) || len(q.MIME) > 128 {
		return fail("invalid_upload")
	}
	if typ, _, err := mime.ParseMediaType(q.MIME); err != nil || !strings.Contains(typ, "/") {
		return fail("invalid_upload")
	}
	now := time.Now().Unix()
	u, ok := idx.Uploads[key]
	if !ok {
		if q.Offset >= workspaceUploadWindow*workspaceChunk || len(idx.Uploads) >= 1024 {
			return fail("upload_unavailable")
		}
		u = workspaceUpload{SourceSHA256: q.SourceSHA256, Binding: binding, Created: now, Bytes: q.Bytes, Name: q.Name, MIME: q.MIME}
	}
	if u.Binding != binding || u.Name != q.Name || u.Bytes != q.Bytes || u.MIME != q.MIME || u.SourceSHA256 != q.SourceSHA256 ||
		q.Offset < u.Next || q.Offset-u.Next >= workspaceUploadWindow*workspaceChunk || slices.Contains(u.BufferedOffsets, q.Offset) || u.Hash != "" || now-u.Created > 86400 {
		return fail("upload_mismatch")
	}
	workspaceMediaLock.Lock()
	defer workspaceMediaLock.Unlock()
	// Blocks may arrive in any order. Count the entire
	// extent (including the hole) against quota and acknowledge only the
	// contiguous prefix. The store lock serializes index and file updates.
	extent := u.Next
	if n := len(u.BufferedOffsets); n > 0 {
		extent = min(u.Bytes, u.BufferedOffsets[n-1]+workspaceChunk)
	}
	end := q.Offset + int64(len(data))
	if !workspaceMediaRoom(s, max(0, end-extent)) {
		return fail("storage_unavailable")
	}
	path := workspaceMediaFile(s, key+".upload")
	flags := os.O_WRONLY | syscall.O_NOFOLLOW | syscall.O_NONBLOCK
	if !ok {
		flags |= os.O_CREATE | os.O_EXCL
	}
	f, err := os.OpenFile(path, flags, 0600)
	if err != nil {
		return fail("upload_unavailable")
	}
	st, err := f.Stat()
	if err != nil || !st.Mode().IsRegular() || st.Mode().Perm()&0077 != 0 || st.Size() != extent || st.Sys().(*syscall.Stat_t).Nlink != 1 {
		f.Close()
		return fail("upload_mismatch")
	}
	n, err := f.WriteAt(data, q.Offset)
	if err == nil {
		err = f.Sync()
	}
	if closeErr := f.Close(); err != nil || closeErr != nil || n != len(data) {
		return q.result("unknown", "upload_unconfirmed")
	}
	if q.Offset != u.Next {
		u.BufferedOffsets = append(u.BufferedOffsets, q.Offset)
		slices.Sort(u.BufferedOffsets)
	} else {
		u.Next = end
		for len(u.BufferedOffsets) > 0 && u.BufferedOffsets[0] == u.Next {
			u.Next = min(u.Bytes, u.Next+workspaceChunk)
			u.BufferedOffsets = u.BufferedOffsets[1:]
		}
	}
	if u.Next == u.Bytes {
		raw, e := secureRead(path, workspaceFileLimit)
		if e != nil || int64(len(raw)) != u.Bytes {
			return q.result("unknown", "upload_unconfirmed")
		}
		u.Hash = nativeDigest(raw)
		if u.Hash != u.SourceSHA256 {
			delete(idx.Uploads, key)
			return fail("upload_mismatch")
		}
		kind, _, _ := mime.ParseMediaType(http.DetectContentType(raw))
		u.Extension = map[string]string{"image/png": ".png", "image/jpeg": ".jpg", "image/gif": ".gif", "image/webp": ".webp", "application/pdf": ".pdf", "text/plain": ".txt"}[kind]
		if u.Extension == ".txt" {
			switch ext := strings.ToLower(filepath.Ext(u.Name)); ext {
			case ".csv", ".md", ".json":
				u.Extension = ext
			}
		}
		if u.Extension != "" {
			if _, err := os.Lstat(path + u.Extension); !errors.Is(err, os.ErrNotExist) || os.Rename(path, path+u.Extension) != nil {
				return q.result("unknown", "upload_unconfirmed")
			}
		}
	}
	idx.Uploads[key] = u
	out := q.result("completed", "")
	out.AttachmentID, out.Offset = q.AttachmentID, u.Next
	return out
}

func (idx workspaceIndex) resolveUploads(s Store, w workspaceSession, q workspaceRequestFrame, binding string) ([]string, []workspaceBlock, error) {
	var paths []string
	var blocks []workspaceBlock
	for _, id := range q.Attachments {
		key := workspaceUploadKey(q, id)
		u, ok := idx.Uploads[key]
		if !ok || !workspaceRecordName(key+".upload"+u.Extension) || u.Binding != binding || u.Hash == "" || u.Next != u.Bytes || u.Created < time.Now().Unix()-86400 {
			return nil, nil, errWorkspaceAttachment
		}
		path := workspaceMediaFile(s, key+".upload"+u.Extension)
		raw, err := secureRead(path, workspaceFileLimit)
		if err != nil || nativeDigest(raw) != u.Hash {
			return nil, nil, errWorkspaceAttachment
		}
		b := cacheWorkspaceBlock(s, w, workspaceBlock{Kind: "file", Name: u.Name, MIME: u.MIME, Data: raw})
		if b.Attachment == "" {
			return nil, nil, errWorkspaceAttachment
		}
		blocks = append(blocks, b)
		paths = append(paths, path)
	}
	return paths, blocks, nil
}

func workspaceMediaKind(mime string) string {
	switch mime {
	case "image/png", "image/jpeg", "image/gif", "image/webp", "image/heic", "image/avif":
		return "image"
	case "video/mp4", "video/webm", "video/quicktime":
		return "video"
	case "audio/mpeg", "audio/mp4", "audio/aac", "audio/ogg", "audio/wav", "audio/wave":
		return "audio"
	}
	return "file"
}

func workspaceBlobPath(s Store, session, id string) string {
	return workspaceMediaFile(s, digest(session+"\x00"+id)+".blob")
}

func cacheWorkspaceBlock(s Store, w workspaceSession, b workspaceBlock) workspaceBlock {
	return cacheWorkspaceBody(s, w, b, nil)
}

func cacheWorkspaceBody(s Store, w workspaceSession, b workspaceBlock, live *workspaceLiveBodies) workspaceBlock {
	// Only native binary blocks can publish a file. Markdown links and model
	// text are never interpreted as host file paths or network URLs.
	invalid := workspaceBlock{Kind: "file", Name: "attachment", State: "unavailable"}
	if len(b.Data) == 0 && b.Path != "" {
		rel, e := filepath.Rel(w.Directory, b.Path)
		if e != nil || !workspaceSafePath(rel) {
			return invalid
		}
		root, e := os.OpenRoot(w.Directory)
		if e != nil {
			return invalid
		}
		defer root.Close()
		f, e := workspaceOpenChild(root, rel, false)
		if e != nil {
			return invalid
		}
		defer f.Close()
		st, e := f.Stat()
		if e != nil || st.Sys().(*syscall.Stat_t).Nlink != 1 {
			return invalid
		}
		b.Data, e = io.ReadAll(io.LimitReader(f, workspaceFileLimit+1))
		if e != nil {
			return invalid
		}
	}
	if len(b.Data) == 0 || len(b.Data) > workspaceFileLimit {
		return invalid
	}
	if !workspaceSafeName(b.Name) {
		b.Name = "attachment"
	}
	b.Bytes = int64(len(b.Data))
	detected := http.DetectContentType(b.Data)
	if workspaceMediaKind(detected) != "file" || b.MIME == "" || len(b.MIME) > 128 || cleanTerminalText(b.MIME) != b.MIME {
		b.MIME = detected
	}
	b.Kind = workspaceMediaKind(b.MIME)
	if b.Kind == "image" {
		if config, _, err := image.DecodeConfig(bytes.NewReader(b.Data)); err == nil {
			if config.Width > 32768 || config.Height > 32768 || int64(config.Width)*int64(config.Height) > 128<<20 {
				b.Kind = "file"
			} else {
				b.Width, b.Height = config.Width, config.Height
			}
		}
	}
	data := b.Data
	b.Data, b.Path, b.Attachment = nil, "", ""
	b.Text = ""
	header, err := json.Marshal(b)
	if err != nil || len(header) > 2048 {
		return invalid
	}
	b.Attachment = digest(string(header) + "\x00" + nativeDigest(data))
	if live != nil {
		if !live.put(w.ID, b, header, data) {
			return invalid
		}
		return b
	}
	path := workspaceBlobPath(s, w.ID, b.Attachment)
	workspaceMediaLock.Lock()
	defer workspaceMediaLock.Unlock()
	if st, err := os.Lstat(path); err == nil && st.Mode().IsRegular() && st.Size() == int64(len(header)+4+len(data)) && !st.ModTime().Before(time.Now().Add(-7*24*time.Hour)) {
		return b
	}
	if !workspaceMediaRoom(s, int64(len(header)+4+len(data))) {
		return invalid
	}
	buf := make([]byte, 4, 4+len(header)+len(data))
	binary.BigEndian.PutUint32(buf, uint32(len(header)))
	buf = append(buf, header...)
	buf = append(buf, data...)
	if atomicWrite(path, buf, 0600) != nil {
		return invalid
	}
	return b
}

func freezeWorkspaceMessage(s Store, w workspaceSession, m workspaceMessage) workspaceMessage {
	blocks := make([]workspaceBlock, 0, len(m.Blocks))
	for _, b := range m.Blocks {
		if b.Path != "" || len(b.Data) > 0 {
			b = cacheWorkspaceBlock(s, w, b)
		}
		blocks = append(blocks, b)
	}
	m.Blocks = blocks
	return m
}

func (srv *agentSessionService) readWorkspaceAttachment(q workspaceRequestFrame) workspaceReceipt {
	failure := q.result("failed", "attachment_unavailable")
	if q.Offset < 0 {
		return failure
	}
	if body, ok := srv.board.timelines.live.read(q); ok {
		end := min(q.Offset+workspaceChunk, body.block.Bytes)
		return workspaceAttachmentChunk(q, body.block, body.header, body.data[q.Offset:end])
	}
	f, err := doctorPrivateFile(workspaceBlobPath(srv.store, q.SessionID, q.AttachmentID))
	if err != nil {
		return failure
	}
	defer f.Close()
	var n uint32
	if binary.Read(f, binary.BigEndian, &n) != nil || n == 0 || n > 2048 {
		return failure
	}
	header := make([]byte, n)
	var b workspaceBlock
	if _, err = io.ReadFull(f, header); err != nil || interactionJSON(header, &b) != nil || b.Bytes <= q.Offset || b.Bytes > workspaceFileLimit {
		return failure
	}
	st, e := f.Stat()
	if e != nil || st.Size() != 4+int64(n)+b.Bytes || st.ModTime().Before(time.Now().Add(-7*24*time.Hour)) {
		return failure
	}
	raw := make([]byte, min(workspaceChunk, b.Bytes-q.Offset))
	if _, err = f.ReadAt(raw, 4+int64(n)+q.Offset); err != nil {
		return failure
	}
	return workspaceAttachmentChunk(q, b, header, raw)
}

func workspaceAttachmentChunk(q workspaceRequestFrame, b workspaceBlock, header, raw []byte) workspaceReceipt {
	out := q.result("completed", "")
	out.Name, out.MIME, out.Bytes, out.Offset, out.AttachmentID = b.Name, b.MIME, b.Bytes, q.Offset, q.AttachmentID
	if q.Offset+int64(len(raw)) == b.Bytes {
		// The opaque attachment ID commits to the exact original header
		// and the SHA-256 of all bytes, including any restored prefix.
		out.BlobHeader = base64.StdEncoding.EncodeToString(header)
	}
	out.Data = base64.StdEncoding.EncodeToString(raw)
	return out
}
