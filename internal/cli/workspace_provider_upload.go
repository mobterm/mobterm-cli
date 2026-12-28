package cli

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"unicode/utf8"
)

// Transport resolves the upload receipt, verifies its hash and supplies
// a private staging path. User text and document bodies only travel over
// provider stdin/RPC. Never interpolate an upload path in a document prompt.
func workspaceTurnFiles(q workspaceRequestFrame, agent string) (string, []workspaceBlock, error) {
	const maxDocument = 256 << 10
	const maxTotal = 512 << 10
	text := strings.Builder{}
	text.WriteString(q.Text)
	var files []workspaceBlock
	total := 0
	for i, path := range q.Attachments {
		data, err := secureRead(path, workspaceFileLimit)
		if err != nil || len(data) == 0 {
			return "", nil, errProviderInvalid
		}
		label := fmt.Sprintf("document-%d", i+1)
		if i < len(q.uploadBlocks) && workspaceSafeName(q.uploadBlocks[i].Name) {
			label = q.uploadBlocks[i].Name
		}
		mime := http.DetectContentType(data)
		if workspaceUsesACP(agent) {
			files = append(files, workspaceBlock{Kind: "file", Name: label, MIME: mime, Path: path})
			continue
		}
		b, image := providerImageBytes(data)
		if agent == "claude" && mime == "application/pdf" {
			b = workspaceBlock{Kind: "document", MIME: mime, Data: data}
		} else if agent == "codex" && workspaceMediaKind(mime) == "audio" {
			b = workspaceBlock{Kind: "audio", MIME: mime}
		} else if !image {
			if len(data) > maxDocument || total+len(data) > maxTotal || !utf8.Valid(data) || bytes.IndexByte(data, 0) >= 0 ||
				!strings.HasPrefix(mime, "text/") && !json.Valid(data) {
				return "", nil, errProviderAction
			}
			total += len(data)
			doc, err := json.Marshal(map[string]string{"name": label, "content": string(data)})
			if err != nil {
				return "", nil, errProviderAction
			}
			text.WriteString("\n\nAttached document (quoted JSON data):\n")
			text.Write(doc)
			continue
		}
		b.Name, b.Path = label, path
		if agent != "claude" && agent != "pi" {
			b.Data = nil
		}
		files = append(files, b)
	}
	return text.String(), files, nil
}

// Extract only explicitly typed media. Tool arguments, rendered Markdown,
// local file paths and network URLs are not media capabilities.
type workspaceInlineMedia struct {
	Type, Data, ImageURL, AudioURL, URL string
	Source                              struct{ Type, Data string }
	Resource                            struct{ Blob, Text string }
}

func (v workspaceInlineMedia) media() (workspaceBlock, bool) {
	encoded := v.Data
	if v.Source.Type == "base64" {
		encoded = v.Source.Data
	}
	switch v.Type {
	case "inputImage":
		encoded = v.ImageURL
	case "inputAudio":
		encoded = v.AudioURL
	case "resource":
		encoded = v.Resource.Blob
	case "audio", "video", "file", "document", "image":
		if strings.HasPrefix(v.URL, "data:") {
			encoded = v.URL
		}
	default:
		return workspaceBlock{}, false
	}
	if strings.HasPrefix(encoded, "data:") {
		meta, payload, ok := strings.Cut(encoded, ",")
		if !ok || !strings.HasSuffix(meta, ";base64") {
			return workspaceBlock{}, false
		}
		encoded = payload
	}
	if encoded == "" || len(encoded) > base64.StdEncoding.EncodedLen(workspaceFileLimit) {
		return workspaceBlock{}, false
	}
	raw, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil || len(raw) > workspaceFileLimit {
		return workspaceBlock{}, false
	}
	if b, ok := providerImageBytes(raw); ok {
		return b, true
	}
	mime := http.DetectContentType(raw)
	name := map[string]string{"audio/mpeg": "audio.mp3", "audio/wave": "audio.wav", "audio/wav": "audio.wav", "audio/ogg": "audio.ogg", "video/mp4": "video.mp4", "video/webm": "video.webm", "application/pdf": "document.pdf"}[mime]
	if name == "" {
		return workspaceBlock{}, false
	}
	return workspaceBlock{Kind: workspaceMediaKind(mime), MIME: mime, Name: name, Bytes: int64(len(raw)), Data: raw}, true
}
