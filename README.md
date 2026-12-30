# mobterm-cli

The remote companion CLI for MobTerm. Install it on the host where you run
Codex, Claude Code, OpenCode, Pi, Antigravity CLI (`agy`) or [Oh My Pi](docs/compatibility.md#oh-my-pi) (`omp`). A paired App can discover conversations,
read history and work with an Agent directly from the Agent page.

- **Use the [Agent workspace](docs/agent-workspace-v1.md).** Find sessions
  started on the host, start a project chat, answer a supported native
  question or review a change. Confirmed workspace enrollment uses encrypted
  HTTPS/WSS. Trusted SSH can reach the same daemon if the route is unavailable
  before submission.
- **Follow progress.** Read streamed updates and media in the App. Completion
  notifications are optional. A verified live adapter can accept a follow-up
  in the original session. Historical sessions show available recovery actions.
- **Run a Quick Command.** Foreground commands use plain SSH. With the CLI
  installed and verified, submit a background job, disconnect and check
  its result later. Completion notifications are optional.
- **Find a workspace.** Browse tmux and Herdr directories over trusted
  SSH with a verified CLI, or through a running daemon on an authorized relay. Attach using the
  original terminal connection.

This source tree targets **Linux** (amd64, arm64, ARMv7 with VFPv3),
**macOS** (amd64, arm64) and **FreeBSD** (amd64, arm64). Check that your chosen release includes the
host archive, then check [host requirements](docs/install.md#host-requirements)
and [Agent availability](docs/compatibility.md#host-availability).
Windows is unsupported. This repository
contains the MIT-licensed Go CLI and its public protocols. The MobTerm App
and notification service are separate components. Ordinary SSH and Mosh
work without the CLI. The installer starts the [MobTerm daemon](docs/usage.md#optional-remote-runtime)
and registers it for automatic startup where the host permits. Installation
and upgrade let you [choose optional Agent integrations](docs/install.md#updating-existing-agent-integrations).
Without a selection, Agent settings stay untouched. A new daemon stays local until paired.
The App enrolls each Pair for the relay over trusted SSH. Its outbound
connection can also carry previously authorized management operations,
Agent interactions and existing job recovery. You can explicitly authorize
[foreground and background Quick Commands](docs/quick-command-job-v1.md#submit-protocol-3)
over the relay. Each permission allows arbitrary commands as the host
account. Only grant them to trusted devices. The worker can load your login
PATH and return encrypted output in pages. Granting new permissions still
requires trusted host access.
The host exposes no public listening port.

The CLI and daemon automatically choose an API endpoint for this host.
Run `mobterm-cli endpoints list` to see recent health or
`mobterm-cli endpoints probe` for a fresh check.
[Manual selection and Sandbox](docs/cli-reference.md#api-endpoints)
are independent of the route selected on your phone.

<a name="install"></a>

## Installation

On the remote host, sign in as the same OS user that MobTerm connects to over
SSH and that runs the Agent. Install the latest stable release and check it:

```sh
curl -fsSL https://raw.githubusercontent.com/mobterm/mobterm-cli/main/install.sh | sh
"$HOME/.local/bin/mobterm-cli" version
"$HOME/.local/bin/mobterm-cli" daemon status --origin https://api.mobterm.app --json
```

When the installer shows the six Agent integrations, press Enter to install
all eligible ones, type numbers such as `1,3` and confirm to select a subset,
or enter `0` to skip. Run `mobterm-cli hooks choose` to decide later.
Automation skips this step unless you specify `--agents`. To remove just
Codex, run `mobterm-cli hooks uninstall --agent codex`. Other integrations
stay in place. Future batch installs skip Codex until you re-enable it with
`mobterm-cli hooks install --agent codex`.

Check for `state=running`. The `service_level` field tells you whether the daemon
will start at boot (`boot`), at login (`login`) or needs a manual start after
reboot (`manual`). Keep the installer and daemon under your own account.
On Linux with systemd, the installer first checks if a user service can
already start at boot with linger. Otherwise it tries an authorized system
service, then falls back to user startup. Use `sh install.sh --user-service`
to skip the sudo check. See [startup options](docs/install.md#session-recovery)
for permissions, platform limits and upgrading an existing installation.
macOS release binaries are unsigned and
not notarized. For script inspection, checksums, a specific release or SSH
PATH setup, see the [installation guide](docs/install.md).

<a name="pair-and-use"></a>

## Getting started

1. With the daemon running, pair the installation from the App using the
   saved connection. **Manage MobTerm CLI** also supports pairing without
   push. The App passes the setup packet over host-verified SSH. Keep it
   out of shell commands and logs.
2. Open the Agent page. The App enrolls compatible hosts for the workspace
   by default, subject to previous withdrawals. This gives that Pair access
   to the account's existing Agent history, projects and supported actions.
   Choose a host conversation or start a task in a project.
3. Review a native question or approval in the chat. Each response requires
   a current request and a deliberate decision. A loaded adapter or shared
   Agent server may be needed to reach an independently running session.
   See [supported actions](docs/agent-workspace-providers.md).
4. For optional reminders, allow notifications on the phone, enable server
   delivery and select event types. To receive terminal-specific events,
   check the integration receipt, reload updated Agents and complete
   any required native hook trust review.

With server delivery on, the App can also activate supported replies and
Codex appends from verified completion notifications. See
[pairing and permissions](docs/usage.md#pair-a-saved-connection) for how
existing grants and withdrawals are handled.

For [manually started sessions](docs/agent-workspace-providers.md#notifications-for-manually-started-sessions),
a paired daemon with workspace access can also receive status directly from
Codex App Server, Claude Code and OpenCode V2. A status reminder opens the
conversation. The App verifies any current request before offering an action.

Launch Codex with `codex` as usual. Compatible shared daemons can expose
pending questions in the workspace. The notification inbox also
supports verified questions and completions without a known terminal.
See [Agent compatibility](docs/compatibility.md)
and [Codex replies](docs/reply-v2.md).

For [Claude Code, OpenCode and Pi](docs/reply-v1.md#launching-the-agent),
launch the interactive Agent as usual after installation. A supported phone can reply to a verified completion in a
plain shell as well as in tmux or Herdr. On an earlier Claude installation,
upgrade the CLI to enable automatic loading on the next launch.

MobTerm encrypts short excerpts of replies and [supported questions](docs/protocol-v2.md#question-excerpts) for the phone. When available,
the full reply stays on the host for authorized reading over SSH or in encrypted pages through the Remote Runtime. Quick
Command output also stays out of notification payloads.
[Security and privacy](docs/security.md) describes the data and trust boundaries.

## Useful commands

Run these on the remote host with the CLI on your PATH. All three work before
pairing.

```sh
mobterm-cli --help
mobterm-cli version
mobterm-cli doctor
```

Doctor can contact the network and check installed Agent versions. Use
`mobterm-cli doctor --offline` to skip those probes during local inspection.

<a name="documentation-map"></a>

## Documentation

Start with the [full documentation index](docs/README.md). If you're reading
an extracted release archive, [browse the documentation online](https://github.com/mobterm/mobterm-cli/tree/main/docs).
That link tracks main. Select the tag printed by `mobterm-cli version` for the
documentation shipped in the corresponding source tree.

- [Pair, configure and use the CLI](docs/usage.md)
- <a name="diagnose-this-installation"></a>[Diagnose an installation](docs/usage.md#troubleshooting)
- <a name="upgrade"></a>[Upgrade the CLI](docs/install.md#upgrade) or <a name="updating-existing-agent-integrations"></a>[update existing Agent integrations](docs/install.md#updating-existing-agent-integrations)
- <a name="terminal-output"></a>[Terminal and JSON output](docs/cli-reference.md#terminal-output)
- <a name="notification-api-request-deadlines"></a>[Notification API request deadlines](docs/cli-reference.md#notification-api-request-deadlines)
- <a name="migration-receipts-over-ssh"></a>[Integration reconciliation receipts over SSH](docs/protocol-v1.md#integration-reconciliation-over-ssh)

## Contributing and license

<a name="build-and-verify"></a>
See the [build and verification guide](docs/validation.md) to reproduce the
checks and the [contributor guide](CONTRIBUTING.md) to propose a change.

[Releases](https://github.com/mobterm/mobterm-cli/releases) ·
[MIT license](LICENSE) · [Third-party notices](THIRD_PARTY.md)
