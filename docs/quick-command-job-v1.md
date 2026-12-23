# Native QuickCommand jobs

On explicit activation the App freezes the command, original target and
optional jump, owner, name, job ID, command ID and any eligible completion
notification destination. With a separately authorized running daemon, the
App prefers [Runtime submission](#runtime-execution). A job can also start
on a trusted SSH connection without pairing or enabling notifications.

For SSH submission, the App opens one authenticated control session,
checks the CLI and verifies the
[local status](cli-reference.md#local-remote-runtime-management) against the
same installation and API origin on this SSH connection. A confirmed stop
allows submission to the independent worker. Missing, mismatched or uncertain
installation state blocks submission. The App leaves the daemon stopped
and keeps the selected execution mode. Completion pushes are optional.

## Preparation and submission

The read-only capabilities command advertises `quick_command_native_v1` in
`execution_backends` when the real UID's account database identifies an
executable bash, zsh, sh or dash login shell. The CLI uses a two-second,
8 KiB bounded lookup via macOS Directory Services or Linux/FreeBSD
`/usr/bin/getent passwd UID`. A minimal host without the account lookup can
still use other CLI features.
A Bash session explicitly setting `BASH_ENV` would re-run its supplied startup script inside the SSH account shell. This backend declines that case. Each accepted shell uses its own `-c` startup rules. If the account shell or its startup environment is unsupported, the command has not started. Run it manually in an interactive terminal if appropriate. A prepared or possibly submitted job must be checked by its original ID before deciding whether to run it again.
Both the capabilities response and preparation advertise
`quick_command_submit_protocols: [2]`. A submission requires an existing
installation. Without a notification Pair the job can still run and its
result remains available. Completion push uses [v3](notification-v3.md).

Run `mobterm-cli job submit --stdin-frame` without a PTY. Its first stdout
line is a JSON object with `v=1`, `state=prepared`, `installation_id`,
`quick_command_submit_protocols`, `server_time`, `submit_until` (Unix seconds,
120 seconds later) and a random opaque `challenge` bound to that invocation.
Verify the installation against discovery and any original notification Pair.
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
| `submit_protocol` | Required integer `2`. |
| `pair_id`, `event_id` | For push, send the original Pair and unique event with `notification_authority`. Otherwise omit all three fields. |
| `notification_authority` | For push, an object with the verified API `origin`, `capability_generation` and `policy_generation` from the submitting client's eligible completion receipt. |
| `command_name` | Frozen single-line [notification display name](notification-v3.md). |
| `command_b64` | Standard padded Base64 of the original nonempty UTF-8 command, 1 MiB maximum and no NUL. |
| `result_key` | Standard padded Base64 of the per-job 32 random bytes. |
| `timeout_seconds` | Integer 1 through 604800. |
| `challenge`, `submit_until` | Exact values from this preparation. |

The request digest is lower-case hex SHA-256 over the following UTF-8 fields
joined with LF and no final newline:

```text
mobterm/quick-command-start/2
installation_id
job_id
command_id
pair_id
event_id
base64(UTF8(command_name))
decimal(timeout_seconds)
command_b64
```

With push enabled, append the exact authority origin, decimal capability
generation and decimal policy generation in that order. Without push, use
empty strings for the Pair and event lines above and omit the three authority
lines. In both cases append the standard padded Base64 `result_key` as the
last LF-separated field. The result identity, receipt format and encryption
AAD stay at version 1.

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
For SSH, the worker inherits the SSH session's working directory and environment.
Both paths retain the original UID and start a dedicated process group without
a PTY. The submitted noninteractive shell has /dev/null stdin. Disconnect leaves
the worker running. Host shutdown, an administrator kill, OOM, and operating
systems that purge the entire login cgroup can terminate the worker.

## Runtime execution

The legacy [Runtime submission grant](runtime-business-v1.md#background-quickcommand-submission)
permits the paired device to execute arbitrary commands as this account.
It is separate from job recovery and notification delivery. The App selects
the route before sending command data. Commands over 80 KiB of UTF-8 use
the SSH path, allowing space for Base64 and metadata in the Runtime envelope.

The shell starts in the account database's home directory. The initial
shell environment supplies `HOME`, `USER`, `LOGNAME` and
`PATH=/usr/local/bin:/usr/bin:/bin:/usr/sbin:/sbin`. The daemon's configuration,
credentials, terminal selectors and custom tool paths are excluded. Normal
shell initialization rules still apply. Use absolute executable paths and
an explicit working directory in commands that depend on them.

Save the exact identity and result key before the first submission. Both
paths share the original job digest, lock and worker. A disconnected client
recovers by querying that same job. Never switch channels to replay a command.

## Submit protocol 3

Only the [explicitly authorized Runtime routes](runtime-business-v1.md#foreground-and-background-quickcommand-execution)
accept this form. Preserve the version 1 result identity, prepared submission
fields and protocol 2 notification rules. Omit the SSH preparation fields
and set `submit_protocol` to 3. All four additional fields are required.

| Field | Value |
| --- | --- |
| `mode` | `foreground` with `quick.execute/v1` or `background` with `quick.submit/v2`. Foreground requests omit all notification fields. |
| `working_directory` | Empty for account home, an absolute path or a path beginning with `~/`. Maximum 1,024 UTF-8 bytes. NUL, CR and LF are invalid. |
| `load_login_environment` | Boolean. A true value requests the account's login environment on every new execution. |
| `environment` | An object containing at most 32 additional non-secret string variables, at most 8,192 UTF-8 bytes summed over keys and values. NUL is invalid. Use an empty object for none. |

Variable names must match `^[A-Za-z_][A-Za-z0-9_]{0,63}$`. Reserved names
are `HOME`, `USER`, `LOGNAME`, `SHELL`, `PWD`, `OLDPWD`, `ENV`, `ZDOTDIR`,
`IFS`, `SHELLOPTS`, `PATH` and all names starting with `MOBTERM_`, `LD_`,
`DYLD_`, `SSH_` or `BASH_`.

Compute the protocol 2 digest with the first line replaced by
`mobterm/quick-command-start/3`. After the result key, append the mode,
standard padded Base64 of the directory UTF-8 bytes, then `1` for a login
probe or `0` otherwise. Append one line per variable in ascending ASCII
name order as `NAME=base64(UTF8(value))`. Retain empty fields, separate
lines with LF and omit a final newline.

The daemon resolves the real UID and launches the account shell in the
requested directory using an isolated environment. After authorization,
a bounded interactive login probe reads only exported PATH, locale, timezone
and selected toolchain variables for nvm, fnm, Volta, Python environments,
asdf, mise, Go, Rust, Java, Homebrew and XDG directories. See the exact
[allowlist](../internal/cli/job_environment.go). Local settings are applied
after the probe. The shell remains noninteractive for the actual command.
A terminal's current working directory, unexported aliases and functions,
TTY-only startup, transient credentials and manually activated environments
are outside this contract. Login output is discarded. Directory errors,
unexpected noninteractive Zsh output, search-order changes and missing or
timed-out probes prevent launch. The grant is checked again after preparation.

A command can contain up to 1 MiB. If the platform refuses the argument size
before executing any code, the worker supplies the script via a private pipe
at `/dev/fd/3`. Standard input remains closed to interaction. In script mode
the shell may report that descriptor path as `$0`.

The worker also captures an [encrypted paged archive](quick-command-result-v1.md#output-pages).
A foreground job gets a 60-second tracking lease. Read a page about every
20 seconds even when there is no output. When the accepted submission
advertises `page_limits: true`, a page with `max_bytes: 0` renews the
lease without transferring command output. With `page_tail: true` also
advertised, request a [bounded tail](quick-command-result-v1.md#reading-the-latest-output)
to see the latest output without downloading intervening pages.
The worker requests a stop if the
lease expires. A late read cannot revive it. The original timeout remains
an upper bound, and only the final wait status confirms termination.
Background jobs continue independently of page reads or client connectivity.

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
intent with the terminal fact. Only the notification authority supplied at
submission can authorize a push. A job without that binding cannot acquire
one on recovery. A delivery failure leaves the job result readable.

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
confirms termination. Normal background waiting uses completion events and the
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

When using direct SSH, foreground commands use no CLI worker,
daemon, notification gate or output spool. A disconnected session cannot
authorize a second execution.
