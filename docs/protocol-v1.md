# Mobterm notification protocol v1

[Workspace discovery](workspace-discovery.md) defines the passive SSH probe
and structured tmux/Herdr queries. [Ordinary replies](reply-v1.md) and
[Codex thread append](reply-v2.md) have independent wire versions and
[native requirements](native-interactions.md). An enrolled host can also
carry these operations over the [encrypted Runtime](runtime-business-v1.md#capabilities-and-operations)
under separate grants. Pair setup still uses trusted SSH.

The optional negotiated [v2 contract](protocol-v2.md) adds run state, inbox/badge
and native approval. This v1 envelope, AAD, target/setup frames and vectors remain
unchanged; unknown peers receive only a meaningful supported v1 reminder.

This is the public, implementation-independent wire contract. The normative
cross-language fixture is [protocol-v1.json](../testdata/protocol-v1.json).

The CLI emits unstyled results for explicit JSON modes and SSH frame commands.
The App may merge stderr into stdout for a successful `capabilities --json`
probe. Human display options and forced color never add decoration to that
stream. See [Terminal output](cli-reference.md#terminal-output) for interactive use.

## Pair setup over SSH

`mobterm-cli status --installation-json` returns one JSON line containing `v:1`,
`installation_id` (32 random bytes encoded base64url without padding), `version`
and `commit`. The identity is atomically created once, independent of hostname,
IP or display name. The optional [`host_os` display hint](cli-reference.md#local-remote-runtime-management)
is also available on `--read-only` queries of an existing installation.

`mobterm-cli setup --stdin-frame` reads four big-endian bytes containing a positive
length at most 16384, followed by exactly that many UTF-8 JSON bytes:

```json
{"v":1,"api_url":"https://api.example.invalid","pair_id":"opaque_pair_identifier","installation_id":"opaque_installation_identifier","send_token":"BASE64URL_32_RANDOM_BYTES","encryption_key":"BASE64_32_RANDOM_BYTES"}
```

The sample domain is deliberately unusable. `api_url` is an HTTPS origin, without
credentials, query, fragment, or path. Secret packets are accepted only on stdin.
The CLI validates the version/installation, saves with mode 0600, claims using
`claim_id = pair_id`, then persists active status and reads the saved value back.
Success is an unframed JSON line:

```json
{"v":1,"pair_id":"opaque_pair_identifier","installation_id":"opaque_installation_identifier","status":"active","local_saved":true}
```

Failure is nonzero with a JSON error and sanitized stderr. Pending local
state is retained for an idempotent retry after an ambiguous network failure;
it does not prove pairing succeeded. The App separately confirms API state and
`status --json --pair ID`. Cancellation never removes unrelated pairs. A caller
can abandon/revoke only its own pending attempt via device management.

Pairing failures may add an optional `failure` object to the same JSON result:

```json
{"v":1,"ok":false,"error":"operation_failed","failure":{"stage":"claim","code":"rate_limited","http_status":429}}
```

`stage` is one of `configuration`, `installation`, `setup_frame`, `local_save`,
`claim`, `pair_status`, `local_readback`. `code` is one of `invalid_frame`,
`installation_changed`, `local_config_failed`, `local_save_failed`,
`api_unavailable`, `timeout`, `api_rejected`, `rate_limited`, `pair_revoked`,
`pair_expired`, `pair_status_failed`, `cancelled`, `unknown`. These are fixed
classifications, never raw exception text, stderr, URLs or response bodies.
Optional `http_status` is an integer from 100 through 599, present only when an
HTTP response supplied it. An unavailable connection does not establish whether
DNS, TLS or another network component failed. `timeout` requires a context deadline
or a typed `net.Error` with `Timeout()==true`, including TLS handshake timeouts;
explicit cancellation takes precedence. Body-read cancellation/timeouts retain
their cause behind fixed safe error text. Other body-read failures, invalid JSON
and oversized responses retain the existing invalid-response behavior. A completed
successful read is not reclassified using a later context state. Arbitrary error
text is never interpreted.

This metadata also covers configuration/installation failures before setup and
single-pair status failures. Existing status results keep their pair, local-save,
status and diagnostic fields; only one JSON object is emitted. Existing `v`,
`ok`, `error` and successful response meanings remain unchanged. Old consumers
ignore the optional object; new consumers reject unknown/malformed metadata and
fall back to the locally known operation stage. No metadata makes a nonzero exit
successful. No new minimum CLI version or API deployment is required.

For `status --json --pair ID`, the CLI reads the necessary local pair and queries
its API state **before** Agent probes or outbox scans. A successful result still
requires a local pair with the same installation identity and an API response
with the same pair/installation and `status:active`. Missing local state,
inactive/mismatched/malformed API state and API errors fail with nonzero exit.
The unchanged `capabilities`, `hooks`, `health` and `outbox` fields are then filled
within the remaining 125-second command budget. Probe timeout or outbox failure
is reported in those diagnostics and cannot replace an already confirmed core
result or change its exit status. Explicit cancellation still fails. This does
not promise fast diagnostics or turn a real network failure into success.
Full status and installation-only/agents-only retain their existing roles.

`status --json` adds Agent compatibility diagnostics under `capabilities.codex`
and `capabilities.claude`, plus `capabilities.opencode` and `capabilities.pi`: `minimum_version`, `supported_range`, and (on refusal)
`version_rejection`. `supported` is the version decision for the complete Agent integration,
not proof of native-event or phone delivery. `version` is a validation reference,
identified by `version_role: "validation_reference"`; it is not a version gate.
`actual_version` is bounded to 100 bytes (empty for failed/oversized probes), and
`installed` retains its successful-probe meaning. These optional diagnostics do
not change v1 installation/pair fields or their types. Installation-only status
does not probe Agents. Consumers may ignore added fields; no App/API upgrade,
data migration or credential/config format change is required. An older CLI still
reads the same state and restores its old exact Agent gate on rollback.

New sources also report `managed_hooks:true`, `adapter_revision:1`, and
`validation_reference`. Management support is independent of `supported`:
uninstall works without a supported runtime. Existing `hooks` values remain
booleans describing disk ownership, never live activation. Hook receipts retain
`v/agent/action/ok`; new-source successful install adds
`activation:"restart_required"`. An old App can consume new-source v1 events
without knowing the source. A new App facing an old CLI asks for a CLI update before new integration or native writes.
Existing ownership inspection, removal, history and decision recovery stay available. Public envelope fields, AAD,
locator types, policies and token generations are unchanged.

A failed `hooks install` or `hooks uninstall` can return exit 1 with a matching
v1 receipt and `ok:false`. The optional `error:"config_write_limited"` indicates
that a configuration update could not be saved. Other components may already
have changed. Clients should read the current state without resending the
write. Managed integration receipts use the same fields.

## Read-only Agent discovery

`mobterm-cli status --agents-json` returns a single JSON line with required
`v:1`, `scope:"agents"`, `discovery_version:1`, build `version`/`commit`, and
`capabilities`, `hooks`, `health` objects containing all four known Agent keys.
The cross-client response fixture is
[agents-discovery-v1.json](../testdata/agents-discovery-v1.json).

This mode branches before installation initialization. It creates no Mobterm
state directory, installation ID, lock or pair; reads no pairs or outbox;
performs no notification API requests, sends, migrations or hook repairs.
Existing hook ownership/configuration is only read. Agent version commands use
one isolated disposable directory per probe, cleaned afterward, with
20-second per-Agent / 25-second command budgets and bounded output. This
isolates real configuration; it does not claim arbitrary third-party executables
have no behavior of their own. Agent detection works before pairing.

`--agents-json` is exclusive with `--json`, `--installation-json`, `--pair`
(including empty or false-valued flags) and repeated mode flags. Invalid
arguments fail before probing or initializing state. Original `status --json`
and `status --installation-json` retain their installation/pair contracts.

Each capability adds the required typed `probe_status`:

| Value | Meaning |
| --- | --- |
| `ok` | Version command completed; `supported` still applies the existing stable/minimum policy |
| `not_found` | No Agent entry found in this user's current selection context |
| `failed` | Present entry could not run, including permissions, Node/asdf selection or Pi package failures |
| `timeout` | Per-Agent probe budget expired |
| `cancelled` | Probe context was cancelled |

`installed` retains its prior successful-probe meaning and is not an absence
signal by itself. Existing version rejection codes remain compatible; use
`probe_status`, not their strings, to distinguish absent/failed/cancelled probes.
Unknown output and versions below the release minimum (including a prerelease of that minimum) produce `ok` with `supported:false`.
The top-level `support_policy: "agent_full_integration_v1"` specifies that
`supported` covers the Agent’s complete integration. Full status, agents-only
discovery and the installation/capability query return the same marker. Reading
installation identity or capabilities requires no Agent scans. Clients requiring
this policy prompt for a CLI update when it is absent or unrecognized. Keep
historical reads, configuration inspection, uninstall, release and receipt
lookup available. Upgrade the CLI first for new installs, repairs and native
writes. Older clients can ignore the additive field and consume the tightened
`supported` and `minimum_version` as before.

Only a recognized policy, `ok`, `installed:true`, `supported:true` and the applicable integration
capabilities permit configuration. OpenCode/Pi additionally require
`managed_hooks:true` and supported `adapter_revision`; Codex/Claude do not.

`health.configuration_state`, `issues`, `restart_required` and `loaded` remain
independent of runtime availability. `state` can be `not_installed` for absence,
`unsupported` for a completed unsupported probe, or `unknown` for probe failures;
these never replace `configuration_state`. `loaded` remains `"unknown"`.
For Codex and Claude, `hooks` reports a matching notifier in the parsed
configuration. Comments and unrelated strings do not count. For OpenCode
and Pi it reports the owned adapter on disk. Removal remains available
without a compatible runtime.

Discovery checks the current files on every invocation. A committed ownership
record alone does not establish an installation. Once all managed components
are gone, `configuration_state` returns to `not_configured`. Missing components
alongside surviving ones yield `partial` and allow explicit installation.
A live interrupted transaction still supplies its own recovery action.
This uses the existing discovery v1 fields. Older CLIs can still report
removed native groups as conflicts, so update the CLI to get this behavior.

One Agent failure/timeout does not discard the other results. An overall command
cancellation/deadline returns a nonzero generic error instead of a discovery
snapshot. Callers must validate exit status, scope/version and required structure;
missing fields or unknown enum values do not mean no Agent was found.

An old CLI rejects this unknown flag. A new App must retain existing pairings and
show discovery unavailable/failed, never automatically fall back to full status,
setup or an install command. Explicit advanced diagnostics/maintenance may still
use the original full status, but must not promote it into a discovery snapshot.
An old App can ignore the added status fields on a new CLI. There is no migration,
API change, release or remote upgrade implied by this source change.

For Claude, complete configuration requires both the managed classic hooks and
the matching reply Mod. An old, partial or missing component remains visible
for maintenance. Its on-disk status does not establish that the running Claude
process has loaded the Mod.

Codex hook representation upgrades retain the existing discovery/receipt schema.
`configuration_state: partial` with issue `native_hook_migration_required` means
owned native events can move to the user's existing JSON/TOML representation;
`native_hooks_missing` means a supported native runtime still has notify-only
ownership. Both allow an explicit install/repair through existing App controls.
User events in both sources report `conflict` with `native_hook_sources_mixed`;
they are never automatically moved. Journal recovery continues to use
`continue_install`, `finish_uninstall` and `review_conflict`. The legacy `hooks`
boolean retains its notify-ownership meaning and does not certify native loading.
Successful native installs in either format return `activation: native_review_required`.
No API, encrypted event, pairing or App schema change is required.

## Integration reconciliation over SSH

On a version refusal the receipt can also include optional `actual_version` and
`minimum_version` while retaining the original `unsupported` code.


`capabilities --json` advertises top-level `"hooks_reconcile": 1`.
For version 1, compare `hooks_reconcile_path` to the verified executable path before writing.
No version-1 declaration means leave migration to Agent management.
Existing `status --agents-json` values are unchanged.

`hooks reconcile [--check] --json` returns at most 32 KiB. Version 1 includes
`v`, `operation` (check or reconcile), `cli_version`, `cli_path`, `overall`,
`requires_action`, and `agents`. Each Agent has an `agent`, a `status`, and
`components` (Codex hooks, Claude hooks and adapter, OpenCode adapter, Pi
adapter). Each component carries its `component`, `status`, `reason` and
`activation`. Reasons are codes and contain no hook payloads.

| Component status | Reason | Interpretation |
| --- | --- | --- |
| current | current | Owned configuration already matches |
| available | template_changed | A template update or compatible unfinished transaction is available |
| updated | updated | Reconciliation completed the on-disk change |
| skipped | unmanaged / missing_agent / probe_failed / unsupported | No owned component remains, or the Agent is unavailable or unsupported |
| attention | ownership_conflict / disabled / unsupported / pending_conflict / write_failed | Review this component before continuing |

An Agent can report `partial` when one component is verified and another
requires attention. The `activation` code is `unknown`, `restart_required`
or `native_review_required`. A check's activation describes what would follow
the change. A current Codex native configuration retains the `/hooks` review
indication on a fresh check because trust and loading are observed in the TUI.
`requires_action` covers remaining configuration work, separately
from activation. Exit 0 has a complete result, including a check with available
updates. Exit 2 carries a full attention result. Exit 1 means the operation
could not supply a migration receipt. Parse the bounded receipt even on exit 2.

A Pi adapter with a verified file and an unrecognized extension pattern can report the optional string `enablement: "unknown"`. Updating this existing file leaves the user’s activation rules untouched. Ignore unrecognized or malformed optional fields.

An attention component may carry one optional `diagnostic`. For example:

```json
{"component":"hooks","status":"attention","reason":"ownership_conflict","activation":"unknown","diagnostic":{"v":1,"code":"config_parse_failed","subject":"agent_config","action":"inspect_config"}}
```

In diagnostic v1 each string is an ASCII code of at most 64 bytes. The
`subject` identifies the affected category: `agent_config`, `hooks_file`,
`ownership_record`, `owned_asset`, `installation`, `transaction`, or
`agent_settings`. No configuration contents or actual paths are included.
Use the following combinations to select local guidance:

| Core reason | Diagnostic code | Action |
| --- | --- | --- |
| ownership_conflict | managed_semantics_changed / record_read_failed / record_invalid | run_doctor |
| ownership_conflict | ownership_ambiguous | review_ownership |
| ownership_conflict | hook_sources_mixed / config_source_changed / config_read_failed / config_parse_failed / config_too_large / edit_span_unavailable | inspect_config |
| ownership_conflict | config_root_changed / cli_path_changed | verify_paths |
| ownership_conflict | unsafe_owner / unsafe_permissions / unsafe_file_type | inspect_file_safety |
| ownership_conflict | enablement_unconfirmed | review_agent_settings |
| disabled | user_disabled / managed_component_removed | review_agent_settings |
| pending_conflict | pending_operation_conflict | inspect_pending_operation |
| write_failed | config_write_limited | inspect_config |
| write_failed | maintenance_in_progress | retry_after_maintenance |

`write_failed` means a requested component write could not complete, including
when the maintenance fence blocks it before writing. Older producers may emit
`maintenance_in_progress` as the core reason on an attention component of a
reconcile operation, with unknown activation. A top-level admission refusal
before component inspection returns exit 1 and supplies no migration receipt.

Clients that only support core v1 ignore the optional field. If the optional
object has an unknown version, code, subject, action, type or incompatible
core reason, discard that detail and keep the core result. Validate the
receipt identity, core enums, component set, summary and process exit as
usual. The action describes a manual next step and conveys no write authority.
Without specific evidence, `ownership_conflict` means ownership could not be
confirmed.

A complete set of recorded Codex event groups found only in the other source
reports `config_source_changed`; split or ambiguous groups require manual
review. An ownership record or recovery journal with two spellings of the same
structured field is invalid. Event names and asset paths remain case-sensitive.
A check reads the user configuration and verifies managed content. It does not test write access or acquire a lock. Maintenance checks the actual target, locks and access when applying the edit.
Agent configuration directories, including link parents, can be group-writable.
The CLI preserves existing directory permissions and verifies the selected
target and the file contents again before replacement. Private credentials and ownership records retain their stricter checks.

For a combined upgrade, JSON records binary replacement (`upgraded`), version
readback (`verified`), `integration_state` and an optional `integrations`
receipt. When no tag was requested and the current stable version is at
least the latest release, the CLI keeps it and runs the requested integration
step with `upgraded: false`. Exit 2 preserves the replacement result even if readback failed,
migration is unsupported or the integration result is unconfirmed. Recheck
the reported installation before continuing; do not automatically replay writes.

## Encrypted events

```json
{"v":1,"pair_id":"opaque_pair_identifier","event_id":"opaque_event_identifier","kind":"turn_completed","expires_at":2000000000,"nonce":"BASE64_12_RANDOM_BYTES","ciphertext":"BASE64_CIPHERTEXT_AND_16_BYTE_TAG"}
```

`pair_id` and `event_id` are 16–128 ASCII characters in `[A-Za-z0-9_-]`. `kind` is
`turn_completed`, `needs_input`, or `test`. Expiry is integer Unix seconds;
servers allow at most 24 hours in the future, while this CLI emits one hour.
Standard padded canonical base64 is used for the nonce and ciphertext. The
decoded ciphertext, **including the GCM tag**, is 16–2800 bytes. The API additionally
rejects any complete APNs payload over **4096 UTF-8 bytes**; it never truncates IDs.

Use AES-256-GCM with a 32-byte pair key and a fresh random 12-byte nonce. Append the
16-byte authentication tag to the ciphertext. AAD is these exact UTF-8 bytes,
with LF delimiters and **no trailing LF**:

```text
mobterm/1
PAIR_ID
EVENT_ID
KIND
EXPIRES_AT_DECIMAL
```

The plaintext is UTF-8 JSON, with locator fields:

```json
{"v":1,"installation_id":"opaque_installation_identifier","backend":"tmux","namespace":"/tmp/tmux-1000/default","server_identity":"1234:1700000000:1700000001","workspace_id":"$1","view_id":"@2","pane_id":"%3"}
```

tmux `namespace` is the exact `socket_path`; server identity is
`pid:start_time:session_created` from that pane's session. IDs are session/window/pane,
never names or indices. Ambiguous linked session membership is rejected.

Herdr uses `backend:herdr`, the real session namespace, opaque `terminal_id`, and
`occupant_id` equal to the exact terminal ID. `workspace_id`, `view_id`, and `pane_id`
come from the same structured snapshot. `server_identity` is
`socket-v1:` followed by lowercase SHA-256 of ASCII `dev:inode:ctime_seconds:ctime_nanoseconds`
from the namespace socket's `lstat`. It is checked before and after the query.
Pinned Herdr restores allocate new terminal IDs; IDs are never derived from panes.

Tests have `backend:test`, the installation ID, and empty namespace/server/workspace/
view/pane fields. Terminal and occupant fields are absent. Test events must never
initiate terminal navigation.

`mobterm-cli target verify --stdin-frame` accepts a locator in the same frame
format, verifies the current installation and exact live target, and responds
`{"v":1,"status":"valid","locator":{...}}` on success. Unknown, replaced, stopped,
ambiguous, and stale targets return nonzero; no server or terminal is created.
The App checks again after any provisional controller open.

## REST resources and stages

All requests use JSON and `Authorization: Bearer TOKEN`. Sending tokens are
base64url without padding encoding 32 random bytes. They authorize only their
own pair; installation/pair IDs alone grant no authority. Requests are at most
8192 bytes. Redirects are refused by the CLI.

| Request | Body / result |
| --- | --- |
| `POST /v1/pairs/{pair}/claim` | `{installation_id,claim_id}`; returns active pair |
| `GET /v1/pairs/{pair}` | `{pair_id,installation_id,status,policy,policy_generation,notifications_enabled,expires_at}` |
| `POST /v1/pairs/{pair}/events` | encrypted envelope; `{event_id,state,retry_after?,error?}` |
| `GET /v1/pairs/{pair}/events/{event}` | limited status of that pair's event |

Claim retries use the original pair ID as claim ID. The identical accepted claim
is idempotent; another claim ID after use conflicts, expired pending claims fail.
Pair states: `pending`, `active`, `revoked`, `expired`. Policy contains booleans
`turn_completed` and `needs_input`. A test ignores these subtype preferences but requires the independent Pair delivery gate to be open.

Event states are `accepted`, `sending`, `apns_accepted`, `retryable_failed`,
`permanent_failed`, and `revoked`. HTTP 200 `apns_accepted` confirms only APNs
acceptance. HTTP 202 is processing; 429/503 can be retried with the **same envelope**
and Retry-After; 401/403/409/410/422 require an appropriate caller action.
An API success never means delivered, displayed, read, or successfully jumped.

Device management uses a separate App-generated random 32-byte bearer. IDs and
APNs tokens are not authorization credentials. A sender cannot call the management
routes below. Management requests use the same ID grammar and JSON conventions:

| Request | Body / observable contract |
| --- | --- |
| `POST /v1/devices` | `{device_id}` with optional `apns_token` and `environment` supplied together. A matching owner retry keeps the existing token. |
| `GET /v1/devices/{device}` | `{device_id,environment,token_generation,sendable,push_registered,attest_state}`. The last two fields may be absent on earlier services. |
| `PUT /v1/devices/{device}/token` | `{apns_token,environment,token_generation}`. The expected generation advances on success, including a same-token registration. |
| `DELETE /v1/devices/{device}` | No body; HTTP 200 JSON `{device_id,environment,status:"revoked"}`; permanently revokes this device and all its pairs; matching retries return the same terminal state |
| `POST /v1/devices/{device}/pairs` | `{pair_id,installation_id,send_token_hash,policy}`; pending claim expires after 600 seconds; same binding/credential retry returns current state |
| `DELETE /v1/devices/{device}/pairs/{pair}` | Device-authenticated exact cancellation; `{device_id,pair_id,status:"revoked"}`, including an admitted never-created Pair |
| `DELETE /v1/pairs/{pair}` | Returns `{pair_id,status:"revoked"}` for this owner's pair |
| `PATCH /v1/pairs/{pair}/policy` | `{turn_completed:boolean,needs_input:boolean,notifications_enabled?:boolean,policy_generation?:integer}`; conditional policy commit, including same-value commits; disables subsequent authorization for disabled event types |

The table gives logical paths. The official service uses App Attest for a
new device, a new Pair, expanded permissions and adding or changing an
attested device’s token. A proof-bearing management write prefixes the
original path with `/v1/attested`. The assertion covers the exact request.
The CLI uses its own sender credential and never handles device proofs.

A management-only registration omits both push fields. The response gives
the service environment, `push_registered:false` and `sendable:false`.
`push_registered` reports a stored token. `sendable` also depends on
known token validity, environment and provider configuration. Neither
establishes delivery. A later token PUT keeps the original device and Pair
policies. See the [Pair notification switch](#pair-notification-switch).

Token PUT requires a nonnegative safe integer `token_generation` from the device
POST/GET response (new devices start at 1). A stale generation returns HTTP 409
`token_generation_conflict` without changing the token; a missing or invalid
generation returns HTTP 400 `invalid_token_generation`. After conflict, reread
device state and use the latest locally owned token, checking ownership after
each await before writing or publishing readiness. All registration callers must
share this ownership, including pairing and token refresh. Cancellation alone
does not prevent an already sent request from executing on the server. Owned
POST retries do not overwrite the existing token. App and API must both support
this required conditional-write field.

A successful POST or GET `sendable:true` is not proof that the current local APNs
token was uploaded. The App confirms that token only after its PUT succeeds for
the still-current origin, identity, token revision and operation. Explicit service
retry repeats this confirmation even for an unchanged token. Only HTTP 409
`token_generation_conflict` triggers a bounded GET/latest-generation retry; an
authentication, quota, environment or network failure does not. A lost POST/PUT
reply leaves the result unconfirmed and must reuse the persisted ID/bearer and
latest system token, including before the first pair exists. The App persists
registration intent, not an APNs token or a cross-process claim of readiness.

`send_token_hash` is lowercase SHA-256 hex of the **UTF-8 bearer string**, not of
its base64-decoded bytes. The device management bearer can also read its own pair
and event states and submit an encrypted test event through the event route. It
does not grant ownership of another device's pairs. A claimed active pair is not
expired by its former pending-claim deadline.

`environment` is exactly `sandbox` or `production`, matching the service's APNs
configuration. The service selects the provider topic and host. The
[APNs builder](#api-apns-and-rollout-compatibility) wraps the v1 envelope
with `aps.alert.title`, `aps.alert.loc-key`, `sound` and `mutable-content`.
The v1 localization keys are `agentNotificationAlert` and `agentNotificationTestAlert`.
They contain generic copy without terminal/project details. Neither management
nor event APIs accept SSH credentials, executable commands, plaintext targets,
decryption keys, or arbitrary webhook destinations.

### Device revocation and identity recovery

Device DELETE uses the **original origin, device ID and management bearer**. It
does not require a current APNs token, notification permission or successful
resolution of the App's current signing environment. Existing ownership is
authenticated before returning a terminal state; a sender bearer cannot revoke
the device. Wrong credentials neither overwrite an owner nor reveal revocation.
Correctly authenticated POST/GET/token PUT/pair creation for a revoked device
returns HTTP 410 `device_revoked`. This code is a device-management result only;
clients must not interpret arbitrary 410 responses as proof of device revocation.

Revocation takes effect atomically. For an active device, an authenticated
DELETE permanently revokes the device, clears its APNs token and advances its
token generation once. All associated Pairs become `revoked` and their
notification policies are disabled. Their unfinished `accepted`, `sending`
and `retryable_failed` events become `revoked` and their recoverable ciphertext
is cleared. Repeating the same DELETE leaves the generation unchanged.
Delayed writes and retries must respect the revocation.
Already-issued APNs requests or queued notifications can still produce a banner.

DELETE may arrive before a dispatched first POST. For an absent ID, the official
service requires an unexpired verified registration intent matching the device ID
and management bearer. Without it, the service returns `403 attest_required` and
creates no device row. An admitted cancellation consumes the new-identity
allowance and establishes a revoked identity. A later matching POST returns
`device_revoked`.
If POST wins, DELETE revokes the owned device. A bearer already bound to another ID
cannot be rebound. Existing authenticated devices and matching tombstone retries
retain ordinary management rate limits but are not blocked by live capacity or
new-identity daily admission exhaustion.

Sender compatibility is unchanged: after sender authentication, a device-revoked
pair GET returns its original `pair_id`, `installation_id` and `status:"revoked"`,
or HTTP 410 `pair_revoked`; claim/send/event-state routes also preserve the existing
Pair terminal contract, never `device_revoked`. Pair DELETE remains management
authenticated and idempotent. This lets old CLI versions retire local credentials
on their next reconcile/setup/send interaction. The CLI has no device management
bearer, device DELETE command or automatic re-pair action. Revocation blocks
relay access but leaves disconnected hosts responsible for local cleanup. An unconfirmed
401/403/404/503, timeout or unknown 410 retains local token/key for review or retry,
and retirement of one device's pairs must not affect another device's pairs.

The App first persists revocation intent and disables local pairing, decryption
and navigation for the device's entire origin scope. Failed/cancelled DELETE or
an old API's 404/405 retains pending intent and the management credential, never
claims success or silently creates a new identity. A validated terminal receipt
is persisted before local cleanup, whose failures remain resumable. A normal
identity reset requires this remote confirmation and local cleanup before saving
a new random ID/bearer; old pairs remain retired and must be explicitly paired
again. Ordinary token resynchronization never resets identity. Only confirmed
Keychain absence with healthy local metadata permits a separate, informed
abandon-and-rebuild action. Locked, damaged, unreadable or temporarily unavailable
credentials do not. That exceptional rebuild retains a non-secret record that the
old cloud identity could not be revoked; it cannot promise that old generic pushes
or duplicate notifications will stop. Original origins are never silently migrated.

### Retention, capacity and mixed versions

Device revocation is permanent. The original credentials and environment still
identify the revoked device, even after the ordinary Pair cleanup window. The
APNs token is cleared. Events retain their existing TTL. There is no public
device enumeration or compaction endpoint.

After ordinary Pair revocation or expiry, the original sender can still
authenticate its terminal status, installation/owner binding and policy
generation. Event ciphertext and retry history expire. Management retries still
use the original owner. Token invalidity or an old device timestamp alone does
not retire an active Pair. Where an older service has already discarded sender
identity, device-authenticated cancellation can end cloud responsibility;
explicit trusted SSH retirement ends local responsibility independently.

A new unknown cancellation identity shares the per-device daily pair-create
allowance (default 40). Each device has a permanent limit of 1024 unknown
terminal identities (`409 pair_cancellation_capacity`). Retries of an existing
Pair/terminal do not consume another new-identity admission; normal request limits
still apply. Bad management/sender credentials return 401; another device's Pair
returns `403 pair_mismatch`. A never-created Pair cannot authenticate an arbitrary
sender (the original sender GET remains 401).
The original management identity of a revoked device may confirm its terminal,
but cannot reactivate any Pair. A delayed create or claim cannot revive it.

Pair reads and policy writes add `policy_generation` (initially 0). A new App
passes its last trusted generation as the expected value in PATCH. Successful
same-value writes also increment it, fencing older in-flight requests. The
response is the exact committed Pair snapshot. A stale value returns
`409 policy_generation_conflict`; invalid values return
`400 invalid_policy_generation` (integer >= 0 and < MAX_SAFE_INTEGER required).
Only explicit conflict warrants bounded GET/retry with the latest persisted local
intent; an equal-value GET is never commit evidence. The policy update and
retirement of affected events are atomic. Old generation-less PATCH
remains accepted and increments generation, but old clients do not gain ordering
guarantees. New App/old API retains unconfirmed local disabled intent when version
capability is absent. Compatible services must continue to honor terminal states and generation checks across upgrades and rollbacks.

#### Pair notification switch

Pair creation accepts `policy:{turn_completed,needs_input}` with optional
`policy.notifications_enabled`. The gate starts closed without a push
subscription. With a token, an omitted gate defaults to true. Creation,
claim, GET and policy responses return `notifications_enabled` at the top
level. Existing Pairs keep their saved preferences.

The current App starts both base events, abnormal endings and QuickCommand
completions off for a new Pair. It chooses the delivery gate separately
based on push readiness. A replacement carries the saved preferences.
Before SSH claim the App conditionally writes the desired gate and both
base preferences on the pending Pair and verifies the committed receipt.
A missing gate on an older service permits only an enabled legacy pairing
with migration pending. A Pair intended to start muted requires a verified
closed gate before claim.

For legacy Pairs, a v1 policy PATCH that includes `notifications_enabled`
requires `policy_generation`. Omitting the gate preserves it. A migrated
Pair uses [unified notification preferences](remote-access-v1.md) with an
independent notification revision. Each Pair has its own conditional receipt.

Closing rejects new reminders with `policy_disabled` and retires unfinished
deliveries for this Pair atomically. Requests already outbound,
notifications accepted by APNs and alerts already displayed cannot be recalled.
Existing history and unread counts remain available. The App requires an API
that enforces the new switch. Existing CLI versions can send their original
envelopes. Delivery must stop before reverting to a service that ignores the gate.

The service supports 10,000 unrevoked live devices. Revoked identities remain
permanently retired and do not consume live capacity. New identities remain
subject to ordinary admission limits.

| Version combination | Behavior |
| --- | --- |
| New API + old App/CLI | Unrevoked registration/pairing/events continue; old writes cannot resurrect a revoked device; old CLI understands Pair terminal responses. |
| New App + old API | Same-identity POST/PUT recovery continues; unsupported DELETE stays locally disabled and pending with credentials retained, without automatic identity replacement. |
| New App/API + old CLI | Whole-device revocation works; the CLI converges on its next existing terminal-state interaction without a mandatory CLI upgrade. |
| Different signing environment or historical origin | New registration uses the current official origin; old identity revocation uses its exact original origin; no cross-environment rebinding. |

Device revocation requires a compatible API before a client can rely on it.
All subsequent service versions must continue rejecting token and Pair writes
for revoked identities. The v1 envelope, AAD, cryptography and golden vectors
are unchanged.

## Retry identity

Codex identity is the hash of source + thread + turn. Claude native idle completion
requires the unexpired random cycle created at `UserPromptSubmit`. Human-wait
notifications are independent of that association and never create or refresh it.
They have no upstream occurrence/tool ID: each actual invocation gets a fresh
random identity scoped by session digest, avoiding loss of separate parallel or
repeated waits without another persistent occurrence store. HTTP retries within
that invocation retain the identity and encrypted envelope; separately duplicated
upstream calls cannot be distinguished and can duplicate alerts. This limitation
is not hidden behind a time-window heuristic.

For OpenCode/Pi only, identity hashes source + native event + session + event/round
ID + TUI instance, then the locally captured verified locator. OpenCode uses its
native event ID and per-TUI in-memory instance across hot reload. Pi uses a fresh
random association per observed run and never fabricates completion after reload.
Two TUI instances showing the same root can notify their own exact terminals.
The local adapter stdin contains only revision, host runtime version, event,
session/event/instance IDs, Pi aborted=false, and optional bounded `summary`
(maximum 4096 bytes); other unknown
fields or invalid metadata are refused. It is not a public REST schema.

The local retry cache contains ciphertext and a locator digest, never hook content.
Same pair/source identity keeps nonce, expiry and ciphertext identical across
re-entry. Expired entries are rejected and retained as tombstones for another day.
The bounded cache holds 512 entries; saturation fails visibly to stderr while
allowing the Agent to continue. The Hook itself starts no daemon. Cross-system
delivery is not exactly-once.

## Request protection and daily admission budgets

All callers, including scripts, use the same authorization and resource limits.
Preflight limits apply per connecting IP (300/minute), service-wide
(5000/minute), and per credential and route family (120/minute). These
limits apply locally and converge over time. They are approximate across the
service. Users behind the same NAT share the connecting-IP allowance.
The official service also requires App Attest for new App registrations, new Pairs,
and increases in App-managed privileges. Existing authorized CLI senders and
connectors continue to use their scoped credentials.

Authenticated request budgets are separate for sending and management.
New-identity admission can apply before registration completes. New devices
are subject to service-wide, hourly, daily, IP and capacity limits.

Conservative configurable defaults, per UTC day:

| Admission | Default | HTTP 429 error |
| --- | ---: | --- |
| New device, service-wide | 200 | `registration_daily_limit` |
| New pair, per device | 40 | `pair_creation_daily_limit` |
| Claim, per verified pair | 20 | `claim_daily_limit` |
| Notification processing, per pair | 500 | `notification_pair_daily_limit` |
| Notification processing, per device (including tests) | 1000 | `notification_device_daily_limit` |
| Notification processing, service-wide | 5000 | `notification_global_daily_limit` |

One granted send attempt consumes one unit together from the service, device
and Pair daily budgets. Exhaustion at any tier leaves all three unchanged.
HTTP and background recovery share the same delivery lease. A duplicate sees
the original event state. Identical terminal events, active leases and retries
that are not due consume no new daily allowance. Different content under the
same ID still returns HTTP 409. Once granted, the attempt counts even when a
subsequent cancellation, authorization check or delivery failure prevents an APNs
acceptance. The event ceiling is five attempts. Request rate limits apply separately.
Owned registration, pair creation and completed-claim retries skip their new
admission budgets, while ordinary request protection still applies.

Errors use the existing `{ "error": "CODE" }` envelope. Daily budget rejection
includes positive integer `Retry-After` seconds to the next UTC day (1–86400).
`rate_limited` carries the remaining request window.
`preflight_rate_limited` returns 429 with a conservative 60 seconds.
If rate protection is unavailable the response is 503 `rate_limit_unavailable`.
Invalid budget configuration returns 503 `budget_configuration_invalid`.
Both specify 60 seconds. Existing APNs 429/503
state/error responses retain their meaning. Daily sending exhaustion does not
consume the management credential budget or prohibit policy disable/revoke,
device reads or token updates; those retain separate ordinary abuse protection.
Global exhaustion temporarily affects every user's new notifications.

The CLI preserves one initial POST plus at most one retry, a 60-second HTTP
timeout and the API command's 125-second context. A next-day Retry-After exits promptly
without a second POST; it never rotates event ID/nonce/ciphertext to evade a quota.
The 512-entry replay cache is not a daemon, spool or scheduled retry queue. App
clients do not automatically poll or re-pair on 429. Old App versions show a generic
failure with the new API; old CLI versions already exit within their command
budget. New clients retain generic fallback for older API errors. No encryption,
AAD, target, APNs payload or credential authority changes require simultaneous
upgrades. API/APNs acceptance still does not establish phone delivery/navigation.

## Reliability and strong target additions

These additions preserve the v1 public envelope and exact AES-GCM AAD above.
The plaintext remains a **top-level locator**, with optional `agent` restricted to
`codex`, `claude`, `opencode`, `pi`. Missing agent means “Agent”. Display metadata
is not a target identity field. Before `target verify` or `target resolve`, callers
must encode only the locator field whitelist; never forward decrypted display metadata such as agent/summary
field to the strict stdin decoder. The original golden vector is unchanged;
[protocol-v1-extended.json](../testdata/protocol-v1-extended.json) adds agent and
strong occupant fields using the same key/nonce/AAD convention.

### SSH diagnostics and recovery

`status --json [--pair ID]` adds `health`, `outbox` and
`capabilities.target:{resolve:true,tmux_occupant:"tmux-proc-v1"}`. Each
`health.<agent>` has `state`, `configuration_state`, `issues` (at most 12 fixed
`code/event/capability` objects), `restart_required`, and `loaded:"unknown"`.
An optional `recovery_action` is one of `continue_install`, `finish_uninstall`,
`uninstall_before_install`, `review_conflict`. Unknown values must not trigger
writes. These supplement, rather than replace, disk configuration state.
States are `not_installed`, `unsupported`, `not_configured`, `complete`, `partial`,
`modified`, `conflict`, `unknown`. Version and disk state are independent.
`complete` proves disk entry/conditions only, never that an Agent loaded them or
produced a real event. Old `hooks` remains its existing boolean ownership signal.
Tests of notification delivery do not alter hook health.

Codex/Claude persist a private bounded operation journal before ownership/config
writes. A retry of the same install/uninstall resumes only when configuration and
ownership match the recorded before/after states; a third state remains a
conflict. The journal contains configuration hashes, one bounded replacement and
before/after ownership, is mode 0600, and is deleted only after both commits.
Read-only discovery and health never complete a journal. Restoring a previous
Codex notifier manually without a pending journal leaves that notifier in
place. When no other owned commands remain, a new installation starts from
the current configuration. Old Claude records with insufficient evidence
for surviving commands still require review. Native OpenCode/Pi
retain their existing transactions: pending uninstall finishes first; changed
CLI/assets during pending install may require explicit uninstall before install.
The App must expose this even when `hooks:false`; disk completion still requires
an Agent restart and does not prove the running Agent loaded the configuration.

Codex parses root TOML notify argv, executable and preserved notifier chain;
Claude checks both UserPromptSubmit and Notification commands, type, timeout 10,
and the exact `^(permission_prompt|elicitation_dialog|idle_prompt)$` matcher.
An explicit `hooks install` can restore missing entries alongside new
third-party handlers. A replacement Codex notifier becomes the new chained
notifier and is restored on uninstall. Moved or duplicated Mobterm commands,
edited handlers still invoking Mobterm and unknown shapes require review.
OpenCode/Pi check effective roots, transaction, ownership, adapter revision,
rendered asset hash, CLI executable and the
OpenCode plugin reference. Their installation still requires an Agent restart;
no loaded-state inference is made. Unknown configuration is preserved.

`outbox` includes `pending`, `handed_off`, `terminated`, `next_attempt_at`, at most
8 `recent_errors`, and `waiting_for:"next_agent_event_or_explicit_flush"`.
An independent `outbox.error` means diagnostics could not safely read the store.
Status and `outbox status --json [--pair ID]` never send, migrate, or repair event
state. An interrupted transaction reports `outbox_recovery_required` until a
mutating operation resumes it. Pair status adds `local_status` and an optional
action independently of remote `status`.

- `outbox flush --json [--pair ID]`: user-triggered bounded send recovery.
  Also advances [QuickCommand completion intents](notification-v3.md) awaiting
  their first frozen envelope. The outbox counts above describe frozen events.
- `outbox refresh --json [--pair ID]`: at most 32 receipt GETs, never a POST.
- `pairs reconcile --json [--pair ID]`: authenticate original credentials and
  persist active status or retire explicitly revoked/expired records. For
  credentials already removed by an older CLI, reconcile can also withdraw
  a leftover local Runtime grant. This requires a matching retirement record
  for the Pair, API origin and current installation. The optional Pair filter
  applies to both paths. The response lists only queried Pairs.
- `pairs abandon --pair ID --json`: only a pending/pending_review attempt; removes
  local token/key and keeps a bounded redacted summary. This is **not** remote
  revocation or evidence that remote capacity has been freed.

- `pairs retire --stdin-frame --json`: exact local management through trusted SSH,
  permitted by the App only after durable cloud cancellation confirmation. The
  bounded v1 frame contains only `{v:1,api_url,pair_id,installation_id}`; origin is
  HTTPS and IDs use the existing opaque grammar. No device bearer or encryption
  key is accepted. CLI verifies current installation and the exact existing
  Pair's origin/installation/ID, compares the expected record inside the Store
  lock, persists a digest-only retirement marker before deleting credentials,
  and rereads persistence before success. The receipt is
  `{v:1,ok:true,api_url,pair_id,installation_id,status:"local_retired"|"local_absent"}`.
  Absence still requires a durable marker, preventing a delayed first setup save;
  repeated lost-receipt recovery is idempotent. This is local SSH management intent,
  **not** independent CLI proof of API revocation. Use authenticated
  `pairs reconcile --json --pair ID` first where sender terminal proof is available.
  An old CLI without this command leaves the App cleanup obligation visible with
  explicit update/maintenance guidance; never guess-delete unknown 401/404 rows.

All local Pair retirement paths commit the marker before withdrawing that
Pair's [Runtime grant](runtime-presence-v1.md#pair-retirement) and removing
credentials. The marker blocks late setup and enrollment even if the command
stops between writes. Retry the original cleanup after an interruption.
A new installation needs a new Pair and explicit grants. Its installation ID
cannot complete the old installation's cleanup. Frames and receipts remain v1.

Local active/review records and pending/pending_review records have separate
32-entry limits. Only active records send. Unknown authentication/404 retains
credentials for review; a transient active-pair network failure never deletes or
rebinds it. A lost claim reply is reconciled using the same authenticated pair GET
and installation. Confirmed inactive records and explicitly abandoned attempts
leave no local token/key, with at most 4096 digest-only retirement markers.
Markers are not evicted: reaching the bound rejects a new identity with
`retired_pair_capacity_reached`, while existing marker retries remain usable.
This protects delayed setup/transition from resurrecting an old ID after a rolling
history window. It does not increase the active/pending 32-entry limits.
Retirement does not affect another device. `unauthorized` suspends this pair;
policy denial terminates only that delivery. No automatic re-pair loop exists.

### Durable delivery ownership

Every eligible pair is independently persisted **before the first network send**.
A failed save is `not_saved`, never claimed queued. The command remains bounded to
125 seconds, each HTTP to 60 seconds. New events run before old due work. This
implementation allows one initial POST and at most one retry per event during
completion (`notify`), test and explicit flush commands. The same per-command
limit covers both fresh sending and later recovery. Retries wait outside store
locks, honor cancellation, and only wait when at least five seconds remain after
the delay. Other callers retain single-attempt behavior. Subsequent invocations
or explicit flush recover remaining persisted work. Flush selects
at most 32 records with at most 4 concurrent requests and pair round-robin.
The v1 notify/outbox path installs no daemon, cron or listener.
A running Runtime also checks locally admitted Agent events at startup,
after relay connections and at 30-second intervals. It uses the same
per-event due time, lease, attempt ceiling and handoff rules. A pass
handles up to 32 due events across active Pairs for the same installation
and HTTPS origin, with up to four concurrent requests. No relay connection
is required. Manual test sends are excluded, and QuickCommand completion
recovery remains separate. The `waiting_for` field retains its original
fallback value for clients that do not know the Runtime's status.

Current native observation/approval paths may launch a short-lived
`activity dispatch` child: 12 seconds total, at most 5 seconds of network draining,
one active and at most one pending successor per config root, no child spawning
another child. See [the dispatcher contract](compatibility.md#codex-approval-and-observation-dispatch).
The separately enabled [interaction helpers](native-interactions.md) are also
finite; this is not a blanket prohibition on every detached process.

The [current command-budget reference](cli-reference.md#notification-api-request-deadlines)
separates CLI/API limits from shorter native Hook and App caller deadlines. API
wire formats and credentials are unchanged by budget changes. Existing CLI
processes retain their earlier budgets and leases; new processes honor persisted
lease deadlines and write 65-second leases, so a binary replacement does not
shorten an in-flight lease.

Each delivery retains its original event ID, nonce, ciphertext, first creation
and one-hour expiry. Across calls at most 12 POST attempts are reserved durably.
Retry delay starts at 15 seconds and doubles to a four-minute base, with up to
25% positive jitter (five minutes maximum). Persisted next-attempt times round up
to seconds. A valid longer Retry-After is respected, including on HTTP error
responses with malformed JSON or failed body reads; these preserve the HTTP status
and use the fixed fallback code `invalid_api_response`. Integer overflow/excessive numeric headers saturate to one day
(which exceeds the original TTL), HTTP dates are supported, invalid headers use
the local delay. A retry at/after expiry terminates; expiry is never extended.

Only a structurally valid matching `event_id` response with
`outbox_handoff:true` transfers responsibility. Explicit terminal states win
before handoff. For `accepted/sending/retryable_failed`, handoff applies even
with HTTP 202/429/503: the receipt is retained and further local POSTs stop.
Without handoff, even 202 leaves local responsibility. Bad JSON, wrong event ID,
or a global health capability cannot imply receipt. Terminal/handed-off records
release large ciphertext; retry metadata and deduplication remain.

Receipt refresh uses the authorized existing single-event GET. A missing record
means `service_record_unavailable`; only after the known original expiry + 24h
may the CLI say `service_retention_may_have_elapsed`. Neither means delivered,
and neither causes a new event or re-POST. Service recovery continues independently
of the CLI after handoff. APNs acceptance, local receipt and user viewing are
separate stages; no phone delivery or exactly-once guarantee follows.

### Versioned local storage and migration

`outbox-v1/` uses 256 digest-prefix shards, each bounded to 2 MiB; this does not
increase Store.readJSON's 2 MiB limit for other configuration. A dedicated bounded
index (32 MiB) maintains exact pair/global counts. A bounded transaction journal
(36 MiB) atomically repairs interrupted shard/index commits. Every read/modify
uses the existing cross-process private lock and 0600 atomic writes. Network IO
never holds that lock; persisted lease owner and 65-second expiry prevent hook /
flush competition. Late results must still own the lease.

Pending limits are 512 per pair, 16384 per installation, 80 MiB serialized
envelopes. Deduplication/results last seven days, at most 4096 per pair and
131072 installation-wide. No valid pending record or protected tombstone is
evicted to admit another event. Fixed capacity errors ask for retry after expiry,
reconciliation, or an explicit flush. Source identity is an irreversible digest;
raw hook input, terminal output, directories, prompts and conversations are not
persisted. Seven days at 500 events/day for 32 devices fits the metadata budget.

Legacy events.json migrates idempotently to `legacy_unknown`, never an automatic
send queue. Its existing identity/envelope/expiry is preserved; no new expiry or occupant
proof is synthesized. At most 512 legacy unknown envelopes remain under the
same byte budget for their seven-day deduplication window. They are not known
terminal deliveries and are never dispatched. Authentication-only inspection
recognizes legacy native source hashes even after a location move or expiry;
it does not authorize navigation or extend expiry. The obsolete events.json is
removed only after the replacement store commits. Corruption is an error, never an
empty replacement database. A rollback must not replay the new outbox through an
old CLI. Seven-day source replay protection requires a recognizable upstream
identity. Claude human-wait callbacks have no authoritative occurrence ID and
cannot be recognized as arbitrary raw replays; unrelated waits are not merged
by timing. Nothing promises permanent recognition of arbitrary callbacks beyond
the retained source-identity window.

### Strong identity and explicit movement

New tmux locators include `occupant_id:"tmux-proc-v1:<64 lowercase hex>"`.
SHA-256 input is UTF-8 `os + "\n" + lowercased_boot_id + "\n" + decimal_pid +
"\n" + birth`. Linux uses boot_id and /proc/PID/stat starttime ticks; Darwin
uses kern.bootsessionuuid and kern.proc.pid starttime `seconds:microseconds`
via golang.org/x/sys. FreeBSD uses `kern.boot_id` and the kernel process
start time relative to boot. PID/name/second-resolution ps alone never
proves occupancy. Queries bracket process birth reads with matching pane,
pane_pid, full server identity and location snapshots. Missing/denied/reused
process identity fails without fallback.

`target verify --stdin-frame` remains strict about position. New
`target resolve --stdin-frame` returns `{v:1,status:"valid",locator:{...},
tmux_pane_pid:123}` for tmux; PID is absent for Herdr and is only an SSH control
proof. Resolve allows window changes **within the same tmux session** and keeps
installation, namespace, full `pid:start_time:session_created`, session, pane and
occupant identical. Cross-session changes are rejected. Respawn-pane retaining a
pane ID produces a new birth proof and is rejected. New clients must validate
before/after final conditional navigation and compare the resolved pane_pid in
the final tmux selection command.

Herdr resolve checks the same installation, namespace and socket incarnation
before/after one structured snapshot, then uniquely finds terminal_id==occupant_id
across workspace/tab/pane. Duplicate terminal IDs or pane slots, restart, restore
with new terminal ID and namespace change fail. It does not consult shared focus.
Old tmux locators without a strong occupant are available as history/manual-open
only in the new App; no live proof can be added retroactively. Old Herdr locators
with valid existing socket/terminal/occupant proof can resolve. The new guarantee
requires both CLI and App: an old App retains only its original navigation checks.

### API, APNs and rollout compatibility

The API announces per-event handoff only after it durably holds the original
envelope. A legacy event missing that envelope cannot claim handoff or recover
automatically. A same-content retry of a nonterminal event can restore it with
the original state, attempt count and expiry. After handoff the service resumes
eligible deliveries independently, subject to the same quotas and authorization.
Terminal metadata remains until original expiry plus 24 hours. Recoverable
ciphertext is cleared. Clients need no new envelope or access permission.

APNs keeps original generic/test loc-keys and encrypted envelope, adds a safe
`title:"MobTerm"`, `mutable-content:1`, and a per-pair/event 64-hex collapse ID: SHA-256 of UTF-8
`mobterm-apns-v1\nPAIR_ID\nEVENT_ID` with no trailing newline.
Different events never collapse by target. Initial sends, retries and recovered
deliveries may add `aps["thread-id"] = "mobterm-pair-v1:" + pair_id`. All three event
kinds on the same Pair share that display group; another Pair or re-pairing uses a
new group. The opaque Pair ID already exists in the envelope and is not a secret;
no connection name, account, address or target is included. Grouping is never an
authentication or navigation identity, and iOS/user settings control its display.

Both the complete wire payload and its conservative Foundation reserialization
must fit 4096 bytes. For these ASCII fields the second budget counts one
extra byte per raw `/`. An oversized base payload returns HTTP 413
`apns_payload_too_large`. If only the grouped candidate exceeds either
limit, omit `thread-id` and keep the entire base payload unchanged.

`turn_completed`, `needs_input` and `test` keep ordinary Active notifications
and `sound:"default"`. `apns-priority:10` sets transport priority. The service
omits `interruption-level`. Devices enrolled in the [v2 ledger](protocol-v2.md)
receive the current absolute `aps.badge` even for a v1 envelope. A test adds
no unread item. Legacy devices receive no badge.

A new API keeps the original envelope/loc-keys for old App/NSE consumers, and
recovered old queue envelopes use the same optional grouping builder. An old App
ignores extension flags; an old API still provides generic ungrouped notifications
but cannot guarantee NSE spool/preview invocation. The NSE decrypts details on the device.
Agent preview can include a separately permitted local connection name.
[Message excerpts](security.md#message-summaries-and-preview-consent) have
an independent preview setting. When permitted, a locked extension may
use its separate key after first unlock to display only the excerpt and
generic event type. Missing keys, unavailable storage, timeout or error
fall back to original safe content while retaining the system thread ID.

Optional grouping requires no CLI update, re-pairing or coordinated upgrade.
New App settings work with an old API; system grouping requires an API that
supplies the group. A client can transfer responsibility only to a service that
supports durable handoff. To withdraw that support, stop accepting new handoffs
and drain or explicitly terminate outstanding deliveries, or continue recovery
until those obligations end.

Target commands on failure return nonzero with
`{v:1,ok:false,error:CODE}`. Codes are `target_upgrade_required` (old tmux proof),
`target_version_below_minimum` (tmux <3.2 or Herdr <0.9.1), `target_version_unknown` (unrecognized version),
`installation_replaced`, `target_invalid` (definite missing/replaced/ambiguous
identity), and `target_query_unavailable` (query, permission or unavailable birth
proof). Temporary inability to query does not prove the terminal was replaced.

Foreground availability clients negotiate `read_only_target_protocols: [1]`
using `status --installation-json --read-only`, then send
`target resolve --stdin-frame --read-only` to the same executable. Both only
inspect an existing private installation. An empty/unreadable store or an old
CLI rejecting the flags leaves availability unconfirmed. The caller never
retries through an initializing status/resolve command. Explicit setup and
legacy installation status retain their initialization behavior.

A complete snapshot without the expected target, a confirmed absent/replaced
socket, a changed process birth or the disappearance of the original tmux
server PID provide definitive evidence. Failure to execute tmux, permission,
malformed or unsupported snapshots, refused connections, cancellation and
transient identity reads cannot establish that a terminal ended. A move within
the strong target’s permitted scope is resolved to its current location. If
it moves again before strict verification, verify fails and the caller may retry.
Preflight performs no select, attach, terminal creation, API lookup or cleanup.

## Remote interactions

[Interaction wire v1](interaction-v1.md) defines the independent 64 KiB SSH
command family, per-kind explicit opt-in, signed request/answer bytes and durable
at-most-once native dispatch. Existing approval v3, v1/v2 encrypted envelopes,
pairing, revocation and target resolution retain their existing contracts.

## Optional encrypted message summary

`summary` is an optional string in the same **top-level** v1 plaintext as the
Locator and optional `agent`; it is never a nested Locator or an outer envelope
field. The new [summary vector](../testdata/protocol-v1-summary.json) supplements,
and does not replace, the original vectors. Old consumers ignore it; missing or
invalid optional text in the new App degrades to the authenticated status. Core
identity/authentication failure still rejects the event.

The sender selects the first natural-language paragraph of the current attributed
assistant reply, removes ANSI/OSC, control and bidi-override characters, collapses
whitespace and clips at complete characters (common combining/emoji clusters are
kept together), to at most 120 Unicode scalars and 512 UTF-8 bytes. Code-, JSON-,
reasoning- and attachment-only sources produce no summary. The API cannot decrypt
it and its strict outer whitelist still rejects plaintext `summary`.

The 2800-byte ciphertext/tag and whole 4096-byte APNs/Foundation budgets remain.
The sender shortens or omits optional summary before rejecting required identity;
any changed plaintext after an encryption attempt uses a fresh nonce. The first
durable delivery freezes event ID, expiry, nonce and ciphertext, including summary.
Re-entry with different assistant text does not reseal it. Negotiated v2 downgrade
uses the same frozen message summary and existing single-delivery path; unsupported
failed/interrupted states never become fictitious v1 completions.

New CLI + old App/NSE/current API keeps notification and navigation semantics.
Old CLI + new App/NSE has state-only rendering and cannot gain the new sender-side
Codex attribution protection. No API runtime change, migration or deployment is
needed for this optional ciphertext extension. Upgrade affected owned adapters
alongside CLI; old strict adapters/CLI combinations and activation requirements
are documented in [compatibility](compatibility.md).

## Local SSH message body protocol 1

An enrolled Pair with `notification.body/v1` can also carry the signed read
in [encrypted pages](runtime-business-v1.md#read-a-selected-notification-body).
The standalone SSH exchange below returns a single response.

A capable installation advertises `message_body_protocols: [1]` in
`status --installation-json --read-only`. Clients check the actual installation
and CLI path before issuing `message read --stdin-frame` on a separate
authenticated non-PTY SSH stream. Unknown command/flag means unsupported; use
the authenticated summary. The request uses the existing four-byte big-endian
length and 16 KiB maximum. There is no path, command, transcript or latest lookup.

The request is an object containing version `v:1`, `api_url` (exact paired
HTTPS origin without trailing slash), `installation_id`, `pair_id`, `event_id`,
`envelope_digest`, `nonce` (fresh opaque ID), `expires_at` (Unix seconds, strictly
after server time and at most 60 seconds ahead) and `proof`. Compute lower-case
hex SHA-256 of the UTF-8 LF-joined original envelope AAD, envelope nonce and
ciphertext (the last two as their original standard Base64 strings) for
`envelope_digest`. Both original envelope versions keep their existing AAD.
Derive a 32-byte key with HKDF-SHA256 from the pair encryption key, UTF-8 pair
ID as salt and UTF-8 `mobterm/message-body/1` as info. Sign the UTF-8 LF-join
of these literal values, in order, with no trailing LF:

```text
mobterm/message-body/1
api_url
installation_id
pair_id
event_id
envelope_digest
nonce
expires_at
```

Use unpadded decimal for seconds and standard padded Base64 for the HMAC-SHA256
proof. Fields are restricted to the existing HTTPS origin or ASCII IDs, digest,
and integer formats. See the [interoperability vector](../testdata/message-body-v1.json).

Success responses echo v, api_url, installation_id, pair_id, event_id,
envelope_digest and nonce. Status is `available`, `missing` (no retained
verified original, including failed save or eviction), `too_large`, `denied`
(binding/proof mismatch) or `unavailable` (local read temporarily failed).
Malformed requests fail the command. Only available carries `body_base64`,
`byte_count`, lower-case hex SHA-256 `digest` and `expires_at` (original archive
expiry). Limit stdout to 768 KiB including JSON before decoding. Match every
echoed identity and nonce, enforce a 512 KiB decoded limit, validate UTF-8,
length and digest. The digest checks integrity; SSH and the pair proof
authorize the original read. A new archive entry is never inferred from a
matching session or summary.
