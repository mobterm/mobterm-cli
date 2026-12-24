package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"syscall"
	"time"

	"github.com/pelletier/go-toml/v2"
	"github.com/pelletier/go-toml/v2/unstable"
)

type HookRecord struct {
	Agent       string            `json:"agent"`
	Path        string            `json:"path"`
	Original    string            `json:"original,omitempty"`
	Managed     string            `json:"managed"`
	Chain       []string          `json:"chain,omitempty"`
	ClaudeOwned map[string]string `json:"claude_owned,omitempty"`
	CodexNative string            `json:"codex_native,omitempty"`
	CodexJSON   string            `json:"codex_json,omitempty"`
}

func shellQuote(s string) string { return "'" + strings.ReplaceAll(s, "'", "'\"'\"'") + "'" }
func configPath(agent string) (string, error) {
	h, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	switch agent {
	case "codex":
		base := os.Getenv("CODEX_HOME")
		if base == "" {
			base = filepath.Join(h, ".codex")
		}
		return filepath.Join(base, "config.toml"), nil
	case "antigravity":
		return filepath.Join(h, ".gemini", "config", "hooks.json"), nil
	case "claude":
		base := os.Getenv("CLAUDE_CONFIG_DIR")
		if base == "" {
			base = filepath.Join(h, ".claude")
		}
		return filepath.Join(base, "settings.json"), nil
	}
	return "", errors.New("agent does not support standalone hooks")
}

const finishPendingInstall = "finish_pending_install"

var errNoPendingInstall = errors.New("no pending hook installation to finish")

func (s Store) lockHookChange(ctx context.Context, agent, component string, finishOnly bool) (func(), error) {
	unlock, err := s.lockHookStore(ctx, agent, component, finishOnly)
	if err != nil {
		return nil, err
	}
	if gate, ok := ctx.Value(integrationGateKey{}).(func() error); ok {
		if err := gate(); err != nil {
			unlock()
			return nil, err
		}
	}
	return unlock, nil
}

func (s Store) lockHookStore(ctx context.Context, agent, component string, finishOnly bool) (func(), error) {
	if !finishOnly {
		return s.lock(ctx)
	}
	// Uninstall may have removed the store since the read-only preflight.
	// Acquire the lock through the existing directory without recreating it.
	exists, err := reconcileCandidate(s, agent, component)
	if err != nil {
		return nil, err
	}
	if !exists {
		return nil, errNoPendingInstall
	}
	return s.lockData(ctx, os.O_CREATE|os.O_RDWR, syscall.LOCK_EX)
}

// Recover only the journaled component. In particular, completing classic Claude
// hooks must not start a new Mod installation when the running Agent is too old.
func finishPendingHooks(ctx context.Context, s Store, agent, executable string) error {
	spec, ok := agentCompatibilities[agent]
	if !ok {
		return errors.New("unknown agent")
	}
	finished := false
	if spec.hasHooks() {
		tx, err := readHookTransaction(s, agent)
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		if err == nil && tx.Action == "install" {
			if err := changeClassicHooks(ctx, s, agent, finishPendingInstall, "", executable, false); err != nil {
				return err
			}
			finished = true
		}
	}
	if spec.hasAdapter() {
		var record nativeHookRecord
		err := s.readJSON(nativeRecordName(agent), &record)
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		if err == nil && record.Pending == "install" {
			return changeNativeHooks(ctx, s, agent, finishPendingInstall, "", executable, false)
		}
	}
	if finished {
		return nil
	}
	return errNoPendingInstall
}

func changeManagedHooks(ctx context.Context, s Store, agent, action string, finishOnly bool, executable string) (map[string]any, error) {
	var err error
	if finishOnly {
		err = finishPendingHooks(ctx, s, agent, executable)
	} else {
		if action == "uninstall" && registeredAgent(agent) {
			err = setIntegrationOptOut(ctx, s, agent, true)
		}
		if err == nil {
			err = changeHooks(ctx, s, agent, action, "", executable, true)
		}
		if err == nil && action == "install" {
			err = setIntegrationOptOut(ctx, s, agent, false)
		}
	}
	receipt := map[string]any{"v": 1, "agent": agent, "action": action, "ok": err == nil}
	// Only expose the stable classification. The underlying filesystem error
	// can include a user path, and a previous component may already be installed.
	if cause, ok := errors.AsType[*integrationError](err); ok && cause.code == "config_write_limited" {
		receipt["error"] = cause.code
	}
	if finishOnly && err == nil {
		receipt["recovered"] = true
	}
	spec := agentCompatibilities[agent]
	if !finishOnly && err == nil && action == "install" && (spec.hasAdapter() && !spec.hasHooks() || agent == "antigravity") {
		receipt["activation"] = "restart_required"
	}
	if !finishOnly && err == nil && action == "install" && spec.nativeReview {
		var record HookRecord
		if s.readJSON("hooks-codex.json", &record) == nil && (record.CodexNative != "" || record.CodexJSON != "") {
			receipt["activation"] = "native_review_required"
		}
	}
	return receipt, err
}

