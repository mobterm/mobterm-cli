# Remote Runtime presence v1

Presence authenticates one host response to a fresh controller challenge. A route hint or a previous connection cannot establish that the same host is reachable now. Presence grants are per Pair, independent of notifications and native interaction permissions. This presence protocol defines only the two schemas below and carries no terminal content, business request or Agent reply. The separately authorized [business wire v1](runtime-business-v1.md) uses its own encrypted schemas and domains on compatible connectors. Batch hints carry a per-target `availability` of `connected`, `disconnected` or `unknown`. HTTP presence uses this three-state field. The WSS connection indication remains a boolean. An unknown outcome does not revoke another target's unexpired proof.

A management CLI checks the running daemon's PID, UID, birth identity, scope
and epoch on its private status socket. Status requires greeting byte 1 and a response
with business protocol 1, the supported capabilities and enrollment flag.
An unsupported greeting receives no status. A peer that omits the business
protocol is unresponsive and cannot accept new grants. A stopped scope advertises the installed
CLI's next-start capabilities. Matching version strings do not establish support.

The [Agent session SSH fallback](agent-session-v2.md) uses local greeting
byte 3 for managed conversations and byte 2 for v1. An independent
`agent.session/v1` grant enables encrypted relay operations.
[Agent workspace v1](agent-workspace-v1.md) uses greeting byte 4 and
requires the confirmed `agent.workspace/v1` grant on both transports.
For these three greetings a saturated daemon can answer with byte 0.
The CLI retries a busy or interrupted greeting once after 100 ms, pinned
to the same PID and process birth. A second busy response reports
`runtime_busy` for Agent workspace or the existing `session_busy` for
Agent session clients. A lost acknowledgement reports `runtime_unavailable`.
Only a missing capability or incompatible acknowledgement indicates a
protocol upgrade. Once the CLI writes an operation frame it never retries
the negotiation for that action.

## Confirming enrollment

When authenticated host status advertises `confirm_enrollment:true`, persist the
original host enrollment receipt, commit the identical binding at the API, and
verify the returned Pair, installation, grant, credential and capabilities. Then
send `daemon confirm-enrollment --stdin-frame --json` over the trusted connection
with the original enrollment identity and capability set. Mark setup complete
after matching the host confirmation. A lost API or host receipt can be recovered
by repeating the same transaction.

If the connector rotated after the host receipt, read the binding with the
original device's management credential. An already committed generation must
use the original PUT, including its original connector hash. If the binding
is still at the expected prior generation, or the first binding returns
`404 binding_not_found`, repeat the identical host enrollment over trusted
SSH. Verify the same installation, Runtime, Pair, operation, grant and scopes
and the newer credential generation before persisting the refreshed receipt.
Retain the original controller. A pending withdrawal only writes disabled
generations. For an existing binding the device can use PATCH even when the
connector has changed.

The confirmation wakes a connector whose initial dial encountered an unregistered
binding. A matching grant can trigger one wake across retries. A revoked,
replaced or mismatched grant is rejected. A healthy shared socket continues
serving its other Pairs, and a stopped daemon stays stopped. A new signed
challenge is still required to prove that the daemon is online.

The initial connector upgrade can race the binding PUT. If the first dial
returns HTTP 401 and the latest local operation is an unconfirmed enrollment,
the daemon waits ten seconds or a longer `Retry-After`, then checks that
Pair's enabled grant over HTTPS. This covers a controller disconnect
between a successful PUT and SSH confirmation. The daemon checks the local
grant before and after the read. Matching Pair, installation, Runtime,
credential and grant generations and capabilities allow one new dial.
The controller still completes its original confirmation over SSH. This
check cannot change permissions, mark an enrollment confirmed or restart
a stopped process. An explicit relay rejection or a mismatched grant ends
the pending check.

On an established installation, an HTTP 401 or 403 with a JSON error from
the relay waits for a local authorization change. HTTP 426 always waits for
a local change. For an opaque 401 or 403, such as a gateway HTML response,
the daemon can check an already confirmed grant over HTTPS. Only a matching
active grant and unchanged local state permit a new dial. Recovery starts
after ten seconds and backs off to five minutes on repeated opaque refusals.
Transient failures of the read itself defer another check for at least
30 seconds. All these waits honor a longer `Retry-After`.

