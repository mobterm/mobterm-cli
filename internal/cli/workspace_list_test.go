package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

// Use standalone executables so the tests cover the actual argument arrays,
// cancellation and response validation without touching a user's workspace.
func listFixture(t *testing.T) workspaceTools {
	t.Helper()
	root := t.TempDir()
	t.Setenv("MOBTERM_FIXTURE_PANE_COUNT", "1")
	write := func(name, script string) string {
		t.Helper()
		path := filepath.Join(root, name)
		if err := os.WriteFile(path, []byte("#!/bin/sh\nset -eu\n"+script), 0700); err != nil {
			t.Fatal(err)
		}
		return path
	}
	tmux := write("tmux", `
[ "$1 $2" = "-S /fixture.sock" ]
shift 2
if [ "$1" = "-V" ]; then
    echo 'tmux 3.5a'
    exit
fi
[ "$1 $2 $3 $4 $5" = "-N -u list-panes -a -F" ]
i=0
while [ "$i" -lt "${MOBTERM_FIXTURE_PANE_COUNT:-1}" ]; do
    printf '$1\tteam\t@2\tmain\t0\t1\t%%%d\t%d\t1\t8\t90:12:14\t3.5a\t/fixture.sock\n' "$i" "$i"
    i=$((i+1))
done
`)
	herdr := write("herdr", `
[ "$1 $2" = "--session team" ]
shift 2
if [ "$1" = "--version" ]; then
    echo 'herdr 0.9.3'
    exit
fi
[ "$*" = "session list --json" ]
echo '{"sessions":[{"name":"team","running":true,"private":"omitted"}]}'
`)
	return workspaceTools{Tmux: tmux, Herdr: herdr, TmuxSockets: []string{"/fixture.sock"}}
}

func listFrame(tmux, herdr string, managed bool) map[string]any {
	key := "executable"
	f := map[string]any{"v": 1}
	if managed {
		key = "tool"
		f["operation"], f["offset"] = "workspace.list", 0
	}
	f["tmux"] = map[string]string{key: tmux, "socket": "/fixture.sock"}
	f["herdr"] = map[string]string{key: herdr, "namespace": "team"}
	return f
}

func checkWorkspaceList(t *testing.T, raw []byte, tmuxErr, herdrErr string) {
	t.Helper()
	var response struct {
		V           int
		Operation   string
		Tmux, Herdr struct {
			V                int
			Operation, Error string
			Panes            []discoveryPane
			Sessions         []directorySession
		}
	}
	if json.Unmarshal(raw, &response) != nil || response.V != 1 || response.Operation != "workspace.list" ||
		response.Tmux.Error != tmuxErr || response.Herdr.Error != herdrErr || bytes.Contains(raw, []byte("omitted")) {
		t.Fatal("invalid combined response", response.Tmux.Error, response.Herdr.Error)
	}
	if side := response.Tmux; tmuxErr == "" && (side.V != 1 || side.Operation != "tmux.discovery" || len(side.Panes) != 1 || side.Panes[0].ServerIdentity != "90:12:14") {
		t.Fatal("tmux pane identity lost")
	}
	if side := response.Herdr; herdrErr == "" && (side.V != 1 || side.Operation != "herdr.list" || len(side.Sessions) != 1 || side.Sessions[0].Name != "team") {
		t.Fatal("Herdr session lost")
	}
}

func TestWorkspaceListSSH(t *testing.T) {
	tools := listFixture(t)
	t.Setenv("MOBTERM_CONFIG_DIR", filepath.Join(t.TempDir(), "uninitialized"))
	// A missing program must be distinct from an unusable installation.
	unusable := filepath.Join(t.TempDir(), "unusable")
	if err := os.WriteFile(unusable, []byte("#!/bin/sh\n"), 0600); err != nil {
		t.Fatal(err)
	}
	missing := framed(listFrame(unusable+".missing", unusable, false))
	var out, diag bytes.Buffer
	if run([]string{"discovery", "workspace.list", "--stdin-frame"}, bytes.NewReader(missing), &out, &diag) != 0 || diag.Len() != 0 {
		t.Fatal("framed CLI discovery failed")
	}
	checkWorkspaceList(t, out.Bytes(), "not_installed", "permission_denied")

	input := framed(listFrame(tools.Tmux, tools.Herdr, false))
	synctest.Test(t, func(t *testing.T) {
		result, err := discoverWorkspace(t.Context(), "workspace.list", bytes.NewReader(input))
		if err != nil {
			t.Fatal(err)
		}
		raw, _ := json.Marshal(result)
		checkWorkspaceList(t, raw, "", "")
	})
	for _, malformed := range [][]byte{
		append(input, 'x'),
		framed(listFrame("", tools.Herdr, false)),
		framed(listFrame(tools.Tmux, tools.Herdr, true)),
		framed(json.RawMessage(`{"v":2,"tmux":{"executable":"/a"},"herdr":{"namespace":"a","executable":"/c"}}`)),
		framed(json.RawMessage(`{"v":1,"tmux":{"executable":"/a"}}`)),
		framed(json.RawMessage(`{"v":1,"tmux":{"executable":"/a","executable":"/b"},"herdr":{"namespace":"a","executable":"/c"}}`)),
	} {
		if _, err := discoverWorkspace(t.Context(), "workspace.list", bytes.NewReader(malformed)); err == nil || err.Error() != "invalid_request" {
			t.Fatal("accepted malformed SSH frame", err)
		}
	}
}

