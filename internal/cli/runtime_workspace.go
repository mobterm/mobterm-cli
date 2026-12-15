package cli

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"
)

const workspacePageBytes = 48 << 10

type runtimeWorkspaceFrame struct {
	V         int    `json:"v"`
	Operation string `json:"operation"`
	Tool      string `json:"tool"` // Selection assertion. Never used as the executable.
	Socket    string `json:"socket,omitempty"`
	Namespace string `json:"namespace,omitempty"`
	Offset    int    `json:"offset"`
	Digest    string `json:"digest,omitempty"`
}

func parseWorkspaceFrame(raw []byte) (*runtimeWorkspaceFrame, error) {
	var f runtimeWorkspaceFrame
	if len(raw) > 12<<10 || decodeQuickResultObject(raw, &f) != nil || f.V != 1 ||
		!slices.Contains(workspaceOperations, f.Operation) || f.Tool == "" || len(f.Tool) > 4096 || !utf8.ValidString(f.Tool) || strings.IndexFunc(f.Tool, unicode.IsControl) >= 0 ||
		f.Offset < 0 || f.Offset >= maxDiscoveryOutput || f.Offset%workspacePageBytes != 0 ||
		(f.Offset == 0 && f.Digest != "") || (f.Offset > 0 && !bodyHashPattern.MatchString(f.Digest)) {
		return nil, errors.New("runtime_workspace_invalid")
	}
	return &f, nil
}

type workspaceTools struct {
	Tmux        string   `json:"tmux"`
	Herdr       string   `json:"herdr"`
	TmuxSockets []string `json:"tmux_sockets"`
}

func (f runtimeWorkspaceFrame) query(s Store) (workspaceQuery, error) {
	var tools workspaceTools
	if err := doctorReadJSON(filepath.Join(s.Dir, "workspace-tools.json"), 16<<10, &tools); err != nil && !errors.Is(err, os.ErrNotExist) {
		return workspaceQuery{}, errors.New("workspace_binding_invalid")
	}
	name, bound := "herdr", tools.Herdr
	if f.Operation == "tmux.discovery" {
		name, bound = "tmux", tools.Tmux
	}
	if f.Socket != "" && (name != "tmux" || !slices.Contains(tools.TmuxSockets, f.Socket)) {
		return workspaceQuery{}, errors.New("workspace_binding_invalid")
	}
	if bound == "" {
		path, err := exec.LookPath(name)
		if err != nil {
			return workspaceQuery{}, errors.New("not_installed")
		}
		bound = path
	}
	if !filepath.IsAbs(bound) || f.Tool != name && f.Tool != bound {
		return workspaceQuery{}, errors.New("workspace_binding_invalid")
	}
	return workspaceQuery{V: 1, Executable: bound, Socket: f.Socket, Namespace: f.Namespace}, nil
}

// Only directory fields may cross the relay. New Herdr fields stay on the host
// until clients and hosts explicitly add them to the directory contract.
func directorySnapshot(raw json.RawMessage) (map[string]any, error) {
	var snapshot map[string]json.RawMessage
	if json.Unmarshal(raw, &snapshot) != nil {
		return nil, errors.New("invalid_response")
	}
	var version string
	var protocol *uint64
	if json.Unmarshal(snapshot["version"], &version) != nil || !doctorSafeDetail(version) || json.Unmarshal(snapshot["protocol"], &protocol) != nil || protocol == nil {
		return nil, errors.New("invalid_response")
	}
	out := map[string]any{"version": version, "protocol": *protocol}
	for group, names := range map[string]string{
		"workspaces": "workspace_id label number", "tabs": "tab_id workspace_id label number",
		"panes":  "pane_id terminal_id workspace_id tab_id label title agent agent_status revision",
		"agents": "terminal_id pane_id workspace_id tab_id name agent agent_status revision",
	} {
		var rows []map[string]json.RawMessage
		if json.Unmarshal(snapshot[group], &rows) != nil || rows == nil {
			return nil, errors.New("invalid_response")
		}
		allowed := strings.Fields(names)
		for _, row := range rows {
			for field := range row {
				if !slices.Contains(allowed, field) {
					delete(row, field)
				} else if value := row[field]; len(value) == 0 || value[0] == '{' || value[0] == '[' {
					return nil, errors.New("invalid_response")
				}
			}
		}
		out[group] = rows
	}
	return out, nil
}

func readWorkspacePage(ctx context.Context, s Store, f runtimeWorkspaceFrame) (any, error) {
	q, err := f.query(s)
	if err != nil {
		return map[string]any{"v": 1, "error": err.Error()}, nil
	}
	if err = checkFreshRuntimeBusinessGrant(ctx, s); err != nil {
		return nil, err
	}
	result, err := q.discover(ctx, f.Operation)
	if err != nil {
		return map[string]any{"v": 1, "error": safeCode(err.Error())}, nil
	}
	if raw, ok := result["snapshot"].(json.RawMessage); ok {
		result["snapshot"], err = directorySnapshot(raw)
		if err != nil {
			return nil, err
		}
	}
	data, err := json.Marshal(result)
	if err != nil || len(data) > maxDiscoveryOutput {
		return nil, errors.New("output_limit")
	}
	hash := digest(string(data))
	if (f.Offset != 0 && f.Digest != hash) || f.Offset >= len(data) {
		return nil, errors.New("server_changed")
	}
	if err = runtimeBusinessLocalCheck(ctx, s); err != nil {
		return nil, err
	}
	if g, ok := ctx.Value(runtimeBusinessContextKey{}).(*runtimeBusinessGate); ok && f.Offset == 0 && ctx.Value(runtimeWatchContextKey{}) != nil {
		g.watchDigest = runtimeDirectoryDigest(result)
	}
	return map[string]any{"v": 1, "offset": f.Offset, "size": len(data), "digest": hash,
		"data": data[f.Offset:min(f.Offset+workspacePageBytes, len(data))]}, nil
}
