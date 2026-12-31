package cli

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
)

func TestWorkspaceModelsWire(t *testing.T) {
	f := newWorkspaceFixture(t)
	q := f.frame("models", nil)
	q.Agent = "codex"
	check := func(op string, q workspaceRequestFrame, valid bool) {
		t.Helper()
		raw, err := json.Marshal(q)
		if err != nil {
			t.Fatal(err)
		}
		_, err = parseAgentWorkspace(raw, op)
		if (err == nil) != valid {
			t.Fatalf("%s %s unexpected admission: %v", op, q.Action, err)
		}
	}
	check("inspect", q, true)
	check("send", q, false)
	q.Agent = ""
	check("inspect", q, false)
	q.Action = "providers"
	q.Options = &workspaceModelOptions{Effort: "high"}
	check("inspect", q, false)
	for _, action := range []string{"create", "reply", "resume", "queue", "fork", "handoff"} {
		q = f.frame(action, &workspaceSession{ID: digest("session"), Revision: digest("revision")})
		if action == "create" {
			q = f.frame(action, nil)
		}
		if action == "create" || action == "fork" || action == "handoff" {
			q.Agent = "codex"
			q.Directory = f.dir
		}
		q.Text = "hello"
		q.Options = &workspaceModelOptions{Effort: "persistent", Speed: "priority", Mode: "plan"}
		check("send", q, false)
		q.Model = "vendor/name"
		check("send", q, true)
		q.Options.Mode = "approve"
		check("send", q, false)
		q.Options = &workspaceModelOptions{}
		check("send", q, false)
	}
	for _, bad := range []string{`{"effort":null}`, `{"Speed":"fast"}`, `{"mode":"plan","mode":"default"}`, `{"arbitrary":"true"}`, `{"effort":"--something"}`, `{"speed":"foo bar"}`} {
		if validWorkspaceOptions([]byte(bad)) {
			t.Errorf("accepted invalid option %s", bad)
		}
	}
}

func TestWorkspaceModelQueuePreview(t *testing.T) {
	active := &workspaceModelSelection{Model: "a", Options: &workspaceModelOptions{Effort: "persistent", Speed: "priority"}}
	job := workspaceJob{selection: active, pending: []workspaceQueued{
		{q: workspaceRequestFrame{}},
		{q: workspaceRequestFrame{Model: "b"}},
		{q: workspaceRequestFrame{}},
		{q: workspaceRequestFrame{Model: "c", Options: &workspaceModelOptions{Effort: "low"}}},
	}}
	for _, count := range []int{0, 1} {
		if job.nextSelection(count) != active {
			t.Fatal("an unmodified message must follow the active turn")
		}
	}
	for _, count := range []int{2, 3} {
		if got := job.nextSelection(count); got == nil || got.Model != "b" || got.Options != nil {
			t.Fatal("model-only replacement must clear previous overrides")
		}
	}
	if got := job.nextSelection(4); got == nil || got.Model != "c" || got.Options.Effort != "low" {
		t.Fatal("missing latest selection")
	}
	row := workspaceRow{Active: "working", Session: workspaceSession{Source: "managed"}, nextSelection: active}
	row.abandon()
	if row.public(Pair{}).NextSelection != nil {
		t.Fatal("abandoned turn retained a queue preview")
	}
}

func TestWorkspaceModelBoundedCatalog(t *testing.T) {
	in := []workspaceModelChoice{{ID: "--flag"}, {ID: "ok", Efforts: []string{"bad text", "high", "high"}, DefaultEffort: "bad", Speeds: []workspaceSpeed{{"default", "Standard"}, {"priority", "Fast"}, {"priority", "Faster"}}}, {ID: "ok"}}
	for i := range 1700 {
		in = append(in, workspaceModelChoice{ID: fmt.Sprintf("vendor/%04d", i), Label: strings.Repeat("a", 120)})
	}
	choices := cleanWorkspaceCatalog(in)
	if len(choices) != 1701 || len(choices[0].Speeds) != 1 || len(choices[0].Efforts) != 1 || choices[0].DefaultEffort != "" {
		t.Fatal("catalog filtering")
	}
	q := workspaceRequestFrame{Agent: "codex"}
	count := 0
	for page := 0; page < 10; page++ {
		result := workspaceCatalogPage(q, choices)
		raw, err := json.Marshal(result)
		if err != nil || len(raw) >= workspaceFrameLimit || len(result.Catalog) == 0 || result.Catalog[0].ID != choices[count].ID {
			t.Fatal("bad catalog page")
		}
		count += len(result.Catalog)
		if result.Next == "" {
			break
		}
		q.Cursor = result.Next
	}
	if count != len(choices) {
		t.Fatal("truncated catalog")
	}
	q.Cursor = digest("expired")
	if workspaceCatalogPage(q, choices).State != "failed" {
		t.Fatal("stale cursor")
	}
}
