# Native providers for Agent workspace

The [workspace API](agent-workspace-v1.md) uses one provider layer for the authenticated Runtime and the SSH fallback. The host reads native IDs, projects and transcript paths from its own stores. A phone sends an opaque session ID, revision and operation ID. Refresh the row after an action, honor its `actions` list and hide model and file controls for `text_only` sessions.

## Discovering model settings

The [model catalog](agent-workspace-v1.md#model-and-turn-settings) is a separate
inspect request. It does not create or resume an Agent conversation.

- Codex reads `model/list` from an app-server and checks collaboration modes.
  Persistent is an effort on eligible models. It can use substantially more
  tokens. Fast is a service tier, sometimes identified as `priority`.
- Claude Code reports standard aliases through SDK initialization in a disposable
  profile. Account availability may vary. The adapter rechecks requested options in
  the real process before sending user input.
- Pi uses offline RPC discovery for initialized profiles without detected legacy
  migration requirements. Pi can update its own model cache. Unsupported profiles
  keep the manual model entry.
- OpenCode, Oh My Pi and Antigravity use their native model listing commands.
  The live ACP session can supply additional options such as effort and planning
  after the initial task. The adapter only applies supported configuration IDs
  and checks the returned combination before prompting.

## Session ownership

| Source | Discovery and history | Input |
| --- | --- | --- |
| Codex shared App Server | Existing user-owned Unix rendezvous, verified peer image and birth, resolved home, `thread/loaded/list` and `thread/read`. `thread/turns/list` returns chronological items after pagination. | Idle threads accept `turn/start` on the same ID. A working thread with native direct input can accept a text queue entry. Waiting threads expose eligible native requests. Interrupt targets a verified turn ID. |
| Codex embedded terminal | A local rollout held by a Codex process remains under that process's control. | Only a verified foreground terminal with the same queue database and a completed last turn can receive a text queue entry. The helper checks the original executable and never resumes the open thread. |
| Claude Code, Pi and OpenCode terminals | Native session records and the current registered adapter owner identify a live session. | The adapter can receive text on its authenticated current opportunity. Routing and approval are independent of notification delivery. Missing or ambiguous ownership does not authorize terminal input. |
| Oh My Pi terminal | Top-level OMP JSONL sessions in a single project, following the active message branch. | Read history, fork or hand off to a new managed session. A second OMP writer can automatically fork to a different native ID. |
| Antigravity CLI terminal | Local summaries and transcripts with one verified project. | Read history, or explicitly fork or hand off the visible conversation to a new managed session. A transcript cannot establish exclusive ownership of the original terminal. |
| Persisted history | Codex rollouts, Claude project logs, the selected Pi message branch, and local OpenCode SQLite session tables. | Explicit resume opens the selected native session. The daemon checks project identity, file identity and revision before accepting a restored conversation. |
| Created or resumed in the app | The host stores typed updates and final replies under a stable session ID. | Codex uses App Server RPC. Claude uses bidirectional stream JSON. OpenCode, Oh My Pi and Antigravity CLI each run a private Agent Client Protocol (ACP) service. Pi uses a private RPC process whose built-in tools each require approval. |

Discovery does not launch an agent or resume dormant conversations. A Codex thread that is already loaded and waiting has to be subscribed to before its native requests can be replayed. Opening its details can establish this subscription. It sends no decision.

When a shared Codex thread is active or idle, reading history also reconciles the displayed state and available actions against the same App Server. The host checks the project, storage binding and current workspace revision before updating the directory. A concurrent change triggers a fresh read.

A working shared thread offers a text reply only when Codex allows direct input and the host can verify its running turn. The write revision binds the server, thread, storage, turn and available actions. Tool output can advance `updated_at` and the history sequence within the same write revision. The host rechecks the turn before calling `thread/queue/add` once. Throughout the handoff the terminal owns the live transcript. A rejected queue operation has its own receipt and leaves the running thread visible.

A complete Codex TUI `send_user_message_question_reply` user message appears as one text block per answer. The question occupies the first line, followed by a blank line and the answer. Short blocks use `name: "request_user_input_async"` so clients can display a card. Long answers paginate as plain text. Messages from other providers, code samples and assistant text keep their original format.

For an unclaimed asynchronous follow-up, a shared daemon history read can retire its reminder and unsent notifications. The original daemon identity, thread, transcript, call ID, question indexes and all titles must match. A file-only history read has no such effect. This check never sends an answer or changes an existing decision.

The client rechecks an exact request on submission. For a shared Codex question this includes the server instance, native thread, turn, item, RPC ID and request body. Native JSON-RPC responses retain the original ID, including numeric zero. `serverRequest/resolved` may be broadcast when another client wins a race. A submission receipt does not prove that a specific answer won. An acknowledged native queue submission is `queued` inside the provider and `accepted` in the workspace receipt. The public `queued` state refers to a message waiting in the daemon's own queue. Reconcile unknown outcomes through the original operation before attempting any further write.

## Child activity

The host projects child activity from the verified parent's native events
and saved tool calls. A display ID follows a native child when available.
Providers that only expose a launch use its call ID and batch position.
Child observations stay inside the parent history. Discovery skips separate
child transcripts. The host never opens a child to fill in missing parent data.
On explicit [live task inspection](agent-workspace-v1.md#individual-tasks-and-tmux-interruption),
supported Codex app servers can return direct children and background
terminals. A separate read verifies the child's parent and session before
requesting recent text or offering an individual interrupt. Only fresh
provider handles can authorize a stop. A tool result cannot supply one.

| Provider | Available evidence |
| --- | --- |
| Codex | App Server `subAgentActivity` and `collabAgentToolCall` items provide lifecycle and per-recipient snapshots. File history also recognizes paired spawn and wait results within a turn. |
| Claude Code | `Agent` and `Task` calls and their results. Live task notifications and progress must match a delegated call. A child's streamed prose and usage stay out of the parent reply. |
| OpenCode | The private ACP connection advertises `opencode/child-session-updates`. The host checks the root of each `opencode/session/child_update` and accepts [tagged parent updates](https://github.com/anomalyco/opencode/blob/dev/services/site/src/docs/content/cli/acp.mdx#child-sessions) on versions that use them. A saved tool may also identify a child through its session metadata. |
| Pi | Existing `subagent` tool calls and structured extension results, including parallel and chained tasks. The private RPC launch keeps its existing extension and tool restrictions. |
| Oh My Pi | Flat or batched [task](https://github.com/can1357/oh-my-pi/blob/main/docs/tools/task.md) calls. A structured result can identify the outcome for each child. |
| Antigravity | ACP and saved planner calls named `invoke_subagent`. A successful dispatch alone leaves the child outcome unconfirmed. |

## Notifications for manually started sessions

The installer offers optional integrations for manually started Agents. See [installation and upgrades](install.md) for ownership checks and
activation. App-created sessions use the native providers above. Private
stdio connections only carry events from their own process.

With a confirmed workspace grant, the daemon also watches these local sources
for external sessions. The `external_agent_events` capability identifies
support for this feature. Coverage depends on what each service exposes.

| Agent | Additional daemon source | Conditions |
| --- | --- | --- |
| Codex | [App Server](https://developers.openai.com/codex/app-server/) on the existing account socket | Check loaded threads and follow `turn/completed` and status changes on a verified user TUI root. Observation never calls `thread/resume`. An embedded TUI has no shared broadcast. |
| Claude Code | [Agent view](https://code.claude.com/docs/en/agent-view#list-sessions-as-json) via `claude agents --json --all` | Check active sessions about every five seconds and idle interactive sessions about every 15 seconds. With no live sessions the interval increases to two minutes, shortened by changes to the registration directory. A transition to idle requires a fresh, final assistant record in the matching local transcript. Short turns between samples can be missed. |
| OpenCode V2 | [Shared service event stream](opencode-service.md) | Verify the loopback peer, local registration, root session, database and execution. Private servers need the TUI plugin. |
| Pi, Oh My Pi and Antigravity CLI | No account-wide event source | Independently started sessions use their respective extensions or the Antigravity Stop hook. |

For an App reply that the host monitors through completion on a shared
Codex thread, the initiating Pair can also receive a reminder directly from
the monitor. A queue or acceptance receipt cannot trigger that reminder.
The monitor, native hook and observer share the same completion identity.
When an idle status precedes the final metadata, the observer briefly
rechecks that exact turn. Scanning loaded threads still requires a fresh
completion timestamp.

The daemon gives the installed integrations time to supply richer events.
It correlates events per Pair and session using a native turn, Claude prompt
cycle or OpenCode event/request ID. Claude idle notifications can arrive later,
so an observed completion with a matching Stop cycle waits up to 70 seconds.
For Claude and Codex waits without a shared request ID, correlation uses a
15-second window. This can merge closely spaced waits or miss a late duplicate.
The App can still receive a late actionable prompt after a generic hint.
A service disconnect, an unsupported CLI or an inactive daemon can leave gaps.
The installed integrations remain important for these cases, original terminal
navigation, message bodies and supported approvals. Screen contents, silence
and terminal escape sequences never trigger a reminder.

## Interactions and content

- A managed Codex turn can emit an `agentMessage` with `delivery: "async"` and structured `questions`. Only completed items on that exact monitored thread and turn can create a [follow-up](agent-workspace-v1.md#history-order-and-recovery). Availability depends on the model and native tool catalog. Plain asynchronous messages remain chat text. The host keeps up to 32 pending questions per session within 96 KiB of private index data. Each question can have up to 64 fields and 256 suggestions. Reopening the conversation after completion preserves pending questions. Reading an old rollout cannot create an actionable question. Terminal sessions keep their [native hook](native-interactions.md) route.
- For a pending managed question, the host checks user answers in the same verified native transcript on idle history or directory changes and before starting an answer turn. Each answer must match the original call ID, question index and title, allowing the native editor’s 512-byte title format. Two event formats for the same answer count once. An answer from another client can retire one field of a batch. The host rejects the stale submission and never sends a modified subset on the user’s behalf.
- Codex supports non-secret questions, command decisions, scoped turn permissions and validated MCP form schemas. A file-change prompt without the exact change permits denial or cancellation. A session-wide grant is never inferred from a one-time choice.
- Claude control requests support one-time decisions, single and multiple choice questions, and complete plans. A plan with missing text or additional grants cannot be approved through the workspace.
- OpenCode [ACP](https://opencode.ai/docs/cli/acp/) starts through `opencode acp` and uses stdio. Each idle child belongs to a single Runtime, Pair, project and session. Up to eight are retained for 90 seconds. The next turn reuses that child or attaches to the saved session via `session/resume` or `session/load`. Closing or archiving an idle session releases its child. A failed initialization can fall back to `run --standalone --format json` before submission. No fallback replays a submitted prompt.
- OpenCode's own project policies determine which operations need permission. The app can choose a native one-time decision for a tool with visible input. A rejection can affect other waiting permissions in that private session. The provider never selects `allow_always`. It supports typed `elicitation/create` forms with validated single or multiple choice and custom fields. Interrupt sends `session/cancel`.
- [Oh My Pi](compatibility.md#oh-my-pi) uses `omp acp --approval-mode always-ask --no-extensions` under the same private lease limits. The host uses the original ACP session ID on resume and sends leading slash commands as ordinary text. OMP applies its native tool policies. For an OMP tool approval form the workspace offers only a one-time approval with visible details or a denial. It never selects a remembered grant. Interrupt uses `session/cancel`.
- Antigravity CLI (`antigravity`) requires an existing sign-in on the host. For a trusted project, start [`agy acp`](https://antigravity.google/docs/ide/extensions/acp/) over stdio under the same lease and identity checks as OpenCode. The host sends the exact session ID on resume, negotiates attachments and applies an explicit model selection. An authentication failure returns `agent_unavailable`. A missing session returns `session_changed`. Neither starts a replacement conversation.
- Antigravity honors the account's permission settings. The workspace can display typed forms and single-choice questions. For permissions it only offers native single-use options, with approval requiring visible tool input. A tool reference without its input can only be denied. Interrupt sends `session/cancel`. Queued prompts wait for the preceding turn to finish because sending a concurrent prompt would steer the running turn.
- Pi [RPC](https://github.com/earendil-works/pi/blob/main/packages/coding-agent/docs/rpc.md) checks `get_state`, the requested session file and the native ID before submitting the prompt. Stream completion needs a prompt acknowledgment and `agent_settled`. Retryable errors and intermediate `agent_end` events leave the turn open. Interrupt sends `abort` and cancels pending dialogs.
- A managed Pi process disables extension discovery and MCP. It loads one temporary MobTerm extension for an authorized Pair. Its session and project handshake must succeed before the prompt is sent. Each read, search, edit, write or shell call needs its own native confirmation within 120 seconds. The phone sees the exact tool input. Expiry, revocation, changed input or an invalid approval blocks that call. Missing authority or an unavailable handshake selects `--no-tools`. This process leaves the installed TUI extension and its [separate consent](remote-access-v1.md) unchanged. The RPC bridge understands confirm, select, input and editor dialogs. The default isolated child only loads the confirmation gate.
- Codex 0.179 can omit custom tool calls from the App Server history. The reader fills gaps from the same physical rollout and turn, using call IDs to match parallel results and avoid repeating calls already present in the stream.
- Codex images may arrive inline, in a provider-owned generation path, through a deferred `thread/images/read` reference, or only in a saved `image_generation_call`. The last case requires the same stored thread and turn when merging with RPC history. Images are deduplicated within that turn.
- Explicit inline media blocks can contain PNG, JPEG, GIF, WebP, recognized audio or video, or PDF. Typed tool media is allowed. Terminal text, arbitrary paths, model output links and remote URLs never authorize downloads or host filesystem reads. The workspace attachment API applies session scope and byte limits.

## Reading agent output

The fields in [workspace history](agent-workspace-v1.md#history-order-and-recovery)
depend on the native source. Older records can lack details available during
a live turn. Plans, progress, retry messages, failures and public reasoning
summaries are display-only system messages. They never become an approval,
a final answer, a notification excerpt or part of the text handed to another
agent.

- Codex App Server publishes plan drafts and command output in place. The
  completed item supplies the authoritative text. Commands can include the
  working directory, exit code and elapsed milliseconds. MCP calls can
  identify the server. Only the public reasoning summary is read. Raw model
  reasoning, encrypted reasoning and unrelated thought events stay out of
  history. Saved web searches can be `WebSearch` items or `Extension`
  items with `kind` set to `web.search`. Both supply the query and any
  recorded results. Matching saved items can fill gaps in App Server history.
- ACP checklist updates replace earlier steps. A removed plan retires the
  existing card. For file edits, the host compares the supplied versions in
  memory and includes three lines of surrounding context. It never reads a
  path from a diff. Comparing inputs over 8 MiB or 200,000 newline characters
  yields a partial change without a computed patch.
- Claude tool images retain the tool role even if the same event carries
  the next user message. A matching tool result preserves the latest
  reported child summary and token usage. Pi can update shell output before completion.
  OpenCode can report exit status and timing in saved tool records.

Text blocks retain up to 512 KiB. Individual patches retain up to 4 MiB,
with a 6 MiB combined patch budget per message. Excess data is marked
partial, including changes omitted after the file limit. A known original
size counts UTF-8 bytes before sanitizing terminal controls. These limits
are independent of transport fragments and locally collapsed previews.

## Sending files

A finalized upload belongs to the sending Pair. The host verifies the upload digest before calling the provider. Native model capabilities and provider limits may be narrower than the transport limits.

| Provider | Input on a full conversation |
| --- | --- |
| Codex | Local images and recognized native audio, plus UTF-8 documents |
| Claude Code | Base64 image or PDF blocks, plus UTF-8 documents |
| Pi | Inline RPC images and quoted UTF-8 documents |
| Oh My Pi | Negotiated ACP images and embedded UTF-8 text up to 256 KiB per file. Other blobs would arrive as placeholders and are rejected. |
| Antigravity CLI | Negotiated ACP image, audio and embedded text or blob resources. |
| OpenCode | ACP image or embedded text/blob resources. The standalone fallback uses `--file`. |

Each file is limited to 16 MiB. A quoted UTF-8 document is limited to 256 KiB with a 512 KiB combined limit per turn. Only its sanitized display name and quoted content enter the prompt. Claude and Pi input frames must fit in 32 MiB. OpenCode, Oh My Pi and Antigravity ACP prompt blocks must fit in 30 MiB after encoding. Unsupported or excessive files reject the turn before dispatch. A text-only route cannot send a model override or an attachment.

## Read limits and validation

History reads are bounded. The discovery walker inspects up to 8,192 directory entries and 256 recent transcript candidates per provider. Each file gets a 128 KiB header scan. A Claude Code transcript can start with an inline image. To find its session ID and project, discovery reads complete records up to 32 MiB per file, with 64 MiB of additional reads shared across the scan. It skips oversized message bodies when extracting metadata. Partial records cannot establish a session.

For a directory preview the daemon can also inspect up to the last 16 KiB
of a verified transcript or the most recent Antigravity chunk. It applies
the history reader's message and branch filters. OpenCode uses a single
additional read-only query with a 200 ms budget for recent root sessions.
Unavailable previews do not block directory discovery. Claude Code can
switch projects within one transcript. A managed preview stops at the
first change of project, including when later messages omit the working
directory. If the 16 KiB window omits the start, discovery leaves that
preview empty. A history read can supply the reconciled preview when its
32 MiB window includes the beginning of the transcript.

An unreadable file or directory leaves only its own external conversations
pending. A completed scan of another directory can still confirm removals.
Pending rows show an unknown state with actions disabled. Across providers
the host retains up to 256 of the most recent ordinary pending rows, and
reclaims the oldest first when new sessions need space. Renamed, pinned,
muted or archived conversations keep their settings outside this cache.

File readers use up to the last 32 MiB. When matching these records to a managed history, the host first uses shared message IDs. For streams with separate IDs, it aligns complete turns by matching the prompt and final reply in order. The host reads the original files and checks OpenCode session ownership in the same read-only query as the messages.

Codex App Server history reads up to 256 turns and resolves up to eight deferred images per request within a 64 MiB RPC budget. The OpenCode reader uses the [local database path](https://opencode.ai/docs/cli/#paths), [V2 tables](https://github.com/anomalyco/opencode/blob/dev/packages/core/src/session/sql.ts) and [message schema](https://github.com/anomalyco/opencode/blob/dev/packages/schema/src/session-message.ts). It also understands legacy `session`, `message` and `part` tables. Its fixed read-only queries require the system SQLite shell or isolated system Python with SQLite. No server is started by those reads.

Oh My Pi defaults to `~/.omp/agent/sessions/<project>/<timestamp>_<uuid>.jsonl`.
The provider follows the configured profile and migrated XDG data root.
When Pi and OMP share a directory, the OMP v3 title slot distinguishes
their journals. Discovery excludes nested subagent logs, task forks,
other client origins and multi-root projects. History follows `parentId`
and honors an explicit `activeLeafId` on late usage entries. Reading a file
never starts ACP or opens a writer. Managed sessions retain their own ACP
binding and saved messages when OMP rewrites the underlying journal.

For Antigravity, the host reads up to 256 recent top-level rows in
`~/.gemini/antigravity-cli/conversation_summaries.db`. Each must have a
single local workspace URI, a UUID and corresponding ordinary JSONL logs in
`brain/<uuid>/.system_generated/logs/`. The reader supports `transcript.jsonl`
and up to 256 chunks in `chunks/transcript/`, bounded to the last 32 MiB. It
projects explicit user requests, model replies and named tool calls.
Full diagnostic logs,
subagents and ambiguous projects are omitted. Discovery never invokes
`session/load`. A matching managed conversation keeps its saved history and
original ACP binding even when the native logs rotate.

Run the synthetic provider checks from the CLI repository.

```sh
go test -race ./internal/cli -run '^Test(WorkspaceProvider|ConversationProviderResults|CodexQueue)' -count=1
```

On Darwin the optional native fixture accepts the digest-pinned standalone Codex 0.180.0 binary for x86_64 or arm64. It gives each run an empty home and a loopback Responses model. The real TUI and managed native children run with network and home-directory restrictions. An independent observer verifies the waiting state and completion of the same turn. The fixture checks that a remote TUI receives an answer to the original question, rejects a stale answer and continues on the same thread. Another run checks managed create, question and reply. Both feeds include an image recovered from the stored turn. A third run exercises a foreground embedded TUI and its original queue. The `working` run holds a shared TUI turn at the model, submits a reply through the encrypted relay fixture, checks its receipt through the local channel and verifies consumption by that TUI. The working case requires [tmux 3.8b on PATH](validation.md) and uses a private server with an empty configuration.

```sh
python3.12 -IB tests/codex_workspace_fixture.py --native /absolute/path/to/codex
```

Use `--mode queue` to exercise [managed queue controls](agent-workspace-v1.md#mid-turn-input-and-the-managed-queue).
The loopback model holds the first request open while the client steers
the active turn, queues a follow-up and interrupts with retention. The
daemon changes epoch before the client explicitly releases the queue.
The fixture checks the original thread and one follow-up submission.

Use `--mode tasks` to verify live inspection and interruption of a direct
Codex child. The loopback model asks Codex to spawn a child and holds
both turns open. The test reads the child transcript and interrupts the
child through the relay, then confirms that the parent is still running.

Use `--mode history` to exercise [native history](agent-workspace-v1.md#native-history-and-checkpoint-recovery)
independently. This run checks the child thread, its prompts, the on-disk
contents of an isolated worktree, duplicate operation receipts and the
edited retry as seen by the local model. All commits and checkouts occur
inside the temporary fixture.

Two additional opt-in Darwin fixtures use new temporary homes and a synthetic local model. Pi 1.12.0 verifies one allowed read, a refused read on the same session, and abort. OpenCode 2.7.0 verifies a native permission, a question answered through its form, child reuse, saved history, process release, resume and cancellation. The OpenCode binary is pinned to the npm x64 package digest. Its private ACP service requires a loopback port. The fixtures deny access to `/Users` and outbound connections beyond loopback.

```sh
scratch=$(mktemp -d /tmp/mobterm-fixtures.XXXXXX)
npm install --prefix "$scratch" --ignore-scripts --no-audit --no-fund @earendil-works/pi-coding-agent@1.12.0 @opencode/cli-darwin-x64@2.7.0
MOBTERM_PI_FIXTURE_CLI="$scratch/node_modules/@earendil-works/pi-coding-agent/dist/cli.js" \
MOBTERM_ACP_FIXTURE_CLI="$scratch/node_modules/@opencode/cli-darwin-x64/bin/opencode" \
go test -race ./internal/cli -run '^TestWorkspaceProvider(Pi|ACP)IsolatedFixture$' -count=1
```

The optional Antigravity CLI 1.6.6 Darwin x64 fixture verifies the official
binary digest, ACP handshake, advertised input capabilities, unauthenticated
session rejection and process shutdown. It uses an empty home, denies network
access and sends no model prompt.

```sh
MOBTERM_AGY_FIXTURE_CLI=/private/tmp/mobterm-fixtures/agy \
go test ./internal/cli -run '^TestWorkspaceProviderAntigravityIsolatedFixture$' -count=1
```
