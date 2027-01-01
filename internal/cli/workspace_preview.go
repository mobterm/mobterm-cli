package cli

import (
	"bytes"
	"context"
	"os"
	"strings"
)

// Previews use only the same public prose that is eligible for a history
// bubble. Do not project provider metadata, tool output, reasoning or media.
type workspacePreview struct {
	text, role string
	at         int64
}

func latestWorkspacePreview(agent string, messages []workspaceMessage) workspacePreview {
	for i := len(messages) - 1; i >= 0; i-- {
		m := messages[i]
		if m.Role != "user" && m.Role != "assistant" {
			continue
		}
		for _, b := range m.Blocks {
			if b.Category != "" || b.Kind != "markdown" && b.Kind != "text" {
				continue
			}
			text := b.Text
			if agent == "codex" && m.Role == "user" {
				text = codexPreview(codexDesktopText(text))
			}
			if text = cleanMessageSummary(text); text != "" {
				return workspacePreview{text, m.Role, m.Created}
			}
			if strings.TrimSpace(b.Text) != "" {
				return workspacePreview{}
			}
		}
	}
	return workspacePreview{}
}

func (w workspaceSession) preview() workspacePreview {
	return workspacePreview{w.LastMessagePreview, w.LastMessageRole, w.LastMessageAt}
}

func (w *workspaceSession) setPreview(p workspacePreview) {
	if p.at <= 0 || p.text == "" || p.role != "user" && p.role != "assistant" {
		p = workspacePreview{}
	}
	w.LastMessagePreview, w.LastMessageRole, w.LastMessageAt = p.text, p.role, p.at
}

// A bounded tail reuses the regular reader's session, sidechain and branch
// filters. Ignore partial first rows, and omit an unverified or changing tail.
const workspacePreviewBytes = 16 << 10

func workspaceFilePreviews(ctx context.Context, file *os.File, size int64, w workspaceSession) (external, managedClaude workspacePreview) {
	start := max(0, size-workspacePreviewBytes)
	raw := make([]byte, size-start)
	if _, err := file.ReadAt(raw, start); err != nil {
		return external, managedClaude
	}
	if start > 0 {
		_, raw, _ = bytes.Cut(raw, []byte("\n"))
		start = size - int64(len(raw))
	}
	if messages, err := workspaceFileMessages(ctx, w, raw, start); err == nil {
		external = latestWorkspacePreview(w.Agent, messages)
	}
	// Claude can change cwd without changing the session ID. Only the
	// original project may contribute a managed continuation. A clipped
	// tail could omit that switch, even if a later row has the original cwd.
	if w.Agent == "claude" && start == 0 {
		w.Source = "managed"
		if messages, err := workspaceFileMessages(ctx, w, raw, start); err == nil {
			managedClaude = latestWorkspacePreview(w.Agent, messages)
		}
	}
	return external, managedClaude
}
