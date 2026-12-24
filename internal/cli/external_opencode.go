package cli

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/url"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// The shared server has a volatile event stream. Keep a bounded set of
// executions witnessed on this server for recovery. Never infer activity
// by scanning a shared history database: private ACP processes write it too.
type openCodeObserver struct {
	emit    func(externalEvent)
	owner   string
	running map[string]openCodeRoot
}

type openCodeLocation struct{ Directory string }
type openCodeRoot struct {
	ID, ParentID, Outcome string
	Location              openCodeLocation
	Time                  struct{ Busy, Idle, Archived int64 }
}

type openCodeRequest struct{ SessionID, ID string }
type openCodePacket struct {
	Type, ID string
	Created  int64
	Location openCodeLocation
	Data     struct {
		openCodeRequest
		RequestID string
		Form      openCodeRequest
	}
	Durable struct {
		AggregateID string
		Version     int
		Seq         *int64
	}
}

var openCodeEventPath = func() string {
	q := url.Values{}
	for _, typ := range []string{"session.execution.started", "session.execution.succeeded", "session.execution.failed", "session.execution.interrupted", "permission.asked", "permission.replied", "form.created", "form.replied", "form.cancelled"} {
		q.Add("types", typ)
	}
	return "/api/event?" + q.Encode()
}()

func observeOpenCode(ctx context.Context, _ Store, emit func(externalEvent)) {
	observer := openCodeObserver{emit: emit}
	for ctx.Err() == nil {
		observer.watch(ctx)
		select {
		case <-ctx.Done():
			return
		case <-time.After(3 * time.Second):
		}
	}
}

func (o *openCodeObserver) watch(ctx context.Context) {
	life, closeStream := context.WithCancel(ctx)
	defer closeStream()
	c := openCodeConnect(life)
	if c == nil {
		return
	}
	defer c.client.CloseIdleConnections()
	body, err := c.get(life, openCodeEventPath, "text/event-stream")
	if err != nil {
		return
	}
	defer body.Close()
	// A replacement may leave the original TCP connection open. Release
	// this stream even when there is no traffic.
	done := make(chan struct{})
	defer func() { closeStream(); <-done }()
	go func() {
		defer close(done)
		t := time.NewTicker(15 * time.Second)
		defer t.Stop()
		for {
			select {
			case <-life.Done():
				return
			case <-t.C:
				if !c.current() {
					closeStream()
					return
				}
			}
		}
	}()
	ready := false
	// A stalled HTTP connection need not produce EOF. The server sends a
	// comment every 15 seconds, even when the client requested no matching events.
	timeout := time.AfterFunc(time.Minute, closeStream)
	defer timeout.Stop()
	readOpenCodeSSE(body, timeout, func(p openCodePacket) bool {
		if !ready {
			if p.Type != "server.connected" {
				return false
			}
			ready = true
			return o.resume(c)
		}
		if !c.current() {
			return false
		}
		o.accept(c, p)
		return life.Err() == nil
	})
}

// Only parse complete SSE records. Drop the connection on an oversized
// frame instead of consuming an unbounded event or a partial JSON body.
func readOpenCodeSSE(body io.Reader, timeout *time.Timer, receive func(openCodePacket) bool) {
	const limit = 1 << 20
	scan := bufio.NewScanner(body)
	scan.Buffer(make([]byte, 8192), limit)
	var data []byte
	for scan.Scan() {
		if timeout != nil {
			timeout.Reset(time.Minute)
		}
		line := scan.Bytes()
		if len(line) == 0 {
			if len(data) != 0 {
				var packet openCodePacket
				if json.Unmarshal(data, &packet) == nil && !receive(packet) {
					return
				}
				data = data[:0]
			}
		} else if v, ok := bytes.CutPrefix(line, []byte("data:")); ok {
			if len(data)+len(v)+1 > limit {
				return
			}
			data = append(data, v...)
			data = append(data, '\n')
		}
	}
}

func (c *openCodeService) root(ctx context.Context, id string) (openCodeRoot, bool) {
	var response struct{ Data openCodeRoot }
	if !validConversationID("opencode", id) || !c.read(ctx, "/api/session/"+id, &response) {
		return openCodeRoot{}, false
	}
	r := response.Data
	dir := r.Location.Directory
	return r, r.ID == id && r.ParentID == "" && r.Time.Archived == 0 && filepath.IsAbs(dir) && sessionDirectoryValid(dir)
}

func (r openCodeRoot) event(c *openCodeService, state, id string, at int64) externalEvent {
	return externalEvent{Agent: "opencode", Session: r.ID, Storage: c.storage, State: state, EventID: id,
		Run: digest(r.ID + "\x00" + strconv.FormatInt(r.Time.Busy, 10)), At: at / 1000}
}

func (o *openCodeObserver) remember(r openCodeRoot) {
	if _, ok := o.running[r.ID]; ok || len(o.running) < 256 {
		o.running[r.ID] = r
	}
}

