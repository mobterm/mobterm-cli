package cli

import (
	"encoding/json"
	"strings"
	"time"
)

const codexReplyStart = "<send_user_message_question_reply>"
const codexReplyEnd = "</send_user_message_question_reply>"
const codexAsyncTool = "request_user_input_async"

type codexReply struct {
	Question string `json:"question"`
	Answer   string `json:"answer"`
	Item     string `json:"questionItemId"`
}

// Only a whole native user message is an answer. In particular, an assistant
// quoting the format or a user pasting a code sample must remain ordinary text.
func codexReplies(text string) []codexReply {
	return parseCodexReplies(strings.TrimSpace(text), false)
}

// The desktop also emits single answers and IDE-prefixed envelopes. Keep
// the stricter hook withdrawal policy separate from managed chat history.
func codexDesktopText(text string) string {
	raw := strings.TrimSpace(text)
	const divider = "\n## My request for Codex:\n"
	if strings.HasPrefix(raw, "# Context from my IDE setup:\n") {
		if i := strings.LastIndex(raw, divider); i >= 0 {
			return strings.TrimSpace(raw[i+len(divider):])
		}
	}
	return raw
}

func parseCodexReplies(raw string, desktop bool) []codexReply {
	if len(raw) > 512<<10 || !strings.HasPrefix(raw, codexReplyStart) || !strings.HasSuffix(raw, codexReplyEnd) {
		return nil
	}
	var replies []codexReply
	body := strings.TrimSpace(raw[len(codexReplyStart) : len(raw)-len(codexReplyEnd)])
	if desktop && strings.HasPrefix(body, "{") {
		var one codexReply
		if interactionJSON([]byte(body), &one) != nil {
			return nil
		}
		replies = []codexReply{one}
	} else if interactionJSON([]byte(body), &replies) != nil || len(replies) == 0 || len(replies) > 64 {
		return nil
	}
	seen := make(map[string]bool)
	for _, r := range replies {
		if !nativeInteractionID(r.Item) || seen[r.Item] || strings.TrimSpace(r.Question) == "" || strings.TrimSpace(r.Answer) == "" {
			return nil
		}
		seen[r.Item] = true
	}
	return replies
}

func (r codexReply) block() workspaceBlock {
	question := strings.Join(strings.Fields(r.Question), " ")
	b := providerTextBlock("user", question+"\n\n"+r.Answer)
	// Keep provenance through storage and reference extraction. Only the
	// timeline needs to know whether this fits in one answer card.
	b.Name = codexAsyncTool
	return b
}

func codexPreview(text string) string {
	raw := codexDesktopText(text)
	if !strings.HasPrefix(raw, codexReplyStart) {
		return text
	}
	if replies := parseCodexReplies(raw, true); len(replies) > 0 {
		return replies[0].Question
	}
	// Provider previews and old directory records may end inside the envelope.
	return ""
}

// Keep IDs and neighboring media intact. Use ordinary text blocks so clients
// without a question card still show readable user text.
func projectCodexReplies(m workspaceMessage) workspaceMessage {
	if m.Role != "user" {
		return m
	}
	var blocks []workspaceBlock
	for i, b := range m.Blocks {
		if b.Kind == "text" && b.Name == "" {
			if answers := parseCodexReplies(codexDesktopText(b.Text), true); len(answers) > 0 {
				if blocks == nil {
					blocks = append(blocks, m.Blocks[:i]...)
				}
				for _, answer := range answers {
					blocks = append(blocks, answer.block())
				}
				continue
			}
		}
		if blocks != nil {
			blocks = append(blocks, b)
		}
	}
	if blocks != nil {
		m.Blocks = blocks
	}
	return m
}

// Question identity is a JSON tuple encoded as a string by the TUI. Display
// does not depend on its version, but cancellation requires this exact shape.
func (r codexReply) identity() (string, int, bool) {
	var id []json.RawMessage
	var tool, call string
	var index *int
	if json.Unmarshal([]byte(r.Item), &id) != nil || len(id) != 3 || json.Unmarshal(id[0], &tool) != nil || tool != codexAsyncTool ||
		json.Unmarshal(id[1], &call) != nil || !nativeInteractionID(call) || json.Unmarshal(id[2], &index) != nil || index == nil || *index < 0 || *index >= 64 {
		return "", 0, false
	}
	return call, *index, true
}

// A shared-daemon observation is transient. No answer data or provider IDs
// are stored with the workspace index.
type codexObservation struct {
	row       workspaceSession
	source    codexRuntimeSource
	questions map[string]map[int]string
}

func (o *codexObservation) observe(m workspaceMessage) {
	if m.Role != "user" {
		return
	}
	for _, b := range m.Blocks {
		if b.Kind != "text" {
			continue
		}
		for _, reply := range codexReplies(b.Text) {
			call, i, ok := reply.identity()
			if !ok {
				continue
			}
			if o.questions == nil {
				o.questions = make(map[string]map[int]string)
			}
			if o.questions[call] == nil {
				o.questions[call] = make(map[int]string)
			}
			if _, exists := o.questions[call][i]; exists {
				o.questions[call][i] = "" // Ambiguous evidence cannot settle a pending request.
			} else {
				o.questions[call][i] = reply.Question
			}
		}
	}
}

func (o *codexObservation) answered(r InteractionRecord, run StoredRun) bool {
	if r.State != "pending" && r.State != "unavailable" || r.Frame != nil || r.Kind != "followupMessage" || r.Agent != "codex" ||
		r.CodexRuntime == nil || *r.CodexRuntime != o.source || r.Digest != run.Interaction.Digest {
		return false
	}
	var spec InteractionSpec
	if interactionJSON([]byte(r.RequestJSON), &spec) != nil || spec.ToolName != codexAsyncTool || spec.SessionID != o.row.NativeID ||
		spec.RunID != run.Run || spec.TurnID != run.Run || spec.NativeID == "" || spec.InstallationID != o.source.Installation ||
		spec.RequestID != r.RequestID || spec.Agent != r.Agent || spec.Kind != r.Kind {
		return false
	}
	var input struct{ Questions []struct{ Title string } }
	questions := o.questions[spec.NativeID]
	if len(questions) == 0 || json.Unmarshal(spec.ToolInput, &input) != nil || len(questions) != len(input.Questions) {
		return false
	}
	for i, q := range input.Questions {
		if q.Title == "" || questions[i] != q.Title {
			return false
		}
	}
	return true
}

// Called under the same store lock as the dispatch claim. A native reply can
// only withdraw an unclaimed opportunity. It never authorizes a write to
// Codex, confirms delivery, or rewrites a decision already in flight.
func (o *codexObservation) withdrawAnswered(s Store) error {
	if len(o.questions) == 0 {
		return nil
	}
	db, err := loadRuns(s)
	if err != nil {
		return err
	}
	changed := false
	for key, run := range db.Runs {
		h := run.Interaction
		if run.Agent != "codex" || run.Session != o.row.NativeID || run.CodexRuntime == nil || *run.CodexRuntime != o.source ||
			h == nil || h.Kind != "followupMessage" || h.ExpiresAt <= time.Now().Unix() {
			continue
		}
		r, err := interactionRead(s, h.RequestID)
		if err != nil || !o.answered(r, run) {
			continue
		}
		r.State, r.RequestJSON = "native_cancelled", ""
		if err := saveInteractionTransitionLocked(s, r); err != nil {
			return err
		}
		retireCodexQuestion(&db, key)
		changed = true
	}
	if changed {
		return saveRuns(s, db)
	}
	return nil
}
