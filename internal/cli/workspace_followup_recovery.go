package cli

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"slices"
	"strconv"
)

// A reservation exists until the last check before turn/start. No text
// from a queued answer belongs in the index or a recovery notification.
func (r *workspaceRow) releaseFollowup(operation string) bool {
	for i, f := range r.Followups {
		if operation != "" && f.Reservation == operation {
			r.Followups[i].Reservation = ""
			return true
		}
	}
	return false
}

// Only remember observed identities belonging to the pending batch.
// Modern and legacy user events may represent the very same answer.
type answerKey struct{ call, field, title string }
type followupAnswers struct {
	sample workspaceActivitySample
	fields map[answerKey]bool
	stamp  workspaceHeaderStamp
}

func (o followupAnswers) current(w workspaceSession) bool {
	f, _, err := workspaceNativeLog(w.Agent, w.Storage)
	if err != nil {
		return false
	}
	defer f.Close()
	stamp, ok := workspaceHeaderIdentity(f)
	return ok && stamp == o.stamp
}

// Read only the pinned Codex rollout. Parsing the projected chat history
// would lose the call ID and allow quoted assistant output to settle a card.
// Like managed history, this check never attaches to a running native client.
func readFollowupAnswers(ctx context.Context, w workspaceSession, pending []workspaceFollowup) (followupAnswers, error) {
	var o followupAnswers
	if w.Agent != "codex" || w.Storage == "" || len(pending) == 0 {
		return o, nil
	}
	header, err := inspectWorkspaceFile(w.Agent, w.Storage)
	if err != nil || header.Binding != w.Binding || header.NativeID != w.NativeID || header.Directory != w.Directory {
		return o, errProviderTarget
	}
	f, fi, err := workspaceNativeLog(w.Agent, w.Storage)
	if err != nil {
		return o, errProviderTarget
	}
	defer f.Close()
	before, ok := workspaceHeaderIdentity(f)
	if !ok || before.size != fi.Size() {
		return o, errProviderChanged
	}
	o.stamp = before
	o.sample = workspaceActivitySample{Stamp: fi.ModTime().UnixNano(), Size: fi.Size()}
	o.fields = make(map[answerKey]bool)
	for _, card := range pending {
		for _, field := range card.Request.Fields {
			key := answerKey{card.Call, field.ID, field.Label}
			o.fields[key] = false
			key.title = codexAnswerTitle(field.Label)
			o.fields[key] = false
		}
	}
	// An answer may predate the retained 32 MiB history window. Stream
	// records with bounded memory, skipping oversized media and tool rows.
	in := bufio.NewReaderSize(io.LimitReader(f, fi.Size()), 1<<20)
	var skipping bool
	for {
		line, err := in.ReadSlice('\n')
		if err != nil && err != io.EOF && err != bufio.ErrBufferFull {
			return followupAnswers{}, errProviderTarget
		}
		if err == io.EOF && len(line) == 0 {
			break
		}
		if err := ctx.Err(); err != nil {
			return followupAnswers{}, err
		}
		if skipping || err == bufio.ErrBufferFull {
			skipping = err == bufio.ErrBufferFull
			continue
		}
		if !bytes.Contains(line, []byte("send_user_message_question_reply")) {
			continue
		}
		var e struct {
			Type, SessionID     string
			IsMeta, IsSidechain bool
			Payload             json.RawMessage
		}
		if json.Unmarshal(line, &e) != nil || e.Type != "event_msg" || e.IsMeta || e.IsSidechain ||
			e.SessionID != "" && e.SessionID != w.NativeID || !uniqueJSONKeys(line) {
			continue
		}
		var p codexRolloutItem
		if json.Unmarshal(e.Payload, &p) != nil || p.Thread != "" && p.Thread != w.NativeID ||
			p.Type != "user_message" && p.Type != "item_completed" {
			continue
		}
		m := p.message("", w.NativeID, e.Type, 0, nil)
		if m.Role != "user" || len(m.Blocks) != 1 {
			continue
		}
		for _, b := range m.Blocks {
			if b.Kind != "text" {
				continue
			}
			for _, reply := range parseCodexReplies(codexDesktopText(b.Text), true) {
				call, index, ok := reply.identity()
				key := answerKey{call, "q" + strconv.Itoa(index+1), reply.Question}
				if _, known := o.fields[key]; ok && known {
					o.fields[key] = true
				}
			}
		}
	}
	after, ok := workspaceHeaderIdentity(f)
	if !ok || before != after || !workspaceBindingMatches(w, conversationWorkspace(w.Directory)) {
		return followupAnswers{}, errProviderChanged
	}
	return o, nil
}

