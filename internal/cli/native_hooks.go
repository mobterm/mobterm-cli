package cli

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/mobterm/mobterm-cli/adapters"
)

const nativeAdapterRevision = 7

type nativeOwnedFile struct {
	SHA         string `json:"sha256"`
	PreviousSHA string `json:"previous_sha256,omitempty"`
}
type nativeHookRecord struct {
	ClaudeSkill       bool                       `json:"claude_skill,omitempty"`
	ConfigGuard       *hookFileChange            `json:"config_guard,omitempty"`
	HostToken         string                     `json:"host_token,omitempty"`
	V                 int                        `json:"v"`
	Agent             string                     `json:"agent"`
	Path              string                     `json:"path"`
	Reference         string                     `json:"reference,omitempty"`
	Executable        string                     `json:"executable"`
	Store             string                     `json:"store"`
	Revision          int                        `json:"revision"`
	Pending           string                     `json:"pending,omitempty"`
	ReconcileVersion  string                     `json:"reconcile_version,omitempty"`
	ReferenceRequired bool                       `json:"reference_required,omitempty"`
	Files             map[string]nativeOwnedFile `json:"files"`
}

func nativeDigest(data []byte) string { sum := sha256.Sum256(data); return hex.EncodeToString(sum[:]) }
func nativeConfigPath(agent string) (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	var root string
	switch agent {
	case "opencode":
		root = os.Getenv("OPENCODE_CONFIG_DIR")
		if root == "" {
			root = os.Getenv("XDG_CONFIG_HOME")
			if root == "" {
				root = filepath.Join(home, ".config")
			}
			root = filepath.Join(root, "opencode")
		}
		root = filepath.Join(root, "cli.json")
	case "claude":
		return configPath("claude")
	case "omp":
		root, err = ompAgentDirectory()
		if err != nil {
			return "", err
		}
		root = filepath.Join(root, "extensions", "mobterm-omp.ts")
	case "pi":
		root = os.Getenv("PI_CODING_AGENT_DIR")
		if root == "" {
			root = filepath.Join(home, ".pi", "agent")
		}
		if root == "~" {
			root = home
		} else if strings.HasPrefix(root, "~/") {
			root = filepath.Join(home, root[2:])
		}
		// Bind a configured root alias before entering the private extensions directory.
		if err := nativeRealParents(filepath.Join(root, "settings.json")); err != nil {
			resolved, e := userConfigTarget(root)
			if e != nil {
				return "", e
			}
			root = resolved
		}
		root = filepath.Join(root, "extensions", "mobterm-jumpto.ts")
	default:
		return "", errors.New("unknown native agent")
	}
	return filepath.Abs(root)
}

// Codex may load a second file relative to the selected configuration root.
func sameAgentConfigPath(agent, recorded, selected string) bool {
	if recorded == selected {
		return true
	}
	if !sameUserConfigPath(recorded, selected) {
		return false
	}
	return agent != "codex" || sameUserConfigPath(filepath.Join(filepath.Dir(recorded), "hooks.json"), filepath.Join(filepath.Dir(selected), "hooks.json"))
}

// Verify every existing directory, including ancestors of the destination. The
// standard macOS and FreeBSD aliases are not user configuration links.
func nativeRealParents(path string) error {
	for dir := filepath.Dir(path); ; dir = filepath.Dir(dir) {
		info, err := os.Lstat(dir)
		if err == nil {
			var alias string
			switch {
			case runtime.GOOS == "darwin" && (dir == "/var" || dir == "/tmp"):
				alias = "/private" + dir
			case runtime.GOOS == "freebsd" && dir == "/home":
				alias = "/usr/home"
			}
			if alias != "" && info.Mode()&os.ModeSymlink != 0 {
				target, e := os.Readlink(dir)
				if !filepath.IsAbs(target) {
					target = filepath.Join(filepath.Dir(dir), target)
				}
				if e != nil || target != alias {
					return diagnosticError("unsafe_file_type", errors.New("unsafe system directory alias"))
				}
			} else if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
				return diagnosticError("unsafe_file_type", errors.New("native integration directory is not a real directory"))
			}
		} else if !errors.Is(err, os.ErrNotExist) {
			return err
		}
		if filepath.Dir(dir) == dir {
			return nil
		}
	}
}
func nativeRead(path string) ([]byte, bool, os.FileMode, error) {
	if err := nativeRealParents(path); err != nil {
		return nil, false, 0, err
	}
	data, mode, err := secureReadWithMode(path, 2*1024*1024)
	if errors.Is(err, os.ErrNotExist) {
		return nil, false, 0600, nil
	}
	if err != nil {
		return nil, false, 0, err
	}
	return data, true, mode, nil
}
func nativeRenderedFiles(s Store, agent, path, executable string) (map[string][]byte, string, error) {
	var record nativeHookRecord
	if err := s.readJSON(nativeRecordName(agent), &record); err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, "", err
	}
	return record.renderAssets(s, agent, path, executable, record.HostToken)
}

