package cli

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"mime"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"syscall"
	"time"
	"unicode"
	"unicode/utf8"
)

// The phone never supplies a project root. A session binds it, or, for the
// initial project picker only, the service lists directories beneath HOME.
type workspaceProjectInput struct {
	Path    string `json:"path,omitempty"`
	Query   string `json:"query,omitempty"`
	Offset  int64  `json:"offset,omitempty"`
	Port    int    `json:"port,omitempty"`
	Version string `json:"version,omitempty"`
}
type workspaceFile struct {
	Path      string `json:"path"`
	Directory bool   `json:"directory,omitempty"`
	Bytes     int64  `json:"bytes,omitempty"`
	Line      int    `json:"line,omitempty"`
	Summary   string `json:"summary,omitempty"`
}
type workspaceProjectResult struct {
	Directory string          `json:"directory,omitempty"`
	Branch    string          `json:"branch,omitempty"`
	Changes   string          `json:"changes,omitempty"`
	Files     []workspaceFile `json:"files,omitempty"`
	Services  []int           `json:"services,omitempty"`
	MIME      string          `json:"mime,omitempty"`
	Data      string          `json:"data,omitempty"`
	Version   string          `json:"version,omitempty"`
	Bytes     int64           `json:"bytes,omitempty"`
	More      bool            `json:"more,omitempty"`
}

var errWorkspaceFile = errors.New("project_unavailable")

func workspaceSafePath(p string) bool {
	if !fs.ValidPath(p) || len(p) > 1024 || strings.Contains(p, "\\") || strings.IndexFunc(p, unicode.IsControl) >= 0 {
		return false
	}
	for part := range strings.SplitSeq(p, "/") {
		if strings.HasPrefix(part, ".") || len(part) > 255 {
			return false
		}
		switch strings.ToLower(part) {
		case "node_modules", "vendor", "id_rsa", "id_ed25519", "id_ecdsa", "credentials", "secrets", "credentials.json", "auth.json":
			return false
		}
		switch strings.ToLower(filepath.Ext(part)) {
		case ".pem", ".p12", ".pfx", ".key", ".keystore", ".mobileprovision", ".env":
			return false
		}
	}
	return true
}

// A regular file with a second name can be an alias for a private file
// outside the project. Use the same rule for listing, search, diff and reads.
func workspaceRegularFile(info fs.FileInfo) bool {
	st, ok := info.Sys().(*syscall.Stat_t)
	return ok && info.Mode().IsRegular() && st.Nlink == 1
}

// Walk by open descriptor. Symlinks are excluded even when pointing back
// inside the root, since they can alias hidden files and private state.
func workspaceOpenChild(root *os.Root, path string, directory bool) (*os.File, error) {
	if path == "" && directory {
		return root.Open(".")
	}
	if !workspaceSafePath(path) {
		return nil, errWorkspaceFile
	}
	return workspaceOpenKnownChild(root, path, directory)
}

