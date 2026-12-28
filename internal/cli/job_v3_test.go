package cli

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

func quickV3(p Pair, n int, command, mode, dir string) quickStart {
	q := quickTestStart(p, n, command)
	q.SubmitProtocol = 3
	q.Mode = mode
	q.WorkingDirectory = &dir
	q.LoadLoginEnvironment = new(bool)
	q.Environment = &map[string]string{"EXAMPLE_NAME": "sample value"}
	q.PairID, q.EventID, q.NotificationAuthority = "", "", nil
	q.RequestDigest = q.digest()
	return q
}

func TestRuntimeQuickV3Authorization(t *testing.T) {
	p := testPair("install_fixture_0000000000000001", "https://fixture.invalid")
	if validRuntimeCapabilities([]string{runtimeExecuteCapability}) || validRuntimeCapabilities([]string{runtimeSubmitV2}) ||
		!validRuntimeCapabilities([]string{runtimeExecuteCapability, runtimeJobCapability, runtimeSubmitV2}) {
		t.Fatal("result grant dependency")
	}
	for _, mode := range []string{"foreground", "background"} {
		q := quickV3(p, 377, "true", mode, "~/work")
		for _, capability := range []string{"quick.submit/v1", runtimeExecuteCapability, runtimeSubmitV2} {
			e := runtimeBusinessEnvelope{Capability: capability, PairID: p.PairID, InstallationID: p.InstallationID}
			raw, _ := json.Marshal(quickRelayFrame(t, q))
			_, err := parseRuntimeQuickStart(raw, e, p)
			if (err == nil) != (capability == q.capability()) {
				t.Fatal("route admitted wrong job", mode, capability)
			}
		}
	}
	for _, bad := range []func(*quickStart){
		func(q *quickStart) {
			q.NotificationAuthority = &quickNotificationAuthority{p.APIURL, 1, 1}
			q.PairID, q.EventID = p.PairID, randomID()
		},
		func(q *quickStart) { q.Mode = "unknown" },
		func(q *quickStart) { q.Environment = nil },
		func(q *quickStart) { *q.WorkingDirectory = "relative" },
		func(q *quickStart) { (*q.Environment)["OK"] = strings.Repeat("a", 8192) },
		func(q *quickStart) { (*q.Environment)["BAD"] = "a\x00b" },
	} {
		q := quickV3(p, 377, "true", "foreground", "")
		bad(&q)
		q.RequestDigest = q.digest()
		if q.validate() == nil {
			t.Fatal("invalid v3 accepted")
		}
	}
	for _, name := range []string{"LD_PRELOAD", "SSH_AUTH_SOCK", "DYLD_INSERT_LIBRARIES", "MOBTERM_CONFIG_DIR", "BASH_ENV", "ENV", "PATH", "1FOO", "A-B", "ZDOTDIR", "HOME"} {
		if validQuickVariable(name) {
			t.Fatal("allowed reserved key", name)
		}
	}
	q := quickV3(p, 377, "true", "foreground", "")
	*q.LoadLoginEnvironment = true
	if q.validate() == nil {
		t.Fatal("changed environment kept original digest")
	}
}

