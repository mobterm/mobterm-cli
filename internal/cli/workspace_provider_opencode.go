package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

// The OpenCode CLI normally starts the account's background service. A list
// or history read must never do that. Query only its local conversation tables
// in read-only mode and never open the API key store or a remote endpoint.
func workspaceOpenCodeDB() string {
	root := workspaceProviderRoot("opencode")
	if root == "" {
		return ""
	}
	name := os.Getenv("OPENCODE_DB")
	if name == "" {
		name = "opencode.db"
	}
	if filepath.IsAbs(name) && filepath.Dir(name) == root && filepath.Clean(name) == name {
		name = filepath.Base(name)
	}
	if name == ":memory:" || filepath.Base(name) != name || !workspaceSafePath(name) || filepath.Ext(name) != ".db" {
		return ""
	}
	return workspaceSQLitePath(filepath.Join(root, name))
}

func workspaceSQLitePath(path string) string {
	if workspaceFileIdentity(path) == "" {
		return ""
	}
	for _, ext := range []string{"-shm", "-wal", "-journal"} {
		if _, err := os.Lstat(path + ext); !os.IsNotExist(err) && workspaceFileIdentity(path+ext) == "" {
			return ""
		}
	}
	return path
}

func queryWorkspaceOpenCode(ctx context.Context, path, sql string, out any) error {
	if path != workspaceOpenCodeDB() {
		return errProviderTarget
	}
	return queryWorkspaceSQLite(ctx, path, sql, out, false)
}

func queryWorkspaceSQLite(ctx context.Context, path, sql string, out any, immutable bool) error {
	id := workspaceFileIdentity(path)
	if id == "" || workspaceSQLitePath(path) == "" {
		return errProviderTarget
	}
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	uri := (&url.URL{Scheme: "file", Path: path, RawQuery: "mode=ro"}).String()
	argument := path
	if immutable {
		// A cleanly closed WAL database on macOS cannot be read with
		// -readonly when SQLite would need to create a shared memory file.
		uri += "&immutable=1"
		argument = uri
	}
	var cmd *exec.Cmd
	// Fixed system paths ensure a repository's executable or startup files
	// cannot run when a phone requests the list.
	if _, err := os.Stat("/usr/bin/sqlite3"); err == nil {
		cmd = exec.CommandContext(ctx, "/usr/bin/sqlite3", "-batch", "-bail", "-readonly", "-init", os.DevNull, "-json", argument)
		sql = "PRAGMA trusted_schema=OFF; PRAGMA query_only=ON;\n" + sql + ";\n"
	} else {
		// Minimal Linux installations frequently have the SQLite library but
		// no shell. Use the isolated stdlib reader under the same limits.
		const read = `import json,sqlite3,sys
c=sqlite3.connect(sys.argv[1],uri=True,timeout=1)
c.execute("PRAGMA trusted_schema=OFF")
c.execute("PRAGMA query_only=ON")
c.row_factory=sqlite3.Row
sys.stdout.write("[")
for i,row in enumerate(c.execute(sys.stdin.read())):
    if i: sys.stdout.write(",")
    json.dump(dict(row),sys.stdout,ensure_ascii=False)
sys.stdout.write("]")`
		cmd = exec.CommandContext(ctx, "/usr/bin/python3", "-IBS", "-c", read, uri)
	}
	cmd.Dir = "/"
	cmd.Env = []string{"PATH=/usr/bin:/bin", "HOME=/", "LANG=C.UTF-8"}
	cmd.Stdin = strings.NewReader(sql)
	b := &limitBuffer{limit: 32 << 20}
	cmd.Stdout = b
	cmd.WaitDelay = time.Second
	if cmd.Run() != nil || b.exceeded || workspaceFileIdentity(path) != id {
		return errProviderUnavailable
	}
	if b.Len() > 0 && json.Unmarshal(b.Bytes(), out) != nil {
		return errProviderUnavailable
	}
	return nil
}

