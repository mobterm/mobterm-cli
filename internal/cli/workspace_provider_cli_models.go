package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
)

const claudeModelRequest = `{"type":"control_request","request_id":"catalog","request":{"subtype":"initialize"}}` + "\n"
const piModelRequest = `{"id":"catalog","type":"get_available_models"}` + "\n" +
	`{"id":"selection","type":"get_state"}` + "\n"

// Pi runs startup migrations even offline. Never initialize a new profile,
// migrate stored logins, or move/edit legacy files for a catalog read.
func workspacePiCatalogRoot() string {
	root := workspaceProviderRoot("pi")
	if root == "" {
		return ""
	}
	dir, err := os.Open(root)
	if err != nil {
		return ""
	}
	defer dir.Close()
	names, err := dir.Readdirnames(1025)
	if err != nil || len(names) > 1024 {
		return ""
	}
	for _, name := range names {
		if strings.HasSuffix(name, ".jsonl") || name == "commands" || name == "tools" || name == "keybindings.json" {
			return ""
		}
	}
	if fi, err := os.Lstat(filepath.Join(root, "auth.json")); err != nil || !fi.Mode().IsRegular() {
		return ""
	}
	return root
}

func workspaceCLICatalog(ctx context.Context, s Store, agent string) ([]workspaceModelChoice, error) {
	if agent != "pi" && agent != "claude" {
		return nil, errProviderAction
	}
	if err := workspaceBeforeCatalog(ctx); err != nil {
		return nil, err
	}
	l, ok := conversationLauncher(ctx, agent)
	if !ok {
		return nil, errProviderUnavailable
	}
	dir, err := os.MkdirTemp("", "mobterm-models-")
	if err != nil {
		return nil, errProviderUnavailable
	}
	defer os.RemoveAll(dir)
	env := []string{"HOME=" + dir, "PWD=" + dir, "TMPDIR=" + dir, "PATH=" + l.path, "NO_COLOR=1",
		"XDG_CONFIG_HOME=" + filepath.Join(dir, "config"), "XDG_CACHE_HOME=" + filepath.Join(dir, "cache")}
	// Even SDK initialization alone may write Claude preferences. Ask the
	// installed binary for its standard aliases in a disposable profile and
	// verify selected controls in the actual session before writing the prompt.
	args := []string{"--print", "--bare", "--no-session-persistence", "--strict-mcp-config", "--tools", "",
		"--disable-slash-commands", "--input-format", "stream-json", "--output-format", "stream-json", "--verbose"}
	input := claudeModelRequest
	if agent == "pi" {
		root := workspacePiCatalogRoot()
		if root == "" {
			return nil, errProviderUnavailable
		}
		env = append(env, "PI_CODING_AGENT_DIR="+root, "PI_OFFLINE=1", "PI_SKIP_VERSION_CHECK=1")
		if pkg := os.Getenv("PI_PACKAGE_DIR"); pkg != "" {
			path, err := absolutePiPackageDir(pkg)
			if err != nil {
				return nil, errProviderUnavailable
			}
			env = append(env, "PI_PACKAGE_DIR="+path)
		}
		args = []string{"--mode", "rpc", "--no-session", "--offline", "--no-extensions", "--no-approve", "--no-mcp",
			"--no-context-files", "--no-skills", "--no-tools", "--no-prompt-templates", "--no-themes"}
		input = piModelRequest
	} else {
		env = append(env, "CLAUDE_CONFIG_DIR="+filepath.Join(dir, "claude"), "DISABLE_AUTOUPDATER=1",
			"CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC=1")
	}
	cmd := exec.CommandContext(ctx, l.executable, append(l.args, args...)...)
	cmd.Dir, cmd.Env, cmd.Stdin = dir, env, strings.NewReader(input)
	if err := workspaceBeforeCatalog(ctx); err != nil {
		return nil, err
	}
	budget := 8 << 20
	raw, err := probeCommand(cmd, &budget)
	if err != nil {
		return nil, errProviderUnavailable
	}
	if agent == "pi" {
		return workspacePiChoices(raw)
	}
	for line := range bytes.Lines(raw) {
		if status, ok := workspaceClaudeInit(line); ok {
			return status.choices(), nil
		}
	}
	return nil, errProviderUnavailable
}

type workspaceClaudeStatus struct {
	Models []struct {
		Value, DisplayName    string
		SupportsFastMode      bool
		SupportedEffortLevels []string
	}
	Fast     string `json:"fast_mode_state"`
	Disabled string `json:"fast_mode_disabled_reason"`
	Mode     string `json:"current_permission_mode"`
}

