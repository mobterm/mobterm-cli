package cli

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"testing"
)

func TestWorkspaceProviderOMPHistory(t *testing.T) {
	for _, shared := range []bool{false, true} {
		t.Run(fmt.Sprintf("shared=%t", shared), func(t *testing.T) {
			root, store := workspaceProviderFixture(t)
			for _, key := range []string{"PI_CONFIG_DIR", "OMP_PROFILE", "PI_PROFILE"} {
				t.Setenv(key, "")
			}
			dir := root + "/.omp/agent/sessions/--project--/"
			if shared {
				dir = root + "/pi/sessions/--project--/"
			} else {
				t.Setenv("PI_CODING_AGENT_DIR", "")
			}
			project := root + "/project"
			id := "01950131-0060-7f53-bf0a-1a2dc731dfa3"
			path := dir + "2026-12-24T04-01-01-000Z_" + id + ".jsonl"
			header := fmt.Sprintf(`{"type":"session","version":3,"id":%q,"cwd":%q}`, id, project)
			log := header + `
{"type":"title","v":1,"title":"Fixture task","source":"user","pad":""}
{"type":"message","id":"u","parentId":null,"message":{"role":"user","content":[{"type":"text","text":"ask"}]}}
{"type":"message","id":"stale","parentId":"u","message":{"role":"assistant","content":"hidden branch"}}
{"type":"message","id":"a","parentId":"u","message":{"role":"assistant","content":[{"type":"thinking","thinking":"hidden"},{"type":"text","text":"**ok**"},{"type":"toolCall","id":"read","name":"read","arguments":{"path":"a"}}],"usage":{"input":12,"output":5}}}
{"type":"message","id":"r","parentId":"a","message":{"role":"toolResult","toolCallId":"read","content":[{"type":"text","text":"file data"}]}}
{"type":"model_usage","id":"m","parentId":"stale","activeLeafId":"r"}
`
			providerFixtureFile(t, path, log)
			providerFixtureFile(t, dir+"nested/"+id+".jsonl", log)
			for _, fields := range []string{`"origin":"chrome"`, `"forkTrigger":"task"`, `"additionalDirectories":["/other"]`, `"cwd":"/other"`} {
				other := newRuntimeUUID()
				bad := strings.Replace(strings.Replace(log, id, other, 1), `"version":3`, fields, 1)
				providerFixtureFile(t, dir+other+".jsonl", bad)
			}
			providerFixtureFile(t, dir+newRuntimeUUID()+".jsonl", log)
			if err := os.Symlink(path, dir+"copy_"+id+".jsonl"); err != nil {
				t.Fatal(err)
			}
			ctx := t.Context()
			rows, err := discoverWorkspaceSessions(ctx, store)
			if err != nil || len(rows) != 1 {
				t.Fatalf("rows=%d err=%v", len(rows), err)
			}
			w := rows[0]
			if w.Agent != "omp" || w.NativeID != id || w.Title != "Fixture task" || w.Directory != project ||
				w.State != "unknown" || len(w.Actions) != 0 || w.Source != "external" {
				t.Fatalf("unexpected OMP session %+v", w)
			}
			msg, requests, err := readWorkspaceSession(ctx, store, w)
			raw, _ := json.Marshal(msg)
			if err != nil || len(requests) != 0 || len(msg) != 2 || strings.Contains(string(raw), "hidden") ||
				msg[0].Blocks[0].Text != "ask" || msg[1].Blocks[0].Text != "**ok**" || msg[1].Usage == nil || msg[1].Usage.Input != 12 {
				t.Fatalf("history=%s err=%v", raw, err)
			}
			if len(msg[1].Blocks) != 2 || msg[1].Blocks[1].ToolInput != `{"path":"a"}` || msg[1].Blocks[1].Text != "file data" {
				t.Fatal("OMP tool input or result missing")
			}
			for _, action := range []string{"resume", "reply"} {
				if _, err := actWorkspaceSession(ctx, store, w, workspaceRequestFrame{Action: action}, nil); !errors.Is(err, errProviderAction) {
					t.Fatalf("unowned %s err=%v", action, err)
				}
			}
			if err := os.Rename(path, path+".previous"); err != nil {
				t.Fatal(err)
			}
			providerFixtureFile(t, path, strings.Replace(log, "Fixture task", "", 1))
			if _, _, err := readWorkspaceSession(ctx, store, w); err == nil {
				t.Fatal("read replaced journal")
			}
			if row, err := inspectWorkspaceFile("omp", path); err != nil || row.Title != "ask" {
				t.Fatalf("empty title fallback=%q err=%v", row.Title, err)
			}
		})
	}
}
