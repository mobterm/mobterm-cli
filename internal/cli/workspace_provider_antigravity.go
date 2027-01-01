package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"
)

// session/load can import a conversation and run project hooks. Only inspect
// local CLI records here. A transcript alone names no project, and a summary
// alone contains neither a safe message stream nor proof of terminal ownership.
func (scan *workspaceProviderScan) discoverAntigravityWorkspace(ctx context.Context) []workspaceSession {
	root := workspaceProviderRoot("antigravity")
	if root == "" {
		scan.incomplete = true
		return nil
	}
	db := filepath.Join(root, "conversation_summaries.db")
	var records []struct{ ID, Title, URIs string }
	const query = `SELECT conversation_id AS id, substr(title,1,256) AS title, workspace_uris AS uris
 FROM conversation_summaries WHERE parent_conversation_id='' AND non_top_level=0
 AND length(workspace_uris)<=16384 AND length(conversation_id)=36
 ORDER BY last_modified_time DESC LIMIT 256`
	// Immutable mode ignores live journals. Use it only on a clean snapshot,
	// and discard results if a writer appeared during the read.
	clean := func() bool {
		for _, suffix := range []string{"-wal", "-shm", "-journal"} {
			if _, err := os.Lstat(db + suffix); !os.IsNotExist(err) {
				return false
			}
		}
		return true
	}
	immutable := clean()
	if queryWorkspaceSQLite(ctx, db, query, &records, immutable) != nil || immutable && !clean() {
		scan.incomplete = true
		return nil
	}
	dir, err := os.OpenRoot(root)
	if err != nil {
		scan.incomplete = true
		return nil
	}
	defer dir.Close()
	var rows []workspaceSession
	budget := 8192
	for _, record := range records {
		if ctx.Err() != nil || budget <= 0 {
			scan.incomplete = true
			break
		}
		var uris []string
		if !validConversationID("antigravity", record.ID) || json.Unmarshal([]byte(record.URIs), &uris) != nil || len(uris) != 1 {
			continue
		}
		u, err := url.Parse(uris[0])
		if err != nil || u.Scheme != "file" || u.Host != "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" || !filepath.IsAbs(u.Path) {
			continue
		}
		project, ok := sessionDirectory(u.Path)
		if !ok {
			continue
		}
		w := workspaceSession{Agent: "antigravity", NativeID: record.ID, Directory: project, Source: "external", State: "unknown", Title: providerTitle(record.Title, project)}
		logs := antigravityLogs(ctx, dir, record.ID, &budget)
		if len(logs) == 0 {
			scan.skip(record.ID)
			continue
		}
		w.Storage = filepath.Join(root, logs[0].Path)
		w.Binding = workspaceProviderBinding(w, conversationWorkspace(project))
		if w.Binding == "" {
			continue
		}
		last := logs[len(logs)-1]
		w.Updated = last.Modified / int64(time.Second)
		w.sample = &workspaceActivitySample{Stamp: last.Modified, Size: last.Size}
		w.Revision = runtimeWatchHash([]any{w.Binding, logs})
		if messages, err := readAntigravityLogs(ctx, root, dir, w, logs[len(logs)-1:], workspacePreviewBytes); err == nil {
			w.setPreview(latestWorkspacePreview(w.Agent, messages))
		}
		rows = append(rows, w)
	}
	return rows
}

type antigravityLog struct {
	Path, Identity string
	Modified, Size int64
	inPrefix       bool // single transcript or uninterrupted chunks starting at 1
}

// Prefer the ordinary transcript over the full diagnostic stream. New CLI
// versions can partition the same sequence into numerically ordered chunks.
func antigravityLogs(ctx context.Context, root *os.Root, id string, budget *int) []antigravityLog {
	if !validConversationID("antigravity", id) {
		return nil
	}
	base := filepath.Join("brain", id, ".system_generated", "logs")
	inspect := func(path string) (antigravityLog, bool) {
		file, err := workspaceOpenKnownChild(root, path, false)
		if err != nil {
			return antigravityLog{}, false
		}
		defer file.Close()
		info, err := file.Stat()
		absolute := filepath.Join(root.Name(), path)
		identity := workspaceFileIdentity(absolute)
		current, statErr := os.Lstat(absolute)
		if err != nil || statErr != nil || !os.SameFile(info, current) || identity == "" || info.Size() <= 0 {
			return antigravityLog{}, false
		}
		return antigravityLog{Path: path, Identity: identity, Modified: info.ModTime().UnixNano(), Size: info.Size()}, true
	}
	if single, ok := inspect(filepath.Join(base, "transcript.jsonl")); ok {
		single.inPrefix = true
		return []antigravityLog{single}
	}
	chunks := filepath.Join(base, "chunks", "transcript")
	directory, err := workspaceOpenKnownChild(root, chunks, true)
	if err != nil {
		return nil
	}
	defer directory.Close()
	names, err := directory.Readdirnames(min(*budget, 256) + 1)
	*budget -= len(names)
	if err != nil && err != io.EOF || *budget < 0 || len(names) > 256 {
		return nil
	}
	// Current agy uses 00000001.jsonl. Also accept the chunk_1
	// spelling. Never read arbitrary JSONL files from the same folder.
	byNumber := map[uint64]string{}
	var numbers []uint64
	for _, name := range names {
		stem, ok := strings.CutSuffix(name, ".jsonl")
		if !ok {
			continue
		}
		n, err := strconv.ParseUint(strings.TrimPrefix(stem, "chunk_"), 10, 64)
		if err != nil {
			continue
		}
		if byNumber[n] != "" {
			return nil
		}
		byNumber[n] = name
		numbers = append(numbers, n)
	}
	slices.Sort(numbers)
	var logs []antigravityLog
	contiguous := true
	for i, n := range numbers {
		if ctx.Err() != nil {
			return nil
		}
		name := byNumber[n]
		log, ok := inspect(filepath.Join(chunks, name))
		if !ok {
			return nil
		}
		contiguous = contiguous && n == uint64(i+1)
		log.inPrefix = contiguous
		logs = append(logs, log)
	}
	return logs
}

