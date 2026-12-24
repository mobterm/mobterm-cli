package cli

import (
	"bufio"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"slices"
	"strconv"
	"strings"

	"golang.org/x/term"
)

// Only the user-facing upgrade option accepts all/none. The App and the
// verified replacement always receive an exact list of reviewed identifiers.
func parseIntegrationAgents(raw string) ([]string, error) {
	names := strings.Split(raw, ",")
	selected := make([]string, 0, len(agentAdapters))
	for _, spec := range agentAdapters {
		if slices.Contains(names, spec.name) {
			selected = append(selected, spec.name)
		}
	}
	if len(selected) != len(names) {
		return nil, errors.New("expected distinct Agent names")
	}
	return selected, nil
}

func validAgentSelection(agents []string) bool {
	if len(agents) == 0 {
		return false
	}
	i := 0
	for _, spec := range agentAdapters {
		if agents[i] == spec.name {
			i++
			if i == len(agents) {
				return true
			}
		}
	}
	return false
}

func integrationListFlag(selected *[]string) func(string) error {
	return func(raw string) error {
		if *selected != nil {
			return errors.New("duplicate --agents")
		}
		var err error
		*selected, err = parseIntegrationAgents(raw)
		return err
	}
}

func allIntegrationAgents() []string {
	names := make([]string, len(agentAdapters))
	for i, spec := range agentAdapters {
		names[i] = spec.name
	}
	return names
}

type upgradeRequest struct {
	version string
	agents  []string // nil prompts on an interactive terminal, empty explicitly skips
}

func parseUpgrade(args []string) (upgradeRequest, error) {
	var req upgradeRequest
	f, err := flags("upgrade", args, func(f *flag.FlagSet) {
		f.Func("version", "", func(tag string) error {
			if tag == "" {
				return errors.New("empty release tag")
			}
			req.version = tag
			return nil
		})
		f.Func("agents", "", func(raw string) error {
			if req.agents != nil {
				return errors.New("duplicate --agents")
			}
			switch raw {
			case "none":
				req.agents = []string{}
			case "all":
				req.agents = allIntegrationAgents()
			default:
				return integrationListFlag(&req.agents)(raw)
			}
			return nil
		})
		f.Bool("json", false, "")
	})
	if err != nil || f.NArg() != 0 {
		return upgradeRequest{}, errors.New("invalid upgrade arguments")
	}
	return req, nil
}

var integrationChoices = map[string]helpRow{
	"codex":       {"Codex", "Hooks + notifier for alerts, approvals and follow-ups"},
	"claude":      {"Claude Code", "Hooks + Mod for alerts, approvals, forms and replies"},
	"opencode":    {"OpenCode", "TUI plugin for alerts, permissions, forms and replies"},
	"pi":          {"Pi", "Extension for alerts and replies. Tool gate is opt-in."},
	"antigravity": {"Antigravity CLI", "Stop hook for completion alerts"},
	"omp":         {"Oh My Pi", "Extension for completion alerts"},
}

const skippedIntegrationHint = "Agent settings unchanged. Run mobterm-cli hooks choose later."

func requestIntegrations(in io.Reader, h humanResult) []string {
	file, ok := in.(*os.File)
	if !ok || file == nil || !term.IsTerminal(int(file.Fd())) || os.Getenv("CI") != "" {
		return nil
	}
	return chooseIntegrations(in, h)
}

// Keep the terminal in line mode for SSH, screen readers and narrow consoles.
// A partial line (EOF or read failure) never confirms the highlighted default.
func chooseIntegrations(in io.Reader, h humanResult) []string {
	layout := helpLayout{h.out, h.caps}
	layout.heading("Optional Agent integrations")
	layout.line(0, "", "MobTerm can add or update files in selected Agent settings. Missing Agents are skipped. Existing files stay in place if you skip.")
	layout.line(0, "", "These features require integration in manually started terminals. Basic alerts may still arrive for Codex, Claude Code and OpenCode. SSH and App-created chats work either way.")
	rows := make([]helpRow, len(agentAdapters))
	for i, spec := range agentAdapters {
		item := integrationChoices[spec.name]
		rows[i] = helpRow{fmt.Sprintf("[x] %d  %s", i+1, item.label), item.description}
	}
	layout.rows("All selected", rows)
	fmt.Fprintln(h.out)
	layout.line(0, "", "To remove one later, run mobterm-cli hooks uninstall --agent codex")
	layout.line(0, "hint", "Enter to install   |   1,3 to choose a subset   |   a for all   |   0 to skip")
	reader := bufio.NewReaderSize(in, 256)
	selected := allIntegrationAgents()
	for {
		fmt.Fprint(h.out, h.caps.style("title", "Selection > "))
		line, err := reader.ReadSlice('\n')
		if err != nil {
			fmt.Fprintln(h.out)
			return nil
		}
		reply := strings.TrimSuffix(strings.TrimSuffix(string(line), "\n"), "\r")
		switch strings.ToLower(reply) {
		case "":
			if len(selected) == 0 {
				h.line("warning", "No valid selection. Choose numbers, a for all or 0 to skip.")
				continue
			}
			return selected
		case "0", "none", "s", "skip", "q":
			return nil
		case "a", "all":
			selected = allIntegrationAgents()
		default:
			names := strings.Split(reply, ",")
			for i, value := range names {
				n, err := strconv.Atoi(strings.TrimSpace(value))
				if err != nil || n < 1 || n > len(agentAdapters) {
					names[i] = ""
				} else {
					names[i] = agentAdapters[n-1].name
				}
			}
			next, err := parseIntegrationAgents(strings.Join(names, ","))
			if err != nil {
				selected = nil
				h.line("warning", "Selection cleared. Choose distinct numbers separated by commas, a for all or 0 to skip.")
				continue
			}
			selected = next
		}
		labels := make([]string, len(selected))
		for i, name := range selected {
			labels[i] = integrationChoices[name].label
		}
		h.line("success", "Selected: "+strings.Join(labels, ", "))
		h.line("hint", "Enter to install, new numbers to change, or 0 to skip.")
	}
}