func openCodeActivity(millis int64) *workspaceActivitySample {
	if millis <= 0 || millis > maxWorkspaceActivity/1_000 {
		return nil
	}
	return &workspaceActivitySample{Stamp: millis * int64(time.Millisecond)}
}

func (scan *workspaceProviderScan) discoverOpenCodeWorkspace(ctx context.Context) []workspaceSession {
	path := workspaceOpenCodeDB()
	if path == "" {
		scan.incomplete = true
		return nil
	}
	var records []struct {
		ID, Title, Directory               string
		Updated, Busy, Idle, Input, Output int64
		Cost                               float64
	}
	const v2 = `SELECT id, title, directory, time_updated AS updated, time_busy AS busy,
 time_idle AS idle, tokens_input AS input, tokens_output AS output, cost
 FROM session_v2 WHERE parent_id IS NULL AND time_archived IS NULL
 ORDER BY time_updated DESC LIMIT 256`
	const old = `SELECT id, title, directory, time_updated AS updated FROM session
 WHERE parent_id IS NULL AND time_archived IS NULL ORDER BY time_updated DESC LIMIT 256`
	modern := queryWorkspaceOpenCode(ctx, path, v2, &records) == nil
	if !modern && queryWorkspaceOpenCode(ctx, path, old, &records) != nil {
		scan.incomplete = true
		return nil
	}
	var rows []workspaceSession
	for _, record := range records {
		if !validConversationID("opencode", record.ID) || !filepath.IsAbs(record.Directory) || !sessionDirectoryValid(record.Directory) {
			continue
		}
		row := workspaceSession{Agent: "opencode", NativeID: record.ID, Storage: path, Directory: record.Directory, Source: "external", State: "stopped", Updated: record.Updated / 1000}
		if dir, ok := sessionDirectory(row.Directory); ok {
			row.Directory = dir
		}
		project := conversationWorkspace(row.Directory)
		row.Binding = workspaceProviderBinding(row, project)
		if row.Binding == "" {
			continue
		}
		row.sample = openCodeActivity(record.Updated)
		row.Title = providerTitle(record.Title, row.Directory)
		if record.Input+record.Output > 0 {
			row.Usage = &workspaceUsage{Input: record.Input, Output: record.Output, CostUSD: record.Cost}
		}
		if record.Busy > record.Idle {
			row.State = "working"
		} else if project != "" {
			row.Actions = []string{"resume"}
		}
		row.Revision = digest(fmt.Sprintf("%s/%d/%d/%d", row.Binding, record.Updated, record.Busy, record.Idle))
		rows = append(rows, row)
	}
	if scan.agent == "opencode" && len(rows) > 0 {
		openCodeDirectoryPreviews(ctx, path, modern, rows)
	}
	return rows
}

