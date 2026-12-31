package cli

import (
	"errors"
	"os"
	"reflect"
	"slices"
	"testing"
)

const codexModelListFixture = `{"id":1,"result":{"data":[{"id":"hidden","hidden":true},{"id":"display-id","model":"sample","isDefault":true,"displayName":"Sample","defaultReasoningEffort":"low","supportedReasoningEfforts":[{"reasoningEffort":"low"},{"reasoningEffort":"persistent"}],"defaultServiceTier":"priority","serviceTiers":[{"id":"priority","name":"Fast"}],"additionalSpeedTiers":["fast"]}]}}
{"id":2,"result":{"data":[{"mode":"default"},{"mode":"plan"}]}}
`

func TestWorkspaceCodexModelCatalog(t *testing.T) {
	c := observedCodexFixture(t, `{"id":1,"result":{"data":[{"model":"old","additionalSpeedTiers":["fast"]}],"nextCursor":"next"}}
{"id":2,"result":{"data":[{"id":"old"},{"id":"extra"},{"id":"bad label"},{"id":"hidden","hidden":true}]}}
{"id":3,"error":{"code":-32601,"message":"Unsupported"}}
`)
	got, err := c.modelCatalog(t.Context(), true)
	if err != nil || len(got) != 2 || got[0].ID != "old" || got[0].Plan || got[1].ID != "extra" ||
		!slices.Equal(got[0].Speeds, []workspaceSpeed{{ID: "fast", Label: "Fast"}}) {
		t.Fatal("legacy catalog", got, err)
	}
	c = observedCodexFixture(t, `{"id":1,"result":{"nextCursor":"repeated"}}
{"id":2,"result":{"nextCursor":"repeated"}}
`)
	if _, err := c.modelCatalog(t.Context(), true); !errors.Is(err, errProviderTarget) {
		t.Fatal("accepted a cursor loop", err)
	}
}

func TestWorkspaceCodexModelValidation(t *testing.T) {
	for _, bad := range []workspaceRequestFrame{
		{Model: "sample", Options: &workspaceModelOptions{Effort: "xhigh"}},
		{Model: "sample", Options: &workspaceModelOptions{Speed: "fast"}},
		{Model: "sample", Options: &workspaceModelOptions{Mode: "unavailable"}},
		{Model: "hidden", Options: &workspaceModelOptions{Speed: "priority"}},
		{Options: &workspaceModelOptions{Effort: "persistent"}},
	} {
		c := observedCodexFixture(t, codexModelListFixture)
		if _, err := c.selectTurnOptions(t.Context(), workspaceSession{}, bad); !errors.Is(err, errProviderInvalid) {
			t.Fatal("invalid options accepted", bad.Model, err)
		}
		if _, err := workspaceQueueCodex(t.Context(), c, workspaceSession{}, bad); !errors.Is(err, errProviderAction) {
			t.Fatal("native text-only queue accepted options")
		}
	}
	c := observedCodexFixture(t, codexModelListFixture)
	args := map[string]any{}
	old := workspaceSession{Model: "sample", Options: &workspaceModelOptions{Mode: "plan", Effort: "persistent", Speed: "priority"}}
	selection, err := c.selectTurnOptions(t.Context(), old, workspaceRequestFrame{Model: "sample", Options: &workspaceModelOptions{Speed: "default"}})
	if err != nil {
		t.Fatal(err)
	}
	selection.apply(args, workspaceThread{})
	want := map[string]any{"serviceTier": "default", "effort": "low", "collaborationMode": map[string]any{"mode": "default", "settings": map[string]any{"model": "sample", "reasoning_effort": "low", "developer_instructions": nil}}}
	if !reflect.DeepEqual(args, want) {
		t.Fatal("native overrides not cleared", args)
	}
	c = observedCodexFixture(t, codexModelListFixture)
	args = map[string]any{}
	selection, err = c.selectTurnOptions(t.Context(), old, workspaceRequestFrame{Model: "custom/model"})
	if err != nil {
		t.Fatal(err)
	}
	selection.apply(args, workspaceThread{})
	want = map[string]any{"serviceTier": "default", "collaborationMode": map[string]any{"mode": "default", "settings": map[string]any{"model": "custom/model", "reasoning_effort": nil, "developer_instructions": nil}}}
	if !reflect.DeepEqual(args, want) {
		t.Fatal("custom ID inherited stale options", args)
	}
}

func TestWorkspaceCodexModelSpeedPreference(t *testing.T) {
	for _, prior := range []string{"", "default", "priority"} {
		c := observedCodexFixture(t, codexModelListFixture)
		session := workspaceSession{Model: "sample", Options: &workspaceModelOptions{Speed: prior}}
		q := workspaceRequestFrame{Model: "sample", Options: &workspaceModelOptions{Effort: "low"}}
		selection, err := c.selectTurnOptions(t.Context(), session, q)
		if err != nil {
			t.Fatal(err)
		}
		args := map[string]any{}
		applied := selection.apply(args, workspaceThread{Model: "sample", ServiceTier: "default"})
		if applied == nil || applied.Effort != "low" || applied.Speed != "default" {
			t.Fatal("replacement inherited an unrequested speed", prior, applied)
		}
		if prior == "" && args["serviceTier"] != nil || prior != "" && args["serviceTier"] != "default" {
			t.Fatal("unexpected tier override", prior, args)
		}
	}
}

