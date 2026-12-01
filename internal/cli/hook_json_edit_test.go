package cli

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"testing"
)

func TestClaudeEquivalentEncodingKeepsUserBytes(t *testing.T) {
	s, _, executable := codexLayoutEnvironment(t)
	path, _ := configPath("claude")
	if err := ensureDir(filepath.Dir(path), false); err != nil {
		t.Fatal(err)
	}
	// Preserve the original key spelling, whitespace, delimiter layout,
	// sibling handler, and precision of unrelated configuration.
	const original = "{\r\n \"theme\"  :  \"dark\",\r\n \"budget\" : 9007199254740993\r\n}"
	writeLayoutFile(t, path, []byte(original), 0640)
	if err := changeClassicHooks(t.Context(), s, "claude", "install", path, executable, false, nil); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	data = bytes.ReplaceAll(data, []byte("notify --source claude"), []byte(`not\u0069fy --source claude`))
	data = bytes.Replace(data, []byte(`"dark"`), []byte(`"light"`), 1)
	if !bytes.Contains(data, []byte(`\u0069`)) {
		t.Fatal("missing escaped fixture")
	}
	writeLayoutFile(t, path, data, 0640)
	recordPath := filepath.Join(s.Dir, "hooks-claude.json")
	before := map[string]os.FileInfo{}
	for _, p := range []string{path, recordPath} {
		before[p], err = os.Stat(p)
		if err != nil {
			t.Fatal(err)
		}
	}
	for _, check := range []bool{true, false} {
		got := reconcileClassic(context.Background(), s, "claude", executable, classicProbe("claude"), check)
		if got.Status != "current" || got.Diagnostic != nil {
			t.Fatal(got)
		}
	}
	if got := inspectHook(s, "claude"); got.State != "complete" {
		t.Fatal(got)
	}
	assertNativeFilesUntouched(t, before)
	if err := changeClassicHooks(t.Context(), s, "claude", "uninstall", path, executable, false, nil); err != nil {
		t.Fatal(err)
	}
	after, _ := os.ReadFile(path)
	expected := bytes.Replace([]byte(original), []byte(`"dark"`), []byte(`"light"`), 1)
	if !bytes.Equal(after, expected) {
		t.Fatalf("changed user configuration: %q", after)
	}
}

func TestCodexJSONUpdatesOnlyOwnedGroup(t *testing.T) {
	const old = `{"Stop":[{"hooks":[{"type":"command","command":"old","timeout":1}]}]}`
	const next = `{"Stop":[{"hooks":[{"type":"command","command":"new","timeout":2}]}]}`
	const group = `{ "hooks" : [{"command":"\u006fld","timeout":1,"type":"command"}] }`
	const sibling = `{  "hooks" : [{"type":"command","command":"user"}] }`
	data := []byte("{\r\n  \"ho\\u006fks\"  : { \"Stop\" : [ " + sibling + ", " + group + ",  " + sibling + "] }, \"other\" : 9007199254740993\r\n}")
	out, err := updateCodexGroups(data, old, next)
	want := bytes.Replace(data, []byte(group), []byte(`{"hooks":[{"type":"command","command":"new","timeout":2}]}`), 1)
	if err != nil || !bytes.Equal(out, want) {
		t.Fatalf("unexpected group edit: %q, %v", out, err)
	}
	again, err := updateCodexGroups(out, next, next)
	if err != nil || !bytes.Equal(out, again) {
		t.Fatal("equal template changed file", err)
	}
}