func extensionAdapter(agent string) bool { return agent == "pi" || agent == "omp" }

// Keep the logical extension path for settings and fingerprint the actual
// file in the selected directory. Never follow a link at the credential itself.
func extensionAssetPath(path string) (string, error) {
	if nativeRealParents(path) == nil {
		return path, nil
	}
	parent, err := userConfigTarget(filepath.Dir(path))
	if err != nil {
		return "", err
	}
	return filepath.Join(parent, filepath.Base(path)), nil
}

func checkNewClaudeSkill(path string) error {
	root := claudeSkillPath(path)
	if err := nativeRealParents(filepath.Join(root, "plugin.json")); err != nil {
		return err
	}
	return filepath.WalkDir(root, func(name string, entry os.DirEntry, err error) error {
		if err != nil {
			if name == root && errors.Is(err, os.ErrNotExist) {
				return nil
			}
			return err
		}
		if !entry.IsDir() || name != root && name != filepath.Join(root, "hooks") && name != filepath.Join(root, ".claude-plugin") {
			return errors.New("Claude skill already exists without ownership; integration unchanged")
		}
		return nil
	})
}

func claudeSkillPath(path string) string {
	return filepath.Join(filepath.Dir(path), "skills", "mobterm-message-reply")
}

// A new install or an all-Agent upgrade can enroll a Claude skills-directory Mod.
// Legacy journals and background reconciliation keep the original path.
// An explicit upgrade retains the private copy for existing --plugin-dir
// launches, with both sets covered by the same ownership and removal journal.
func (r nativeHookRecord) renderAssets(s Store, agent, path, executable, token string) (map[string][]byte, string, error) {
	files, reference, err := renderNativeAssets(s, agent, path, executable, token)
	if err != nil || !r.ClaudeSkill {
		return files, reference, err
	}
	if agent != "claude" {
		return nil, "", errors.New("invalid native adapter")
	}
	skill := claudeSkillPath(path)
	result := make(map[string][]byte)
	for asset, data := range files {
		rel, err := filepath.Rel(reference, asset)
		if err != nil {
			return nil, "", err
		}
		result[filepath.Join(skill, rel)] = data
		if r.Reference == reference {
			result[asset] = data
		}
	}
	if r.Reference != reference {
		reference = skill
	}
	return result, reference, nil
}

func renderNativeAssets(s Store, agent, path, executable, hostToken string) (map[string][]byte, string, error) {
	cli, _ := json.Marshal(executable)
	state, _ := json.Marshal(s.Dir)
	render := func(name string) ([]byte, error) {
		b, err := adapters.Native.ReadFile(name)
		if err != nil {
			return nil, err
		}
		for token, asset := range map[string]string{"__MOBTERM_MINIMUM_JS__": "shared/minimum.js", "__MOBTERM_REPLY_JS__": "shared/reply.js"} {
			if bytes.Contains(b, []byte(token)) {
				snippet, err := adapters.Native.ReadFile(asset)
				if err != nil {
					return nil, err
				}
				b = bytes.ReplaceAll(b, []byte(token), snippet)
			}
		}
		token, _ := json.Marshal(hostToken)
		b = bytes.ReplaceAll(b, []byte(`"__MOBTERM_HOST_TOKEN__"`), token)
		b = bytes.ReplaceAll(b, []byte("__MOBTERM_MINIMUMS_JSON__"), []byte(adapters.MinimumJSON))
		b = bytes.ReplaceAll(b, []byte("__MOBTERM_CLI_JSON__"), cli)
		b = bytes.ReplaceAll(b, []byte("__MOBTERM_STORE_JSON__"), state)
		return b, nil
	}
	files := map[string][]byte{}
	reference := ""
	if agent == "claude" {
		reference = filepath.Join(s.Dir, "native", "claude-reply")
		for name, target := range map[string]string{"plugin.json": ".claude-plugin/plugin.json", "hooks.json": "hooks/hooks.json", "register.js": "hooks/register.js"} {
			b, err := render("claude/" + name)
			if err != nil {
				return nil, "", err
			}
			files[filepath.Join(reference, target)] = b
		}
	} else if extensionAdapter(agent) {
		name := "pi/mobterm-jumpto.ts"
		if agent == "omp" {
			name = "omp/mobterm-omp.ts"
		}
		b, err := render(name)
		if err != nil {
			return nil, "", err
		}
		asset, err := extensionAssetPath(path)
		if err != nil {
			return nil, "", err
		}
		files[asset] = b
	} else {
		reference = filepath.Join(s.Dir, "native", "opencode")
		for _, name := range []string{"package.json", "tui.js"} {
			b, err := render("opencode/" + name)
			if err != nil {
				return nil, "", err
			}
			files[filepath.Join(reference, name)] = b
		}
	}
	return files, reference, nil
}
func nativeRecordName(agent string) string { return "native-hooks-" + agent + ".json" }

