# Foreground and legacy Agent sessions v1

Use [managed conversations v2](agent-session-v2.md) for new App chats.
An explicitly granted encrypted relay accepts v1 close and status. The
trusted SSH fallback uses a dedicated non-PTY exec under the Agent account.
Discovery advertises `agent_session_protocols:[1,2]`. Older installations
can advertise v1 alone. Interactive v1 launch remains available over SSH.

Every command uses an active Pair in the original configuration and installation.
Start and close also check that Pair with the service. A compatible daemon must
already be running for that account and API origin. Explicit stops remain in
effect. The relay uses the existing outbound connector and a confirmed session grant.

## Requests

Run `mobterm-cli agent-session start|close|status --stdin-frame`. Send a single
big-endian uint32 byte count, up to 16 KiB of strict UTF-8 JSON and EOF.
All requests supply `v: 1`, canonical HTTPS `api_url`, `installation_id`,
`pair_id` and a lowercase UUID `operation_id`. Create a new operation ID for
each explicit start or close. Keep that ID and the original Pair and host
binding until the result is known.

| Operation | Additional fields |
| --- | --- |
| `start` | `agent` and `directory` |
| `close` a managed launch | `agent` and the original `start_id`. Include the three source fields below when closing from a specific conversation. |
| `close` a user-launched Agent | `agent`, `event_id`, `envelope_digest` and `source_session` |
| `status` | No other fields. Use the original start or close operation ID. |

`agent` accepts `codex`, `claude`, `opencode` and `pi`. `directory` is an existing
absolute directory, `~` for the daemon account's home or a path starting
with `~/`. Both the request and physical path are limited to 4096 UTF-8
bytes. Control characters, directional overrides, line separators, and
`.` or `..` components are invalid. Directory names are literal and MobTerm
never creates a missing directory.

Use a current [v2 reminder](protocol-v2.md) from the same installation.
`source_session` is the authenticated `source.session` digest.
`envelope_digest` matches [reply v1](reply-v1.md#operations-and-proof).
A v1 reminder, test, aggregated title or state snapshot cannot identify a
close target. A user-launched session requires an unexpired event. A managed
launch can use its original start identity with a retained expired reminder
when the same live process and native session are still verifiable.

## Receipts and recovery

A recognized result exits zero and returns a JSON object echoing the common
fields. Check all of them before using the result. The `state` field has the
following meanings.

| State | Meaning |
| --- | --- |
| `running` | A managed launch has a live process. Includes `agent`, `start_id` (the start operation ID), resolved `directory` and a strong tmux `locator` for [target resolution](protocol-v1.md). Authentication, Agent readiness and notification delivery remain separate. |
| `closing` | The host has sent a termination request to the original process. Exit is still unconfirmed. |
| `closed` | The original process has exited. A later status query on the start also reports this state. |
| `failed` | The action was refused before dispatch. Read `error` for the reason. |
| `unknown` | The outcome cannot be proved. Keep the operation ID. |

Known errors include `invalid_request`, `pair_unavailable`, `runtime_unavailable`,
`runtime_upgrade_required`, `directory_unavailable`, `agent_unavailable`,
`tmux_unavailable`, `target_unverified`, `operation_conflict` and
`storage_unavailable`. A missing status receipt is `unknown` with
`operation_not_found`. Lost acknowledgments can yield `outcome_unknown`.
A status lookup failure also reports `unknown`. Malformed frames or installation
maintenance can result in a nonzero exit and no usable receipt.

After an uncertain outcome, query the original operation with `status`.
Never resend an action or select another transport. An in-flight claim is
recorded before dispatch. Duplicate submissions with the same identity and
content read that record. A changed request cannot reuse the claim.
An interrupted claim may stay unknown. The private journal holds at most
1024 records and 8 MiB. Old finished and unresolved records become eligible
for collection after seven days. Live launch records remain available.

## Execution and identity

The SSH CLI negotiates a separate local Unix socket exchange with greeting
byte 2 and requires the matching response before sending a request. Both
peers verify the account and executable. The caller matches the daemon's
PID, birth and epoch against the original authenticated status. The host
checks the active installation, runtime, stop intent, Pair and uninstall
fence again before an action. The journal stores process binding and operation
metadata in a private mode-0600 file. No terminal content is collected.

Start uses the Runtime's Agent search path and its restricted account
environment. It launches an interactive TUI in a new private tmux server
with an independent socket and no user tmux configuration. The working
directory is passed as process context. There is no client-supplied shell
script, prompt, executable path, flag or input injection. Codex uses
`--no-daemon` for a verifiable terminal source. These legacy launches
require initial input in the terminal. After an eligible completion the
App can use [ordinary replies](reply-v1.md) or [thread append](reply-v2.md).

A managed close verifies the original launch receipt, process birth and
pane occupant. Supplying source fields adds the same conversation checks
as a user-launched close. The host checks the bound event and latest visible
source, retained run and live foreground owner. Claude Code, Pi and OpenCode
must prove the original native session and physical storage with a fresh
challenge. A shell session without a pane needs the original retained foreground
owner and reply cursor or, on older installations, the matching native reply record. A resumed session in a new process cannot take over a previous
close request.

For Codex, the client must confirm **ending the interactive process** and
warn that this also affects a thread just opened in the same terminal.
An empty `/new` view may leave the previous rollout open until the next
prompt and emit no observable thread change. A Codex completion from an independent TUI, including a plain shell,
must have recorded the interactive process, which must still hold the matching
root rollout file. A different observed thread, a session-end callback or
a shared app-server invalidates that target. A verified shared app-server returns `shared_codex` without closing or archiving any thread.

The host sends SIGTERM to the verified foreground process only. It never
kills a shell workspace, process group or shared Agent server and never
escalates to SIGKILL. A TUI may delay or decline exit. Closing leaves
the Agent's files and notification history in place.
