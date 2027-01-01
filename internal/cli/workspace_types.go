package cli

import "encoding/json"

// Session rows expose opaque handles only. The dedicated session_reference
// receipt can disclose the provider ID separately, never the storage binding.
type workspaceSession struct {
	QueuePaused         bool `json:"queue_paused,omitempty"`
	sample              *workspaceActivitySample
	projectPreview      workspacePreview // discovery only, checked against the original project
	firstPrompt         *string          // optional, from the start of a verified transcript
	onRequest           func(workspaceRequest)
	onBind              func(workspaceSession)
	TextOnly            bool                     `json:"text_only,omitempty"`
	ID                  string                   `json:"id"`
	Agent               string                   `json:"agent"`
	Title               string                   `json:"title"`
	Directory           string                   `json:"directory"`
	Source              string                   `json:"source"`                     // external, managed
	State               string                   `json:"state"`                      // idle, working, waiting, stopped, failed, unknown
	Updated             int64                    `json:"updated_at"`                 // Unix seconds
	LastActivityAt      int64                    `json:"last_activity_at,omitempty"` // display only
	LastMessagePreview  string                   `json:"last_message_preview,omitempty"`
	LastMessageRole     string                   `json:"last_message_role,omitempty"`
	LastMessageAt       int64                    `json:"last_message_at,omitempty"`
	HasFollowups        bool                     `json:"has_followups,omitempty"`
	Revision            string                   `json:"revision"`
	SyncID              string                   `json:"sync_id,omitempty"`
	ActivitySeq         int64                    `json:"activity_seq,omitempty"`
	ReadRevision        string                   `json:"read_revision,omitempty"`
	Actions             []string                 `json:"actions"`
	Summary             string                   `json:"summary,omitempty"`
	Options             *workspaceModelOptions   `json:"options,omitempty"`
	NextSelection       *workspaceModelSelection `json:"next_selection,omitempty"`
	Catalog             []workspaceModelChoice   `json:"catalog,omitempty"`
	Model               string                   `json:"model,omitempty"`
	Usage               *workspaceUsage          `json:"usage,omitempty"`
	Parent              string                   `json:"parent_id,omitempty"`
	Pinned              bool                     `json:"pinned,omitempty"`
	Archived            bool                     `json:"archived,omitempty"`
	Muted               bool                     `json:"muted,omitempty"`
	Unread              bool                     `json:"unread,omitempty"`
	Queued              int                      `json:"queued,omitempty"`
	NotificationSession string                   `json:"notification_session,omitempty"`
	NativeID            string                   `json:"-"`
	Storage             string                   `json:"-"` // native transcript / storage path
	Binding             string                   `json:"-"` // storage and runtime identity as needed by provider
}

type workspaceUsage struct {
	Total   int64   `json:"total_tokens,omitempty"`
	Input   int64   `json:"input_tokens,omitempty"`
	Output  int64   `json:"output_tokens,omitempty"`
	Context int64   `json:"context_tokens,omitempty"`
	Limit   int64   `json:"context_limit,omitempty"`
	CostUSD float64 `json:"cost_usd,omitempty"`
}

type workspaceMessage struct {
	// Only set on the wire for consecutive parts of a single native message.
	SourceID       string   `json:"source_id,omitempty"`
	Part           int      `json:"part,omitempty"`
	Parts          int      `json:"parts,omitempty"`
	HistoryActions []string `json:"history_actions,omitempty"`
	// Public timeline coordinates. Legacy answer-only turns supply their own ID.
	TurnID   string           `json:"turn_id,omitempty"`
	Position int64            `json:"position,omitempty"`
	Revision int64            `json:"revision,omitempty"`
	ID       string           `json:"id"`
	Role     string           `json:"role"`       // user, assistant, tool, system
	Created  int64            `json:"created_at"` // Unix seconds
	Blocks   []workspaceBlock `json:"blocks"`
	Usage    *workspaceUsage  `json:"usage,omitempty"`
}

type workspaceBlock struct {
	Additions           *int                `json:"additions,omitempty"`
	Deletions           *int                `json:"deletions,omitempty"`
	Category            string              `json:"category,omitempty"`
	File                string              `json:"file,omitempty"`
	MoveTo              string              `json:"move_to,omitempty"`
	Change              string              `json:"change,omitempty"`
	Cwd                 string              `json:"cwd,omitempty"`
	Server              string              `json:"server,omitempty"`
	ExitCode            *int                `json:"exit_code,omitempty"`
	DurationMS          *int64              `json:"duration_ms,omitempty"`
	Partial             bool                `json:"partial,omitempty"`
	TotalBytes          int                 `json:"total_bytes,omitempty"`
	Continuation        bool                `json:"continuation,omitempty"`
	BodyID              string              `json:"body_id,omitempty"`
	Subagents           []workspaceSubagent `json:"subagents,omitempty"`
	Kind                string              `json:"kind"` // markdown, text, code, diff, tool, image, audio, video, file
	Text                string              `json:"text,omitempty"`
	Language            string              `json:"language,omitempty"`
	Name                string              `json:"name,omitempty"`
	State               string              `json:"state,omitempty"`
	ToolInput           string              `json:"tool_input,omitempty"`
	ToolDataID          string              `json:"tool_data_id,omitempty"`
	ToolDataUnavailable bool                `json:"tool_data_unavailable,omitempty"`
	ToolID              string              `json:"-"` // provider-local call/result correlation
	Attachment          string              `json:"attachment_id,omitempty"`
	MIME                string              `json:"mime,omitempty"`
	Bytes               int64               `json:"bytes,omitempty"`
	Width               int                 `json:"width,omitempty"`
	Height              int                 `json:"height,omitempty"`
	Path                string              `json:"-"` // trusted provider-owned artifact only
	Data                []byte              `json:"-"` // inline bytes
	streaming           bool                // cumulative patch from the active turn only
}

