package cli

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"time"
)

func runWorkspaceCodex(ctx context.Context, s Store, session workspaceSession, q workspaceRequestFrame, emit func(workspaceMessage)) (workspaceProviderResult, error) {
	out := workspaceProviderResult{Session: session}
	creating := q.Action == "create"
	project := conversationWorkspace(session.Directory)
	if project == "" {
		return out, errProviderTarget
	}
	if session.TextOnly && (len(q.Attachments) > 0 || q.Model != "" || q.Options != nil) {
		return out, errProviderAction
	}
	text, binary, err := workspaceTurnFiles(q, session.Agent)
	if err != nil {
		return out, err
	}
	var c *workspaceCodex
	if !creating {
		var owner sessionProcess
		var active bool
		if session.Storage != "" {
			owner, active = workspaceCodexOwner(ctx, session)
			if active && session.Source == "external" && q.Action == "reply" && session.State == "idle" && session.TextOnly {
				return workspaceReplyEmbedded(ctx, s, session, q, owner)
			}
		}
		c, err = openWorkspaceCodex(ctx)
		if active && (err != nil || !owner.valid() || c.peerPID != owner.PID || c.peerBirth != owner.Birth) {
			if c != nil {
				c.close()
			}
			return out, errors.New("session_busy")
		}
		if err != nil {
			if session.Source == "external" && q.Action != "resume" {
				return out, errProviderUnavailable
			}
			// An existing rendezvous that failed verification must not lead to
			// concurrently running this thread in another app-server.
			if _, e := os.Lstat(filepath.Join(embeddedCodexHome(), "app-server-control", "app-server-control.sock")); !os.IsNotExist(e) {
				return out, errProviderTarget
			}
		}
	}
	if c == nil {
		c, err = startWorkspaceCodex(ctx, s, session.Directory)
		if err != nil {
			return out, err
		}
	}
	defer c.close()
	// Validate options against the server that will actually run the turn,
	// before creating or resuming a thread. The phone's catalog may be stale.
	selection, err := c.selectTurnOptions(ctx, session, q)
	if err != nil {
		return out, err
	}
	var t workspaceThread
	if creating {
		var response struct {
			Thread             workspaceThread
			Model, ServiceTier string
		}
		args := map[string]any{"cwd": session.Directory, "ephemeral": false}
		if q.Model != "" {
			args["model"] = q.Model
		}
		if err := workspaceBeforeNative(ctx); err != nil {
			return out, err
		}
		if c.call(ctx, "thread/start", args, &response) != nil {
			return out, errProviderUnavailable
		}
		t = response.Thread
		t.ServiceTier = response.ServiceTier
		if t.Model == "" {
			t.Model = response.Model
		}
	} else {
		original, e := c.thread(ctx, session.NativeID, false)
		if e != nil {
			return out, errProviderChanged
		}
		if session.Source == "external" {
			if q.Action == "reply" {
				row := original.currentRow(ctx, c)
				if row.Binding != session.Binding || row.Revision != session.Revision || !slices.Contains(row.Actions, "reply") {
					return out, errProviderChanged
				}
				if session.TextOnly {
					if row.State != "working" || !row.TextOnly || !c.current(ctx) {
						return out, errProviderChanged
					}
					return workspaceQueueCodex(ctx, c, session, q)
				}
			} else if original.Status.Type != "notLoaded" || checkWorkspaceHistory(ctx, session) != nil {
				return out, errProviderChanged
			}
		}
		if original.Status.Type == "active" {
			return out, errors.New("session_busy")
		}
		if session.Storage != "" && original.Path != session.Storage {
			return out, errProviderTarget
		}
		if err := workspaceBeforePrompt(ctx); err != nil {
			return out, err
		}
		if t, err = c.thread(ctx, session.NativeID, true); err != nil {
			return out, errProviderChanged
		}
	}
	cwd, ok := sessionDirectory(t.Cwd)
	if !ok || cwd != session.Directory || !t.root() || t.Status.Type == "active" || !c.current(ctx) ||
		t.CanAcceptDirectInput != nil && !*t.CanAcceptDirectInput || project != conversationWorkspace(cwd) {
		return out, errProviderTarget
	}
	input := []map[string]any{{"type": "text", "text": text, "text_elements": []any{}}}
	for _, b := range binary {
		kind := "localImage"
		if b.Kind == "audio" {
			kind = "localAudio"
		}
		input = append(input, map[string]any{"type": kind, "path": b.Path})
	}
	args := map[string]any{"threadId": t.ID, "input": input, "clientUserMessageId": q.Operation}
	if q.Model != "" {
		args["model"] = q.Model
	}
	applied := selection.apply(args, t)
	var result struct{ Turn workspaceTurn }
	if q.RequestID != "" {
		// Only a reserved, still unanswered workspace question can cross
		// this boundary. The queue may have waited through several turns.
		srv, ok := ctx.Value(sessionServiceKey{}).(*agentSessionService)
		if !ok {
			return out, errProviderChanged
		}
		if err = srv.consumeFollowup(ctx, q, session, t.Path); err != nil {
			return out, err
		}
	} else if err := workspaceBeforePrompt(ctx); err != nil {
		return out, err
	}
	if q.expectedHistoryHead != nil && !c.hasHistoryHead(ctx, t.ID, *q.expectedHistoryHead) {
		return out, errProviderChanged
	}
	if err = c.call(ctx, "turn/start", args, &result); err != nil || !nativeInteractionID(result.Turn.ID) {
		return out, errProviderUnknown
	}
	workspacePromptSubmitted(ctx)
	if q.RequestID != "" && emit != nil {
		emit(workspaceMessage{ID: q.Operation, Role: "user", Created: time.Now().Unix(), Blocks: []workspaceBlock{{Kind: "text", Text: q.Text}}})
	}
	session.NativeID = t.ID
	if session.Storage == "" && t.Path != "" && workspaceFileIdentity(t.Path) != "" {
		session.Storage = t.Path
	}
	session.Model = t.Model
	if q.Model != "" {
		session.Model, session.Options = q.Model, nil
		if q.Options != nil {
			session.Options = applied
		}
	}
	session.Binding = workspaceProviderBinding(session, project)
	return c.monitor(ctx, session, result.Turn, q.Operation, emit)
}

