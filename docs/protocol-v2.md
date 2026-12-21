# Notification protocol v2

This protocol adds encrypted run state, recoverable
reminders and an opt-in native approval bridge. [Protocol v1](protocol-v1.md)
and its golden vectors are unchanged. Native target stdin frames still contain
only the v1 locator whitelist. The API cannot decrypt or execute approvals.

## Negotiation and identities

The management bearer explicitly enables the device with
`PUT /v2/devices/:device/capabilities` and
`{v:2,enabled:true,capability_generation:<expected>}`. The generation advances on
each successful change. Before constructing a new envelope, the Pair sender reads
`GET /v2/pairs/:pair/capabilities`: `v`, exact `pair_id`, `installation_id`,
`enabled`, `states`, `inbox`, `notifications_enabled`, `capability_generation`, `policy_generation`,
`expires_at` (60-second receipt), `policy:{turn_completed,needs_input,abnormal_end}`
and `approvals:{codex,claude,opencode,pi:false}`. Missing/malformed receipts or
network failure are unavailable, not permission to downgrade. An explicit old-API
404 or a complete disabled receipt permits v1 selection before admission. API
admission and delivery check the current capability generation again.

### Workspace request links

An eligible device can register `workspace_requests_v1:true` independently
of `unbound_completions_v1`. The sender requires an explicit true on a
fresh Pair capability receipt with notifications, v2, states, inbox and the
`needs_input` preference enabled. The sender rechecks the originating Pair's
workspace grant, live request and mute status. A missing or false capability
suppresses the notification. No older notification format is used.

A workspace link has outer kind `needs_input` and a lower-case 64-hex event ID
derived from the Pair, operation, session and request. Its encrypted body
contains `installation_id`, `source.session` scoped to that Pair, positive
`source.run_order`, `agent`, `session_id` (workspace handle), `run_id`
(initiating operation UUID), `stream_id`, `revision:1`, `v:2`, `occurred_at`,
`workspace_request_id` (lower-case 64-hex), `state` (`waiting_input` or
`waiting_approval`), `tools:[]`, `active_tool_count:0` and
`tools_truncated:false`. Expiry is bounded by both request validity and
180 seconds from occurrence. These links omit locators, approvals,
interaction hints, tool contents, question previews and summaries.
Open the [workspace](agent-workspace-v1.md) using `resolve` and verify
the current request before presenting a decision.

### Completions without a terminal locator

A compatible device registers `unbound_completions_v1:true` with its current
capability generation. The Pair sender checks the optional boolean on a
fresh capability read. Only true together with enabled v2 states and inbox
permits a Claude, OpenCode or Pi completion without a terminal locator.
An absent or false value suppresses this representation for that Pair.

The encrypted run contains `installation_id`, a Pair-scoped `source` and
`state:turn_completed`. The outer kind is `turn_completed` or a policy-reduced
`state`. It carries no locator, approval or interaction. The host retains
the local storage identity, input cursor and [reply proof](reply-v1.md).
Codex completions use the existing v2 inbox negotiation. Both a verified
shared daemon and an embedded foreground Codex TUI in a plain shell can
produce this representation. The latter must hold its exact root rollout.
Neither case requires a new decoder. The [reply v2](reply-v2.md) checks are
independent of notification delivery.

### Shared-daemon Codex questions

The optional device, inbox and Pair capability `codex_questions_v1` defaults
to false. After v2 activation a compatible App registers its decoder via the
authenticated device capabilities PUT with
`{codex_questions_v1:true,capability_generation:<current>}`. This additive
registration preserves the generation and all existing delivery policies.
Disabling v2 clears registration. Deploy the device capability migration and
API first, then update the App and CLI. Missing registration, disabled v2 or
missing states/inbox support suppresses this representation without a v1 retry.