func changeHooks(ctx context.Context, s Store, agent, action, path, executable string, checkVersion bool) error {
	spec, ok := agentCompatibilities[agent]
	if !ok {
		return errors.New("agent must be codex, claude, opencode, pi, antigravity or omp")
	}
	if agent == "codex" && action == "uninstall" {
		// An explicit hooks uninstall removes the verified historical wrapper.
		// Whole-installation cleanup passes its pinned binary directly.
		executable = ""
	}
	if spec.hasHooks() {
		if err := changeClassicHooks(ctx, s, agent, action, path, executable, checkVersion); err != nil {
			return err
		}
		checkVersion = false // Claude's Mod shares the classic hook probe.
	}
	if spec.hasAdapter() {
		return changeNativeHooks(ctx, s, agent, action, path, executable, checkVersion)
	}
	return nil
}

// An explicit install can follow a moved configuration. Do not transfer
// ownership from a different, still-existing installation or a dangling link.
func formerConfigAbsent(agent, path string) bool {
	if !filepath.IsAbs(path) {
		return false
	}
	if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
		return false
	}
	if agent == "codex" {
		_, err := os.Lstat(filepath.Join(filepath.Dir(path), "hooks.json"))
		return errors.Is(err, os.ErrNotExist)
	}
	return true
}

