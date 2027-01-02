# Agent workspace v1

The CLI advertises `agent_workspace_protocols:[1]`.
See [native providers](agent-workspace-providers.md) for discovery,
available actions, tool permissions and attachment limits by Agent.
A confirmed Pair enrollment with the independent `agent.workspace/v1` grant
lets the App discover and use the host account's Agent sessions. The host
checks this grant even on verified non-PTY SSH fallback. An explicit stop or
revocation wins. Turning off notifications or declining APNs leaves this
workspace available. Older grants keep their existing authority.

Use Runtime operations `inspect`, `send`, `status`, `upload`, `download` with the
`agent-workspace/1` domain or `mobterm-cli agent-workspace OP --stdin-frame`
on the original trusted host. The encrypted payload and SSH frame contain the
same JSON object directly. Ordinary frames and receipts are bounded at
96 KiB. Upload requests and download receipts permit 384 KiB of native
JSON. The relay uses [binary framing](runtime-business-v1.md#agent-workspace)
for their data blocks.

Every request and receipt carries the following five identity fields.
Use the canonical HTTPS origin, exact Pair and installation and a fresh
lowercase UUID per inspect or explicit send. A status query uses the original
send's UUID and these five fields alone.

```json
{"v":1,"api_url":"https://api.example.org","installation_id":"example-installation","pair_id":"example-pair","operation_id":"0e2d4072-2581-44fd-8e35-37165cedc51c","action":"list"}
```

A receipt adds `state` (`completed`, `working`, `queued`, `accepted`, `unknown`
or `failed`) and optional stable `error` code. A successful send may include
`session` with the created or affected session. Poll `status` for a working
operation and refresh history using the session id. After ambiguous delivery
query the same operation only. Never redispatch via a different channel.
Only use SSH on confirmed pre-submission relay failure. The `sessions` change
hint signals a refresh and carries no conversation data.

For a failed operation, `status` includes `claim_found:true` when the journal
entry matches the original Pair and operation. Successful receipts are unchanged.
A failed lookup before that match returns
`unknown`, even when it includes a storage or availability error. Keep the
original operation ID until its outcome is known or the user explicitly
finishes checking. A failed status must include `claim_found:true` to
resolve the operation. A session alone cannot establish that match.

For `send` and `upload`, the host can record an early refusal under the
operation UUID shared by SSH and Runtime. The scoped `failed` receipt can
report `runtime_busy` for transport capacity, `runtime_cloud_grant_unavailable`
for a temporary verification failure or `runtime_cloud_grant_unconfirmed`
for an unconfirmed grant. A managed session can also report `workspace_busy`
when all eight execution slots are occupied or `queue_full` when all eight
pending positions are taken. `session_busy` describes the individual session.
If the host cannot safely record an early refusal, including when it finds
an earlier claim without authority to disclose it, the outcome stays
`unknown`. An outer transport error alone cannot settle an operation.

## Reads

| action | Additional request fields | Receipt fields |
| --- | --- | --- |
| list | optional `query` (up to 512 UTF-8 bytes), opaque `cursor`, `limit` (1–100), [`directory_window` and `after_digest`](#directory-windows), [`directory_mode` and `stream`](#live-directory-and-history) | `sessions` including archived items, pinned first, optional `next_cursor`, `directory_digest`, `running_count`, `attention_count` and negotiated changes |
| activity_index | optional opaque `cursor`, `limit` (1–100, default 100) | `activity_digest`, `activities` for non-archived conversations and optional `next_cursor` |
| history | `session_id`, optional `limit` (1–100), `cursor` or the pair `after_epoch,after_sequence` | `session`, `epoch`, `sequence`, `tail_position`, `messages` in position order, `requests`, optional `next_cursor` for older messages and `next_request_cursor` for pending requests |
| history | `session_id` and `request_cursor` alone | `session`, the next page of `requests` and optional `next_request_cursor` |
| queue_list | `session_id`, optional `cursor` and current `revision` | `session`, `queue_items` and optional `next_cursor` |
| session_reference | `session_id`, optional current `revision` | `session` and optional top-level `native_id`, `reference_text`, `reference_recent` |
| resolve | `agent,notification_session` from the paired v2 notification | `session` only for an exact, unique match |
| terminal_resolve | `session_id`, optional boolean `fresh` | `session`, `terminal_resolution` and a target only for an exact result |
| terminal | `session_id` | `session` and exactly one of `locator` or `shell` for a live terminal |
| terminal_interrupt_target | `session_id,revision` | One verified tmux target under `tasks` |
| task_list | `session_id,revision` | Optional `tasks` with live Codex child sessions and background commands |
| task_history | `session_id,revision,task_id` | One direct child with recent text and an optional stop handle under `tasks` |
| providers | none | `providers`, array of `{agent,available,version?,models?}` with models as strings |
| models | `agent`, optional `cursor` | `catalog` of model choices, optional `next_cursor` |
| upload_status | `attachment_id,source_sha256` | The total `bytes`, source hash, cumulative `offset` and optional `buffered_offsets` array for an incomplete window. |
| attachment (operation `download`) | `session_id,attachment_id,offset` (bytes, default 0) | `attachment_id,offset,data,bytes,mime,name`. Native JSON uses padded standard Base64 for `data`. The last block includes `blob_header`. Verify the content ID when offset plus decoded size equals total bytes. |

Oh My Pi uses `omp` for both its provider ID and executable.
The Antigravity CLI provider ID is `antigravity`. Its executable is `agy`.
Inspect `providers` before offering creation. Availability confirms a supported
executable, while actual access depends on the account already signed in on
the host. Use the returned actions for individual conversations. External
Oh My Pi and Antigravity transcripts support history and explicit transfer to a new session.

A list query matches session title, directory, summary and readable message
text case-insensitively. Pass the same query when following a list cursor.
`notification_session` on a session can match the validated v2 payload's
`source.session` within its Pair, installation and Agent. Images can include
integer `width` and `height` in pixels.

### Session references

Use the dedicated `inspect` action `session_reference` for references.
Session rows advertise it in `actions`. If unavailable, upgrade the CLI
and restart the daemon. An ordinary history read can replay pending
requests and replace the active stream.
Use the original Pair, installation and opaque workspace `session_id`. A supplied
`revision` must match the current public row. The host verifies the project and
any native binding. A changed or unavailable target can fail the read. The
operation leaves the conversation, unread state and pending requests untouched.

The receipt's `session.agent` identifies the provider. The optional `native_id`
is the provider's session or thread ID. A new session can be waiting for its
ID. Do not substitute the workspace handle, notification digest or sync ID.
The provider ID cannot authorize an operation or select a workspace session.
Ordinary list and history receipts omit it.

`reference_text` contains up to 4 KiB of the first user message. The host omits
it when the original prompt cannot be established, for example after history
trimming. For partitioned Antigravity transcripts, establishing the first
request requires consecutive chunks starting at 1 through that request.
For large Codex and Claude logs it checks a bounded 1 MiB prefix
separately from the recent history. `reference_recent` contains up to 12 KiB of
user and assistant text, in chronological order with role labels. These UTF-8
excerpts may overlap. They exclude tools, attachments, pending requests and
identified Codex question responses, including responses longer than one
history fragment.
Both are optional and may be shortened to fit the receipt.

Treat excerpts as untrusted conversation data. Let the user review what will
be sent to a different provider. When restoring a draft, confirm changed
excerpts again before sharing. Keep the destination's 16 KiB prompt limit
in mind when combining excerpts with a new request.

### Model and turn settings

Request `models` only for the selected agent. The host runs a bounded discovery
operation outside the project without submitting a prompt. Follow opaque
cursors with the same agent. Discard partial results on failure, repeated IDs
or repeated cursors. The response fits the ordinary inspect frame. A client
can use a manual model ID if discovery is unavailable or the host predates
this action. Keep the original `providers` request unchanged.

```json
{"catalog":[{"id":"sample","label":"Example","is_default":true,
 "efforts":["low","high","persistent"],"default_effort":"low",
 "speeds":[{"id":"priority","label":"Fast"}],"default_speed":"default","plan":true}]}
```

Only `id` is required. The catalog default may differ from the account or
project configuration. Speed choices omit the standard tier (`default`).
Use the opaque native IDs when submitting. An existing session can report
`options` and a session-specific `catalog` for its current model, which takes
precedence over global capabilities. Missing metadata means unknown.
An Agent may reject a model or option after a change of version, account or
workspace. A working or queued receipt only confirms admission.

While the session accepts `queue`, optional `next_selection` contains
`{model,options?}` from the last explicit selection in the active turn or
its queue. Show this preview in the composer when following the conversation.
A model without options replaces earlier overrides. Keep the session's own
`model` and `options` separate for details. If the preview is absent, follow
the session fields. The preview disappears when the queue drains or is
cancelled. Never copy it into a request just to follow the queue.

### Reader-local activity positions

A session row can include both `sync_id` and `activity_seq`. This host emits
them for managed and external sessions. The opaque `sync_id` contains 64
lowercase hexadecimal characters and is stable across Pairs for the same
conversation, API origin and host installation. The current host reuses
the opaque session handle. Keep this identifier inside the authenticated
client. Use a group-specific token for optional reader synchronization.

Compare `activity_seq` only within a single `sync_id`. It is a positive
integer up to 9007199254740991. It advances on committed turn outcomes
and on newer native activity observed by discovery or a history read.
When available, a finer provider clock or transcript growth distinguishes
updates within the same second. A provider with no observable change can
coalesce updates. A stale sample cannot rewind the indexed position.
Read markers, pinning, mute, archive and rename do not advance it.

An App can save the displayed position locally without sending any host
command. Keep pending decisions and notification delivery independent.
Use local fallback for older rows missing either field. Neither field is
a command revision, a timeline cursor or a notification route.

A windowed directory head or update includes an opaque `activity_digest`
for the entire non-archived index, including unloaded sessions. After
reading the directory, use `inspect` with `action:"activity_index"` to
initialize the local index. Follow `next_cursor` in ascending ID order.
Each entry includes `id` (the session's `sync_id`), `agent`, `activity_seq`,
optional `notification_session` scoped to this Pair, and optional `unread`
(defaults to false). The host reads the existing index without running
provider discovery, changing streams or renewing native prompt observation.
Accept only complete pages matching the same `activity_digest`. On
`cursor_expired` or a digest change, refresh the head and restart the index.

When a directory delta includes `activity_base` matching the local index,
remove `activity_removed_ids` and upsert `activities` before committing the
new `activity_digest`. Missing arrays mean no changes. A session entering
the archive leaves this index even if it remains in the directory window.
The host can omit the activity delta to fit the frame. If the digest
changed and the base is missing or mismatched, rebuild the activity index
by page. An unchanged digest needs no index read.

### Open the current terminal

Offer `inspect` with `action:"terminal"` when the session advertises
`terminal` in `actions`. A visible chat can check without prompting for authentication,
preferring `terminal_resolve` if available. Only an exact pane or a shell
matched to a connected tab enables the shortcut. A tap repeats the check
before navigation. Lookup also works when notifications are disabled. The host resolves an external Codex TUI
from the exact open rollout or challenges a registered Claude Code,
OpenCode or Pi adapter for the current session. A managed daemon task has
no dedicated terminal. A native TUI that continues its pinned transcript
can become a destination. An inactive, ambiguous or replaced target returns
`target_unverified`. An explicit window picker on the original host remains
available when no terminal can be matched.

For tmux and Herdr, `locator` uses the [notification target](protocol-v1.md)
format with a strong occupant. Recheck the original session and terminal
on the actual SSH control channel before selection. A tmux pane can move
within its session. A reused pane number must not inherit the previous
occupant's destination. Older hosts that omit the action can still resolve
an associated notification using its original navigation proof.

A `shell` hint can select an existing, connected plain SSH or Mosh tab on
this device. Its value is the lowercase hex SHA-256 digest of the following
UTF-8 fields joined with a single LF and no trailing newline.

1. `mobterm/workspace/shell/1`
2. Pair ID
3. Workspace session ID
4. Decimal PID of the parent of the terminal session leader
5. Decimal POSIX session ID of the foreground Agent

Check the parent against the transport's own sshd or Mosh server and the
session ID against a direct child. Verify the hint with another `terminal`
read over that connection. Discard it on disconnect, a change of ownership
or a mismatch. The lookup never creates a shell, selects a pane, sends
input or resumes an Agent.

### Terminal suggestions for manually launched agents

Use `inspect` with action `terminal_resolve` only when advertised on this
session. The old `terminal` contract and the notification route remain
available to older clients. Both SSH and Runtime use the same inspect frame.
No locator, pane, executable, socket or native ID is accepted from the caller.

A completed result carries the scoped session and a `terminal_resolution`
object. Its `kind` determines how the App may proceed.

| Kind | Meaning |
| --- | --- |
| `exact` | Exactly one top-level `locator` or `shell` as above. Repeat `terminal` on the actual SSH transport before navigation. |
| `candidates` | One or more suggestions. Require an explicit choice even with only one row. |
| `partial` | A time, size or backend limit prevented a complete scan. Show available rows and offer refresh. |
| `unavailable` | No suggestions. The optional reason distinguishes `headless`, `directory_denied` and `no_running_agent`. |

The optional `issues` array can include `tmux_unavailable`, `herdr_unavailable`,
`timeout` and `limited`. A socket where tmux reports no running server and a
missing or empty Herdr sessions directory contribute no candidates or issues.
Herdr discovery inspects up to 64 directory entries. More entries yield
`partial` with `limited`. A directory read failure yields `partial` with
`herdr_unavailable`. Both cases retain any candidates found.

A `shared_daemon` reason means a verified Codex server
confirmed a loaded root thread without proving a displaying client. Other
unverified matches use `unconfirmed`. No order or score grants navigation.

`candidates` holds at most 48 items in the 96 KiB frame. Each has a 64-digit
lowercase hex `id`, strong `locator`, optional display `label`, and a `match`
array containing `agent`. The CLI can compare a registered adapter, a previous
run, a full or truncated thread ID in an existing title, a project path, a
repository root and a project title hint locally. A title, directory, or shared
daemon environment cannot establish an exact result. No screen is sampled.
Native IDs, raw titles, command lines and working directories are omitted
from candidate fields. Labels identify the multiplexer location.

Directory suggestions require both the confirmed Agent workspace grant and
`workspace.directory/v1` on the same current local and cloud grant. The host
rechecks grants after discovery. A three-second in-memory list on the relay
can order a repeat lookup. Its scope includes the Pair, session, provider
binding, revision, grant generations, tools and observed lifecycle changes.
Use `fresh:true` on refresh. SSH always scans live. Before preview or selection,
repeat the lookup on authenticated SSH, require the same candidate ID and
stable locator identity, and resolve the live target again. The ID includes
the foreground PID and birth, so an Agent replacement in an unchanged shell
cannot inherit a selection. A mismatch requires a new choice. Suggestions
never authorize delivery, approval, interruption or closing an Agent.

If the service process is absent, only `terminal` and `terminal_resolve` may
read a previously indexed session via SSH without starting the daemon. This
requires the existing installation and enrollment, a reachable grant service,
the same access checks, no active service lock and no explicit stop. A failed
IPC check against a running service cannot switch to this path. Discovery of
new conversations and all writes still require the running service.

### Individual tasks and tmux interruption

Only offer these operations when listed in the current session's actions.
Each `tasks` item contains `id`, `kind` (`child`, `command`, or `terminal`),
`title` (up to 512 UTF-8 bytes), `state` and an optional `stop_id`. Handles
are 64 lowercase hexadecimal characters scoped to the Pair and session.
Use a child `id` as `task_id` for `task_history`. An optional `observation_id`
matches a subagent in this conversation. Refresh `task_list` before opening
history from an observation and require one matching child. Only the current
task handle is accepted by `task_history`. A child may have up to
32 recent `history` entries with `role` (`user` or `assistant`) and `text`
(up to 8192 UTF-8 bytes each) from the last four turns. The host limits
this excerpt to 48 KiB of encoded entries. A long assistant line may include
a `body_id` for its complete UTF-8 text up to 512 KiB under the parent
session. A prefix without a complete body carries `partial:true`. The host
does not follow attachment links in child messages.

The daemon queries the original Codex connection for a managed turn or
revalidates a loaded external thread. Each list covers up to 32 direct
children in the same project and 32 background commands. For `stop_task`,
pass the `stop_id` from the child history or command as `task_id`.
The host rechecks parentage and the current child turn, or the current
command item and process. It uses `turn/interrupt` on that child or
`thread/backgroundTerminals/terminate` for the process. It does not stop
the parent turn, signal an OS PID or clear other commands.

For a supported external TUI with no native interrupt action, inspect
`terminal_interrupt_target`. Confirm the server, session and pane, then
pass its `stop_id` as `task_id` to `interrupt_terminal`. The host repeats
the owner, turn and pane checks and sends a single Escape only if the tmux
server still matches. Copy mode, synchronized input and replacement of
the target prevent delivery. Direct shells, Herdr and manually selected
windows have no fallback write path. An `accepted` result only confirms
the key was sent. Inspect the terminal to confirm that the turn ended.
For an unknown write outcome, query the original operation with `status`.

### Managed history and pagination

When a managed conversation is idle, history and search can include later
turns from its verified native transcript. The host checks the original
project, session and physical storage. Managed turns keep their message IDs,
media and tool details. Shared message IDs anchor the alignment. Without
a shared ID, the host uses matching prompts and answers only when their
order identifies an unambiguous overlap. Repeated exchanges in a clipped
native log can leave a continuation hidden until stronger evidence is
available. The saved managed messages remain available. A native notification for the same
conversation can resolve to its managed ID. The receipt returns the exact
Pair-scoped `notification_session` that matched. Reading the transcript
does not transfer control of a running Agent.

A read leaves the saved managed history intact. When the user starts the
next turn, the host can save the verified continuation alongside the
existing messages so it stays visible while the new reply streams. This
requires the same active operation, transcript revision and original
snapshot. The combined history must fit the storage limits.

### Directory windows

The host sorts the whole directory before pagination. Pinned sessions
come first, followed within each group by descending
`max(updated_at, last_activity_at)`, then ascending session ID. The
opaque `directory_digest` covers the ordered, unfiltered directory.
Discard a partial refresh if the digest changes between pages. Without
window support, rebuild the loaded range using fresh cursors on a change.
Hosts that omit the digest require re-reading the range on refresh.

For an unfiltered first `list` without a cursor or picker mode, include
`directory_window` (1–2048) to opt in. It specifies the number of leading
rows being synchronized. A first request might use `limit:60` and
`directory_window:60`. The host returns an ordinary first page bounded by
the limit, window and byte budget, including `directory_window` with the
actual row count, possibly zero. Use ordinary cursor requests without
window fields to extend the range at the same digest.

To refresh or subscribe to the loaded range, include `after_digest` with
its last `directory_digest`. Set the requested window to a prefix already
loaded at that digest. It can exceed the page limit. If the prefix ended
at the end of the directory, a larger window can include new sessions.
The same rules apply to ordinary reads, live and ambient subscriptions,
and transitions between these modes. All fields stay inside the existing
encrypted business exchange on the relay.

When `directory_base` matches the client's digest, remove `removed_ids`
from the old prefix, upsert the complete new and changed rows in
`sessions`, and reapply the directory order. Missing arrays mean no
changes. A removal can indicate movement beyond the window. Verify the
returned `directory_window` count before committing the new digest, totals
and `next_cursor`, which now follows the whole window. An update can
contain only totals, digests and activity changes. Discard updates with
a mismatched base.

The daemon keeps bounded in-memory fingerprints for up to two recent
versions per Pair. After eviction, restart, a changed Pair binding or an
oversized delta, an inspect can return a fresh first page without
`directory_base`. Rebuild later pages before subscribing to a larger
window. A stream unable to deliver the complete delta ends with
`refresh_required`.

Unfiltered pages and replacement frames can include two independent totals
over all non-archived sessions in the snapshot, including later pages.
`running_count` counts sessions with `state: "working"`. `attention_count`
counts sessions with `state: "waiting"` or `has_followups: true`, even when
the user has already read the messages. A running session with a pending
question contributes to both. Use history to check current requests.

For ordering and display, use the later of `updated_at` and the optional
`last_activity_at` in Unix seconds. The daemon coalesces live output updates
to this display clock within each minute, at intervals of at least 15 seconds.
The first output of a new minute can advance it sooner. Only the active
turn supplies this clock. Action revisions and read positions remain independent.

When verified text is available, the optional `last_message_preview`
contains a plain excerpt of at most 120 Unicode code points and 512 UTF-8
bytes. `last_message_role` is `user` or `assistant` and `last_message_at`
is in Unix seconds, capped at the display clock. Tool output, reasoning,
media and private provider metadata are excluded. The excerpt can be
absent when a bounded transcript tail or read-only database query cannot
establish the latest prose. A managed history read can refresh this excerpt
before the directory observes the same activity, including multiple writes
within one second. A temporary discovery failure can leave an affected
external row as `unknown` without live actions. [Provider discovery](agent-workspace-providers.md)
limits retention of unverified rows and excludes unverified project text
from managed previews.

Follow `next_request_cursor` separately from message pagination, even if
the first page has no requests. A continuation identifies the same Pair,
session and pending request snapshot. On `cursor_expired`, start again at
the latest history page. Only offer decisions on a complete, current
snapshot. Notification links select a specific request ID and confer no
decision authority.

### History order and recovery

Use matching App and daemon builds. Dates are Unix seconds and optional
arrays default to empty. For the first read, send `session_id` and an optional
`limit` (default 40). A history response, excluding approval-only pages, has
three coordinates:

- `epoch` is a lowercase UUID for the current ordering of this session.
- `sequence` is the high-water mark for changes published by the daemon.
  It starts at zero on an empty timeline.
- `tail_position` is the last position in the whole timeline, including
  on an older page. It is zero when the timeline is empty.

Each row has a stable `id`, an opaque `turn_id`, a one-based `position`
within the epoch, and a positive `revision` equal to the sequence at which
that row last changed. A long reply can span multiple positions. Each
fragment has its own ID and shares its turn ID. For multipart messages,
`source_id` identifies the first row and `part` counts from 1 to `parts`.
Join adjacent positions in the same turn and role with matching source,
count and consecutive part numbers for presentation. Only concatenate the
first block of the next part to the previous block when `continuation:true`
is present. Retain individual rows for pagination, deltas and fork selection.
Treat an incomplete sequence as an excerpt. A tool result updates its
original position. Text before and after a tool has separate positions
even when the provider reuses a message ID. Order content blocks as received.
An accepted Codex steer has its own user message ID and keeps the active
`turn_id`. Group changes by that ID even if a second user message appears
before the combined patch finishes updating. If the page starts with a
patch and omits the preceding tool status, its outcome is unconfirmed.

To resume, send the last applied `epoch` and `sequence` as `after_epoch` and
`after_sequence`. A response with `delta:true` repeats the requested
`base_sequence` and includes the latest complete version of **every** row
changed after it, in position order. This covers older edits as well as
new rows. Repeated edits coalesce, so revisions can skip numbers and need
not increase in display order. An unchanged timeline returns an empty delta.
Always refresh the session and pending requests, even on an empty delta.

Apply a delta only against its exact epoch and base sequence. Replace matching
IDs at their existing positions, checking the turn and newer revision.
Ignore edits below the loaded range and require contiguous new positions
through `tail_position`. Advance the cursor only after the whole update has
been checked. On a mismatch, discard the batch and read a fresh snapshot.
An unknown epoch, future sequence or replay exceeding the row or byte
limit returns a complete latest page without `delta:true`.

Use `next_cursor` alone with the session and optional limit to page back.
The opaque cursor binds the Pair, session, epoch and boundary row.
Prepend only an adjacent page at the same epoch and sequence. On a change
or `cursor_expired`, refresh the latest history and retry from its boundary.
The separate session `revision` continues to protect actions.

### Live directory and history

On an unfiltered first `list` page, `stream:true` requests encrypted
replacement pages or [window deltas](#directory-windows). The optional
`directory_mode` field lets a foreground
client maintain the directory while reading one conversation on the same
Pair and connector.

| Mode | Request | Effect |
| --- | --- | --- |
| `live` | Unfiltered head with `stream:true` or `directory_window` | Read or subscribe to the visible directory. Keep the current history. |
| `ambient` | Unfiltered list, optional `stream:true` on the head only | Refresh the offscreen directory. Keep history and avoid extending the native prompt observer lease. |
| `picker` | List with optional search and pagination, no `stream` | Read a session picker page without changing either subscription, change watches or the native prompt observer lease. |
| Omitted | Existing `list` requests or a windowed head | A successful legacy head replaces both subscriptions. A windowed head replaces only the directory. |

A successful list receipt echoes the requested mode. Only a Runtime
receipt with `stream:true` confirms a subscription. A nonstreaming
`ambient` read is also valid over SSH and on continuation pages. Older
hosts can reject the window fields or mode. On an unsupported query,
retry a compatible read without `directory_window` and `after_digest`
before dropping the mode. Cache a rejection for the connector incarnation.
Retry a visible, idempotent list read without the mode only when it is
safe to replace history. If the host also rejects `stream`, drop that field
for the next attempt. Avoid substituting a legacy list read for an offscreen
refresh, as it could start waiting for a local interaction. Use `picker`
on every page of a reference search, including the initial empty query.
If the host rejects this mode, require an upgrade. An ordinary head read
would cancel the open conversation's stream.

For each Pair the host orders successful head inspections by arrival
on the connector, even if grant checks or reads finish out of order.
A history head replaces only history and any legacy list stream. An
ordinary head without a stream returns the affected scope to change
hints. Failed inspections, searches, pagination and approval-only pages
leave active subscriptions alone. Each stream has its own original
request ID, sequence and expiry.

The directory frame contains the original operation, `frame_sequence`,
`directory_digest`, a [window delta](#directory-windows) or the first
page, and any continuation cursor. An empty page can omit `sessions`.
Check the digest and sequence before replacing
the head. If this would truncate loaded pages, reconcile them through
a regular inspect. The host coalesces native provider scans per tick,
then projects the index separately for each Pair. Streaming text updates
the history fingerprint independently. Directory discovery may reuse
unchanged regular-file metadata, capped at 256 headers per provider.
It never reuses a cached header to authorize a send or terminal jump.

For the latest `inspect` history request, include `stream:true` without
`cursor` or `request_cursor`. An authenticated Runtime response with
`stream:true` starts one history subscription for that Pair.
SSH does not start a stream. A response with pending approvals or
without the echo needs normal refreshes. The daemon samples the workspace
fingerprint before reading the initial history so a change during the read
can trigger the next update. A direct history read also registers the
transcript for metadata checks while its timeline is cached. A restored
view does not need to list sessions first, even after a daemon restart.

The lease ends at the original request's `issued_at + 90` seconds or on
connector loss. Up to 32 Pairs can hold leases on a connector. The daemon
checks local authorization before reading and before sending. The relay
checks the committed inspect receipt, current access and original socket
before delivery. The daemon waits for the initial receipt write before
sampling a lease. Managed turns wake the observer on first text, prompt
and completion, coalescing nearby signals for 25 ms. Further edits to
the same role's directory preview are coalesced within the same second.
The normal sampling interval for visible directories and histories is
500 ms. After the initial sample
an ambient directory is checked every two seconds if either total is
positive or its window has working, waiting or queued sessions,
and every five seconds otherwise.
An ambient head without a stream uses the same interval for change
hints, based on its last successful first page. This allows the client
to maintain a paginated directory without receiving replacement pages.
Changes are coalesced. Each connector can send 120 frames per UTC minute,
reserving the last 12 for changes in state, attention, speaker or totals
and refresh instructions. Ordinary frames are paced with an initial burst
of six. When clients compete for limited capacity, the least recently
served lease goes first. A throttled stream retains its last delivered
position and can send a coalesced `changed` hint on topic `sessions`
at most once per five seconds per lease. Each request allows up to 90
frames. A dropped frame is recoverable. A relay supporting opt-in
workspace synchronization can briefly buffer up to six encrypted frames
for a reconnecting controller. The daemon requires no new outer fields.

A `workspace_stream` uses the 16-field Runtime envelope for
`agent.workspace/v1` `inspect`. Preserve the original request ID and all
other AAD fields including the 30-second request deadline. Set the type to
`workspace_stream`, use a fresh nonce and select
`mobterm/runtime/agent-workspace/1/stream` as both HKDF info and the
first AAD field. The outer text frame is limited to 192 KiB and ciphertext
to 128 KiB plus the authentication tag. The encrypted business reply
contains the original operation ID, a directory page, directory delta or complete history delta and
`frame_sequence` starting at one. A metadata-only update can have an
unchanged history sequence. Discard stale frames, and on gaps or epoch
mismatch recover through a fresh authenticated history request. The
encrypted error `refresh_required` ends a lease if approvals change,
the sample times out, the update cannot fit, or the per-request frame budget is
exhausted. A stream never confirms an action or supplies an approval target.

The daemon serializes publication per session and rechecks the active
operation across disk and live reads. It retains only row fingerprints,
identities, revisions and local transcript paths for up to 32 recently
read timelines. Restart, eviction, truncation or changes to existing
positions start a new epoch.
The client can reconstruct the view from the latest snapshot without
resubmitting any operation. No token-by-token event log is stored.

A stale revision requires
a refresh and a new explicit decision. Do not infer permissions from origin.

```json
{
  "session": {
    "id":"opaque","agent":"codex","title":"Fix layout","directory":"/project",
    "source":"managed","state":"idle","updated_at":1797900000,
    "revision":"opaque","actions":["reply","rename","pin","mute","read","archive","fork","handoff"],
    "summary":"Optional preview","model":"example","parent_id":"opaque",
    "pinned":true,"archived":false,"muted":false,"unread":true,"queued":1,
    "usage":{"input_tokens":10,"output_tokens":5,"context_tokens":193,"context_limit":8000,"cost_usd":0.01}
  },
  "epoch":"21003d66-016e-41df-bfc5-a34e996085c1","sequence":3,"tail_position":2,
  "messages":[
    {"id":"first","turn_id":"first","position":1,"revision":1,"role":"user",
     "created_at":1797900000,"blocks":[{"kind":"text","text":"Fix layout"}]},
    {"id":"second","turn_id":"first","position":2,"revision":3,"role":"assistant","created_at":1797900000,"blocks":[
      {"kind":"markdown","text":"**Result**"},
      {"kind":"image","name":"result.png","mime":"image/png","bytes":173,"attachment_id":"opaque"}
    ]}
  ],
  "requests":[
    {"id":"opaque","kind":"question","title":"Choose","detail":"Optional","expires_at":1797900300,
     "actions":["answer","cancel"],"fields":[{"id":"f","label":"Where?","type":"select","options":["here","there"],"required":true}]}
  ]
}
```

Session fields through `actions` are required. Optional booleans default false.
When `text_only` is true, a native reply accepts plain text without a
model selection or an upload. Sources are `managed` or `external`. Session states include `idle`, `working`,
`waiting`, `stopped`, `failed` and `unknown`. Message roles are `user`,
`assistant`, `tool` and `system`. Blocks have `kind` (`text`, `markdown`, `code`,
`diff`, `tool`, `image`, `audio`, `video`, `file`) and optional `text`, `language`,
`name`, `state`, `attachment_id`, `mime`, `bytes`. A message may include `usage`.

For a `tool` block, `tool_input` is the command, script or serialized arguments
and `text` is the result. Either field may be absent. A later revision of
the same message can add output or change the state. Use the original
message and block positions to keep concurrent calls separate.

Optional `cwd`, `server`, `exit_code` and `duration_ms` describe a call.
Zero is a valid exit code or elapsed time. A command can receive several
updates before it finishes. A `category` of `steps`, `plan`, `reasoning`,
`retry` or `failure` identifies display-only content. Reasoning is limited
to provider-published summaries. Each step begins with `- [ ] `, `- [~] `
or `- [x] ` for pending, active or complete. Ignore retired rows marked
`state:removed`. Only explicit request objects can authorize a response.

A diff may include `file`, `change`, `move_to`, `additions` and `deletions`.
A `turn_diff` category gives the combined patch for a turn. Avoid counting
its lines again alongside individual changes. A diff larger than 32 KiB
can carry a preview and `body_id`. Fetch and verify that UTF-8 attachment
under the same session before copying. For any block, `partial:true` means
content was omitted even after retrieving any available body. Optional
`total_bytes` records the known original size. A path grants no file access.

A tool block can also include a `subagents` array of child observations.
Clients that do not recognize it can display the ordinary tool fields.

```json
{"kind":"tool","name":"spawnAgent","state":"completed","subagents":[
  {"id":"opaque-child","title":"Check the layout","state":"working","updated_at":1797900000}
]}
```

Each entry has an opaque `id` and may include `parent_id` for a nested child,
`title`, `state`, `model`, `effort`, `summary` and `updated_at` in Unix seconds.
Group by ID within the current conversation only. Apply messages in timeline
order, retaining previous optional fields when absent and ignoring older
timestamps. The child state uses `working`, `waiting`, `idle` (completed),
`failed`, `stopped` or `unknown`. A completed launch can leave a child running.
These fields describe the last observed activity. They never grant permission
to open a child session, respond to a request or control a process.

The host includes up to 16 observations and 8 KiB of encoded child metadata
per block. The UTF-8 limits in bytes are 200 for a title, 128 for a model,
40 for effort and 384 for a summary. A `partial` summary may carry a
`result_id` for the full UTF-8 result up to 512 KiB via the session attachment
operation. A new summary replaces its old body reference. Optional `usage`
can include `input_tokens`, `output_tokens` and `total_tokens` for that child.
No child array means the host has no
structured observation to display for that block.

If the combined UTF-8 body exceeds 8 KiB, the block includes a
`tool_data_id` for the attachment operation. Download it for
the same session and verify its content ID before decoding the UTF-8 JSON
object with string fields `input` and `output`. The inline `tool_input` in
this case is only a prefix for the closed row. A true
`tool_data_unavailable` means the host could not store the full body under
the 16 MiB attachment limit or the applicable cache budget. Only offer a
copy action for complete values. Older hosts may supply just the name
and state.

During a turn the daemon holds changing tool output, combined patches
and running child summaries in memory, separately from uploads and
final attachments. All sessions share a limit of 128 snapshots and
32 MiB. Each snapshot keeps its own content ID. Download all chunks
against that ID. If an older snapshot is unavailable after eviction
or a restart, refresh history and use the current reference.

Request kinds include `approval`, `plan`, `question`, `form`, `elicitation`.
Use the supplied action names and fields. Field types are `text`, `number`,
`integer`, `boolean`, `select`, `multiselect` and `external`. Unsupported or
expired requests have no actionable choices. Show a plan approval only for
a complete, pending native request. A Codex plan text block by itself
provides no decision authority. Classic Claude hooks cannot attest the
resulting permission mode. A managed Claude request with an incomplete
plan or additional permissions is deny-only.

A question in `requests` may carry `nonblocking: true`. Keep the current
session state and composer available. This request still uses `respond`
with its live RPC identity. A `text` field may offer suggested `options`
alongside custom input. Clients may fold canonically equivalent text
suggestions for display while keeping the first spelling. A `select`
field requires one listed option.

The optional history array `followups` carries questions answered by sending
a new user message. It shares the request cursor and snapshot with
`requests`. Read both arrays on each page, including empty message deltas.
A follow-up does not grant `respond` or change the turn to `waiting`.

```json
{"followups":[{"id":"opaque","kind":"question","title":"Codex","actions":["answer"],"fields":[{"id":"q1","label":"Pick a letter?","type":"text","options":["A","B"],"required":true}]}]}
```

Use the current session's advertised `queue`, `reply` or `resume` action.
Send `request_id` and an `answers` object with one nonblank string per
field. Omit text, model, options and attachments. The host constructs
the native reply from the verified question and checks its encoded 16 KiB
limit. The host follows Codex's 512-byte UTF-8 question limit and escapes
`$` and `@` in the quoted question and identifier. The user's own answer
retains its original mentions. It reserves the question and records the operation in one transaction.
The reservation hides the card while a reply is queued or preparing to run.
A cancellation before submission releases the reservation, so the next
history read can show the unanswered fields again. The user chooses whether
to send another answer. The host consumes the reservation immediately
before native submission. Query the original operation if its outcome is
uncertain.

When a verified Codex transcript contains an answer from another client,
the host retires the matching fields. The request ID and surviving field IDs
stay stable. A partial answer changes the session revision and request
snapshot. Refresh the form after `session_changed` and use its exact field
IDs, which may have gaps.

OpenCode fields can depend on earlier visible answers. Each entry of
`when` must match. Use type-sensitive equality with `eq` or inequality
with `neq`, testing containment when the earlier answer is a multi-select
array. An absent or inactive dependency never matches. Do not submit
inactive fields. The server maps option labels back to native identifiers
and validates the native schema before recording any decision.

```json
{"id":"count","type":"integer","label":"Items","required":true,"when":[{"field_id":"branch","op":"eq","value":"Main"}]}
```

An OpenCode `external` field can offer a manual HTTPS link. Show the
destination and let the user explicitly confirm completion. Opening the
link or returning from a browser does not answer the field. The only
valid answer for an active external step is a user-confirmed boolean true.

```json
{"id":"auth","type":"external","label":"Verify","required":true,"url":"https://example.test/verify"}
```

## Writes

| action | Additional request fields |
| --- | --- |
| create | `agent,directory,text`, optional `model,options,attachments` (array of uploaded IDs) |
| reply, queue, resume | `session_id,revision,text`, optional `model,options,attachments` |
| reply, queue, resume for a follow-up | `session_id,revision,request_id,answers` |
| respond | `session_id,revision,request_id,decision`, optional `answers` object keyed by field id with typed JSON values |
| interrupt, interrupt_hold, close | `session_id,revision` |
| stop_task, interrupt_terminal | `session_id,revision,task_id` with the exact `stop_id` the user confirmed |
| steer, interrupt_send | `session_id,revision,text` |
| queue_edit | `session_id,revision,queue_id,text` |
| queue_remove, queue_now | `session_id,revision,queue_id` |
| queue_move | `session_id,revision,queue_id,queue_index` with a zero-based final index |
| queue_pause, queue_resume | `session_id,revision` |
| rename | `session_id,revision,title` |
| pin, mute, read, archive | `session_id,revision,enabled` (boolean). Read true marks read. |
| fork, handoff | `session_id,revision,text`, optional `agent` (required for handoff), `model,options,directory,attachments,through_message_id` |
| native_fork, rewind, rewind_files | `session_id,revision,through_message_id` (an eligible user message) |
| edit_retry | `session_id,revision,through_message_id,text` |
| upload (operation `upload`) | `attachment_id` (new lowercase UUID per file), `name,mime,offset,bytes,data,source_sha256`. Each chunk has a unique operation id. |

Text is UTF-8 up to 16 KiB. Files are limited to 16 MiB and four per turn.

For a turn with an explicit `model`, `options` may contain one or more of
`effort`, `speed`, `mode`. Only send advertised options, for example
`{"model":"sample","options":{"effort":"persistent","speed":"priority","mode":"plan"}}`.
Mode accepts `plan` and `default` when the adapter supports planning.
Effort and speed IDs are 1–64 ASCII characters, starting with an alphanumeric
character and otherwise allowing alphanumerics and `._:+/-`. Text-only reply
routes reject overrides. Omit both fields to continue a managed conversation
with its stored selection. A new explicit selection replaces the requested
settings. Include the current speed and mode to retain them when changing
effort. Only send settings to a compatible host. Never retry a submitted
operation without them to recover from a missing receipt.

**Legacy host read markers**

Clients maintaining reader-local activity positions skip this action.
For `read`, send the session's optional `read_revision` as the request's
`revision` when present. This opaque 64-character lowercase hexadecimal
value covers the session revision and the host's observed `updated_at`.
An active Codex turn can receive new output while its reply revision stays
valid. If the timestamp advances, the host rejects the old read marker
with `session_changed`. Refresh the session before a new decision. Never
retry the stale marker with the ordinary revision.

Other actions always use the ordinary session `revision`. Older clients
can still use that revision for `read`. Hosts that omit `read_revision`
cannot guarantee that a batch read preserves new output in an active
external Codex session with `text_only` set.

**Attachment transfers**

Send full 256 KiB blocks except for the last block. Use the same upload
ID, name, MIME type, total bytes and lowercase hex SHA-256 of the entire
file (`source_sha256`) for every block. The host permits the current
contiguous offset or any of the next three blocks. Up to four adjacent
blocks can arrive in any order. It charges gaps to the storage
budget and cannot expose the upload to a turn until the entire file has
been checked. Each upload receipt confirms its own operation and gives
the next **contiguous** byte in `offset`. A reordered block can return zero.
A status lookup returns the original receipt even if more data arrived.

After interruption, resolve each uncertain block using `status` and its
original operation ID before using `inspect` with action `upload_status`.
Resume at `offset`, skipping any stored blocks listed in `buffered_offsets`.
This sorted array contains up to three distinct offsets above the prefix
and within the four-block window. It is omitted when empty. The transfer belongs to the original Pair,
installation and source file for 24 hours. A missing status receipt never
authorizes redispatch. Only finalized uploads for this Pair can be sent.

Downloads require a reference from the session. The wire accepts no file
path as an attachment ID. The last block includes `blob_header`, the
padded standard Base64 encoding of the original metadata bytes (up to
2048 bytes). Before presenting a file verify that the attachment ID equals
the lowercase hex SHA-256 of the decoded header, a single zero byte, and
the ASCII lowercase hex SHA-256 of the entire file in that order. Discard
any resumed prefix on mismatch.

Fork and handoff start a new chat with a bounded, labeled copy of recent
conversation text. `through_message_id` ends this context at the selected
message or displayed fragment, inclusive. A missing selection fails with
`session_changed`. Without a selection the latest messages are used. Up to
12 KiB of recent user and assistant text is quoted. Original attachments,
tool output and pending permissions stay with the original conversation.
Interrupt stops the current managed turn. Archive changes the
workspace view. Close retires a managed conversation or asks an independently
verified native provider to end its own session.

### Mid-turn input and the managed queue

Show only advertised actions. An older client can continue to use `queue`
and `interrupt`. A newer client should let the user choose whether to keep
or discard pending work when both stop actions are available.

* `steer` adds plain text to a running managed Codex turn. The daemon binds
  the request to the original live reader and sends `turn/steer` with
  `expectedTurnId`. Only a matching native reply admits the message into
  history. A refusal never falls back to interrupting or queuing.
* `interrupt_send` requests a stop and schedules the supplied text before
  the remaining queue. The new message uses this operation ID. Its
  `queued` receipt can advance to `working`, then to a terminal outcome.
  Only a confirmed interruption admits the replacement. If the provider
  finishes normally in the meantime, the original turn keeps its actual
  result and the replacement is cancelled.
* `interrupt` discards pending messages. `interrupt_hold` pauses and keeps
  them. A successful stop prevents automatic advancement even if the
  provider finishes normally. For Codex, a matching RPC acknowledgement
  establishes acceptance. The separate terminal event establishes the
  outcome. A native refusal leaves the running turn in control. A lost
  acknowledgement yields `unknown`, blocks automatic advancement and
  preserves an explicit hold when the terminal event arrives.
* `queue_pause` lets the current turn finish and holds unstarted messages.
  The session reports `queue_paused:true` while it holds messages.
  `queue_resume` releases the queue in its current order. On an idle or
  stopped session the first pending message can start immediately.
* `queue_now` selects a single pending message by ID. On a running session
  it requests interruption first. When paused, other messages remain held.
  The promoted message keeps its original ID for status and history.
* `queue_edit` replaces text and preserves attachments and model options.
  `queue_move` places the item at the requested final position.
  `queue_remove` cancels just that item. A cancelled answer releases the
  original question if it has not reached the provider.

Use `inspect` with `queue_list` for the current ordered queue. Each item
has `id` (the original message operation UUID), `text`, `attachment_count`,
`editable` and optional `model`. A structured answer has `editable:false`
and empty text to protect the underlying response. Collect all pages
under one session revision and check that each ID occurs once and the
count matches `session.queued`. Reload on a changed revision. Each queue
write needs its own fresh operation UUID, even when it targets a previous
message using `queue_id`.

The submitting Pair controls its pending queue. An explicit pause stores
the content encrypted for that Pair in the host index. Credentials and
live grants stay out of the saved queue. Restarting the daemon never
sends held messages. Resuming requires an explicit request, fresh
authorization from the same Pair and a verified session. A queue cannot
resume into an unknown turn. Uploads retain their original 24-hour limit.
If an attachment has expired, remove the affected item and upload the
file again before submitting a new message.

For a queued message, including an `interrupt_send` replacement, `working`
means the daemon has assigned a worker. The worker may still be preparing
the provider. The prompt enters history and the directory preview only
after handoff to the provider. Until the matching user row appears or a
terminal receipt arrives, keep the queued indicator on the local message.

Before submitting a queued turn, the daemon allows up to three rounds of
grant checks within 12 seconds and the original gate deadline. Each round
uses the [ordinary grant check](runtime-business-v1.md#relay-and-execution-semantics)
and respects `Retry-After`. Only a temporary read failure can start another
round. If verification remains unavailable, the daemon seals the unsent
messages in order, including the current message, and reports
`queue_paused:true`. The current message returns to `queued` with its
original ID. If another Pair took ownership of the pending queue or all
eight positions filled during the check, the current message fails with
`runtime_cloud_grant_unavailable` and the pending queue stays paused.
Resume requires the same explicit request as a user pause. An explicit
denial, changed grant or uncertain provider handoff cannot trigger this
recovery.

### Native history and checkpoint recovery

For a managed Codex chat, intersect `session.actions` with the user message’s
optional `history_actions`. The message must be the first prompt of a
settled turn. An in-turn correction, a question response and a partial
message cannot select a turn. The daemon keeps the last 64 verified
mappings recorded with Codex 0.180.0 or later. Existing logs without
mappings keep the excerpt-based `fork`. History controls are unavailable
during a turn, with queued messages or after closing the chat.

The send receipt identifies a new managed chat with `parent_id` set to the
source. `working` confirms admission only. Query `status` with the original
operation ID to check the result. Each action performs a native
`thread/fork` with an explicit turn ID and verifies the child’s lineage,
directory and last turn. The host never rolls back the original chat.

* `native_fork` includes the whole selected turn, including later corrections
  in that turn. It opens the copy without sending a new message.
* `rewind` ends just before the selected turn. Both chats use the current
  project files. A rewind before the first turn opens an empty chat.
* `edit_retry` forks at the same point and submits only the supplied text
  as a new turn. Model, directory and attachment overrides are rejected.
* `rewind_files` requires its own explicit confirmation. It checks out the
  recorded pre-turn Git commit in a new detached worktree next to the
  original project and opens the rewound chat there. Never silently switch
  to this action or fall back to a shared folder.

The optional checkpoint records an existing commit ID on the host only.
It requires a clean Git root outside the home directory itself. Dirty or
untracked files, filters, sparse checkouts, submodules, incomplete checks and
timeouts can suppress it. Ignored files are not captured. An unavailable
commit, changed project or existing destination fails closed. An interrupted
checkout or fork can leave an independent directory or chat behind. The host
never removes an existing path, and a lost receipt does not authorize replay.

## Project tools

The same encrypted workspace frame carries project operations. For an
existing session, pass `session_id` and a nested `project` object. A caller
cannot supply a different project root. All paths are relative. The daemon
checks the original directory identity again and excludes symlinks, files
with multiple hard links, private state, hidden directories, common
credential files and dependency trees.

| Operation | Action | Fields inside `project` | Fields inside the response's `project` |
| --- | --- | --- | --- |
| inspect | project | optional `path,offset` | `directory,files,more`, and optional `branch,services` at the project root |
| inspect | search | `query` | Matching relative paths, optional `line,summary` and a truncation flag `more` |
| inspect | file, preview | `path`, optional `offset,version` | Document chunks |
| inspect | diff | optional `path,offset,version` | Status and tracked changes as document chunks |
| inspect | service | `port`, optional `offset,version` | A static text or HTML document |
| send | worktree | empty | The new absolute `directory` |

A `project` read without a session only browses directories under the
account's home for the new task picker. A listing page contains up to 64
entries with `path,directory?,bytes?`. Use the total count of entries read
as the next offset. Omitted arrays are empty. A search examines up to 4096
entries and 16 MiB of UTF-8 documents, returning at most 26 results. A file
in the account's home directory requires a more specific project root.

Documents return a `version`, `mime`, total byte count `bytes`, up to 32 KiB
of standard Base64-encoded `data` and `more`. Empty documents may omit
`data` and `bytes`. Repeat the original request with the same version and
next **byte** offset until `more` is absent or false. Discard partial results
on a version change. The iOS viewer caps documents at 16 MiB.

A service must already be listening on IPv4 loopback, belong to this user,
and have this exact project as its current directory. Discovery requires
`lsof`. The daemon issues a bounded GET of the root document with no cookies
or redirects. The viewer blocks scripts and remote subresources. No
arbitrary URL, proxy, shell or service start command is accepted.

`worktree` includes the usual top-level `revision` and operation UUID. It
requires the repository root and a committed HEAD. The daemon creates a
sibling detached Git worktree with an operation-specific suffix. Uncommitted
changes remain in the original checkout. A separate create request starts
the next task after the user reviews the new directory.


## Optional reminders

Managed completions, waiting requests and follow-up questions can notify the Pair that
started a turn. A muted session, an absent device decoder, disabled
notifications, a disabled event type or lost workspace authorization
suppresses that reminder. Before contacting the service, the host records
the initiating Pair, operation and original Runtime authorization generations
in a bounded completion intent. Connectivity failures leave it eligible for
recovery for up to one hour from completion. Retries keep the original event
identity, verify the current workspace grant and recheck session mute. The
same mute applies to reminders from an external Agent with a matching source.
An unavailable workspace index defers delivery until the mute can be checked.

Each completed managed turn keeps its own reminder, including the turn
before a queued prompt. The host reserves the reminder order locally and
starts the next prompt without waiting for notification delivery. For a
resumed Codex session, the host matches completions by Pair, conversation
and native turn ID. A hook or observer can report the same turn after the
next prompt starts without sending a second reminder to that Pair. Each
other eligible Pair can still receive its own reminder.

When a device reports inbox generation zero with notifications and the
turn-completion preference enabled, the host records that the reminder is
waiting for initial enrollment. Workspace and native completions can then
be sealed only for generation one and only within 90 seconds of completion.
An existing generation with a missing decoder remains ineligible. A network
failure alone leaves the original one-hour recovery period in place. Once
sealed, a reminder keeps its original expiry and inbox generation on retry.

The daemon sends one short-lived
[encrypted request link](protocol-v2.md#workspace-request-links) per
pending request ID while the request is still live. A tap resolves the
session within the same Pair and reads the current history. The user must
review and answer a current request in the Agent page. Push failure cannot
block an answer or resume a closed request.

For managed requests and observed external waits, the daemon may make up
to three delivery attempts after temporary failures, honoring `Retry-After`.
It rechecks liveness, the original workspace grant and notification settings
on each attempt. A repeat POST uses the same encrypted envelope, event ID
and source order. The sender stops at expiry or after 20 seconds for managed
requests and 10 seconds for an external observation, whichever comes first.
These links never enter the durable completion outbox.

For [external observations](agent-workspace-providers.md#notifications-for-manually-started-sessions)
each eligible Pair has its own delivery decision. The daemon retains the
original grant generations for completion recovery. A wait can open the
session without targeting an individual request. The client reads fresh
workspace state before offering any decision.

## Ownership and retention

The daemon refreshes an account index on a first list page. Conversation
identity includes the installation and API origin. Native records include
the project identity, Agent session ID and storage evidence where available.
The revised identity must match at the mutation boundary. An unchanged
title, matching directory or a new terminal alone cannot establish ownership.
Multiple paired devices share names, archive, pin, mute and read state.
Receipts and uploads remain Pair-bound.

A history read or a list read with `directory_mode` omitted or set to
`live` renews a 90-second observer lease. Offscreen refreshes,
activity index reads and reference picker reads leave this lease unchanged.
On supported, already installed adapters a live observer can receive a held request.
This lease never grants a response. The waiter needs the same physical
owner, current native cursor and confirmed workspace grant. Pi's external TUI
tool gate remains opt-in. The runtime never installs a hook or enables a
tool gate as a side effect of a list operation. Managed Pi permission
requests apply only to that private run.

A managed session can have one active turn and eight queued messages.
The daemon runs up to eight sessions at once. A queued turn rechecks the
original Pair and generation. Automatic advancement requires confirmed
completion. Explicit replacements follow the [mid-turn rules](#mid-turn-input-and-the-managed-queue).
When Codex reports an interruption, the session is `stopped`
and the original turn receipt is `failed` with `turn_interrupted`. The
daemon sends no completion reminder. Outside a held queue or confirmed
replacement, interruption, failure or an uncertain result cancels unstarted
messages with `queue_cancelled`.

The daemon stops accepting queued messages while it finalizes a turn.
If it cannot record the result, it releases the execution slot. On the
next successful read, an unresolved turn appears as `unknown` and its
unstarted queue is cancelled. A status query or write persists the
recovered receipts when storage permits. A failed enqueue cancels only
that message if its receipt was already on disk. Explicitly held messages
retain their receipts until release or removal. For ordinary unheld queues,
a durable follow-up reservation after restart proves that the host never
submitted the answer. The operation returns `queue_cancelled` and the
reservation is released. Other
unfinished claims become `unknown`. An interrupted active turn with unknown
outcome still cannot be replayed.

A receipt of `accepted` represents handoff to the native
interaction or reply path. Only native history can establish subsequent
execution or the final answer.

The private host store retains up to 2,048 indexed sessions. Managed
history keeps at most 4,096 recent messages and 12 MiB per session.
Before dropping old messages to meet the byte limit, the host moves
large tool bodies into the media cache. Once the cached files expire,
the call can still be listed but its details may be unavailable.
A single managed turn keeps a rolling window of up to 1,024 events.
When the window fills, the daemon preserves the latest text reply and
marks omitted events with a `system` message containing a `text` block
whose `state` is `truncated`.
A provider can impose a smaller native history window. Finalized uploads
can be selected for 24 hours. The shared 256 MiB media cache reclaims files
older than seven days on subsequent writes. Operation receipts have a
seven-day retention window. A missing receipt after expiry cannot prove
that a turn was never submitted.
