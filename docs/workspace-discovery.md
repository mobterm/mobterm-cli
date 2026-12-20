# Read-only workspace discovery over SSH

An enrolled Pair with [`workspace.directory/v1`](runtime-business-v1.md#workspace-directory)
can read the initial directory before opening SSH. The following commands
describe SSH discovery. The current App requires a running MobTerm daemon
to browse the directory. Selecting an entry still requires a trusted
connection to attach to the workspace.

## Capability and directory queries

`capabilities --json` reports `v:1`, binary `version` and `commit`, Unix
`server_time`, `operations`, `execution_backends`, numeric `limits`, and the
existing `installation_id` when initialized. The probe reads local state without
creating a directory, lock or identity. Invalid private state fails the probe.
The independent `quick_command_result_protocols` field advertises [existing result receipt reads](quick-command-result-v1.md). The execution backend list includes `quick_command_native_v1` when the UID's configured shell is supported. See [native jobs](quick-command-job-v1.md).

For SSH discovery the App checks this installation's daemon status for the
selected API origin. A local daemon can serve this workflow without a Pair
or an active relay. A missing CLI and a stopped daemon both leave ordinary
SSH and Mosh shells available. Open **Manage MobTerm CLI** to install the CLI
or start the daemon. If the CLI lacks the requested operation, update the
installation. The App does not reconstruct the directory with direct shell
commands. Existing workspace bindings still use their native checks.

`discovery OP --stdin-frame` reads a four-byte big-endian JSON length (1–16384),
then one UTF-8 JSON object and EOF. The request carries `v:1` and the absolute
`executable` path already resolved by the App. The CLI invokes that exact
program with argument arrays and bounds output. Results include `v:1`, the
requested `operation` and the client version banner. Output JSON including
newline is limited to 4 MiB.

| Operation | Arguments | Result |
| --- | --- | --- |
| `tmux.discovery` | optional absolute `socket` | `panes` array. The single read-only list-panes command returns session/window/pane IDs and names, active flags, indexes, history size (lines) and `server_identity` (PID, server start and session creation). Client and running server must meet the existing tmux 3.2 minimum. Up to 64 sessions and 4096 panes per session. Missing server returns an empty list. Permission, version, malformed data or mixed identity fails. |
| `herdr.list` | explicit `namespace` | Validated `sessions` with name and running flag. |
| `herdr.probe` | explicit `namespace` | Same directory and that namespace's `status`, including running server version, protocol and compatibility. One failed query fails the probe. |
| `herdr.snapshot` | explicit `namespace` | Native typed `snapshot` plus `server_identity` derived from the verified namespace socket before and after the read. Pane/terminal identities stay in the snapshot, which the App validates before use. |

Herdr queries unset inherited HERDR pane/socket/session settings and retain the
existing minimum 0.9.1. Discovery performs no workspace mutation. It does not
attach a client, choose a window, create a session or send terminal input.
