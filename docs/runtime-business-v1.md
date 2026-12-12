# Remote Runtime business wire v1

This optional transport uses an outbound WSS connector for paired management,
notification, native Agent, workspace directory and existing job operations. Trusted SSH remains
available. A running process, a paired device or a presence grant alone never
authorizes business requests. The cloud routes authenticated ciphertext; native
authorization, source verification and final execution stay on the host.

## Discovery and explicit consent

Installation status and `capabilities --json` advertise
`runtime_business_protocols:[1]` and `runtime_capabilities` containing
`agent.append/v2`, `agent.interaction/v1`, `agent.interaction/v2`, `agent.reply/v1`,
`management.access/v1`, `management.doctor/v1`, `management.integrations/v1`,
`management.inventory/v1`, `management.lifecycle/v1`, `notification.body/v1`,
`notification.delivery/v1`, `notification.source/v1`, `quick.result/v1`,
`runtime.status/v1` and `workspace.directory/v1`. Runtime status reports the same protocol
support separately from any Pair's effective grant.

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
Older presence-only clients never acquire business rights by upgrading the CLI.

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

## Doctor inspection and scoped repair

The `management.doctor/v1` grant uses `mobterm/runtime/doctor/1/request` and
`mobterm/runtime/doctor/1/receipt` for HKDF info and the first AAD field.
The host checks the current Pair and confirms this grant with the relay on
every request. Installing a newer binary keeps existing grants intact.

| Operation | Encrypted frame | Success result |
| --- | --- | --- |
| `inspect` | `{"v":1,"scope":"all"}` | Doctor v1 report for the host and the requesting Pair |
| `inspect` | `{"v":1,"scope":"agent","agent":"codex"}` | Scoped Doctor v1 report for Codex, Claude, OpenCode or Pi |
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

A decision goes through the native policy, source, target, expiry and
atomic claim checks. A Pi request still requires its native opt-in. The
original terminal owns tool execution approvals, plan acceptance and
free-standing follow-up messages. Notification
receipt checks use the Pair and the original envelope fingerprint saved by
the host. Each run retains up to eight recent snapshot bindings per Pair.
For older reminders the host can use the authenticated body, reply, visible
notice or retained envelope. A newly recorded runtime Decision retains its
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

The operation result has `v`, `operation_id`, `state` and, for `completed`,
a receipt with `pair_id`, `action`, and either the native `event` receipt
or `outbox` summary. A failed native operation may include a bounded `error`
code. The host keeps claims and receipts under the same bounds and expiry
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
| `operation` | Agent and Doctor routes accept `inspect`, `send` and `status`. Installation inventory accepts `inspect`. Runtime status accepts `status`. Notification body accepts `read`. Delivery accepts `inspect`, `send`, `sync` and `status`. Source accepts `read`. Native human interaction accepts `inspect`, `send` and `status`. |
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
and direction-specific info. The Agent routes use:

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
values. For Agent capabilities the frame is the unchanged [reply v1](reply-v1.md) or [append v2](reply-v2.md)
JSON object, including its original HMAC, source, Decision, policy, activation and
literal body. Pair, installation, origin and version must match the envelope.
No alternate commands, handler names, native paths or target selectors are accepted.

Receipt plaintext is `{"ok":true,"result":{...}}`, containing the original
handler's JSON, or `{"ok":false,"error":"fixed_code"}`. It keeps the
original request's tuple, capability, operation and timestamps while using the
receipt domain and a fresh nonce. A controller matches that exact outstanding
request and still applies the original reply parser. A legitimate late receipt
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
HTTP acceptance is never native acceptance or consumption.

Only `agent.reply/v1` inspect/send/status and `agent.append/v2`
inspect/send/status dispatch to the shared native reply handler. The host journals
an immutable request digest before invoking it. Repeated request IDs must carry
identical ciphertext during their retention window and return the saved encrypted receipt; interrupted attempts
remain `runtime_delivery_unknown`. Native source claims are shared with SSH and
all Pairs. A second Decision cannot reopen an already claimed source.

Immediately before a new native mutation claim, the host uses its connector
credential to read `/runtime/v1/connect/:runtime/grants/:pair`. The result must
match the current Pair, installation, runtime, credential/grant generations,
enabled status and capability. The final local source-claim lock also rechecks
stop intent, epoch, current Pair key and local grant, and accepts the cloud
snapshot for at most two seconds. The original Agent policy and native checks
still apply. Cloud revocation and native execution are not a distributed atomic
transaction; an already accepted native action cannot be recalled.

A controller must select a transport before claiming its immutable Decision.
Once a send might have been submitted, use the original request/Decision for
queries, including trusted SSH `reply status` where available. Do not regenerate
a Decision, change its body, resend through SSH, or interpret an expired relay
cache as proof of nonexecution. A relay failure does not remove the original
Pair/Agent policy API dependency of the SSH path.

After a Runtime restart, a fresh status request uses the current verified run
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
and existing literal reply text to 16 KiB. Presence retains its separate 4096-byte
limit. The connector runs at most four business handlers concurrently and has no
unbounded work queue. One additional refusal worker can authenticate a new
request and durably record an encrypted `runtime_busy` without calling a native
handler. A duplicate retains its original outcome. If the refusal worker is
occupied or cannot confirm admission, the controller may receive no answer.
After a send may have crossed its claim boundary, even an authenticated busy
result permits only a query for the original Decision.

