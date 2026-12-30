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

// Both forms retain the original single-backend identity for each watch.
type runtimeWorkspaceRead struct {
	runtimeWorkspaceFrame
	watchDigest string
}

func validWorkspaceTool(tool string) bool {
	return tool != "" && len(tool) <= 4096 && utf8.ValidString(tool) && strings.IndexFunc(tool, unicode.IsControl) < 0
}

func parseWorkspaceFrame(raw []byte) ([]runtimeWorkspaceRead, error) {
	invalid := errors.New("runtime_workspace_invalid")
	var header struct{ Operation string }
	if len(raw) > maxFrame || json.Unmarshal(raw, &header) != nil {
		return nil, invalid
	}
	if header.Operation == "workspace.list" {
		var f struct {
			V         int    `json:"v"`
			Operation string `json:"operation"`
			Offset    *int   `json:"offset"`
			workspaceListSelectors
		}
		if decodeQuickResultObject(raw, &f) != nil || f.V != 1 || f.Offset == nil || *f.Offset != 0 ||
			!f.valid("tool") || !validWorkspaceTool(f.Tmux["tool"]) || !validWorkspaceTool(f.Herdr["tool"]) {
			return nil, invalid
		}
		return []runtimeWorkspaceRead{
			{runtimeWorkspaceFrame: runtimeWorkspaceFrame{V: 1, Operation: "tmux.discovery", Tool: f.Tmux["tool"], Socket: f.Tmux["socket"]}},
			{runtimeWorkspaceFrame: runtimeWorkspaceFrame{V: 1, Operation: "herdr.list", Tool: f.Herdr["tool"], Namespace: f.Herdr["namespace"]}},
		}, nil
	}
	var f runtimeWorkspaceFrame
	if len(raw) > 12<<10 || decodeQuickResultObject(raw, &f) != nil || f.V != 1 ||
		!slices.Contains(workspaceOperations, f.Operation) || !validWorkspaceTool(f.Tool) ||
		f.Offset < 0 || f.Offset >= maxDiscoveryOutput || f.Offset%workspacePageBytes != 0 ||
		(f.Offset == 0 && f.Digest != "") || (f.Offset > 0 && !bodyHashPattern.MatchString(f.Digest)) {
		return nil, invalid
	}
	return []runtimeWorkspaceRead{{runtimeWorkspaceFrame: f}}, nil
}

type workspaceTools struct {
	Tmux        string   `json:"tmux"`
	Herdr       string   `json:"herdr"`
	TmuxSockets []string `json:"tmux_sockets"`
}

func readWorkspaceTools(s Store) (workspaceTools, error) {
	var tools workspaceTools
	if err := doctorReadJSON(filepath.Join(s.Dir, "workspace-tools.json"), 16<<10, &tools); err != nil && !errors.Is(err, os.ErrNotExist) {
		return workspaceTools{}, errors.New("workspace_binding_invalid")
	}
	return tools, nil
}

// Resolve the local binding once for the scan and both identity checks. A
// remote locator may name a socket or pane, never the binary to execute.
func workspaceTmux(s Store) (string, []string, error) {
	tools, err := readWorkspaceTools(s)
	if err != nil {
		return "", nil, err
	}
	frame := runtimeWorkspaceFrame{Operation: "tmux.discovery", Tool: "tmux"}
	query, err := frame.query(tools)
	if err != nil {
		return "", nil, err
	}
	if !query.valid(frame.Operation) {
		return "", nil, errors.New("workspace_binding_invalid")
	}
	return query.Executable, tools.TmuxSockets, nil
}

func (f runtimeWorkspaceFrame) query(tools workspaceTools) (workspaceQuery, error) {
	name, bound := "herdr", tools.Herdr
	if f.Operation == "tmux.discovery" {
		name, bound = "tmux", tools.Tmux
	}
	if f.Socket != "" && (name != "tmux" || !slices.Contains(tools.TmuxSockets, f.Socket)) {
		return workspaceQuery{}, errors.New("workspace_binding_invalid")
	}
	if bound == "" {
		path, _, err := workspaceExecutable(name, f.Tool == name)
		if err != nil {
			switch {
			case f.Tool != name || errors.Is(err, exec.ErrDot):
				return workspaceQuery{}, errors.New("workspace_binding_invalid")
			case errors.Is(err, exec.ErrNotFound):
				return workspaceQuery{}, errors.New("not_installed")
			default:
				return workspaceQuery{}, errors.New("permission_denied")
			}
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

func readWorkspacePage(ctx context.Context, s Store, reads []runtimeWorkspaceRead) (any, error) {
	tools, err := readWorkspaceTools(s)
	if err != nil {
		return map[string]any{"v": 1, "error": err.Error()}, nil
	}
	var targets [2]workspaceQuery
	var bindingErr [2]error
	for i, read := range reads {
		targets[i], bindingErr[i] = read.query(tools)
	}
	if err = checkFreshRuntimeBusinessGrant(ctx, s); err != nil {
		return nil, err
	}
	f := reads[0].runtimeWorkspaceFrame
	cache, scope := directoryCacheFor(ctx, f, targets[0])
	if f.Offset > 0 && bindingErr[0] == nil {
		if data := cache.get(scope); data != nil && f.Offset < len(data) {
			if err = runtimeBusinessLocalCheck(ctx, s); err != nil {
				return nil, err
			}
			return workspacePage(f.Offset, f.Digest, data), nil
		}
	}
	read := func(ctx context.Context, i int) (map[string]any, error) {
		if bindingErr[i] != nil {
			return nil, bindingErr[i]
		}
		return targets[i].discover(ctx, reads[i].Operation)
	}
	var result map[string]any
	if len(reads) == 2 {
		result, err = discoverWorkspaceList(ctx, workspacePageBytes, read)
	} else {
		result, err = read(ctx, 0)
	}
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
	if f.Offset == 0 && ctx.Value(runtimeWatchContextKey{}) != nil {
		for i := range reads {
			side := result
			if len(reads) == 2 {
				side = result[workspaceListBackends[i].key].(map[string]any)
			}
			if side["error"] == nil {
				reads[i].watchDigest = runtimeDirectoryDigest(side)
			}
		}
	}
	if len(reads) == 1 {
		scope.digest = hash
		cache.put(scope, data)
	}
	return workspacePage(f.Offset, hash, data), nil
}

func workspacePage(offset int, hash string, data []byte) map[string]any {
	return map[string]any{"v": 1, "offset": offset, "size": len(data), "digest": hash,
		"data": data[offset:min(offset+workspacePageBytes, len(data))]}
}