The encrypted run uses `installation_id` with no locator, `source`, `agent:codex`,
`state:waiting_input` and an [interaction hint](interaction-v1.md). The outer
kind remains `needs_input` or its policy-reduced `state`. There is no reply
`summary`, approval, terminal destination or append grant. An encrypted
`needs_input` may include a [question excerpt](#question-excerpts). The event expires with its
request, within 300 seconds. A synchronous `question` always has the read-only
reason `codex_tui_attach_only_unavailable` or `complete_context_exceeds_limit`.
An accepted async call uses `followupMessage`. Each native call gets a separate
stream and stable occurrence derived from the domain, installation, canonical
home, thread, turn and tool-use ID. Completion and question receipts survive
either delivery order.

### Delivery policies

For [unified Pairs](remote-access-v1.md), send the committed
`?access_generation=<policy_generation>` on capability reads to obtain the
current native grants. The device protocol bit `enabled` and the Pair’s
delivery gate `notifications_enabled` have separate meanings.
[QuickCommand completion v3](notification-v3.md) uses its own capability
and policy generations on the v2 event route.

For legacy Pairs, `PATCH /v2/pairs/:pair/policy` is management-only and requires all policy and
approval fields plus the expected `policy_generation`. Abnormal end reminders
and mobile approval default off. Enabling one Agent's approval does not enable
generic needs-input reminders or another Agent. Since Agent identity is encrypted,
the API admits a v2 needs-input envelope for generic needs-input or an
enabled approval or interaction grant. The trusted CLI enforces the exact
Agent, kind and local permission.
Ordinary waits still obey generic needs-input. A disallowed reminder becomes a
state snapshot before encryption. v1 needs-input remains governed only by its
original policy.

For reminder delivery, the independent Pair gate `notifications_enabled` takes
precedence over every event kind, including tests, failed/interrupted events and
needs-input events permitted by an approval or interaction grant. An old sender
can use the existing envelope. API admission, delivery leases and retries enforce
the gate. Reopening preserves existing advanced preferences and grants. Neither
v2 protocol negotiation (`enabled`) nor the separate interaction capabilities
contract changes. State snapshots and inbox history keep their own semantics.
See the [Pair policy and mixed-version contract](protocol-v1.md#pair-notification-switch).

A run has an explicit native turn identity when available. Claude uses a durable
session-scoped random prompt cycle; a new prompt invalidates the prior cycle's
Stop/idle association. OpenCode/Pi adapter instances and run identities are scoped
to the loaded TUI, not claimed to survive process restart. Per-Pair stream IDs are
cryptographically random and stored only locally. Locator identity includes
installation, backend, namespace/incarnation, workspace and strong occupant.

Envelope event IDs are stable SHA-256 hex of `source_occurrence + NUL + pair_id`.
Terminal-bound Codex completion uses the same notify-derived occurrence as v1. A verified shared-daemon completion without a pane additionally scopes the stable occurrence to its native storage home before deduplication. OpenCode and Pi v2 occurrences bind the native event, session, event ID, adapter instance and logical storage/configuration namespace. The same event keeps its identity when its pane moves. Retrying an accepted/unknown v2 delivery never creates a second
v1 format. Stored envelope ID, nonce, ciphertext, kind and expiry are immutable;
incompatible generations fail closed. Deliberate downgrade requires disabling
capabilities and draining/terminating in-flight v2 deliveries first.

## Latest visible notice

New activity carries an encrypted `source` object with an opaque audience-specific `session` digest and positive `run_order`. A host assigns the order when it first records the run under its store lock. Within that run, `revision` orders events. An observed older run that finishes late retains its original order. The pair's visible head advances when a business reminder is frozen for that audience after policy negotiation. State-only activity, including a suppressed reminder, leaves it alone. The CLI checks the original event and envelope digest on new ordinary sends. The App retains the head independently of the archived row, including after the user deletes it. Old frozen decisions remain queryable.

When a managed Pi, Claude or OpenCode adapter supplies a verified native session file, transcript or local database, the CLI includes its filesystem device and inode in the logical session digest. Moving the same file to another pane or opening a hard link preserves the head. A copy with identical contents and native IDs has an independent head. Once a Pair receives a reminder in a physically identified session, any older configuration-only head for that Pair and native session becomes ineligible, even if a pending old envelope is encoded later. Pair delivery to one device does not retire another Pair’s visible head. A physically identified business reminder carries the configuration-only audience digest in the optional encrypted `source.retires` field. App and CLI persist this retirement with the new visible head. The App removes the previous record’s action entry on receipt and preserves the retirement across deletion, restart and late older arrivals. State-only updates omit the field. File paths and native storage identities stay local.

The original shared-daemon completion format continues to work without question registration. When no terminal is bound the authenticated installation and session identify a notice with no terminal destination.

## Envelope and authenticated plaintext

The exact outer fields are:

```json
{"v":2,"pair_id":"opaque","event_id":"opaque","kind":"needs_input",
 "stream_id":"opaque","revision":1,"capability_generation":1,
 "expires_at":2000000000,"nonce":"standard-base64-12-bytes",
 "ciphertext":"standard-base64-ciphertext-and-tag"}
```

IDs use `[A-Za-z0-9_-]{16,128}`. Revision and capability generation are positive
integers below JavaScript's maximum safe integer. Expiry is Unix seconds, after
admission and at most 24 hours ahead; CLI normally uses one hour. Kind is `state`,
`turn_completed`, `needs_input`, `failed`, `interrupted` or `test`. State uses
`PUT /v2/pairs/:pair/snapshots/:stream`; reminders use
`POST /v2/pairs/:pair/events`. Nonce is 12 fresh random bytes; AES-256-GCM uses the
existing Pair key and appends its 16-byte tag. Ciphertext including tag is at most
2400 bytes; this alone is not an APNs-size guarantee. Both the whole wire payload
and Foundation's conservative slash-escaped reserialization must fit 4096 bytes.
Reject oversize data; never truncate ciphertext.

AAD is the following UTF-8 sequence, LF-separated, **without** a trailing LF:

```text
mobterm/2
DOMAIN
PAIR_ID
EVENT_ID
KIND
STREAM_ID
REVISION
CAPABILITY_GENERATION
EXPIRES_AT
```

DOMAIN is `snapshot` for `state`, otherwise `reminder`. Numbers are base-ten
integers. All indexing/conditional-write metadata is authenticated. Independent
purposes get independent nonces. A reminder itself supplies the recoverable
latest snapshot, so the CLI does not send another snapshot at that revision.

Plaintext is `{v:2,locator?,installation_id?,source?,agent,session_id,run_id,stream_id,revision,state,
occurred_at,tools,active_tool_count,tools_truncated,approval?,interaction?,summary?,question_preview?}`. `locator` is the
existing strong locator. A verified Codex shared-daemon completion with no current terminal binding omits `locator` and carries the Pair installation ID in `installation_id` instead. Its `source` includes an opaque Pair-scoped logical session and integer run order. For shared-daemon completions, the host serializes the native current-turn confirmation and durable order assignment for the same logical session. A delayed callback first seen after a newer completion cannot claim a higher order. Per-Pair policy still determines which admitted completions advance that Pair’s visible head. The wire never includes the native store path, runtime socket or peer PID. This representation requires v2 inbox negotiation. It also applies when policy reduces the completion to state; it carries neither request nor approval authority. The CLI will not manufacture a v1 target if v2 is disabled. Agent is codex/claude/opencode/pi. State is starting,
running, tool_pending, tool_running, waiting_input, waiting_approval,
turn_completed, failed or interrupted. `occurred_at` is Unix seconds. Session,
run and tool identities are bounded to 256 bytes by adapters. `tools` has at most
32 entries `{invocation_id,category,status}`; category is shell/file/search/web/
mcp/other, status pending/running/succeeded/failed/interrupted/returned. A local
active set prevents one completed tool clearing other invocations. Completed
summaries are evicted as needed, and late tool-start reports cannot resurrect a
finished invocation. Wire summaries may omit rows to fit the size budget:
`active_tool_count` remains the true observed active count, and `tools_truncated`
indicates omitted rows, not lost terminal authority. Unknown/over-capacity
observations do not fabricate completion. Freshness is independent of state.

Optional `approval` contains only `request_id`, SHA-256 `digest` and `expires_at`.
It is stripped for Pair audiences lacking current approval eligibility. Full
commands, parameters, paths, reasons, prompts and transcripts never enter Worker
or APNs through this hint. `test` never contributes business unread.

The local run store atomically persists state plus bounded per-Pair sending
intents before networking. State intents coalesce; low-frequency reminders have
separate identities and use the existing durable outbox/lease mechanism after
format selection. Retention targets 128 runs: oldest terminal runs without unsent
intents are reclaimed first, retaining bounded 24-hour terminal/start tombstones
(within the run file byte budget) to reject late resurrection. Outbox records own admitted
reminders independently of retained run snapshots. If all ordinary slots are
unfinished, critical observations may use reserved overflow up to 512 total runs;
512 sending intents (at most 256 state intents) remain the hard queue bound.
Expired tombstones are pruned; there is no independent historical run count gate.
Exhaustion first attempts bounded delivery recovery and retries admission once,
then returns an explicit
retry-after-flush capacity error without overwriting prior responsibilities.
The run file alone uses compact JSON and an explicit 16 MiB read/write budget;
this reads valid previous-format files larger than the former 2 MiB reader and
compacts them on the next write. A legacy-only read retry is bounded at 32 MiB;
if its compact responsibilities still exceed 16 MiB, the source is preserved and
a capacity error is reported, never a silent clear or an unreadable rewrite.
Other JSON configuration retains a matching
2 MiB read/write limit. Oversize writes fail before atomic replacement. Private
permissions, no-follow reads and cross-process locks remain mandatory. Downgrade
must preserve the new run file: old CLIs cannot read a run file over 2 MiB.

Fresh business intents receive the first transport phase, then due durable
outbox records are retried fairly across Pairs, then coalesced state. Network
commands follow the [current command budgets](cli-reference.md#notification-api-request-deadlines),
including capability negotiation before a reminder. Completion/test/explicit outbox flush
commands may retry ordinary capability negotiation once on transient failures,
with jittered backoff and Retry-After respected within that budget. The retry wait
occurs outside the capability-cache lock; approval authorization remains fresh
and does not gain this retry. Short observation callers retain their
600 ms phase slices within the existing two-second deadline. A durable
per-phase Pair cursor interleaves up to four intents so failed capabilities
cannot pin every later flush to the same senders. All phases
inherit the native command deadline; short HTTP budgets reserve a proportional
local commit margin. State claims are persisted under a process-shared lock
before I/O (65-second crash lease), with at least two seconds between sends per
Pair and longer server Retry-After respected. Observation/encoding capabilities
are cached by exact origin/Pair/installation/credential for at most 60 seconds,
bounded to 128 cache entries. A capability 429 or 5xx with Retry-After
persists the delay across events. Approval inspect/decide/native consumption always
bypass this cache and fetch current authorization. API capability, state and
reminder routes have separate credential budgets while retaining aggregate abuse
limits. A later rich event or explicit `activity flush`/unfiltered `outbox flush`
resumes both intents and due outbox records, retaining event ID/nonce/ciphertext.
A running Runtime [also retries](protocol-v1.md#durable-delivery-ownership)
locally admitted reminders and snapshots, including intents awaiting
capability negotiation. Each pass selects up to four reminders and four
snapshots within its installation and API origin. A delayed v1 fallback
retains the original intent expiry. Hooks do not create an idle daemon.

## Inbox, ACK, legacy migration and badge

Management-only device endpoints are `GET /v2/devices/:device/snapshots`,
`GET /v2/devices/:device/inbox?cursor=0&limit=50`, exact
`GET /v2/devices/:device/inbox/:pair/:event`, and exact snapshot
`GET /v2/devices/:device/snapshots/:pair/:stream`. Snapshot storage is 24 hours,
128 runs/device. Inbox storage is independent of delivery outbox: seven days,
500 ciphertexts/device, at most 4 MiB envelope JSON. Pruning prefers read entries,
then oldest unread; it updates count/revision transactionally. APNs failure does
not read a retained reminder. Reading beyond delivery expiry does not extend
navigation or approval authority.

An inbox page carries a fixed `watermark`, `next_cursor` and ledger receipt.
Continue with that watermark, then retrieve later revisions. The receipt contains
device/environment, `enabled`, `capability_generation`, `cutover_at`,
`inbox_revision`, `minimum_cursor`, `unread_count`, `legacy_offset` and
`offset_revision` and `inbox_semantics:2`. A stale cursor receives
`full_sync_required`. Each list response includes `snapshot_consistent` and a
post-query ledger: only if every page is consistent and its revision equals the
fixed watermark can a completed cursor=0 scan prove an absent managed record was
removed. Changes during/between queries invalidate completeness; clients retain
local history and continue bounded synchronization, never creating deletion
tombstones from uncertainty. Older servers lacking this proof cannot authorize
absence-based local deletion.

`POST /v2/devices/:device/inbox/ack` accepts
`{request_id,events:[{pair_id,event_id,disposition}]}` (1–100 exact identities).
Disposition is read/dismissed/rejected/retention; repetition of a request ID must
have identical contents. Temporary missing keys or disk errors are not permanent
rejection. ACK/removal tombstones survive eight days plus cleanup lag. Local ACK
intent and local read/delete state must persist in one transaction before UI and
badge update. Reads, deletes and eviction do not decide an approval.

An exact `dismissed` receipt cancels outstanding Agent and Quick Command
delivery. A pending Agent event ends as `permanent_failed` with the
`event_dismissed` error. Pre-admission dismissal returns HTTP 422 for Agent
and HTTP 410 for Quick Command. Dismissal affects one event and leaves the
Pair active. Read receipts still permit delivery. A foreground replay of a
locally deleted, authenticated notification remains silent.

Inbox items expose a nullable `removal_reason`. Pair revocation
clears cloud ciphertext and operation authority, but reports `removal_reason:
"revoked"` to semantics-2 clients. Already authenticated local history remains
readable for its original retention period; its unread identity moves from the
server-managed set into the precise local legacy set. The service permits those
revoked identities in legacy offset, without re-enabling the Pair. Actual user
dismissed/rejected/retention ACK clears the reason and advances revision; read
clears legacy unread without pretending revocation was a user read. Old clients
retain their existing cleanup behavior. No revoked ciphertext is restored.

`PUT /v2/devices/:device/legacy` accepts expected `offset_revision` plus up to 500
exact local unread `{pair_id,event_id}` identities. The service excludes IDs
already admitted, and matching future admission removes the legacy identity
atomically. Legacy content is not uploaded. Device badge equals server unread
plus confirmed legacy offset; each actual APNs attempt computes the latest
absolute value (including zero). Test/state never add unread. App foreground
reconciliation spans origin/device/environment scopes. Multi-origin background
delivery, APNs reordering and offline reads can temporarily show an old or
single-origin count; instantaneous lock-screen consistency is not promised.

## Native approval over SSH

An explicitly enrolled Pair can also wrap a named request in the
[Runtime interaction channel](runtime-business-v1.md#notification-source-and-human-decisions).
It supports inspection, release, status and a limited set of decisions.
Tool execution approvals stay with the original Agent on that path.
The native approval command remains wire v3 under either Runtime grant.

On a legacy Pair, default-off local per-Agent opt-in accompanies remote policy. Unified Pairs use the [Pair-level remote-access profile](remote-access-v1.md) and its local commit. After an explicit
App change, `approval configure --stdin-frame` accepts
`{v:2,pair_id,agent,enabled,policy_generation}` and verifies the current remote
receipt before enabling. Local opt-in survives unrelated Pair policy updates;
every new request binds the current global policy generation. Configuration does
not prove the running Agent loaded or trusted a Hook. Codex may require `/hooks`
review; CLI never edits trust or feature flags.

Codex/Claude `approval wait --source AGENT` is a synchronous native PermissionRequest
Hook with a configured 130-second host timeout and an absolute request budget of
at most 120 seconds, including admission and delivery. Unsupported/oversize
requests, disabled policy, capacity exhaustion, timeout and cancellation return
no decision so native terminal flow resumes. Disabled hooks persist observations
and may start a short-lived `activity dispatch` child, then return without
waiting for HTTP. Its 12-second total budget includes at most 5 seconds of network
draining; see [dispatcher lifecycle](compatibility.md#codex-approval-and-observation-dispatch). Observation hooks
use a two-second command budget (Codex Interrupt host budget is three seconds).

OpenCode keeps one finite child per verified pending request, at most eight, with
a separate control path. After a decision, it re-queries the native pending
request, verifies exact contents/location/root and deadline, then calls official
`context.client.permission.reply` with `once` only in this legacy approval channel.
Legacy `deny` is rejected with `approval_batch_scope_requires_interaction`.
Batch rejection affects the session's pending permissions and is offered only by
[new interaction](native-interactions.md) after disclosing and confirming that
scope and rechecking the native pending list. Route changes, resolution, cleanup
or deadline cancel children. Legacy Pi UI prompt events are observation-only;
legacy form/free-input/unknown tools use the terminal. The separately enabled
interaction path has its own exact version and kind gates.

`approval inspect|decide|release --stdin-frame` uses the existing four-byte
big-endian length-prefixed JSON frame, maximum 16384 bytes. Inspect accepts
`{v:3,pair_id,request_id}` and returns request/digest/expiry/generation/state/agent,
`operation_json` and `allowed_decisions` (`["allow_once"]` for OpenCode,
`["allow_once","deny"]` for supported Codex/Claude requests). Inspect actively
checks the exact locator, live waiting process and current remote eligibility.
Inspection and decide/release use version 3 so old Apps cannot approve context
they do not display. New Apps reject old version-2 inspections; old clients and
old pending requests fall back to the terminal. Configure and encrypted v2
reminder hints are unchanged, as is the HMAC domain below. Upgrade App and CLI
together for mobile approval; wait for old waiters to expire before downgrade.
Only supported native operation structures up to 6144 bytes are accepted;
canonical full operation output is at most 8192 bytes. No truncation can enable
approval. Current Codex/Claude supported structures are Bash.command,
Codex apply_patch.command, Write.file_path/content, Edit.file_path/old_string/
new_string, and Codex canonical `mcp__server__tool` names with their complete
argument object. OpenCode uses the complete native PermissionRequest snapshot.

`operation_json` is exact UTF-8 JSON with sorted object keys recursively, native
JSON numeric tokens preserved, Go JSON escaping (including HTML characters), and
no insignificant whitespace. It binds agent, session_id, run_id, request_id,
native_request_id, full locator, context_version:3, tool_name, complete tool_input,
and the native top-level cwd for Codex/Claude (absolute, ≤4096 UTF-8 bytes, no
control/format characters). The exact directory bytes are bound; no shell cwd,
pane title or cached project name is substituted. OpenCode retains its complete
structured permission resource context, without inventing a cwd. Missing/invalid
required context returns no decision. It also binds
allowed_decisions, created_at and expires_at. App verifies SHA-256 of the supplied
bytes; it must not hash a Foundation reserialization. This is not a terminal
transcript. Unknown or truncated inputs cannot be approved.

Decide/release accept `{v:3,pair_id,request_id,digest,decision_id,action,
policy_generation,expires_at,proof}`. Action is allow_once/deny/release, with
legacy OpenCode deny refused as above. Derive
32 bytes using HKDF-SHA256: IKM = Pair encryption key, salt = UTF-8 pair_id,
info = UTF-8 `mobterm/approval/2`. Proof is standard Base64 HMAC-SHA256 over these
UTF-8 LF-separated fields with no trailing LF:

```text
mobterm/approval/2
PAIR_ID
REQUEST_ID
DIGEST
DECISION_ID
ACTION
POLICY_GENERATION
EXPIRES_AT
```

Private 0700/0600 state, no-follow file reads, cross-process lock and atomic
writes implement pending → decision_recorded → consumed/expired/cancelled/released.
One native request is shared across eligible Pair aliases; known native request
IDs deduplicate installation/agent/session/run/tool identity. Without a native
ID the identity is scoped to one random waiter, not falsely deduplicated by time.
Same decision ID/action is idempotent; another decision conflicts. Inspect/read
never decides. Release is no-decision, not deny. Disable of the last local
eligible Pair releases the waiter. Consumption rechecks target, live process,
deadline and current authenticated eligibility; an ambiguous consumed allow is
never replayed. API revocation and native consumption are not a cross-system
atomic transaction and cannot recall a decision already handed to the host.

A CLI advertising `approval_receipt_protocols:[1]` supports
`approval status --stdin-frame`. Sign the original v3 Pair, request, digest,
decision ID, policy generation and expiry with the separate action `status`.
Only the Pair that recorded this exact decision may query it. The response
echoes those identifiers, original action and state without the operation body.
The Pair must still authenticate at the server. The request need not remain
pending or eligible for a new decision. A missing or mismatched receipt leaves
delivery unknown and never permits a resend.

For OpenCode, each native permission produces one held interaction. A Pair
eligible for interaction approval receives its interaction hint. A Pair eligible
only for legacy approval receives the v3 projection of the same request, with
its own digest and only allow-once or release. Either wire claims the same
private record under the same lock. Final native authorization checks the
original deciding Pair's grant and the adapter rechecks the native permission.

Full operation JSON is scrubbed at terminal transitions; expired records are
scrubbed on next cleanup and receipts retained up to one hour after expiry for
idempotency. At most eight live requests and bounded receipt files are admitted.
SSH account control remains the trust boundary; a Pair ID alone is not proof,
and the HMAC does not isolate an attacker controlling that same remote account.
`decision_recorded` means submitted, `consumed` means handed to the native
consumer, not that the tool executed successfully. Never allow session-wide
permission, rewrite tool input, inject terminal keys or install permanent rules.

## Errors, vectors and rollout

Envelope/shape errors are 400; unauthenticated is 401; wrong Pair is 403;
capability/policy generation and same-revision content mismatches are 409;
revoked/expired Pair is 410; whole payload overflow is 413; independent quota is
429 with Retry-After. Server delivery receipts keep v1 state meanings. CLI SSH
approval failures are structured errors, distinct from the silent native Hook
output contract. Generation conflicts never justify an unproven alternate-format
replay.

Fixtures: `testdata/protocol-v2.json` authenticates all v2 indexing metadata;
`testdata/approval-v2.json` includes canonical operation bytes, digest and proof.
The same vectors apply to every implementation. Existing v1 vectors remain
unchanged. A new App with an old API retains local history, details and badge
correction without cloud recovery. Old CLIs stay on v1. Old adapter revisions
remain accepted with limited capabilities.

### Optional remote interaction reference

A run/reminder payload may carry `interaction` as defined in
[interaction wire v1](interaction-v1.md). Each business reminder freezes the
reference from its own event; aggregate run state cannot retarget an earlier
request. The optional hint contains no question/answer body. Legacy clients may
ignore it. Envelope/AAD/ciphertext/APNs limits do not change. Old approval and new
interaction hints must not create two actionable authorities for one request.

## Question excerpts

The optional top-level `question_preview` in a v2 `needs_input` plaintext
contains a bounded excerpt from the first native question. The only sources
are Codex `request_user_input` and accepted `request_user_input_async`, Claude
Code `AskUserQuestion`, and the first visible prompt of an OpenCode form
explicitly identified as a question. Pi extension dialogs do not supply a
trusted question field. The sender excludes options, descriptions, defaults,
answers, ordinary forms, tool inputs and plan contents. It checks the original
Pair, session, run, target, live request digest and access before encryption.
A shared-daemon Codex read-only audience must qualify for inspection of its
own request. This excerpt grants no inspection or response capability.

The field follows the same text, size and preview limits as `summary`. It
is omitted on v1 and state-only delivery. Only the frozen ciphertext retains
the excerpt in the outbox. Omit optional text before dropping any required
request or target data. Consumers use the field only for `waiting_input`
and the matching Agent and interaction kind. Older decoders ignore it. A
missing, invalid or oversized excerpt leaves the authenticated reminder usable.
Full requests still require [separate inspection](interaction-v1.md).

## Attributed response summaries

The optional top-level `summary` belongs to this authenticated activity/reminder,
not `locator`, and follows the [v1 text/privacy bounds](protocol-v1.md#optional-encrypted-message-summary).
The [v2 summary vector](../testdata/protocol-v2-summary.json) adds coverage without
changing original golden vectors, envelope versions or AAD. The `summary` field
carries a display excerpt separately from the activity's structural summary.

Codex uses this notify's `last-assistant-message` only after root-source admission.
Claude uses the current prompt cycle's cleaned Stop `last_assistant_message`,
confirmed by legal idle; tools resuming the cycle invalidate it. OpenCode reads
only the exact current root/run step's `assistantMessageID` from its official TUI
message cache. Pi caches this round's last assistant text until final non-aborted
settled. Missing fields/native text produce no excerpt. Raw request/approval
parameters are never serialized as notification summaries.

Run candidates, durable intent payloads and outboxes retain existing locks,
permissions and bounded cleanup. A later run or callback cannot replace a frozen
reminder. Before persisting an intent the sender reserves display budget, dropping
summary and then optional tool rows while retaining active counts. Encryption
checks 2400 ciphertext/tag bytes and actual whole APNs/Foundation serialization
with maximum badge; a revised plaintext receives a new nonce. Required identities,
state and request hints are never truncated, and an unfit core remains a capacity
error. There is no extra API interface, plaintext column or server summarizer.

App list, detail and permitted system preview show event status plus this
message's plain-text excerpt. Latest reported run state remains a separate detail;
completion means “this response ended”. The current App controls system previews independently of Agent and connection-name visibility. It preserves an explicit local choice and defaults to showing excerpts subject to system settings. Marker revision 2
records only actually displayed details, so consent withdrawal can retract the
matching delivered notification without changing history, unread state or grants.

### Historical full replies

The first accepted completion freezes the locally attributed assistant text
under its original installation/pair, occurrence, target and run identity.
The durable intent contains a private file reference, creation time and content
digest. The outbox transaction binds that reference to the actual final
envelope fingerprint, including when capability negotiation selects v1. Its
existing seven-day tombstone keeps the binding after successful handoff clears
the ciphertext. Retries and later rounds cannot choose a different body or
renew the retention window. Orphan private files left by an interrupted commit
have no readable event binding and count toward the same eviction limits.
An oversized, absent or failed optional body leaves the ordinary notification
eligible for delivery. Reading the original reply requires neither a live
terminal nor unexpired jump authority. A client can use a signed
[SSH read](protocol-v1.md#local-ssh-message-body-protocol-1) or separately
authorized [Runtime pages](runtime-business-v1.md#read-a-selected-notification-body).
