package cli

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"time"
)

func workspaceUsesACP(agent string) bool {
	return agent == "opencode" || agent == "antigravity" || agent == "omp"
}

// Each provider starts a private ACP service. Keep its stdio connection between
// turns of one Pair's session. Never probe a shared HTTP port or look for
// server credentials, and never send ACP input to another user's TUI.
type workspaceACP struct {
	service                               *agentSessionService
	identity, native, agent               string
	send                                  io.WriteCloser
	events                                chan []byte
	dead                                  chan struct{}
	cancel                                context.CancelFunc
	initialized                           bool
	resume                                bool
	inputImage, inputAudio, inputResource bool
	stopOnce                              sync.Once
	config                                workspaceACPConfig
}

type workspaceACPLease struct {
	client  *workspaceACP
	created time.Time
	timer   *time.Timer
	stop    func() bool
}

var idleWorkspaceACP = struct {
	sync.Mutex
	clients map[string]*workspaceACPLease
}{clients: make(map[string]*workspaceACPLease)}

func (c *workspaceACP) close() {
	c.stopOnce.Do(func() {
		_ = c.send.Close()
		// Closing stdin gives the private server time to release the
		// session and SQLite handles before the hard deadline.
		go func() {
			select {
			case <-c.dead:
			case <-time.After(2 * time.Second):
			}
			c.cancel()
		}()
	})
}

func takeWorkspaceACP(id string, expected *workspaceACPLease) *workspaceACP {
	idleWorkspaceACP.Lock()
	defer idleWorkspaceACP.Unlock()
	lease := idleWorkspaceACP.clients[id]
	if lease == nil || expected != nil && expected != lease {
		return nil
	}
	delete(idleWorkspaceACP.clients, id)
	lease.timer.Stop()
	lease.stop()
	return lease.client
}

func closeWorkspaceACP(session workspaceSession) {
	if c := takeWorkspaceACP(session.ID, nil); c != nil {
		c.close()
	}
}

func (c *workspaceACP) park(session workspaceSession) {
	if c.service == nil || c.service.ctx == nil || c.service.ctx.Err() != nil || c.native == "" || c.native != session.NativeID {
		c.close()
		return
	}
	id := session.ID
	closeWorkspaceACP(session)
	lease := &workspaceACPLease{client: c, created: time.Now()}
	release := func() {
		if retired := takeWorkspaceACP(id, lease); retired != nil {
			retired.close()
		}
	}
	idleWorkspaceACP.Lock()
	if len(idleWorkspaceACP.clients) >= 8 {
		var oldest string
		for k, v := range idleWorkspaceACP.clients {
			if oldest == "" || v.created.Before(idleWorkspaceACP.clients[oldest].created) {
				oldest = k
			}
		}
		old := idleWorkspaceACP.clients[oldest]
		delete(idleWorkspaceACP.clients, oldest)
		old.timer.Stop()
		old.stop()
		old.client.close()
	}
	lease.timer = time.AfterFunc(90*time.Second, release)
	lease.stop = context.AfterFunc(c.service.ctx, release)
	idleWorkspaceACP.clients[id] = lease
	idleWorkspaceACP.Unlock()
}