func nativeOtherOpenCodeInstallation(ctx context.Context, data []byte, reference string) error {
	if len(bytes.TrimSpace(data)) == 0 {
		return nil
	}
	root, err := parseJSONC(data)
	if err != nil {
		return diagnosticError("config_parse_failed", err)
	}
	plugins := root.keys["plugins"]
	if plugins == nil || plugins.kind != '[' {
		return nil
	}
	for _, entry := range plugins.children {
		if err := ctx.Err(); err != nil {
			return err
		}
		if entry.kind == '{' {
			entry = entry.keys["package"]
		}
		if entry == nil || entry.kind != '"' || entry.text == reference || !filepath.IsAbs(entry.text) {
			continue
		}
		data, exists, _, err := nativeRead(filepath.Join(entry.text, "package.json"))
		if err != nil || !exists {
			continue
		}
		var manifest struct {
			Name string `json:"name"`
		}
		if json.Unmarshal(data, &manifest) == nil && manifest.Name == "mobterm-jumpto" {
			return diagnosticError("ownership_ambiguous", errors.New("OpenCode already references another Mobterm installation; uninstall it using its owning state directory first"))
		}
	}
	return nil
}
func nativeValidateRecord(s Store, r nativeHookRecord, agent string) error {
	if r.V == 2 {
		g := r.ConfigGuard
		if agent != "opencode" || r.Pending == "" || g == nil || g.Identity == nil || g.Path != r.Path ||
			!bodyHashPattern.MatchString(g.BeforeSHA) || !bodyHashPattern.MatchString(g.AfterSHA) || !g.AfterExists {
			return errors.New("invalid pending user configuration")
		}
	} else if r.V != 1 || r.ConfigGuard != nil {
		return errors.New("unsupported native integration ownership record")
	}
	if r.Agent != agent || r.Store != s.Dir || !filepath.IsAbs(r.Path) || !filepath.IsAbs(r.Executable) || r.Revision < 1 || len(r.Files) == 0 {
		return errors.New("invalid native integration ownership record")
	}
	files, reference, err := r.renderAssets(s, agent, r.Path, r.Executable, r.HostToken)
	if err != nil {
		return err
	}
	if r.Reference != reference || len(files) != len(r.Files) {
		return errors.New("invalid native integration asset paths")
	}
	for path, file := range r.Files {
		if _, ok := files[path]; !ok || len(file.SHA) != 64 {
			return errors.New("invalid native integration asset ownership")
		}
	}
	if r.Pending != "" && r.Pending != "install" && r.Pending != "uninstall" {
		return errors.New("invalid native integration operation")
	}
	return nil
}
func nativeAllowed(data []byte, exists bool, file nativeOwnedFile, pending string) bool {
	if !exists {
		return pending == "uninstall" || pending == "install" && file.PreviousSHA == ""
	}
	digest := nativeDigest(data)
	return digest == file.SHA || (pending != "" && file.PreviousSHA != "" && digest == file.PreviousSHA)
}
func nativeHooksInstalled(s Store, agent string) bool {
	var r nativeHookRecord
	if s.readJSON(nativeRecordName(agent), &r) != nil || nativeValidateRecord(s, r, agent) != nil || r.Pending != "" {
		return false
	}
	path, err := nativeConfigPath(agent)
	if err != nil || !sameAgentConfigPath(agent, path, r.Path) {
		return false
	}
	for path, file := range r.Files {
		if err := nativeMigrationNode(path); err != nil {
			return false
		}
		b, exists, _, err := nativeRead(path)
		if err != nil || !exists || nativeDigest(b) != file.SHA {
			return false
		}
	}
	if agent == "opencode" {
		b, file, err := readHookFile(r.Path)
		if err != nil || !file.BeforeExists {
			return false
		}
		_, err = editNativePlugin(b, r.Reference, "install", true, false)
		if err != nil {
			return false
		}
	}
	return true
}

