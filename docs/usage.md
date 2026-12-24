# Using MobTerm CLI with the App

## Pair a saved connection

[Install the CLI](install.md) on the remote host under the same account that
runs your Agent. Open **Manage MobTerm CLI** for the saved connection and
check that the daemon is running. Start a stopped daemon through trusted SSH.
A registered Linux system service needs permission to start its exact unit. Pair from that page
or **Agent Notifications**. Pairing requires the local daemon and trusted
SSH. The daemon can connect to the relay after enrollment.

- **Relay.** You can pair before granting notification permission or
  receiving an APNs token. The current App uses the verified SSH connection
  to enroll the Pair for presence, runtime status and the Agent workspace
  on compatible installations. The workspace includes the host account's
  existing Agent conversations and project access. A manual service stop
  stays in effect. See [what the management grant covers](#what-the-management-grant-covers).
- **Notifications.** Allow notifications on the phone and check the server’s
  delivery switch. A Pair created without push starts muted. Registering a
  token later preserves that setting. Enable the Agent events you want.
  Turn completion, input requests, abnormal endings and QuickCommand
  completions all start off for a new Pair.
- **Notification replies.** With server delivery on, the App automatically activates
  supported Agent replies and Codex appends for this Pair. Once the native
  integration loads, open a completion notice to write a message.
  Only tapping **Send** submits it.

The App checks the installation and sends the secret setup packet directly to
the CLI over an authenticated, host-verified SSH connection. Keep the packet
out of command lines, environment variables, URLs, terminals and logs. Each
phone pairs separately. Use the App to revoke a Pair when you want to stop its
access. Removing an Agent integration leaves the Pair in place.

After an upgrade, reconnect over SSH or open the CLI management page to let the
App verify the host and complete any pending setup. Opening a reply editor
can also trigger this check. A failed enrollment leaves the Pair intact.
The App preserves existing grants and respects previous withdrawals.

A confirmed [workspace enrollment](agent-workspace-v1.md) gives the Pair
access to supported native decisions. Every approval, answer and form
submission needs an explicit action. Existing [remote access](remote-access-v1.md)
grants still apply to their original Pair. The Pi terminal tool gate requires
separate consent because it can block tools while waiting for a decision.

## Activate your Agent

Open the Agent page after pairing to browse sessions or start a conversation.
During installation or CLI upgrades, choose which
[native terminal integrations](install.md#updating-existing-agent-integrations)
to enable. You can skip all and run `mobterm-cli hooks choose` later. Review the results,
restart any updated Agent and approve Codex hooks in `/hooks` when prompted.
If you install an Agent later, use these commands in the same account
and environment to preview and apply setup.

```sh
mobterm-cli hooks reconcile --agents codex,claude --check
mobterm-cli hooks reconcile --agents codex,claude
```

To see detected Agents, run the following command. Discovery works before
pairing, leaves MobTerm state untouched and makes no notification API request.

```sh
mobterm-cli status --agents-json
```

Check the detected version against the Agent’s [complete integration minimum](compatibility.md#notification-version-policy-and-fixed-samples).
If it is too old, update the Agent before installing or repairing its integration.
Existing notification history, configuration inspection and uninstall remain available.
If the App asks for an updated MobTerm CLI, run [`mobterm-cli upgrade`](install.md#upgrade)
on that host for the latest stable release and check again. A failed
probe needs investigation even if the executable exists. To repair or
re-enable a specific integration, choose the Agent in the App or run
its install command. For example, use the following commands for Codex.

```sh
mobterm-cli hooks install --agent codex --json
mobterm-cli status --json
```

The other Agent names are `claude`, `opencode`, `pi`, `antigravity` and `omp`.
Herdr uses the same Agent hooks as
tmux. For Claude ordinary replies, also load the managed Mod in the interactive
host as described in [native interactions](native-interactions.md). Check the
[compatibility guide](compatibility.md) for the supported event and host modes.

Use the same configuration roots in the SSH session and the running Agent.
Codex and Claude respect `CODEX_HOME` and `CLAUDE_CONFIG_DIR`. OpenCode uses
`cli.json` in `OPENCODE_CONFIG_DIR` or the `opencode` directory under
`XDG_CONFIG_HOME` (default `~/.config`). Pi loads extensions under
`PI_CODING_AGENT_DIR` (default `~/.pi/agent`). [Oh My Pi](compatibility.md#oh-my-pi) defaults to
`~/.omp/agent/extensions/mobterm-omp.ts`. Antigravity CLI uses
`~/.gemini/config/hooks.json` for [completion notifications](compatibility.md#antigravity-cli-completion-notifications).
MobTerm keeps its own private
state under `~/.config/mobterm` unless you set `MOBTERM_CONFIG_DIR` to a
different private directory.

### Start or close an Agent session

Open the Agent page and choose a paired server. With a current daemon and
confirmed [workspace enrollment](agent-workspace-v1.md), you can search and
read the host account's conversations, including native session files from
before pairing. Select an existing project and send a first message to
create a managed conversation. Follow progress, review a request or queue
the next message in the App. Notification delivery is optional.

Available actions depend on the provider and live session. **Reply** uses
the original verified target. **Resume** can start a new managed turn from
a verified native history. **Fork** and **handoff** pass recent conversation
text through the selected message to a new chat. Review the selected Agent
and project before sharing that context. Closing a managed chat retires it in the workspace. Archive
preserves the chat and changes its visibility across paired devices.

Encrypted HTTPS/WSS is the primary route. Trusted SSH can reach the same
daemon if submission has not started. See the
[managed conversation contract](agent-session-v2.md).

Session controls can interrupt work. To close a user-launched Agent, MobTerm
needs recent notification evidence and the original live native process.
Closing Codex ends its interactive process, including a new thread you
may have just opened in that terminal. Shared Codex servers are excluded.
When the target is uncertain, return to the original terminal. Verify any
pending request before trying another action. See the
[session contract](agent-session-v1.md) for supported targets.

### Check delivery

For a test directed to one phone, enable push and server delivery, then
replace `PAIR_ID` with that phone’s active Pair ID. Tests work independently
of the Agent event preferences.

```sh
mobterm-cli status --json --pair PAIR_ID
mobterm-cli test --pair PAIR_ID --json
```

With [delivery access](runtime-business-v1.md#paired-notification-delivery),
the App can ask the host to test or flush this Pair’s eligible outbox items.
Refreshing receipts for events already submitted still works while muted.
If the host processed the queue but could not confirm the latest counts,
check the queue again with `mobterm-cli outbox status --pair PAIR_ID --json`.
This check sends no events.

Check the API result, then the APNs acceptance field and the actual notice on
the phone. A test event can be sent over non-PTY SSH and carries no navigation
target. To check Agent activation, complete a turn in the supported Agent
session and check for its notice. To check navigation, open the notice details
and explicitly select the terminal action when available. The CLI's
`health` and `hooks` fields describe files on disk. The device reports its own
notification permissions and display.

## Use a notification

A notice can include an encrypted excerpt of the current assistant response.
On supported sources, the App can retrieve the original response from the
paired host in encrypted pages through an authorized Runtime or over trusted SSH.
Full responses stay out of the push notification. See [security and privacy](security.md) for what the CLI reads,
retains and encrypts. With v2, ordinary state changes do not send a push or
increase unread counts. Abnormal-end reminders are opt-in.

- **Open the terminal.** Navigation requires proof of the current terminal.
  A supported tmux pane may move within the same session. A respawned pane
  has a different occupant. Herdr can locate a unique terminal within the
  same namespace and socket incarnation. Open older tmux notices manually
  if they lack a strong identity. See [target resolution](protocol-v1.md#strong-identity-and-explicit-movement).
- **Answer or approve.** If this Pair and Agent already have the required
  grants, inspect the original native request over an authorized Runtime or
  trusted SSH. For decisions outside the Runtime grant, return to the original Agent.
  Reading a message or opening its terminal grants no permission. Available
  actions and host loading requirements are listed in [native interactions](native-interactions.md).
- **Get Codex questions.** After pairing, install and trust the managed Codex
  Hooks, enable needs-input reminders for the Pair, then launch `codex` as
  usual. With [compatible versions](compatibility.md#codex-terminal-ownership),
  opening the notice shows the request on authorized connections even when
  no pane is known. Answer a blocking question in the original terminal. An
  accepted async question may offer a new message to the original thread
  if the Pair and host allow it. The App prefers `agent.interaction/v3`.
  Trusted SSH remains available for older grants.
- **Reply to a completion.** On supported Claude, OpenCode and Pi hosts the
  current source must qualify for a [native reply](reply-v1.md). With a
  verified default Codex shared daemon, a completion can reach the inbox
  without an identified pane. Appending to the original thread requires
  reply protocol 2 and a verified queue. The App synchronizes the cloud
  follow-up grant and local append activation. An independent `codex --no-daemon` TUI can also consume an append after
  verification of its original foreground process, thread and native storage. See
  [Codex terminal ownership](compatibility.md#codex-terminal-ownership)
  and [conversation append](reply-v2.md).

## Quick Commands and workspaces

Ordinary foreground Quick Commands work over SSH without a CLI or daemon.
With a compatible paired daemon, authorize foreground execution
(`quick.execute/v1`) or background submission (`quick.submit/v2`) over
trusted SSH. Both allow this device to run arbitrary commands as your
installation account. Existing Pairs keep their current grants until you
choose to authorize the new ones.

The App prefers the authorized Runtime. [New jobs](quick-command-job-v1.md#submit-protocol-3)
can load login PATH and selected tool settings, use an absolute path or
`~/` directory, and apply non-secret variables. They cannot see state you
set only in a running terminal. If a tool is missing, compare `pwd`,
`printf '%s\n' "$PATH"` and `command -v tool` with a new login shell.

Foreground jobs have a 60-second lease renewed by [page reads](quick-command-result-v1.md#output-pages).
Compatible clients can renew this lease while skipping further output or
read just the [latest output](quick-command-result-v1.md#reading-the-latest-output)
to save bandwidth. Where supported, a client can subscribe to brief bursts
of [encrypted running samples](quick-command-result-v1.md#subscribing-to-running-samples).
Only page reads renew the lease. Losing connectivity for longer than the
lease can stop the job. Background jobs run independently
until completion, cancellation or timeout. The earlier `quick.submit/v1`
background grant retains its [minimal environment](quick-command-job-v1.md#runtime-execution).
Trusted SSH submission works without a Pair, even when the daemon has been
confirmed stopped. A completion push is optional. With the original job identity, result key and an explicit
`quick.result/v1` grant, a compatible client can check status, stop the job or
read its bounded [encrypted result](quick-command-result-v1.md) after it ends,
even while SSH is unavailable. After a lost acknowledgement, check the
original job before deciding whether to run the command again.
After a transient notification failure, use `mobterm-cli outbox flush --json`
or let an already running Remote Runtime handle recovery in the original
scope. See [job submission and recovery](quick-command-job-v1.md).

For a command such as `tail -f`, use a foreground Runtime job while
following the log. Its live samples show the most recent output and may
skip intervening lines during a burst. To finish, stop the original job
and check its final state. If the stop response is lost, check the same
job again before taking further action. Once stopped, its retained output
is still available through [output pages](quick-command-result-v1.md#output-pages).
Use `tail -n 100` for a single snapshot that exits on its own.

Browsing tmux sessions and Herdr workspaces also requires the local daemon.
The App can read the directory over trusted SSH without pairing or through
an authorized relay. Attaching still uses the direct terminal connection.
Ordinary SSH and Mosh shells remain available if the daemon is stopped.
[Workspace discovery](workspace-discovery.md) reads the available structure
without attaching a client or creating a session.

## Troubleshooting

Run `mobterm-cli doctor` in the affected account and environment, even before
pairing. Its default examination is read-only and can contact services and
probe Agent versions. In the App, open CLI management for the saved connection.
An authorized Runtime can run Doctor and apply a confirmed repair. Trusted SSH
is available for hosts without this capability.

```sh
mobterm-cli doctor --offline
mobterm-cli doctor --scope network --pair PAIR_ID
mobterm-cli doctor --scope agent --agent codex --deep
```

Use `--offline` to skip network and Agent version probes. Use `--report` for
a shareable summary and keep `--json` reports local. Interactive
`mobterm-cli doctor --fix` asks you to select and confirm one offered repair
to an existing owned component. Read the result and follow any restart or
trust instructions. After interruption, diagnose again before taking action.
See the [Doctor contract](doctor-v1.md).

### Recover Agent configuration

Use `mobterm-cli status --agents-json` to inspect the current files after
manual changes. Removing an integration with `mobterm-cli hooks uninstall --agent NAME`
also excludes that Agent from batch setup and background observation.
To enable it again, use
`mobterm-cli hooks install --agent NAME`. The same command repairs missing
parts, including deleted Codex event groups and OpenCode plugin references.
It keeps unrelated commands in place, including Claude handlers with the
same matcher. A new Codex notifier is chained and restored on uninstall.
Review native trust in Codex after installing.

Check the existing integrations with `mobterm-cli hooks reconcile --check --json`.
For a component requiring attention, run
`mobterm-cli doctor --scope agent --agent NAME` in the same account and
configuration environment. Compare the
effective paths, record, settings or file attributes indicated by its
diagnostic. A deliberately removed or disabled integration stays that way.
If the cause is unclear, keep the files and inspect their ownership before
attempting an update.

- **Codex.** A legacy notify-only installation can have a safe update. Review
  the check before applying it. If configuration sources have changed or both
  contain user hooks, inspect both files and the native `/hooks` view. Keep
  third-party definitions and trust choices in their original locations.
  After an update, restart Codex and review trust in `/hooks`. For an
  unfinished operation, retain the private journal and inspect its recorded
  recovery action before changing either file. Remove the integration with
  the current CLI before downgrading to one that predates JSON hook ownership.
  For missing completions, check
  the effective root `notify`, `last_terminal_owner_refusal_at` when
  available, and the outbox.
- **Claude.** Check the effective settings, event groups and integration
  ownership record. Review entries of uncertain origin before changing them.
- **OpenCode and Pi.** Check the effective root, owned assets and running TUI.
  A configured plugin or extension takes effect on reload. Before downgrading
  to a CLI that cannot manage the recorded integration, remove it with the
  current CLI. See [updating existing integrations](install.md#updating-existing-agent-integrations)
  and [uninstall](install.md#uninstall).

### Recover pairing or queued events

After a lost pairing response, reconcile the original credentials with
`mobterm-cli pairs reconcile --pair PAIR_ID --json`. An unknown authentication
result retains the record for review. If you intend to discard a named pending
attempt, use `mobterm-cli pairs abandon --pair PENDING_PAIR_ID --json`.
This discards its local secrets.

Revoke an active Pair in the App. After cloud cancellation, a running
[daemon with automatic cleanup](runtime-presence-v1.md#pair-retirement)
checks the original Pair over HTTPS, then removes its credentials and
Runtime grant. You can close the SSH session. If the host is offline, it
can finish after reconnecting. If you stopped the daemon, it respects that
choice and resumes checks the next time you start it. For older daemons,
the App can finish over trusted SSH on the original installation.
Withdrawing relay access alone leaves a Pair eligible for notifications.
After a reinstall you can pair the newly verified server separately.

If a Runtime grant remains after Pair removal, run
`mobterm-cli pairs reconcile --json` on the original host
as the original user with the same configuration. It can clear a leftover
grant when the saved retirement record identifies that Pair, API origin and
installation. If the [purge preview](install.md#uninstall) still requires
revocation, verify the original pairing and its cancellation in the App.
Keep the private records intact. See
[Pair recovery and capacity limits](protocol-v1.md#ssh-diagnostics-and-recovery).

| When | Command |
| --- | --- |
| Inspect the local queue without sending | `mobterm-cli outbox status --pair PAIR_ID --json` |
| Retry pending sends during the current command | `mobterm-cli outbox flush --pair PAIR_ID --json` |
| Look up receipts after handoff to the service | `mobterm-cli outbox refresh --pair PAIR_ID --json` |

While the Runtime is running it checks for due Agent reminders and state
updates at startup, on relay connection and every 30 seconds. HTTPS retries
work even if the relay is unavailable. Only active Pairs for the same
installation and API origin qualify. Without a running Runtime, pending
Agent events wait for another Agent event or an explicit flush.
The Runtime handles eligible [QuickCommand completions](quick-command-job-v1.md)
separately. Retries preserve the event, ciphertext and original expiry. A full
queue reports an error and keeps valid pending events. See
[durable delivery ownership](protocol-v1.md#durable-delivery-ownership) for
retry, retention and handoff rules.

### Diagnose a network failure

Failed notification API requests emit a redacted `mobterm-cli network:` line
on stderr. To include successful requests, enable diagnostics for a deliberate
test or flush:

```sh
MOBTERM_NETWORK_DIAGNOSTICS=1 mobterm-cli test --pair PAIR_ID --json
MOBTERM_NETWORK_DIAGNOSTICS=1 mobterm-cli outbox flush --pair PAIR_ID --json
```

Inspect the reported DNS, TCP, TLS, write, header or body phase and available
timings, connection reuse, HTTP protocol/status and a validated request ID
when available. Pairing reports a network timeout (including a TLS handshake
timeout) as `timeout`; explicit cancellation takes priority.
`first_byte_ms` measures from request start. A completed write alone
cannot confirm API acceptance. `api_unavailable` alone cannot identify a
failed phase. Diagnostics omit endpoints, credentials, payloads and raw
errors. The CLI retains no diagnostic log. See the
[request deadlines](cli-reference.md#notification-api-request-deadlines).

When investigating a specific attempt locally, record its time, the App
build, API origin and the absolute CLI path, version and commit seen by the
App's installation step. Recheck that executable with `version`. Pairing
uses the selected binary without automatically upgrading it.
`status --installation-json` can initialize installation state.

## Background commands over SSH

The App checks the daemon before submitting a new job. An accepted job has
its own worker and can continue if the daemon stops. Keep the original job
to check its status, read its output or stop it over trusted SSH even while
the daemon is unavailable. Completion push uses the Pair
and notification permission available at submission. See [background jobs](quick-command-job-v1.md).

<a name="optional-remote-runtime"></a>

## Remote Runtime

The current installer starts compatible packages for the installation account and
selected API origin. A new scope starts with an empty grant set and stays local
until enrollment. Multiple saved connections to the same scope share a process.
Read `daemon status` for its running version, service level and relay health.
The [installation guide](install.md#session-recovery) describes login and boot
registration and the fallback when a user service manager is unavailable.
On Linux the installer prefers a systemd user service if linger already
allows boot startup. Otherwise installation tries an authorized system
service under the installation account, then falls back to user startup.
The service controls below also apply to [verified systemd system services](install.md#system-service-controls)
when the account has the required noninteractive sudo permissions.
FreeBSD starts the account's process in manual mode. An administrator can
[register rc.d](install.md#administrator-provisioned-boot-service) for boot.
A detached process can be lost when the host ends a session or container.
After reconnecting, check the original origin with `daemon status`.

Doctor and integration checks can spend up to 20 seconds probing an Agent.
The service allows those checks to finish within the authenticated request
deadline. If the connection drops during a change, query the original
[operation](runtime-business-v1.md#relay-and-execution-semantics) before
deciding what to do next.

Use `daemon stop` to persist a stop across upgrades, ensure and manager restarts.
After a binary update, check `daemon status` for each origin. Local startup
is verified separately from reconnecting to the relay.
An explicit start clears it. Use `daemon disable-supervision` to select detached
operation. A live scope changes mode with a restart. An exited scope stays
stopped. Select `daemon enable-supervision` to use the applicable manager again.
An authorization pause needs a verified enrollment or credential repair.

The daemon schedules connector rotation after 30 days, keeps existing grants
and retries an interrupted rotation automatically. This interval does not
invalidate an offline connector. To recover an interrupted rotation manually, run
`daemon rotate-connector --origin HTTPS_ORIGIN --json` on the original host
to [check the journaled credential](runtime-presence-v1.md#connector-rotation-recovery).
Recovering a completed rotation leaves withdrawn Pair grants disabled.

A recovering process waits automatically for other configuration writers to finish.
After a crash loop, wait for the reported cooldown to expire, refresh status
and explicitly start. A manual stop during recovery keeps automatic recovery disabled.
If stop reports a service cleanup error, check local status for the process
state and retry stop once the session service can be verified.
Without a session manager, start an exited daemon explicitly. During pairing
and reconnection the App checks the daemon and leaves startup to the installer
or your explicit action. Local scripts can call
`daemon ensure`.
See [local runtime management](cli-reference.md#local-remote-runtime-management).

### What the management grant covers

During pairing the App uses trusted SSH to check which capabilities the
running host supports and enroll the selected Pair. Adding an interaction
version requires a new grant. Native responses still require the corresponding
host and Pair permissions. A running service alone grants no device access.
For supported operations, the App
prefers HTTPS and the host's outbound encrypted connection. The available
actions depend on the installed version, current grants and account permissions.

| Task | Connection |
| --- | --- |
| Inspect status, manage integrations, run Doctor or recover existing jobs | Authorized Runtime, with trusted SSH available for recovery |
| Browse the workspace directory | Authorized live relay or trusted SSH with a verified CLI |
| Send a message for an accepted Codex async question | Authorized Runtime interaction v3 or trusted SSH |
| Confirm a restart, stop, change recovery or preview and confirm standard removal | Trusted SSH or authorized Runtime on an eligible running installation |
| Update an eligible official CLI to a newer stable release | Authorized Runtime with a separate upgrade grant |
| Install the CLI, recover an incompatible update path, start a stopped service, register a new service or expand access | Trusted SSH or local host administration |
| Submit a new background Quick Command | Separately authorized Runtime or trusted SSH with a verified CLI |
| Run a foreground Quick Command or open an ordinary terminal | SSH for foreground commands, direct SSH or Mosh for the terminal |

With the default status grant, compatible daemons can publish their
running version to a paired App. With a confirmed lifecycle grant, the
daemon sends encrypted installation and running versions at connection
time, on local changes and about every three minutes. The App can reuse
the latest report across views. Restarting requires a running daemon
and explicit confirmation. A stopped service needs trusted host access.

With compatible versions, a recently viewed workspace directory, Agent
installation or native access setting can refresh when it changes on the
host. A running Quick Command can show its latest 4096 bytes of combined
output. Earlier output can roll off the display. Check the final result
for completion. Reopen or refresh the view after a connection loss if it
has not caught up. [Change hints](runtime-presence-v1.md#optional-change-hints)
are optional and require no extra grant.

After a refusal or identity mismatch, check the pairing and permissions.
If a change may have reached the host, check the original operation before
acting again. A lost connection alone cannot confirm an uninstall.

Explicit management setup can request additional supported grants, including
`management.lifecycle/v1` for service control and `management.upgrade/v1` for
[verified upgrades](runtime-business-v1.md#managed-upgrades). A messaging-only Pair needs this separate setup
over trusted SSH before it can receive installation reports or restart the
daemon. The App also uses existing management grants where available. The
[capability table](runtime-business-v1.md#capabilities-and-operations)
covers reading a selected notification, verifying its source, delivery
maintenance and the other operations. Normal replies, Codex appends and
human decisions still require the original Agent policy and native adapter
checks. Revoking the Pair withdraws its transport grants.

To answer a supported Claude form or deny a group of OpenCode permission
requests over the Runtime, the Pair needs `agent.interaction/v2` or
`agent.interaction/v3` and the corresponding native permissions. Check the
affected group before denying it. A change in the pending requests invalidates
that choice. Existing enrollments keep their original permissions.

To remove the CLI, run `mobterm-cli uninstall --dry-run` first. Standard retains local data. The preview lists integrations that must be retained. When other integrations can be removed independently, confirmation leaves the executable available for residual hooks. Purge requires explicit confirmation. Check the [uninstall guide and interruption recovery](install.md#uninstall) for blocked jobs, retained data and older installations.