func (c *workspaceCodex) monitor(ctx context.Context, session workspaceSession, turn workspaceTurn, operation string, emit func(workspaceMessage)) (workspaceProviderResult, error) {
	out := workspaceProviderResult{Session: session}
	run, end, err := newWorkspaceRun(session)
	if err != nil {
		return out, errProviderUnknown
	}
	defer end()
	c.deadline(ctx, time.Hour)
	events := make(chan workspaceCodexPacket)
	// Read exactly one packet at a time. While the UI answers questions
	// the reader waits on the server. After completion the same connection
	// can serve deferred image reads without two concurrent readers.
	next := make(chan struct{}, 1)
	reading := false
	go func() {
		defer close(events)
		for {
			select {
			case <-run.done:
				return
			case <-next:
			}
			p, err := c.packet()
			if err != nil {
				return
			}
			select {
			case <-run.done:
				return
			case events <- p:
			}
		}
	}()
	prefix := session.NativeID + "/" + turn.ID
	partial := map[string]*workspaceCodexDelta{}
	stream := workspaceCLIStream{out: &out, emit: emit}
	publish := func(m workspaceMessage) {
		// A saved window can drop the original prompt while retaining
		// patches on both sides of a steer and the aggregate turn diff.
		m.TurnID = operation
		stream.publish(m)
	}
	var images []workspaceImageRef
	for {
		var p workspaceCodexPacket
		if len(c.events) > 0 {
			p = c.events[0]
			c.events = c.events[1:]
		} else {
			if !reading {
				next <- struct{}{}
				reading = true
			}
			select {
			case <-ctx.Done():
				return out, ctx.Err()
			case d := <-run.deliver:
				if !c.current(d.ctx) {
					d.done <- errProviderChanged
					continue
				}
				call := func(method string, params, result any) error {
					return c.monitorCall(d.ctx, method, params, result, events, next, &reading)
				}
				switch d.frame.Action {
				case "task_list", "task_history", "stop_task":
					d.done <- c.handleTask(d, session, call)
					continue
				}
				if err := workspaceBeforeNative(d.ctx); err != nil {
					d.done <- err
					continue
				}
				switch d.frame.Action {
				case "interrupt":
					d.done <- call("turn/interrupt", map[string]string{"threadId": session.NativeID, "turnId": turn.ID}, &struct{}{})
					continue
				case "steer":
					var ack struct{ TurnID string }
					params := map[string]any{"threadId": session.NativeID, "expectedTurnId": turn.ID,
						"input": []map[string]any{{"type": "text", "text": d.frame.Text, "text_elements": []any{}}}}
					err := call("turn/steer", params, &ack)
					if err == nil && ack.TurnID != turn.ID {
						err = errProviderUnknown
					}
					if err == nil && emit != nil {
						// A steer is a distinct user message inside the original
						// turn. Its ID acknowledges the steer, never a new fork point.
						emit(workspaceMessage{ID: d.frame.Operation, TurnID: operation, Role: "user", Created: time.Now().Unix(),
							Blocks: []workspaceBlock{{Kind: "text", Text: d.frame.Text}}})
					}
					d.done <- err
					continue
				}
				rpc, err := run.take(d.frame)
				if err == nil {
					body, _ := json.Marshal(rpc)
					if c.write(1, body) != nil {
						err = errProviderUnknown
					}
				}
				d.done <- err
				continue
			case event, ok := <-events:
				reading = false
				if !ok {
					return out, errProviderUnknown
				}
				p = event
			}
		}
		if p.Method == "" {
			continue
		}
		var v struct {
			ThreadID, TurnID, ItemID, Delta, Diff string
			Item, RequestID                       json.RawMessage
			Turn                                  struct {
				ID, Status string
				Error      struct{ Message string }
			}
			Plan         []providerStep
			Explanation  string
			SummaryIndex int
			Error        struct{ Message string }
			WillRetry    bool
			TokenUsage   struct {
				Total              struct{ InputTokens, OutputTokens int64 }
				Last               struct{ TotalTokens int64 }
				ModelContextWindow int64
			}
		}
		if json.Unmarshal(p.Params, &v) != nil || v.ThreadID != session.NativeID || v.TurnID != "" && v.TurnID != turn.ID || v.Turn.ID != "" && v.Turn.ID != turn.ID {
			continue
		}
		if len(p.ID) > 0 {
			req, ok := c.pending(ctx, session.NativeID, turn.ID, p)
			c.deadline(ctx, time.Hour)
			if ok {
				req.request.nativeTurn = turn.ID
				run.add(req)
			} else if c.stdio != nil {
				// Do not guess an answer or leave an owned child blocked on an
				// unsupported native request. External clients remain in control.
				return out, errProviderAction
			}
			continue
		}
		switch p.Method {
		case "serverRequest/resolved":
			run.resolved(v.RequestID)
		case "turn/plan/updated":
			if v.TurnID == turn.ID && v.Plan != nil {
				b := providerSteps(v.Plan, v.Explanation)
				if b.Text == "" {
					if _, exists := stream.positions[digest(prefix+"\x00steps")]; !exists {
						continue
					}
					b.State = "removed"
				}
				publish(providerMsg(prefix+"\x00steps", "system", turn.StartedAt, b))
			}
		case "error":
			if v.TurnID == turn.ID {
				publish(providerFailure(prefix, turn.StartedAt, v.WillRetry, v.Error.Message))
			}
		case "item/agentMessage/delta", "item/plan/delta", "item/reasoning/summaryTextDelta", "item/commandExecution/outputDelta":
			if v.TurnID != turn.ID || !nativeInteractionID(v.ItemID) || v.Delta == "" {
				continue
			}
			entry := partial[v.ItemID]
			if entry == nil {
				if len(partial) >= workspaceTurnLimit {
					continue
				}
				entry = &workspaceCodexDelta{method: p.Method}
				partial[v.ItemID] = entry
			}
			if entry.method != p.Method {
				continue
			}
			entry.append(v.Delta, v.SummaryIndex)
			if time.Since(entry.last) >= 150*time.Millisecond {
				entry.last = time.Now()
				publish(entry.message(prefix+"/"+v.ItemID, turn.StartedAt))
			}
		case "item/started", "item/completed":
			msg, refs := codexWorkspaceMessage(session.NativeID, turn.ID, v.Item, turn.StartedAt)
			if p.Method == "item/completed" && msg.Role == "assistant" && session.onRequest != nil {
				if req, ok := codexFollowupRequest(session, turn.ID, v.Item); ok {
					session.onRequest(req)
				}
			}
			if p.Method == "item/completed" {
				var item struct {
					ID, Type         string
					AggregatedOutput *string
				}
				if json.Unmarshal(v.Item, &item) == nil {
					entry := partial[item.ID]
					delete(partial, item.ID)
					if entry != nil && item.Type == "commandExecution" && entry.method == "item/commandExecution/outputDelta" && item.AggregatedOutput == nil && len(msg.Blocks) != 0 {
						entry.fillOutput(&msg.Blocks[0])
					}
				}
			}
			if p.Method == "item/completed" && msg.Role == "assistant" && len(images) < 8 {
				images = append(images, refs...)
			}
			if len(msg.Blocks) > 0 && msg.Role != "user" {
				publish(msg)
			}
		case "thread/tokenUsage/updated":
			u := v.TokenUsage
			out.Session.Usage = &workspaceUsage{Input: u.Total.InputTokens, Output: u.Total.OutputTokens, Context: u.Last.TotalTokens, Limit: u.ModelContextWindow}
		case "turn/diff/updated":
			if v.TurnID == turn.ID {
				b := providerBody("diff", "turn_diff", v.Diff, providerPatchLimit)
				b.streaming = true
				if b.Text == "" {
					if _, exists := stream.positions[digest(prefix+"\x00diff")]; !exists {
						continue
					}
					b.State = "removed"
				}
				publish(providerMsg(prefix+"\x00diff", "tool", turn.StartedAt, b))
			}
		case "turn/completed":
			if v.Turn.ID != turn.ID {
				continue
			}
			out.Session.Updated = time.Now().Unix()
			out.Session.Revision = codexTurnRevision(session.Binding, turn.ID, v.Turn.Status)
			if codexSupportsHistory(c.version) {
				out.historyTurn = turn.ID
			}
			out.Session.State = "idle"
			out.Session.Actions = []string{"reply"}
			if v.Turn.Status == "failed" {
				publish(providerFailure(prefix, turn.StartedAt, false, v.Turn.Error.Message))
				return out, errors.New("turn_failed")
			}
			if v.Turn.Status == "interrupted" {
				out.Session.State, out.Session.Actions = "stopped", nil
				return out, errors.New("turn_interrupted")
			}
			if v.Turn.Status != "completed" {
				return out, errProviderUnknown
			}
			for _, ref := range images {
				if reading || c.remainingRead < workspaceCodexFrameLimit {
					break
				}
				if b, ok := c.image(ctx, session.NativeID, ref); ok {
					publish(providerMsg(session.NativeID+"/"+turn.ID+"/"+ref.ItemID, "assistant", turn.StartedAt, b))
				}
			}
			extras := workspaceCodexStoredItems(ctx, session)[turn.ID]
			for _, m := range extras.images {
				if !workspaceImageIncluded(out.Messages, m) {
					publish(m)
				}
			}
			out.Messages = trimWorkspaceTurn(extras.mergeTools(out.Messages))
			out.summarizeReply()
			out.nativeTurn = turn.ID
			out.State = "completed"
			return out, nil
		}
	}
}

