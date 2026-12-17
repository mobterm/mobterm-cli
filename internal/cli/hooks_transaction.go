package cli

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
)

// The private journal stores bounded replacements and hashes, not an
// unbounded history. No discovery operation writes or resumes this journal.
type hookTransaction struct {
	Identity         *userConfigIdentity `json:"identity,omitempty"`
	ReconcileVersion string              `json:"reconcile_version,omitempty"`
	V                int                 `json:"v"`
	Agent            string              `json:"agent"`
	Path             string              `json:"path"`
	Action           string              `json:"action"`
	BeforeSHA        string              `json:"before_sha"`
	BeforeExists     bool                `json:"before_exists"`
	After            []byte              `json:"after"`
	AfterSHA         string              `json:"after_sha"`
	Mode             uint32              `json:"mode"`
	BeforeRecord     *HookRecord         `json:"before_record,omitempty"`
	AfterRecord      *HookRecord         `json:"after_record,omitempty"`
	BeforeRecordSHA  string              `json:"before_record_sha"`
	AfterRecordSHA   string              `json:"after_record_sha"`
	JSONFile         *hookFileChange     `json:"json_file,omitempty"`
	JSONFirst        bool                `json:"json_first,omitempty"`
}

// v2 journals also guard the adjacent hooks.json, including absence. Each file
// is atomically replaced; the journal makes interrupted multi-file work resumable.
type hookFileChange struct {
	Identity     *userConfigIdentity `json:"identity,omitempty"`
	Path         string              `json:"path"`
	BeforeSHA    string              `json:"before_sha"`
	BeforeExists bool                `json:"before_exists"`
	After        []byte              `json:"after"`
	AfterSHA     string              `json:"after_sha"`
	AfterExists  bool                `json:"after_exists"`
	Mode         uint32              `json:"mode"`
}

func (f hookFileChange) changed() bool {
	return f.BeforeExists != f.AfterExists || f.BeforeSHA != f.AfterSHA
}

func readHookFile(path string) ([]byte, hookFileChange, error) {
	return readUserConfig(path)
}

func (f hookFileChange) currentState() (hookFileChange, bool, error) {
	if f.Identity == nil {
		if err := legacyConfigRoute(f.Path); err != nil {
			return hookFileChange{}, false, err
		}
	}
	_, current, err := readHookFile(f.Path)
	if err != nil {
		return current, false, err
	}
	if f.Identity != nil && !sameConfigRoute(f.Identity, current.Identity) {
		return current, false, errors.New("hook recovery configuration target changed")
	}
	after := current.BeforeExists == f.AfterExists && current.BeforeSHA == f.AfterSHA
	before := current.BeforeExists == f.BeforeExists && current.BeforeSHA == f.BeforeSHA
	if !after && before && current.BeforeExists && current.Mode != f.Mode {
		return current, false, errors.New("hook recovery conflicts with configuration permissions; unchanged")
	}
	if !after && (!before || current.BeforeExists && f.Identity != nil && f.Identity.File != current.Identity.File) {
		return current, false, errors.New("hook recovery conflicts with user configuration; unchanged")
	}
	return current, after, nil
}

func (f hookFileChange) state() (bool, error) {
	_, after, err := f.currentState()
	return after, err
}

func (f hookFileChange) finish() error {
	current, after, err := f.currentState()
	if err != nil || after {
		return err
	}
	if f.Identity == nil {
		f.Identity = current.Identity
	}
	if err = publishUserConfig(f, false); err != nil {
		return diagnosticError("config_write_limited", err)
	}
	return nil
}
func (tx hookTransaction) primary() hookFileChange {
	// Removing a surviving hooks.json or a stale record must not recreate
	// an independently deleted Agent configuration.
	exists := tx.BeforeExists || tx.Action != "uninstall" || len(tx.After) != 0
	return hookFileChange{Path: tx.Path, Identity: tx.Identity, Mode: tx.Mode, BeforeExists: tx.BeforeExists, BeforeSHA: tx.BeforeSHA, AfterExists: exists, After: tx.After, AfterSHA: tx.AfterSHA}
}

