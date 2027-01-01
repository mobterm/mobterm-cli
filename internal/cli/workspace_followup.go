package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"
)

// A nonblocking RPC still needs a response on its live connection. An
// asynchronous agent message has no RPC and is answered by a new user turn.
func (w *workspaceSession) includeRequests(requests []workspaceRequest) {
	if len(requests) == 0 {
		return
	}
	if slices.ContainsFunc(requests, func(r workspaceRequest) bool { return !r.Nonblocking }) {
		w.State = "waiting"
	}
	w.HasFollowups = w.HasFollowups || slices.ContainsFunc(requests, func(r workspaceRequest) bool { return r.Nonblocking })
	if !slices.Contains(w.Actions, "respond") {
		w.Actions = append(w.Actions, "respond")
	}
}

func codexFollowupFields(raw json.RawMessage) []workspaceField {
	var questions []struct {
		Title   string   `json:"title"`
		Options []string `json:"options"`
	}
	if len(raw) > 32<<10 || interactionJSON(raw, &questions) != nil || len(questions) == 0 || len(questions) > 64 {
		return nil
	}
	var fields []workspaceField
	total := 0
	for i, question := range questions {
		total += len(question.Options)
		if total > 256 || strings.TrimSpace(question.Title) == "" || cleanTerminalText(question.Title) != question.Title {
			return nil
		}
		for j, option := range question.Options {
			if strings.TrimSpace(option) == "" || option != cleanTerminalText(option) || slices.Contains(question.Options[:j], option) {
				return nil
			}
		}
		fields = append(fields, workspaceField{
			ID: fmt.Sprintf("q%d", i+1), Type: "text", Label: question.Title, Options: question.Options, Required: true,
		})
	}
	return fields
}

type codexQuestionModeration struct {
	Moderated bool
	Display   *struct{ Mode string }
}

func (m *codexQuestionModeration) visible() bool {
	return m == nil || !m.Moderated && (m.Display == nil || m.Display.Mode == "show")
}

// A transcript is readable on old clients and after the card is retired.
// Never create a writable request by replaying a transcript or parsing text.
func codexQuestionFallback(raw json.RawMessage, moderation *codexQuestionModeration) string {
	if !moderation.visible() {
		return ""
	}
	var lines []string
	for _, field := range codexFollowupFields(raw) {
		lines = append(lines, field.Label)
		for _, option := range field.Options {
			lines = append(lines, "- "+option)
		}
	}
	return strings.Join(lines, "\n")
}

func codexFollowupRequest(w workspaceSession, turn string, raw json.RawMessage) (workspaceRequest, bool) {
	var item struct {
		ID, Type, Delivery string
		Questions          json.RawMessage
		Moderation         *codexQuestionModeration
	}
	if len(raw) > 128<<10 || !uniqueJSONKeys(raw) || json.Unmarshal(raw, &item) != nil ||
		item.Type != "agentMessage" || item.Delivery != "async" || !nativeInteractionID(item.ID) ||
		!nativeInteractionID(turn) || w.Agent != "codex" || !validConversationID("codex", w.NativeID) ||
		!item.Moderation.visible() {
		return workspaceRequest{}, false
	}
	fields := codexFollowupFields(item.Questions)
	if len(fields) == 0 {
		return workspaceRequest{}, false
	}
	id := runtimeWatchHash([]any{codexAsyncTool, w.ID, w.NativeID, turn, item.ID, fields})
	req := workspaceRequest{ID: id, Title: "Codex", Kind: "question", Actions: []string{"answer"}, Fields: fields, nativeTurn: turn, followupCall: item.ID}
	// Never advertise a question whose native envelope cannot fit even
	// with minimal answers. Large questions remain ordinary chat history.
	answers := make(map[string]json.RawMessage, len(fields))
	for _, field := range fields {
		answers[field.ID] = json.RawMessage(`"x"`)
	}
	_, err := (workspaceFollowup{Call: item.ID, Request: req}).answer(answers)
	return req, err == nil
}

