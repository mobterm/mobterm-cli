# Remote Runtime business wire v1

This optional transport carries the existing ordinary reply v1 and Codex thread
append v2 operations, runtime status and reads of a selected notification body through an outbound WSS connector. Trusted SSH remains
available. A running process, a paired device or a presence grant alone never
authorizes business requests. The cloud routes authenticated ciphertext; native
authorization, source verification and final execution stay on the host.

## Discovery and explicit consent

Installation status and `capabilities --json` advertise
`runtime_business_protocols:[1]` and `runtime_capabilities` containing
`agent.append/v2`, `agent.reply/v1`, `notification.body/v1` and `runtime.status/v1`. Runtime status reports the same protocol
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
| `capability` | `agent.reply/v1`, `agent.append/v2`, `notification.body/v1` or `runtime.status/v1` |
| `operation` | Agent routes accept `inspect`, `send` and `status`. Runtime status accepts `status`. Notification body accepts `read`. |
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
read-only runtime version/body requests have three separate admission budgets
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