// Only explicit changes may rebind a completed record after its original
// location disappeared. Asset hashes still have to match at the new location.
func relocateNativeRecord(r *nativeHookRecord, path string) bool {
	if r.Pending != "" || !formerConfigAbsent(r.Agent, r.Path) {
		return false
	}
	if extensionAdapter(r.Agent) {
		asset, err := extensionAssetPath(path)
		if err != nil || len(r.Files) != 1 {
			return false
		}
		for old, file := range r.Files {
			if !formerConfigAbsent(r.Agent, old) {
				return false
			}
			r.Files = map[string]nativeOwnedFile{asset: file}
		}
	}
	if r.ClaudeSkill {
		oldRoot, newRoot := claudeSkillPath(r.Path), claudeSkillPath(path)
		relocated := make(map[string]nativeOwnedFile, len(r.Files))
		for asset, file := range r.Files {
			if strings.HasPrefix(asset, oldRoot+string(filepath.Separator)) {
				if !formerConfigAbsent("claude", asset) {
					return false
				}
				asset = newRoot + strings.TrimPrefix(asset, oldRoot)
			}
			relocated[asset] = file
		}
		r.Files = relocated
		if r.Reference == oldRoot {
			r.Reference = newRoot
		}
	}
	r.Path = path
	return true
}