func TestQuickLoginEnvironment(t *testing.T) {
	for _, shell := range []string{"/bin/bash", "/bin/zsh", "/bin/sh", "/bin/dash"} {
		t.Run(filepath.Base(shell), func(t *testing.T) {
			if _, err := os.Stat(shell); err != nil {
				t.Skip("shell unavailable")
			}
			home := t.TempDir()
			dir := filepath.Join(home, "working dir")
			tool := filepath.Join(home, ".tool path")
			for _, d := range []string{dir, tool} {
				if err := os.Mkdir(d, 0700); err != nil {
					t.Fatal(err)
				}
			}
			rc := ".profile"
			if shell == "/bin/bash" {
				rc = ".bash_profile"
			}
			if shell == "/bin/zsh" {
				rc = ".zshrc"
			}
			script := `printf 'login banner\n'
 export PATH="$HOME/.tool path:$PATH"
 export NVM_BIN="$HOME/.tool path"
 export SECRET_SHOULD_NOT_BE_IMPORTED=synthetic
 `
			if err := os.WriteFile(filepath.Join(home, rc), []byte(script), 0600); err != nil {
				t.Fatal(err)
			}
			q := quickV3(Pair{}, 1, "true", "foreground", "~/working dir")
			*q.LoadLoginEnvironment = true
			t.Setenv("MOBTERM_QC_PARENT_ONLY", "synthetic")
			a := quickAccount{name: "example", home: home, shell: shell}
			launch, err := resolveQuickLaunch(t.Context(), q, a)
			if err != nil {
				t.Fatal(err)
			}
			if launch.Directory != dir || !slices.Contains(launch.Env, "NVM_BIN="+tool) || !slices.Contains(launch.Env, "EXAMPLE_NAME=sample value") ||
				!slices.ContainsFunc(launch.Env, func(v string) bool { return strings.HasPrefix(v, "PATH="+tool+":") }) ||
				slices.ContainsFunc(launch.Env, func(v string) bool { return strings.Contains(v, "synthetic") }) {
				t.Fatal("unexpected environment")
			}
			if err := os.WriteFile(filepath.Join(tool, "synthetic-tool"), []byte("#!/bin/sh\nprintf '%s' \"$EXAMPLE_NAME\"\n"), 0700); err != nil {
				t.Fatal(err)
			}
			a.launch = launch
			child, err := startQuickChild(shell, "synthetic-tool", &a)
			if err != nil {
				t.Fatal(err)
			}
			state, err := child.process.Wait()
			child.drain()
			body, _, _ := child.tail.snapshot()
			if err != nil || !state.Success() || string(body) != "sample value" {
				t.Fatal("tool not found via login PATH", err)
			}
			if err := os.WriteFile(filepath.Join(home, rc), []byte("exit 0\n"), 0600); err != nil {
				t.Fatal(err)
			}
			if _, err := resolveQuickLaunch(t.Context(), q, a); err == nil {
				t.Fatal("missing capture accepted")
			}
			*q.LoadLoginEnvironment = false
			if _, err := resolveQuickLaunch(t.Context(), q, a); err != nil {
				t.Fatal("login opt out", err)
			}
		})
	}
}

func TestQuickOutputArchive(t *testing.T) {
	s, p := quickTestPair(t)
	q := quickV3(p, 381, "true", "foreground", "")
	key, _ := decode64(q.ResultKey, 32)
	h := new(quickHistory)
	h.append([]byte("dropped"), false)
	h.append(bytes.Repeat([]byte{'x'}, quickOutputLimit-17), true)
	h.append([]byte("abcdefghijklmnopq"), false)
	now := time.Now().Unix()
	raw, err := h.archive(q.quickResultIdentity, now, key)
	if err != nil || bytes.Contains(raw, []byte("abcdefghijklmnopq")) {
		t.Fatal("archive", err)
	}
	if err = saveQuickArchive(s, q.quickResultIdentity, raw, now); err != nil {
		t.Fatal(err)
	}
	r := quickJobRecord{quickJobReply: quickJobReply{quickResultIdentity: q.quickResultIdentity, OccurredAt: now}}
	for _, off := range []int64{0, 7, 29, quickOutputPage + 15, h.seen - 23, h.seen - 17, h.seen} {
		out, err := readQuickArchive(s, r, key, quickPageRequest{offset: off, maxBytes: quickOutputPage})
		if err != nil {
			t.Fatal(off, err)
		}
		want, _ := h.page(off)
		if out.Offset != want.Offset || out.Seen != want.Seen || !bytes.Equal(out.Output, want.Output[:len(out.Output)]) {
			t.Fatal("non-contiguous page", off)
		}
		for i := range out.Output {
			if (out.Mask[i/8]^want.Mask[i/8])&(1<<uint(i%8)) != 0 {
				t.Fatal("different stream", off)
			}
		}
	}
	raw[len(raw)-1] ^= 1
	if err := atomicWrite(filepath.Join(s.Dir, q.archiveName()), raw, 0600); err != nil {
		t.Fatal(err)
	}
	if _, err = readQuickArchive(s, r, key, quickPageRequest{offset: h.seen, maxBytes: quickOutputPage}); err == nil {
		t.Fatal("unauthenticated terminal page")
	}
}