func hookTransactionName(agent string) string { return "hooks-" + agent + "-pending.json" }
func readHookTransaction(s Store, agent string) (hookTransaction, error) {
	var tx hookTransaction
	b, err := secureRead(filepath.Join(s.Dir, hookTransactionName(agent)), 8*1024*1024)
	if err != nil {
		return tx, err
	}
	if decodeIntegrationRecord(b, &tx) != nil || (tx.V < 1 || tx.V > 5) || tx.Agent != agent || (tx.Action != "install" && tx.Action != "uninstall") || !filepath.IsAbs(tx.Path) || len(tx.After) > 2*1024*1024 || len(tx.BeforeSHA) != 64 || tx.AfterSHA != digest(string(tx.After)) || tx.BeforeRecordSHA != hookRecordDigest(tx.BeforeRecord) || tx.AfterRecordSHA != hookRecordDigest(tx.AfterRecord) || tx.Mode&^0777 != 0 || tx.Action == "install" && tx.AfterRecord == nil || tx.Action == "uninstall" && tx.AfterRecord != nil {
		return tx, errors.New("hook recovery journal invalid; configuration unchanged")
	}
	// V3 is reserved for reconciliation. Earlier binaries reject these
	// journals instead of accidentally replaying a newer migration.
	if tx.V == 3 && (tx.Action != "install" || tx.ReconcileVersion == "") ||
		tx.V < 3 && tx.ReconcileVersion != "" || tx.ReconcileVersion != "" && tx.Action != "install" ||
		tx.V >= 4 && (tx.Identity == nil || tx.JSONFile != nil && tx.JSONFile.Identity == nil) || tx.V < 4 && tx.Identity != nil ||
		tx.V == 1 && tx.JSONFile != nil || tx.V == 2 && tx.JSONFile == nil ||
		tx.JSONFirst && tx.JSONFile == nil || tx.JSONFile != nil && agent != "codex" {
		return tx, errors.New("hook recovery layout invalid")
	}
	if f := tx.JSONFile; f != nil {
		if f.Path != filepath.Join(filepath.Dir(tx.Path), "hooks.json") || len(f.BeforeSHA) != 64 || f.AfterSHA != digest(string(f.After)) || len(f.After) > 2*1024*1024 || f.Mode&^0777 != 0 || !f.AfterExists && len(f.After) != 0 {
			return tx, errors.New("hook recovery JSON journal invalid")
		}
	}
	// V5 keeps the old record for recovery after an explicit relocation.
	// Publication always uses the pinned new route, including after a crash.
	if tx.V == 5 && (tx.BeforeRecord == nil || !filepath.IsAbs(tx.BeforeRecord.Path) || tx.BeforeRecord.Path == tx.Path || tx.ReconcileVersion != "") {
		return tx, errors.New("invalid configuration relocation")
	}
	for _, r := range []*HookRecord{tx.BeforeRecord, tx.AfterRecord} {
		if r != nil && (r.Agent != agent || r.Path != tx.Path && !(tx.V == 5 && r == tx.BeforeRecord) || r.Managed == "" || r.CodexJSON != "" && tx.JSONFile == nil) {
			return tx, errors.New("hook recovery ownership invalid")
		}
	}
	return tx, nil
}
func hookTransactionState(s Store, tx hookTransaction) ([]byte, bool, error) {
	if tx.JSONFile != nil {
		if _, err := tx.JSONFile.state(); err != nil {
			return nil, false, err
		}
	}
	primary, after, err := tx.primary().currentState()
	if err != nil {
		return nil, false, err
	}
	data := primary.After
	var r HookRecord
	err = s.readJSON("hooks-"+tx.Agent+".json", &r)
	var current *HookRecord
	if err == nil {
		current = &r
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, false, err
	}
	if hookRecordDigest(current) != tx.BeforeRecordSHA && hookRecordDigest(current) != tx.AfterRecordSHA {
		return nil, false, errors.New("hook recovery conflicts with ownership; unchanged")
	}
	return data, after, nil
}
func removeHookFile(path string) error {
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	d, err := os.Open(filepath.Dir(path))
	if err != nil {
		return err
	}
	defer d.Close()
	return d.Sync()
}
func finishHookTransaction(s Store, tx hookTransaction) error {
	if tx.ReconcileVersion != "" && tx.ReconcileVersion != version {
		return errors.New("finish pending hook reconciliation using its original CLI version")
	}
	if tx.JSONFile != nil && tx.JSONFile.changed() {
		if sameUserConfigPath(tx.Path, tx.JSONFile.Path) {
			return errors.New("Codex configurations resolve to the same file")
		}
		ctx, cancel := hooksContext()
		defer cancel()
		target, err := userConfigTarget(tx.JSONFile.Path)
		if err != nil {
			return err
		}
		if tx.JSONFile.Identity != nil && tx.JSONFile.Identity.Target != target {
			return errors.New("hook recovery JSON target changed")
		}
		unlock, err := lockUserConfigTarget(ctx, tx.JSONFile.Path, target)
		if err != nil {
			return err
		}
		defer unlock()
	}
	data, after, err := hookTransactionState(s, tx)
	if err != nil {
		return err
	}
	if tx.Action == "install" {
		if err = s.writeJSON("hooks-"+tx.Agent+".json", tx.AfterRecord); err != nil {
			return err
		}
	}
	// Recheck after ownership persistence, immediately before replacing config.
	current, _, err := hookTransactionState(s, tx)
	if err != nil {
		return err
	}
	if !bytes.Equal(current, data) {
		return errors.New("hook config changed concurrently; retry")
	}
	if tx.JSONFile != nil && tx.JSONFirst {
		if err = tx.JSONFile.finish(); err != nil {
			return err
		}
		if _, after, err = hookTransactionState(s, tx); err != nil {
			return err
		}
	}
	if !after {
		if err = tx.primary().finish(); err != nil {
			return err
		}
	}
	if tx.JSONFile != nil && !tx.JSONFirst {
		if _, _, err = hookTransactionState(s, tx); err != nil {
			return err
		}
		if err = tx.JSONFile.finish(); err != nil {
			return err
		}
	}
	if tx.Action == "uninstall" {
		if err = removeHookFile(filepath.Join(s.Dir, "hooks-"+tx.Agent+".json")); err != nil {
			return err
		}
	}
	return removeHookFile(filepath.Join(s.Dir, hookTransactionName(tx.Agent)))
}