func workspaceClaudeInit(raw []byte) (workspaceClaudeStatus, bool) {
	var r struct {
		Type     string
		Response struct {
			Subtype  string
			ID       string `json:"request_id"`
			Response workspaceClaudeStatus
		}
	}
	if json.Unmarshal(raw, &r) != nil || r.Type != "control_response" ||
		r.Response.Subtype != "success" || r.Response.ID != "catalog" || r.Response.Response.Models == nil {
		return workspaceClaudeStatus{}, false
	}
	return r.Response.Response, true
}

func (s workspaceClaudeStatus) choices() []workspaceModelChoice {
	var choices []workspaceModelChoice
	for _, v := range s.Models {
		if v.Value == "default" {
			continue // isolated profile default is not the host's selected model
		}
		m := workspaceModelChoice{ID: v.Value, Label: v.DisplayName, Efforts: v.SupportedEffortLevels, Plan: true}
		if v.SupportsFastMode && (s.Disabled == "" || s.Disabled == "sdk_opt_in_required") {
			m.Speeds = []workspaceSpeed{{ID: "fast", Label: "Fast"}}
		}
		choices = append(choices, m)
	}
	return choices
}

func (s workspaceClaudeStatus) accepts(q workspaceRequestFrame) bool {
	o := q.Options
	if o == nil || o.Mode != "" && s.Mode != o.Mode || o.Speed == "fast" && s.Fast != "on" || o.Speed == "default" && s.Fast != "off" {
		return false
	}
	for _, m := range s.choices() {
		if m.ID == q.Model {
			return (o.Effort == "" || slices.Contains(m.Efforts, o.Effort)) && (o.Speed != "fast" || len(m.Speeds) > 0)
		}
	}
	return false
}

var workspacePiThinkingLevels = []string{"off", "minimal", "low", "medium", "high", "xhigh", "max"}

type workspacePiModel struct {
	ID, Provider, Name string
	Reasoning          bool
	ThinkingLevelMap   map[string]json.RawMessage
}

// Follow Pi's getSupportedThinkingLevels. A null mapping suppresses a
// level, while the extended levels require an explicit mapping.
func (m workspacePiModel) efforts() []string {
	var result []string
	if m.Reasoning {
		for _, name := range workspacePiThinkingLevels {
			v := m.ThinkingLevelMap[name]
			if bytes.Equal(v, []byte("null")) || v == nil && (name == "xhigh" || name == "max") {
				continue
			}
			result = append(result, name)
		}
	}
	return result
}

func workspacePiChoices(raw []byte) ([]workspaceModelChoice, error) {
	var models []workspacePiModel
	var selected, thinking string
	for line := range bytes.Lines(raw) {
		var r struct {
			ID, Type, Command string
			Success           bool
			Data              struct {
				Models        []workspacePiModel
				Model         workspacePiModel
				ThinkingLevel string
			}
		}
		if json.Unmarshal(line, &r) != nil || r.Type != "response" || !r.Success {
			continue
		}
		switch {
		case r.ID == "catalog" && r.Command == "get_available_models":
			models = r.Data.Models
		case r.ID == "selection" && r.Command == "get_state":
			selected, thinking = r.Data.Model.Provider+"/"+r.Data.Model.ID, r.Data.ThinkingLevel
		}
	}
	if models == nil {
		return nil, errProviderUnavailable
	}
	choices := make([]workspaceModelChoice, 0, len(models))
	for _, v := range models {
		if v.ID == "" || v.Provider == "" {
			continue
		}
		m := workspaceModelChoice{ID: v.Provider + "/" + v.ID, Label: v.Name, Efforts: v.efforts()}
		if m.ID == selected {
			m.Default, m.DefaultEffort = true, thinking
		}
		choices = append(choices, m)
	}
	return choices, nil
}

func workspaceCLIModelArgs(agent string, q workspaceRequestFrame) ([]string, error) {
	o := q.Options
	if o == nil {
		return nil, nil
	}
	if !workspaceModelName.MatchString(q.Model) {
		return nil, errProviderInvalid
	}
	var args []string
	switch agent {
	case "claude":
		if o.Effort != "" {
			if !workspaceOptionID.MatchString(o.Effort) {
				return nil, errProviderInvalid
			}
			args = append(args, "--effort", o.Effort)
		}
		if o.Mode != "" {
			if o.Mode != "plan" && o.Mode != "default" {
				return nil, errProviderInvalid
			}
			args = append(args, "--permission-mode", o.Mode)
		}
		switch o.Speed {
		case "fast":
			args = append(args, "--settings", `{"fastMode":true}`)
		case "default":
			args = append(args, "--settings", `{"fastMode":false}`)
		case "":
		default:
			return nil, errProviderInvalid
		}
	case "pi":
		if o.Mode != "" || o.Speed != "" || !slices.Contains(workspacePiThinkingLevels, o.Effort) {
			return nil, errProviderInvalid
		}
		args = append(args, "--thinking", o.Effort)
	default:
		// A legacy OpenCode CLI fallback cannot honor ACP-only settings.
		return nil, errProviderAction
	}
	return args, nil
}
