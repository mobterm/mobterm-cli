package cli

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func openCodeIsolate(t *testing.T) (string, string) {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("OPENCODE_DB", "")
	t.Setenv("XDG_STATE_HOME", filepath.Join(home, "state"))
	t.Setenv("XDG_DATA_HOME", filepath.Join(home, "data"))
	files := []string{filepath.Join(home, "state", "opencode", "service.json"), filepath.Join(home, "data", "opencode", "opencode.db")}
	for _, path := range files {
		if os.MkdirAll(filepath.Dir(path), 0700) != nil || os.WriteFile(path, nil, 0600) != nil {
			t.Fatal("fixture files")
		}
	}
	return files[0], files[1]
}

func TestExternalOpenCodeRegistration(t *testing.T) {
	path, _ := openCodeIsolate(t)
	record := openCodeRegistration{PID: os.Getpid(), Version: "2.6.6", Password: "fixture", URL: "http://127.0.0.1:4321"}
	write := func(r openCodeRegistration, ok bool) {
		t.Helper()
		b, err := json.Marshal(r)
		if err != nil || os.WriteFile(path, b, 0600) != nil {
			t.Fatal("record")
		}
		if _, got := openCodeServiceRecord(); got != ok {
			t.Fatal("incorrect discovery admission")
		}
	}
	write(record, true)
	for _, endpoint := range []string{"https://127.0.0.1:80", "http://localhost:5555", "http://0.0.0.0:4444", "http://127.0.0.1:1234@192.0.2.100:9999", "http://127.0.0.1:22/api", "http://127.0.0.1:0"} {
		bad := record
		bad.URL = endpoint
		write(bad, false)
	}
	old := record
	old.Version = "2.0.5"
	write(old, false)
	if os.Chmod(path, 0644) != nil {
		t.Fatal("mode")
	}
	write(record, false)
	if os.Chmod(path, 0600) != nil || os.Rename(path, path+".real") != nil || os.Symlink(path+".real", path) != nil {
		t.Fatal("symlink")
	}
	if _, ok := openCodeServiceRecord(); ok {
		t.Fatal("followed link")
	}
}

func TestExternalOpenCodeSSE(t *testing.T) {
	var got []string
	readOpenCodeSSE(strings.NewReader(":ready\r\nevent: message\r\ndata: {\"type\":\"session.execution.started\",\r\ndata:\"id\":\"evt_ok\"}\r\n\r\ndata: not json\n\ndata: {\"id\":\"evt_partial\"}\n"), nil, func(p openCodePacket) bool { got = append(got, p.ID); return true })
	readOpenCodeSSE(io.MultiReader(strings.NewReader("data: "), strings.NewReader(strings.Repeat(" ", 1<<20)), strings.NewReader("{\"id\":\"evt_huge\"}\n\n")), nil, func(p openCodePacket) bool { got = append(got, p.ID); return true })
	if !slices.Equal(got, []string{"evt_ok"}) {
		t.Fatal("accepted an incomplete or oversized event")
	}
}