// Publish the complete question before notifying the initiating Pair. The
// lock serializes provider repetitions against both SSH and relay answers.
func (srv *agentSessionService) recordFollowup(ctx context.Context, input workspaceQueued, id string, req workspaceRequest) bool {
	// This is a local result of an already running turn. Check the original
	// grant generations with a fresh read deadline, independent of send.
	q, gate := input.q, input.gate
	gate.Envelope.Deadline = time.Now().Unix() + 8
	ctx = context.WithValue(ctx, runtimeBusinessContextKey{}, &gate)
	unlock, err := srv.store.lock(ctx)
	if err != nil {
		return false
	}
	defer unlock()
	if !srv.workspaceAllowed(ctx, q) {
		return false
	}
	idx, err := srv.loadWorkspace(q)
	r := idx.Rows[id]
	if err != nil || r == nil || r.Active != q.Operation || r.Epoch != srv.runtime.Epoch || r.Closed ||
		r.Session.Agent != "codex" || r.Session.Source != "managed" && !r.Resume || len(r.Followups) >= 32 {
		return false
	}
	for _, pending := range r.Followups {
		if pending.Request.ID == req.ID || pending.Call == req.followupCall {
			return false
		}
	}
	for _, claim := range idx.Claims {
		if claim.SessionID == id && claim.Followup == req.ID {
			return false
		}
	}
	r.Followups = append(r.Followups, workspaceFollowup{Call: req.followupCall, Request: req})
	raw, err := json.Marshal(r.Followups)
	return err == nil && len(raw) <= 96<<10 && idx.save(srv.store) == nil
}

func codexAnswerTitle(title string) string {
	// Match the native editor's byte limit without splitting a UTF-8 rune.
	return strings.NewReplacer("\n", " ", "\r", " ").Replace(providerText(title, 512))
}

// Codex scans raw user input for tool mentions before parsing the reply.
// Escape only the model-owned parts, preserving the user's own mentions.
func codexQuotedField(value string) json.RawMessage {
	raw, _ := json.Marshal(value)
	return json.RawMessage(strings.NewReplacer("$", "\\u0024", "@", "\\u0040").Replace(string(raw)))
}

func (f workspaceFollowup) answer(answers map[string]json.RawMessage) (string, error) {
	if len(f.Request.Fields) == 0 || len(f.Request.Fields) != len(answers) || !nativeInteractionID(f.Call) {
		return "", errProviderInvalid
	}
	type entry struct {
		Question json.RawMessage `json:"question"`
		Answer   string          `json:"answer"`
		Item     json.RawMessage `json:"questionItemId"`
	}
	replies := make([]entry, 0, len(answers))
	for _, field := range f.Request.Fields {
		// Some questions may already have been answered on another client.
		n, err := strconv.Atoi(strings.TrimPrefix(field.ID, "q"))
		if err != nil || n < 1 || n > 64 || field.ID != "q"+strconv.Itoa(n) {
			return "", errProviderInvalid
		}
		var answer string
		if json.Unmarshal(answers[field.ID], &answer) != nil || strings.TrimSpace(answer) == "" || cleanTerminalText(answer) != answer {
			return "", errProviderInvalid
		}
		item, _ := json.Marshal([]any{codexAsyncTool, f.Call, n - 1})
		title := codexAnswerTitle(field.Label)
		if !nativeInteractionID(string(item)) || strings.TrimSpace(title) == "" {
			return "", errProviderInvalid
		}
		replies = append(replies, entry{Item: codexQuotedField(string(item)), Question: codexQuotedField(title), Answer: answer})
	}
	raw, err := json.Marshal(replies)
	text := codexReplyStart + "\n" + string(raw) + "\n" + codexReplyEnd
	if err != nil || len(text) > workspaceTextLimit {
		return "", errProviderInvalid
	}
	return text, nil
}

// Reserve the card with its operation. Its answers stay only in memory until
// the provider starts. A second device cannot claim a reserved question.
func (r *workspaceRow) takeFollowup(q workspaceRequestFrame) (string, error) {
	if q.Operation == "" || r.Session.Agent != "codex" || r.Closed ||
		r.Session.Source != "managed" && !r.Resume && q.Action != "resume" || (q.Action != "reply" && q.Action != "resume" && q.Action != "queue") {
		return "", errProviderChanged
	}
	for i, f := range r.Followups {
		if f.Request.ID == q.RequestID && f.Reservation == "" {
			text, err := f.answer(q.Answers)
			if err != nil {
				return "", err
			}
			r.Followups[i].Reservation = q.Operation
			return text, nil
		}
	}
	return "", errProviderChanged
}