// Callers either validate a project-relative path or construct a fixed
// provider path (which may include a hidden provider directory).
func workspaceOpenKnownChild(root *os.Root, path string, directory bool) (*os.File, error) {
	if !fs.ValidPath(path) {
		return nil, errWorkspaceFile
	}
	prev := root
	defer func() {
		if prev != root {
			prev.Close()
		}
	}()
	parts := strings.Split(path, "/")
	for i, part := range parts {
		info, err := prev.Lstat(part)
		if err != nil || info.Mode()&os.ModeSymlink != 0 {
			return nil, errWorkspaceFile
		}
		if i == len(parts)-1 {
			if (directory && !info.IsDir()) || (!directory && !workspaceRegularFile(info)) {
				return nil, errWorkspaceFile
			}
			f, e := prev.OpenFile(part, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
			if e != nil {
				return nil, errWorkspaceFile
			}
			if current, e := f.Stat(); e != nil || !os.SameFile(info, current) || !directory && !workspaceRegularFile(current) {
				f.Close()
				return nil, errWorkspaceFile
			}
			return f, nil
		}
		next, e := prev.OpenRoot(part)
		if e != nil {
			return nil, errWorkspaceFile
		}
		if current, e := next.Stat("."); e != nil || !os.SameFile(info, current) {
			next.Close()
			return nil, errWorkspaceFile
		}
		if prev != root {
			prev.Close()
		}
		prev = next
	}
	return nil, errWorkspaceFile
}

func workspaceProject(ctx context.Context, s Store, session workspaceSession, q workspaceRequestFrame) (any, error) {
	var opts workspaceProjectInput
	if len(q.Project) > 0 && decodeQuickResultObject(q.Project, &opts) != nil || opts.Offset < 0 || opts.Offset > 128<<20 || len(opts.Query) > 180 || opts.Port < 0 || opts.Port > 65535 {
		return nil, errors.New("invalid_request")
	}
	home, ok := sessionDirectory("~")
	if !ok {
		return nil, errWorkspaceFile
	}
	selecting := session.ID == ""
	dir := session.Directory
	if selecting {
		if q.Action != "project" {
			return nil, errWorkspaceFile
		}
		dir = home
	}
	physical, ok := sessionDirectory(dir)
	if !ok || physical == "/" || physical != dir || physical == s.Dir || strings.HasPrefix(physical, s.Dir+"/") {
		return nil, errWorkspaceFile
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, errWorkspaceFile
	}
	defer root.Close()
	ctx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	var result workspaceProjectResult
	switch q.Action {
	case "project":
		path := filepath.Join(dir, opts.Path)
		if path == s.Dir || strings.HasPrefix(path, s.Dir+"/") {
			return nil, errWorkspaceFile
		}
		f, err := workspaceOpenChild(root, opts.Path, true)
		if err != nil {
			return nil, errWorkspaceFile
		}
		defer f.Close()
		result.Directory = filepath.Join(dir, opts.Path)
		// One page of a large directory must not exceed the encrypted reply budget.
		skipped := int64(0)
		for n := 0; n < 50000; n++ {
			if ctx.Err() != nil {
				return nil, errWorkspaceFile
			}
			entry, err := f.ReadDir(1)
			if errors.Is(err, io.EOF) {
				break
			}
			if err != nil {
				return nil, errWorkspaceFile
			}
			e := entry[0]
			p := filepath.Join(opts.Path, e.Name())
			if !(e.Type().IsRegular() || e.IsDir()) || selecting && !e.IsDir() || !workspaceSafePath(p) || filepath.Join(dir, p) == s.Dir {
				continue
			}
			info, err := e.Info()
			if err != nil || !info.IsDir() && !workspaceRegularFile(info) {
				continue
			}
			if skipped < opts.Offset {
				skipped++
				continue
			}
			if len(result.Files) == 64 {
				result.More = true
				break
			}
			result.Files = append(result.Files, workspaceFile{Path: e.Name(), Directory: e.IsDir(), Bytes: info.Size()})
		}
		sort.Slice(result.Files, func(i, j int) bool {
			a, b := result.Files[i], result.Files[j]
			if a.Directory != b.Directory {
				return a.Directory
			}
			return a.Path < b.Path
		})
		if !selecting && opts.Path == "" {
			result.Branch, _ = workspaceGit(ctx, dir, "rev-parse", "--abbrev-ref", "HEAD")
			result.Services = workspaceDevPorts(ctx, dir)
		}
	case "search":
		if strings.TrimSpace(opts.Query) == "" || opts.Path != "" || dir == home {
			return nil, errWorkspaceFile
		}
		query := strings.ToLower(opts.Query)
		budget := 16 << 20
		visits := 0
		err = fs.WalkDir(root.FS(), ".", func(path string, d fs.DirEntry, e error) error {
			if e != nil || path == "." {
				return nil
			}
			visits++
			if visits > 4096 || len(result.Files) >= 26 || budget <= 0 || ctx.Err() != nil {
				result.More = true
				return fs.SkipAll
			}
			if !workspaceSafePath(path) || filepath.Join(dir, path) == s.Dir || d.Type()&os.ModeSymlink != 0 {
				if d.IsDir() {
					return fs.SkipDir
				}
				return nil
			}
			if !d.Type().IsRegular() || len(path) > 360 {
				return nil
			}
			info, er := d.Info()
			if er != nil || !workspaceRegularFile(info) {
				return nil
			}
			if strings.Contains(strings.ToLower(d.Name()), query) {
				result.Files = append(result.Files, workspaceFile{Path: path})
				return nil
			}
			if info.Size() > 512<<10 {
				return nil
			}
			f, er := workspaceOpenChild(root, path, false)
			if er != nil {
				return nil
			}
			content, er := io.ReadAll(io.LimitReader(f, 512<<10))
			f.Close()
			budget -= len(content)
			if er != nil || bytes.IndexByte(content, 0) >= 0 || !utf8.Valid(content) {
				return nil
			}
			line := 0
			for raw := range bytes.SplitSeq(content, []byte{'\n'}) {
				line++
				if len(raw) > 2048 || !strings.Contains(strings.ToLower(string(raw)), query) {
					continue
				}
				sample := []rune(strings.TrimSpace(cleanTerminalText(string(raw))))
				result.Files = append(result.Files, workspaceFile{Path: path, Line: line, Summary: string(sample[:min(115, len(sample))])})
				break
			}
			return nil
		})
		if err != nil {
			return nil, errWorkspaceFile
		}
	case "file", "preview":
		if dir == home || filepath.Join(dir, opts.Path) == s.Dir || strings.HasPrefix(filepath.Join(dir, opts.Path), s.Dir+"/") {
			return nil, errWorkspaceFile
		}
		f, err := workspaceOpenChild(root, opts.Path, false)
		if err != nil {
			return nil, errWorkspaceFile
		}
		defer f.Close()
		stat, err := f.Stat()
		if err != nil || stat.Size() > 128<<20 || opts.Offset > stat.Size() {
			return nil, errWorkspaceFile
		}
		result.Version = workspaceFileVersion(stat)
		if opts.Offset != 0 && opts.Version != result.Version {
			return nil, errors.New("project_changed")
		}
		chunk := make([]byte, min(int64(32<<10), stat.Size()-opts.Offset))
		if _, err = f.ReadAt(chunk, opts.Offset); err != nil {
			return nil, errWorkspaceFile
		}
		if current, e := f.Stat(); e != nil || !workspaceRegularFile(current) || workspaceFileVersion(current) != result.Version {
			return nil, errors.New("project_changed")
		}
		result.MIME = mime.TypeByExtension(strings.ToLower(filepath.Ext(opts.Path)))
		if result.MIME == "" {
			result.MIME = http.DetectContentType(chunk)
		}
		result.Data = base64.StdEncoding.EncodeToString(chunk)
		result.Bytes = stat.Size()
		result.More = opts.Offset+int64(len(chunk)) < stat.Size()
	case "diff":
		if dir == home {
			return nil, errWorkspaceFile
		}
		if opts.Path != "" && !workspaceSafePath(opts.Path) {
			return nil, errWorkspaceFile
		}
		path := opts.Path
		if path == "" {
			path = "."
		}
		content, e := workspaceChanges(ctx, s, dir, path)
		if e != nil {
			return nil, errWorkspaceFile
		}
		result.Version = digest(content)
		if opts.Offset > int64(len(content)) || opts.Offset > 0 && opts.Version != result.Version {
			return nil, errors.New("project_changed")
		}
		result.Bytes = int64(len(content))
		part := []byte(content)[opts.Offset:]
		result.More = len(part) > 32<<10
		result.Data = base64.StdEncoding.EncodeToString(part[:min(len(part), 32<<10)])
		result.MIME = "text/x-diff"
	case "worktree":
		if !runtimeBusinessUUID(q.Operation) || dir == home {
			return nil, errWorkspaceFile
		}
		top, e := workspaceGit(ctx, dir, "rev-parse", "--show-toplevel")
		if e != nil || top != dir {
			return nil, errWorkspaceFile
		}
		sibling := filepath.Join(filepath.Dir(dir), filepath.Base(dir)+"-mobterm-"+q.Operation[:12])
		if _, err := os.Lstat(sibling); !os.IsNotExist(err) {
			return nil, errWorkspaceFile
		}
		if _, err := workspaceGit(ctx, dir, "worktree", "add", "--detach", "--", sibling, "HEAD"); err != nil {
			return nil, errors.New("worktree_failed")
		}
		result.Directory = sibling
	case "service":
		return workspaceServicePreview(ctx, dir, opts)
	default:
		return nil, errors.New("invalid_request")
	}
	raw, e := json.Marshal(result)
	if e != nil || len(raw) > 60<<10 {
		return nil, errors.New("project_too_large")
	}
	return result, nil
}

func workspaceFileVersion(info fs.FileInfo) string {
	return digest(fmt.Sprintf("%d/%d/%d", info.Sys().(*syscall.Stat_t).Ino, info.Size(), info.ModTime().UnixNano()))
}

// No login shell, prompt, external diff viewer or project hooks.
func workspaceGit(ctx context.Context, dir string, args ...string) (string, error) {
	raw, err := workspaceGitRaw(ctx, dir, args...)
	return strings.TrimRight(cleanTerminalText(raw), "\r\n"), err
}

func workspaceGitRaw(ctx context.Context, dir string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, "git", append([]string{"--no-pager", "--literal-pathspecs", "-c", "core.hooksPath=/dev/null", "-c", "core.fsmonitor=false", "-c", "submodule.recurse=false", "-c", "diff.ignoreSubmodules=all"}, args...)...)
	cmd.Env = []string{"PATH=/usr/bin:/bin:/usr/local/bin", "LC_ALL=C", "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1", "GIT_OPTIONAL_LOCKS=0", "GIT_TERMINAL_PROMPT=0", "GIT_ALLOW_PROTOCOL="}
	cmd.Dir = dir
	cmd.WaitDelay = time.Second
	limit := &limitBuffer{limit: 4 << 20}
	cmd.Stdout = limit
	if cmd.Run() != nil || limit.exceeded {
		return "", errWorkspaceFile
	}
	return limit.String(), nil
}