// Keep original field IDs when the desktop answered only part of a batch.
// Both the request cursor and the session revision change with the form.
func (r *workspaceRow) retireAnswered(o followupAnswers, only string) bool {
	if len(o.fields) == 0 {
		return false
	}
	pending := make([]workspaceFollowup, 0, len(r.Followups))
	changed := false
	for _, f := range r.Followups {
		if only == "" || f.Request.ID == only {
			fields := f.Request.Fields
			f.Request.Fields = slices.DeleteFunc(slices.Clone(fields), func(field workspaceField) bool {
				return o.fields[answerKey{f.Call, field.ID, field.Label}] ||
					o.fields[answerKey{f.Call, field.ID, codexAnswerTitle(field.Label)}]
			})
			if len(f.Request.Fields) != len(fields) {
				changed = true
				if len(f.Request.Fields) == 0 {
					continue
				}
			}
		}
		pending = append(pending, f)
	}
	if changed {
		r.Followups = pending
	}
	return changed
}

// A crash after the atomic removal has an uncertain result. A crash before it
// leaves a recoverable question. Never reconstruct a decision from history.
func (srv *agentSessionService) consumeFollowup(ctx context.Context, q workspaceRequestFrame, w workspaceSession, path string) error {
	if path == "" || w.Storage != "" && w.Storage != path {
		return errProviderTarget
	}
	if w.Storage == "" {
		w.Storage = path
		w.Binding = workspaceProviderBinding(w, conversationWorkspace(w.Directory))
	}
	prior, err := srv.loadWorkspace(q)
	if err != nil || prior.Rows[q.SessionID] == nil {
		return errProviderChanged
	}
	evidence, err := readFollowupAnswers(ctx, w, prior.Rows[q.SessionID].Followups)
	if err != nil {
		return err
	}
	if err := workspaceBeforeNative(ctx); err != nil {
		return err
	}
	unlock, err := srv.store.lock(ctx)
	if err != nil {
		return errWorkspaceStore
	}
	defer unlock()
	if !srv.workspaceAllowed(ctx, q) {
		return errProviderChanged
	}
	idx, err := srv.loadWorkspace(q)
	if err != nil {
		return err
	}
	r := idx.Rows[q.SessionID]
	a := idx.Claims[q.Operation]
	gate := ctx.Value(runtimeBusinessContextKey{}).(*runtimeBusinessGate)
	if r == nil || r.Closed || r.Active != q.Operation || r.Epoch != srv.runtime.Epoch ||
		r.NativeID != w.NativeID || r.Session.Agent != "codex" || !workspaceProjectRoot(r) ||
		r.Storage != "" && (r.Storage != w.Storage || r.Binding != w.Binding) ||
		!workspaceBindingMatches(w, r.Project) || !evidence.current(w) || a.SessionID != q.SessionID || a.Followup != q.RequestID ||
		a.State != "working" || a.Epoch != r.Epoch || a.Binding != accessBinding(gate.Pair) ||
		!workspaceReplyAllowed(srv.store, gate.Pair, "codex") {
		return errProviderChanged
	}
	for i, f := range r.Followups {
		if f.Reservation != q.Operation || f.Request.ID != q.RequestID {
			continue
		}
		stale := r.retireAnswered(evidence, q.RequestID)
		if !stale {
			r.Followups = slices.Delete(r.Followups, i, i+1)
		}
		if err := idx.save(srv.store); err != nil {
			return err
		}
		if stale {
			return errProviderChanged
		}
		return nil
	}
	return errProviderChanged
}

// Sample changed, idle rollouts before taking the index lock. Discovery
// revalidates the storage, project and unique native match before applying it.
func (srv *agentSessionService) directoryFollowupAnswers(ctx context.Context, q workspaceRequestFrame, native []workspaceSession) map[string]followupAnswers {
	samples := make(map[string]workspaceActivitySample)
	for _, w := range native {
		if w.Agent == "codex" && w.Storage != "" && w.sample != nil {
			samples[w.Binding] = *w.sample
		}
	}
	if len(samples) == 0 {
		return nil
	}
	idx, err := srv.loadWorkspace(q)
	if err != nil {
		return nil
	}
	answers := make(map[string]followupAnswers)
	for _, r := range idx.Rows {
		sample, ok := samples[r.Binding]
		if !ok || len(r.Followups) == 0 || r.Closed || r.Active != "" || r.Session.Source != "managed" ||
			sample == r.AnswerSample || !workspaceProjectRoot(r) {
			continue
		}
		if o, err := readFollowupAnswers(ctx, r.native(), r.Followups); err == nil && len(o.fields) > 0 {
			answers[r.Binding] = o
		}
	}
	return answers
}
