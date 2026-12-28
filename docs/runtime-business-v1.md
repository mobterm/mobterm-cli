# Remote Runtime business wire v1

This optional transport uses an outbound WSS connector for paired management,
notifications, native Agent actions, [managed conversations](agent-session-v2.md),
workspace directories and QuickCommand jobs. Trusted SSH remains available.
A running process, a paired device or a presence grant alone never
authorizes business requests. The cloud routes authenticated ciphertext; native
authorization, source verification and final execution stay on the host.

## Discovery and explicit consent

Installation status and `capabilities --json` advertise
`runtime_business_protocols:[1]` and the supported `runtime_capabilities`.
Check the [running daemon](runtime-presence-v1.md) separately. Support in an
installed binary, support in the active process and the Pair’s effective
grant can differ.

The existing trusted `daemon enroll --stdin-frame --json` request may additionally
contain a sorted, duplicate-free `capabilities` array drawn from the advertised names.
Omission or an empty array authorizes only presence, including when replacing an
older grant that had business capabilities. Changing the set requires a new
`grant_generation` and enrollment operation. An identical retry compares the
complete set. `revoke` clears both presence and business authorization. Re-enroll
with an empty capability set to retain presence while removing business access.
The enrollment receipt echoes the effective capabilities; absence means empty.

Relay binding consent and local consent must agree. Neither replaces the existing
per-Agent policy, native activation, source eligibility, lease or native endpoint
checks. A new controller credential is established when replacing the cloud grant.
Upgrading the CLI cannot add business rights to a presence-only grant.

## Capabilities and operations

The [host route table](../internal/cli/runtime_business_wire.go) accepts these
exact combinations. Use the domain column in `mobterm/runtime/<domain>/request`
and `mobterm/runtime/<domain>/receipt` for HKDF info and the first AAD field.
The outer wire stays at `v:1` for every row. The signed native request keeps
its own version. The [route fixture](../testdata/runtime-routes-v1.json)
lists each capability, operation and relay admission pool.

| Capability | Allowed operations | Domain |
| --- | --- | --- |
| [`agent.workspace/v1`](agent-workspace-v1.md) | `inspect`, `send`, `status`, `upload`, `download` | `agent-workspace/1` |
| [`agent.session/v1`](agent-session-v2.md) | `inspect`, `send`, `status` | `agent-session/1` |
| `agent.reply/v1` | `inspect`, `send`, `status` | `business/1` |
| `agent.append/v2` | `inspect`, `send`, `status` | `business/1` |
| `agent.interaction/v1` | `inspect`, `send`, `status` | `agent-interaction/1` |
| `agent.interaction/v2` | `inspect`, `send`, `status` | `agent-interaction/2` |
| `agent.interaction/v3` | `inspect`, `send`, `status` | `agent-interaction/3` |
| `management.access/v1` | `inspect`, `restrict` | `access/1` |
| `management.doctor/v1` | `inspect`, `send`, `status` | `doctor/1` |
| `management.integrations/v1` | `inspect`, `send`, `status` | `integrations/1` |
| `management.inventory/v1` | `inspect` | `inventory/1` |
| `management.lifecycle/v1` | `inspect`, `send`, `status` | `lifecycle/1` |
| `management.upgrade/v1` | `inspect`, `send`, `status` | `upgrade/1` |
| `notification.body/v1` | `read` | `notification-body/1` |
| `notification.delivery/v1` | `inspect`, `send`, `sync`, `status` | `notification-delivery/1` |
| `notification.source/v1` | `read` | `notification-source/1` |
| `quick.result/v1` | `read`, `status`, `cancel`, `page` | `quick-result/1` |
| `quick.execute/v1` | `send` | `quick-execute/1` |
| `quick.submit/v2` | `send` | `quick-submit/2` |
| `quick.submit/v1` | `send` | `quick-submit/1` |
| `runtime.status/v1` | `status` | `status/1` |
| `workspace.directory/v1` | `read` | `workspace-directory/1` |