func changeClassicHooks(ctx context.Context, s Store, agent, action, path, executable string, checkVersion bool) error {
	return changeClassicHooksConfirmed(ctx, s, agent, action, path, executable, checkVersion, nil)
}
func changeClassicHooksConfirmed(ctx context.Context, s Store, agent, action, path, executable string, checkVersion bool, confirmed *uninstallHookInput) error {
	if !agentCompatibilities[agent].hasHooks() {
		return errors.New("agent does not support standalone hooks")
	}
	first, preview := initialHookAction(action), action == previewFirstInstall
	finishOnly := action == finishPendingInstall
	if first || finishOnly {
		action = "install"
	}
	if action != "install" && action != "uninstall" {
		return errors.New("use hooks install or uninstall")
	}
	if checkVersion && action == "install" {
		if err := hookVersions(ctx, agent); err != nil {
			return err
		}
	}
	if path == "" {
		var err error
		path, err = configPath(agent)
		if err != nil {
			return err
		}
	}
	path, err := filepath.Abs(path)
	if err != nil {
		return err
	}
	target, err := userConfigTarget(path)
	if err != nil {
		return err
	}
	if err = nativeRealParents(filepath.Join(s.Dir, "ownership")); err != nil {
		return err
	}
	if !preview {
		unlock, err := s.lockHookChange(ctx, agent, "hooks", finishOnly)
		if err != nil {
			return err
		}
		defer unlock()
	}
	if first {
		if err := checkFirstInstall(s, agent, "hooks"); err != nil {
			return err
		}
	}
	if action == "install" {
		if err := checkUninstallFence(s); err != nil {
			return err
		}
	}
	tx, pendingErr := readHookTransaction(s, agent)
	if finishOnly && errors.Is(pendingErr, os.ErrNotExist) {
		return errNoPendingInstall
	}
	if pendingErr == nil {
		if first {
			return diagnosticError("ownership_ambiguous", errors.New("hook operation started during planning"))
		}
		if confirmed != nil {
			return errors.New("a hook transaction started after uninstall preview")
		}
		if !sameAgentConfigPath(agent, tx.Path, path) || tx.Identity != nil && tx.Identity.Target != target {
			return errors.New("hook recovery config root changed; unchanged")
		}
		if tx.Action != action {
			return errors.New("hook operation incomplete; finish the pending operation first")
		}
		configUnlock, err := lockUserConfigTarget(ctx, path, target)
		if err != nil {
			return err
		}
		defer configUnlock()
		return finishHookTransaction(s, tx)
	}
	if !errors.Is(pendingErr, os.ErrNotExist) {
		return pendingErr
	}
	data, primary, err := readHookFile(path)
	if err != nil {
		return err
	}
	if primary.Identity.Target != target {
		return errors.New("configuration target changed during selection")
	}
	recordName := "hooks-" + agent + ".json"
	var record HookRecord
	readErr := s.readJSON(recordName, &record)
	if readErr != nil && !errors.Is(readErr, os.ErrNotExist) {
		return readErr
	}
	var before *HookRecord
	if readErr == nil {
		if first {
			return diagnosticError("ownership_ambiguous", errors.New("hook ownership changed during planning"))
		}
		if record.Agent != agent || record.Managed == "" || !filepath.IsAbs(record.Path) {
			return errors.New("invalid hook ownership")
		}
		previous := record
		before = &previous
		if !sameAgentConfigPath(agent, record.Path, path) {
			if confirmed != nil || !formerConfigAbsent(agent, record.Path) {
				return errors.New("agent already managed at another path")
			}
			record.Path = path
		}
		if agent == "codex" && action == "uninstall" && executable == "" {
			argv, e := codexNotifyRecord(record, "")
			if e != nil {
				return e
			}
			executable = argv[0]
		}
		if record.Path != path {
			// Keep the logical Agent source used to record native hook trust.
			path = record.Path
			data, primary, err = readHookFile(path)
			if err != nil {
				return err
			}
			if primary.Identity.Target != target {
				return errors.New("recorded configuration target changed")
			}
		}
	}
	var result []byte
	var jsonFile *hookFileChange
	if agent == "codex" {
		result, record, jsonFile, err = editCodexLayout(data, action, path, executable, record)
	} else if agent == "antigravity" {
		result, record, err = editAntigravity(data, action, path, executable, record)
	} else {
		result, record, err = editClaude(data, action, path, executable, record)
	}
	if err != nil {
		return err
	}
	if first {
		// A new install has no ownership with which to change a trust slot
		// or re-enable an Agent's explicit hook disablement.
		switch agent {
		case "codex":
			enabled, e := codexNativeEnablement(data)
			if e != nil {
				return e
			}
			if !enabled {
				return errAdapterDisabled
			}
			if jsonFile == nil {
				return diagnosticError("ownership_ambiguous", errors.New("missing Codex layout"))
			}
			jsonData, existing, e := readHookFile(jsonFile.Path)
			if e != nil {
				return e
			}
			if existing.BeforeSHA != jsonFile.BeforeSHA || existing.BeforeExists != jsonFile.BeforeExists {
				return errors.New("hook file changed")
			}
			if code := codexStateChange(data, result, jsonData, jsonFile.After, path, HookRecord{}, record, true); code != "" {
				return diagnosticError(code, errors.New("Codex hook state requires review"))
			}
		case "claude":
			if e := checkNativeSettings(ctx, agent, path); e != nil {
				return e
			}
			hooks, e := parseClaudeHooks(data)
			if e != nil {
				return e
			}
			if found, _ := hooks.presence(record); found || record.Agent == "" {
				return diagnosticError("ownership_ambiguous", errors.New("unowned Claude hooks"))
			}
		}
	}
	if err = confirmed.verify(before, &primary, jsonFile); err != nil {
		return err
	}
	modified := !bytes.Equal(result, data) || jsonFile != nil && jsonFile.changed()
	if !modified && (before == nil || action == "install" && (record.Path == before.Path || record.Managed == "")) {
		return nil
	}
	if len(result) > 2*1024*1024 {
		return errors.New("hook result exceeds configuration size limit")
	}
	if preview {
		return nil
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	// Recheck the selected configuration under its adjacent lock before
	// writing intent. A read-only no-op needs no lock in the Agent directory.
	if modified {
		current, release, err := lockConfigEdit(ctx, primary)
		if err != nil {
			return err
		}
		defer release()
		primary = current
		if jsonFile != nil && !jsonFile.BeforeExists && jsonFile.Identity.Directory == "" {
			_, check, err := readHookFile(jsonFile.Path)
			if err != nil {
				return err
			}
			jsonFile.Identity.Directory = check.Identity.Directory
		}
	}
	var after *HookRecord
	if action == "install" {
		after = &record
	}
	tx = hookTransaction{V: 4, Identity: primary.Identity, Agent: agent, Path: path, Action: action, BeforeSHA: digest(string(data)), BeforeExists: primary.BeforeExists, After: result, AfterSHA: digest(string(result)), Mode: primary.Mode, BeforeRecord: before, AfterRecord: after}
	if before != nil && before.Path != path {
		tx.V = 5
	}
	if jsonFile != nil {
		tx.JSONFile = jsonFile
		// Remove the old source before adding the new one. A crash can leave
		// hooks temporarily absent, but never installs our handlers twice.
		tx.JSONFirst = before != nil && before.CodexJSON != ""
	}
	if err = writeHookTransaction(s, tx); err != nil {
		return err
	}
	tx, err = readHookTransaction(s, agent)
	if err != nil {
		return err
	}
	return finishHookTransaction(s, tx)
}
func rootNotify(data []byte) (start, end int, argv []string, err error) {
	var decoded map[string]any
	if err = toml.Unmarshal(data, &decoded); err != nil {
		return 0, 0, nil, errors.New("invalid TOML; config unchanged")
	}
	value, exists := decoded["notify"]
	if !exists {
		return -1, -1, nil, nil
	}
	items, ok := value.([]any)
	if !ok || len(items) == 0 {
		return 0, 0, nil, errors.New("existing notify must be an argv array")
	}
	for _, item := range items {
		s, ok := item.(string)
		if !ok {
			return 0, 0, nil, errors.New("notify argv contains non-string")
		}
		argv = append(argv, s)
	}
	var parser unstable.Parser
	parser.Reset(data)
	inTable := false
	for parser.NextExpression() {
		n := parser.Expression()
		if n.Kind == unstable.Table || n.Kind == unstable.ArrayTable {
			inTable = true
		}
		if inTable || n.Kind != unstable.KeyValue {
			continue
		}
		keys := n.Key()
		if !keys.Next() || string(keys.Node().Data) != "notify" {
			continue
		}
		key := keys.Node()
		if keys.Next() {
			continue
		}
		start = int(key.Raw.Offset)
		for start > 0 && data[start-1] != '\n' {
			start--
		}
		// All elements have been verified as strings. From the last string
		// token, TOML permits only whitespace, comments and a trailing comma
		// before the closing bracket. Verify the resulting single assignment.
		last := n.Value().Child()
		for last.Next().Valid() {
			last = last.Next()
		}
		for i := int(last.Raw.Offset + last.Raw.Length); i < len(data); i++ {
			switch data[i] {
			case '#':
				nl := bytes.IndexByte(data[i:], '\n')
				if nl < 0 {
					break
				}
				i += nl
			case ']':
				finish := len(data)
				if nl := bytes.IndexByte(data[i:], '\n'); nl >= 0 {
					finish = i + nl + 1
				}
				var candidate map[string]any
				if toml.Unmarshal(data[start:finish], &candidate) == nil && len(candidate) == 1 && reflect.DeepEqual(candidate["notify"], value) {
					return start, finish, argv, nil
				}
				return 0, 0, nil, errors.New("cannot isolate notify safely")
			case ' ', '\t', '\r', '\n', ',':
			default:
				return 0, 0, nil, errors.New("cannot isolate notify safely")
			}
		}
		return 0, 0, nil, errors.New("cannot isolate notify safely")
	}
	return 0, 0, nil, errors.New("root notify cannot be safely edited")
}

// A saved fragment must describe only the root notifier. In particular, never
// restore other keys from a damaged Original along with a valid argv.
func recordedNotify(fragment string) ([]string, error) {
	var root map[string]any
	_, _, argv, err := rootNotify([]byte(fragment))
	if err != nil || toml.Unmarshal([]byte(fragment), &root) != nil || len(root) != 1 || len(argv) == 0 {
		return nil, diagnosticError("record_invalid", errors.New("invalid recorded Codex notifier"))
	}
	return argv, nil
}

func codexNotifyRecord(r HookRecord, executable string) ([]string, error) {
	expected, err := recordedNotify(r.Managed)
	if err != nil || len(expected) != 5 || !filepath.IsAbs(expected[0]) || !reflect.DeepEqual(expected[1:], []string{"notify", "--source", "codex", "--mobterm-chain"}) {
		return nil, diagnosticError("record_invalid", errors.New("invalid recorded Codex wrapper"))
	}
	var original []string
	if r.Original != "" {
		original, err = recordedNotify(r.Original)
	}
	if err != nil || !reflect.DeepEqual(original, r.Chain) || recursiveNotify(original, expected[0]) {
		return nil, diagnosticError("record_invalid", errors.New("invalid recorded Codex notify chain"))
	}
	if executable != "" && expected[0] != executable {
		if !codexOwnedCommands(r, expected[0]) {
			return nil, diagnosticError("record_invalid", errors.New("recorded Codex commands disagree on the CLI path"))
		}
		return nil, diagnosticError("cli_path_changed", errors.New("recorded CLI path differs from current executable"))
	}
	return expected, nil
}

func recursiveNotify(argv []string, executable string) bool {
	for _, arg := range argv {
		if arg == "--mobterm-chain" || filepath.Base(arg) == "mobterm-cli" || arg == executable {
			return true
		}
	}
	return false
}

func codexNotifyBlock(argv []string) string {
	encoded, _ := json.Marshal(argv)
	return "# mobterm-cli managed notify v1\nnotify = " + string(encoded) + "\n# end mobterm-cli managed notify\n"
}

func restoreCodexNotify(data []byte, start, end int, r HookRecord) ([]byte, error) {
	replacement := []byte(r.Original)
	fragment := data[start:end]
	var parser unstable.Parser
	parser.KeepComments = true
	parser.Reset(fragment)
	// Preserve comments inside a reformatted argv or after the assignment.
	var comments []byte
	var collect func(*unstable.Node)
	collect = func(n *unstable.Node) {
		for ; n.Valid(); n = n.Next() {
			if n.Kind == unstable.Comment {
				comments = append(comments, parser.Raw(n.Raw)...)
				if bytes.HasPrefix(fragment[int(n.Raw.Offset+n.Raw.Length):], []byte("\r\n")) {
					comments = append(comments, '\r')
				}
				comments = append(comments, '\n')
			}
			collect(n.Child())
		}
	}
	for parser.NextExpression() {
		collect(parser.Expression())
	}
	// Strip only exact generated marker lines adjacent to this root key.
	for _, newline := range []string{"\r\n", "\n"} {
		open := "# mobterm-cli managed notify v1" + newline
		if at := start - len(open); at >= 0 && (at == 0 || data[at-1] == '\n') && string(data[at:start]) == open {
			start = at
			break
		}
	}
	for _, newline := range []string{"\r\n", "\n"} {
		close := "# end mobterm-cli managed notify" + newline
		if bytes.HasPrefix(data[end:], []byte(close)) {
			end += len(close)
			break
		}
	}
	if len(replacement) > 0 && replacement[len(replacement)-1] != '\n' && (len(comments) > 0 || end < len(data)) {
		replacement = append(replacement, '\n')
	}
	out := append(append([]byte{}, data[:start]...), replacement...)
	out = append(out, comments...)
	out = append(out, data[end:]...)
	var before, after map[string]any
	if toml.Unmarshal(data, &before) != nil || toml.Unmarshal(out, &after) != nil {
		return nil, errCodexSpan
	}
	delete(before, "notify")
	if len(r.Chain) > 0 {
		before["notify"] = after["notify"]
	}
	_, _, restored, err := rootNotify(out)
	if err != nil || !reflect.DeepEqual(restored, r.Chain) || !maps.EqualFunc(before, after, reflect.DeepEqual) {
		return nil, errCodexSpan
	}
	return out, nil
}

func editCodex(data []byte, action, path, executable string, r HookRecord) ([]byte, HookRecord, error) {
	start, end, chain, err := rootNotify(data)
	if err != nil {
		return nil, r, diagnosticError("config_parse_failed", err)
	}
	if r.Managed != "" {
		recorded := executable
		if action == "install" {
			recorded = ""
		}
		expected, err := codexNotifyRecord(r, recorded)
		if err != nil {
			return nil, r, err
		}
		if reflect.DeepEqual(chain, expected) {
			if action == "uninstall" {
				out, err := restoreCodexNotify(data, start, end, r)
				return out, r, err
			}
			if action == "install" && expected[0] != executable {
				// Restore in memory first so the new wrapper keeps the user's
				// original notifier, including comments and its exact arguments.
				out, err := restoreCodexNotify(data, start, end, r)
				if err != nil {
					return nil, r, err
				}
				return editCodex(out, action, path, executable, HookRecord{})
			}
			return data, r, nil
		}
		if start >= 0 || action != "install" {
			return nil, r, diagnosticError("managed_semantics_changed", errors.New("managed Codex notify changed; configuration unchanged"))
		}
	}
	if action == "uninstall" {
		return data, r, nil
	}
	if start < 0 && r.Original != "" {
		// A deleted wrapper can be repaired while the rest of the
		// integration still exists. Fresh installations have no chain.
		chain = r.Chain
	}
	if recursiveNotify(chain, executable) {
		return nil, r, errors.New("refusing recursive notify wrapper")
	}
	managed := codexNotifyBlock([]string{executable, "notify", "--source", "codex", "--mobterm-chain"})
	r = HookRecord{Agent: "codex", Path: path, Managed: managed, Chain: chain, Original: r.Original}
	if start >= 0 {
		r.Original = string(data[start:end])
		return append(append(append([]byte{}, data[:start]...), managed...), data[end:]...), r, nil
	}
	return append([]byte(managed), data...), r, nil
}

func claudeHooksSetting(root *jsoncNode) error {
	for _, key := range []string{"disableAllHooks", "allowManagedHooksOnly"} {
		if setting := root.keys[key]; setting != nil {
			switch setting.kind {
			case 't':
				return errAdapterDisabled
			case 'f':
			default:
				return errAdapterSettings
			}
		}
	}
	return nil
}

func knownClaudeCommand(event, text, command, managedExecutable string) bool {
	return text == managedExecutable+" interaction wait --source claude" && (event == "PreToolUse" || event == "Elicitation") || text == command && (event == "UserPromptSubmit" || event == "Notification") || text == managedExecutable+" observe --source claude" && (event == "PreToolUse" || event == "PostToolUse" || event == "PostToolUseFailure" || event == "Stop" || event == "Elicitation") || text == managedExecutable+" approval wait --source claude" && event == "PermissionRequest"
}

func recordedClaudeExecutable(managed string) string {
	return recordedNotifierExecutable(managed, "claude")
}

func recordedNotifierExecutable(managed, agent string) string {
	if agent == "antigravity" {
		var ok bool
		managed, ok = strings.CutPrefix(managed, "exec ")
		if !ok {
			return ""
		}
	}
	prefix, ok := strings.CutSuffix(managed, " notify --source "+agent)
	if !ok || len(prefix) < 2 || prefix[0] != '\'' || prefix[len(prefix)-1] != '\'' {
		return ""
	}
	executable := strings.ReplaceAll(prefix[1:len(prefix)-1], "'\"'\"'", "'")
	if !filepath.IsAbs(executable) || shellQuote(executable) != prefix {
		return ""
	}
	return executable
}

// Historical templates can use an earlier verb or timeout. Only accept
// the shapes emitted by this integration before trusting an ownership record.
func recordedClaudeCommand(recorded, event, managed, prefix string) (string, bool) {
	raw := []byte(recorded)
	root, err := parseJSONC(raw)
	if err != nil || !json.Valid(raw) {
		return "", false
	}
	expectedKeys := 1
	if event == "Notification" {
		matcher := root.keys["matcher"]
		if matcher == nil || matcher.kind != '"' || matcher.text != "^(permission_prompt|elicitation_dialog|idle_prompt)$" {
			return "", false
		}
		expectedKeys++
	}
	handlers := root.keys["hooks"]
	if len(root.keys) != expectedKeys || handlers == nil || handlers.kind != '[' || len(handlers.children) != 1 {
		return "", false
	}
	handler := handlers.children[0]
	kind, command, timeout := handler.keys["type"], handler.keys["command"], handler.keys["timeout"]
	if len(handler.keys) != 3 || kind == nil || kind.text != "command" || command == nil || timeout == nil {
		return "", false
	}
	var seconds int
	return command.text, json.Unmarshal(raw[timeout.start:timeout.end], &seconds) == nil && seconds > 0 &&
		knownClaudeCommand(event, command.text, managed, prefix)
}

// A user may add unrelated handlers to the same group. Compare all group
// properties and the complete individual handler against the stored entry.
func matchesClaudeEntry(entry, cmd map[string]json.RawMessage, recorded string) bool {
	candidate := make(map[string]json.RawMessage, len(entry))
	for key, value := range entry {
		candidate[key] = value
	}
	candidate["hooks"], _ = json.Marshal([]map[string]json.RawMessage{cmd})
	actual, _ := json.Marshal(candidate)
	return equalHookJSON(actual, []byte(recorded))
}

var errClaudeHookMissing = errors.New("managed Claude hook was edited or removed; config left unchanged")

type claudeEvents map[string][]map[string]json.RawMessage

func parseClaudeHooks(data []byte) (claudeEvents, error) {
	var root map[string]json.RawMessage
	if len(data) > 0 {
		if _, err := parseJSONC(data); err != nil {
			return nil, diagnosticError("config_parse_failed", err)
		}
	}
	if len(data) == 0 {
		root = map[string]json.RawMessage{}
	} else if json.Unmarshal(data, &root) != nil || root == nil {
		return nil, diagnosticError("config_parse_failed", errors.New("invalid Claude JSON; config unchanged"))
	}
	hooks := map[string][]map[string]json.RawMessage{}
	if raw, ok := root["hooks"]; ok {
		if json.Unmarshal(raw, &hooks) != nil || hooks == nil {
			return nil, diagnosticError("config_parse_failed", errors.New("unsupported Claude hook shape"))
		}
	}
	for _, entries := range hooks {
		if entries == nil {
			return nil, diagnosticError("config_parse_failed", errors.New("unsupported Claude hook shape"))
		}
		for _, entry := range entries {
			var commands []map[string]json.RawMessage
			if entry == nil || json.Unmarshal(entry["hooks"], &commands) != nil || commands == nil {
				return nil, diagnosticError("config_parse_failed", errors.New("unsupported Claude hook entry"))
			}
			for _, cmd := range commands {
				if cmd == nil {
					return nil, diagnosticError("config_parse_failed", errors.New("unsupported Claude hook command"))
				}
			}
		}
	}
	return hooks, nil
}

// A matcher selects an event, not an installation. A third-party command
// may remain in a group after the Mobterm handler has been removed.
func (hooks claudeEvents) presence(r HookRecord) (present, notify bool) {
	for event, entries := range hooks {
		for _, entry := range entries {
			var commands []map[string]json.RawMessage
			_ = json.Unmarshal(entry["hooks"], &commands)
			for _, command := range commands {
				var text string
				_ = json.Unmarshal(command["command"], &text)
				if looksManagedClaude(text, r.Managed) {
					present = true
					if text == r.Managed && matchesClaudeEntry(entry, command, r.ClaudeOwned[event]) {
						return true, true
					}
				}
			}
		}
	}
	return present, false
}

func editClaude(data []byte, action, path, executable string, r HookRecord) ([]byte, HookRecord, error) {
	if r.Managed == "" && len(r.ClaudeOwned) != 0 {
		return nil, r, diagnosticError("record_invalid", errors.New("Claude ownership command missing"))
	}
	hooks, err := parseClaudeHooks(data)
	if err != nil {
		return nil, r, err
	}
	if r.Managed != "" && action != "reconcile" {
		if present, _ := hooks.presence(r); !present {
			r = HookRecord{}
		}
	}
	if r.Managed != "" && r.ClaudeOwned == nil {
		return nil, r, errors.New("legacy Claude hook ownership is unknown; manually review hooks before reinstalling or removing; config left unchanged")
	}
	// Without an installation record, existing commands belong to the user.
	if action == "uninstall" && r.Managed == "" {
		return data, r, nil
	}
	command := shellQuote(executable) + " notify --source claude"
	if r.Managed != "" {
		if recordedClaudeExecutable(r.Managed) == "" {
			return nil, r, diagnosticError("record_invalid", errors.New("invalid Claude ownership command"))
		}
		command = r.Managed
	}
	// Match the original command and handler before rendering an explicit
	// install for the selected CLI. Other actions stay on the recorded path.
	originalCommand := command
	originalExecutable := strings.TrimSuffix(command, " notify --source claude")
	if action == "install" {
		command = shellQuote(executable) + " notify --source claude"
	}
	managedExecutable := strings.TrimSuffix(command, " notify --source claude")
	events := []struct{ name, matcher string }{
		{"UserPromptSubmit", ""},
		{"Notification", "^(permission_prompt|elicitation_dialog|idle_prompt)$"},
		{"PreToolUse", ""}, {"PostToolUse", ""}, {"PostToolUseFailure", ""}, {"PermissionRequest", ""}, {"Stop", ""}, {"Elicitation", ""},
	}
	if r.Managed != "" {
		for event, entries := range hooks {
			for _, entry := range entries {
				var cmds []map[string]json.RawMessage
				_ = json.Unmarshal(entry["hooks"], &cmds)
				for _, cmd := range cmds {
					var text string
					_ = json.Unmarshal(cmd["command"], &text)
					validManaged := knownClaudeCommand(event, text, originalCommand, originalExecutable)
					if action == "reconcile" && validManaged && r.ClaudeOwned[event] == "" {
						return nil, r, diagnosticError("ownership_ambiguous", errors.New("Claude hook command has no ownership"))
					}
					if !validManaged && (looksManagedClaude(text, originalCommand) || looksManagedClaude(text, command)) {
						return nil, r, diagnosticError("managed_semantics_changed", errors.New("managed Claude command was moved or modified; config unchanged"))
					}
				}
			}
		}
	}
	owned := make(map[string]string, len(r.ClaudeOwned))
	for event, entry := range r.ClaudeOwned {
		owned[event] = entry
	}
	var edits []hookJSONEdit
	for _, event := range events {
		// A historical record need not own every event. Only an explicit install
		// may add an unowned event (including one subsequently removed by hand).
		if action == "reconcile" && owned[event.name] == "" {
			continue
		}
		eventCommand := command
		timeout := 10
		if event.name == "PermissionRequest" {
			eventCommand = managedExecutable + " approval wait --source claude"
			timeout = 130
		} else if event.name != "UserPromptSubmit" && event.name != "Notification" {
			eventCommand = managedExecutable + " observe --source claude"
		}
		if event.name == "PreToolUse" || event.name == "Elicitation" {
			timeout = 330
			eventCommand = managedExecutable + " interaction wait --source claude"
		}
		managedCommand, _ := json.Marshal(map[string]any{"type": "command", "command": eventCommand, "timeout": timeout})
		managedEntry := map[string]json.RawMessage{"hooks": json.RawMessage("[" + string(managedCommand) + "]")}
		if event.matcher != "" {
			managedEntry["matcher"], _ = json.Marshal(event.matcher)
		}
		encodedEntry, _ := json.Marshal(managedEntry)
		recorded, hasRecord := owned[event.name]
		expectedCommand := ""
		if hasRecord {
			var ok bool
			expectedCommand, ok = recordedClaudeCommand(recorded, event.name, originalCommand, originalExecutable)
			if !ok {
				return nil, r, diagnosticError("record_invalid", errors.New("invalid Claude hook ownership record"))
			}
		}
		entries := hooks[event.name]
		found := false
		ownedMatches := 0
		for groupIndex, entry := range entries {
			var commands []map[string]json.RawMessage
			_ = json.Unmarshal(entry["hooks"], &commands)
			for handlerIndex, cmd := range commands {
				var text string
				_ = json.Unmarshal(cmd["command"], &text)
				if text == eventCommand || expectedCommand != "" && text == expectedCommand {
					found = true
					if hasRecord {
						ownedMatches++
						encodedCommand, _ := json.Marshal(cmd)
						if ownedMatches > 1 {
							return nil, r, diagnosticError("ownership_ambiguous", errors.New("duplicate managed Claude hook"))
						}
						if !matchesClaudeEntry(entry, cmd, recorded) {
							return nil, r, diagnosticError("managed_semantics_changed", errors.New("managed Claude hook was edited"))
						}
						edit := hookJSONEdit{event: event.name, group: groupIndex, handler: handlerIndex}
						if action == "uninstall" {
							edits = append(edits, edit)
						} else if !equalHookJSON(encodedCommand, managedCommand) {
							edit.value = managedCommand
							edits = append(edits, edit)
							owned[event.name] = string(encodedEntry)
						}
					}
				}
			}
		}
		// A third-party command with the same matcher is independent.
		// Explicit installation appends our missing entry alongside it.
		// Automatic maintenance never enables a removed event.
		if hasRecord && ownedMatches == 0 && action == "reconcile" {
			return nil, r, errClaudeHookMissing
		}
		if action == "install" && !found {
			edits = append(edits, hookJSONEdit{event: event.name, group: -1, handler: -1, value: encodedEntry})
			owned[event.name] = string(encodedEntry)
		}
	}
	if len(edits) == 0 {
		return data, r, nil
	}
	result, err := editHookJSON(data, edits, true)
	if err != nil {
		return nil, r, diagnosticError("edit_span_unavailable", err)
	}
	return result, HookRecord{Agent: "claude", Path: path, Managed: command, ClaudeOwned: owned}, nil
}
func hooksContext() (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.Background(), 10*time.Second)
}