func readAntigravityWorkspace(ctx context.Context, w workspaceSession) ([]workspaceMessage, error) {
	root := workspaceProviderRoot("antigravity")
	dir, err := os.OpenRoot(root)
	if err != nil {
		return nil, errProviderTarget
	}
	defer dir.Close()
	budget := 256
	logs := antigravityLogs(ctx, dir, w.NativeID, &budget)
	if w.Source != "external" || len(logs) == 0 || filepath.Join(root, logs[0].Path) != w.Storage ||
		!workspaceBindingMatches(w, conversationWorkspace(w.Directory)) || runtimeWatchHash([]any{w.Binding, logs}) != w.Revision {
		return nil, errProviderChanged
	}
	return readAntigravityLogs(ctx, root, dir, w, logs, 32<<20)
}

func readAntigravityLogs(ctx context.Context, root string, dir *os.Root, w workspaceSession, logs []antigravityLog, bytesLeft int64) ([]workspaceMessage, error) {
	var out []workspaceMessage
	prefixMessages := 0
	for i := len(logs) - 1; i >= 0 && bytesLeft > 0; i-- {
		log := logs[i]
		file, err := workspaceOpenKnownChild(dir, log.Path, false)
		if err != nil {
			return nil, errProviderTarget
		}
		info, statErr := file.Stat()
		current, err := os.Lstat(filepath.Join(root, log.Path))
		if err != nil || statErr != nil || !os.SameFile(info, current) || info.Size() != log.Size || info.ModTime().UnixNano() != log.Modified {
			file.Close()
			return nil, errProviderChanged
		}
		start := max(0, log.Size-bytesLeft)
		raw, err := io.ReadAll(io.NewSectionReader(file, start, log.Size-start))
		file.Close()
		if err != nil || int64(len(raw)) != log.Size-start || workspaceFileIdentity(filepath.Join(root, log.Path)) != log.Identity {
			return nil, errProviderChanged
		}
		bytesLeft -= int64(len(raw))
		complete := start == 0 && log.inPrefix
		if start > 0 {
			_, raw, _ = bytes.Cut(raw, []byte("\n"))
			start = log.Size - int64(len(raw))
		}
		var messages []workspaceMessage
		for line := range bytes.Lines(raw) {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			offset := start
			start += int64(len(line))
			var step struct {
				Source, Type, Content string
				Created               string `json:"created_at"`
				Calls                 []struct {
					Name         string
					Args, Output json.RawMessage
				} `json:"tool_calls"`
			}
			if json.Unmarshal(line, &step) != nil {
				continue
			}
			role, text := "assistant", step.Content
			switch {
			case (step.Source == "USER_EXPLICIT" || step.Source == "USER") && (step.Type == "USER_INPUT" || step.Type == "REQUEST"):
				role = "user"
				// Some CLI turns are plain text. If wrapped, only retain
				// the request itself, never surrounding editor context.
				if _, body, wrapped := strings.Cut(text, "<USER_REQUEST>"); wrapped {
					end := strings.LastIndex(body, "</USER_REQUEST>")
					if end < 0 {
						continue
					}
					text = body[:end]
				} else if strings.Contains(text, "</USER_REQUEST>") || strings.Contains(text, "<USER_REQUEST") || strings.Contains(text, "<ADDITIONAL_METADATA>") {
					continue
				}
			case step.Source == "MODEL" && step.Type == "PLANNER_RESPONSE":
			default:
				continue
			}
			var blocks []workspaceBlock
			if strings.TrimSpace(text) != "" {
				blocks = append(blocks, providerTextBlock(role, text))
			}
			if role == "assistant" {
				for i, call := range step.Calls {
					if call.Name != "" {
						b := workspaceBlock{Kind: "tool", Name: providerText(call.Name, 128),
							ToolInput: workspaceToolValue(call.Args), Text: workspaceToolValue(call.Output)}
						b.delegation("antigravity", fmt.Sprintf("%s/%d/%d", log.Path, offset, i), 0)
						blocks = append(blocks, b)
					}
				}
			}
			if len(blocks) == 0 {
				continue
			}
			at := log.Modified / int64(time.Second)
			if t, err := time.Parse(time.RFC3339Nano, step.Created); err == nil {
				at = t.Unix()
			}
			messages = append(messages, providerMsg(fmt.Sprintf("%s/%d", log.Path, offset), role, at, blocks...))
			if len(messages) > 4096 {
				complete = false
				messages = messages[1024:]
			}
		}
		out = append(messages, out...)
		// Missing chunks do not invalidate the recent history. They do
		// prevent any later request from establishing the original task.
		if complete {
			prefixMessages += len(messages)
		} else {
			prefixMessages = 0
		}
		if i == 0 && prefixMessages > 0 {
			w.captureFirstPrompt(out[:prefixMessages])
		}
		if len(out) >= 4096 {
			out = out[len(out)-4096:]
			break
		}
	}
	return out, nil
}
