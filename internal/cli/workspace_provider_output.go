package cli

import (
	"encoding/json"
	"path/filepath"
	"strings"
	"unicode/utf8"
)

const (
	providerBodyLimit   = 512 << 10
	providerPatchLimit  = 4 << 20
	providerPatchBudget = 6 << 20
)

// The wire-level fragment size is not a provider limit. Record clipping at
// the provider boundary so even the final fragment cannot claim completeness.
func providerBody(kind, category, text string, limit int) workspaceBlock {
	b := workspaceBlock{Kind: kind, Category: category, Text: providerText(text, limit)}
	if len(text) > limit {
		b.Partial, b.TotalBytes = true, len(text)
	}
	return b
}

// Each active item owns one growing prefix. Published strings remain
// immutable. Count omitted bytes without appending later deltas after a
// multibyte character did not fit.
type providerStreamBody struct {
	text  strings.Builder
	bytes int
}

func (d *providerStreamBody) write(delta string) {
	remaining := providerBodyLimit - d.bytes
	d.bytes += len(delta)
	if remaining <= 0 {
		return
	}
	if remaining < len(delta) {
		for remaining > 0 && !utf8.RuneStart(delta[remaining]) {
			remaining--
		}
		delta = delta[:remaining]
	}
	d.text.WriteString(delta)
}

func (d *providerStreamBody) fillOutput(b *workspaceBlock) {
	b.Text = d.text.String()
	if d.bytes > d.text.Len() {
		b.Partial, b.TotalBytes = true, d.bytes
	}
}

func (d *providerStreamBody) markdown() workspaceBlock {
	b := workspaceBlock{Kind: "markdown"}
	d.fillOutput(&b)
	b.Text = cleanTerminalText(b.Text)
	return b
}

type providerStep struct {
	Step, Content, Status string
}

// Use plain Markdown as a fallback for clients that don't have a plan card.
// A plan is display-only. Never synthesize a pending approval from these rows.
func providerSteps(steps []providerStep, explanation string) workspaceBlock {
	var text strings.Builder
	if explanation != "" {
		text.WriteString(explanation)
		text.WriteString("\n\n")
	}
	for _, entry := range steps {
		title := entry.Step
		if title == "" {
			title = entry.Content
		}
		title = strings.Join(strings.Fields(title), " ")
		if title == "" {
			continue
		}
		switch entry.Status {
		case "completed":
			text.WriteString("- [x] ")
		case "inProgress", "in_progress":
			text.WriteString("- [~] ")
		default:
			text.WriteString("- [ ] ")
		}
		text.WriteString(title)
		text.WriteByte('\n')
	}
	return providerBody("markdown", "steps", strings.TrimSpace(text.String()), providerBodyLimit)
}

func providerFailure(key string, at int64, retry bool, detail string) workspaceMessage {
	category := "failure"
	if retry {
		category = "retry"
	}
	// Only a provider's display message belongs to the private history.
	// Don't serialize raw error objects, transport metadata or debug details.
	b := providerBody("text", category, strings.TrimSpace(detail), 4096)
	if b.Text == "" {
		return workspaceMessage{}
	}
	return providerMsg(key+"\x00status/"+category, "system", at, b)
}

func providerPatch(path, action, move, diff string, budget *int) workspaceBlock {
	b := providerBody("diff", "", diff, min(providerPatchLimit, *budget))
	*budget -= len(b.Text)
	if path != "" {
		b.Name, b.File = providerText(filepath.Base(path), 180), providerText(path, 2048)
	}
	if move != "" {
		action, b.MoveTo = "rename", providerText(move, 2048)
	}
	b.Change = providerText(action, 32)
	if len(path) > 2048 || len(move) > 2048 {
		b.Partial = true
	}
	return b
}

// Capture only the public summary strings. In particular a reasoning item can
// carry an unrelated array of raw content that must never enter the transcript.
func codexReasoningSummary(raw json.RawMessage) string {
	var lines []string
	if json.Unmarshal(raw, &lines) == nil {
		return strings.TrimSpace(strings.Join(lines, "\n\n"))
	}
	var items []struct{ Type, Text string }
	if json.Unmarshal(raw, &items) != nil {
		return ""
	}
	lines = nil
	for _, item := range items {
		if item.Type == "summary_text" {
			lines = append(lines, item.Text)
		}
	}
	return strings.TrimSpace(strings.Join(lines, "\n\n"))
}

// Only the known command result fields have execution semantics. Keep
// metadata (including unrelated or provider-private fields) off the wire.
func (b *workspaceBlock) commandDetails(data json.RawMessage) {
	if len(data) == 0 {
		return
	}
	switch strings.ToLower(b.Name) {
	case "bash", "shell", "exec", "exec_command", "execute", "command", "commandexecution", "run_command":
	default:
		return
	}
	var result struct {
		Cwd            string
		ExitCode, Exit *int
		DurationMS     *int64
	}
	if json.Unmarshal(data, &result) != nil {
		return
	}
	if result.Cwd != "" {
		b.Cwd = providerText(result.Cwd, 2048)
	}
	if result.ExitCode != nil {
		b.ExitCode = result.ExitCode
	} else if result.Exit != nil {
		b.ExitCode = result.Exit
	}
	if result.DurationMS != nil && *result.DurationMS >= 0 {
		b.DurationMS = result.DurationMS
	}
}
