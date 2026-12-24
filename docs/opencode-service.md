# OpenCode shared service notifications

A paired daemon with a confirmed workspace grant can observe a manually started
OpenCode V2 session on the same account's [shared service](https://opencode.ai/docs/cli/).
Delivery still depends on the Pair, workspace authorization, Agent opt-out,
session mute, event policy and device capabilities. The daemon uses the
[existing notification protocol](protocol-v2.md). An observation grants no
permission to reply, approve a request or navigate to a particular terminal.

The [TUI plugin](compatibility.md#opencode--pi-tui-adapters-2026-10-20)
continues to handle the visible root and its terminal-specific interactions.
It also covers private TUI servers. A shared service can report a root even if
its tab is in the background. The daemon and plugin correlate completions by
the original event ID and waiting requests by the native request ID within the
same stored session. The plugin gets the first opportunity to provide an
actionable reminder.

## Discovery and privacy

The observer looks for [OpenCode's registration](https://github.com/anomalyco/opencode/blob/v2.6.6/packages/cli/src/services/service-registration.ts)
in `$XDG_STATE_HOME/opencode/service.json` or
`~/.local/state/opencode/service.json` by default. The file must be a private
regular file owned by the service account. Its directory must belong to that
account and prohibit group and other writes. Only literal loopback HTTP
addresses are supported. Remote servers, other channels with separate service
files, `--standalone` processes and the [private ACP provider](agent-workspace-providers.md)
have separate event streams.

Before sending [local authentication](https://github.com/anomalyco/opencode/blob/v2.6.6/packages/client/src/service-probe.ts)
over a new connection, the daemon verifies the exact server socket, process
identity, executable and open local conversation database. It also compares
the server's reported PID and version with the registration. HTTP requests
use GET, with proxying and redirects disabled. The service password stays in
memory on the host. Discovery never invokes a command that starts a service.
A missing or unverifiable service leaves the plugin path available.

## Events and recovery

The daemon subscribes to [execution, permission and form events](https://github.com/anomalyco/opencode/blob/v2.6.6/packages/protocol/src/groups/event.ts)
and checks each session's root and location. Completion needs a matching
terminal outcome and idle marker. For releases that lack the busy timestamp
and idle filter, the most recent message itself must be the matching idle
marker. The observer discards text, tool inputs and outputs. A waiting
reminder requires the exact request to remain pending on the original service
at delivery time. An interrupted or failed execution never becomes a
successful completion.

The stream is volatile. On reconnect the daemon checks active roots for
pending requests. It can recover a missed completion when it witnessed the
same execution start, the server exposes a matching busy timestamp and the
same server and database still identify the root. An entire turn occurring
while disconnected, or a service restart without a matching observation,
can leave a gap. Scanning all historical idle markers would also capture
private runs, so these markers alone cannot generate reminders.

Run the isolated checks from the CLI repository.

```sh
go test -race ./internal/cli -run '^TestExternalOpenCode' -count=1
```

The tests use temporary storage and a synthetic local HTTP service. They
exercise authenticated SSE, mismatched peers, pending verification, root
filtering and recovery after a disconnect. They do not require an OpenCode
installation, a live model or an APNs device.
