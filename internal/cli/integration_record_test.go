package cli

import (
	"bytes"
	"context"
	"maps"
	"os"
	"path/filepath"
	"testing"
)

func insertRecordAlias(t *testing.T, path, before, insert string) []byte {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	conflict := bytes.Replace(data, []byte(before), []byte(insert+before), 1)
	if bytes.Equal(conflict, data) {
		t.Fatal("fixture field missing")
	}
	writeLayoutFile(t, path, conflict, 0600)
	return data
}

func TestOwnershipRecordFieldAliases(t *testing.T) {
	t.Run("classic", func(t *testing.T) {
		s, path, exe := codexLayoutEnvironment(t)
		data, record, err := editCodex([]byte("model='keep'\n"), "install", path, exe, HookRecord{})
		if err != nil || s.writeJSON("hooks-codex.json", record) != nil {
			t.Fatal("could not prepare historical notify")
		}
		writeLayoutFile(t, path, data, 0600)
		recordPath := filepath.Join(s.Dir, "hooks-codex.json")
		good := insertRecordAlias(t, recordPath, `"path":`, `"Path":"/another/config.toml",`)
		files, store := providerSnapshot(t, filepath.Dir(path)), providerSnapshot(t, s.Dir)
		for _, check := range []bool{true, false} {
			row := runReconcileTest(t, check, 2).Agents[0].Components[0]
			if row.Diagnostic == nil || row.Diagnostic.Code != "record_invalid" {
				t.Fatal(row)
			}
			if !maps.Equal(files, providerSnapshot(t, filepath.Dir(path))) || !maps.Equal(store, providerSnapshot(t, s.Dir)) {
				t.Fatal("ambiguous record changed on disk")
			}
		}
		writeLayoutFile(t, recordPath, good, 0600)
		if r := runReconcileTest(t, false, 0); r.Agents[0].Components[0].Status != "updated" {
			t.Fatal(r)
		}
	})

	t.Run("asset metadata", func(t *testing.T) {
		f := newNativeMigrationFixture(t, "opencode")
		insertRecordAlias(t, f.recordPath, `"sha256":`, `"SHA256":"conflicting",`)
		before := f.snapshot(t)
		for _, check := range []bool{true, false} {
			row := f.run(check)
			if row.Diagnostic == nil || row.Diagnostic.Code != "record_invalid" {
				t.Fatal(row)
			}
			assertNativeFilesUntouched(t, before)
		}
	})

	t.Run("journal", func(t *testing.T) {
		s, tx, exe := codexLayoutJournal(t, "install")
		pending := filepath.Join(s.Dir, hookTransactionName("codex"))
		good := insertRecordAlias(t, pending, `"managed":`, `"Managed":"other",`)
		files, store := providerSnapshot(t, filepath.Dir(tx.Path)), providerSnapshot(t, s.Dir)
		for _, check := range []bool{true, false} {
			row := runReconcileTest(t, check, 2).Agents[0].Components[0]
			if row.Reason != "pending_conflict" {
				t.Fatal(row)
			}
			if !maps.Equal(files, providerSnapshot(t, filepath.Dir(tx.Path))) || !maps.Equal(store, providerSnapshot(t, s.Dir)) {
				t.Fatal("ambiguous journal was consumed")
			}
		}
		writeLayoutFile(t, pending, good, 0600)
		if err := changeHooks(context.Background(), s, "codex", tx.Action, tx.Path, exe, false); err != nil {
			t.Fatal(err)
		}
		if _, err := os.Stat(pending); !os.IsNotExist(err) {
			t.Fatal("valid historical journal not recovered")
		}
	})

	t.Run("case-sensitive map keys", func(t *testing.T) {
		var record HookRecord
		if err := decodeIntegrationRecord([]byte(`{"Path":"/old","claude_owned":{"Stop":"x","stop":"y"}}`), &record); err != nil || record.Path != "/old" || len(record.ClaudeOwned) != 2 {
			t.Fatal("lost compatible spelling or event names", err)
		}
		var native nativeHookRecord
		if err := decodeIntegrationRecord([]byte(`{"files":{"/A":{"sha256":"x"},"/a":{"sha256":"y"}}}`), &native); err != nil || len(native.Files) != 2 {
			t.Fatal("lost distinct asset paths", err)
		}
	})
}
