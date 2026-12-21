package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"
)

// Each invocation owns exactly one turn. The provider, not MobTerm, persists
// the native transcript. No "latest" selector or client-supplied native ID.
var openCodeConversationID = regexp.MustCompile(`^ses_[a-zA-Z0-9_-]{6,128}$`)

func validConversationID(agent, id string) bool {
	if agent == "opencode" {
		return openCodeConversationID.MatchString(id)
	}
	return runtimeBusinessUUID(id)
}

func conversationArgs(agent, resume string) []string {
	switch agent {
	case "codex":
		args := []string{"exec", "--json"}
		if resume != "" {
			args = append(args, "resume", resume)
		}
		return append(args, "-")
	case "claude":
		args := []string{"--print", "--output-format", "json"}
		if resume != "" {
			args = append(args, "--resume", resume)
		}
		return args
	case "opencode":
		args := []string{"run", "--standalone", "--format", "json"}
		if resume != "" {
			args = append(args, "--session", resume)
		}
		return args
	case "pi":
		// The interactive extension's execution gate does not authorize
		// unattended tool execution. Never silently enable it in print mode.
		args := []string{"--print", "--mode", "json", "--no-tools"}
		if resume != "" {
			args = append(args, "--session", resume)
		}
		return args
	}
	return nil
}

func conversationLauncher(ctx context.Context, agent string) (agentLaunch, bool) {
	budget := 2 << 20
	l, err := resolveAgentLaunch(ctx, agent, &budget)
	if err != nil {
		return l, false
	}
	pi := os.Getenv("PI_PACKAGE_DIR")
	if agent == "pi" && pi != "" {
		if pi, err = absolutePiPackageDir(pi); err != nil {
			return l, false
		}
	}
	version, err := probeSelectedAgent(ctx, agent, pi, l, budget)
	return l, err == nil && agentCompatibilities[agent].evaluate(string(version)) == ""
}

func (l agentLaunch) conversationCommand(ctx context.Context, s Store, r conversationTurn) *exec.Cmd {
	args := append(l.args, conversationArgs(r.Agent, r.Native)...)
	cmd := exec.CommandContext(ctx, l.executable, args...)
	cmd.Dir = r.Directory
	cmd.Env = append(runtimeEnvironment(s), "PATH="+l.path, "PWD="+r.Directory, "NO_COLOR=1")
	cmd.WaitDelay = time.Second
	return cmd
}

type conversationOutput struct {
	id, text  string
	truncated bool
}

// Interpret only documented assistant events. Never return stderr, tool
// arguments, reasoning, terminal output or a provider error as an answer.
func conversationAnswer(agent, expected string, data []byte) (conversationOutput, bool) {
	var result conversationOutput
	var text strings.Builder
	finished := false
	bind := func(id string) bool {
		if !validConversationID(agent, id) || expected != "" && expected != id || result.id != "" && result.id != id {
			return false
		}
		result.id = id
		return true
	}
	if !utf8.Valid(data) {
		return result, false
	}
	for line := range bytes.Lines(data) {
		if len(bytes.TrimSpace(line)) == 0 {
			continue
		}
		var event struct {
			Type        string                                 `json:"type"`
			ID          string                                 `json:"id"`
			Thread      string                                 `json:"thread_id"`
			Session     string                                 `json:"session_id"`
			OpenSession string                                 `json:"sessionID"`
			Error       bool                                   `json:"is_error"`
			Result      string                                 `json:"result"`
			Item        struct{ Type, Text string }            `json:"item"`
			Part        struct{ Type, Text, SessionID string } `json:"part"`
			Message     json.RawMessage                        `json:"message"`
		}
		if json.Unmarshal(line, &event) != nil || event.Type == "error" || event.Error {
			return result, false
		}
		switch agent {
		case "codex":
			switch event.Type {
			case "thread.started":
				if result.id != "" || !bind(event.Thread) {
					return result, false
				}
			case "turn.failed":
				return result, false
			case "item.completed":
				if event.Item.Type == "agent_message" {
					text.Reset()
					text.WriteString(event.Item.Text)
				}
			case "turn.completed":
				finished = true
			}
		case "claude":
			if event.Type != "result" || finished || !bind(event.Session) {
				return result, false
			}
			text.WriteString(event.Result)
			finished = true
		case "opencode":
			if !bind(event.OpenSession) || event.Part.SessionID != "" && event.Part.SessionID != result.id {
				return result, false
			}
			if event.Type == "text" && event.Part.Type == "text" {
				text.WriteString(event.Part.Text)
			}
			if event.Type == "step_finish" {
				finished = true
			}
		case "pi":
			if event.Type == "session" && !bind(event.ID) {
				return result, false
			}
			if event.Type == "message_end" {
				var message struct {
					Role, StopReason string
					Content          json.RawMessage
				}
				if json.Unmarshal(event.Message, &message) != nil {
					return result, false
				}
				if message.Role == "assistant" {
					var blocks []struct{ Type, Text string }
					if json.Unmarshal(message.Content, &blocks) != nil {
						return result, false
					}
					finished = message.StopReason == "stop" || message.StopReason == "length"
					text.Reset()
					for _, part := range blocks {
						if part.Type == "text" {
							text.WriteString(part.Text)
						}
					}
				}
			}
		}
	}
	if !finished || result.id == "" {
		return result, false
	}
	result.text = cleanTerminalText(text.String())
	// Bound the encoded response even for JSON-escaped HTML or control text.
	for len(result.text) > 32<<10 || len(mustConversationJSON(result.text)) > 48<<10 {
		limit := min(32<<10, len(result.text)*3/4)
		for !utf8.RuneStart(result.text[limit]) {
			limit--
		}
		result.text, result.truncated = result.text[:limit], true
	}
	return result, strings.TrimSpace(result.text) != ""
}

func mustConversationJSON(v string) []byte {
	raw, _ := json.Marshal(v)
	return raw
}
