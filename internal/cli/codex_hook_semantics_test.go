package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/pelletier/go-toml/v2"
)

// Exercise the same install, status, Doctor, check and write commands as a
// user. The version probe and all configuration roots belong to the fixture.
func TestCodexOwnershipAfterFormatting(t *testing.T) {
	s, path, _ := codexLayoutEnvironment(t)
	ctx := context.Background()
	original := "notify = ['old-notifier','--keep']\nmodel='before'\n" + userCodexTOML
	writeLayoutFile(t, path, []byte(original), 0640)
	command := func(args ...string) map[string]any {
		t.Helper()
		var out, diag bytes.Buffer
		if exit := run(args, strings.NewReader(""), &out, &diag); exit != 0 {
			t.Fatalf("%s: exit %d: %s %s", args, exit, &out, &diag)
		}
		var response map[string]any
		if err := json.Unmarshal(out.Bytes(), &response); err != nil {
			t.Fatal(err)
		}
		return response
	}
	command("hooks", "install", "--agent", "codex", "--json")
	data, _ := os.ReadFile(path)
	userEdit := "\n[mcp_servers.example]\ncommand='mobterm-cli observe --source codex'\n"
	text := strings.ReplaceAll(string(data), "model='before'", "model='after'\nmodel_reasoning_effort='high'")
	text = strings.Replace(text, "notify = [", "'notify' = [\n", 1)
	text = strings.ReplaceAll(text, "type = \"command\"", "type= 'command' # document my hook")
	text = strings.ReplaceAll(text+userEdit, "\n", "\r\n")
	writeLayoutFile(t, path, []byte(text), 0640)
	recordPath := filepath.Join(s.Dir, "hooks-codex.json")
	before, _ := os.Stat(path)
	beforeRecord, _ := os.Stat(recordPath)
	record, _ := os.ReadFile(recordPath)
	if got := inspectHook(s, "codex"); got.RunState != "configured_unverified" {
		t.Fatal(got)
	}
	command("status", "--agents-json")
	command("doctor", "--scope", "agent", "--agent", "codex", "--json")
	for _, args := range [][]string{{"hooks", "reconcile", "--check", "--json"}, {"hooks", "reconcile", "--json"}, {"hooks", "install", "--agent", "codex", "--json"}} {
		receipt := command(args...)
		if rows, ok := receipt["agents"].([]any); ok && rows[0].(map[string]any)["status"] != "current" {
			t.Fatal(receipt)
		}
		after, _ := os.Stat(path)
		saved, _ := os.ReadFile(path)
		afterRecord, _ := os.Stat(recordPath)
		savedRecord, _ := os.ReadFile(recordPath)
		if !bytes.Equal(saved, []byte(text)) || !bytes.Equal(record, savedRecord) || after.Mode() != before.Mode() || !after.ModTime().Equal(before.ModTime()) || !afterRecord.ModTime().Equal(beforeRecord.ModTime()) {
			t.Fatal("unchanged installation rewritten")
		}
	}
	exe, _ := os.Executable()
	if err := changeHooks(ctx, s, "codex", "uninstall", path, exe, false); err != nil {
		t.Fatal(err)
	}
	left, _ := os.ReadFile(path)
	_, _, chain, err := rootNotify(left)
	if err != nil || len(chain) != 2 || chain[0] != "old-notifier" || !bytes.Contains(left, []byte("# document my hook")) || !bytes.Contains(left, []byte(strings.ReplaceAll(userEdit, "\n", "\r\n"))) || !bytes.Contains(left, []byte("user-command")) {
		t.Fatal("lost unrelated configuration or original chain", err)
	}
}