func TestWorkspaceCodexModelDispatch(t *testing.T) {
	f := newWorkspaceFixture(t)
	if err := os.MkdirAll(os.Getenv("CODEX_HOME"), 0700); err != nil {
		t.Fatal(err)
	}
	script := `#!/bin/sh
if [ "$1" = "--version" ]; then echo 'codex-cli 0.180.0'; exit; fi
[ "$*" = 'app-server --listen stdio://' ] || exit 1
thread=01960ce1-2065-7e7d-815d-24f58ce5d81a
id=0
while IFS= read -r packet; do
 case "$packet" in *'"method":"initialized"'*) continue;; esac
 id=$((id+1))
 case "$packet" in
   *'"method":"initialize"'*) result='{"userAgent":"codex/0.180.0","codexHome":"'"$CODEX_HOME"'"}' ;;
   *'"method":"model/list"'*) result='{"data":[{"model":"sample","isDefault":true,"defaultReasoningEffort":"low","supportedReasoningEfforts":[{"reasoningEffort":"low"},{"reasoningEffort":"persistent"}],"serviceTiers":[{"id":"priority","name":"Fast"}],"additionalSpeedTiers":["fast"]}]}' ;;
   *'"method":"collaborationMode/list"'*) result='{"data":[{"mode":"plan"},{"mode":"default"}]}' ;;
   *'"method":"thread/start"'*|*'"method":"thread/read"'*|*'"method":"thread/resume"'*)
     [ "$PWD" = "$HOME" ] || exit 2
     echo thread >> "$HOME/calls"
     result='{"thread":{"id":"'"$thread"'","sessionId":"'"$thread"'","cwd":"'"$PWD"'","source":"cli","status":{"type":"idle"}}}' ;;
   *'"method":"turn/start"'*)
     while [ -f "$HOME/hold" ]; do sleep 0.05; done
     case "$packet" in *'"mode":"plan"'*'"model":"sample"'*'"reasoning_effort":"persistent"'*'"effort":"persistent"'*'"serviceTier":"priority"'*) ;; *) exit 3;; esac
     echo '{"id":'"$id"',"result":{"turn":{"id":"turn","status":"inProgress"}}}'
     echo '{"method":"turn/completed","params":{"threadId":"'"$thread"'","turn":{"id":"turn","status":"completed"}}}'
     exit ;;
   *) exit 4 ;;
 esac
 echo '{"id":'"$id"',"result":'"$result"'}'
done
`
	if err := os.WriteFile(f.dir+"/codex", []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	list := f.frame("models", nil)
	list.Agent = "codex"
	page := f.relay(t, "inspect", list)
	if page.State != "completed" || len(page.Catalog) != 1 || !page.Catalog[0].Plan || page.Catalog[0].ID != "sample" ||
		!slices.Equal(page.Catalog[0].Efforts, []string{"low", "persistent"}) ||
		!slices.Equal(page.Catalog[0].Speeds, []workspaceSpeed{{ID: "priority", Label: "Fast"}}) {
		t.Fatal("catalog", page.State, page.Error, page.Catalog)
	}
	q := f.frame("create", nil)
	q.Agent, q.Directory, q.Model, q.Text = "codex", f.dir, "sample", "test"
	q.Options = &workspaceModelOptions{Speed: "missing"}
	if _, err := actWorkspaceSession(t.Context(), f.srv.store, workspaceSession{}, q, nil); !errors.Is(err, errProviderInvalid) {
		t.Fatal("stale speed", err)
	}
	if _, err := os.Stat(f.dir + "/calls"); !os.IsNotExist(err) {
		t.Fatal("catalog or stale options started a thread")
	}
	opts := workspaceModelOptions{Speed: "priority", Effort: "persistent", Mode: "plan"}
	q.Options = &opts
	hold := f.dir + "/hold"
	if err := os.WriteFile(hold, nil, 0600); err != nil {
		t.Fatal(err)
	}
	defer os.Remove(hold)
	start := f.call(t, "send", q)
	want := &workspaceModelSelection{Model: q.Model, Options: &opts}
	if start.State != "working" || start.Session == nil || start.Session.Options != nil || !reflect.DeepEqual(start.Session.NextSelection, want) {
		t.Fatal("missing working preview", start)
	}
	queued := f.frame("queue", start.Session)
	queued.Text = "follow"
	got := f.call(t, "send", queued)
	if got.State != "queued" || got.Session == nil || !reflect.DeepEqual(got.Session.NextSelection, want) {
		t.Fatal("missing queued preview", got)
	}
	history := f.call(t, "inspect", f.frame("history", got.Session))
	if history.Session == nil || !reflect.DeepEqual(history.Session.NextSelection, want) {
		t.Fatal("history lost preview", history)
	}
	if err := os.Remove(hold); err != nil {
		t.Fatal(err)
	}
	f.srv.jobs.Wait()
	for _, q := range []workspaceRequestFrame{q, queued} {
		done := f.relay(t, "status", workspaceRequestFrame{agentSessionID: q.agentSessionID})
		if done.State != "completed" || done.Session == nil || done.Session.NextSelection != nil || done.Session.Options == nil || *done.Session.Options != opts || done.Session.Model != "sample" {
			t.Fatal("missing applied options", done.State, done.Error, done.Session)
		}
	}
	reply := f.frame("reply", got.Session)
	latest := f.call(t, "inspect", f.frame("history", got.Session))
	if latest.Session == nil {
		t.Fatal("missing conversation")
	}
	reply.Revision, reply.Text = latest.Session.Revision, "continue"
	if result := f.call(t, "send", reply); result.State != "working" {
		t.Fatal("reply", result.Error)
	}
	f.srv.jobs.Wait()
	done := f.relay(t, "status", workspaceRequestFrame{agentSessionID: reply.agentSessionID})
	if done.State != "completed" || done.Session == nil || !reflect.DeepEqual(done.Session.Options, &opts) {
		t.Fatal("follow-up lost applied settings", done)
	}
}