The local `daemon status --json` output for a running daemon may include
`traffic`. These process-lifetime counters measure business work received
by the connector, including overload responses. `handled` counts finished
workers, `handling_us` sums elapsed microseconds across them, and `receipts`
counts successful WebSocket receipt writes. `busy` counts capacity refusals,
`dropped` counts refusal overflows and `workspace_frames` counts successful
encrypted stream writes. A socket write cannot establish device delivery.
The counters reset on daemon restart and contain no session or Pair identifiers.

## Connector heartbeat

The host sends all six required headers when upgrading
`GET /runtime/v1/connect/{runtime_id}`.

| Header | Required value |
| --- | --- |
| `X-Mobterm-Events` | `3` |
| `X-Mobterm-Runtime-Watch` | `1` |
| `X-Mobterm-Runtime-Snapshot` | `1` |
| `X-Mobterm-Heartbeat` | `2` |
| `X-Mobterm-Quick-Stream` | `1` |
| `X-Mobterm-Business-Slots` | Decimal integer from `8` to `24` with no leading zero |

The daemon sets this ceiling once at startup using the Go runtime's
parallelism. One logical processor offers 12 slots, two offer 16, three
offer 20 and four or more offer 24. The [scheduler](runtime-business-v1.md#bounds-lifecycle-and-compatibility)
reserves room for reads and control requests during transfers.

An unsupported request receives HTTP 426 `unsupported_version`. The CLI
requires a 101 response echoing each value exactly once before starting
workers or declaring the relay connected. It sends the exact text frame
`{"type":"ping"}` every 15 seconds and expects `{"type":"pong"}` within
eight seconds of writing the ping. Local queue time is excluded from
that interval. On timeout it cancels the stream and drains its workers
before reconnecting.

One writer serializes frames on the shared connector. When several frames
are waiting it selects heartbeats first, then presence and control replies,
other business receipts and finally optional snapshots, hints and streams.
Business replies can wait up to eight seconds for a turn. A queued optional
sample can expire without interrupting the socket or advancing the workspace
cursor. A frame already in progress gets a six-second write deadline on
the connector. A failed socket write closes the connection. An incomplete
snapshot batch becomes eligible for repair after 30 seconds.

After 30 seconds without a heartbeat the relay can discard a
stale socket during a route lookup or a new authenticated connection.
While the previous connection remains live, an HTTP 409 with `Retry-After`
limits the daemon's own backoff to five seconds. The server delay always
applies as a minimum. Heartbeats only check the connection. They carry
no Pair data, establish no authority and never replay an operation.

Each dial has an eight-second budget. Ordinary network failures use
jittered exponential backoff from 0.5–1 second to 10–20 seconds. During
longer network waits the daemon checks local interface addresses every
two seconds. A new usable address can wake it early. The timer covers
recovery on the same address. No external probe runs during these waits.
Server cooldowns and policy closes retain their own minimum delays.
A successful upgrade also wakes the [local Agent delivery queue](protocol-v1.md#durable-delivery-ownership).

## Authentication

The CLI accepts a challenge of at most 4096 bytes. For interoperability,
keep the challenge POST body and WSS presence receipt within the relay’s
2048-byte limit. The batch hint request has a separate 4096-byte limit and
accepts up to 20 Pair IDs. With `X-Mobterm-Inline-Receipt: 1` the
challenge POST can return the signed receipt directly within 400 ms.
Verify it exactly like a GET result. On HTTP 202, query the original
nonce without issuing a new challenge.

For an interactive directory or Agent read the controller can challenge
the last confirmed binding immediately. It supplies
`X-Mobterm-Presence-Generation` as the grant and credential generations
separated by a slash, for example `1/2`. A `409 runtime_binding_conflict`
before admission lets it refresh the generation and sign a fresh challenge
after verifying the same Pair, runtime and grant.

The connector processes challenges in order on a dedicated worker. Its
queue covers the relay's 16 pending challenges. The worker waits up to
three seconds for the local store lock and still verifies the signed
deadline and current grants after acquiring it. Heartbeats and business
requests can arrive during that wait.

Use a new random lowercase UUID for each challenge nonce and the exact canonical HTTPS origin verified at enrollment. Pair and installation IDs retain their original case. Times are Unix seconds. Set the deadline to exactly 30 seconds after issuance and accept them only within the half-open interval from issued_at to deadline. The controller matches the exact outstanding nonce, ownership, generations and target at receipt time.

Both messages contain type, runtime_id, installation_id, pair_id, nonce, credential_generation, grant_generation, issued_at, deadline and proof. The receipt also supplies run_epoch and stop_generation. Generations and timestamps are JSON integers. The public routing metadata contains no secret key.

1. Select the domain by direction, either `mobterm/runtime/presence/1/presence` or `mobterm/runtime/presence/1/presence_receipt`.
2. Derive a 32-byte HMAC key with HKDF-SHA256. Input key material is the 32-byte Pair key, salt is the UTF-8 Pair ID and info is the UTF-8 domain.
3. Encode the domain, origin (without a trailing slash), runtime ID, installation ID, Pair ID, nonce, credential generation, grant generation, issued_at and deadline in that order. A receipt appends run epoch and stop generation. Each value is UTF-8 prefixed by its unsigned 32-bit big-endian byte count. Integers use unsigned decimal text without leading zeroes.
4. Compute HMAC-SHA256 over the resulting bytes. Encode the tag as canonical unpadded base64url. Check the full tag using constant-time comparison.

The host checks the locally granted Pair and its current key, runtime identity and enabled generation before signing. Consumer and connector credentials authenticate distinct roles at the relay. Anyone with the Pair secret can produce a Pair proof. Restart and revocation invalidate cached evidence. A session-supervised recovery acquires the installation lifetime lock and advances the epoch and stop generation before a new proof can be signed. The [synthetic vector](../testdata/runtime-presence-v1.json) contains a request and its matching receipt.

## Optional installation status

An independent [runtime snapshot extension](runtime-business-v1.md#proactive-runtime-snapshots)
lets the connector publish encrypted installation and service status for
confirmed lifecycle grants. A status grant without lifecycle
receives only the running version. Only opted-in device batch reads can include
these frames. The presence challenge and proof schemas stay unchanged.

## Optional change hints

The [connector handshake](#connector-heartbeat) enables all topics.
Watch creation still requires an authorized read.

Each hint is one text frame with exactly these fields.

```json
{"v":1,"type":"changed","topic":"workspace","pair_id":"pair_example_00001","grant_generation":1}
```

The positive grant generation belongs to the requesting Pair. The relay
checks current authority for that Pair and topic before forwarding. The
message carries no installation ID, job ID, selection, output or digest.
It cannot prove reachability, confirm a write or grant a read. A subscriber
requests fresh data through the original authenticated operation.

Only a successful [business read](runtime-business-v1.md) starts or renews
a host watch. Replaying a cached receipt does not renew it.

| Topic | Read | Observed changes |
| --- | --- | --- |
| `sessions` | `agent.workspace/v1` list or history | Session metadata, recent native file changes, live requests and output |
| `workspace` | `workspace.directory/v1` first page | Bound tmux or Herdr directory structure, names and availability |
| `agents` | `management.doctor/v1` or `management.integrations/v1` inspection | Agent executable and integration file metadata within the inspected scope |
| `access` | `management.access/v1` inspection | This Pair's local native policy |
| `jobs` | `quick.result/v1` status or page for a running job | New combined output or the end of the original running state. A [page with zero output budget](quick-command-result-v1.md#output-pages) watches only for the end of the running state. |
| `runtime` | `management.inventory/v1` inspection | Policy source, local service registration class and tracked installation generation |
| `runtime` | `management.lifecycle/v1` inspection with `action: status` | The inventory signals above, supervision mode and recovery count |

The two Runtime reads have independent leases for the same Pair.
Version-only reads, uninstall previews and operation receipts cannot start
or renew them. Sampling checks the local Runtime record and official
installation metadata, ignoring timestamps, token values and activity
caused by the read itself. It does not run service manager commands or
hash the executable. A service manager change outside this record can
remain invisible until the next authenticated inspection. Obtain fresh
presence evidence for connection and run changes.

Each watch lasts 90 seconds at most. The host checks local authority before
sampling and again before sending. It keeps up to 32 watches per connector
and 16 per Pair. [Live directory and history leases](agent-workspace-v1.md#live-directory-and-history)
can coexist. Each stream supersedes matching `sessions` watches. When
the connector's frame budget defers an update, the stream itself can
offer a `sessions` hint at most once per five seconds without advancing
its last delivered position. An `activity_index` inspection never takes
over a watch or stream. A nonstreaming
ambient head watches the directory fingerprint independently of active
history. It replaces the previous broad list watch and uses the same
two- or five-second sampling interval as an ambient stream. Continuation
pages leave the head's schedule alone.

While an independent directory stream or watch is active, a history
watch still reports metadata and pending request changes. It reports
in-memory output changes only for the selected conversation. For Claude
Code, Pi and Oh My Pi, an individually observed transcript and its
indexed row can also distinguish different conversations on disk. Live
RPC, shared databases and multi-file histories retain broader checks.
A client using the original shared subscription retains Pair-wide hints.

The daemon computes a common session fingerprint once per observer pass,
and checks access separately for every recipient.
The normal sampling intervals are one second for other Agent session hints,
two seconds for jobs and five seconds for other topics. A single observer rotates directory
queries and combines changes for the same Pair and topic in a sampling pass.
It queues at most 32 distinct hints and sends up to four per second.
Terminal activity, scrollback size and Agent status revisions do not count
as directory changes. Agent checks do not launch version probes.

Hints can be coalesced, delayed or lost. Disconnecting discards watches.
While a view needs updates, renew with a fresh read before expiry and
read again after reconnecting.

## QuickCommand samples

A [tail page subscription](quick-command-result-v1.md#subscribing-to-running-samples)
can request up to eight encrypted samples over a negotiated connector.
Only a successful running page starts delivery. The daemon sends one text
frame of at most 12,288 bytes per changed sample with exactly these fields.

| Field | Value |
| --- | --- |
| `v`, `type` | `1`, `quick_stream` |
| `pair_id`, `grant_generation` | Original Pair and its current grant generation |
| `request_id` | Outer request UUID of the page that authorized delivery |
| `nonce`, `ciphertext`, `occurred_at` | Original worker [running sample](quick-command-result-v1.md#running-output-samples) fields, using standard padded Base64 and Unix seconds |

The daemon verifies the Pair, worker and job binding, checks local
authority before sampling and again before sending, and forwards the
worker ciphertext unchanged. The relay checks current cloud authority.
The device identifies the job through its outstanding page request.
There is no job ID, output text or result key on the outer frame.

Each active job watch samples about every two seconds. A changed running
sample replaces the corresponding `changed` hint. Once the requested
count or 20 seconds elapse, only the end of the running state produces
a hint until the next read. An ordinary page or status read replaces
the subscription. Disconnecting discards it. Sample delivery never renews
the foreground lease or proves completion.

## Pair retirement

The local `daemon status` receipt can include `pair_retirement:true` while
the authenticated daemon runs automatic cleanup. It is available with
`--origin` and `--stdin-frame`. The CLI learns this from the live IPC
greeting, independently of its installed version. A stopped, unverified
or older daemon omits the field. The IPC marker `pair.retirement/v1`
stays out of business capabilities and grants. This field describes
support only. It cannot confirm that a particular Pair has been removed.

At startup and every 15 minutes, the daemon checks active and
`review_required` Pairs of its own installation and origin. A successful
relay connection, an HTTP 401 or 403 refusal, or an unexpected disconnect
(including a WebSocket 1008 close) can bring the check forward. One device
can leave while others keep the same socket open. Checks continue even
without a relay grant. Explicitly stopping the daemon stops its checks.

Each check uses the original sender credential over HTTPS for
`GET /v1/pairs/{pair_id}`. Only a successful response with the exact
Pair and installation IDs and status `revoked` or `expired` authorizes
retirement. Connection state, authentication failures and a missing
record give no such authority. The host rechecks the running installation,
epoch and exact local Pair under the store lock before committing.

The daemon checks at most eight Pairs serially per 30-second pass, with
six seconds per request. Wakeups coalesce during a 30-second cooldown.
Further batches resume after the last checked Pair. Transient failures
back off from 30 seconds to 15 minutes, honoring a longer `Retry-After`.
[Pending attempts](protocol-v1.md#ssh-diagnostics-and-recovery) have an
independent budget.

[Local Pair retirement](protocol-v1.md#ssh-diagnostics-and-recovery)
clears the Pair's key digest, confirmation and business capabilities.
The host keeps a disabled grant at the next generation and advances the
Runtime's stop generation to fence outstanding writes. Other Pairs retain
their grants and can obtain fresh proofs on the same connector. The shared
connector remains in scope for installation route retirement.

## Connector rotation recovery

The installation generates its connector secret once per API origin and
persists it in the private host store. It has no time-based expiry. Normal
reconnection, upgrades and re-pairing reuse this shared credential. Each
Pair has its own key and controller. Replacing a Pair leaves other Pairs
on the same installation connected. The relay still checks current
authorization for every connection and request.

Use `daemon rotate-connector` only for an explicit host-wide credential
change. It preserves the Runtime ID, run epoch, Pair keys and grants.
A manual change advances the management generation (`stop_generation`)
and leaves an explicitly stopped daemon stopped. Automatic recovery
of an interrupted change adopts the new credential without a lifecycle
operation. Each phone learns the new credential generation through presence
and verifies it against a fresh signed proof. The daemon defers rotation
during maintenance and until every active grant is confirmed. It requires
at least one active grant to post a new rotation. A previously journaled
replacement can still be verified and adopted after the last grant is
removed. Recovery retries back off from 30 seconds to 30 minutes.

While a rotation is pending, the host checks the current connector and
generation with the credential endpoint before issuing an enrollment receipt.
This permits a new Pair to enroll if the last Pair was removed before the
rotation committed. If the old credential cannot be verified, finish the
interrupted rotation and retry the same enrollment. Revocation remains
available throughout.

The relay retains the installation's Runtime identity and credential generation
after cleanup of its last Pair. Before rotating, the host journals a proposed
connector and the current generation. It submits the replacement hash with
the current connector to `POST /runtime/v1/connect/{runtime_id}/rotate`.

If the response is lost, repeat `daemon rotate-connector --origin HTTPS_ORIGIN --json`
using the original account and configuration. The host first authenticates
`GET /runtime/v1/connect/{runtime_id}/credential` with the proposed connector.
A matching Runtime ID and the expected next `credential_generation` confirm
the rotation even if the last Pair has since been removed. The host adopts
the confirmed credential without another rotation. Keep the private journal until verification succeeds.

This read proves only the installed credential generation. A new rotation,
WSS connection and ordinary business traffic still require an enabled binding
for an active Pair on a live device. Recovery restores no grants.

## Host-initiated route retirement

The host can withdraw all remote management bindings for one runtime
during a trusted local or SSH uninstall, or during a confirmed
[standard uninstall through the Runtime](runtime-business-v1.md#installed-service-maintenance). The terminal or client previews the
affected routes and obtains the user's confirmation. The API does not
initiate local uninstall.

With the current connector bearer, send
`POST /runtime/v1/connect/{runtime_id}/retire` with `v:1`, the lowercase
UUID `operation_id`, `installation_id`, the original `credential_generation`
and `next_connector_hash` (SHA-256 of the locally journaled new connector,
lowercase hex). The host freezes the same request for retries. A 200
receipt contains exactly `v:1`, `operation_id`, `installation_id`,
`runtime_id`, the original `credential_generation` and `state:"retired"`.
The relay advances the shared credential and each binding generation and
disables those bindings. Ordinary notification Pairs stay registered.

For 24 hours the original bearer can recover this receipt with
`GET /runtime/v1/connect/{runtime_id}/retire/{operation_id}`. An
authenticated owner of a bound Pair can also read the scoped receipt at
`GET /runtime/v1/pairs/{pair_id}/retirements/{operation_id}`. After the
short-lived receipt expires, the journaled replacement connector can query
the same host endpoint while that runtime still records this exact retirement.
On a lost acknowledgment, the host checks the original receipt and can retry only
the same persisted request. An unavailable route, a mismatched receipt,
or missing receipts under both credentials leave the result unconfirmed.
The host preserves its recovery state and verifies each affected origin
before removing the executable. A completed, private local receipt
remains usable after cloud receipt expiry.

The host must confirm the uninstall retirement capability independently
of other uninstall features before route-aware uninstall.