type workspaceRequest struct {
	Nonblocking bool             `json:"nonblocking,omitempty"`
	ID          string           `json:"id"`
	Kind        string           `json:"kind"` // approval, question, form, elicitation, plan
	Title       string           `json:"title"`
	Detail      string           `json:"detail,omitempty"`
	Actions     []string         `json:"actions"`
	Fields      []workspaceField `json:"fields,omitempty"`
	Expires     int64            `json:"expires_at,omitempty"`

	nativeTurn   string // Local correlation with a Codex hook, never on the wire.
	followupCall string
}

// The native item identity stays on the host. Only the public request
// travels to clients in a history receipt.
type workspaceFollowup struct {
	Reservation string           `json:"reservation,omitempty"` // operation ID only, never an answer
	Call        string           `json:"call"`
	Request     workspaceRequest `json:"request"`
}
type workspaceField struct {
	When     []InteractionCondition `json:"when,omitempty"`
	URL      string                 `json:"url,omitempty"`
	ID       string                 `json:"id"`
	Label    string                 `json:"label"`
	Type     string                 `json:"type"` // text, number, integer, boolean, select, multiselect
	Options  []string               `json:"options,omitempty"`
	Required bool                   `json:"required,omitempty"`
}

type workspaceProviderResult struct {
	historyTurn string
	checkpoint  string
	Session     workspaceSession
	State       string // completed, queued, accepted, unknown
	Messages    []workspaceMessage
	Requests    []workspaceRequest
	nativeTurn  string // Local correlation with a completed Codex turn. Never sent to the app.
}

type workspaceRequestFrame struct {
	queueFiles          []string
	expectedHistoryHead *string
	TaskID              string `json:"task_id,omitempty"`
	taskResults         chan []workspaceTaskControl
	taskRun             string

	QueueID             string `json:"queue_id,omitempty"`
	QueueIndex          *int   `json:"queue_index,omitempty"`
	Fresh               bool   `json:"fresh,omitempty"`
	DirectoryMode       string `json:"directory_mode,omitempty"`
	DirectoryWindow     int    `json:"directory_window,omitempty"`
	AfterDigest         string `json:"after_digest,omitempty"`
	Stream              bool   `json:"stream,omitempty"`
	RequestCursor       string `json:"request_cursor,omitempty"`
	Through             string `json:"through_message_id,omitempty"`
	AfterEpoch          string `json:"after_epoch,omitempty"`
	AfterSequence       *int64 `json:"after_sequence,omitempty"`
	uploadBlocks        []workspaceBlock
	NotificationSession string `json:"notification_session,omitempty"`
	agentSessionID
	Action       string                     `json:"action,omitempty"`
	Query        string                     `json:"query,omitempty"`
	SessionID    string                     `json:"session_id,omitempty"`
	Revision     string                     `json:"revision,omitempty"`
	Cursor       string                     `json:"cursor,omitempty"`
	Limit        int                        `json:"limit,omitempty"`
	Agent        string                     `json:"agent,omitempty"`
	Directory    string                     `json:"directory,omitempty"`
	Options      *workspaceModelOptions     `json:"options,omitempty"`
	Model        string                     `json:"model,omitempty"`
	Text         string                     `json:"text,omitempty"`
	Title        string                     `json:"title,omitempty"`
	Enabled      *bool                      `json:"enabled,omitempty"`
	RequestID    string                     `json:"request_id,omitempty"`
	Decision     string                     `json:"decision,omitempty"`
	Answers      map[string]json.RawMessage `json:"answers,omitempty"`
	SourceSHA256 string                     `json:"source_sha256,omitempty"`
	AttachmentID string                     `json:"attachment_id,omitempty"`
	Attachments  []string                   `json:"attachments,omitempty"`
	Offset       int64                      `json:"offset,omitempty"`
	Bytes        int64                      `json:"bytes,omitempty"`
	Name         string                     `json:"name,omitempty"`
	MIME         string                     `json:"mime,omitempty"`
	Data         string                     `json:"data,omitempty"`
	Project      json.RawMessage            `json:"project,omitempty"`
}