func codexTurnRevision(binding, turn, state string) string {
	return digest(binding + "/" + turn + "/" + state)
}

// monitorCall shares the monitor's single reader. Preserve notifications and
// inbound server requests, including ones whose numeric ID equals our own.
// A successful write confirms neither admission nor the end of the turn.
func (c *workspaceCodex) monitorCall(ctx context.Context, method string, params, result any, events <-chan workspaceCodexPacket, next chan<- struct{}, reading *bool) error {
	if !c.current(ctx) {
		return errProviderChanged
	}
	c.next++
	id := strconv.Itoa(c.next)
	body, err := json.Marshal(map[string]any{"id": c.next, "method": method, "params": params})
	if err != nil {
		return errProviderInvalid
	}
	if c.write(1, body) != nil {
		return errProviderUnknown
	}
	timer := time.NewTimer(5 * time.Second)
	defer timer.Stop()
	for {
		if !*reading {
			next <- struct{}{}
			*reading = true
		}
		select {
		case <-ctx.Done():
			return errProviderUnknown
		case <-timer.C:
			return errProviderUnknown
		case packet, ok := <-events:
			*reading = false
			if !ok {
				return errProviderUnknown
			}
			if packet.Method != "" {
				c.events = append(c.events, packet)
				if len(c.events) >= 512 {
					return errProviderUnknown
				}
				continue
			}
			if string(packet.ID) != id {
				continue
			}
			if len(packet.Error) > 0 && string(packet.Error) != "null" {
				return errProviderChanged
			}
			if len(packet.Result) == 0 || string(packet.Result) == "null" ||
				result != nil && json.Unmarshal(packet.Result, result) != nil {
				return errProviderUnknown
			}
			return nil
		}
	}
}

