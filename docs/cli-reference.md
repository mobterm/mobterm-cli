# CLI reference

Run `mobterm-cli --help` for the commands available in your installation.
Use `mobterm-cli help upgrade` or `mobterm-cli hooks install --help` for a
command's options. A compatible App discovers machine operations through the
CLI's advertised capabilities.

| Task | Commands and further reading |
| --- | --- |
| Read or apply a Pair remote interaction grant | `access configuration\|apply --stdin-frame --json` over trusted SSH. See [remote access v1](remote-access-v1.md). |
| Identify the installed build | `version` prints the version, revision and platform. |
| Inspect configuration and delivery | `status`, `doctor`, `test` and `outbox`. See [usage and diagnosis](usage.md). |
| Find, read or manage Agent conversations | `agent-workspace inspect\|send\|status\|upload\|download --stdin-frame` through [the authenticated daemon](agent-workspace-v1.md), with a [read-only terminal lookup](agent-workspace-v1.md#terminal-suggestions-for-manually-launched-agents) for existing indexed sessions when absent |
| Start, close or check an Agent session | `agent-session start\|reply\|inspect\|close\|status --stdin-frame` as SSH fallback. See [managed conversations](agent-session-v2.md) and [foreground sessions](agent-session-v1.md). |
| Manage an Agent integration or binary | `hooks` and `upgrade`. See [installation](install.md). |
| Inspect or recover pairings | `status` and `pairs`. See [pairing and recovery](usage.md). |
| Implement an App command or Agent callback | Use the relevant [protocol contract](README.md#implementing-a-protocol-client) for frames, receipts and exit status. |

The installed Pi extension uses the local-only `interaction pi-gate` probe
when its effective policy needs checking. The probe reads local grants even
during installation maintenance. A verified disabled decision is reusable
while its grant files, Pairs and installation retain their identity and revision.
Ordinary tools proceed immediately on an unconfigured installation. Success
returns a `gate_enabled` boolean.
An unreadable effective policy returns an error. See [native interactions](native-interactions.md).

## Terminal output

Help wraps text to fit the terminal width.

When stdout is a terminal, `status`, `hooks install`, `hooks uninstall`, `hooks reconcile`,
`endpoints`, `test` and `upgrade` show human-readable results. Redirecting stdout or
passing `--json` selects the existing JSON format. For a test notification,
the result distinguishes local queuing, API acceptance and APNs acceptance.
Phone display requires observation on the device.

- Append `--color=auto|always|never` to help or a human command (choose one
  value). In auto mode, nonempty `NO_COLOR` (including `0`) disables color,
  then nonzero `CLICOLOR_FORCE` can force it, then `CLICOLOR=0` disables it.
  Otherwise color follows the output descriptor and terminal environment.
- `--plain` takes precedence over color settings and turns off decorative
  symbols, dynamic updates and hyperlinks. It preserves the selected result
  format. `NO_COLOR` alone preserves layout and live progress.
- Width, UTF-8 locale, color and refresh capability are evaluated separately.
  Monochrome ANSI terminals can still refresh progress. Unrecognized cursor
  capabilities use static stages. Terminals soft-wrap the continuous release
  URL so it can be copied even in a narrow pane. Help adds clickable links on
  recognized direct terminals such as iTerm2, WezTerm and Ghostty.
- Machine protocols, stdin frames, Agent callbacks and the single-line
  `version` probe keep their established formats, including with forced color.

### API endpoints

The CLI and daemon share a route per configuration directory and official
environment. Use the following commands under the daemon's OS account.

```sh
mobterm-cli endpoints list
mobterm-cli endpoints probe
mobterm-cli endpoints use api-us-1.mobterm.app
mobterm-cli endpoints auto
mobterm-cli endpoints list --environment sandbox --json
```

- `list` shows the current selection, the primary and the most recent
  observations. It refreshes an absent or stale list. An asterisk identifies
  the current route. The status text also works without terminal colors.
- `probe` requests an immediate refresh and parallel HTTPS and WebSocket
  checks. A successful check measures transport reachability. Each operation
  still needs its own authorization.
- `use HOST` selects a bare hostname from the verified list. A manual choice
  stays pinned through transient failures. A signed withdrawal returns it to
  automatic mode. Restoring the host makes it eligible again.
- `auto` resumes automatic selection and measures the available routes.
  This is the default for a new installation.

Append `--environment sandbox` for a development installation. The default
is `production`. For example, select a Sandbox endpoint with
`mobterm-cli endpoints use api-sandbox-us-1.mobterm.app --environment sandbox`.
Use the original API address for `daemon --origin` operations. A selection
does not change the Pair, daemon identity, SSH destination or a custom API
URL. It also leaves a stopped daemon stopped.

The paired daemon refreshes the signed list about every two minutes using
the current route and a conditional GET. It checks route quality on startup,
about every 20 minutes, after a stable change of network addresses and
after transport failures. On first contact the primary gets a head start.
If it stalls, the CLI can retrieve the list through a bundled regional
address. A standalone CLI also refreshes stale routes on business requests
with sufficient time remaining. See [endpoint trust](security.md#api-endpoint-trust).

Automatic selection weights failures heavily and favors the primary within
100 ms or 25% of the best score, whichever is larger. A second comparison
confirms a substantial improvement. Normal automatic changes have a
five-minute cooldown. Repeated failure with a healthy alternative and a
signed withdrawal can bypass this delay. When every probe fails, the
selection stays put. New business requests use a changed route immediately.
A live connector checks the selection every two seconds and allows a short
drain for active work before reconnecting. No route change resends a command.

If the Worker rejects a regional proxy with HTTP 403 and `proxy_rejected`,
the CLI treats the response as a gateway failure. The Pair keeps its state,
pending deliveries follow their existing retry policy, and the daemon can
reconnect through the next selected route after any `Retry-After` delay.
Other authorization denials keep their normal handling. HTTP 503 responses
can carry an APNs handoff receipt or report Runtime availability, so they
do not penalize the route.

Redirect stdout or use `--json` for a versioned record with `mode` (`auto` or
`manual`), `environment`, `current`, `revision`, `manifest_valid`, `offline` and
`endpoints`. Each row identifies the host, whether it is primary and whether
it is active. Health is `good`, `degraded`, `poor`, `unreachable` or `unknown`.
Two consecutive failed checks can mark an endpoint unreachable within
the probe budget, even if a longer connection eventually succeeds.
Timestamps are Unix seconds. `latency_ms` is smoothed and `loss_permille`
tracks weighted unsuccessful requests per thousand. A check can complete
successfully with unknown health, such as when the host is offline.

### Read pairing status

`mobterm-cli status` checks saved Pairs except attempts isolated for review.
Once an interrupted attempt has remained unresolved for 24 hours, the CLI
lists it with `quarantined_at` and `pending_since` in Unix seconds. It no
longer takes a regular pending slot. Use `status --json --pair ID` to check
it immediately. A matching active response finishes the local claim. A
confirmed expiration or revocation removes the credentials. After successful
cleanup the result reports `local_saved: false`.

The daemon checks pending attempts at startup, on a relay connection and
every 15 minutes. Setup also checks other attempts on the same service.
Isolated attempts receive a daily check, including at seven days. If a
result is still unknown, the CLI keeps the credentials for review.
Use `pairs reconcile --json --pair ID` to retry an unresolved check.
`pairs abandon --json --pair ID` discards a pending attempt locally.
Use the App to cancel the pairing on the service as well.

A running daemon that reports `pair_retirement:true` in
`mobterm-cli daemon status --origin ORIGIN --json` also checks active and
review-required Pairs over HTTPS. After confirmed cancellation, it removes
the original credentials and withdraws the matching Runtime grant.
The [automatic checks](runtime-presence-v1.md#pair-retirement) run without
an SSH session. An older daemon, a stopped daemon or an unverified process
omits the field even when the installed CLI supports this feature.

If a pending attempt receives
HTTP 401 `unauthorized`, the CLI checks whether another locally active Pair
has a matching active response for the same installation and API origin.
When it does, the rejected attempt appears as a warning and does not make
the command fail. In `status --json` its entry in `pairs` has
`status: credentials_review_required`, `http_status: 401` and
`action: reconcile_or_abandon_pending`. Its `local_status` stays `pending`
or `pending_review`. The CLI keeps the record because an authentication
failure alone cannot establish whether a previous claim succeeded.

Without a verified active Pair for that origin, the rejection still fails
the command. Other request failures also retain their nonzero exit.
Use [`status --json --pair ID`](protocol-v1.md#pair-setup-over-ssh) to verify a specific
Pair. A failed check always exits nonzero, even when another Pair is active.

### Inspect existing Agent integrations

When status reports `continue_install`, `mobterm-cli hooks install --agent NAME --finish-pending --json` finishes only the recorded transaction. Its success receipt includes `recovered: true`. It can run after an Agent downgrade, refuses a missing or conflicting transaction, and leaves other unconfigured components alone. Use ordinary uninstall for a pending removal.

`mobterm-cli hooks choose` lets you [select optional integrations](install.md#updating-existing-agent-integrations)
in a terminal. Without interactive input and output, the selection is skipped.
`mobterm-cli hooks reconcile --check --json` returns bounded component
results. Add `--agents codex,pi` to include only those two Agents, including
their missing integrations. Use `--all` to include every detected Agent.
Omit `--check` to apply the selected changes.
`mobterm-cli doctor --scope agent --agent codex` provides local
guidance for the same Agent configuration. Detailed ownership, path, format
and file-safety categories are defined by the [integration receipt](protocol-v1.md#integration-reconciliation-over-ssh).
Disk evidence and runtime loading are reported independently.

### Upgrade progress

`mobterm-cli upgrade` selects the latest stable Release. Use `--version vX.Y.Z`
to request a specific stable tag. See [Upgrade](install.md#upgrade) for the
installation requirements and service checks. A live Linux system service
requires [administrator authorization](install.md#system-service-upgrades)
for replacement. The installer reports `administrator_required` before
replacement when that authorization or a supporting release is missing.

JSON reports the resolved `version` and whether the binary was replaced
(`upgraded`). When the installed stable version is current or newer, the
default command returns that version and `upgraded: false`. In a terminal,
choose optional integrations before upgrading. In automation and JSON mode,
Agent settings stay unchanged unless you set `--agents all` or give an exact
list such as `--agents codex,pi`. Use `--agents none` to skip the prompt.
A successful upgrade without setup returns `integration_state: "skipped"`
and no integration receipt.
Exit 2 preserves the replacement result when integrations need review or
the result could not be confirmed. A failed latest lookup has an empty
`version`, and a runtime recovery failure can occur after replacement.
In this case interactive output identifies the replacement version and path.
Check `daemon status` for each affected origin before retrying. Requested
integration updates run only after a successful upgrade or version check.

On an interactive run, progress goes to stderr and the installed version and
path go to stdout. `--progress=auto` draws a single line for slower updates.
Known response lengths show actual bytes and a percentage. Unknown lengths show
bytes and elapsed time. CI and redirected stderr use static stages. Select
`--progress=plain` for stage lines or `--progress=never` to suppress them.
`upgrade --json` and redirected stdout suppress progress on both streams.

## Notification API request deadlines

The CLI enforces the following budgets in
[command dispatch](../internal/cli/main.go), the [API transport](../internal/cli/api.go)
and the [activity dispatcher](../internal/cli/activity_dispatch.go).
See the [approval](protocol-v2.md#native-approval-over-ssh),
[interaction](native-interactions.md) and [Doctor](doctor-v1.md) contracts
for their independent lifetimes.

| Command or phase | Maximum budget |
| --- | --- |
| `setup`, `notify`, `test`, full/pair `status`, `outbox flush/refresh`, `pairs reconcile` | 125 seconds total, including retries/readback and persistence |
| `agent-session`, `agent-workspace` | 20 seconds total, including a 14-second host handler budget |
| One notification API request | 60 seconds including any route check, DNS, connection, TLS, headers and body |
| `endpoints list`, `probe`, `use` and `auto` | 15 seconds for the entire command, including discovery and confirmation |
| Agent version probe | 20 seconds |
| `daemon adopt-install` | 30 seconds for runtime adoption |
| `hooks reconcile` | 60 seconds total; parallel candidate probes up to 20 seconds, then up to 8 seconds per Agent for local planning, locking and writing |
| `hooks install`, `status --agents-json` | 25 seconds including probe and cleanup |
| `status --installation-json`, hook removal and other default local commands | 10 seconds |
| `observe` | 2 seconds |
| `activity dispatch` | 12 seconds total; at most 5 seconds for network draining |
| Other `activity` commands | 5 seconds |
| `approval` commands | 125 seconds; native permission request lifetime is at most 120 seconds within the configured 130-second host Hook deadline |
| `interaction` commands | 335 seconds; supported native question/helper lifetimes have a separate 300-second maximum |
| `upgrade` | 2 minutes for download and replacement, plus 10 seconds for readback and capability detection and 62 seconds for setup and process cleanup |

`status --agents-json`, full status and installation/capability queries carry
the [full integration support policy](protocol-v1.md#read-only-agent-discovery).
Discovery reports the observed and minimum versions separately from configuration
health. Installation-only queries do not probe installed Agents.

The API transport verifies certificates, respects proxy rules, supports HTTP/2
and refuses redirects. A shorter parent deadline or cancellation takes precedence.
The standalone transport uses up to nine seconds of the existing request
budget for a needed probe, or up to two seconds for a list refresh alone.
Requests with ten seconds or less remaining use the cached route directly.
Each request reserves the final second for persistence, or one fifth of the
remaining time if less than five seconds remain. Installed hooks can impose a
shorter timeout. An approved integration update may change MobTerm-owned hook timeouts
when applying the new templates.

Completion reminders and explicit outbox flushes share the network budget
between capability negotiation and delivery. A retryable completion or capability
failure allows one additional attempt using the original event and ciphertext
where applicable. The randomized wait starts at 15–18.75 seconds, honors
longer `Retry-After` values and requires at least five seconds left after the wait.
Cancellation ends it. Ordinary Codex observations can save activity and launch a
[bounded dispatcher](compatibility.md#codex-approval-and-observation-dispatch).
For a shared-daemon Codex question, `observe` waits at most 1.5 seconds within
its own budget for a worker acknowledgment. A blocking question is checked
after Hook return with six bounded delays inside a four-second context.
The optional async follow-up waiter keeps its existing 300-second deadline.
Hooks do not start an idle scheduler. A running Runtime can
[retry pending Agent notifications](usage.md) over HTTPS.

The App allows 135 seconds for the SSH `setup` exchange and 150 seconds for
the overall setup call, including opening the stream. Its separate pairing
readback (`status --json --pair ID`) also allows 135 seconds. This leaves
time for the CLI to look up a lost claim response and save the result.
Other generic SSH notification queries keep their 75-second wait.
Earlier clients can still stop waiting during a 125-second command.
For phase-level evidence see [troubleshooting](usage.md#troubleshooting).

## Local Remote Runtime management

A compatible installation advertises integer `1` in
`runtime_lifecycle_protocols` from installation status and capabilities. Run
the CLI as the same non-root account that owns its configuration. Select the
canonical HTTPS origin (lowercase host, no trailing slash or default port).

```sh
mobterm-cli daemon status --origin https://api.example.invalid --json
mobterm-cli daemon start --origin https://api.example.invalid --json
mobterm-cli daemon ensure --origin https://api.example.invalid --json
mobterm-cli daemon enable-supervision --origin https://api.example.invalid --json
mobterm-cli daemon disable-supervision --origin https://api.example.invalid --json
mobterm-cli daemon restart --origin https://api.example.invalid --json
mobterm-cli daemon stop --origin https://api.example.invalid --json
```

Installed builds advertising `runtime_persistent_service_protocols:[1]` accept the
local installer’s `daemon adopt-install --origin HTTPS_ORIGIN --json`.
On Linux with systemd, this command first checks for a reachable user
manager with linger and a persistent service directory. If boot startup
through the account cannot be verified, the command tries system
registration. If the system manager or noninteractive sudo check fails
before registration, it tries user-level startup. Pass `--user-service`
to skip the sudo check.
An existing or pending system registration needs administrator support.
For `runtime_system_install_permission` check the original service before
retrying with authorization.
For a [verified Linux system unit](install.md#system-service-controls), the
same daemon commands can stop, restart and start it with noninteractive sudo.
Disabling supervision preserves the original unit on disk and reports
`system_supervision_disabled: true`, `service_level: manual`,
`policy_source: disabled` and `supervision_backend: systemd`.
Enabling supervision restores that registration and honors a manual stop.
A manually stopped scope can request an administrator-owned definition through
`daemon prepare-system --origin HTTPS_ORIGIN --json`. The plan contains
`system_service.path`, `definition`, `uid` and `sha256`. Administrator registration
and cleanup are separate actions described in the [installation guide](install.md#administrator-provisioned-boot-service).
On FreeBSD the plan supplies an rc.d script for a fixed non-root account.
Detached operation reports `manual`. A jail does not establish host boot readiness.
The read-only `capabilities --json` response advertises the same persistent
service protocol as installation status so live updates can check it before stopping a scope.
These two operations require local arguments. They accept no stdin frame.

On status and successful lifecycle actions (start, stop, restart, ensure,
supervision changes and install adoption), `service_level` reports `boot`, `login`, `session` (volatile or legacy service)
or `manual`. Optional `policy_source` records install, explicit enable, disable
or administrator selection (`install`, `explicit`, `disabled`, `administrator`).
`service_reason` reports an unavailable manager or registration directory,
unconfirmed linger, disabled service or pending administrator registration where
applicable. On Linux `linger_disabled` and `linger_unconfirmed` distinguish
login-only startup from an inconclusive check. `volatile_service_path`
indicates a unit or enablement link in a runtime directory.

After a paired service stop or restart, trusted SSH can read the saved operation
using `daemon maintenance-status --stdin-frame --json`. Supply the same Pair ID
and frozen lifecycle frame. See [installed service maintenance](runtime-business-v1.md#installed-service-maintenance).

The JSON result has `v`, `api_url`, `installation_id`, `runtime_id`,
`run_epoch`, `stop_generation`, `manual_stop`, `installed_version` and
`state`. A verified running child also supplies `running_version` and an optional `relay_connected` socket hint.
`state=stopped` comes from local process evidence. An unverified peer or store
produces an error. A privileged account receives `state=unsupported` and
`reason=privileged_user` on status/start/ensure/restart.

Installation and daemon status can include a `host_os` string for choosing
an icon. A process samples this once. On Linux the CLI reads only the
distribution `ID` from `/etc/os-release`, using `/usr/lib/os-release` if the
former is absent. It accepts 1–32 characters from `[a-z0-9._-]` and falls
back to `linux`. Other builds report their Go OS name (`darwin`, `freebsd`).
Use the one-line `version` platform for
release selection and verified installation identifiers for authorization.

`doctor --scope storage --offline --json` reports counts of existing scopes,
manual stops, verified running processes and observed version mismatches.

SSH clients invoke `daemon OP --stdin-frame --json`: a four-byte big-endian
length followed by one JSON object (at most 4096 bytes) and EOF. Read
`status` with v=1, api_url and installation_id. Freeze runtime_id, the
observed stop_generation and a fresh operation_id for a lifecycle mutation.
A stale operation returns an error. After an uncertain outcome read status.
In particular, a failed `start` may follow a committed launch. Check the same
installation, Runtime ID and origin. A verified new run has an advanced
`stop_generation`, a new `run_epoch`, `manual_stop=false` and a running child.
Avoid replaying the start while waiting for verification.
A successful manual stop suppresses ensure until explicit start/restart.
After scope and generation checks, stop saves this intent before retiring
any pending session service. If cleanup fails, status reports
`manual_stop=true` and `service_cleanup_pending=true`. Retry the original
stop request to finish cleanup. The optional cleanup field is omitted after
verified retirement and in older builds.
Checks of a running or manually stopped scope through ensure are idempotent.
Builds advertising `runtime_supervision_protocols:[1]` accept `enable-supervision`
and `disable-supervision` with the same scope, operation and generation checks.
The read-only `capabilities --json` also reports `runtime_supervision_backend` without initializing a scope. After a mode change, read status again. Optional fields include `supervision_mode`
(`detached` or `user_session`), `supervision_backend` on status and lifecycle actions (`systemd`, `launchd`
or `unavailable`), local `health`, `relay_reason`, `recovery_count`, `last_recovery_at`
and `cooldown_until` (Unix seconds). Between supervised attempts, status reports
`state=starting` with `health=recovering` when the session manager confirms the
service is registered. If the manager confirms its absence and the lifetime lock
is free, status reports stopped. An inconclusive manager lookup reports
`health=unresponsive` with `reason=runtime_service_unverified`.
If the crash budget is exhausted and the process has exited, status reports
`state=stopped` with `health=cooldown`. A fresh status after the cooldown expires
reports `health=stopped`, allowing an explicit start. A held lifetime lock and
unconfirmed IPC produce `state=starting` with `health=unresponsive`, including
when a caller repeats the original stop request. The `manual_stop` field records
the user's intent. Confirm exit from the observed state. A healthy control loop can report
`health=ready` while the relay is offline. Only fresh signed Pair evidence verifies
that a business route is available.

On a running daemon, `relay_reason` describes the shared socket. The first
grant or a confirmation that wakes a refused connector can return
`reconnecting` while the dial is pending. Revoking the last grant leaves
the process running with `relay_reason=offline`. Other active grants keep
their shared connection. If the relay hint is missing, read `daemon status`
again to check the connector.

Disabling supervision after a supervised process has exited retires its service
and clears the old cooldown. The result is a stopped, detached instance. A
previous manual stop still suppresses `ensure`; use `start` to run it again.

**Current supervision policy.** The following timings bound local work and automatic recovery. Any tuning must still honor manual stop, verify the service identity on each admission and prevent restart storms.

While the configuration store is busy, a session-managed process retries admission
locally. Each lock wait has a three-second budget. The process releases its
lifecycle locks between attempts, backs off from 250 ms to five seconds and
rechecks the current service identity and stop intent. These waits do not consume
a crash recovery or admit business work.

An orderly manager shutdown that finishes draining and recording its exit
does not consume a crash recovery at the next login or boot. A late exit
from an older run cannot clear another run's budget. A crash or an
unconfirmed shutdown still counts toward the recovery limit.
Session recovery waits at least five seconds between automatic starts. After
three consecutive recoveries without a minute of stable operation, the next
attempt records a five-minute cooldown and exits successfully. Explicit start
after cooldown rearms the service. Each admitted incarnation advances both the
epoch and generation before serving. On Linux a 30-second systemd watchdog checks
progress of the same control loop that serves IPC and reconciles network workers.
A supervised Runtime can exit after bounded cancellation and drain if a
worker exceeds its host deadline by more than eight seconds. This allowance
covers receipt persistence, socket output and scheduling. Ordinary WSS work
has at most ten seconds. Once authenticated and admitted, Doctor and
integration work can use the remaining signed request window of up to
30 seconds. Earlier execution and claim deadlines still apply.
Ordinary work and an offline relay keep the process running. On macOS,
launchd monitors abnormal exit and cannot detect a fully frozen process.
Detached mode relies on a later explicit start or eligible ensure after process death.

While running, the Runtime checks due QuickCommand completion intents in
its installation and API origin. This work uses the original Pair sender
authorization independently of presence grants. Stopping the Runtime cancels
the check; explicit `outbox flush --json` remains available.

Runtime status may initialize a private origin-specific local identity for the
verified installation. Its management commands have a ten-second budget.

`enroll` and `revoke` additionally require pair_id and the next per-Pair
grant_generation (1 for initial enrollment); use a lowercase random UUID
for operation_id. Enrollment authorizes signed presence and the explicitly
selected capabilities. Revocation clears both. Both receipts contain
grant_generation, enrollment_id (the operation ID), credential_generation
and connector_hash (lowercase hex SHA-256 of the connector token text).
Replaying the latest identical grant action returns its descriptor even after
a lifecycle operation. A Pair must be active and match the installation and
origin to enroll. All other cloud grants are managed independently. See
[Remote Runtime presence v1](runtime-presence-v1.md). After committing the binding, clients that read `confirm_enrollment:true` send the same Pair, enrollment ID, grant generation and capabilities using `daemon confirm-enrollment --stdin-frame --json`. The idempotent acknowledgment wakes the current connector and leaves the daemon lifecycle unchanged.

Run `daemon rotate-connector --origin HTTPS_ORIGIN --json` from the owning
account to rotate the shared connector secret. This affects all enrolled
Pairs for this origin. The CLI journals the proposed secret locally, submits
the digest with the previous credential, and verifies the new generation
with the proposed credential before switching its connector. After an
interrupted rotation, repeat this command to recover the journaled operation.
The result reports the active `credential_generation`. The host can
[confirm a committed rotation](runtime-presence-v1.md#connector-rotation-recovery)
after the last Pair is removed. Starting a new rotation still requires
an enabled binding for an active Pair. The command also works with a
stopped daemon and leaves it stopped. If the CLI reports
`runtime_rotation_deferred`, let pending maintenance finish, confirm
or withdraw outstanding enrollments and ensure at least one confirmed
Pair remains before trying again.

During an upgrade with live processes, the JSON receipt adds a `runtime`
section with each running version, verified IPC state and relay observation
(`connected`, `not_observed` or `unconfirmed`). Upgrade checks the manager
registration of supervised processes before shutdown. Local restarts take
precedence over waiting for previously connected relays within the shared
ten-second recovery window.

Business-capable installations advertise `runtime_business_protocols:[1]`
and `runtime_capabilities`. Select a sorted, unique `capabilities` list from
the [operation table](runtime-business-v1.md#capabilities-and-operations)
and the running daemon’s advertised support. Missing or empty means
presence only. Each new generation replaces the complete set. Enrollment
receipts echo the effective set, omitting it when empty. Adding
`agent.interaction/v3` requires a new enrollment.
All native policy and activation checks still apply.

For an uncertain change, [query the original request or operation](runtime-business-v1.md#relay-and-execution-semantics).
Starting an explicitly stopped service requires trusted host access.

## Uninstall protocol v1

Use `capabilities --json` or the installation status field
`uninstall_protocols` to check for version 1. Over a trusted SSH exec session,
run `uninstall --dry-run --json` for Standard or append `--purge` for Purge.
The bounded JSON preview includes the operation UUID, SHA-256 plan digest,
mode, binary and receipt paths, registered configurations and installation IDs,
pairs, origins, integrations, runtime/service IDs, blockers and retained items.
A blocked preview still exits 0. It does not write a plan or initialize state.

CLI builds advertising `uninstall_retirement_protocols:[1]` support
`uninstall --dry-run --json --retire-routes`. Confirm the listed routes and
echo `retire_routes:true` in the confirmation frame. Each entry in
`route_retirements` identifies the API origin, installation, runtime and
credential generation. Its state is `pending`, `unknown` or `retired`.
The interactive terminal includes route withdrawal by default. Use
`--retire-routes=false` for an explicitly local-only terminal uninstall.
An existing operation keeps its original scope on resume. For new SSH
uninstalls the App requires version 1 of all four capabilities
(`uninstall_protocols`, `uninstall_partial_protocols`,
`uninstall_cancel_protocols` and `uninstall_retirement_protocols`).
It requests both `--allow-partial` and `--retire-routes`.

When all listed routes have confirmed retirement, `steps` includes
`runtime_routes_retired`. A partial receipt with
`runtime_retirement_unconfirmed` retains the executable, recovery state and
original operation ID. Resume that operation to reconcile the API receipt.
A changed route identity blocks further withdrawal. A retained installation
with unresolved hook dependencies keeps its routes. The host-bound
[withdrawal protocol](runtime-presence-v1.md#host-initiated-route-retirement)
specifies authentication, retry and receipt expiry.

After explicit confirmation, run `uninstall --stdin-frame --json` once. Send
a four-byte big-endian length, then the UTF-8 JSON object (at most 2 KiB),
then EOF. Supply the preview's `v: 1`, `mode`, `operation_id`,
`plan_digest`, and `confirm: true`. The output uses the preview fields plus
the completed `steps`. Success exits 0 with `standard_removed` or `purged`.
A blocked, partial or changed plan exits 2. Invalid input or unknown outcome
exits 1. A successful command exit alone does not establish removal.

When both endpoints support `uninstall_partial_protocols: [1]`, add
`--allow-partial` to the JSON preview. Its `allow_partial: true` is part of
the plan digest and must be echoed in the confirmation frame. The preview
lists local integration conflicts under `retained` and keeps unresolved
installation-wide dependencies under `blockers`. Without this negotiation
machine plans retain their original blocking behavior. Terminal mode includes
independent cleanup in its confirmed plan.

A negotiated `partial` receipt with the `installation_retained` step reports
the completed removals and the retained integrations. The verified executable
and configuration remain available, the maintenance fence is released, and
`integrations_removed` is absent. Verify the persisted receipt and the
retained binary before clearing a pending client operation. To remove the
remaining integrations later, preview and confirm the updated impact.
An interrupted `releasing_fences` checkpoint resumes only release of that
operation's maintenance fences. A partial receipt without the terminal step
can still require recovery.

An interrupted Purge keeps a private bounded manifest and cursor. A resume
preview keeps the operation ID and returns the digest for the remaining work.
Confirm that preview before continuing. The CLI reconciles only the original
file identities and preserves new or changed entries.

The private receipt is `.mobterm-install-v1/uninstall-receipt.json` beside
the binary. Observe its real steps over independent trusted SSH. After losing
the execution session, match the frozen operation, mode, image and digest.
For `ready_to_remove` or a final success receipt, independently verify both
the original binary and the receipt directory's `removing-image` are absent,
including symlinks. If either exists, or the operation cannot be verified,
retain the unknown/partial outcome. Do not replay a lost write or invoke a
removed CLI. See [recovery and supported installations](install.md#uninstall).

### Cancelling an unstarted uninstall

A CLI advertising `uninstall_cancel_protocols: [1]` can rule out a delayed
confirmed command when the client has a saved plan but no execution receipt.
`uninstall --cancel-status --stdin-frame --json` only reads a cancellation
receipt. To explicitly cancel, use `uninstall --cancel-pending --stdin-frame
--json`. Both accept a length-prefixed JSON frame with the original
`v`, `operation_id`, `mode`, `plan_digest`, `binary_path`,
`install_generation` and `binary_identity`. Set `confirm` to false for a
query or true for the confirmed cancellation. The input limit is 8 KiB.
Only `state: cancelled_before_start` with all original identity fields
confirms cancellation. Verify the original uninstall receipt when maintenance
already began. Unconfirmed or busy results keep the client operation pending.

Cancellation authenticates the installed image and serializes with execution
under the installation lock. It changes the admission generation of the
installation, so other outstanding previews also require a fresh preview
before execution. Keep an uncertain operation pending until the outcome
can be verified against its original identity.