func TestWorkspaceListSSHInvalidSelector(t *testing.T) {
	tools := listFixture(t)
	t.Setenv("MOBTERM_CONFIG_DIR", filepath.Join(t.TempDir(), "uninitialized"))
	unused := filepath.Join(t.TempDir(), "must-not-run")
	if err := os.WriteFile(unused, []byte("#!/bin/sh\n: > \"$0.called\"\nexit 1\n"), 0700); err != nil {
		t.Fatal(err)
	}
	badSocket := listFrame(unused, tools.Herdr, false)
	badSocket["tmux"].(map[string]string)["socket"] = ".tmux.sock"
	badNamespace := listFrame(tools.Tmux, unused, false)
	badNamespace["herdr"].(map[string]string)["namespace"] = ".."
	for _, tc := range []struct {
		name              string
		frame             map[string]any
		tmuxErr, herdrErr string
	}{
		{"relative socket", badSocket, "invalid_request", ""},
		{"invalid namespace", badNamespace, "", "invalid_request"},
		{"relative executable", listFrame("./tmux", tools.Herdr, false), "invalid_request", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var out, diag bytes.Buffer
			if run([]string{"discovery", "workspace.list", "--stdin-frame"}, bytes.NewReader(framed(tc.frame)), &out, &diag) != 0 || diag.Len() != 0 {
				t.Fatal("selector invalidated the entire query")
			}
			checkWorkspaceList(t, out.Bytes(), tc.tmuxErr, tc.herdrErr)
			if _, err := os.Stat(unused + ".called"); !errors.Is(err, os.ErrNotExist) {
				t.Fatal("ran a command with an invalid selector")
			}
		})
	}
}

func TestWorkspaceListTimeout(t *testing.T) {
	for _, tc := range []struct {
		name    string
		slow    int
		missing bool
		want    time.Duration
	}{
		{"slow tmux", 0, false, 500 * time.Millisecond},
		{"slow Herdr", 1, false, 500 * time.Millisecond},
		{"no usable result", 0, true, 1500 * time.Millisecond},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				start := time.Now()
				bothStarted := make(chan struct{})
				result, err := discoverWorkspaceList(t.Context(), workspacePageBytes, func(ctx context.Context, i int) (map[string]any, error) {
					if i == tc.slow {
						close(bothStarted)
						<-ctx.Done()
						return nil, ctx.Err()
					}
					<-bothStarted
					if tc.missing {
						return nil, errors.New("not_installed")
					}
					return map[string]any{"operation": workspaceListBackends[i].operation}, nil
				})
				if elapsed := time.Since(start); err != nil || elapsed != tc.want {
					t.Fatal("incorrect workspace timeout", elapsed, err)
				}
				slow := result[workspaceListBackends[tc.slow].key].(map[string]any)
				fast := result[workspaceListBackends[1-tc.slow].key].(map[string]any)
				if slow["error"] != "query_timeout" || tc.missing && fast["error"] != "not_installed" ||
					!tc.missing && fast["operation"] != workspaceListBackends[1-tc.slow].operation {
					t.Fatal("incorrect partial result", result)
				}
			})
		})
	}
}

