package cli

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
)

func TestWorkspaceProject(t *testing.T) {
	home, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	dir := filepath.Join(home, "app")
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	session := workspaceSession{ID: "selected", Directory: dir}
	s := Store{Dir: filepath.Join(home, "private")}
	call := func(action string, opt workspaceProjectInput, fail bool) workspaceProjectResult {
		t.Helper()
		q := workspaceRequestFrame{Action: action}
		q.Operation = "0e2d4072-2581-44fd-8e35-37165cedc51c"
		q.Project, _ = json.Marshal(opt)
		v, e := workspaceProject(context.Background(), s, session, q)
		if (e != nil) != fail {
			t.Fatalf("%s %v %v", action, opt, e)
		}
		if fail {
			return workspaceProjectResult{}
		}
		return v.(workspaceProjectResult)
	}
	write := func(name, stringValue string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, name), []byte(stringValue), 0600); err != nil {
			t.Fatal(err)
		}
	}
	write("demo.md", "project text")
	write(".env", "private")
	if err = os.Symlink(".env", filepath.Join(dir, "link.md")); err != nil {
		t.Fatal(err)
	}
	if err = os.Link(filepath.Join(dir, ".env"), filepath.Join(dir, "alias.md")); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{"link.md", "alias.md", ".env", "../app/demo.md", "/etc/passwd", "a/../b", "./demo.md"} {
		call("file", workspaceProjectInput{Path: p}, true)
	}
	if got := call("search", workspaceProjectInput{Query: "private"}, false); len(got.Files) != 0 {
		t.Fatal("search allowed a private file alias")
	}
	if got := call("search", workspaceProjectInput{Query: "Project"}, false); len(got.Files) != 1 || got.Files[0].Line != 1 {
		t.Fatal(got)
	}
	if got := call("project", workspaceProjectInput{}, false); len(got.Files) != 1 || got.Files[0].Path != "demo.md" {
		t.Fatal(got)
	}
	session.ID = ""
	if err = os.MkdirAll(filepath.Join(s.Dir, "nested"), 0700); err != nil {
		t.Fatal(err)
	}
	call("project", workspaceProjectInput{Path: "private/nested"}, true)
	if got := call("project", workspaceProjectInput{}, false); len(got.Files) != 1 || got.Files[0].Path != "app" {
		t.Fatal(got)
	}
	call("file", workspaceProjectInput{Path: "app/demo.md"}, true)
	session.ID = "selected"
	write("demo.md", strings.Repeat("a", 33000))
	first := call("file", workspaceProjectInput{Path: "demo.md"}, false)
	if !first.More || first.Bytes != 33000 {
		t.Fatal("missing next page")
	}
	second := call("file", workspaceProjectInput{Path: "demo.md", Offset: 32768, Version: first.Version}, false)
	b, _ := base64.StdEncoding.DecodeString(second.Data)
	if len(b) != 232 || second.More {
		t.Fatal("invalid final page")
	}
	write("demo.md", "changed")
	call("file", workspaceProjectInput{Path: "demo.md", Offset: 1, Version: first.Version}, true)
	call("service", workspaceProjectInput{Port: 22}, true)
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not available")
	}
	for _, args := range [][]string{{"init", "-q"}, {"add", "demo.md", ".env"}, {"-c", "user.name=Test", "-c", "user.email=test@example.invalid", "commit", "-qm", "fixture"}} {
		if _, err := workspaceGit(context.Background(), dir, args...); err != nil {
			t.Fatal(err)
		}
	}
	write("demo.md", "new content")
	write(".env", "synthetic withheld text")
	diff := call("diff", workspaceProjectInput{}, false)
	raw, _ := base64.StdEncoding.DecodeString(diff.Data)
	if !strings.Contains(string(raw), "+new content") {
		t.Fatalf("missing diff %s", raw)
	}
	if strings.Contains(string(raw), "withheld") || strings.Contains(string(raw), ".env") || strings.Contains(string(raw), "alias.md") {
		t.Fatal("excluded files must stay out of project changes")
	}
	tree := call("worktree", workspaceProjectInput{}, false)
	checkout, e := os.ReadFile(filepath.Join(tree.Directory, "demo.md"))
	if e != nil || string(checkout) != "changed" {
		t.Fatal("did not check out HEAD")
	}
	call("worktree", workspaceProjectInput{}, true)
}

func TestWorkspaceProjectDevelopmentServer(t *testing.T) {
	if _, err := exec.LookPath("lsof"); err != nil {
		t.Skip("loopback service previews require lsof")
	}
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Chdir(dir)
	var redirect atomic.Bool
	var requests atomic.Int32
	local := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		requests.Add(1)
		if req.URL.Path != "/" || req.Header.Get("Authorization") != "" || req.Header.Get("Cookie") != "" {
			t.Error("unexpected request path or credentials")
		}
		if redirect.Load() {
			http.Redirect(w, req, "/other", http.StatusFound)
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=UTF-8")
		_, _ = w.Write([]byte("<p>hello workspace</p>"))
	}))
	defer local.Close()
	ctx := context.Background()
	port := local.Listener.Addr().(*net.TCPAddr).Port
	opts := workspaceProjectInput{Port: port}
	if _, err = workspaceServicePreview(ctx, filepath.Dir(dir), opts); err == nil {
		t.Fatal("cross-project service accepted")
	}
	v, err := workspaceServicePreview(ctx, dir, opts)
	if err != nil {
		t.Fatal("project preview unavailable", err)
	}
	result := v.(workspaceProjectResult)
	body, _ := base64.StdEncoding.DecodeString(result.Data)
	if string(body) != "<p>hello workspace</p>" || result.MIME != "text/html" {
		t.Fatal("bad static preview")
	}
	redirect.Store(true)
	if _, err = workspaceServicePreview(ctx, dir, opts); err == nil || requests.Load() != 2 {
		t.Fatal("loopback redirect accepted")
	}
}