func openWorkspaceACP(ctx context.Context, s Store, w workspaceSession, q workspaceRequestFrame) (*workspaceACP, error) {
	srv, _ := ctx.Value(sessionServiceKey{}).(*agentSessionService)
	project := conversationWorkspace(w.Directory)
	var generation string
	if g, ok := ctx.Value(runtimeBusinessContextKey{}).(*runtimeBusinessGate); ok {
		e := g.Envelope
		generation = runtimeWatchHash([]any{e.RuntimeID, e.CredentialGeneration, e.GrantGeneration, e.RunEpoch, e.StopGeneration, accessBinding(g.Pair)})
	}
	var ompRoot string
	if w.Agent == "omp" {
		var err error
		ompRoot, err = ompSessionsDirectory()
		if err != nil {
			return nil, errProviderUnavailable
		}
	}
	identity := runtimeWatchHash([]any{ompRoot, s.Dir, q.Pair, q.Installation, q.Origin, generation, w.Agent, w.Directory, project, os.Getenv("HOME"), os.Getenv("XDG_DATA_HOME"), os.Getenv("OPENCODE_CONFIG_DIR"), os.Getenv("OPENCODE_DB")})
	if c := takeWorkspaceACP(w.ID, nil); c != nil {
		if c.identity == identity && c.service == srv && w.NativeID != "" && c.native == w.NativeID && c.idle() {
			return c, nil
		}
		c.close()
	}
	launcher, ok := conversationLauncher(ctx, w.Agent)
	if !ok {
		return nil, errProviderUnavailable
	}
	owner := ctx
	if srv != nil && srv.ctx != nil {
		owner = srv.ctx
	}
	life, cancel := context.WithCancel(owner)
	args := append(launcher.args, "acp")
	if w.Agent == "omp" {
		// OMP otherwise defaults to yolo and discovers the TUI extension.
		args = append(args, "--approval-mode", "always-ask", "--no-extensions")
	}
	cmd := exec.CommandContext(life, launcher.executable, args...)
	cmd.Env = workspaceCLIEnvironment(s, w, launcher)
	cmd.Dir = w.Directory
	cmd.WaitDelay = time.Second
	stdin, err := cmd.StdinPipe()
	if err != nil {
		cancel()
		return nil, errProviderUnavailable
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		cancel()
		stdin.Close()
		return nil, errProviderUnavailable
	}
	if err = workspaceBeforePrompt(ctx); err == nil && cmd.Start() != nil {
		err = errProviderUnavailable
	}
	if err != nil {
		cancel()
		stdin.Close()
		stdout.Close()
		return nil, err
	}
	c := &workspaceACP{service: srv, identity: identity, agent: w.Agent, send: stdin, events: make(chan []byte, 4), dead: make(chan struct{}), cancel: cancel}
	go func() {
		defer close(c.dead)
		defer close(c.events)
		defer cmd.Wait()
		defer cancel()
		scan := bufio.NewScanner(stdout)
		scan.Buffer(make([]byte, 64<<10), workspaceCodexFrameLimit)
		for scan.Scan() {
			if len(bytes.TrimSpace(scan.Bytes())) == 0 {
				continue
			}
			select {
			case c.events <- bytes.Clone(scan.Bytes()):
			case <-life.Done():
				return
			}
		}
	}()
	return c, nil
}

// A child session may still ask for permission after the parent prompt
// ends. Never attach that stale request to the next user operation.
func (c *workspaceACP) idle() bool {
	for range 32 {
		select {
		case <-c.dead:
			return false
		case raw, ok := <-c.events:
			var packet struct {
				Method string
				ID     json.RawMessage
				Params struct {
					SessionID string
					Update    struct {
						SessionUpdate string
						ConfigOptions []workspaceACPConfigOption
					}
				}
			}
			if !ok || json.Unmarshal(raw, &packet) != nil || len(packet.ID) != 0 {
				return false
			}
			if c.agent == "opencode" && packet.Method == openChildMethod {
				continue
			}
			if packet.Method != "session/update" {
				return false
			}
			if packet.Params.SessionID == c.native && packet.Params.Update.SessionUpdate == "config_option_update" {
				c.config = readWorkspaceACPConfig(c.agent, packet.Params.Update.ConfigOptions)
			}
		default:
			return true
		}
	}
	return false
}

func workspaceCLIEnvironment(s Store, w workspaceSession, launcher agentLaunch) []string {
	env := append(runtimeEnvironment(s), "PATH="+launcher.path, "PWD="+w.Directory, "NO_COLOR=1")
	if w.Agent == "omp" {
		env = append(env, "MOBTERM_MANAGED_AGENT=omp")
	}
	if w.Agent == "antigravity" {
		env = append(env, "MOBTERM_MANAGED_AGENT=antigravity", "AGY_CLI_DISABLE_AUTO_UPDATE=true")
	}
	if w.Agent == "opencode" {
		if path := os.Getenv("XDG_DATA_HOME"); filepath.IsAbs(path) {
			env = append(env, "XDG_DATA_HOME="+path)
		}
		if path := workspaceOpenCodeDB(); path != "" {
			env = append(env, "OPENCODE_DB="+path)
		}
	}
	return env
}