func TestCodexTOMLUpgradePreservesSourceAndOrder(t *testing.T) {
	s, path, exe := codexLayoutEnvironment(t)
	old := strings.Replace(codexNativeBlock(exe), "timeout = 130", "timeout = 120", 1)
	data, record, err := editCodex(nil, "install", path, exe, HookRecord{})
	if err != nil {
		t.Fatal(err)
	}
	record.CodexNative = old
	if err = s.writeJSON("hooks-codex.json", record); err != nil {
		t.Fatal(err)
	}
	fragment := strings.Replace(old, "timeout = 120", "  timeout=120 # retained", 1)
	user := "\n[[hooks.PermissionRequest]]\n[[hooks.PermissionRequest.hooks]]\ntype='command'\ncommand='user'\n"
	data = append(data, []byte(fragment+user)...)
	writeLayoutFile(t, path, data, 0600)
	if h := inspectHook(s, "codex"); h.ConfigurationState != "partial" || h.Issues[0].Code != "native_hook_migration_required" {
		t.Fatal("historical template health", h)
	}
	for _, tc := range []struct {
		check bool
		want  string
	}{{true, "available"}, {false, "updated"}, {false, "current"}} {
		got := reconcileClassic(context.Background(), s, "codex", exe, classicProbe("codex"), tc.check)
		if got.Status != tc.want {
			t.Fatal(got)
		}
	}
	after, _ := os.ReadFile(path)
	if !bytes.Equal(after, bytes.Replace(data, []byte("timeout=120"), []byte("timeout=130"), 1)) {
		t.Fatal("changed content outside owned timeout")
	}
}

func TestCodexOwnershipWithoutEditableAOT(t *testing.T) {
	s, path, exe := codexLayoutEnvironment(t)
	data, record, err := editCodex(nil, "install", path, exe, HookRecord{})
	if err != nil {
		t.Fatal(err)
	}
	for _, current := range []bool{true, false} {
		record.CodexNative = codexNativeBlock(exe)
		if !current {
			record.CodexNative = strings.Replace(record.CodexNative, "timeout = 130", "timeout = 110", 1)
		}
		if err = s.writeJSON("hooks-codex.json", record); err != nil {
			t.Fatal(err)
		}
		var parsed map[string]any
		if err = toml.Unmarshal([]byte(record.CodexNative), &parsed); err != nil {
			t.Fatal(err)
		}
		var compact bytes.Buffer
		encoder := toml.NewEncoder(&compact).SetTablesInline(true)
		if err = encoder.Encode(parsed); err != nil {
			t.Fatal(err)
		}
		config := append(bytes.Clone(data), compact.Bytes()...)
		writeLayoutFile(t, path, config, 0600)
		got := reconcileClassic(context.Background(), s, "codex", exe, classicProbe("codex"), false)
		if current && got.Status != "current" || !current && (got.Diagnostic == nil || got.Diagnostic.Code != "edit_span_unavailable") {
			t.Fatal(got)
		}
	}
}

func TestCodexHandlerExecutionScopeAndTrust(t *testing.T) {
	s, path, exe := codexLayoutEnvironment(t)
	jsonPath := filepath.Join(filepath.Dir(path), "hooks.json")
	command, _ := json.Marshal(shellQuote(exe) + " observe --source codex")
	config := `{"hooks":{"PreToolUse":[{"hooks":[{"type":"mcp_tool","server":"s","tool":"t","input":{"command":` + string(command) + `}}]}]}}`
	writeLayoutFile(t, jsonPath, []byte(config), 0600)
	if err := changeHooks(context.Background(), s, "codex", "install", path, exe, true); err != nil {
		t.Fatal(err)
	}
	data, _ := os.ReadFile(path)
	check := func(source, index, enabled string) reconcileComponent {
		settings := "\n[hooks.state.\"" + source + ":pre_tool_use:1:" + index + "\"]\nenabled=" + enabled + "\n"
		writeLayoutFile(t, path, append(bytes.Clone(data), settings...), 0600)
		return reconcileClassic(context.Background(), s, "codex", exe, classicProbe("codex"), true)
	}
	for _, invalid := range []string{"99", "-1", "bad", "00"} {
		if got := check(jsonPath, invalid, "false"); got.Status != "current" {
			t.Fatalf("applied invalid key %q: %+v", invalid, got)
		}
	}
	if got := check("file:"+jsonPath, "0", "false"); got.Status != "current" {
		t.Fatal("applied a state key for a different source", got)
	}
	if got := check(jsonPath, "0", "false"); got.Reason != "disabled" {
		t.Fatal(got)
	}
	if got := check(jsonPath, "0", "'false'"); got.Diagnostic == nil || got.Diagnostic.Code != "enablement_unconfirmed" {
		t.Fatal(got)
	}
	if got := check(jsonPath, "0", "false\ntrusted_hash=7"); got.Diagnostic == nil || got.Diagnostic.Code != "enablement_unconfirmed" {
		t.Fatal("malformed state reported as disabled", got)
	}

}