// Exercise the actual socket and executable checks with a private synthetic
// service. The copied test image has no OpenCode installation or user data.
func TestExternalOpenCodeSharedServer(t *testing.T) {
	recordPath, database := openCodeIsolate(t)
	ctx, cancel := context.WithTimeout(t.Context(), 25*time.Second)
	defer cancel()
	binary, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	src, err := os.Open(binary)
	if err != nil {
		t.Fatal(err)
	}
	defer src.Close()
	target := filepath.Join(t.TempDir(), "opencode")
	dst, err := os.OpenFile(target, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0700)
	if err != nil {
		t.Fatal(err)
	}
	_, err = io.Copy(dst, src)
	if dst.Close() != nil || err != nil {
		t.Fatal("copy fixture service")
	}
	cmd := exec.CommandContext(ctx, target, "-test.run=^TestOpenCodeSyntheticPeer$")
	cmd.Env = []string{"HOME=" + os.Getenv("HOME"), "PATH=/usr/bin:/bin", "MOBTERM_OPENCODE_FIXTURE_DB=" + database}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err = cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { cancel(); _ = cmd.Wait() }()
	endpoint, err := bufio.NewReader(stdout).ReadString('\n')
	if err != nil {
		t.Fatal(err)
	}
	record := openCodeRegistration{PID: cmd.Process.Pid, URL: strings.TrimSpace(endpoint), ID: "server", Password: "fixture", Version: "2.6.6"}
	b, _ := json.Marshal(record)
	if os.WriteFile(recordPath, b, 0600) != nil {
		t.Fatal("registration")
	}

	// The wrong server could take a stale record's port. It must receive
	// neither a credential nor a request, even with the right PID on disk.
	var received atomic.Bool
	other := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { received.Store(true) }))
	defer other.Close()
	wrong := record
	wrong.URL = other.URL
	bad, _ := json.Marshal(wrong)
	if os.WriteFile(recordPath, bad, 0600) != nil {
		t.Fatal("registration")
	}
	if openCodeConnect(ctx) != nil || received.Load() {
		t.Fatal("contacted unrelated listener")
	}
	if os.WriteFile(recordPath, b, 0600) != nil {
		t.Fatal("registration")
	}
	events := make(chan externalEvent, 16)
	done := make(chan struct{})
	go func() {
		defer close(done)
		observeOpenCode(ctx, Store{}, func(e externalEvent) {
			select {
			case events <- e:
			case <-ctx.Done():
			}
		})
	}()
	next := func(state, id string) externalEvent {
		t.Helper()
		select {
		case e := <-events:
			if e.Agent != "opencode" || e.Session != "ses_verified" || e.Storage != workspaceOpenCodeDB() || e.State != state || e.EventID != id || e.logical() == "" {
				t.Fatalf("unexpected event state %q", e.State)
			}
			return e
		case <-ctx.Done():
			t.Fatalf("missing %s", state)
			return externalEvent{}
		}
	}
	next("running", "evt_start")
	approval := next("waiting_approval", "evt_permission")
	form := next("waiting_input", "evt_form")
	if approval.RequestID != "per_one" || !approval.Live(ctx) || form.RequestID != "form_one" || !form.Live(ctx) {
		t.Fatal("pending requests unverified")
	}
	if os.WriteFile(database+".finish", nil, 0600) != nil {
		t.Fatal("fixture advance")
	}
	next("turn_completed", "evt_complete")
	if approval.Live(ctx) || form.Live(ctx) {
		t.Fatal("old source survived disconnect")
	}
	cancel()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("observer did not stop")
	}
}

func TestOpenCodeSyntheticPeer(t *testing.T) {
	path := os.Getenv("MOBTERM_OPENCODE_FIXTURE_DB")
	if path == "" {
		t.Skip("subprocess helper")
	}
	db, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	start := time.Now().UnixMilli() - 5000
	_, finishErr := os.Stat(path + ".finish")
	if !os.IsNotExist(finishErr) {
		t.Fatal("fixture already finished")
	}
	finished := func() bool { _, err := os.Stat(path + ".finish"); return err == nil }
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		username, password, ok := r.BasicAuth()
		if !ok || username != "opencode" || password != "fixture" || r.Method != "GET" {
			w.WriteHeader(403)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/info":
			fmt.Fprintf(w, `{"pid":%d,"version":"2.6.6"}`, os.Getpid())
		case "/api/event":
			if !slices.Contains(r.URL.Query()["types"], "form.created") {
				w.WriteHeader(400)
				return
			}
			w.Header().Set("Content-Type", "text/event-stream")
			send := func(data string) {
				fmt.Fprintf(w, "data: %s\n\n", data)
				w.(http.Flusher).Flush()
			}
			send(`{"type":"server.connected","data":{}}`)
			if finished() {
				<-r.Context().Done()
				return
			}
			send(fmt.Sprintf(`{"id":"evt_child","type":"session.execution.started","created":%d,"data":{"sessionID":"ses_child01"},"durable":{"version":1,"aggregateID":"ses_child01","seq":1}}`, start))
			send(fmt.Sprintf(`{"id":"evt_start","type":"session.execution.started","created":%d,"data":{"sessionID":"ses_verified"},"durable":{"version":1,"aggregateID":"ses_verified","seq":1}}`, start))
			send(fmt.Sprintf(`{"id":"evt_wrong","type":"permission.asked","created":%d,"data":{"id":"per_gone","sessionID":"ses_verified"}}`, start+1))
			send(fmt.Sprintf(`{"id":"evt_wrong","type":"permission.asked","created":%d,"location":{"directory":"/other"},"data":{"id":"per_one","sessionID":"ses_verified"}}`, start+1))
			send(fmt.Sprintf(`{"id":"evt_permission","type":"permission.asked","created":%d,"data":{"id":"per_one","sessionID":"ses_verified"}}`, start+2))
			send(fmt.Sprintf(`{"id":"evt_form","type":"form.created","created":%d,"data":{"form":{"id":"form_one","sessionID":"ses_verified"}}}`, start+3))
			for !finished() {
				select {
				case <-r.Context().Done():
					return
				case <-time.After(25 * time.Millisecond):
				}
			}
			// Drop the SSE before sending a terminal frame. The next
			// subscription must recover that execution from its idle marker.
		case "/api/session/active":
			fmt.Fprint(w, `{"data":{}}`)
		case "/api/session/ses_verified":
			if !finished() {
				fmt.Fprintf(w, `{"data":{"id":"ses_verified","location":{"directory":"/project"},"time":{"busy":%d}}}`, start)
				return
			}
			fmt.Fprintf(w, `{"data":{"id":"ses_verified","location":{"directory":"/project"},"time":{"busy":%d,"idle":%d},"outcome":"succeeded"}}`, start, start+100)
		case "/api/session/ses_child01":
			fmt.Fprintf(w, `{"data":{"id":"ses_child01","parentID":"ses_verified","location":{"directory":"/project"},"time":{"busy":%d}}}`, start)
		case "/api/session/ses_verified/message":
			if !finished() || r.URL.Query().Get("type") != "idle" {
				w.WriteHeader(404)
				return
			}
			fmt.Fprintf(w, `{"data":[{"id":"msg_complete","type":"idle","outcome":"succeeded","time":{"created":%d}}]}`, start+100)
		case "/api/session/ses_verified/permission":
			fmt.Fprint(w, `{"data":[{"id":"per_one","sessionID":"ses_verified"}]}`)
		case "/api/session/ses_verified/form":
			fmt.Fprint(w, `{"data":[{"id":"form_one","sessionID":"ses_verified"}]}`)
		default:
			w.WriteHeader(404)
		}
	}))
	defer server.Close()
	fmt.Println(server.URL)
	<-time.After(30 * time.Second)
}

