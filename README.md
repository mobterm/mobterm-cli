# mobterm-cli

The remote companion CLI for MobTerm. Install it on the host where you run
your coding Agent to get completion notifications in the MobTerm App. When
the CLI can verify the original terminal, you can jump back to it from your phone.

- **Start a [managed chat](docs/agent-session-v2.md).** Choose a project and
  send the first message, follow up or close the chat from the App. Enable
  the encrypted relay for session management. Trusted SSH is the fallback.
- **Follow an Agent session.** Receive notifications from Codex, Claude Code,
  OpenCode or Pi. The App sets up replies for supported sessions automatically.
  Native approvals and questions still require their own grants.
- **Run a Quick Command.** Foreground commands use plain SSH. With the MobTerm
  daemon running on the host, submit a background job, disconnect and check
  its result later. Completion notifications are optional.
- **Find a workspace.** A running daemon lets the App browse tmux and Herdr
  directories over trusted SSH or an authorized relay. Attach using the
  original terminal connection.

This source tree targets **Linux** (amd64, arm64, ARMv7 with VFPv3),
**macOS** (amd64, arm64) and **FreeBSD** (amd64, arm64). Check that your chosen release includes the
host archive, then check [host requirements](docs/install.md#host-requirements)
and [Agent availability](docs/compatibility.md#host-availability).
Windows is unsupported. This repository
contains the MIT-licensed Go CLI and its public protocols. The MobTerm App
and notification service are separate components. Ordinary SSH and Mosh
work without the CLI. The installer starts the [MobTerm daemon](docs/usage.md#optional-remote-runtime)
and registers it for automatic startup where the host permits. A new daemon
stays local until paired.
The App enrolls each Pair for the relay over trusted SSH. Its outbound
connection can also carry previously authorized management operations,
Agent interactions and existing job recovery. Starting a Quick Command,
updating the CLI and granting new permissions still require trusted host access.
The host exposes no public listening port.

<a name="install"></a>

## Installation

On the remote host, sign in as the same OS user that MobTerm connects to over
SSH and that runs the Agent. Install the latest stable release and check it:

```sh
curl -fsSL https://raw.githubusercontent.com/mobterm/mobterm-cli/main/install.sh | sh
"$HOME/.local/bin/mobterm-cli" version
"$HOME/.local/bin/mobterm-cli" daemon status --origin https://api.mobterm.app --json
```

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

1. With the daemon running, open **Agent Notifications** in the MobTerm App
   for the saved connection and pair the installation. The App passes the
   secret over host-verified SSH. Keep it out of shell commands and logs.
2. Allow notifications on the phone, enable delivery for the server and
   choose the Agent events you want. New event preferences start off.
3. Configure the Agent integration, restart or reload the Agent and complete
   any native hook trust review.
4. Send a test notification and check the phone. To try **Jump to**, complete
   a real Agent turn in a supported terminal with a verifiable target.

You can also pair from **Manage MobTerm CLI** before enabling push. The
current App sets up the relay and runtime status automatically. With server
delivery on, it also activates supported replies and Codex appends. Older
clients may ask you to enable these features separately. See
[pairing and permissions](docs/usage.md#pair-a-saved-connection) for how
existing grants and withdrawals are handled.

Launch Codex with `codex` as usual. With compatible versions, verified questions
and completions from its shared daemon can reach the inbox even without a
known terminal. Enable needs-input reminders for questions. Answer blocking
questions in the original terminal. To send a new message to the original
thread, open a verified completion notification. Each Agent has one minimum version for its complete
integration. See [Agent compatibility](docs/compatibility.md)
and [Codex replies](docs/reply-v2.md).

For [Claude Code, OpenCode and Pi](docs/reply-v1.md#launching-the-agent),
install the native integration and launch the interactive
Agent as usual. A supported phone can reply to a verified completion in a
plain shell as well as in tmux or Herdr. On an earlier Claude installation,
reinstall its integration to enable automatic loading on the next launch.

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