func (c *workspaceACP) write(ctx context.Context, msg any) error {
	body, err := json.Marshal(msg)
	if err != nil || len(body) > 32<<20 {
		return errProviderInvalid
	}
	if err := workspaceBeforePrompt(ctx); err != nil {
		return err
	}
	wake := context.AfterFunc(ctx, c.cancel)
	defer wake()
	if _, err = c.send.Write(append(body, '\n')); err != nil {
		return errProviderUnknown
	}
	return nil
}

func (c *workspaceACP) call(ctx context.Context, method string, params any, turn *workspaceACPTurn) (json.RawMessage, error) {
	id := newRuntimeUUID()
	if err := c.write(ctx, map[string]any{"jsonrpc": "2.0", "id": id, "method": method, "params": params}); err != nil {
		return nil, err
	}
	if method == "session/prompt" {
		workspacePromptSubmitted(ctx)
	}
	var controls <-chan workspaceDelivery
	if turn != nil {
		controls = turn.run.deliver
	}
	var stopped <-chan time.Time
	total := 0
	for {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-stopped:
			// An unacknowledged cancellation must not admit a replacement turn.
			return nil, errProviderUnknown
		case d := <-controls:
			if d.frame.Pair != turn.pair {
				d.done <- errProviderChanged
				continue
			}
			if d.frame.Action == "interrupt" {
				err := c.write(d.ctx, map[string]any{"jsonrpc": "2.0", "method": "session/cancel", "params": map[string]string{"sessionId": c.native}})
				d.done <- err
				if err == nil {
					stopped = time.After(4 * time.Second)
					controls = nil
				}
				continue
			}
			if err := workspaceBeforeNative(d.ctx); err != nil {
				d.done <- err
				continue
			}
			v, err := turn.run.take(d.frame)
			if err == nil {
				err = c.write(d.ctx, v)
			}
			d.done <- err
			if errors.Is(err, errProviderUnknown) {
				return nil, err
			}
		case raw, ok := <-c.events:
			total += len(raw)
			if !ok || total > 64<<20 {
				return nil, errProviderUnknown
			}
			var packet struct {
				JSONRPC, Method           string
				ID, Params, Result, Error json.RawMessage
			}
			if json.Unmarshal(raw, &packet) != nil || packet.JSONRPC != "2.0" {
				return nil, errProviderUnknown
			}
			if packet.Method == "" {
				var rid string
				if json.Unmarshal(packet.ID, &rid) != nil || rid != id {
					return nil, errProviderUnknown
				}
				if len(packet.Error) > 0 {
					if turn != nil && method == "session/prompt" {
						var detail struct{ Message string }
						if json.Unmarshal(packet.Error, &detail) == nil {
							turn.flush()
							turn.publish(providerFailure(turn.operation, 0, false, detail.Message))
						}
					}
					return nil, c.callError(method, params, packet.Error)
				}
				if len(packet.Result) == 0 {
					return nil, errProviderUnknown
				}
				return packet.Result, nil
			}
			if packet.Method == openChildMethod && len(packet.ID) == 0 && turn != nil && c.agent == "opencode" {
				var child openChildUpdate
				if json.Unmarshal(packet.Params, &child) == nil {
					turn.openChild(child)
				}
				continue
			}
			if packet.Method == "session/update" && len(packet.ID) == 0 {
				// session/load replays the saved conversation before returning.
				if turn != nil {
					if err := turn.update(packet.Params); err != nil {
						return nil, err
					}
				}
				continue
			}
			if packet.Method == "$/cancel_request" && len(packet.ID) == 0 && turn != nil {
				var req struct{ ID json.RawMessage }
				if json.Unmarshal(packet.Params, &req) == nil {
					turn.run.resolved(req.ID)
				}
				continue
			}
			if len(packet.ID) == 0 {
				continue
			}
			if turn == nil || stopped != nil || !uniqueJSONKeys(raw) {
				return nil, errProviderAction
			}
			if err := turn.request(packet.ID, packet.Method, packet.Params); err != nil {
				return nil, err
			}
		}
	}
}