func (o *openCodeObserver) resume(c *openCodeService) bool {
	ctx, cancel := context.WithTimeout(c.ctx, 10*time.Second)
	defer cancel()
	var active struct {
		Data map[string]struct{ Type string }
	}
	if !c.read(ctx, "/api/session/active", &active) || active.Data == nil || len(active.Data) > 256 {
		return false
	}
	owner := digest(c.birth + "\x00" + c.record.ID + "\x00" + c.fileID)
	if owner == o.owner {
		for id, before := range o.running {
			if _, ok := active.Data[id]; ok || before.Time.Busy <= 0 {
				continue
			}
			now, ok := c.root(ctx, id)
			if ok && now.Location == before.Location && now.Time.Busy == before.Time.Busy && now.Time.Idle >= now.Time.Busy {
				o.complete(ctx, c, now, "", "")
			}
		}
	}
	o.owner = owner
	o.running = make(map[string]openCodeRoot)
	for id, status := range active.Data {
		if status.Type != "running" {
			continue
		}
		r, ok := c.root(ctx, id)
		if !ok {
			continue
		}
		o.remember(r)
		for _, state := range []string{"waiting_approval", "waiting_input"} {
			o.pending(ctx, c, r, state, "", "", time.Now().UnixMilli())
		}
	}
	// A bounded catch-up can time out on a heavily loaded server. Keep
	// consuming new events instead of reconnecting into the same backlog.
	return c.current()
}

// Idle has the same native identifier as the corresponding durable
// execution event, with the msg_ prefix instead of evt_. On a reconnect
// this gives the original TUI event ID without reading assistant content.
func (o *openCodeObserver) complete(ctx context.Context, c *openCodeService, r openCodeRoot, event, outcome string) {
	state := map[string]string{"succeeded": "turn_completed", "failed": "failed", "interrupted": "interrupted"}[r.Outcome]
	if state == "" || outcome != "" && outcome != r.Outcome || r.Time.Idle <= 0 || r.Time.Busy > r.Time.Idle {
		return
	}
	var reply struct {
		Data []struct {
			ID, Type, Outcome string
			Time              struct{ Created int64 }
		}
	}
	// Early V2 releases had no busy field and rejected the idle filter.
	// Require the latest row itself to be the expected marker in that case.
	query := "limit=1&order=desc"
	if r.Time.Busy > 0 {
		query += "&type=idle"
	}
	if !c.read(ctx, "/api/session/"+r.ID+"/message?"+query, &reply) || len(reply.Data) != 1 {
		return
	}
	m := reply.Data[0]
	suffix, ok := strings.CutPrefix(m.ID, "msg_")
	id := "evt_" + suffix
	now := time.Now().UnixMilli()
	if !ok || suffix == "" || !validHostTurn(id) || m.Type != "idle" || m.Outcome != r.Outcome || event != "" && event != id ||
		m.Time.Created < r.Time.Busy || m.Time.Created > r.Time.Idle || m.Time.Created < now-3600000 || m.Time.Created > now+5000 {
		return
	}
	delete(o.running, r.ID)
	o.emit(r.event(c, state, id, m.Time.Created))
}

func (c *openCodeService) requests(ctx context.Context, r openCodeRoot, state string) []openCodeRequest {
	path := "/api/session/" + r.ID
	if state == "waiting_approval" {
		path += "/permission"
	} else {
		path += "/form"
	}
	var pending struct {
		Data []openCodeRequest
	}
	if !c.read(ctx, path, &pending) || len(pending.Data) > 256 {
		return nil
	}
	return pending.Data
}

func (o *openCodeObserver) pending(ctx context.Context, c *openCodeService, r openCodeRoot, state, event, request string, at int64) {
	for _, p := range c.requests(ctx, r, state) {
		if p.SessionID != r.ID || !validHostTurn(p.ID) || request != "" && p.ID != request {
			continue
		}
		e := r.event(c, state, event, at)
		e.RequestID = p.ID
		e.Live = func(check context.Context) bool {
			current, ok := c.root(check, r.ID)
			if !ok || current.Location != r.Location || current.Time.Busy != r.Time.Busy {
				return false
			}
			for _, now := range c.requests(check, current, state) {
				if now == p {
					return true
				}
			}
			return false
		}
		o.emit(e)
	}
}

func (o *openCodeObserver) accept(c *openCodeService, p openCodePacket) {
	id, req := p.Data.SessionID, p.Data.ID
	if p.Type == "form.created" {
		id, req = p.Data.Form.SessionID, p.Data.Form.ID
	}
	if p.Type == "permission.replied" {
		req = p.Data.RequestID
	}
	if !strings.HasPrefix(p.ID, "evt_") || !validHostTurn(p.ID) || !validConversationID("opencode", id) {
		return
	}
	now := time.Now().UnixMilli()
	if p.Created > now+5000 || p.Created < now-3600000 {
		return
	}
	outcome, execution := strings.CutPrefix(p.Type, "session.execution.")
	if execution {
		if p.Durable.AggregateID != id || p.Durable.Seq == nil || *p.Durable.Seq < 0 || p.Durable.Version != 1 {
			return
		}
	} else if !validHostTurn(req) {
		return
	}
	ctx, cancel := context.WithTimeout(c.ctx, 6*time.Second)
	defer cancel()
	r, ok := c.root(ctx, id)
	if !ok || p.Location.Directory != "" && p.Location != r.Location || p.Created < r.Time.Busy {
		return
	}
	switch p.Type {
	case "session.execution.started":
		if r.Time.Busy != 0 && r.Time.Busy != p.Created {
			return
		}
		o.remember(r)
		o.emit(r.event(c, "running", p.ID, p.Created))
	case "session.execution.succeeded", "session.execution.failed", "session.execution.interrupted":
		o.complete(ctx, c, r, p.ID, outcome)
	case "permission.asked", "form.created":
		state := "waiting_input"
		if p.Type == "permission.asked" {
			state = "waiting_approval"
		}
		o.pending(ctx, c, r, state, p.ID, req, p.Created)
	case "permission.replied", "form.replied", "form.cancelled":
		e := r.event(c, "running", p.ID, p.Created)
		e.RequestID = req
		o.emit(e)
	}
}
