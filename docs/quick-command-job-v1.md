# Native QuickCommand jobs over SSH

An explicit user activation opens one authenticated SSH control session. The
App freezes the command, original target and optional jump, owner, name, job ID,
command ID and any eligible completion notification destination. Before a new
background submission, the current App checks the CLI and verifies the
[running daemon](cli-reference.md#local-remote-runtime-management) against the
same installation and API origin on this SSH connection. A missing CLI or
stopped daemon prevents submission. The App never switches the request to
foreground execution. Completion pushes are optional.

## Preparation and submission

The read-only capabilities command advertises `quick_command_native_v1` in
`execution_backends` when the real UID's account database identifies an
executable bash, zsh, sh or dash login shell. The CLI uses a two-second,
8 KiB bounded lookup via macOS Directory Services or Linux/FreeBSD
`/usr/bin/getent passwd UID`. A minimal host without the account lookup can
still use other CLI features.
A Bash session explicitly setting `BASH_ENV` would re-run its supplied startup script inside the SSH account shell. This backend declines that case. Each accepted shell uses its own `-c` startup rules. If the account shell or its startup environment is unsupported, the command has not started. Run it manually in an interactive terminal if appropriate. A prepared or possibly submitted job must be checked by its original ID before deciding whether to run it again.
Use submit protocol 2 on a compatible CLI for background execution without a
notification Pair. An older CLI requires an eligible original Pair for submit
protocol 1. A client with no eligible destination should request an update
before sending command bytes. Completion push requires a service supporting v3.

Run `mobterm-cli job submit --stdin-frame` without a PTY. Its first stdout
line is a JSON object with `v=1`, `state=prepared`, `installation_id`,
`server_time`, `submit_until` (Unix seconds, 120 seconds later) and a random
opaque `challenge` bound to that invocation. A CLI supporting submission-time
completion policy binding adds `quick_command_policy_binding: true`. Protocol 2 advertises
`quick_command_submit_protocols: [1,2]` in capabilities and the preparation.
Verify the prepared installation against the discovery ID and against the
original Pair for a notification target. The current App requires the ID
before preparation. For older clients, preparation can still initialize a
new installation when read-only discovery omitted its ID.
The App must persist its complete run binding and
device-only 32-byte result key **before** sending the following request on the
same stdin. The control request has a 20-second deadline independent of the
user's runtime budget.

Send one four-byte unsigned big-endian byte count, one UTF-8 JSON object of
that length, and EOF. This dedicated frame is limited to 2 MiB. Pairing and
existing control protocols keep their original limits. The object contains:

| Field | Wire value |
| --- | --- |
| `v`, `installation_id`, `job_id`, `command_id`, `request_digest` | Original [result identity](quick-command-result-v1.md). |
| `submit_protocol` | Set to 2 for the negotiated independent job. Omission selects the original protocol. |
| `pair_id`, `event_id` | Frozen original Pair and unique event. In protocol 2 omit both when running without completion push. |
| `notification_authority` | Optional object with the verified API `origin`, `capability_generation` and `policy_generation` from the submitting client's eligible completion receipt. Send only when advertised in this preparation. |
| `command_name` | Frozen single-line [notification display name](notification-v3.md). |
| `command_b64` | Standard padded Base64 of the original nonempty UTF-8 command, 1 MiB maximum and no NUL. |
| `result_key` | Standard padded Base64 of the per-job 32 random bytes. |
| `timeout_seconds` | Integer 1 through 604800. |
| `challenge`, `submit_until` | Exact values from this preparation. |

The request digest is lower-case hex SHA-256 over the following UTF-8 fields
joined with LF and no final newline:

```text
mobterm/quick-command-start/1
installation_id
job_id
command_id
pair_id
event_id
base64(UTF8(command_name))
decimal(timeout_seconds)
command_b64
```

When the request includes `notification_authority`, append its exact origin
and decimal capability and policy generations in that order to the same
LF-separated digest input. Requests without this extension retain the
original field set and digest in protocol 1.

For protocol 2, start the canonical string with `mobterm/quick-command-start/2`.
Use empty strings for the two target fields when running without push. Include
all three notification fields together (Pair, event and authority) for push.
Finally append the Base64 result key as one more LF-delimited field. This binds
the original SSH management identity to a per-job secret. The result identity,
receipt format and encryption AAD stay at version 1.

The CLI launches its own executable in a separate session with isolated stdio
and two private inherited descriptors for the request and readiness response.
Under a short store transaction the worker reserves the ID, owner and request
and key fingerprints, starts one account shell with a single original command
operand, observes its process identity and persists running state. The parent's
second stdout line contains the full result identity and `state=accepted`.
The parent closes its descriptors and exits immediately. A proved pre-exec
failure instead returns that identity, `state=not_started` and an `error`,
including `argument_too_large` for the operating system's actual argv limit.
An unconfirmed handoff or identity conflict leaves execution uncertain. A client
that lost the ACK retains its original responsibility until an authenticated
completion or explicit original-job recovery.

Submitting an existing ID cannot rerun it. A changed request or key conflicts.
For an absent record, the worker rejects expired submissions. The installation
admits at most eight concurrent jobs per installation. Each can be checked or stopped separately.
The worker inherits the SSH account's working directory and environment,
retains its original UID, and starts a dedicated process group without a PTY.
The submitted noninteractive shell has /dev/null stdin. SSH disconnect leaves
the worker running. Host shutdown, an administrator kill, OOM, and operating
systems that purge the entire login cgroup can terminate the worker.

## Completion and recovery

The worker drains stdout and stderr and retains the last 4096 combined bytes
in memory with stream ownership and truncation. During execution a private
same-user socket can return a [sealed rolling sample](quick-command-result-v1.md#running-output-samples)
to the Runtime. A missing socket leaves execution and terminal recovery intact.
The worker maps the actual wait
status to `succeeded`, `failed`, `signaled`, `timed_out` or `stopped`,
then commits [result-v1](quick-command-result-v1.md), the original terminal
identity and notification stage. It releases this job's execution resources
and leaves user-created files in place. The worker persists the original [completion notification](notification-v3.md)
intent with the terminal fact. For protocol 1 a worker can capture a short-lived
eligible receipt before execution. A protocol 2 job submitted without a bound
notification authority cannot acquire completion push later. An unavailable notification
target at admission leaves the command running without delivery. Without verified
submission eligibility the command can still finish and its result is readable.
Older job records without that evidence cannot acquire a new grant on recovery.

A temporary policy lookup failure leaves the intent recoverable for one hour
from the recorded completion. An eligible subsequent event or explicit
`outbox flush --json [--pair ID]` can recover it. A running Remote Runtime
also checks a bounded batch within its own installation, account, configuration
and API origin. This recovery does not start a Runtime. With no running
Runtime, network connectivity alone does not wake a worker. A user can check
the original job immediately; no recovery action re-executes the shell.

`job status --stdin-frame` and `job cancel --stdin-frame` take the same
identity as `job output --stdin-frame`. Both return a bounded reply with
the identity, `state`, `started_at`, and, for terminal results,
`occurred_at` plus any observed `exit_code` or `signal`. An unknown job or
different installation returns an error. When the original record still
exists and shows a terminal result older than seven days, both status and
cancel exit with code 1 and return `{"v":1,"ok":false,"error":"job_expired"}`
on stdout. This confirms the addressed job has ended and its output has
expired. A missing record returns `job_unavailable`; an identity or owner
mismatch returns `identity_mismatch`. Neither confirms termination.
A dead worker without a confirmed
termination reports `unknown`. Status reads leave retention unchanged.
Cancel records intent against the original worker. Only its verified child
process group receives TERM and, after a bounded grace period, KILL. The
worker leaves its child unreaped across escalation to keep the group ID pinned.
Following the final signal it allows two seconds for the kernel to produce a
wait status. An uninterruptible process leaves the job unconfirmed. A cancel
response can still show running. Only a persisted terminal result
confirms termination. Normal App waiting uses completion events and the
existing HTTP inbox. For explicit recovery, an enrolled client can use
[`quick.result/v1`](runtime-business-v1.md#existing-quickcommand-jobs) to check
status, cancel or read the original output. Trusted SSH remains available
for these operations on an existing job even when the daemon stops.
After a possible cancellation, query the same job before taking further action.

Encrypted receipts expire after seven days and are limited to 500 records and
4 MiB total. Admission maintains a separate seven-day dedup store capped at
4096 records and 1 MiB. Admission can decline new work at capacity while an
existing ID is protected. An evicted output does not free a live dedup
obligation. Results and dedup records are collected on writes; discovery and
read-only operations never extend retention.

## Foreground

The current App runs foreground commands and reads their output directly
over SSH without requiring a CLI or daemon. The native backend continues to
advertise `quick_command_foreground_protocols: [1]` for compatible clients.
`job foreground --stdin-frame` takes only `v=1` and `command_b64`, using the
same dedicated bounded request and account shell. Its stdout carries one
JSON object per line, each with `v=1` and a `state` field. The first event is
`accepted` after a real native exec or `not_started` with an `error` code.
The latter includes a true operating-system `argument_too_large` failure.
After acceptance, `stdout` and `stderr` events carry one standard padded
Base64 `data` field containing 1–16384 bytes. A terminal `succeeded`,
`failed` or `signaled` event carries the real `exit_code` or `signal`.
The CLI exits zero after writing a complete protocol response. The user
command's status comes from the terminal frame.

No background job, notification gate or output spool is involved.
Clients choose the backend before sending the command. Disconnecting the
UI cancels local tracking; a transport or framing failure cannot authorize
a second execution.
