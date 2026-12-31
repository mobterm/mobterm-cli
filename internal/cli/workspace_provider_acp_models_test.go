package cli

import (
	"encoding/json"
	"errors"
	"os"
	"slices"
	"strings"
	"testing"
)

func TestWorkspaceACPCatalog(t *testing.T) {
	for _, tt := range []struct {
		agent, executable, version, args, output, model string
		efforts                                         []string
	}{
		{"opencode", "opencode", "2.7.0", "models --standalone", "provider/family/model\nprovider/family/model\nhttps://hidden\n", "provider/family/model", nil},
		{"omp", "omp", "19.9.0", "models --json --no-extensions", `{"models":[{"provider":"provider","id":"sample","thinking":["low","high","high","bad value"],"compat":{"header":"hidden"}}]}`, "provider/sample", []string{"low", "high"}},
		{"antigravity", "agy", "1.6.6", "models", "example-model-high  Example (High)\nexample-model-low\nexample-model-high\n", "example-model", []string{"high", "low"}},
	} {
		t.Run(tt.agent, func(t *testing.T) {
			f := newWorkspaceFixture(t)
			script := "#!/bin/sh\nif [ \"$1\" = '--version' ]; then echo " + shellQuote(agentOutput(tt.agent, tt.version)) +
				"; exit; fi\n[ \"$PWD\" = / ] && [ \"$*\" = " + shellQuote(tt.args) + " ] || exit 1\n" +
				"echo hidden >&2\nprintf '%s' " + shellQuote(tt.output) + "\n"
			if err := os.WriteFile(f.dir+"/"+tt.executable, []byte(script), 0700); err != nil {
				t.Fatal(err)
			}
			q := f.frame("models", nil)
			q.Agent = tt.agent
			page := f.call(t, "inspect", q)
			raw, _ := json.Marshal(page)
			if page.State != "completed" || len(page.Catalog) != 1 || page.Catalog[0].ID != tt.model ||
				!slices.Equal(page.Catalog[0].Efforts, tt.efforts) || strings.Contains(string(raw), "hidden") {
				t.Fatalf("catalog %s: %s %s, %#v", tt.agent, page.State, page.Error, page.Catalog)
			}
		})
	}
}

func TestWorkspaceACPConfigOptions(t *testing.T) {
	for _, tt := range []struct{ agent, id, normal string }{
		{"omp", "thinking", "default"}, {"antigravity", "thought_level", "default"}, {"opencode", "effort", "build"},
	} {
		t.Run(tt.agent, func(t *testing.T) {
			var entries []workspaceACPConfigOption
			raw := `[{"id":"model","currentValue":"test/model"},
				{"id":"` + tt.id + `","currentValue":"low","options":[{"options":[{"value":"low"},{"value":"high"}]}]},
				{"id":"mode","currentValue":"` + tt.normal + `","options":[{"value":"` + tt.normal + `"},{"value":"plan"},{"value":"auto"}]},
				{"id":"secret","currentValue":true}]`
			if err := json.Unmarshal([]byte(raw), &entries); err != nil {
				t.Fatal(err)
			}
			c := workspaceACP{agent: tt.agent, config: readWorkspaceACPConfig(tt.agent, entries)}
			var w workspaceSession
			c.config.publish(&w)
			if w.Model != "test/model" || len(w.Catalog) != 1 || !w.Catalog[0].Plan ||
				!slices.Equal(w.Catalog[0].Efforts, []string{"low", "high"}) || w.Options == nil ||
				w.Options.Mode != "default" || w.Options.Effort != "low" {
				t.Fatal("wrong ACP active model or compatible options")
			}
			for _, invalid := range []workspaceModelOptions{{Effort: "missing"}, {Mode: "auto"}, {Mode: "accept-edits"}} {
				if err := c.configure(t.Context(), w.Model, invalid); !errors.Is(err, errProviderAction) {
					t.Fatal("unsupported option accepted", err)
				}
			}
			if err := c.configure(t.Context(), w.Model, *w.Options); err != nil {
				t.Fatal("current options not reusable", err)
			}
		})
	}
}