Only `agent.reply/v1` and `agent.append/v2` use the shared reply handler.
Each interaction version needs its own explicit grant. A client holding
only v1 keeps the [v1 action set](#notification-source-and-human-decisions).
Upgrading the host or relay leaves existing enrollments unchanged.

## Read-only runtime status

A Pair needs a local and cloud grant explicitly listing `runtime.status/v1`. An
existing presence or messaging grant keeps its original scope. For this capability
the operation must be `status` and the entire inner frame must be `{"v":1}`.
The running daemon returns `{"ok":true,"result":{"v":1,"state":"running","running_version":"…"}}`.
It answers from the identified process without executing a command or reading an
arbitrary path. An unreachable connector cannot provide this receipt. Use a
trusted independent observation to diagnose a stopped process.

Use `mobterm/runtime/status/1/request` and `mobterm/runtime/status/1/receipt`
as the two direction domains in both HKDF info and the first AAD field. The rest
of the outer tuple, AES-GCM, nonce requirements, expiry and read-journal rules
follow the envelope below. The [status vector](../testdata/runtime-status-v1.json)
contains independent request and receipt samples. Deploy capability support on
the relay and host before granting it from a compatible controller.

## Installation inventory

`management.inventory/v1` accepts `inspect` with `{"v":1}`. The encrypted
result has `v:1`, `running_version`, `runtime_capabilities`, `service_level`
and optional `policy_source`, `install_generation` and
[`host_os`](cli-reference.md#local-remote-runtime-management). The same display
hint may appear inside the `status` object of lifecycle inspections and
snapshots. It stays inside the encrypted payload. Version-only
`runtime.status/v1` replies and snapshots keep their three fields.

The host supplies the generation only for a tracked official installation
whose current executable matches its recorded file identity. Inventory
alone cannot authorize an update, lifecycle change or additional capability.

On a connector that negotiated [Runtime change hints](runtime-presence-v1.md#optional-change-hints),
a fresh successful inventory inspection or lifecycle status inspection
can start a short-lived watch for this Pair. The `runtime.status/v1`
version read never starts one. Refresh through the original authorized
inspection after a hint.

## Doctor inspection and scoped repair

The `management.doctor/v1` grant uses `mobterm/runtime/doctor/1/request` and
`mobterm/runtime/doctor/1/receipt` for HKDF info and the first AAD field.
The host checks the current Pair and confirms this grant with the relay on
every request. Installing a newer binary keeps existing grants intact.

| Operation | Encrypted frame | Success result |
| --- | --- | --- |
| `inspect` | `{"v":1,"scope":"all"}` | Doctor v1 report for the host and the requesting Pair |
| `inspect` | `{"v":1,"scope":"agent","agent":"codex"}` | Scoped Doctor v1 report for Codex, Claude, OpenCode, Pi, Antigravity or Oh My Pi (`omp`) |
| `inspect` | `{"v":1,"scope":"agents"}` | Existing `status --agents-json` discovery, including local versions and integration health |
| `inspect` | `{"v":1,"scope":"diagnostics"}` | Integration health, selected Pair status and its own outbox counts for the advanced maintenance page |
| `inspect` | `{"v":1,"scope":"integrations"}` | Existing `hooks reconcile --check --json` inventory |
| `send` or `status` | `{"v":1,"operation_id":"…","expires_at":2000000025,"repair":{…}}` | `v`, original `operation_id`, `state` and, for `completed`, original `receipt` |

Use a lowercase UUID for the logical operation. Freeze the five fields of
the selected [Doctor repair](doctor-v1.md) and the Unix-seconds execution deadline after user confirmation. A new claim must occur before the original deadline and within 30 seconds of the host check. Status carries the original deadline even after expiry. The host
recalculates the plan from the local installation, current executable,
owned files and their current identities. Under the same lock as the native
write, it verifies the grant and saves the operation claim before applying
that single plan. Check integration state independently after the receipt.

When delivery is uncertain, submit a fresh authenticated `status` request for
the original operation and repair. Status never applies a repair. `unknown`
means that a durable claim exists without its final receipt. `not_seen`
also leaves the outcome unconfirmed. `expired` reports that the original deadline passed and no retained claim was found. Check current configuration with
`inspect`. An expired transport receipt, missing logical record or lost
reply never authorizes a new send. Logical records are retained for 24 hours
in a separate bounded private host journal, keyed to the original Pair and
input. A trusted caller using `doctor --operation status --stdin-frame` reads
that same result. The corresponding `send` path uses the same native claim.
A paired `inspect` supports independent readback after a transport failure. These commands accept a length-prefixed `{"v":1,"pair_id":"…","frame":{…}}` request
and verify the active cloud/local grant. Existing unpaired SSH/local Doctor
commands keep their previous semantics.

The [Doctor vector](../testdata/runtime-doctor-v1.json) gives synthetic
request and receipt ciphertext, AAD and plaintext for a selected repair.

## Agent workspace

Use the [workspace protocol](agent-workspace-v1.md) for native and managed
chat history, project reads, file transfers and user decisions. The grant
requires confirmed enrollment and an active Pair. Each command checks
`purpose=agent-workspace`. Notification preferences are independent.
Use `X-Mobterm-Agent-Workspace: 1` for upload and download POSTs and their
receipt reads. Upload uses Pro admission and download uses Basic. Each
has an independent relay pool. For an upload request or a completed
download receipt, encrypt the following byte sequence with the ordinary
request or receipt AAD and key:

1. Big-endian uint32 byte length of the metadata (1 to 8192).
2. UTF-8 JSON metadata, identical to the regular inner business payload
   with `data` removed from `frame` or `result`.
3. The raw block (1 to 262144 bytes).

The outer JSON envelope still carries Base64url ciphertext. A download
error and an upload acknowledgement use regular JSON plaintext. The
host reconstructs the native frame for the same validation and operation
identity on both SSH and Runtime.

The `sessions` and `session_send` journals retain a digest for 60 seconds,
covering the transport deadline without recording file blocks. A new
authenticated `status` request uses the original workspace operation ID.
A new read can use a fresh ID. A missing receipt never calls for a new write.

## Notification source and human decisions

The explicit `notification.source/v1` grant accepts only `read` and uses
`mobterm/runtime/notification-source/1/{request,receipt}`. The inner frame
has `v:1`, a `request` containing the original signed reply-v1 `latest`
frame and an optional `locator`. Without a locator, the host checks the
latest visible notice and challenges the original live observer. With a
locator, it matches the original host-stored locator hash before resolving
the exact existing occupant. Replacement is a structured `{"v":1,"status":"invalid"}`.
A successful probe returns the same validated locator as the native target
resolver. Selecting or attaching the terminal still uses the original SSH
or Mosh session. See the [source wire vector](../testdata/runtime-notification-source-v1.json).

`agent.interaction/v1` uses `mobterm/runtime/agent-interaction/1/{request,receipt}`.
Each encrypted frame has `v:1`, `family` (`approval` or `interaction`),
`command`, the original `event_id` and `envelope_digest`, and `request`
containing the existing approval-v3 or interaction-v1 native frame.

| Operation | Command | Native effect |
| --- | --- | --- |
| `inspect` | `inspect` | Read the original request and its eligible choices. |
| `status` | `status` | Query that request. Approval receipts require the original signed status frame. |
| `send` | `release` | Return the named request to its original terminal or Agent. |
| `send` | `decide` or `respond` | Single-request denial, question/form answer or cancellation, or elicitation decline/cancellation. |

The separate `agent.interaction/v2` grant keeps these operations and adds two
`respond` actions. OpenCode approval `deny` requires the confirmed, digest-bound
native denial scope. Claude `elicitation` can `accept` a supported form after
validation against the original fields. URL authorization stays in Claude.
The encrypted event frame uses `v:2` and the key and AAD domains become
`mobterm/runtime/agent-interaction/2/{request,receipt}`. The outer envelope
and the signed native request retain their existing versions. Upgrading the
software leaves v1 grants unchanged. See the [v2 wire vector](../testdata/runtime-agent-interaction-v2.json).

The separate `agent.interaction/v3` grant keeps v2 actions and adds `respond`
with `send_message` for an accepted Codex `request_user_input_async` call.
The host requires the original `followupMessage` event, a live native waiter
and current local and remote permissions. The waiter rechecks its original
thread and daemon before the single queue operation. The encrypted event
uses `v:3` and `mobterm/runtime/agent-interaction/3/{request,receipt}`.
The outer and signed native versions stay unchanged. See the
[v3 wire vector](../testdata/runtime-agent-interaction-v3.json).

For [Codex daemon questions](protocol-v2.md#shared-daemon-codex-questions)
without a terminal binding, v1 and v2 allow only `inspect` and `status`.
The v3 follow-up is the sole additional action for these questions.
Synchronous questions stay read-only. Without a v3 grant, an eligible
async message can still be initiated over trusted SSH. Once submitted,
query its status on the original decision without resending.

A decision goes through the native policy, source, target, expiry and
atomic claim checks. A Pi request still requires its native opt-in. The
original terminal owns tool execution approvals, plan acceptance and
free-standing follow-up messages. Notification
receipt checks use the Pair and the original envelope fingerprint saved by
the host. Each run retains up to eight recent snapshot bindings per Pair.
An outbox reminder must match its stored envelope digest. A runtime Decision retains its
own source fingerprint for later queries within native retention. A source
without verifiable evidence returns `notification_source_unconfirmed`.

The App stores a device-only query record before sending the Decision. It
contains the original identity, Decision ID and any signed query proof, and
excludes operation contents and answers. Reopening the detail queries the
same Decision over an authorized channel, including after notification
mute or process restart if the original Pair and host identity remain
valid. A missing receipt leaves the outcome unconfirmed. See the
[interaction wire vector](../testdata/runtime-agent-interaction-v1.json).

## Paired notification delivery

Grant `notification.delivery/v1` explicitly. The [delivery wire vector](../testdata/runtime-notification-delivery-v1.json) covers the status request and response. Both directions use the
`mobterm/runtime/notification-delivery/1/` prefix for request and receipt
key derivation and authentication. The host takes the Pair and destination
from the authenticated envelope. The controller supplies no destinations,
event contents, shell commands or credentials in the frame.

| Operation | Frame | Effect |
| --- | --- | --- |
| `inspect` | `{"v":1}` | Read this Pair’s bounded outbox summary |
| `send` | `v:1`, `operation_id`, `expires_at`, `action:"test"` or `"flush"` | Submit one test event or dispatch already eligible events for this Pair |
| `sync` | Same fields with `action:"refresh"` | Query receipt updates for events already handed off |
| `status` | The same original input, including the original deadline | Query the operation’s recorded outcome |

The `send` path confirms the connector grant with
`?purpose=notification-send` and the service enforces the Pair’s actual
notification permission. The host invokes the ordinary Pair-authenticated
delivery API with the original event ID and envelope. A test uses its frozen
operation ID as source identity. API handoff, APNs acceptance and user
confirmation remain separate states. A `sync` checks previously submitted
events even if the Pair's push subscription is currently disabled.

Each worker verifies its own grant before contacting the Pair API. The
two-second grant window includes the time taken to fetch the grant. After
a GET the host rechecks authorization before updating the local event. It
also obtains a fresh grant for the final queue summary after all workers
finish. A POST handoff remains recorded against its original claim even if
the later summary cannot be read.

The operation result has `v`, `operation_id`, `state` and, for `completed`,
a receipt with `pair_id`, `action` and the available native `event` receipt
or `outbox` summary. A failed native operation may include a bounded `error`
code. For `flush` and `refresh`, `runtime_delivery_summary_unconfirmed`
means the host processed the selected items but could not verify the final
counts. The receipt omits `outbox`. Use `inspect` for current counts.
An earlier item or recovery error takes precedence over this code. Neither
outcome establishes APNs acceptance or display.

The host keeps claims and receipts under the same bounds and expiry
rules as Doctor. The trusted SSH form `outbox operation send|sync|status
--stdin-frame` accepts the same paired wrapper as Doctor. After a lost ACK,
query the original action. Only an authenticated host `not_seen` within the
original deadline and unchanged authorization and run can recover the
missing claim for the same operation. A late or missing receipt cannot
establish physical display or authorize a second logical send.

## Read a selected notification body

The Pair must explicitly grant `notification.body/v1` locally and on the
relay. Its sole operation is `read`. Use `mobterm/runtime/notification-body/1/request`
and `mobterm/runtime/notification-body/1/receipt` as the corresponding HKDF
info and first AAD field. The inner object has `capability`, `operation` and
`frame`. Its frame has exactly two fields, `request` and `offset`.

`request` is the signed object accepted by `message read --stdin-frame`.
It contains `v:1`, `api_url`, `installation_id`, `pair_id`, `event_id`,
`envelope_digest`, `nonce`, `expires_at` and `proof`. Derive the native v1 HMAC
key from the 32-byte Pair key with HKDF-SHA256, the Pair ID as salt and
`mobterm/message-body/1` as info. HMAC-SHA256 covers that domain followed by the
origin, installation ID, Pair ID, event ID, envelope digest, nonce and decimal
expiry, joined by newline with no trailing newline. Encode the proof in padded
standard Base64. The signed request must expire within 60 seconds. See the
[native vector](../testdata/message-body-v1.json).
`offset` is a zero-based integer byte offset. Each read rechecks the grant and
uses the native outbox binding and original file integrity checks. The same event
can be queried with a fresh signed request and transport request ID. On each
new page request, the host reads `GET /runtime/v1/connect/:runtime/grants/:pair`
with its connector credential before opening local content. It matches both IDs,
the installation, the credential and grant generations, the enabled flag and
the explicit body capability. The local check accepts this authorization for
two seconds and rechecks the active epoch and grant under the native read lock.

The encrypted success result echoes `v`, `api_url`, `installation_id`,
`pair_id`, `event_id`, `envelope_digest`, `nonce`, `status` and `offset`.
For `status=available`, `byte_count`, `digest` and `expires_at` describe the
complete original body. `body_base64` uses padded standard Base64 and contains
at most 32,768 bytes before encoding, starting at `offset`. The offset must
be less than `byte_count`. An out-of-range offset yields `runtime_body_offset_invalid`.
Assemble bytes before decoding UTF-8, verify the full SHA-256 digest and honor
the original expiry. The native statuses `missing`, `too_large`, `denied` and
`unavailable` omit body data. The existing maximum source size is 512 KiB.
The [body page vector](../testdata/runtime-notification-body-v1.json) gives
independent encrypted request and receipt samples for the native fixture key.

## Strict encrypted envelope

Send UTF-8 JSON text messages, without compression, with exactly these fields:

| Field | Value |
| --- | --- |
| `type` | `business_request` or `business_receipt` |
| `v` | integer `1` |
| `runtime_id`, `request_id`, `run_epoch` | lowercase UUIDs |
| `installation_id`, `pair_id` | original opaque, case-sensitive identities |
| `credential_generation`, `grant_generation` | positive exact JSON integers |
| `stop_generation` | nonnegative exact JSON integer |
| `capability` | One explicitly granted capability from the discovery list above |
| `operation` | One of the [operations allowed for that capability](#capabilities-and-operations) |
| `issued_at`, `deadline` | positive Unix seconds; deadline is exactly 30 seconds after issuance |
| `nonce` | canonical unpadded base64url of a fresh 12-byte cryptographic nonce |
| `ciphertext` | canonical unpadded base64url of AES-GCM ciphertext followed by its 16-byte tag |

All integers must be at most 2^53−1. A new request is admitted only when
`issued_at <= host time < deadline`. Producers can conservatively issue five
seconds before their current clock; the deadline remains the signed issue time
plus 30 seconds. This consumes budget rather than extending a signed
deadline. `runtime_clock_skew` and `runtime_request_expired` never mean a mutation
is safe to resend. The handler's effective deadline is the earliest of the outer
deadline, original inner deadline, native grant/source lease and command budget.

Derive 32 bytes with HKDF-SHA256 from the 32-byte Pair key, UTF-8 Pair ID salt,
and direction-specific info from the [domain table](#capabilities-and-operations).
For example, both ordinary reply and Codex append use these strings.

- Request: `mobterm/runtime/business/1/request`
- Receipt: `mobterm/runtime/business/1/receipt`

AES-256-GCM uses the derived key. Construct AAD from the following UTF-8 strings,
each prefixed by its unsigned 32-bit big-endian byte count, in this exact order:

```text
direction-specific info
canonical HTTPS origin
runtime_id
installation_id
pair_id
request_id
credential_generation
grant_generation
run_epoch
stop_generation
capability
operation
issued_at
deadline
```

Numbers use unsigned decimal text without leading zeros. The protocol version is
fixed by the direction domain and `v=1` validation. Origin has a lowercase host,
no trailing slash, user information or default port. Nonces are generated with
cryptographic randomness across process lifetimes; test-vector nonces must never
be reused for real messages. Check the GCM tag before parsing the plaintext.

Request plaintext is `{"capability":...,"operation":...,"frame":{...}}`.
The inner capability and operation must exactly match the authenticated outer
values. For `agent.reply/v1` and `agent.append/v2` the frame is the unchanged [reply v1](reply-v1.md) or [append v2](reply-v2.md)
JSON object, including its original HMAC, source, Decision, policy, activation and
literal body. Pair, installation, origin and version must match the envelope.
No alternate commands, handler names, native paths or target selectors are accepted.

Receipt plaintext is `{"ok":true,"result":{...}}`, containing the original
handler's JSON, or `{"ok":false,"error":"fixed_code"}`. It keeps the
original request's tuple, capability, operation and timestamps while using the
receipt domain and a fresh nonce. A controller matches that exact outstanding
request and applies the parser for its capability and operation. A legitimate late receipt
can be verified after its request deadline or a later runtime restart; the old
deadline prevents new execution, not recognition of an already completed action.
Only the original pending owner can adopt that evidence.

The public [synthetic vector](../testdata/runtime-business-v1.json) contains exact
UTF-8 request/receipt bytes, ciphertext, AAD and derived keys. It was generated
independently of the Go implementation. Existing notification and reply HMAC
domains and vectors are unchanged.

## Relay and execution semantics

A Pair controller submits an envelope to
`POST /runtime/v1/pairs/:pair/requests`. An acceptance is
`202 {"request_id":...,"state":"accepted"}`. Query the same transport request
at `GET /runtime/v1/pairs/:pair/requests/:request_id`: `202` reports `pending`;
`200 {"request_id":...,"state":"ready","envelope":...}` contains a receipt.
A controller can add `X-Mobterm-Inline-Receipt: 1` to a read-only POST
(`inspect`, `read`, `status`, `page` or `download`). If a new request has a
receipt within the 400 ms wait, the POST may return the same HTTP 200 ready
response directly. Verify it exactly as for GET. A 202 still needs the normal
lookup. HTTP acceptance is never native acceptance or consumption.

The host journals an immutable request digest before invoking the handler.
Within the retention window, a duplicate must carry the identical encrypted
request. It can retrieve a saved receipt. An interrupted attempt without a
receipt remains `runtime_delivery_unknown`. Native source claims are shared
with SSH and all Pairs. A second Decision cannot reopen a claimed source.

For a [unified Pair](remote-access-v1.md), `agent.workspace/v1` checks the
enabled access profile independently of the notification gate. Other
`agent.*` inspections and sends require the standard profile and an open
Pair notification gate.
The original receipt and `status` can still be queried after a mute or native
access restriction if the transport grant and its generations remain valid.
A management grant by itself never enables Agent actions.

Immediately before a new native mutation claim, the host uses its connector
credential to read `/runtime/v1/connect/:runtime/grants/:pair`. The result must
match the current Pair, installation, runtime, credential/grant generations,
enabled status and capability. The final local source-claim lock also rechecks
stop intent, epoch, current Pair key and local grant, and accepts the cloud
snapshot for at most two seconds from the start of the successful GET.
The original Agent policy and native checks still apply. Cloud revocation
cannot recall an already accepted native action.

A transport failure, timeout, HTTP 408, 429 or 5xx can trigger one fresh
grant GET within the original operation deadline. The host honors
`Retry-After` and skips a retry that would require more than two seconds
of waiting. A denial, malformed grant or generation mismatch stops the read.
`runtime_cloud_grant_unavailable` reports a transient failure to verify
access. `runtime_cloud_grant_unconfirmed` covers rejection and mismatches,
and older hosts also use it for network failures. Neither result licenses
a resend or a switch to a different transport for the action.

For replies and human decisions, select a transport before claiming the immutable Decision.
Once a send might have been submitted, use the original request/Decision for
queries, including trusted SSH `reply status` where available. Do not regenerate
a Decision, change its body, resend through SSH, or interpret an expired relay
cache as proof of nonexecution. A relay failure does not remove the original
Pair/Agent policy API dependency of the SSH path.

After a Runtime restart, a fresh reply or append status request uses the current verified run
epoch and a new transport request ID. Its encrypted inner frame carries the
original Decision ID, source and response digest, plus the original client
message ID for append. The connector accepts a business envelope only for its
own run epoch. SSH and Runtime status read the same native receipt.

A relay can return HTTP 503 with `runtime_delivery_unconfirmed` when the
attempt was recorded and its connector send failed. The controller can GET
the original request ID within the receipt window. Older relays can report
a generic server error in this case. Neither response confirms native delivery.

## Bounds, lifecycle and compatibility

Outer HTTP/WSS JSON is limited to 256 KiB, decrypted request/receipt to 128 KiB,
and existing literal reply text to 16 KiB. Workspace upload requests and
download receipts allow 576 KiB outer JSON and 400 KiB plaintext, subject
to the tighter binary block and metadata limits above. The QuickCommand
`quick.execute/v1` and `quick.submit/v2` **requests** accept up to 2,112
KiB outer JSON and 1,536 KiB decrypted JSON for 1 MiB of original command
text. Their replies use the regular limits. The lifecycle receipt POST has a
separate 16 KiB body limit. Use the [presence limits](runtime-presence-v1.md#authentication)
for challenges and proofs.

The [connector handshake](runtime-presence-v1.md#connector-heartbeat) sets
a ceiling of N concurrent business requests. Workspace transfers may use
up to N−2 slots. Transfers, workspace inspections, directory pages, notification
body pages and job output pages together may use up to N−1. This keeps
room for an interactive read during transfers and for recovery, replies
and interaction decisions during reads.

Relay reads and transfers share a host scheduler with Agent workspace
requests over SSH. It starts with room for three operations. A completion
under one second opens another slot if work is waiting. A completion taking
at least two seconds halves the window, with a floor of two and a one-second
cooldown. Waiters can probe one additional slot every 150 ms up to the
ceiling while preserving the read and control reservations. Waiting counts
against the original deadline. A smaller window never evicts running work.
The socket reader, heartbeat and control requests bypass this queue.

Up to N additional refusal workers can authenticate and durably record encrypted
`runtime_busy` outcomes without invoking native handlers. A duplicate retains
its original outcome. If refusal capacity or storage is exhausted the
controller may receive no answer.
After a send may have crossed its claim boundary, even an authenticated busy
result permits only a query for the original Decision.

Each host scope uses seven independent journals. Each holds up to 1,024
attempts and checks request identity across all seven journals. Journals
that keep receipts reserve space for outstanding responses before
admitting another request. The relay has separate capacity limits.

| Host journal | Operations | Byte limit |
| --- | --- | ---: |
| QuickCommand output | `quick.result/v1` page | 4 MiB |
| Agent workspace reads | `agent.workspace/v1` inspect, download | 4 MiB |
| Agent workspace writes | `agent.workspace/v1` send, upload | 4 MiB |
| Mutations | Other `send`, `sync`, `cancel` and `restrict` | 4 MiB |
| Directory | `workspace.directory/v1` pages | 12 MiB |
| Reads | Other `read` operations, `runtime.status/v1` and inspections except reply, append and lifecycle | 4 MiB |
| Queries | Remaining `inspect` and `status` operations | 4 MiB |

The two Agent workspace journals and QuickCommand output journal keep only a digest for one minute.
The independent workspace operation record serves subsequent status queries.
In the other journals encrypted receipts and read correlations expire
after ten minutes. Mutation digests survive for 24 hours.
Earlier receipts retain their original location and lifetime, including status or body
receipts in a shared query journal and queries in the original send journal. New admissions reserve a share of each local journal for other Pairs,
including space for their maximum responses. The host associates new records
with their originating Pair. Historical tombstones without a known owner count
toward the total until their normal expiry. An old full journal can temporarily
refuse sends until its earlier attempts expire. A relay may also return HTTP
429 with `runtime_daily_limit` and a `Retry-After` delay for new work. The
original request lookup remains available under the current transport grant. New body pages and version reads cannot consume the native Decision query budget.
An inspect may establish a native append lease, and status may update evidence
for an existing Decision; their native lifetimes remain independent of query
correlation. Expired entries are
compacted on access and during idle operation of the local daemon. Cleanup
uses a single scope timer and preserves the original native claim. This transport retention is independent of the original
native source and replay stores, which remain authoritative. Transport files
contain no plaintext body, source, Decision or private native path.

Stop and grant changes serialize with the final source claim. Restart and upgrade
advance epoch/generation, so old unclaimed requests cannot revive. Before draining
a running scope with business grants, an upgrade verifies that the replacement
advertises business v1 and every granted capability. An incompatible image is
refused before replacing the executable. Disconnect
never schedules a retry of a mutation. Most handlers have a ten-second
budget within the signed deadline. Doctor and integration handlers can use
the remainder of the signed 30-second window for bounded probes. After
admission the worker watchdog follows the effective host deadline plus
eight seconds for recording results, returning receipts and scheduling.
The allowance never extends the original execution or write claim.
The daemon inherits only the trusted account's home/tool-search paths and
required TLS settings, never terminal selectors, SSH credentials or arbitrary
debug settings. Native targets come from original verified source records.

Grant business capabilities only when the App, CLI and relay support this
protocol and the user authorizes access. Disable the business grant before rollback and
preserve all native decisions, receipts and replay fences.

## Managed Agent integrations

A trusted Pair may separately grant `management.integrations/v1`. Its request and receipt key domains use `integrations`. A preview uses outer operation `inspect` and frame `{v:1,agent,action}`, where the agent is Codex, Claude, OpenCode, Pi, Antigravity or Oh My Pi (`omp`) (lowercase wire names) and the action is `install`, `reinstall`, `uninstall` or `finish_pending_install`. The result includes `v`, the host-generated opaque `plan` and the existing Agent `discovery` object.

Use `send` once with the same fields plus the original plan, UUID `operation_id` and `expires_at` (Unix seconds, within 30 seconds). The host resolves its own executable and configuration, checks installation and ownership, and claims the operation under the native configuration lock. `status` accepts the same frozen frame to retrieve the original `completed`, `unknown`, `not_seen` or `expired` result. A completed result carries the existing hook change receipt. Applications inspect the current configuration again before presenting success. Trusted SSH can present the same identity using `hooks operation inspect|send|status --stdin-frame` with the Pair and inner frame.

The host includes the local opt-out marker in the confirmation plan.
Uninstall disables batch setup and observation for that Agent. A successful
explicit install or reinstall clears this preference.

## Directory, account settings and existing jobs

On a negotiated connector, successful reads can start short-lived
[change hints](runtime-presence-v1.md#optional-change-hints). Hints select
the topic to refresh. Each read still requires its original explicit grant,
identity, request authentication and encryption.

### Workspace directory

`workspace.directory/v1` accepts `read`. The initial directory can use one
authenticated request and one grant check for both tools. Its encrypted
frame has the following shape.

```json
{
  "v": 1,
  "operation": "workspace.list",
  "tmux": {"tool": "tmux"},
  "herdr": {"tool": "herdr", "namespace": "default"},
  "offset": 0
}
```

The optional tmux `socket` belongs inside `tmux`. Both tools use the host
bindings below. The reply contains a single digest-verified page of up to
48 KiB with the [combined result](workspace-discovery.md#initial-workspace-list).
Only successful directories renew their individual change watches. Use
the original single-tool operation for each `page_required` result.
An older Runtime may return an authenticated `runtime_workspace_invalid`
error for this frame. Clients can then issue both individual reads on the
same Runtime. A denial, timeout or unverifiable reply cannot authorize a
retry over SSH.

For a single-tool read, the inner frame contains `v:1`,
`operation` (`tmux.discovery`, `herdr.list`, `herdr.probe` or `herdr.snapshot`),
`tool`, `offset`, and the applicable `socket` or `namespace`. Start at offset
zero without a digest. Each page returns `v:1`, `offset`, total `size`, the
complete SHA-256 `digest` and standard Base64 `data` for up to 48 KiB.
Send the same digest and a byte offset in multiples of 48 KiB for subsequent
pages. Verify the full directory within 4 MiB. Refresh on `server_changed`.
The host projects only directory fields from a Herdr snapshot.
For large single-tool reads a connector holds up to four immutable filtered
snapshots for 90 seconds each. Continuations must match the original Pair,
run, grant, credential and stop generations, tool selector, resolved target
and digest. Each page still needs a fresh grant. A cache miss re-runs
discovery and checks the same digest. A snapshot never authorizes attachment
to a terminal and is discarded when the connector closes.

For a custom executable or tmux socket, the account owner can create
`workspace-tools.json` in the CLI configuration directory with mode 0600.
The optional fields are `tmux` and `herdr` (absolute paths) and `tmux_sockets`
(an array of absolute socket paths). A configured executable takes precedence
over the service PATH. A caller can select a bound socket or specify the
exact executable path selected by the binding or service PATH.

If `herdr` is unbound and absent from the service PATH, Runtime checks
`$HOME/.local/bin/herdr` for the default `herdr` selector during directory
reads and change watches. The launcher must resolve to a regular executable
inside the account's home directory, owned by the account and writable by
neither group nor others. A broken PATH entry, permission failure or
unsupported version remains visible.
Runtime preserves the service PATH and does not source shell profiles.
See also [SSH discovery](workspace-discovery.md). Attachment still uses
SSH or Mosh.

### Native access

`management.access/v1` supports `inspect` and `restrict`. Both use the
[signed Pair access frame](remote-access-v1.md#ssh-exchange), including its
nonce and expiry. Disabling native access or removing an existing Pi gate
uses the saved operation ID and expected revision. Granting native access
requires trusted configuration over SSH.

### Foreground and background QuickCommand execution

Each submission grant permits **arbitrary command execution under the
installation account**. Disclose this authority before pairing. MobTerm includes
supported execution grants by default during trusted SSH enrollment and
respects later withdrawals on that Pair. Each grant requires host enrollment
confirmation and `quick.result/v1`. Changing an existing grant requires a
new enrollment. Use `quick.execute/v1` for foreground
tracking and `quick.submit/v2` for detached work. Both accept one `send`
with [submit protocol 3](quick-command-job-v1.md#submit-protocol-3).
The encrypted frame omits `challenge` and `submit_until`. Their values come
from the authenticated request ID and deadline. The worker checks the Pair,
account, grant, running instance and stop generation immediately before
reserving the job and launching its shell. Only the background operation
accepts a notification binding.

Verify the original job identity on an `accepted` or `not_started` receipt.
For protocol 3, a supporting daemon adds `page_limits: true` alongside
`state: accepted` in the encrypted `result`. This allows the client to set
`max_bytes` on [output pages](quick-command-result-v1.md#output-pages)
for that job, including zero to check status and renew the lease. If the
field is absent or the receipt is unavailable, omit `max_bytes` for
compatibility with earlier daemons.

An accepted receipt can also carry `page_tail: true` alongside
`page_limits: true`. Only when both are present may a client request
`tail: true` and an explicit positive `max_bytes` on a page to receive
the latest output after its cursor. Both options are inside the encrypted
frame and use the existing `quick.result/v1` page grant.

With a negotiated [QuickCommand stream](runtime-presence-v1.md#quickcommand-samples),
the daemon adds `page_stream: true` to this receipt. A [tail page](quick-command-result-v1.md#subscribing-to-running-samples)
can then carry `stream_frames` from 1 through 8 to request encrypted
running samples. Earlier clients can ignore these optional receipt fields.

After possible delivery, query the original request or job and never resend
the command over any transport. Use [output pages](quick-command-result-v1.md#output-pages)
to renew an active foreground lease. Existing job recovery remains independent
of submission grants.

See the [foreground](../testdata/runtime-quick-execute-v1.json),
[background](../testdata/runtime-quick-submit-v2.json) and
[output](../testdata/runtime-quick-page-v1.json) examples.

### Background QuickCommand submission

The explicit `quick.submit/v1` grant allows **arbitrary shell commands as
the installation account**. It follows the same trusted SSH enrollment
rules as the foreground and background grants above. It requires
`quick.result/v1` in the same grant and successful host confirmation.

Use `send` once. Its encrypted `frame` is the [native submission
object](quick-command-job-v1.md#preparation-and-submission) with `v:1` and
`submit_protocol:2`, omitting `challenge` and `submit_until`. The authenticated
outer `request_id` and `deadline` fill those roles. The original request digest
and result key are unchanged. For push, use the same Pair and API origin as
the envelope. Otherwise omit `pair_id`, `event_id` and `notification_authority`.
The entire plaintext envelope must fit in 128 KiB. See the
[wire vector](../testdata/runtime-quick-submit-v1.json).

The daemon checks both capabilities against the current cloud and local
grants. Its private worker verifies freshness, installation, stop generation,
epoch, Pair and grant under the same lock that reserves the job ID for SSH.
The command starts in the account home with a [minimal environment](quick-command-job-v1.md#runtime-execution).
No request field can select the worker, environment, shell or starting directory.

A successful `result` is the native receipt containing the full job identity
and `state:accepted` or `state:not_started` with an error. If the acknowledgement
is lost or uncertain, query the original job using `quick.result/v1` and its
result key. Never submit it again on either channel.

### Existing QuickCommand jobs

`quick.result/v1` permits `status`, `cancel`, `read` and [`page`](quick-command-result-v1.md#output-pages).
Send `identity`
(the [original result lookup](quick-command-result-v1.md#read-request)) and
`result_key` (the original 32-byte result key in standard Base64) inside the
encrypted frame. The host checks the installation, job and recorded key
digest. A job bound to a notification destination requires the same Pair.
A Runtime submission also requires its original Pair when push was omitted.
The result includes `v:1`, `server_time` and either the native `receipt` or
an `error` code. Open the encrypted output receipt with the original key.
A cancel response may still report a running job. Check the original job for
termination. This grant alone cannot start a job.

Only `status` with `receipt.state` equal to `running` may include a sibling
`live` field containing a [sealed output sample](quick-command-result-v1.md#running-output-samples).
It uses the same lookup identity and result key. The status request, native
`receipt`, `read` and `cancel` schemas are unchanged. The optional `live` field can be absent during handoff or
shutdown. Rate-limit full output reads to one per five seconds or slower
while viewing a job, and back off on capacity errors. Each encrypted reply
uses the ordinary query journal and replay window.

## Proactive runtime snapshots

The [connector handshake](runtime-presence-v1.md#connector-heartbeat)
requires `X-Mobterm-Runtime-Snapshot: 1` alongside the event, Runtime watch,
heartbeat and business capacity headers. The host verifies the complete echo before sending.

The host publishes on connection and renews after three minutes. Its local
IPC and consent checks wake one observer for installation, service policy,
generation and recipient changes. A connector selects at most 32 confirmed
Pairs, prioritizing lifecycle grants and sorting each group by Pair ID.
It sends at most 64 reports per UTC minute. Each Pair can receive only
one of the two forms below.

| Local grant | Capability and operation | HKDF info and first AAD field | Encrypted result |
| --- | --- | --- | --- |
| Lifecycle, including grants that also have status or inventory | `management.lifecycle/v1` and `inspect` | `mobterm/runtime/lifecycle/1/snapshot` | [Lifecycle status](../testdata/runtime-snapshot-v1.json) from a verified installation |
| Status without lifecycle, with or without inventory | `runtime.status/v1` and `status` | `mobterm/runtime/status/1/snapshot` | [Running version](../testdata/runtime-status-snapshot-v1.json) with only `v:1`, `state:"running"` and `running_version` |

One verified inspection supplies lifecycle recipients. A replacement
process reports its installed version after the official installer has
updated the image record. An untracked installation or a changed executable
cannot produce a verified installation snapshot. Status-only reports
read the version of the running process without checking the installed
image or service configuration. Inventory details require explicit inspection. An inventory-only
grant receives no snapshot. Adding inventory access to an existing status
grant preserves the minimal running version report.

Use the [encrypted envelope](#strict-encrypted-envelope) with
`type: "runtime_snapshot"`, a fresh UUID in `request_id`, a fresh nonce
and the corresponding Pair key. Set `deadline` to `issued_at + 300`.
Ciphertext including the tag is at most 32,768 bytes before base64url
encoding. The plaintext wraps the successful result in
`{"ok":true,"result":{…}}`. Both example vectors use the key in
[the business vector](../testdata/runtime-business-v1.json). Final
sealing rechecks the local consent, Pair, installation, run, credential,
stop and grant generations under the store lock. No business request or
receipt is created.

The relay checks active cloud authority on admission and again on read.
An owning device can opt in with the same header on
`POST /runtime/v1/presence` for up to 20 Pairs. An eligible item may
include a `snapshot` envelope. Validate the complete tuple, timestamp,
decryption and status identity. Ignore older reports and discard expired
data. Verify an independent [presence proof](runtime-presence-v1.md) for
the current run before showing the daemon as online. Use an authorized
inspection for missing details or to prepare maintenance. A snapshot cannot
authorize an operation or establish its outcome.

## Managed upgrades

An explicit `management.upgrade/v1` grant is independent of lifecycle,
inventory and presence. Both peers must support the route before enrollment.
A previous enrollment retains its original permissions until a new trusted
grant is confirmed. Request and receipt domains are
`mobterm/runtime/upgrade/1/{request,receipt}`.

1. Send `inspect` with `{"v":1,"action":"status"}`. The reply has the same
   verified host fields as a lifecycle inspection. Require a running official
   installation, a stable version, one verified configuration in use and
   one managing API origin. An administrator-managed installation must report Linux,
   `supervision_backend: "systemd"`, `service_level: "boot"` and matching
   installed and running versions. The host checks the current unit and
   existing noninteractive sudo permissions. Show the service interruption
   and sudo requirement when asking for confirmation.
2. Confirm the specific newer official release. Send one `send` frame with
   `v:1`, `action:"upgrade"`, `operation_id`, `installation_id`, `runtime_id`,
   `run_epoch`, `stop_generation`, `expires_at`, `current_version`,
   `install_generation`, `target_version`, `release_id` and `selected_agents`.
   The required `selected_agents` array lists the user-confirmed integrations
   in registry order (`codex`, `claude`, `opencode`, `pi`, `antigravity`, `omp`).
   Use `[]` to skip all integration changes. The host rejects unknown names,
   duplicates and out-of-order entries. The operation ID
   is a lowercase UUID. The release ID is the positive integer from the
   official release record, at most 2^53−1. Both version fields are stable
   `vX.Y.Z` tags. Admission and helper claim require a live signed envelope
   and a confirmation expiring within 30 seconds.
3. Read the original receipt. If delivery is uncertain, send `status` under
   the current authorized run with the exact original inner frame. Never
   repeat the upgrade. Local claims remain queryable for 24 hours.

A same-account worker can finish an accepted transfer after the admission
deadline. It verifies the repository identity, stable tag, release ID,
archive and platform, then runs the downloaded CLI in a private staging
directory. The new CLI inherits the installation locks and consumes a
one-time handoff bound to the original claim, old image, verified release
bytes and transfer deadline. It checks service and grant compatibility
and rechecks local and cloud authorization before draining the old process
and immediately before replacement. Each check allows one fresh grant GET
after a transient read failure within the transfer deadline. The two-second
freshness window starts when the successful GET begins. A retry never
extends admission or repeats a service command. The new CLI saves the
outcome in the original operation journal before the worker delivers the
receipt. A failed handoff never triggers a second download or an
alternative installation attempt.
The installed path, installation generation, Pair keys and grants remain in
place. The host verifies a new epoch, higher stop generation, running
version and relay connection. If verification fails it attempts to restore
the original image and service. A changed owner, explicit stop or other
conflicting change fences recovery.

The installer retains its ownership index. A recorded directory that is
provably absent no longer blocks the upgrade. If the directory reappears,
is redirected or cannot be checked, the host refuses the shared installation.
A status query for another API can reserve an identity without starting a
daemon. The host can disregard only an unused identity bound to the same
store with no Pair, grant, service, operation, run or held lifetime lock.
The host never activates its connector or changes those records during
inspection. It checks ownership again before swapping executables.

For a [Linux system service](install.md#system-service-upgrades) the
worker runs under the installation account independently of a user login.
The host checks the loaded unit, its account and `KillMode=process` before
stopping the main process. Only the verified unit's stop and start use
`sudo -n`. The service token stays in place and the new process receives
its own epoch at admission. A missing permission can return
`runtime_service_administrator_required`. A verified `inspect` refusal with
`runtime_shared_installation` can also offer a separate user-initiated SSH
check. Verify the target again and require fresh confirmation before any
update. Always resolve a pending online operation first.

Results carry `v:1`, the original `operation_id` and a `state` of
`accepted`, `executing`, `not_seen`, `expired`, `failed` or `completed`.
Completion includes `host` with the new verified status and
`integration_state` of `complete`, `attention`, `unsupported` or
`unconfirmed`. Integration reconciliation follows the verified replacement
and requires `hooks_reconcile_agents: 1` on the installed CLI. Only selected
Agents are eligible for installation or updates. An empty selection returns
`complete` without running reconciliation. The host preserves explicit
opt-outs, user changes and native trust decisions. A failed result includes an `error`
code. `runtime_upgrade_rolled_back` confirms restoration.
`runtime_upgrade_rollback_unconfirmed` requires inspection of the installed
image and service. A worker crash or loss of the service can leave the
operation unresolved. Recover through trusted host access if necessary.

## Installed service maintenance

A separate `management.lifecycle/v1` grant binds the same Pair, installation, credential generation and active run to service operations. Request and receipt domains use `mobterm/runtime/lifecycle/1/{request,receipt}`. An `inspect` frame has `v:1` and an `action` of `status` or `uninstall`. Status returns the verified official executable, platform, installation generation and local runtime projection. Uninstall returns the existing standard removal plan, including its native digest and route-retirement scope. A shared multi-configuration installation requires the trusted local management path.

After explicit confirmation, submit `send` once with `v:1`, the selected
`action`, `operation_id`, `installation_id`, `runtime_id`, `run_epoch`,
`stop_generation` and Unix `expires_at` within 30 seconds. The following
actions operate only on the verified running installation.

| Action | Effect |
| --- | --- |
| `stop` | Persist a manual stop. Starting later requires trusted SSH or local host access. |
| `restart` | Replace the running process and verify its new epoch. |
| `disable-supervision` | Require `supports_disable_supervision: true`. Retire the user service or disable the verified systemd system unit. Confirm a new detached process. |
| `enable-supervision` | Restore the same systemd system unit only if `system_supervision_disabled: true` on a running detached process with disabled policy. Verify boot startup, administrator policy and a new epoch. A new registration requires trusted host access. |
| `uninstall` | Confirm the preview's original operation ID and `plan_digest`. A plan with `requires_system_service_removal: true` includes removal of its verified Linux system unit even if disabled. |

A same-account worker rechecks the installed image, local intent and live
grant. A macOS worker uses a one-shot launchd job. A Linux user unit uses
a transient user job. A Linux system service needs a verified effective
`KillMode=process` for its independent worker to survive the operation.
On FreeBSD the worker runs independently under the installation account.
[System service controls](install.md#system-service-controls) require the
account's existing command-specific noninteractive sudo permissions.
Requests contain no system command, unit path or credentials. Changing
supervision through trusted SSH respects an existing manual stop.

After a stop, restart or change in supervision, the worker caches the final
encrypted receipt and submits it with the connector credential to
`POST /runtime/v1/connect/:runtime/receipts`. The relay verifies the
original `send` tuple, current grant, connection fence and ten-minute
receipt window.

Query the original request ID after a lost acknowledgement. The `status`
operation takes the frozen input and reads its durable record. After a stop,
trusted SSH can query the same record using
`daemon maintenance-status --stdin-frame --json` with `{v:1,pair_id,frame}`.
Starting a stopped runtime requires a trusted host action.

Standard uninstall may first return `accepted`. The device owner's original
retirement receipt verifies cloud withdrawal. To verify removal on the
host, check the exact private uninstall receipt and confirm that the
binary is absent. See [uninstall recovery](install.md#uninstall).