func changeNativeHooks(ctx context.Context, s Store, agent, action, path, executable string, checkVersion bool) error {
	return changeNativeHooksConfirmed(ctx, s, agent, action, path, executable, checkVersion, nil)
}
func changeNativeHooksConfirmed(ctx context.Context, s Store, agent, action, path, executable string, checkVersion bool, confirmed *uninstallHookInput) error {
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
	if !filepath.IsAbs(s.Dir) {
		return errors.New("Mobterm state directory must be absolute")
	}
	if action == "install" && !filepath.IsAbs(executable) {
		return errors.New("native integration requires an absolute CLI executable")
	}
	if err := nativeRealParents(filepath.Join(s.Dir, "ownership")); err != nil {
		return err
	}
	if !preview {
		unlock, err := s.lockHookChange(ctx, agent, "adapter", finishOnly)
		if err != nil {
			return err
		}
		defer unlock()
	}
	if first {
		if err := checkFirstInstall(s, agent, "adapter"); err != nil {
			return err
		}
	}
	if action == "install" {
		if err := checkUninstallFence(s); err != nil {
			return err
		}
	}
	var r nativeHookRecord
	err := s.readJSON(nativeRecordName(agent), &r)
	owned := err == nil
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if finishOnly && (!owned || r.Pending != "install") {
		return errNoPendingInstall
	}
	if owned {
		if first {
			return diagnosticError("ownership_ambiguous", errors.New("adapter ownership changed during planning"))
		}
		if action == "install" && r.ReconcileVersion != "" && r.ReconcileVersion != version {
			return errors.New("native migration incomplete; retry with the original CLI")
		}
		if err = nativeValidateRecord(s, r, agent); err != nil {
			return err
		}
	}
	if action == "uninstall" && !owned {
		if confirmed != nil {
			return errors.New("confirmed hook ownership record changed")
		}
		return nil
	}
	if path == "" {
		path, err = nativeConfigPath(agent)
	} else {
		path, err = filepath.Abs(path)
	}
	if err != nil {
		return err
	}
	if agent == "claude" && action == "install" && r.Pending == "" {
		// Resolve a linked configuration root before installing credentials.
		// Never traverse a plugin-directory symlink, including on uninstall.
		if err := nativeRealParents(path); err != nil {
			root, e := userConfigTarget(filepath.Dir(path))
			if e != nil {
				return e
			}
			path = filepath.Join(root, filepath.Base(path))
			if owned && !r.ClaudeSkill && sameAgentConfigPath(agent, path, r.Path) {
				r.Path = path
			}
		}
	}
	if first {
		if err := checkNativeSettings(ctx, agent, path); err != nil {
			return err
		}
	}
	originalPath := r.Path
	if owned {
		if !sameAgentConfigPath(agent, path, r.Path) && (confirmed != nil || !relocateNativeRecord(&r, path)) && action == "install" {
			return errors.New("native integration is managed at another configuration root; uninstall the recorded integration first")
		}
		// Keep the recorded spelling for ownership, including on uninstall
		// after the effective root has changed.
		path = r.Path
	}
	var extensionTarget string
	if extensionAdapter(agent) {
		extensionTarget, err = extensionAssetPath(path)
		if err != nil {
			return err
		}
		if err = nativeMigrationNode(extensionTarget); err != nil {
			return err
		}
		// A verified, current extension needs no write in the Agent directory.
		if action == "install" && owned && originalPath == path && r.Executable == executable &&
			r.Pending == "" && r.ReconcileVersion == "" && r.Revision == nativeAdapterRevision && r.HostToken != "" {
			files, _, err := renderNativeAssets(s, agent, path, executable, r.HostToken)
			if err != nil {
				return err
			}
			if expected := files[extensionTarget]; expected != nil && nativeDigest(expected) == r.Files[extensionTarget].SHA {
				current, exists, _, err := nativeRead(extensionTarget)
				if err == nil && exists && bytes.Equal(current, expected) {
					return nil
				}
			}
		}
		if !preview {
			configUnlock, err := lockUserConfig(ctx, extensionTarget)
			if err != nil {
				return err
			}
			defer configUnlock()
		}
	}
	if r.ConfigGuard != nil {
		if _, err := r.ConfigGuard.state(); err != nil {
			return err
		}
	}
	if action == "install" && r.ReconcileVersion != "" {
		// Keep the stricter recorded preconditions on a retry through install.
		// Its usual repair path permits missing references or removed files.
		plan, result := planNativeReconcile(ctx, s, agent, path, executable)
		if result.Status != "available" || !plan.recovering {
			return errors.New("native migration incomplete; review the pending integration")
		}
		return plan.apply(ctx, s)
	}
	var config, result []byte
	var file hookFileChange
	if agent == "opencode" {
		config, file, err = readHookFile(path)
		if err != nil {
			return err
		}
	}
	if confirmed != nil {
		var primary *hookFileChange
		if agent == "opencode" {
			primary = &file
		}
		if err := confirmed.verify(&r, primary, nil); err != nil {
			return err
		}
	}
	hostToken := r.HostToken
	if !preview && action == "install" && hostToken == "" && r.Pending != "install" {
		hostToken = randomID()
	}
	if agent == "claude" && action == "install" && r.Pending == "" && !r.ClaudeSkill {
		// Do not turn an unrelated existing skill or its hooks into a plugin.
		if err := checkNewClaudeSkill(path); err != nil {
			return err
		}
		r.ClaudeSkill = true
	}
	files, reference, err := r.renderAssets(s, agent, path, executable, hostToken)
	if err != nil {
		return err
	}
	if extensionAdapter(agent) {
		if _, ok := files[extensionTarget]; !ok {
			return errors.New("Agent extensions directory changed")
		}
		if _, ok := r.Files[extensionTarget]; owned && !ok {
			return errors.New("Agent extension target changed")
		}
	}
	if owned {
		reference = r.Reference
	}
	if agent == "opencode" {
		if action == "install" {
			if err = nativeOtherOpenCodeInstallation(ctx, config, reference); err != nil {
				return err
			}
		}
		allowMissing := action == "install" || r.Pending != "install" || !r.ReferenceRequired
		result, err = editNativePlugin(config, reference, action, owned, allowMissing)
		if err != nil {
			return err
		}
		if r.Pending != "" && r.ConfigGuard == nil && !bytes.Equal(config, result) {
			if err := legacyConfigRoute(path); err != nil {
				return err
			}
		}
	}
	// Inspect every owned asset before changing any file or reference.
	if owned {
		for asset, file := range r.Files {
			data, exists, _, e := nativeRead(asset)
			if e != nil {
				return e
			}
			if exists {
				if err := nativeMigrationNode(asset); err != nil {
					return err
				}
			}
			if !nativeAllowed(data, exists, file, r.Pending) && (exists || r.Pending != "") {
				return errors.New("managed native asset was edited or removed; integration unchanged")
			}
		}
	} else {
		for asset := range files {
			_, exists, _, e := nativeRead(asset)
			if e != nil {
				return e
			}
			if exists {
				return errors.New("native asset already exists without ownership; integration unchanged")
			}
		}
	}
	if preview {
		return nil
	}
	if action == "install" {
		if r.Pending == "uninstall" {
			return errors.New("native uninstall is incomplete; retry uninstall first")
		}
		next := nativeHookRecord{V: 1, ClaudeSkill: r.ClaudeSkill, HostToken: hostToken, Agent: agent, Path: path, Reference: reference, Executable: executable, Store: s.Dir, Revision: nativeAdapterRevision, Pending: "install", Files: map[string]nativeOwnedFile{}}
		if first {
			next.ReconcileVersion = version
		}
		next.ReferenceRequired = owned && (r.Pending == "" || r.ReferenceRequired)
		for asset, data := range files {
			next.Files[asset] = nativeOwnedFile{SHA: nativeDigest(data)}
			if owned {
				old := r.Files[asset]
				n := next.Files[asset]
				n.PreviousSHA = old.SHA
				if _, exists, _, e := nativeRead(asset); e == nil && !exists {
					n.PreviousSHA = ""
				}
				if r.Pending == "install" {
					if old.SHA != n.SHA || r.Executable != executable {
						return errors.New("native installation incomplete; retry with the original CLI before upgrading")
					}
					n.PreviousSHA = old.PreviousSHA
				}
				next.Files[asset] = n
			}
			if err = nativeRealParents(asset); err != nil {
				return err
			}
			if err = ensureDir(filepath.Dir(asset), false); err != nil {
				return err
			}
		}
		return commitNativeInstall(ctx, s, next, files, config, result, file, false)
	}
	if agent == "opencode" && !bytes.Equal(config, result) {
		current, unlock, err := lockConfigEdit(ctx, file)
		if err != nil {
			return err
		}
		defer unlock()
		file = current
	}
	r.Pending = "uninstall"
	if err := r.bindConfig(file, config, result); err != nil {
		return err
	}
	if err = s.writeJSON(nativeRecordName(agent), r); err != nil {
		return err
	}
	if agent == "opencode" && !bytes.Equal(config, result) {
		if err = finishNativeConfig(file, result); err != nil {
			return nativeIncomplete(err)
		}
	}
	for asset, file := range r.Files {
		current, exists, _, e := nativeRead(asset)
		if e != nil {
			return nativeIncomplete(e)
		}
		if !nativeAllowed(current, exists, file, r.Pending) {
			return nativeIncomplete(errors.New("native asset changed concurrently"))
		}
		if exists {
			if err := nativeMigrationNode(asset); err != nil {
				return nativeIncomplete(err)
			}
			if err = os.Remove(asset); err != nil {
				return nativeIncomplete(diagnosticError("config_write_limited", err))
			}
		}
	}
	if err = os.Remove(filepath.Join(s.Dir, nativeRecordName(agent))); err != nil {
		return nativeIncomplete(err)
	}
	if agent == "opencode" {
		_ = os.Remove(reference)
	} // Empty owned package directory only.
	return nil
}