func TestCodexRecordedNotifyRequiresCompleteChain(t *testing.T) {
	const exe = "/bin/mobterm-cli"
	data, r, err := editCodex([]byte("notify=['other']\n"), "install", "p", exe, HookRecord{})
	if err != nil {
		t.Fatal(err)
	}
	r.Managed = strings.ReplaceAll(r.Managed, "notify = [", "'notify'=[\n")
	if unchanged, record, err := editCodex(data, "install", "p", exe, r); err != nil || !bytes.Equal(unchanged, data) || record.Managed != r.Managed {
		t.Fatal("rewrote an equivalent historical notify template", err)
	}
	if _, _, err := editCodex(data, "uninstall", "p", "/another/mobterm-cli", r); err == nil {
		t.Fatal("uninstalled a notifier bound to a different CLI path")
	}
	for _, bad := range []string{"notify=['other']\nmodel='injected'\n", "notify=['different']", "notify=['/bin/mobterm-cli','notify']"} {
		r.Original = bad
		if _, _, err := editCodex(data, "uninstall", "p", exe, r); err == nil {
			t.Fatal("restored corrupt ownership record")
		}
	}
}

func TestCodexStateProtectsThirdPartyWhenRemovingGroup(t *testing.T) {
	s, path, exe := codexLayoutEnvironment(t)
	if err := changeHooks(context.Background(), s, "codex", "install", path, exe, true); err != nil {
		t.Fatal(err)
	}
	jsonPath := filepath.Join(filepath.Dir(path), "hooks.json")
	data, _ := os.ReadFile(jsonPath)
	root, hooks, err := parseCodexJSON(data)
	if err != nil {
		t.Fatal(err)
	}
	hooks["PermissionRequest"] = append(hooks["PermissionRequest"], json.RawMessage(`{"hooks":[{"type":"command","command":"third-party"}]}`))
	hooks["PermissionRequest"] = append(hooks["PermissionRequest"], hooks["PermissionRequest"][1])
	current := encodeCodexJSON(root, hooks)
	writeLayoutFile(t, jsonPath, current, 0600)
	config, _ := os.ReadFile(path)
	config = append(config, []byte("\n[hooks.state.\""+jsonPath+":permission_request:1:0\"]\nenabled=false\n")...)
	writeLayoutFile(t, path, config, 0600)
	if err = changeHooks(context.Background(), s, "codex", "uninstall", path, exe, false); err == nil {
		t.Fatal("shifted a disabled third-party handler to an unbound slot")
	}
	got, _ := os.ReadFile(jsonPath)
	if !bytes.Equal(got, current) {
		t.Fatal("modified hook groups despite trust conflict")
	}
}

func TestCodexNativeAddsMissingHistoricalEvent(t *testing.T) {
	const exe = "/bin/mobterm-cli"
	target := codexNativeBlock(exe)
	old := strings.Replace(target, codexNativeGroup(exe, "Interrupt"), "", 1)
	input := []byte(old + "\n[other]\nvalue=true # keep\n")
	got, err := editNativeTOML(input, old, target, exe)
	if err != nil || !bytes.HasPrefix(got, input) || !bytes.HasSuffix(got, []byte(codexNativeGroup(exe, "Interrupt"))) {
		t.Fatal("could not append a new managed event in its own scope", err)
	}
}