// The same exclusions apply to the changes tab as to file previews. Build
// literal, relative path arguments from NUL-delimited status records rather
// than trying to redact a unified diff after it has included private files.
func workspaceChanges(ctx context.Context, s Store, dir, path string) (string, error) {
	prefix, err := workspaceGit(ctx, dir, "rev-parse", "--show-prefix")
	if err != nil {
		return "", err
	}
	records, err := workspaceGitRaw(ctx, dir, "status", "--porcelain=v1", "-z", "--no-renames", "--untracked-files=normal", "--ignore-submodules=all", "--", path)
	if err != nil {
		return "", err
	}
	var status strings.Builder
	var tracked []string
	var size int
	for record := range strings.SplitSeq(records, "\x00") {
		if len(record) < 4 || !strings.HasPrefix(record[3:], prefix) {
			continue
		}
		name := strings.TrimPrefix(record[3:], prefix)
		if !utf8.ValidString(name) || !workspaceSafePath(strings.TrimSuffix(name, "/")) {
			continue
		}
		full := filepath.Join(dir, name)
		if full == s.Dir || strings.HasPrefix(full, s.Dir+"/") {
			continue
		}
		if info, e := os.Lstat(full); e == nil && !info.IsDir() && !workspaceRegularFile(info) {
			continue
		}
		status.WriteString(record[:3] + name + "\n")
		if record[:2] != "??" {
			tracked = append(tracked, name)
			size += len(name) + 1
		}
		if size > 96<<10 || len(tracked) > 1024 || status.Len() > 1<<20 {
			return "", errWorkspaceFile
		}
	}
	if len(tracked) == 0 {
		return status.String(), nil
	}
	args := []string{"diff", "--no-renames", "--no-ext-diff", "--no-textconv", "--no-color", "--relative", "--ignore-submodules=all"}
	if _, e := workspaceGit(ctx, dir, "rev-parse", "--verify", "--quiet", "HEAD"); e == nil {
		args = append(args, "HEAD")
	}
	args = append(append(args, "--"), tracked...)
	diff, err := workspaceGit(ctx, dir, args...)
	if err != nil {
		return "", err
	}
	return status.String() + "\n" + diff, nil
}