// Lock only when publishing a user configuration change. An upgrade of private
// adapter bytes needs just a read of the already-correct OpenCode reference.
func lockConfigEdit(ctx context.Context, file hookFileChange) (hookFileChange, func(), error) {
	unlock, err := lockUserConfigTarget(ctx, file.Path, file.Identity.Target)
	if err != nil {
		return file, nil, diagnosticError("config_write_limited", err)
	}
	_, current, err := readHookFile(file.Path)
	if err == nil && current.BeforeExists == file.BeforeExists && current.BeforeSHA == file.BeforeSHA {
		// Initial creation can create the previously missing parent under lock.
		original := *file.Identity
		if !file.BeforeExists && original.Directory == "" {
			original.Directory = current.Identity.Directory
		}
		if original == *current.Identity {
			return current, unlock, nil
		}
	}
	unlock()
	return file, nil, diagnosticError("config_write_limited", errors.New("Agent configuration changed before write"))
}

// Persist only the bounded before/after evidence. Edits are still produced
// from the current JSONC document and preserve all unrelated bytes.
func (r *nativeHookRecord) bindConfig(file hookFileChange, config, result []byte) error {
	r.ConfigGuard = nil
	r.V = 1
	if r.Agent == "opencode" && !bytes.Equal(config, result) {
		file.After, file.AfterExists, file.AfterSHA = nil, true, nativeDigest(result)
		if err := publishUserConfig(file, true); err != nil {
			return diagnosticError("config_write_limited", err)
		}
		r.V, r.ConfigGuard = 2, &file
	}
	return nil
}