// A terminal event is never enough on its own. Check both the root and
// the latest committed marker, including servers predating the idle filter.
func TestExternalOpenCodeTerminalProof(t *testing.T) {
	path, storage := openCodeIsolate(t)
	var busy, idle atomic.Int64
	created := time.Now().UnixMilli() - 20
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/session/ses_closed":
			fmt.Fprintf(w, `{"data":{"id":"ses_closed","time":{"busy":%d,"idle":%d},"outcome":"succeeded","location":{"directory":"/fixture"}}}`, busy.Load(), idle.Load())
		case "/api/session/ses_closed/message":
			q := r.URL.Query()
			if q.Get("order") != "desc" || q.Get("limit") != "1" || (q.Get("type") == "idle") != (busy.Load() != 0) {
				w.WriteHeader(400)
				return
			}
			fmt.Fprintf(w, `{"data":[{"type":"idle","id":"msg_latest","outcome":"succeeded","time":{"created":%d}}]}`, created)
		default:
			w.WriteHeader(404)
		}
	}))
	defer server.Close()
	record := openCodeRegistration{PID: os.Getpid(), Version: "2.6.6", Password: "fixture", URL: server.URL}
	b, _ := json.Marshal(record)
	if os.WriteFile(path, b, 0600) != nil {
		t.Fatal("registration")
	}
	birth, err := processIdentity(record.PID)
	if err != nil {
		t.Fatal(err)
	}
	c := &openCodeService{ctx: t.Context(), record: record, birth: birth, storage: storage, fileID: workspaceFileIdentity(storage), client: server.Client()}
	emitted := 0
	o := openCodeObserver{emit: func(e externalEvent) {
		if e.State != "turn_completed" || e.EventID != "evt_latest" || e.At != created/1000 {
			t.Fatal("bad completion")
		}
		emitted++
	}}
	var p openCodePacket
	p.Type = "session.execution.succeeded"
	p.Created = created
	p.Data.SessionID = "ses_closed"
	p.Durable.AggregateID = p.Data.SessionID
	p.Durable.Version = 1
	p.ID = "evt_latest"
	idle.Store(created)
	o.accept(c, p) // no sequence
	n := int64(2)
	p.Durable.Seq = &n
	p.ID = "evt_other"
	o.accept(c, p) // old message
	p.ID = "evt_latest"
	busy.Store(created + 1)
	o.accept(c, p) // a new execution is active
	if emitted != 0 {
		t.Fatal("stale or incomplete completion")
	}
	busy.Store(created - 1)
	o.accept(c, p)
	busy.Store(0)
	o.accept(c, p)
	if emitted != 2 {
		t.Fatal("missing completion on current or early V2 server")
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	o.accept(c, p)
	if emitted != 2 {
		t.Fatal("accepted removed registration")
	}
}