// Every persisted value must fit its normal reader. Large original notify argv
// can otherwise duplicate into Original and Chain and strand an unreadable record.
func hookRecordDigest(record *HookRecord) string {
	data, _ := json.Marshal(record)
	return digest(string(data))
}
func writeHookTransaction(s Store, tx hookTransaction) error {
	if tx.V >= 4 {
		changes := []hookFileChange{tx.primary()}
		if tx.JSONFile != nil {
			if sameUserConfigPath(tx.Path, tx.JSONFile.Path) {
				return errors.New("Codex configurations resolve to the same file")
			}
			changes = append(changes, *tx.JSONFile)
		}
		for _, change := range changes {
			if change.changed() {
				if err := publishUserConfig(change, true); err != nil {
					return diagnosticError("config_write_limited", err)
				}
			}
		}
	}
	tx.BeforeRecordSHA = hookRecordDigest(tx.BeforeRecord)
	tx.AfterRecordSHA = hookRecordDigest(tx.AfterRecord)
	if tx.AfterRecord != nil {
		record, err := json.MarshalIndent(tx.AfterRecord, "", "  ")
		if err != nil {
			return err
		}
		if len(record)+1 > 2*1024*1024 {
			return errors.New("hook ownership exceeds size limit")
		}
	}
	data, err := json.MarshalIndent(tx, "", "  ")
	if err != nil {
		return err
	}
	if len(data)+1 > 8*1024*1024 {
		return errors.New("hook recovery journal exceeds size limit")
	}
	return atomicWrite(filepath.Join(s.Dir, hookTransactionName(tx.Agent)), append(data, '\n'), 0600)
}