func finishNativeConfig(file hookFileChange, result []byte) error {
	file.After, file.AfterSHA, file.AfterExists = result, nativeDigest(result), true
	if err := file.finish(); err != nil {
		return diagnosticError("config_write_limited", err)
	}
	return nil
}

// The pending record is durable before the first asset change. A migration
// resumes the exact recorded transition and never treats a new deletion as an
// interrupted write. The reference is checked again before finalizing ownership.
func commitNativeInstall(ctx context.Context, s Store, r nativeHookRecord, files map[string][]byte, config, result []byte, file hookFileChange, recovering bool) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if extensionAdapter(r.Agent) {
		asset, err := extensionAssetPath(r.Path)
		if err != nil || len(r.Files) != 1 || len(files) != 1 || files[asset] == nil || r.Files[asset].SHA != nativeDigest(files[asset]) {
			return errors.New("Agent extension target changed before publication")
		}
	}
	if r.Agent == "opencode" && !bytes.Equal(config, result) {
		current, unlock, err := lockConfigEdit(ctx, file)
		if err != nil {
			return err
		}
		defer unlock()
		file = current
	}
	reconciling := r.ReconcileVersion != "" || recovering
	if reconciling {
		if _, err := nativeUpdateSettings(ctx, r.Agent, r.Path); err != nil {
			return err
		}
	}
	if !recovering {
		if err := r.bindConfig(file, config, result); err != nil {
			return err
		}
		if err := s.writeJSON(nativeRecordName(r.Agent), r); err != nil {
			return err
		}
	}
	for asset, data := range files {
		if err := ctx.Err(); err != nil {
			return nativeIncomplete(err)
		}
		if err := nativeMigrationNode(asset); err != nil {
			return nativeIncomplete(err)
		}
		current, exists, currentMode, err := nativeRead(asset)
		if err != nil {
			return nativeIncomplete(err)
		}
		if !nativeAllowed(current, exists, r.Files[asset], "install") {
			return nativeIncomplete(errors.New("native asset changed concurrently"))
		}
		if !exists || !bytes.Equal(current, data) {
			if reconciling {
				if _, err := nativeUpdateSettings(ctx, r.Agent, r.Path); err != nil {
					return nativeIncomplete(err)
				}
			}
			if err = atomicWrite(asset, data, currentMode&0600); err != nil {
				return nativeIncomplete(diagnosticError("config_write_limited", err))
			}
		}
	}
	if err := ctx.Err(); err != nil {
		return nativeIncomplete(err)
	}
	if r.Agent == "opencode" {
		if !bytes.Equal(config, result) {
			if err := finishNativeConfig(file, result); err != nil {
				return nativeIncomplete(err)
			}
		} else if _, err := file.state(); err != nil {
			return nativeIncomplete(err)
		}
	}

	if reconciling {
		if _, err := nativeUpdateSettings(ctx, r.Agent, r.Path); err != nil {
			return nativeIncomplete(err)
		}
	}
	r.Pending, r.ConfigGuard, r.V = "", nil, 1
	r.ReconcileVersion = ""
	for asset, file := range r.Files {
		file.PreviousSHA = ""
		r.Files[asset] = file
	}
	if err := s.writeJSON(nativeRecordName(r.Agent), r); err != nil {
		return nativeIncomplete(err)
	}
	return nil
}
func nativeIncomplete(err error) error {
	return fmt.Errorf("native integration partially updated; ownership retained, retry the same operation: %w", err)
}