func (c *workspaceACP) callError(method string, params any, raw json.RawMessage) error {
	var failure struct {
		Code int
		Data json.RawMessage
	}
	if (c.agent == "antigravity" || c.agent == "omp") && json.Unmarshal(raw, &failure) == nil {
		switch failure.Code {
		case -32000:
			return errProviderUnavailable
		case -32002:
			return errProviderChanged
		case -32003:
			if c.agent == "omp" {
				return errors.New("session_busy")
			}
		case -32603:
			// OMP wraps a missing saved session in a transport error.
			if c.agent == "omp" && (method == "session/resume" || method == "session/load") {
				var data struct{ Details string }
				args, _ := params.(map[string]any)
				id, _ := args["sessionId"].(string)
				if id != "" && json.Unmarshal(failure.Data, &data) == nil && data.Details == "ACP session not found: "+id {
					return errProviderChanged
				}
			}
		}
	}
	return errors.New("turn_failed")
}

func (c *workspaceACP) init(ctx context.Context) error {
	if c.initialized {
		return nil
	}
	caps := map[string]any{"elicitation": map[string]any{"form": map[string]any{}}}
	if c.agent == "opencode" {
		caps["_meta"] = map[string]bool{"opencode/child-session-updates": true}
	}
	init, err := c.call(ctx, "initialize", map[string]any{"protocolVersion": 1, "clientCapabilities": caps}, nil)
	if err != nil {
		return err
	}
	var ack struct {
		ProtocolVersion   int
		AgentCapabilities struct {
			LoadSession         bool
			SessionCapabilities struct{ Resume *struct{} }
			PromptCapabilities  struct{ Image, Audio, EmbeddedContext bool }
		}
	}
	if json.Unmarshal(init, &ack) != nil || ack.ProtocolVersion != 1 || !ack.AgentCapabilities.LoadSession {
		return errProviderUnavailable
	}
	c.initialized, c.resume = true, ack.AgentCapabilities.SessionCapabilities.Resume != nil
	c.inputImage = ack.AgentCapabilities.PromptCapabilities.Image
	c.inputAudio = ack.AgentCapabilities.PromptCapabilities.Audio
	c.inputResource = ack.AgentCapabilities.PromptCapabilities.EmbeddedContext
	return nil
}

func (c *workspaceACP) attach(ctx context.Context, w *workspaceSession, model string) error {
	switching := w.NativeID != "" && model != "" && model != w.Model
	if c.native == "" {
		method := "session/new"
		params := map[string]any{"cwd": w.Directory, "mcpServers": []any{}}
		if w.NativeID != "" {
			method = "session/load"
			if c.resume {
				method = "session/resume"
			}
			params["sessionId"] = w.NativeID
		}
		result, err := c.call(ctx, method, params, nil)
		if err != nil {
			return err
		}
		var data struct {
			SessionID     string
			ConfigOptions []workspaceACPConfigOption
		}
		if json.Unmarshal(result, &data) != nil {
			return errProviderUnknown
		}
		if method == "session/new" {
			if !validConversationID(w.Agent, data.SessionID) {
				return errProviderUnknown
			}
			w.NativeID = data.SessionID
			if w.onBind != nil {
				w.onBind(*w)
			}
		} else if data.SessionID != "" && data.SessionID != w.NativeID {
			return errProviderChanged
		}
		c.native = w.NativeID
		c.config = readWorkspaceACPConfig(c.agent, data.ConfigOptions)
	}
	var options workspaceModelOptions
	if w.Options != nil {
		options = *w.Options
	}
	// An explicit model change replaces the old planning choice. Leave
	// a new session's native default and an unchanged model alone.
	if switching && options.Mode == "" && c.config.mode == "plan" {
		options.Mode = "default"
	}
	err := c.configure(ctx, model, options)
	c.config.publish(w)
	return err
}