func TestWorkspaceListLargeFirstResultKeepsPeerBudget(t *testing.T) {
	for _, tc := range []struct {
		name        string
		bytes       int
		delay, want time.Duration
		peerError   string
	}{
		{"large directory", workspacePageBytes + 1, 750 * time.Millisecond, 750 * time.Millisecond, ""},
		{"envelope over limit", workspacePageBytes - 32, 750 * time.Millisecond, 750 * time.Millisecond, ""},
		{"shared deadline", workspacePageBytes + 1, 2 * time.Second, 1500 * time.Millisecond, "query_timeout"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				start := time.Now()
				result, err := discoverWorkspaceList(t.Context(), workspacePageBytes, func(ctx context.Context, i int) (map[string]any, error) {
					if i == 0 {
						return map[string]any{"panes": strings.Repeat("a", tc.bytes)}, nil
					}
					select {
					case <-ctx.Done():
						return nil, ctx.Err()
					case <-time.After(tc.delay):
						return map[string]any{"sessions": []directorySession{}}, nil
					}
				})
				if elapsed := time.Since(start); err != nil || elapsed != tc.want {
					t.Fatal("incorrect peer budget", elapsed, err)
				}
				if result["tmux"].(map[string]any)["error"] != "page_required" {
					t.Fatal("large directory did not request pagination")
				}
				peer := result["herdr"].(map[string]any)
				if tc.peerError == "" && peer["sessions"] == nil || tc.peerError != "" && peer["error"] != tc.peerError {
					t.Fatal("unexpected peer result", peer)
				}
			})
		})
	}
}

func TestWorkspaceListCancellation(t *testing.T) {
	blocked := filepath.Join(t.TempDir(), "blocked")
	if err := os.WriteFile(blocked, []byte("#!/bin/sh\nsleep 15 &\nwait\n"), 0700); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()
	start := time.Now()
	if _, err := discoverWorkspace(ctx, "workspace.list", bytes.NewReader(framed(listFrame(blocked, blocked, false)))); err == nil || time.Since(start) > 3*time.Second {
		t.Fatal("caller cancellation did not stop the read")
	}
}

func TestWorkspaceListLimits(t *testing.T) {
	for _, tc := range []struct {
		tmux, herdr         int
		tmuxPage, herdrPage bool
	}{
		{256, 1, true, false},
		{1, 256, false, true},
		{256, 256, true, true},
	} {
		result, err := fitWorkspaceList(map[string]any{
			"v": 1, "operation": "workspace.list",
			"tmux":  map[string]any{"panes": strings.Repeat("a", tc.tmux)},
			"herdr": map[string]any{"sessions": strings.Repeat("b", tc.herdr)},
		}, 128)
		if err != nil || (result["tmux"].(map[string]any)["error"] == "page_required") != tc.tmuxPage ||
			(result["herdr"].(map[string]any)["error"] == "page_required") != tc.herdrPage {
			t.Fatal("large result displaced an available directory")
		}
	}
}

