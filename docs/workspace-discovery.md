# Read-only workspace discovery over SSH

An enrolled Pair with [`workspace.directory/v1`](runtime-business-v1.md#workspace-directory)
can read the initial directory before opening SSH. The following commands
describe direct SSH discovery with an initialized CLI. Selecting an entry still requires a trusted
connection to attach to the workspace.

## Capability and directory queries

`capabilities --json` reports `v:1`, binary `version` and `commit`, Unix
`server_time`, `operations`, `execution_backends`, numeric `limits`, and the
existing `installation_id` when initialized. The probe reads local state without
creating a directory, lock or identity. Invalid private state fails the probe.
The independent `quick_command_result_protocols` field advertises [existing result receipt reads](quick-command-result-v1.md). The execution backend list includes `quick_command_native_v1` when the UID's configured shell is supported. See [native jobs](quick-command-job-v1.md).

For SSH discovery the App checks this installation's daemon status for the
selected API origin. A verified running or stopped installation can serve
these direct reads without a Pair or relay. SSH discovery leaves a stopped
daemon stopped. Ordinary SSH and Mosh shells remain available without the CLI.
Open **Manage MobTerm CLI** to install it. Older installations can still
answer separate tmux and Herdr reads. Missing required operations need an
update. Existing workspace bindings still use their native checks.

`discovery OP --stdin-frame` reads a four-byte big-endian JSON length (1–16384),
then one UTF-8 JSON object and EOF. Output JSON including the newline is
limited to 4 MiB.

## Initial workspace list

When `operations` includes `workspace.list`, the App can read both directories
with one `discovery workspace.list --stdin-frame` command. This example
selects a tmux socket and the default Herdr namespace.

```json
{
  "v": 1,
  "tmux": {"executable": "/usr/bin/tmux", "socket": "/tmp/example.sock"},
  "herdr": {"executable": "/usr/local/bin/herdr", "namespace": "default"}
}
```

Both selectors are required. Omit `socket` to use the default tmux socket.
Malformed frames are rejected before either command runs. The CLI checks
each executable path, socket path and namespace before running that tool.
An invalid value, such as a relative socket path, returns `invalid_request`
for that tool alone.
The CLI runs `tmux.discovery` and `herdr.list` in parallel. Each field holds its
complete single-tool result or an object containing only an `error` code.

```json
{
  "v": 1,
  "operation": "workspace.list",
  "tmux": {"v": 1, "operation": "tmux.discovery", "version": "tmux 3.5a", "panes": []},
  "herdr": {"error": "query_timeout"}
}
```

Local queries share a 1.5-second budget. If the first result succeeds and
fits in the response alongside a timeout for the other tool, that tool gets
up to 500 ms more within the shared budget. A result that requires pagination
leaves the remaining budget intact. A user can retry a timed-out side
with its original single-tool command. Only `not_installed` indicates a
missing tool. If the combined response exceeds the transport limit, the
largest successful result becomes `{"error":"page_required"}`. If necessary,
both results carry that code. Repeat only the affected single-tool reads on
the same transport. Runtime uses a [single encrypted page](runtime-business-v1.md#workspace-directory)
for the combined response.

## Single-tool queries

Each single-tool request carries `v:1` and the absolute
`executable` path already resolved by the App. The CLI invokes that exact
program with argument arrays and bounds output. Results include `v:1`, the
requested `operation` and the client version banner.

| Operation | Arguments | Result |
| --- | --- | --- |
| `tmux.discovery` | optional absolute `socket` | `panes` array. The single read-only list-panes command returns session/window/pane IDs and names, active flags, indexes, history size (lines) and `server_identity` (PID, server start and session creation). Client and running server must meet the existing tmux 3.2 minimum. Up to 64 sessions and 4096 panes per session. Missing server returns an empty list. Permission, version, malformed data or mixed identity fails. |
| `herdr.list` | explicit `namespace` | Validated `sessions` with name and running flag. |
| `herdr.probe` | explicit `namespace` | Same directory and that namespace's `status`, including running server version, protocol and compatibility. One failed query fails the probe. |
| `herdr.snapshot` | explicit `namespace` | Native typed `snapshot` plus `server_identity` derived from the verified namespace socket before and after the read. Pane/terminal identities stay in the snapshot, which the App validates before use. |

Herdr queries unset inherited HERDR pane/socket/session settings and retain the
existing minimum 0.9.1. Discovery performs no workspace mutation. It does not
attach a client, choose a window, create a session or send terminal input.