func TestWorkspaceACPConfigRoundTrip(t *testing.T) {
	f := newWorkspaceFixture(t)
	const script = `#!/bin/sh
if [ "$1" = --version ]; then echo omp/19.9.0; exit; fi
[ "$*" = 'acp --approval-mode always-ask --no-extensions' ] || exit 2
sid=01960ce1-2065-7e7d-815d-24f58ce5d81a
read_call() {
 IFS= read -r packet || exit 3
 case "$packet" in *"\"method\":\"$1\""*) ;; *) exit 4;; esac
 id=$(printf '%s' "$packet" | sed 's/^.*"id":"\([^"]*\)".*$/\1/')
}
result() { printf '{"jsonrpc":"2.0","id":"%s","result":%s}\n' "$id" "$1"; }
config() {
 printf '{"sessionId":"%s","configOptions":[{"id":"model","currentValue":"%s"},{"id":"mode","currentValue":"%s","options":[{"value":"default"},{"value":"plan"}]},{"id":"thinking","currentValue":"%s","options":[{"value":"low"},{"value":"%s"}]}]}' "$sid" "$1" "$2" "$3" "$4"
}
change() {
 read_call session/set_config_option
 case "$packet" in *"\"configId\":\"$1\""*"\"value\":\"$2\""*) ;; *) exit 5;; esac
}
read_call initialize
result '{"protocolVersion":1,"agentCapabilities":{"loadSession":true}}'
read_call session/new
result "$(config test/old default low medium)"
change mode plan
result "$(config test/old plan low medium)"
change model test/new
result "$(config test/new plan low high)"
change thinking high
result "$(config test/new plan high high)"
read_call session/prompt
printf '{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"%s","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"done"}}}}\n' "$sid"
result '{"stopReason":"end_turn"}'
read_call session/prompt
result '{"stopReason":"end_turn"}'
change mode default
result "$(config test/new default high high)"
change model test/other
result "$(config test/other default low high)"
read_call session/prompt
result '{"stopReason":"end_turn"}'
cat >unexpected
`
	if err := os.WriteFile(f.dir+"/omp", []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	q := f.frame("create", nil)
	q.Agent, q.Directory, q.Text, q.Model = "omp", f.dir, "review", "test/new"
	q.Options = &workspaceModelOptions{Effort: "high", Mode: "plan"}
	start := f.call(t, "send", q)
	if start.State != "working" || start.Session == nil {
		t.Fatal("start", start.State, start.Error)
	}
	defer closeWorkspaceACP(*start.Session)
	f.srv.jobs.Wait()
	page := f.call(t, "inspect", f.frame("history", start.Session))
	w := page.Session
	if w == nil || w.Model != q.Model || w.Options == nil || *w.Options != *q.Options || len(w.Catalog) != 1 ||
		!slices.Equal(w.Catalog[0].Efforts, []string{"low", "high"}) || len(page.Messages) != 2 {
		t.Fatal("missing active choices", page.State, page.Error, w)
	}
	for _, model := range []string{"", "test/other"} {
		reply := f.frame("reply", w)
		reply.Model, reply.Text = model, "continue"
		if got := f.call(t, "send", reply); got.State != "working" {
			t.Fatal("start reply", got.State, got.Error)
		}
		f.srv.jobs.Wait()
		got := f.call(t, "status", workspaceRequestFrame{agentSessionID: reply.agentSessionID})
		w = got.Session
		if got.State != "completed" || w == nil || w.Options == nil {
			t.Fatal("could not apply model selection", got.State, got.Error)
		}
		if model == "" && (w.Model != q.Model || w.Options.Mode != "plan") ||
			model != "" && (w.Model != model || w.Options.Mode != "default") {
			t.Fatalf("incorrect planning mode for %q: %s", model, w.Options.Mode)
		}
	}
	bad := f.frame("reply", w)
	bad.Model, bad.Text, bad.Options = w.Model, "blocked", &workspaceModelOptions{Effort: "medium"}
	if got := f.call(t, "send", bad); got.State != "working" {
		t.Fatal("start stale reply", got.State, got.Error)
	}
	f.srv.jobs.Wait()
	got := f.call(t, "status", workspaceRequestFrame{agentSessionID: bad.agentSessionID})
	if got.State != "failed" {
		t.Fatal("unsupported effort was not rejected", got.State, got.Error)
	}
	if info, err := os.Stat(f.dir + "/unexpected"); err == nil && info.Size() != 0 {
		t.Fatal("unsupported option reached native provider")
	}
}

func TestWorkspaceACPResumeAfterInitialConfigFailure(t *testing.T) {
	f := newWorkspaceFixture(t)
	const script = `#!/bin/sh
if [ "$1" = --version ]; then echo omp/19.9.0; exit; fi
sid=01960ce1-2065-7e7d-815d-24f58ce5d81a
read_call() {
 IFS= read -r packet || exit 2
 case "$packet" in *"\"method\":\"$1\""*) ;; *) exit 3;; esac
 id=$(printf '%s' "$packet" | sed 's/^.*"id":"\([^"]*\)".*$/\1/')
}
result() { printf '{"jsonrpc":"2.0","id":"%s","result":%s}\n' "$id" "$1"; }
read_call initialize
result '{"protocolVersion":1,"agentCapabilities":{"loadSession":true}}'
if [ -e opened ]; then
 read_call session/load
 case "$packet" in *"$sid"*) ;; *) exit 4;; esac
else
 read_call session/new
 touch opened
fi
result '{"sessionId":"'"$sid"'","configOptions":[{"id":"model","currentValue":"test/main"},{"id":"thinking","currentValue":"low","options":[{"value":"low"}]},{"id":"mode","currentValue":"plan","options":[{"value":"default"},{"value":"plan"}]}]}'
read_call session/prompt
case "$packet" in *'"text":"corrected"'*"$sid"*) ;; *) exit 5;; esac
result '{"stopReason":"end_turn"}'
cat >/dev/null
`
	if err := os.WriteFile(f.dir+"/omp", []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	q := f.frame("create", nil)
	q.Agent, q.Directory, q.Text, q.Model = "omp", f.dir, "blocked", "test/main"
	q.Options = &workspaceModelOptions{Effort: "high"}
	start := f.call(t, "send", q)
	if start.State != "working" || start.Session == nil {
		t.Fatal("create", start.State, start.Error)
	}
	defer closeWorkspaceACP(*start.Session)
	f.srv.jobs.Wait()
	page := f.call(t, "inspect", f.frame("history", start.Session))
	w := page.Session
	if w == nil || w.State != "failed" || !slices.Contains(w.Actions, "resume") ||
		w.Options == nil || w.Options.Effort != "low" || w.Options.Mode != "plan" {
		t.Fatal("missing recoverable session after rejecting unsupported effort", page.State, page.Error)
	}
	resume := f.frame("resume", w)
	resume.Text, resume.Model, resume.Options = "corrected", w.Model, w.Options
	if got := f.call(t, "send", resume); got.State != "working" {
		t.Fatal("resume", got.State, got.Error)
	}
	f.srv.jobs.Wait()
	got := f.call(t, "status", workspaceRequestFrame{agentSessionID: resume.agentSessionID})
	if got.State != "completed" || got.Session == nil || got.Session.ID != w.ID {
		t.Fatal("could not resume original session", got.State, got.Error)
	}
}

func TestWorkspaceACPModelUpdates(t *testing.T) {
	c := workspaceACP{agent: "opencode", native: "ses_test", events: make(chan []byte, 1)}
	out := workspaceProviderResult{Session: workspaceSession{Agent: c.agent, NativeID: c.native}}
	turn := workspaceACPTurn{workspaceCLIStream: workspaceCLIStream{out: &out}, config: &c.config}
	evt := func(sid, model string) string {
		return `{"sessionId":"` + sid + `","update":{"sessionUpdate":"config_option_update","configOptions":[{"id":"model","currentValue":"` + model + `"},{"id":"effort","currentValue":"high","options":[{"value":"high"}]}]}}`
	}
	if err := turn.update(json.RawMessage(evt(c.native, "fixture/main"))); err != nil || out.Session.Model != "fixture/main" ||
		out.Session.Options == nil || out.Session.Options.Effort != "high" {
		t.Fatal("missing model update", err)
	}
	if err := turn.update(json.RawMessage(evt("ses_other", "other/model"))); err == nil || c.config.model != "fixture/main" {
		t.Fatal("cross-session configuration update")
	}
	c.events <- []byte(`{"jsonrpc":"2.0","method":"session/update","params":` + evt(c.native, "fixture/idle") + `}`)
	if !c.idle() || c.config.model != "fixture/idle" || out.Session.Model != "fixture/main" {
		t.Fatal("idle update dropped or changed a previous turn")
	}
}