func TestRuntimeWorkspaceListUserHerdr(t *testing.T) {
	fx := newReplyFixture(t)
	synctest.Test(t, func(t *testing.T) {
		r := businessRuntimeFixture(t, fx, []string{runtimeWorkspaceCapability})
		// A supervised process can have a smaller PATH than an SSH login.
		tools := listFixture(t)
		home, search := filepath.Dir(tools.Herdr), t.TempDir()
		t.Setenv("HOME", home)
		t.Setenv("PATH", search)
		bin := filepath.Join(home, ".local", "bin")
		if err := os.MkdirAll(bin, 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(tools.Herdr, filepath.Join(bin, "herdr")); err != nil {
			t.Fatal(err)
		}
		read := func(frame any) []byte {
			t.Helper()
			request := watchRequest(t, r, fx.pairs[0], runtimeWorkspaceCapability, "read", frame)
			_, reply, _ := callBusinessFixture(t, fx, r, request)
			var page struct {
				Data   []byte
				Digest string
			}
			if !reply.OK || json.Unmarshal(reply.Result, &page) != nil || page.Digest != digest(string(page.Data)) {
				t.Fatal("missing authenticated directory page", reply.Error)
			}
			return page.Data
		}
		frame := listFrame("tmux", "herdr", true)
		delete(frame["tmux"].(map[string]string), "socket")
		checkWorkspaceList(t, read(frame), "not_installed", "")
		single := runtimeWorkspaceFrame{V: 1, Operation: "herdr.list", Tool: "herdr", Namespace: "team"}
		var directory struct {
			Operation, Version string
			Sessions           []directorySession
		}
		if json.Unmarshal(read(single), &directory) != nil || directory.Operation != "herdr.list" ||
			directory.Version != "herdr 0.9.3" || len(directory.Sessions) != 1 || directory.Sessions[0].Name != "team" {
			t.Fatal("user installation missing from single-tool read")
		}
		want := runtimeDirectoryDigest(map[string]any{"sessions": directory.Sessions})
		if got := watchDirectory(t.Context(), fx.s, single); got != want || os.Getenv("PATH") != search {
			t.Fatal("directory watch lost the user installation or changed PATH")
		}
	})
}

func TestWorkspaceListHerdrSelection(t *testing.T) {
	home, search := t.TempDir(), t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("PATH", search)
	bin := filepath.Join(home, ".local", "bin")
	if err := os.MkdirAll(bin, 0700); err != nil {
		t.Fatal(err)
	}
	local := filepath.Join(bin, "herdr")
	primary := filepath.Join(search, "herdr")
	f := runtimeWorkspaceFrame{V: 1, Operation: "herdr.list", Tool: "herdr", Namespace: "default"}
	checkError := func(selection string, tools workspaceTools, code string) {
		t.Helper()
		frame := f
		frame.Tool = selection
		q, err := frame.query(tools)
		if err == nil {
			_, err = q.discover(t.Context(), frame.Operation)
		}
		if err == nil || err.Error() != code {
			t.Fatalf("expected %s, got %v", code, err)
		}
	}
	checkError("herdr", workspaceTools{}, "not_installed")
	writeLayoutFile(t, local, []byte("#!/bin/sh\necho 'herdr 0.9.5'\n"), 0700)
	if got := doctorWorkspaceTool(t.Context(), "herdr", true); got.Status != "pass" ||
		got.Reason != "tool_in_user_bin" || got.Details["version"] != "0.9.5" {
		t.Fatal("Doctor failed to find the user installation")
	}
	checkError("/unbound", workspaceTools{}, "workspace_binding_invalid")
	checkError(local, workspaceTools{}, "workspace_binding_invalid")
	checkError("herdr", workspaceTools{Herdr: filepath.Join(home, "missing")}, "not_installed")
	if err := os.Symlink("missing", primary); err != nil {
		t.Fatal(err)
	}
	checkError("herdr", workspaceTools{}, "permission_denied")
	if err := os.Remove(primary); err != nil {
		t.Fatal(err)
	}
	writeLayoutFile(t, primary, []byte("#!/bin/sh\necho 'herdr 0.9.0'\n"), 0600)
	checkError("herdr", workspaceTools{}, "permission_denied")
	if err := os.Chmod(primary, 0700); err != nil {
		t.Fatal(err)
	}
	checkError("herdr", workspaceTools{}, "target_version_below_minimum")
	checkError("herdr", workspaceTools{Herdr: filepath.Join(home, "missing")}, "not_installed")
	if got := doctorWorkspaceTool(t.Context(), "herdr", true); got.Reason != "target_version_below_minimum" {
		t.Fatal("Doctor masked the PATH version")
	}
	t.Setenv("PATH", t.TempDir())
	if err := os.Chmod(local, 0600); err != nil {
		t.Fatal(err)
	}
	checkError("herdr", workspaceTools{}, "permission_denied")
	if err := os.Chmod(local, 0770); err != nil {
		t.Fatal(err)
	}
	checkError("herdr", workspaceTools{}, "permission_denied")
	if got := doctorWorkspaceTool(t.Context(), "herdr", false); got.Reason != "tool_unavailable" {
		t.Fatal("Doctor accepted an unsafe user installation")
	}
}

func TestRuntimeWorkspaceListMissingTools(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("PATH", dir)
	f := runtimeWorkspaceFrame{V: 1, Operation: "tmux.discovery", Tool: "tmux"}
	check := func(want string) {
		t.Helper()
		if _, err := f.query(workspaceTools{}); err == nil || err.Error() != want {
			t.Fatal("wrong missing-tool classification", err)
		}
	}
	check("not_installed")
	if err := os.WriteFile(filepath.Join(dir, "tmux"), []byte("#!/bin/sh\n"), 0600); err != nil {
		t.Fatal(err)
	}
	check("permission_denied")
	f.Tool = "/unbound"
	check("workspace_binding_invalid")
}

func TestRuntimeWorkspaceList(t *testing.T) {
	fx := newReplyFixture(t)
	// Test the wire contract independently of process startup under Race.
	synctest.Test(t, func(t *testing.T) {
		tools := listFixture(t)
		if err := fx.s.writeJSON("workspace-tools.json", tools); err != nil {
			t.Fatal(err)
		}
		r := businessRuntimeFixture(t, fx, []string{runtimeWorkspaceCapability})
		p := fx.pairs[0]
		transport := fx.api.Client.Transport
		grants := 0
		fx.api.Client.Transport = releaseTransport(func(req *http.Request) (*http.Response, error) {
			if strings.Contains(req.URL.Path, "/grants/") {
				grants++
			}
			return transport.RoundTrip(req)
		})
		reads := make(chan runtimeWatch, 4)
		ctx := context.WithValue(t.Context(), runtimeWatchContextKey{}, runtimeWatchSink(reads))
		request := func(frame any) runtimeBusinessReply {
			t.Helper()
			e := watchRequest(t, r, p, runtimeWorkspaceCapability, "read", frame)
			raw, _ := json.Marshal(e)
			receipt, err := handleRuntimeBusiness(ctx, fx.s, digest(r.APIURL), r, fx.api, raw)
			if err != nil {
				t.Fatal(err)
			}
			reply, _ := businessResultFixture(t, p, receipt)
			return reply
		}
		query := func(frame any, tmuxErr, herdrErr string) {
			t.Helper()
			reply := request(frame)
			var page struct {
				V, Offset, Size int
				Digest          string
				Data            []byte
			}
			if !reply.OK || json.Unmarshal(reply.Result, &page) != nil || page.V != 1 || page.Offset != 0 ||
				page.Size != len(page.Data) || page.Size > workspacePageBytes || page.Digest != digest(string(page.Data)) {
				t.Fatal("invalid encrypted page", reply.Error)
			}
			checkWorkspaceList(t, page.Data, tmuxErr, herdrErr)
		}
		frame := listFrame("tmux", "herdr", true)
		query(frame, "", "")
		if grants != 1 || len(reads) != 2 {
			t.Fatal("expected one grant read and two watch leases", grants, len(reads))
		}
		for _, backend := range workspaceListBackends {
			watch := <-reads
			if watch.topic != "workspace" || watch.pair != p.PairID || watch.workspace.Operation != backend.operation ||
				watch.digest == "" || watch.digest != watchDirectory(ctx, fx.s, watch.workspace) {
				t.Fatal("invalid watch identity or initial digest")
			}
		}
		query(listFrame("/unbound", "herdr", true), "workspace_binding_invalid", "")
		if len(reads) != 1 || (<-reads).workspace.Operation != "herdr.list" {
			t.Fatal("failed binding gained a watch")
		}
		unbound := listFrame("tmux", "/other", true)
		unbound["tmux"].(map[string]string)["socket"] = "/not-allowed"
		query(unbound, "workspace_binding_invalid", "workspace_binding_invalid")
		if len(reads) != 0 {
			t.Fatal("unbound targets gained a watch")
		}
		for key, value := range map[string]any{
			"tool": "tmux", "socket": "/fixture.sock", "digest": digest("x"), "offset": workspacePageBytes,
			"operation": "workspace.future", "herdr": map[string]any{"tool": "herdr", "namespace": "team", "socket": "/fixture.sock"},
		} {
			invalid := listFrame("tmux", "herdr", true)
			invalid[key] = value
			if reply := request(invalid); reply.OK || reply.Error != "runtime_workspace_invalid" {
				t.Fatal("bad frame accepted", key)
			}
		}
		if grants != 3 || len(reads) != 0 {
			t.Fatal("rejected read contacted the grant service or registered a watch")
		}
		t.Setenv("MOBTERM_FIXTURE_PANE_COUNT", "320")
		query(frame, "page_required", "")
		if len(reads) != 1 || (<-reads).workspace.Operation != "herdr.list" {
			t.Fatal("truncated response gained a watch")
		}
		legacy := runtimeWorkspaceFrame{V: 1, Operation: "tmux.discovery", Tool: "tmux", Socket: "/fixture.sock"}
		var assembled []byte
		for {
			reply := request(legacy)
			var page struct {
				Offset, Size int
				Digest       string
				Data         []byte
			}
			if !reply.OK || json.Unmarshal(reply.Result, &page) != nil || page.Offset != legacy.Offset || len(page.Data) == 0 || page.Size <= workspacePageBytes {
				t.Fatal("large side could not resume using its original pages")
			}
			assembled = append(assembled, page.Data...)
			if len(assembled) == page.Size {
				if page.Digest != digest(string(assembled)) {
					t.Fatal("legacy digest changed")
				}
				break
			}
			legacy.Digest, legacy.Offset = page.Digest, len(assembled)
		}
		if len(reads) != 1 || (<-reads).workspace.Operation != "tmux.discovery" {
			t.Fatal("legacy page did not restore exactly one watch")
		}
		fx.api.Client.Transport = releaseTransport(func(*http.Request) (*http.Response, error) {
			return &http.Response{StatusCode: http.StatusForbidden, Body: http.NoBody, Header: make(http.Header)}, nil
		})
		if reply := request(frame); reply.OK || reply.Error != "runtime_cloud_grant_unconfirmed" || len(reads) != 0 {
			t.Fatal("combined lookup survived grant denial")
		}
	})
}