// An item occupies one position throughout streaming. The completed item
// replaces previews, including when a proposed plan was revised in flight.
type workspaceCodexDelta struct {
	method string
	providerStreamBody
	summaryIndex int
	last         time.Time
}

func (d *workspaceCodexDelta) append(delta string, summaryIndex int) {
	if d.method == "item/reasoning/summaryTextDelta" && d.summaryIndex != summaryIndex {
		if d.bytes > 0 {
			delta = "\n\n" + delta
		}
		d.summaryIndex = summaryIndex
	}
	d.write(delta)
}

func (d *workspaceCodexDelta) message(key string, at int64) workspaceMessage {
	b := workspaceBlock{Kind: "markdown"}
	role := "system"
	switch d.method {
	case "item/commandExecution/outputDelta":
		role, b.Kind, b.Name, b.State = "tool", "tool", "commandExecution", "inProgress"
	case "item/agentMessage/delta":
		role = "assistant"
	case "item/plan/delta":
		b.Category = "plan"
	case "item/reasoning/summaryTextDelta":
		b.Category = "reasoning"
	default:
		return workspaceMessage{}
	}
	d.fillOutput(&b)
	if b.Kind != "tool" {
		b.Text = cleanTerminalText(b.Text)
	}
	return providerMsg(key, role, at, b)
}
