package cli

import (
	"os"
	"strings"
	"testing"
	"time"
)

func TestAgentWorkspaceActivityIsSharedButIndependentOfLegacyReadAndMetadata(t *testing.T) {
	f := newWorkspaceFixture(t)
	path := f.claudeLog(t, "first")
	clock := time.Unix(1_800_000_000, 0)
	stamp := func() {
		t.Helper()
		if err := os.Chtimes(path, clock, clock); err != nil {
			t.Fatal(err)
		}
	}
	stamp()
	list := func(pair Pair) workspaceSession {
		t.Helper()
		q := f.frame("list", nil)
		q.Pair = pair.PairID
		page := f.call(t, "inspect", q)
		if len(page.Sessions) != 1 || page.State != "completed" {
			t.Fatal("unexpected discovery", page.Error)
		}
		return page.Sessions[0]
	}
	first := list(f.pair[0])
	if first.SyncID != first.ID || !bodyHashPattern.MatchString(first.SyncID) || first.ActivitySeq < 1 || first.ActivitySeq > maxWorkspaceActivity {
		t.Fatal("missing activity position")
	}
	other := list(f.pair[1])
	if first.SyncID != other.SyncID || first.ActivitySeq != other.ActivitySeq || first.NotificationSession == other.NotificationSession {
		t.Fatal("activity scope changed the Pair-specific route")
	}
	row := first
	for _, action := range []string{"pin", "archive", "rename", "mute", "read", "read"} {
		q := f.frame(action, &row)
		if action == "rename" {
			q.Title = "updated title"
		} else {
			enabled := action != "read" || row.Unread
			q.Enabled = &enabled
		}
		receipt := f.relay(t, "send", q)
		if receipt.State != "completed" || receipt.Session == nil || receipt.Session.Revision == row.Revision ||
			receipt.Session.ActivitySeq != first.ActivitySeq || receipt.Session.SyncID != first.SyncID {
			t.Fatal("metadata changed content position", action, receipt.Error)
		}
		row = *receipt.Session
	}
	file, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil {
		t.Fatal(err)
	}
	_, err = file.WriteString(`{"type":"assistant","message":{"role":"assistant","content":"second"}}` + "\n")
	if closeErr := file.Close(); err != nil || closeErr != nil {
		t.Fatal("append")
	}
	// Even an identical coarse filesystem timestamp cannot hide an append.
	stamp()
	history := f.relay(t, "inspect", f.frame("history", &row))
	next := list(f.pair[1])
	if next.Updated != first.Updated || next.ActivitySeq <= first.ActivitySeq {
		t.Fatal("lost same-second activity")
	}
	if history.Session == nil || history.Session.ActivitySeq != next.ActivitySeq || history.Session.SyncID != next.SyncID {
		t.Fatal("history did not agree with the directory", history.Error)
	}
	clock = clock.Add(-time.Second)
	stamp()
	if later := list(f.pair[0]); later.ActivitySeq != next.ActivitySeq {
		t.Fatal("stale file sample rewound content")
	}
	clock = clock.Add(time.Second)
	stamp()
	if later := list(f.pair[0]); later.ActivitySeq != next.ActivitySeq {
		t.Fatal("same version published twice")
	}
}

func TestAgentWorkspaceActivitySurvivesClockSkewAndRestart(t *testing.T) {
	f := newWorkspaceFixture(t)
	q := f.frame("list", nil)
	idx, err := f.srv.loadWorkspace(q)
	if err != nil {
		t.Fatal(err)
	}
	id := digest("managed")
	r := &workspaceRow{Session: workspaceSession{ID: id, Agent: "codex", Source: "managed", Updated: 4}}
	idx.Rows[id] = r
	if err := idx.save(f.srv.store); err != nil {
		t.Fatal(err)
	}
	original := r.public(f.pair[0])
	before := original.ActivitySeq
	for _, now := range []time.Time{time.Unix(4, 0), time.Unix(2, 0)} {
		r.recordResult(now)
		if err := idx.save(f.srv.store); err != nil {
			t.Fatal(err)
		}
		fresh, err := readWorkspaceIndex(f.srv.store, q)
		if err != nil {
			t.Fatal(err)
		}
		row := fresh.Rows[id].public(f.pair[1])
		if row.ActivitySeq <= before || row.SyncID != original.SyncID || row.Revision != original.Revision {
			t.Fatal("activity and command fences must be independent")
		}
		before = row.ActivitySeq
	}
}

func TestAgentWorkspaceReadEventScopeAndBudget(t *testing.T) {
	f := newWorkspaceFixture(t)
	intent := RunIntent{Occurrence: "one", Kind: "needs_input", Payload: RunPayload{Agent: "codex", RunID: "one-turn"}}
	first := intent.syncEventID(f.pair[0])
	if !bodyHashPattern.MatchString(first) || first != intent.syncEventID(f.pair[1]) {
		t.Fatal("wrong event scope")
	}
	other := f.pair[1]
	other.InstallationID = randomID()
	if intent.syncEventID(other) == first {
		t.Fatal("identity crossed installation")
	}
	other = f.pair[1]
	other.APIURL = "https://other.example.org"
	if intent.syncEventID(other) == first {
		t.Fatal("identity crossed origin")
	}
	intent.Occurrence = "two"
	if intent.syncEventID(f.pair[0]) == first {
		t.Fatal("multiple prompts in one turn collided")
	}
	intent.Payload.WorkspaceRequest = digest("request")
	if intent.syncEventID(f.pair[0]) != "" {
		t.Fatal("closed schema changed")
	}
	p := f.pair[0]
	key, err := decode64(p.EncryptionKey, 32)
	if err != nil {
		t.Fatal(err)
	}
	body := RunPayload{V: 2, Agent: "codex", Locator: fixtureLocator(), SyncEventID: first, SessionID: randomID(), RunID: randomID(),
		StreamID: randomID(), Revision: 1, State: "turn_completed", Tools: []RunTool{}}
	e := Envelope{V: 2, PairID: p.PairID, EventID: digest("delivery"), Kind: "turn_completed", StreamID: body.StreamID, Revision: 1, CapabilityGeneration: 1, ExpiresAt: 2000000000}
	for range 32 {
		body.Tools = append(body.Tools, RunTool{strings.Repeat("i", 128), "shell", "returned"})
	}
	sealed, err := sealRun(key, e, body, nil)
	if err != nil {
		t.Fatal(err)
	}
	if summaryPlaintext(t, p, sealed)["sync_event_id"] != nil {
		t.Fatal("optional identity crowded out reminder content")
	}
}