Per host scope, native sends, native Decision queries (inspect/status), and
read-only runtime version, body and Doctor inspection requests have three separate admission budgets
of 1,024 attempts and 4 MiB each. Each reserves response space before
admission. Query IDs and encrypted receipts expire after ten minutes. Send
digest tombstones survive for 24 hours. Every journal checks request identity against the other pools before admission.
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
never schedules a retry of a mutation. Handler work has the smaller of its signed
deadline and a ten-second budget; result persistence has a separate bounded cleanup
window. The daemon inherits only the trusted account's home/tool-search paths and
required TLS settings, never terminal selectors, SSH credentials or arbitrary
debug settings. Native targets come from original verified source records.

Older Apps/CLIs continue to use presence or trusted SSH. Do not grant business
capabilities until both sides advertise this protocol. Deploy the compatible relay
schema and routes before enabling compatible clients; installing code alone is
not deployment or user consent. Disable the business grant before rollback and
preserve all native decisions, receipts and replay fences.


### Managed Agent integrations

A trusted Pair may separately grant `management.integrations/v1`. Its request and receipt key domains use `integrations`. A preview uses outer operation `inspect` and frame `{v:1,agent,action}`, where the agent is Codex, Claude, OpenCode or Pi (lowercase wire names) and the action is `install`, `reinstall`, `uninstall` or `finish_pending_install`. The result includes `v`, the host-generated opaque `plan` and the existing Agent `discovery` object.

Use `send` once with the same fields plus the original plan, UUID `operation_id` and `expires_at` (Unix seconds, within 30 seconds). The host resolves its own executable and configuration, checks installation and ownership, and claims the operation under the native configuration lock. `status` accepts the same frozen frame to retrieve the original `completed`, `unknown`, `not_seen` or `expired` result. A completed result carries the existing hook change receipt. Applications inspect the current configuration again before presenting success. Trusted SSH can present the same identity using `hooks operation inspect|send|status --stdin-frame` with the Pair and inner frame.

## Directory, account settings and existing jobs

`workspace.directory/v1` admits `read` for `tmux.discovery`, `herdr.list`, `herdr.probe` and `herdr.snapshot`. The host resolves the standard tool under its service PATH. For a custom executable or tmux socket, the account owner can create `workspace-tools.json` in the CLI configuration directory with mode 0600. The optional fields are `tmux`, `herdr` (absolute paths), and `tmux_sockets` (an array of absolute socket paths). A caller can select a bound tool or socket. Each encrypted page contains its offset, total size, full SHA-256 and up to 48 KiB of bytes. The client verifies the complete directory within the 4 MiB limit. Concurrent changes to a directory may require refreshing it. Terminal attachment still uses SSH or Mosh.

`management.access/v1` supports `inspect` and `restrict`. Both use the existing signed Pair-specific native access frame, including its nonce and expiry. Disabling native access or removing an existing Pi gate uses the saved operation ID and expected revision. Granting native access continues through the trusted configuration flow.

`quick.result/v1` permits `status`, `cancel` and `read` on an existing job using its original identity and 32-byte result key inside the encrypted frame. A job associated with a notification destination also requires the same Pair. The host returns the native status or the original encrypted terminal output receipt, which the caller opens with the original key. Creating a new job uses the existing submission path.

## Installed service maintenance

A separate `management.lifecycle/v1` grant binds the same Pair, installation, credential generation and active run to service operations. Request and receipt domains use `mobterm/runtime/lifecycle/1/{request,receipt}`. An `inspect` frame has `v:1` and an `action` of `status` or `uninstall`. Status returns the verified official executable, platform, installation generation and local runtime projection. Uninstall returns the existing standard removal plan, including its native digest and route-retirement scope. A shared multi-configuration installation requires the trusted local management path.

After explicit confirmation, submit `send` once with `v:1`, `action` of `stop`, `restart`, `disable-supervision` or `uninstall`, `operation_id`, `installation_id`, `runtime_id`, `run_epoch`, `stop_generation` and Unix `expires_at` within 30 seconds. Uninstall also requires the preview's original operation ID and `plan_digest`. A fixed-purpose same-account worker rechecks the installed image, native state and live grant before taking the original claim. On macOS it uses a temporary one-shot launchd job. On Linux a supervised instance uses a separate transient user unit. On FreeBSD the worker runs independently under the installation account. Administrator-managed service changes require local administrator action. The worker either verifies the resulting local process state or reports the unconfirmed stage.

Hosts that advertise `supports_disable_supervision: true` in the authenticated lifecycle inspection accept `disable-supervision` for a running user-supervised instance. The original operation retires its user service and verifies a running detached process with a new epoch. On Linux this one-shot worker uses `KillMode=process` so its exit leaves that detached process running. The host retains the process lifetime lock and manual-stop checks. An administrator-owned definition requires administrator action. A manually stopped runtime can have its recovery policy disabled through trusted SSH while it remains stopped. Enabling or registering supervision requires the existing trusted host action.

For stop, restart and disable-supervision the worker caches the final encrypted receipt and submits it to the relay for the original request while the grant and deadline are valid. Query the original request ID after a lost acknowledgement. The `status` operation takes the frozen input and reads its durable record. Trusted SSH can query the same original record using `daemon maintenance-status --stdin-frame --json` with `{v:1,pair_id,frame}` after a stop. Starting a stopped runtime requires a trusted host action. Standard uninstall may first return `accepted`; the device owner's original retirement receipt verifies cloud withdrawal, while the exact private uninstall receipt and binary absence verify host removal.