// Fetch one text excerpt for each recent root in one read-only query.
// A schema without the optional message tables still supplies its directory.
// Verify each row against the exact project, update and database identity
// observed by discovery before including any text.
func openCodeDirectoryPreviews(ctx context.Context, path string, modern bool, rows []workspaceSession) {
	const v2 = `WITH recent AS (
 SELECT id,directory,time_updated FROM session_v2 WHERE parent_id IS NULL AND time_archived IS NULL
 ORDER BY time_updated DESC LIMIT 256
), candidates AS (
 SELECT s.id,s.directory,s.time_updated AS updated,m.type AS role,m.time_created AS created,
 CASE WHEN m.type='user' THEN m.data ELSE p.data END AS part
 FROM recent s JOIN session_message m ON m.session_id=s.id AND m.id=(
  SELECT id FROM session_message WHERE session_id=s.id AND type IN ('assistant','user') ORDER BY seq DESC LIMIT 1)
 LEFT JOIN session_part p ON m.type='assistant' AND p.session_id=s.id AND p.message_id=m.id AND p.ordinal=(
  SELECT ordinal FROM session_part WHERE session_id=s.id AND message_id=m.id AND type='text' ORDER BY ordinal DESC LIMIT 1)
) `
	const old = `WITH recent AS (
 SELECT id,directory,time_updated FROM session WHERE parent_id IS NULL AND time_archived IS NULL
 ORDER BY time_updated DESC LIMIT 256
), candidates AS (
 SELECT s.id,s.directory,s.time_updated AS updated,json_extract(m.data,'$.role') AS role,m.time_created AS created,p.data AS part
 FROM recent s JOIN message m ON m.session_id=s.id AND m.id=(
  SELECT id FROM message WHERE session_id=s.id AND json_extract(data,'$.role') IN ('assistant','user') ORDER BY time_created DESC,id DESC LIMIT 1)
 JOIN part p ON p.session_id=s.id AND p.message_id=m.id AND p.id=(
  SELECT id FROM part WHERE session_id=s.id AND message_id=m.id AND json_extract(data,'$.type')='text' ORDER BY time_created DESC,id DESC LIMIT 1)
) `
	const prose = `SELECT id,directory,updated,role,created,substr(json_extract(part,'$.text'),1,2048) AS text
 FROM candidates WHERE json_type(part,'$.text')='text'
 AND coalesce(json_extract(part,'$.sessionID'),id)=id
 AND coalesce(json_extract(part,'$.type'),'text')='text'
 AND NOT coalesce(json_extract(part,'$.ignored'),0) AND NOT coalesce(json_extract(part,'$.synthetic'),0)
 LIMIT 256`
	query := old
	if modern {
		query = v2
	}
	var previews []struct {
		ID, Directory, Role, Text string
		Updated, Created          int64
	}
	probe, stop := context.WithTimeout(ctx, 200*time.Millisecond)
	defer stop()
	if queryWorkspaceOpenCode(probe, path, query+prose, &previews) != nil {
		return
	}
	byID := make(map[string]*workspaceSession, len(rows))
	for i := range rows {
		byID[rows[i].NativeID] = &rows[i]
	}
	for _, item := range previews {
		w := byID[item.ID]
		if w == nil || w.Directory != item.Directory || w.sample == nil || w.sample.Stamp != item.Updated*int64(time.Millisecond) ||
			!workspaceBindingMatches(*w, conversationWorkspace(w.Directory)) {
			continue
		}
		w.setPreview(workspacePreview{cleanMessageSummary(item.Text), item.Role, item.Created / 1000})
	}
}

type workspaceOpenPart struct {
	ID, SessionID, Type, Name, Tool, Text, URL string
	Synthetic, Ignored                         bool
	State                                      struct {
		Status                                        string
		Input, Output, Error, Content, Metadata, Time json.RawMessage
	}
	Tokens struct{ Input, Output, Total int64 }
	Cost   float64
}

func workspaceOpenBlock(role string, p workspaceOpenPart) []workspaceBlock {
	if p.Synthetic || p.Ignored {
		return nil
	}
	switch p.Type {
	case "text":
		if p.Text != "" {
			return []workspaceBlock{providerTextBlock(role, p.Text)}
		}
	case "tool":
		name := p.Name
		if name == "" {
			name = p.Tool
		}
		content, media := workspaceConversationContent(p.State.Content)
		output := workspaceToolValue(p.State.Output)
		if output == "" {
			output = workspaceToolValue(p.State.Error)
		}
		if output == "" {
			output = content
		}
		tool := workspaceBlock{Kind: "tool", Name: providerText(name, 128), State: providerText(p.State.Status, 64),
			ToolInput: workspaceToolValue(p.State.Input), Text: output}
		if role == "tool" || role == "assistant" {
			tool.openCodeTask(p.SessionID, p.State.Metadata, 0)
			tool.commandDetails(p.State.Metadata)
			var interval struct{ Start, End int64 }
			if json.Unmarshal(p.State.Time, &interval) == nil && interval.Start > 0 && interval.End >= interval.Start {
				duration := interval.End - interval.Start
				tool.DurationMS = &duration
			}
		}
		return append([]workspaceBlock{tool}, media...)
	case "file", "image", "audio", "video":
		if b, ok := (workspaceInlineMedia{Type: p.Type, URL: p.URL}).media(); ok {
			return []workspaceBlock{b}
		}
	}
	return nil
}

