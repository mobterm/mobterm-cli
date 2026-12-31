package cli

import (
	"context"
	"encoding/json"
	"os/exec"
	"slices"
	"strings"
	"time"
)

// ACP publishes options only after attaching to a session. The model picker
// must not create or resume one. Run each agent's listing command outside the
// project, with the same account paths as its managed worker.
func workspaceACPCatalog(ctx context.Context, s Store, agent string) ([]workspaceModelChoice, error) {
	args := []string{"models"}
	switch agent {
	case "omp":
		if _, err := ompAgentDirectory(); err != nil {
			return nil, errProviderUnavailable
		}
		args = append(args, "--json", "--no-extensions")
	case "opencode":
		args = append(args, "--standalone")
	case "antigravity":
	default:
		return nil, errProviderAction
	}
	if err := workspaceBeforeCatalog(ctx); err != nil {
		return nil, err
	}
	launcher, ok := conversationLauncher(ctx, agent)
	if !ok {
		return nil, errProviderUnavailable
	}
	cmd := exec.CommandContext(ctx, launcher.executable, append(launcher.args, args...)...)
	cmd.Dir = "/"
	cmd.Env = workspaceCLIEnvironment(s, workspaceSession{Agent: agent, Directory: cmd.Dir}, launcher)
	if agent == "opencode" {
		cmd.Env = append(cmd.Env, "OPENCODE_DISABLE_AUTOUPDATE=1", "OPENCODE_DB=:memory:")
	}
	cmd.WaitDelay = time.Second
	out := &limitBuffer{limit: 4 << 20}
	cmd.Stdout = out
	if err := workspaceBeforeCatalog(ctx); err != nil {
		return nil, err
	}
	if cmd.Run() != nil || out.exceeded {
		return nil, errProviderUnavailable
	}
	if agent == "omp" {
		var data struct {
			Models []struct {
				Provider, ID, Selector string
				Thinking               []string
			}
		}
		if json.Unmarshal(out.Bytes(), &data) != nil || data.Models == nil {
			return nil, errProviderUnavailable
		}
		var choices []workspaceModelChoice
		for _, row := range data.Models {
			id := row.Selector
			if id == "" && row.Provider != "" && row.ID != "" {
				id = row.Provider + "/" + row.ID
			}
			if validACPProviderModel(id) {
				choices = append(choices, workspaceModelChoice{ID: id, Efforts: row.Thinking})
			}
		}
		return choices, nil
	}
	var choices []workspaceModelChoice
	byID := make(map[string]int)
	for line := range strings.Lines(out.String()) {
		id := strings.TrimSpace(line)
		var effort string
		if agent == "antigravity" {
			// agy models prints a slug and, on some versions, a display
			// name. ACP lists the family and a separate thought_level.
			id, _, _ = strings.Cut(id, " ")
			id, _, _ = strings.Cut(id, "\t")
			if !workspaceModelName.MatchString(id) || !strings.Contains(id, "-") || strings.Contains(id, ":") {
				continue
			}
			if i := strings.LastIndexByte(id, '-'); i > 0 {
				switch id[i+1:] {
				case "none", "low", "medium", "high", "xhigh", "max":
					id, effort = id[:i], id[i+1:]
				}
			}
		} else if !validACPProviderModel(id) {
			continue
		}
		pos, ok := byID[id]
		if !ok {
			pos = len(choices)
			byID[id] = pos
			choices = append(choices, workspaceModelChoice{ID: id})
		}
		if effort != "" && !slices.Contains(choices[pos].Efforts, effort) {
			choices[pos].Efforts = append(choices[pos].Efforts, effort)
		}
	}
	return choices, nil
}

func validACPProviderModel(id string) bool {
	provider, model, ok := strings.Cut(id, "/")
	return ok && provider != "" && model != "" && !strings.Contains(provider, ":") && workspaceModelName.MatchString(id)
}