func TestQuickArchiveTail(t *testing.T) {
	s, p := quickTestPair(t)
	q := quickV3(p, 382, "true", "foreground", "")
	key, _ := decode64(q.ResultKey, 32)
	now := time.Now().Unix()
	r := quickJobRecord{quickJobReply: quickJobReply{quickResultIdentity: q.quickResultIdentity, OccurredAt: now}}
	h := new(quickHistory)
	for i := range quickOutputPage*2 + 29 {
		h.append([]byte{byte(i % 251)}, i%5 == 1 || i%7 == 0)
	}
	raw, err := h.archive(q.quickResultIdentity, now, key)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(s.Dir, q.archiveName())
	if err := atomicWrite(path, raw, 0600); err != nil {
		t.Fatal(err)
	}
	for _, limit := range []int{1, 29, 30, 42, 8191, 65536} {
		for _, offset := range []int64{0, h.seen - 34, h.seen - 1, h.seen} {
			req := quickPageRequest{offset: offset, maxBytes: limit, tail: true}
			got, err := readQuickArchive(s, r, key, req)
			want, _ := h.page(max(offset, h.seen-int64(limit)))
			if err != nil || got.Seen != want.Seen || got.Offset != want.Offset ||
				!bytes.Equal(got.Output, want.Output) || !bytes.Equal(got.Mask, want.Mask) {
				t.Fatal("tail data or mask mismatch", offset, limit, err)
			}
		}
	}
	// Both records are required for a 30-byte suffix. Never return a partial
	// result if either authentication fails.
	for _, pos := range []int{quickArchiveHeader + quickOutputPage*9/8 + 128, len(raw) - 1} {
		raw[pos] ^= 1
		if err := atomicWrite(path, raw, 0600); err != nil {
			t.Fatal(err)
		}
		if _, err := readQuickArchive(s, r, key, quickPageRequest{maxBytes: 30, tail: true}); err == nil {
			t.Fatal("unauthenticated archive tail", pos)
		}
		raw[pos] ^= 1
	}
}

func TestRuntimeQuickPageBudget(t *testing.T) {
	p := testPair("install_fixture_0000000000000001", "https://fixture.invalid")
	job := quickV3(p, 932, "true", "foreground", "")
	e := runtimeBusinessEnvelope{InstallationID: p.InstallationID}
	frame := map[string]any{"identity": job.quickResultIdentity, "result_key": job.ResultKey, "offset": 11}
	parse := func(operation string) (runtimeBusinessRequest, error) {
		raw, _ := json.Marshal(frame)
		q := runtimeBusinessRequest{Capability: runtimeJobCapability, Operation: operation}
		err := parseRuntimeAccountRequest(&q, raw, e, p)
		return q, err
	}
	if q, err := parse("page"); err != nil || q.jobPage.maxBytes != quickOutputPage || q.jobPage.tail {
		t.Fatal("changed default page size")
	}
	for _, limit := range []int{0, 1, 57, 65536} {
		frame["max_bytes"] = limit
		if q, err := parse("page"); err != nil || q.jobPage.maxBytes != limit || q.jobPage.offset != 11 {
			t.Fatal("invalid page budget", limit, err)
		}
	}
	for _, limit := range []any{nil, -1, 65537, 0.5, false, "0", []int{}, json.RawMessage("1e3")} {
		frame["max_bytes"] = limit
		if _, err := parse("page"); err == nil {
			t.Fatal("accepted invalid page budget", limit)
		}
	}
	frame["tail"] = true
	delete(frame, "max_bytes")
	if _, err := parse("page"); err == nil {
		t.Fatal("accepted tail without a budget")
	}
	for _, limit := range []int{1, 65536} {
		frame["max_bytes"] = limit
		if q, err := parse("page"); err != nil || !q.jobPage.tail || q.jobPage.maxBytes != limit || q.jobPage.offset != 11 {
			t.Fatal("invalid tail budget", limit, err)
		}
	}
	for _, limit := range []any{0, nil, -1, 65537, "1"} {
		frame["max_bytes"] = limit
		if _, err := parse("page"); err == nil {
			t.Fatal("accepted invalid tail budget", limit)
		}
	}
	frame["max_bytes"] = 10
	for _, frames := range []int{1, 8} {
		frame["stream_frames"] = frames
		if q, err := parse("page"); err != nil || q.jobPage.streamFrames != frames {
			t.Fatal("invalid stream frame budget", frames, err)
		}
	}
	for _, frames := range []any{0, -1, 9, nil, 1.5, true, "1"} {
		frame["stream_frames"] = frames
		if _, err := parse("page"); err == nil {
			t.Fatal("accepted invalid stream frame budget", frames)
		}
	}
	frame["stream_frames"] = 1
	delete(frame, "tail")
	if _, err := parse("page"); err == nil {
		t.Fatal("accepted stream on sequential page")
	}
	delete(frame, "stream_frames")
	frame["max_bytes"] = 10
	for _, tail := range []any{nil, 1, "true"} {
		frame["tail"] = tail
		if _, err := parse("page"); err == nil {
			t.Fatal("accepted invalid tail flag", tail)
		}
	}
	delete(frame, "tail")
	delete(frame, "offset")
	frame["max_bytes"] = 0
	for _, operation := range []string{"status", "cancel", "read"} {
		if _, err := parse(operation); err == nil {
			t.Fatal("accepted max_bytes on", operation)
		}
	}
}