func readOpenCodeWorkspace(ctx context.Context, session workspaceSession) ([]workspaceMessage, error) {
	if !validConversationID("opencode", session.NativeID) || session.Storage != workspaceOpenCodeDB() || !workspaceBindingMatches(session, conversationWorkspace(session.Directory)) {
		return nil, errProviderTarget
	}
	// One database holds multiple projects. Verify the root and project in
	// the same read-only snapshot as the messages. Only the validated
	// ses_[a-zA-Z0-9_-]+ ID is interpolated into these queries.
	const v2 = `SELECT s.directory AS directory,s.time_updated AS updated,m.id AS id,m.type AS role,m.time_created AS created,
 CASE WHEN m.type='user' THEN m.data ELSE p.data END AS part
 FROM session_message m JOIN session_v2 s ON s.id=m.session_id
 LEFT JOIN session_part p ON m.id=p.message_id AND m.session_id=p.session_id
 WHERE m.session_id='%s' AND s.parent_id IS NULL AND s.time_archived IS NULL
 AND (m.type='user' OR (m.type='assistant' AND p.type IN ('text','tool','image','file')))
 ORDER BY m.seq DESC,p.ordinal DESC LIMIT 2048`
	const old = `SELECT s.directory AS directory,s.time_updated AS updated,m.id AS id,json_extract(m.data,'$.role') AS role,m.time_created AS created,p.data AS part
 FROM message m JOIN session s ON s.id=m.session_id
 JOIN part p ON m.id=p.message_id AND m.session_id=p.session_id
 WHERE m.session_id='%s' AND s.parent_id IS NULL AND s.time_archived IS NULL
 AND json_extract(p.data,'$.type') IN ('text','tool','image','file')
 ORDER BY m.time_created DESC,m.id DESC,p.time_created DESC,p.id DESC LIMIT 2048`
	var records []struct {
		ID, Role, Part, Directory string
		Created, Updated          int64
	}
	modern := queryWorkspaceOpenCode(ctx, session.Storage, fmt.Sprintf(v2, session.NativeID), &records) == nil
	if !modern && queryWorkspaceOpenCode(ctx, session.Storage, fmt.Sprintf(old, session.NativeID), &records) != nil {
		return nil, errProviderUnavailable
	}
	var directory string
	if len(records) > 0 {
		directory = records[0].Directory
		if directory != session.Directory {
			if resolved, ok := sessionDirectory(directory); !filepath.IsAbs(directory) || !ok || resolved != session.Directory {
				return nil, errProviderChanged
			}
		}
	}
	slices.Reverse(records)
	var out []workspaceMessage
	for _, row := range records {
		if row.Directory != directory {
			return nil, errProviderChanged
		}
		if row.Role != "user" && row.Role != "assistant" || row.ID == "" {
			continue
		}
		var p workspaceOpenPart
		if json.Unmarshal([]byte(row.Part), &p) != nil {
			continue
		}
		if modern && row.Role == "user" {
			p.Type = "text"
		}
		if p.SessionID != "" && p.SessionID != session.NativeID {
			continue
		}
		p.SessionID = session.NativeID
		blocks := workspaceOpenBlock(row.Role, p)
		if len(blocks) == 0 {
			continue
		}
		msg := providerMsg(session.NativeID+"/"+row.ID, row.Role, row.Created/1000, blocks...)
		if n := len(out); n > 0 && out[n-1].ID == msg.ID && out[n-1].Role == msg.Role {
			out[n-1].Blocks = append(out[n-1].Blocks, blocks...)
		} else {
			out = append(out, msg)
		}
	}
	if session.sample != nil && session.sample.Stamp == 0 && len(records) > 0 {
		if s := openCodeActivity(records[0].Updated); s != nil {
			*session.sample = *s
		}
	}
	if len(records) < 2048 {
		session.captureFirstPrompt(out)
	}
	return out, nil
}