func TestRuntimeQuickV3WSS(t *testing.T) {
	fx := newReplyFixture(t)
	p := fx.pairs[0]
	r := businessRuntimeFixture(t, fx, []string{runtimeExecuteCapability, runtimeJobCapability, runtimeSubmitV2})
	call := runtimeEventCaller(t, fx, r)
	dir := t.TempDir()
	q := quickV3(p, 933, `printf x >> count
 printf '%s' "$EXAMPLE_NAME"
 while [ ! -f finish ]; do sleep 0.05; done
 printf '%070000d' 42 >&2
 while [ ! -f done ]; do sleep 0.05; done`, "foreground", dir)
	q.TimeoutSeconds = 30
	q.RequestDigest = q.digest()
	send := func(q quickStart) runtimeBusinessReply { return call(q.capability(), "send", quickRelayFrame(t, q)) }
	if reply := send(q); reply.OK || reply.Error != "runtime_capability_not_authorized" {
		t.Fatal("unconfirmed execute", reply.Error)
	}
	grant := r.Grants[p.PairID]
	grant.Confirmed = true
	r.Grants[p.PairID] = grant
	if err := saveRuntimeRecord(fx.s, digest(r.APIURL), r); err != nil {
		t.Fatal(err)
	}
	submit := func(q quickStart) {
		t.Helper()
		reply := send(q)
		var ack struct {
			quickJobReply
			PageLimits bool `json:"page_limits"`
			PageTail   bool `json:"page_tail"`
			PageStream bool `json:"page_stream"`
		}
		if !reply.OK || decodeQuickResultObject(reply.Result, &ack) != nil || ack.State != "accepted" || ack.quickResultIdentity != q.quickResultIdentity || !ack.PageLimits || !ack.PageTail || !ack.PageStream {
			t.Fatal("submit", reply.Error, ack.State, ack.Error)
		}
	}
	submit(q)
	submit(q)
	row, err := getQuickJob(fx.s, q.quickResultIdentity)
	if err != nil || row.LeaseUntil <= time.Now().Unix() || row.RuntimePairID != p.PairID {
		t.Fatal("foreground lease", err)
	}
	row.LeaseUntil = time.Now().Unix() + 10
	if err := row.save(fx.s); err != nil {
		t.Fatal(err)
	}
	type result struct {
		quickPage
		Receipt   quickJobReply `json:"receipt"`
		Error     string        `json:"error"`
		Truncated bool          `json:"truncated"`
	}
	in := make(chan runtimeWatch, 1)
	readTail := func(offset int64, limit int) result {
		t.Helper()
		frame := map[string]any{"identity": q.quickResultIdentity, "result_key": q.ResultKey, "offset": offset, "max_bytes": limit, "tail": true}
		reply := call(runtimeJobCapability, "page", frame)
		var got result
		if !reply.OK || json.Unmarshal(reply.Result, &got) != nil {
			t.Fatal("tail", reply.Error)
		}
		return got
	}
	read := func(offset int64, limit ...int) result {
		t.Helper()
		frame := map[string]any{"identity": q.quickResultIdentity, "result_key": q.ResultKey, "offset": offset}
		if len(limit) != 0 {
			frame["max_bytes"] = limit[0]
		}
		var reply runtimeBusinessReply
		if len(limit) != 0 && limit[0] == 0 {
			reply = readWithWatches(t, fx, r, in, watchRequest(t, r, p, runtimeJobCapability, "page", frame))
		} else {
			reply = call(runtimeJobCapability, "page", frame)
		}
		var got result
		if !reply.OK || json.Unmarshal(reply.Result, &got) != nil {
			t.Fatal("page", reply.Error)
		}
		return got
	}
	// Wait for a successful state-only read, including during handoff.
	live := read(0, 0)
	for until := time.Now().Add(3 * time.Second); (live.Error == "progress_unavailable" || live.Error == "" && live.Seen == 0) && time.Now().Before(until); {
		time.Sleep(50 * time.Millisecond)
		live = read(0, 0)
	}
	if live.Receipt.State != "running" || live.Seen != 12 || live.Offset != live.Seen || !live.Truncated ||
		len(live.Output) != 0 || live.Output == nil || len(live.Mask) != 0 || live.Mask == nil {
		t.Fatal("invalid metadata page", live.Error, live.Receipt.State, live.Seen)
	}
	if len(in) != 1 {
		t.Fatal("missing metadata watch")
	}
	ws := runtimeWatches{}
	ws.add(<-in)
	if changes := pollNow(t, fx.s, r, ws); len(changes) != 0 {
		t.Fatal("state-only watch woke on output")
	}
	updated, err := getQuickJob(fx.s, q.quickResultIdentity)
	if err != nil || updated.LeaseUntil <= row.LeaseUntil {
		t.Fatal("lease not renewed by metadata read", err)
	}
	if got := read(1, 3); got.Offset != 1 || got.Seen != live.Seen || got.Truncated || string(got.Output) != "amp" || !bytes.Equal(got.Mask, []byte{0}) {
		t.Fatal("wrong live budget")
	}
	live = read(0)
	if live.Receipt.State != "running" || string(live.Output) != "sample value" || live.Offset != 0 {
		t.Fatal("live", live.Error, live.Receipt.State, live.Seen)
	}
	if got := read(live.Seen + 1); got.Error != "invalid_offset" {
		t.Fatal("invalid live cursor", got.Error)
	}
	if got := read(live.Seen+1, 0); got.Error != "invalid_offset" {
		t.Fatal("invalid metadata cursor", got.Error)
	}
	if got := readTail(8, 11); got.Offset != 8 || got.Truncated || string(got.Output) != "alue" || got.Seen != 12 {
		t.Fatal("tail returned data before the cursor", got.Error)
	}
	if got := readTail(13, 1); got.Error != "invalid_offset" {
		t.Fatal("invalid live tail cursor", got.Error)
	}
	if err := os.WriteFile(filepath.Join(dir, "finish"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	// More than one worker page has arrived since the last observation.
	latest := readTail(12, 11)
	for until := time.Now().Add(3 * time.Second); latest.Seen < 70012 && time.Now().Before(until); {
		time.Sleep(50 * time.Millisecond)
		latest = readTail(12, 11)
	}
	if latest.Receipt.State != "running" || latest.Offset != 70001 || latest.Seen != 70012 || !latest.Truncated ||
		string(latest.Output) != "00000000042" || !bytes.Equal(latest.Mask, []byte{255, 7}) {
		t.Fatal("wrong live tail after local seek", latest.Error, latest.Seen, latest.Offset)
	}
	if err := os.WriteFile(filepath.Join(dir, "done"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	final := waitQuickJob(t, fx.s, q)
	if final.State != "succeeded" || final.LeaseUntil != 0 {
		t.Fatal("final", final.State)
	}
	if changes := pollNow(t, fx.s, r, ws); len(changes) != 1 || len(ws) != 0 {
		t.Fatal("state-only watch missed completion")
	}
	if got := read(12, 11); got.Offset != 12 || got.Seen != 70012 || got.Truncated || len(got.Output) != 11 || !bytes.Equal(got.Mask, []byte{255, 7}) {
		t.Fatal("wrong archived budget or unused mask bits")
	}
	if got := read(0, 0); got.Offset != 70012 || got.Seen != got.Offset || !got.Truncated || got.Receipt.State != "succeeded" ||
		len(got.Output) != 0 || got.Output == nil || len(got.Mask) != 0 || got.Mask == nil {
		t.Fatal("invalid archived metadata")
	}
	if got := read(70012, 0); got.Offset != 70012 || got.Truncated || got.Error != "" {
		t.Fatal("incorrect metadata truncation at end")
	}
	if got := readTail(0, 65536); got.Offset != 4476 || got.Seen != 70012 || !got.Truncated || got.Receipt.State != "succeeded" ||
		len(got.Output) != 65536 || !bytes.HasSuffix(got.Output, []byte("42")) || !bytes.Equal(got.Mask, bytes.Repeat([]byte{255}, 8192)) {
		t.Fatal("wrong archived tail crossing a record boundary", got.Error)
	}
	if got := readTail(70012, 11); got.Offset != 70012 || got.Seen != 70012 || got.Truncated ||
		len(got.Output) != 0 || got.Output == nil || len(got.Mask) != 0 || got.Mask == nil {
		t.Fatal("invalid empty tail")
	}
	if got := readTail(70013, 1); got.Error != "invalid_offset" {
		t.Fatal("invalid archive tail cursor", got.Error)
	}
	if b, _ := os.ReadFile(filepath.Join(dir, "count")); string(b) != "x" {
		t.Fatal("wrong execution count")
	}
	var body []byte
	for offset := live.Seen; ; {
		got := read(offset)
		if got.Error != "" || got.Receipt.State != "succeeded" || got.Offset != offset || len(got.Output) > quickOutputPage {
			t.Fatal("invalid page", got.Error, got.Receipt.State)
		}
		for i := range got.Output {
			if got.Mask[i/8]&(1<<uint(i%8)) == 0 {
				t.Fatal("wrong provenance")
			}
		}
		body = append(body, got.Output...)
		offset += int64(len(got.Output))
		if offset == got.Seen {
			break
		}
		if len(got.Output) == 0 {
			t.Fatal("no progress")
		}
	}
	if len(body) != 70000 || !bytes.HasSuffix(body, []byte("42")) {
		t.Fatal("lost output")
	}
	if got := read(70012); got.Output == nil || got.Mask == nil || len(got.Output) != 0 {
		t.Fatal("missing empty page", got.Error)
	}
	if got := read(70013); got.Error != "invalid_offset" {
		t.Fatal("offset beyond output")
	}
	q = quickV3(p, 934, "printf ok\n#"+strings.Repeat("X", 300<<10), "background", dir)
	submit(q)
	if end := waitQuickJob(t, fx.s, q); end.State != "succeeded" {
		t.Fatal("large command", end.State)
	}
	if got := read(0); string(got.Output) != "ok" {
		t.Fatal("background output", got.Error)
	}
}

func TestRuntimeQuickV3WireFields(t *testing.T) {
	for _, name := range []string{"execute-v1", "submit-v2", "page-v1"} {
		var v struct {
			Request runtimeBusinessEnvelope
			Plain   string `json:"request_plaintext"`
			Origin  string
		}
		raw, err := os.ReadFile(filepath.Join(testdataDir, "runtime-quick-"+name+".json"))
		if err != nil || json.Unmarshal(raw, &v) != nil {
			t.Fatal(name, "fixture", err)
		}
		p := testPair(v.Request.InstallationID, v.Origin)
		p.PairID = v.Request.PairID
		q, err := parseRuntimeBusinessRequest([]byte(v.Plain), v.Request, p)
		if err != nil || (q.jobLookup == nil && q.jobSubmit == nil) {
			t.Fatal(name, "frame", err)
		}
	}
}

func TestQuickForegroundLeaseExpires(t *testing.T) {
	s, p := quickTestPair(t)
	q := quickV3(p, 936, "exec sleep 30", "foreground", "")
	worker, err := processIdentity(os.Getpid())
	if err != nil {
		t.Fatal(err)
	}
	c, err := startQuickChild("/bin/sh", "exec sleep 30", nil)
	if err != nil {
		t.Fatal(err)
	}
	birth, err := processIdentity(c.process.Pid)
	if err != nil {
		_ = c.process.Kill()
		t.Fatal(err)
	}
	now := time.Now().Unix()
	r := quickJobRecord{quickJobReply: quickJobReply{quickResultIdentity: q.quickResultIdentity, State: "running", StartedAt: now - 60}, LeaseUntil: now - 1, Worker: os.Getpid(), WorkerBirth: worker, Child: c.process.Pid, ChildBirth: birth, Owner: os.Getuid()}
	if err := r.save(s); err != nil {
		_ = c.process.Kill()
		t.Fatal(err)
	}
	if err := renewQuickLease(t.Context(), s, r); err != nil {
		_ = c.process.Kill()
		t.Fatal(err)
	}
	result, err := waitQuickChild(t.Context(), s, r, c, 6*time.Second)
	if err != nil || result.State != "stopped" {
		t.Fatal("expired lease was revived", result.State, err)
	}
}
