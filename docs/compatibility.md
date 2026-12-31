# Agent and terminal compatibility

The [Pair remote access profile](remote-access-v1.md) lists supported actions and their independent local activation, session and native-load requirements.

## Reading scope

Each Agent has one minimum stable release for its complete MobTerm integration.
The [native interaction guide](native-interactions.md) lists the actions implemented
for each Agent and their runtime conditions.

## Integration registry

The [MobTerm CLI registry](../internal/cli/agent_adapters.go) lists supported
Agents in display order. Discovery, Doctor, Runtime change detection and
upgrades use the same definitions for each Agent's launchers, version format,
notification sources and managed components.

The Runtime watches launcher and integration file metadata for changes.
The next inspection checks the installed version and integration status.
Before delivering a reply or approval, the host also checks protocol support,
verifies the original session and confirms local consent.

When updating selected integrations, MobTerm CLI compares the hashes of managed files even
when the record format stays the same. It preserves the host credential
when updating a verified template and flags local edits for review. If the
receipt says `restart_required`, the files are already on disk. Reload the
running Agent to apply the changes.

## Host availability

A [supported CLI target](install.md#host-requirements) can run local commands,
pairing, notifications, jobs and the Runtime independently of any particular
Agent. For Linux ARMv7 and FreeBSD amd64/arm64 the upstream distributions
below impose separate constraints.

| Integration | Availability on those hosts |
| --- | --- |
| [Codex 0.171.0](https://registry.npmjs.org/@openai/codex/0.171.0), [Claude Code 2.1.326](https://registry.npmjs.org/@anthropic-ai/claude-code/2.1.326), [OpenCode 2.0.6](https://registry.npmjs.org/@opencode/cli/2.0.6) | No matching native binary in the listed npm packages. Installing a JavaScript launcher alone cannot establish a working Agent. |
| [Pi 1.5.1](https://registry.npmjs.org/@earendil-works/pi-coding-agent/1.5.1) | Requires Node.js 22.19.0 or later and compatible package dependencies. Check the local extension and native session before relying on actions. |
| [Antigravity CLI](https://antigravity.google/cli/install.sh) | The installer supports 64-bit macOS and glibc Linux. FreeBSD and Linux ARMv7 have no matching build. |
| [Oh My Pi](https://github.com/can1357/oh-my-pi) | Check the native build for your OS and CPU. The npm launcher also needs Bun and compatible native modules. |
| [Herdr 0.9.5](https://github.com/herdrdev/herdr/releases/tag/v0.9.5) | No matching release asset. Use a supported local build or tmux. |
| [tmux](https://github.com/tmux/tmux/releases) | Use a local package or source build with client and server 3.2 or later and a verifiable socket and process identity. |

If an executable is absent, Doctor can report
`reference_package=no_matching_native_binary` for these specific upstream samples.
This is an availability hint. A locally installed Agent still goes through the
same full version, loaded integration, permission and live source checks.
See [native validation](validation.md#native-ci-runners) for tested environments.

## Notification version policy and fixed samples

The same local SemVer policy covers setup, discovery, notification, interaction
and reply. The CLI checks the actual native process at the boundary where it
takes on a new operation. Version eligibility, managed configuration, loaded
hooks, grants and a live source are separate facts. A newer compatible version
requires no new CLI release. A changed native contract can still make a specific
action unavailable.

| Agent | Full integration minimum | Fixed reference |
| --- | --- | --- |
| Codex | 0.171.0 | [0.180.0](https://github.com/openai/codex/releases/tag/rust-v0.180.0) |
| Claude Code | 2.1.326 | [2.1.358](https://github.com/anthropics/claude-code/releases/tag/v2.1.358) |
| OpenCode V2 | 2.0.6 | [2.7.0](https://github.com/anomalyco/opencode/releases/tag/v2.7.0) |
| Pi coding-agent | 1.5.1 | [1.12.0](https://github.com/earendil-works/pi/releases/tag/v1.12.0) |
| Antigravity CLI | 1.5.22 | [1.6.6](https://antigravity.google/docs/changelog/?tab=cli&version=1.6.6) |
| Oh My Pi | 19.8.14 | [19.9.0](https://registry.npmjs.org/@oh-my-pi/pi-coding-agent/19.9.0) |

OpenCode checks both the TUI version and the running server’s version. If a
server check times out, later activity in the same session can retry. Replacing
the server invalidates the previous connection’s proof. After a CLI upgrade, reconcile the installed TUI plugin and restart the TUI so events
include both `runtime_version` and `server_version`. A plugin still loaded
from before the upgrade cannot start new notification, interaction or reply
work with the new CLI. After a CLI rollback, reconcile with the selected CLI
and reload its matching plugin. Existing bodies, receipts and uninstall remain
available across the change. A Pi process still running below its new minimum
can finish a UI wait or turn already recorded for its original terminal and
session. This updates the existing run without creating a completion alert or
a new reply opportunity.

The CLI [version policy](../internal/cli/compatibility.go) includes the
[shared adapter floors](../adapters/minimums.json) and the standalone
Antigravity CLI and Oh My Pi floors. When a new integrated feature needs a later stable release,
update the Agent's single minimum, its boundary evidence and the test samples.
These fixed references identify tested releases, not the latest releases or
an upper bound.

- Antigravity CLI 1.5.22 added the [root conversation ID](https://antigravity.google/docs/hooks/)
  needed to distinguish top-level stops from subagent stops. It also supports
  [ACP](https://antigravity.google/docs/cli/acp/) for managed sessions.
- Codex 0.170 already exposed the shared daemon queue. [0.171's turn reconciliation](https://github.com/openai/codex/pull/61801)
  keeps a delayed terminal event from an old turn from cancelling the new turn's approval.
  Append requires a verified original thread and native queue. A shared
  daemon and an embedded TUI use separate identity checks.
- Claude 2.1.326 introduced the [Mod session identity](https://github.com/anthropics/claude-code/blob/bc1e8a88cb447f43697e848d991efed6cac2a64c/mods/types/claude-code.d.ts)
  needed to bind a reply to the transcript and original prompt. A user or
  organization may still disable loading the Mod.
- OpenCode 2.0.6 introduced [server.info](https://github.com/anomalyco/opencode/commit/ab3566ab82f18ef192f942a07f46a3df53ddc30a)
  with the native server version and PID used to bind the visible TUI to the
  serving process. [2.0.5 only exposes server.status](https://github.com/anomalyco/opencode/blob/79169fe966d58fb0e0a5e41133716184a0ab4ca6/packages/protocol/src/groups/server.ts). The adapter
  also requires the original session location, durable execution, Form and
  Permission APIs and a queued input with a correlated delivery event.
- Pi 1.5.1 [serializes prompt preflight with tree navigation](https://github.com/earendil-works/pi/pull/9155).
  This protects a submitted follow-up against concurrent context switches inside
  the native host. The optional extension-owned tool gate requires separate consent.

The reference contracts are the [Codex notification hook](https://github.com/openai/codex/blob/rust-v0.180.0/codex-rs/hooks/src/legacy_notify.rs),
[Claude Code Mod types](https://github.com/anthropics/claude-code/blob/v2.1.358/mods/types/claude-code.d.ts#L17611-L17698),
[OpenCode V2 permission implementation](https://github.com/anomalyco/opencode/blob/v2.7.0/packages/core/src/permission.ts#L491-L513)
and [Pi extension API](https://github.com/earendil-works/pi/blob/v1.12.0/packages/coding-agent/src/core/extensions/types.ts#L1822-L1830).
Claude's public types describe the Mod contract. Its engine is distributed as a binary.
OpenCode publishes separate V1 and V2 lines. Pi's event-only extension uses
`agent_settled`, `session_shutdown` and the void-returning `sendUserMessage`.
The read-only render result does not affect this extension.

The pinned test samples live in `testdata/compatibility-samples.json`. Go tests
check minimum/current against the [production registry](../internal/cli/agent_adapters.go)
and this document. CI reads that manifest. Also update the [Codex macOS digests](../tests/darwin_codex.py)
and the [standalone Linux downloads](../scripts/test-standalone-agents.sh) for the affected releases.
Change these together when intentionally
changing the minimum or recording a new validation reference. No CLI release is
needed merely to unlock a higher stable Agent version using the same contract.

The [CI profile](validation.md#native-ci-runners) selects official fixed
minimum and reference samples. macOS additionally checks the native file’s
digest, signature, notarization and execution policy before launching Codex.
Real test selection rejects Codex versions before the 0.119.0 signing change.
[OpenAI certificate incident report](https://openai.com/index/axios-developer-tool-compromise/)

When replacing a macOS execution sample, update the matching npm launcher and
native SHA-256 pins in [the lifecycle guard](../tests/darwin_codex.py) from the
official platform tarballs for each tested architecture. Gatekeeper assesses
the selected file on the host at test time.

Only whole official output forms `codex-cli X.Y.Z`, `X.Y.Z (Claude Code)`,
`opencode vX.Y.Z`, `omp/X.Y.Z`, and plain `X.Y.Z` for Pi and Antigravity CLI are
recognized. Outer whitespace and SemVer build metadata (`+build.7`) are accepted. Codex and Claude also allow an optional `v` before the number. Numeric components have no leading zeros. Build metadata does
not affect comparison. A prerelease of the minimum sorts below that release;
a prerelease of a higher core version passes the version floor. Invalid forms
such as `1.2.3-01`, empty identifiers, banners, or multiple versions fail.
Probe output is bounded by the
2 MiB command limit and by 100 bytes in status. Each Agent probe has the same
20-second budget, bounded by the calling context, with bounded pipe cleanup.
`hooks install` and `status --agents-json` allow 25 seconds for the probe and
local cleanup; hook removal and installation-identity lookup retain ten seconds.
Status probes registered Agents concurrently to retain time for pair
readback within the full status command's 125-second context; deadline failures are reported
as `probe_timeout` without exposing command output.

If the registered command and its supported aliases are absent from PATH,
the CLI also checks their exact names under `~/.local/bin` for all Agents.
This lets noninteractive SSH sessions and the supervised Runtime find a
standalone installation even when only an interactive shell adds that
directory to PATH. The launcher may link to the active release. Its target
must be a regular executable inside the home directory, owned by the current
user and writable by neither group nor others. A broken PATH entry or an
unsupported version remains visible. Discovery, Doctor, Runtime watches,
managed launches and upgrade reconciliation use this same selection.
The CLI keeps the original PATH and does not source shell profiles.

The [OpenCode V2 package](https://registry.npmjs.org/@opencode/cli/2.7.0)
also supplies `opencode2`. Selection uses this alias only when `opencode` is
absent. A broken launcher or unsupported version remains visible. Runtime
watches use the same launcher selection and track changes to an explicitly
selected Pi package via `PI_PACKAGE_DIR/package.json` metadata. Watching does
not launch an Agent or read the package contents.

`status --agents-json` uses the same runtime selection and isolated probes without
initializing installation identity, reading pairs/outbox or calling the notification
API. Each Agent reports `probe_status: ok | not_found | failed | timeout | cancelled`;
only the initial Agent entry lookup can report `not_found`. An existing launcher
with missing Node, failed asdf selection, invalid Pi package selection or permission
failure reports `failed`. Configuration health survives missing/unsupported runtimes.
Consumers must use `probe_status` to distinguish these outcomes. See the
[discovery contract](protocol-v1.md#read-only-agent-discovery).
This accommodates older JavaScript CLI startup (Claude 2.0.36 measured 1.4–1.5
seconds on macOS Intel). Version probing first fixes the effective launcher and
runtime in the caller's original HOME/cwd/PATH. Generated asdf shims are recognized
by their configured data-directory location and full script shape (asdf 0.20.2
format), not just a command name. Bounded `asdf which` and
`asdf env <command> /usr/bin/printenv PATH` queries resolve the executable and
execution PATH before isolation; they do not run the Agent or its pre-exec hook.
Only PATH is captured, not the full environment. This resolves the standard Node
plugin without selection callbacks. Other plugins, custom list-bin-paths,
exec-path, exec-env callbacks and shim templates are refused before querying asdf,
so arbitrary plugin code cannot run in the real HOME during resolution. Custom
pre-exec behavior and arbitrary wrapper scripts are not verified by this support.
No shell rc, login shell or wrapper eval
is used. See [asdf commands](https://asdf-vm.com/manage/commands.html) and the fixed
[implementation](https://github.com/asdf-vm/asdf/blob/cb72590e9f9691b6e651aecfe4b0c9334adff41b/internal/cli/cli.go).

For official npm `#!/usr/bin/env node` entries, including npm symlinks, the selected
Node is also resolved explicitly, using asdf's execution PATH when the Agent is a
shim. A competing global installation is never a fallback for failed resolution.
Relative PATH directories are fixed before cwd changes. Direct native binaries
keep their ordinary PATH selection. The entire resolution plus single Agent
version execution shares the 20-second deadline and 2 MiB output budget;
selection is local to each child, without changing the parent's environment/cwd,
installing versions or retaining a persistent resolution cache.

The actual Agent uses a disposable HOME, cwd, CODEX_HOME, CLAUDE_CONFIG_DIR and
XDG_CONFIG_HOME, with updates/nonessential traffic disabled. No authentication or
project files are copied into it. Claude 2.0.36's version bootstrap
otherwise migrates `~/.claude.json`; probe isolation prevents that native side
effect on user configuration. Discovery discards the temporary probe state. A running Codex or Claude classic
hook uses the verified parent process instead of a fresh PATH selection. With a
private installation store, successive hooks reuse the last host version for
that Agent only when PID, process birth and executable identity still match. Install refuses
before configuration or ownership writes. Uninstall never requires a present or compatible Agent.

### Legacy v1 event mapping

This table describes the original v1 mapping only. Later v2 observations and
interaction waiters below add distinct behavior; a PermissionRequest observation
alone still does not prove either completion or an actionable human wait.

| Source | Native event | Mapping / limitation |
| --- | --- | --- |
| Codex >=0.100.0 | `notify: agent-turn-complete` | `turn_completed`; requires stable thread/turn identity and positive root provenance below |
| Codex | `PermissionRequest`, `Stop`, TUI approval alerts | Not forwarded: not proof of final completion or unresolved human wait |
| Claude Code >=2.0.36 | `UserPromptSubmit` then `Notification: idle_prompt` | `turn_completed`; requires a live prompt association and native delayed idle |
| Claude Code >=2.0.36 | `Notification: permission_prompt`, `elicitation_dialog` | `needs_input`; independent of completion associations |
| Claude Code | Other Notification/Stop/SubagentStop events | Ignored |
| Herdr ≥0.9.1 | Server SemVer in the native snapshot | Verify the socket incarnation and explicit terminal membership. A new protocol number alone does not prevent resolution. |
| tmux ≥3.2 | Client `-V` and server `#{version}` in structured `list-panes` | Exact socket/server/session/window/pane; linked membership ambiguity rejected |

tmux release suffixes such as `3.2a` are patch revisions. Herdr prereleases sort below the corresponding release. A malformed version is reported separately from a version below the minimum. Both policies include future major releases.

## Verification scope

Historical notification-only references (2026-10-16):
[Codex 0.163.0](https://github.com/openai/codex/releases/tag/rust-v0.163.0),
[Claude Code 2.1.301](https://github.com/anthropics/claude-code/releases/tag/v2.1.301).
They are pinned references, not a production ceiling. No claim is made that every
intermediate release was executed. Source/package evidence, synthetic encrypted
regressions, real configuration loading, native runtime events and actual phone
delivery measure different behaviors. The [verification guide](validation.md)
lists the tests for each layer. For current runs, see the
[platform-specific real test command](validation.md#agent-lifecycle-on-linux-and-macos).

## Event semantics and terminal boundaries

`turn_completed` means response/turn ended. It says nothing about task success,
tests passing or deployment. No natural-language analysis is used.

Claude's native idle notification normally follows completion by about 60 seconds;
typing or background agents can defer/suppress it. Permission/form notifications
have Claude's native approximately six-second inactivity gate. Mobterm adds no
sleep or detector. This keeps a Stop hook that continues the agent from producing
an early completion. URL elicitation and background agent-view notifications are
not enabled because their target/event ownership has not been established here.

`UserPromptSubmit` stores only a random cycle and timestamp keyed by a session
digest. Completion associations expire after 86400 seconds; absent or expired
associations suppress `idle_prompt` completion. Native human-wait notifications
remain eligible without an association, including long-running or resumed sessions.
They still require a supported version, valid session identity and an unambiguous
verified terminal target; they neither create nor refresh a completion association.

Native human-wait hooks lack an occurrence ID: each invocation receives a fresh
random identity, scoped by session digest, independent of prompt cycles. This
preserves separate waits even within one tool or across parallel tools without
another persistent occurrence store. The existing encrypted retry cache remains
bounded to 512 envelopes: a full cache rejects new events until expiry permits
cleanup, while cached retries remain usable. The one-hour envelope TTL and
one-day expired-cache retention are unchanged. HTTP retries within that invocation
reuse its exact event ID, nonce and ciphertext. Duplicate upstream invocations can
duplicate alerts; cross-invocation deduplication is not promised for Claude waits.

Claude real interactive human-wait/idle delivery has not been exercised in this
implementation environment. Fixtures cover both wait types with missing, expired
and valid cycles through the actual CLI notify path, encryption and controlled
HTTP retries; Agent-version/terminal command outputs are synthetic in these tests.

Herdr's effective `done`/`blocked` display status alone is not an authoritative
Agent lifecycle signal. In the pinned socket schema `PaneAgentStatusChangedEvent`
lacks an event identity and authority/provenance sufficient for this use. Therefore
MobTerm installs no Herdr forwarding plugin. The daemon correlates verified
[shared-service events](agent-workspace-providers.md#notifications-for-manually-started-sessions)
with the Agent integrations. Herdr names/status text,
screen text, OSC/BEL and process quietness are never notification sources.

Herdr continuity is explicit: the current namespace socket's filesystem identity
and the opaque terminal occupant must both match. In both supported versions,
restore creates a new `TerminalId` rather than preserving a pane's prior terminal
identity. A restart, restore, socket recreation or terminal replacement invalidates
the old notification, even if public pane/workspace IDs are reused. Arbitrary
`HERDR_SOCKET_PATH` overrides that do not map to a real saved namespace are rejected.
Simultaneous inherited tmux and Herdr contexts are rejected as ambiguous.

Primary sources:

- [Codex notifications](https://developers.openai.com/codex/config-advanced#notifications)
  and [Hook decisions](https://developers.openai.com/codex/hooks), checked against
  an actual 0.162.1 `codex exec` notify from an isolated local tmux session.
- [Claude Hook reference](https://code.claude.com/docs/en/hooks#notification), with
  local installed version `2.1.282`. The narrow Notification meanings and native
  timing are documented; Stop cannot independently establish final completion.
- Herdr 0.9.1 at [`065ef9d6a531c49fb8bee7e818ef837065b21ee9`](https://github.com/herdrdev/herdr/tree/065ef9d6a531c49fb8bee7e818ef837065b21ee9):
  [TerminalId](https://github.com/herdrdev/herdr/blob/065ef9d6a531c49fb8bee7e818ef837065b21ee9/src/terminal/id.rs),
  [restore allocations](https://github.com/herdrdev/herdr/blob/065ef9d6a531c49fb8bee7e818ef837065b21ee9/src/persist/restore.rs).
- Herdr 0.9.3 at [`7b116c05bfda646af39d2524c54e70c751f57ee8`](https://github.com/herdrdev/herdr/tree/7b116c05bfda646af39d2524c54e70c751f57ee8):
  [TerminalId](https://github.com/herdrdev/herdr/blob/7b116c05bfda646af39d2524c54e70c751f57ee8/src/terminal/id.rs),
  [restore allocations](https://github.com/herdrdev/herdr/blob/7b116c05bfda646af39d2524c54e70c751f57ee8/src/persist/restore.rs),
  [socket contract](https://github.com/herdrdev/herdr/blob/7b116c05bfda646af39d2524c54e70c751f57ee8/docs/next/website/src/content/docs/socket-api.mdx),
  [event schema](https://github.com/herdrdev/herdr/blob/7b116c05bfda646af39d2524c54e70c751f57ee8/src/api/schema/events.rs).

Both pinned Herdr release binaries were exercised against real isolated local
servers: raw `session.snapshot` target verification succeeded and stopped-server
verification failed. This proves the actual socket request/response contract,
not an iPhone/SSH/APNs or controller-control integration.

## Codex terminal ownership

Users can start an Agent from a normal shell inside tmux or Herdr, before
connecting a phone. No aliases, title changes or launch wrappers are needed.
On a [terminal lookup](agent-workspace-v1.md#terminal-suggestions-for-manually-launched-agents)
the host searches the account's protected standard tmux socket directory
(including named servers), configured and previously observed sockets, and
default and named Herdr sessions. A custom tmux `-S` path outside this set
needs a trusted [tool binding](runtime-business-v1.md#workspace-directory).
A partial result can still include windows from another accessible server.
Foreground Codex, Claude Code, OpenCode, Pi, Oh My Pi and Antigravity
executables or recognized launchers can supply suggestions. Oh My Pi and
Antigravity use manual choices until a live session proof is available.
The App never auto-selects the only foreground Codex or the first pane
reported by a shared daemon.

Launch Codex normally with `codex`. A shared-daemon completion can reach
the v2 inbox without a terminal binding on the verified 0.171.0 host.
On 0.171.0, the status-line provider can receive a displayed-thread snapshot, but the TUI requests that resource through the shared app-server. It supplies no independently checkable TUI PID, birth or current pane. The UserPromptSubmit hook likewise receives no client message ID with which to recognize a pending mobile decision. Shared-daemon navigation still requires a proven current terminal. Conversation append uses the stored original logical thread and independently verified queue endpoint. See [reply v2](reply-v2.md). See the [status-line resource request](https://github.com/openai/codex/blob/ccf9be8cc458bd6b8336fe84d68d8893f2691a5e/codex-rs/tui/src/statusline_provider.rs#L197-L222) and [native hook input](https://github.com/openai/codex/blob/ccf9be8cc458bd6b8336fe84d68d8893f2691a5e/codex-rs/core/src/hook_runtime.rs#L714-L737).

With Codex 0.177.4 on Intel macOS we also verified plain `codex` against a
loopback model, including a second tmux pane sharing the daemon. Native
`request_user_input` and accepted `request_user_input_async` calls can produce
[negotiated questions](protocol-v2.md#shared-daemon-codex-questions) without
terminal ownership. The Hook must come from the verified daemon at its native
process-session boundary. The thread, current in-progress turn and transcript
path must agree with the root Hook. A path is compared as metadata only.
The blocking path additionally requires a new `waitingOnUserInput` observation.
Missing evidence, child threads and unaccepted async calls cannot use this path.
This sample verifies the local integration and encrypted relay with a simulated
push service. Actual phone presentation depends on device and system settings.

For embedded operation, `codex --no-daemon` and `codex --no-daemon resume`
retain the existing pane-owner checks in tmux and Herdr. In a plain shell,
the notify parent must be the foreground TUI with the original root rollout
open. With explicit append access the CLI can [queue a reply](reply-v2.md)
to the current completion. A [close request](agent-session-v1.md) checks
the same live owner. The shared app-server has no reliable per-TUI close
target and is never terminated for a notification. Mobterm leaves launch commands and global settings
under the operator's control. On Codex 0.170.0, specifying a profile also
changes daemon selection, so `-p` is a separate configuration case.

Codex's [0.170.0 legacy completion callback](https://github.com/openai/codex/blob/29eb79e9866b3262a777fdf8195c1b9e63684c91/codex-rs/hooks/src/legacy_notify.rs)
carries a thread and turn but no per-client pane identity. Reconnecting another
TUI to a shared server can leave its hooks with the first pane's environment,
even while that pane and its original occupant remain live. The existing
snapshot, socket and occupant checks still run. For Codex, Mobterm also obtains
the pane's shell process from tmux or Herdr, verifies its kernel ancestry, and
compares its process session with the hook host's. For a native command hook,
Codex can [start the managed shell in a new session](https://github.com/openai/codex/blob/29eb79e9866b3262a777fdf8195c1b9e63684c91/codex-rs/hooks/src/engine/command_runner.rs);
only that one launch boundary is crossed. Legacy notify must already belong to
the pane's process session. The actual dispatch host must be a terminal Codex
process. Kernel process ancestry and birth plus a bounded command-role check
also reject a foreground `codex app-server --listen …` serving a different TUI.
Unreadable or ambiguous pane-owner evidence suppresses capture of the target. No argument values,
prompts or environment dump are recorded. Herdr process information is bracketed by matching
snapshots on the same socket generation and occupant. No process command line is
saved. A detached host cannot borrow its ancestor TUI's target.

For a callback without a verified pane, the CLI can authenticate the configured
shared daemon as the callback's direct parent. It checks the Unix peer, process
birth, executable and canonical home. On that same connection, metadata-only
`thread/read` must confirm the exact non-ephemeral user root from the TUI,
including its native creation source and session tree. `thread/turns/list`
must confirm its latest completed turn. Both requests exclude conversation
items and are independent of the size of the rollout directory.
An unbound notification carries no terminal locator. It grants
neither mobile writes nor navigation. Other hook types retain their own gates.
The original notifier still runs. Codex discards notify stderr, so Mobterm
retains one local timestamp, exposed as `last_terminal_owner_refusal_at` in
Codex hook health. It records a previous refusal and has no effect on the
configuration or trust state. Check it alongside `outbox status --json` and
the effective root `notify` when troubleshooting. With shared mode, an
unattributable event is never queued for later delivery to another terminal.
Other agents continue to use their existing verified terminal and source rules.

## Oh My Pi

Use the `omp` executable and configure a model on the host. Version 19.8.14
is the baseline for the [extension](../adapters/omp/mobterm-omp.ts) and
[workspace provider](agent-workspace-providers.md). Install the terminal
integration with `mobterm-cli hooks install --agent omp --json` and restart
OMP. The default file is `~/.omp/agent/extensions/mobterm-omp.ts`.
Use the same profile and directory settings for setup and the daemon.
The default profile honors `PI_CODING_AGENT_DIR`, which Pi can also inherit.
A named `OMP_PROFILE` selects its own agent directory.

The extension checks for a final, successful main TUI response with no
continuation or pending work. It sends identifiers for deduplication and
terminal verification. Message text and tool data stay out of the event.
External terminal reminders grant no reply, approval or close authority.
The managed ACP process and its permission requests run independently.

## Antigravity CLI completion notifications

Dedicated discovery includes Antigravity even when `agy` is absent. Full
`status --json` omits it on hosts with neither the executable nor a managed
integration so older clients can still read their four health entries.
Update the App before installing Antigravity. If you later remove `agy`,
the integration stays visible for cleanup.

Discovery runs `agy --version` with auto-update disabled in a disposable
home. When PATH has no `agy`, the host also checks the official installer’s
`~/.local/bin/agy` using the same ownership checks as the Codex fallback.

`hooks install --agent antigravity` adds one named `mobterm-cli` bundle
to `~/.gemini/config/hooks.json`. Restart the CLI after installation.
The [Stop hook](https://antigravity.google/docs/hooks/) forwards one completion
when the verified CLI reports `fullyIdle: true`, `NO_TOOL_CALL`, no error and
the same root and current conversation IDs. Child agents, cancellations,
unfinished background work and MobTerm-managed turns produce no hook alert.
The callback never reads the transcript path or forwards the last user input.
A verified foreground tmux or Herdr owner can supply a terminal destination.
A shared CLI service without a verified terminal can only send a v2
installation-scoped completion to devices supporting that capability.

The hook registers no permission handler and offers no terminal reply.
Managed workspace actions use a separate private ACP session. Edited or
disabled bundles require user review. Reconciliation preserves unrelated
entries and will not restore a removed bundle.

## OpenCode / Pi TUI adapters (2026-10-20)

OpenCode 2.0.0 (`63f7ceecbed2d7d9a627518d935dd963b9d4ac9f`) and 2.1.0
(`60c68d145a14127ce633e26aa5fdfb882a7baa6d`) provide the formal
[`@opencode/plugin/tui` context](https://github.com/anomalyco/opencode/blob/63f7ceecbed2d7d9a627518d935dd963b9d4ac9f/packages/plugin/src/tui/context.ts).
OpenCode accepts an array or null for `plugins`; a package object may have null or object-valued `options`. Unrelated package entries retain their bytes during edits. See the [CLI settings schema](https://opencode.ai/v2/cli.json). The global `cli.json` plugin reference loads only its `./tui` export. The generated
package has no server entrypoint or floating dependency. Existing JSONC comments,
trailing commas, plugin ordering and unrelated settings remain intact.

Only `session.execution.succeeded` from the current visible root is completion.
A readable parent chain and the host root/family must agree. Child completion,
unknown/global owners and background roots are ignored. Revision 2 separately
records explicit failed/interrupted lifecycle events; they never become success. `permission.asked` / `form.created` require the exact request to remain
in the official pending list in the same root family and location. Unavailable
pending data is skipped, not inferred from text or a timer. Reply/cancel events,
route changes and lifecycle generations invalidate queued work. No internal tab
is automatically selected. Two actual TUI instances showing the same root may
notify their own terminals; native event IDs and bounded per-TUI memory survive
hot reload without becoming cross-TUI ownership.
Each activation owns a disposable Solid root for its route observer. Cleanup
and partial setup failure release that root and all registered native listeners;
TUI memory identity and deduplication remain available to the next activation.

Optional completion `summary` reads only the current root/run's precise
`session.step.started` → `session.step.ended.assistantMessageID` through
`context.data.session.message.get(sessionID, messageID)`. The returned ID and
assistant type must agree. It never lists or synchronizes session history.
Only bounded `content` text is retained; reasoning/tool content is excluded.
A new step, tool observation, execution, route change or reload invalidates the
candidate. A missing/changed cache or a half-observed step yields status only.
These message contracts were checked against the fixed 2.1.0 client/context above;
completion still comes exclusively from `session.execution.succeeded`.

Pi means the official `@earendil-works/pi-coding-agent` package in
[earendil-works/pi](https://github.com/earendil-works/pi). The historical 1.1.0 sample
(`abe508e1b89912adde45528136c3221eb69acdd7`) adds explicit settled cancellation;
earlier reference 1.3.0 (`71023aec1546d6d677a65669c5665c0927ce0dd0`).
The extension uses host-resolved `VERSION`, `ctx.mode === "tui"`,
`sessionManager.getSessionId()`, observed `agent_start` and final `agent_settled`.
Only explicit `aborted:false` completes. Retry/compaction/continuation intermediate
end events never complete. `message_start/end` only manage the current round's
last assistant text candidate; tools, a new assistant/user message, a new round,
and reset clear the old candidate. Nontext-only assistants clear it as well.
Only non-aborted final settled may attach that candidate; it is not copied to an
interrupted notification. Session switch/reload/shutdown invalidates pending
associations; a half-turn after reload produces no historical notification.
Revision 2 observes native `ui_prompt_start/end` intervals as waiting input;
these events have no general native reply handle, so legacy mobile approval is
unavailable for them. The separate opt-in Pi tool gate is described in
[native interactions](native-interactions.md). `hasUI` alone is insufficient because
RPC can have UI. Fork/resume parent history is not treated as a background agent.
A non-aborted settled can follow a final error: the message means a turn ended,
not that the user's task succeeded.

OpenCode/Pi version probes resolve launcher/Node/asdf in the original environment
first, then isolate HOME/cwd/XDG config/data/cache/state and TMPDIR. OpenCode
variables and OTEL overrides are removed in the child; updates are disabled.
Pi gets an isolated `PI_CODING_AGENT_DIR`, offline/version-check flags and no
`PI_MANAGED_INSTALL_ROOT`; a nonempty `PI_PACKAGE_DIR` is resolved against the
original HOME/cwd before isolation. Pi's tilde, relative, absolute and file-URL
forms select the same package, including literal spaces in ordinary paths.
An invalid override fails the probe without trying a different installation. Actual install
paths use the caller environment, never this probe directory. Pi's output must
be plain `X.Y.Z`, OpenCode's `opencode vX.Y.Z`; neither permits an extra `v` or
unrecognized runtime suffix. SemVer build metadata and valid prereleases follow the minimum-version rules above.

The bridge uses a recorded absolute executable, argv and bounded stdin, one child
plus at most eight queued jobs, a ten-second deadline and lifecycle cleanup.
Errors show at most one generic local diagnostic per extension lifetime, with
stdout/stderr suppressed. New-source CLI failures return nonzero to this child
bridge. Intentional route/session cancellation is silent and does not consume
the diagnostic for a subsequent spawn, exit or timeout failure. The
Codex/Claude notifier exit behavior is unchanged. The summary-only adapter
payload excludes user model/API credentials, complete messages and original
events. Adapters send attributed assistant text to the local CLI as part
of the [same activity](#full-reply-capture).
The optional `summary` is a plain-text excerpt limited to 120 Unicode scalars and
512 UTF-8 bytes, with grapheme-safe clipping, control/ANSI/OSC removal and
code/JSON-only fallback. It is produced in memory, sent over bounded stdin and
then protected by the CLI's existing private storage and end-to-end encryption;
no terminal screen or full transcript is collected. A bridge payload that exceeds
4096 bytes first drops this optional summary. Missing native text stays absent.
Generated assets and exact config references have local fingerprint ownership;
interrupted transactions retain a retryable journal and never restore an entire
user config as rollback. Changed or unowned adapter files prevent replacement.
Agent settings may use file or directory aliases. The CLI needs search access
through ancestor directories and preserves the physical target while editing.
Pi can load its extension from a linked directory. Its credential-bearing file
must remain a private regular file.

After moving an Agent configuration directory, select the new location in
the Agent environment and run `mobterm-cli hooks install --agent NAME`. If
the former configuration is gone, the CLI checks the live entries at the new
location and updates the saved path. Explicit removal also supports this move.
If two configurations still exist, remove the managed integration from the
original location first. An interrupted operation stays bound to its original
target. Codex, Claude and Antigravity use a version 5 journal for relocations, so finish any
interrupted relocation with a CLI that supports that format.

After moving the CLI, run the same install command from the intended binary.
It updates verified handlers in place, retaining third-party hooks, Codex's
chained notifier and native trust settings. Automatic reconciliation continues
to report changed paths for review. Uninstall remains available without the
Agent on PATH.
Upgrade the CLI and its owned assets together, then reload or restart the
Agent according to its rules. The installation fingerprint verifies disk
contents. It cannot establish which adapter a running Agent loaded.

## Delivery and terminal identity

Agent callbacks require a v2 capability receipt. OpenCode and Pi send
adapter revision 2. A failed capability read cannot select a different
notification protocol. A notification test still uses v1. See the
[delivery contract](protocol-v1.md#durable-delivery-ownership).
Disk ownership, runtime activation and test delivery are independent facts.
Repair restores missing owned entries. Local edits and uncertain ownership
require review.

New tmux captures require a readable exact OS process birth identity.
Linux uses procfs, macOS and FreeBSD use kernel process data. A failed
process query rejects capture or resolution. Moves are supported within one
tmux session; Herdr terminal moves are supported within one namespace/socket
incarnation. Strong tmux validation needs App and CLI together.

Completion, test and explicit flush
may retry within the [current command budget](cli-reference.md#notification-api-request-deadlines);
short observation paths retain their own limits. Future flushes use persisted,
bounded attempts and exact envelopes. An idle host needs a running Runtime
for [automatic Agent retries](protocol-v1.md#durable-delivery-ownership).
Once service handoff is known, only bounded GET refreshes are allowed locally.
Seven-day tombstones protect recognizable source identities; Claude human waits
lack upstream occurrence IDs, and arbitrary raw callback replay beyond a retained
identity cannot be claimed permanently exactly once. No fuzzy time-window merging
of independent human waits is introduced.

## Classic Hook recovery permissions

Codex/Claude v1 journals retain the original file mode. Before replacing a
configuration, recovery reads content and permissions from the same no-follow
regular-file handle and rechecks both after ownership persistence. A changed
mode (including 0644 to 0600) is a conflict: configuration, ownership and journal
remain intact for diagnosis. If the configuration already matches the committed
after-state, recovery finishes ownership/journal cleanup without rewriting the
file or changing its current permissions. Read-only health never resumes writes;
OpenCode/Pi recovery and the journal format remain unchanged.


## Negotiated state and approval (2026-10-31)

[Protocol v2](protocol-v2.md) retains the legacy completion gates above while
adding separately validated native behavior. Codex 0.166.0 is the validation
baseline for UserPromptSubmit, PreToolUse, PostToolUse, PermissionRequest,
Interrupt and SessionStart/End; it is not asserted to be the first supporting
release. `notify` remains the sole completion source. PreToolUse is pending,
not proof of execution; tool returns are not proof of task success. Owned native
events use the user's existing JSON or inline TOML representation (JSON for new
configurations), preserving unrelated config and notify argv. Native trust and
disabled hooks settings are never changed; health reports review/restart needs.

Codex 0.166.0's
[discovery implementation](https://github.com/openai/codex/blob/rust-v0.166.0/codex-rs/hooks/src/engine/discovery.rs)
warns only when both sources contain native event groups; `hooks.state` alone is
not an inline event source. Migration strips only entries proven by the private
ownership record, selects the remaining user representation, and journals both
files. User events present in both sources are a conflict requiring user review;
Mobterm does not move them or silently choose which to discard. An existing
Mobterm-only TOML installation stays TOML until another user representation
requires migration. Pending multi-file operations use journal version 2.
Complete any pending file transaction before changing the integration.

For Codex 0.171.0, the native
[discovery and trust keys](https://github.com/openai/codex/blob/ccf9be8cc458bd6b8336fe84d68d8893f2691a5e/codex-rs/hooks/src/engine/discovery.rs)
bind a handler to its source, event, group and handler position. An MCP tool
handler's input is data. Only a command handler's command is checked for
unowned native execution. Automatic reconciliation preserves the recorded source.
If that source would change or existing state would attach to another handler,
review the sources and state in Codex. Trust remains under native control.

Ownership checks compare the recorded root notify arguments, chained notifier
and unique native event groups with the effective configuration. Equivalent
TOML quoting, line endings and comments can therefore remain in place. A
template update needs an identifiable edit location that preserves user settings,
comments and other groups. Some inline TOML forms support a read-only match
but require manual review for edits. Claude settings use the same principle for
the recorded matcher and command handler, including equivalent JSON string
escapes. Generated adapter scripts retain their byte-level integrity checks.

When a user removes a command or a whole set of groups, explicit installation
can fill the gaps. If a Codex hook returns to an empty position with saved
state, Codex still governs its trust and enablement. The installer preserves
these settings and refuses to shift an active third-party handler away from
its recorded position. Automatic reconciliation skips fully removed components
and leaves incomplete components for explicit repair.

Claude 2.1.301 was the October schema reference for tool observations and
PermissionRequest. Stop records a cycle boundary without completing the run;
only idle for that still-current stopped cycle completes it. A late prior-cycle
idle after the next prompt is ignored. Generic permission/elicitation callbacks
without request identities are not heuristically merged with different requests.
OpenCode 2.0.0/2.1.0 fixed public client types provide execution lifecycle,
`session.tool.input.started/called/success/failed`, exact pending PermissionRequest
and `context.client.permission.get/reply` (`once`/`reject`). Pi 1.3.0 fixed types
provide toolCallId/isError and UI prompt observation. Neither tool failures nor
Pi non-aborted settlement proves the user's task succeeded.

OpenCode and Pi must send adapter revision 2 with explicit run, instance
and occurrence metadata. The adapter preserves active tool identity.
Host-loaded version, installed assets, restart, native trust, App/API capability
and per-Agent approval opt-in are distinct facts. The [verification guide](validation.md)
covers local fixtures and isolated host loading. A version probe alone cannot
establish consumption of an event or approval.

Upstream references include [Codex Hooks](https://learn.chatgpt.com/docs/hooks),
[Claude Hooks](https://code.claude.com/docs/en/hooks),
[OpenCode fixed client types](https://github.com/anomalyco/opencode/blob/63f7ceecbed2d7d9a627518d935dd963b9d4ac9f/packages/client/src/promise/generated/types.ts),
[Pi fixed extension types](https://github.com/earendil-works/pi/blob/35dfa757378bd7a8570670e99c2687bdd1039a06/packages/coding-agent/src/core/extensions/types.ts).

OpenCode revision-2 request observations now include optional `request_id` and
forward `permission.replied`, `form.replied`, and `form.cancelled` to the exact
observed session/run. The CLI retains a bounded pending-request set alongside
active tools, removes only the resolved request, and emits no reminder for
resolution. Child-family ownership, location and route/lifecycle generations
remain checked; route switches and cleanup invalidate pending callbacks. Reconcile and reload
the matching adapter after a CLI update.

### Interaction wire v1 adapters

New request/answer actions use separate default-off per-Agent/type permissions,
independently of the Codex and Claude approval grants. After checking the
[integration minimum](#notification-version-policy-and-fixed-samples), each action
still checks its live source, native schema and grant. See [native interactions](native-interactions.md).

### Codex approval and observation dispatch

Codex `PermissionRequest` is a pre-decision observation. It now contributes only
ordinary `tool_pending` state until an explicitly enabled MobTerm approval Hook
has validated its input, Pair, live policy/capability and target and durably saved
its actual waiter. Only that waiter creates `waiting_approval` / `needs_input`
with a request-bound hint. This confirms a MobTerm Hook waiting for a response;
it does not prove the native Codex UI is waiting, override another Hook's deny,
or change Codex's own aggregation. Disabled/unsupported observations perform no
synchronous capability lookup and create no actionable/high-priority request.

Approval resolution removes only the matching request and recomputes remaining
waits/tools. Requests without a native ID retain distinct generated identities.
Consumed, released, cancelled, expired and invalid waiters cannot be revived by
late observations. New approval intents/outbox records carry local provenance so
senders can suppress a stale request before sending; an existing ciphertext is
never re-sealed under the same event ID. Already accepted API/APNs notifications
cannot be recalled. Unknown legacy provenance is not grounds to delete history.
The existing default-off authorization, native reply, live decision/consumption
checks, target proof, CAS and 120-second response window remain in force.

Ordinary Codex `PreToolUse` / `PostToolUse` now synchronously validate the target
and durably apply/coalesce state, then request a bounded `activity dispatch`
child. They do not perform capability, snapshot, event or outbox HTTP, including
when admission fails for capacity. Admission failure retains older obligations
and is not a successful enqueue. `request_user_input`,
`request_user_input_async`, PermissionRequest and other interaction paths retain
their dedicated handling; successful async-question PostToolUse registration is
not discarded. Hook JSON/TOML definitions and native synchronous semantics are
unchanged; no blanket `async=true` or tool filtering is introduced.

A configuration root admits one active dispatcher and at most one pending
successor through inherited kernel file locks. A pending child batches arrivals
for 250ms, releases its admission slot only after obtaining the active lock and
before reading durable work, and uses at most five seconds for network draining
within a twelve-second total lifetime. It never launches another child. Crashes
release the locks; durable intents/outbox survive failed launches, exhausted
budgets and network failures for a later Hook or explicit `outbox flush`.
The dispatcher starts no daemon, listener or scheduled retry. An enrolled
[Runtime](runtime-business-v1.md#paired-notification-delivery) can handle an
explicit flush or receipt refresh for its Pair. Existing per-Pair
fairness, rate limits, retry deadlines, immutable envelopes, terminal latch and
returned-tool ordering remain authoritative. Existing installation identity is
securely read from its atomic file without queuing behind the run-store writer;
initial creation still locks and reads again before generating an identity.
Contended run-store writers join the kernel lock queue instead of periodically
polling while newer writers reacquire it. The caller's deadline is unchanged;
an expired waiter can only release/close a subsequently acquired lock, never
perform a late state write. No second activity queue is introduced.
Target validation still runs on every dispatch. Codex Stop hooks can request
continuation of the same turn before native `notify` runs. Completion therefore
continues to use `notify` and the existing third-party notifier chain.

## Root attribution and response excerpts — 2026-11-17

The notification version gate does not establish support for every metadata
format. The fixed references are Codex 0.100.0 session metadata and the
0.169.0 source contract (commit `d32063f96c2dff1dc96af839b3952abb6acfeda4`).
Native `notify` remains the sole Codex completion source.

MobTerm verifies ownership before creating a
run, snapshot, reminder or outbox. A completion carrying additional tool or
question fields still requires this proof. Explicit child `agent_id` prevents root prompt,
Stop and tool-state contamination; legitimate separately authorized questions and
approvals keep their native delivery path with distinct child identity. Absence
of `agent_id`, a SessionStart reason, a prior run, tool count, cwd, pane, text or
elapsed time is never positive root proof. Rich root proof is stored
only after source validation and bound to
Agent/session/turn/instance and the captured Locator; ordinary Pre/Post observations
perform no metadata scan and remain local/durable.

Unbound completions use the [shared daemon proof](#codex-terminal-ownership).
For a verified terminal target without exact persisted proof, the CLI resolves
`CODEX_HOME` (or the normal `~/.codex` root) and reads only the first canonical `session_meta` record. Supported
layouts are `sessions/YYYY/MM/DD`, legacy `sessions/`, and `archived_sessions/`.
`rollout-TIMESTAMP-THREAD_ID.jsonl` identifies an ordinary candidate. After
a revert, Codex uses `rollout-TIMESTAMP-THREAD_ID_ROLLOUT_ID.jsonl`. The
notification thread must match the thread component and the ID in the first
metadata record. Explicit source `cli`, `vscode`, `exec` or `mcp` with missing or `user`
thread_source and no parent is root evidence. Explicit subagent/internal sources
are non-root; source/parent/thread_source contradictions, absent/unknown sources,
wrong ID, conflicting candidates and malformed/duplicate-key headers are unknown.
A user's `forked_from_id` is history, not proof of a child agent.

The fallback has a 150 ms total scan budget, 4096 directory-entry budget, eight
candidate limit, 64 KiB maximum first record and 256 KiB total header bytes.
The configured root may use a user-controlled directory alias. The CLI pins its verified target during the scan. Entries below it are opened with `openat`/`O_NOFOLLOW`. Links inside the scanned subtree, nonregular candidates and unknown layouts cannot provide proof. Arbitrary
`transcript_path` values are not opened. No bytes after the first record are read;
there is no transcript scan, poll, new listener or fixed wait. Missing metadata,
permissions or exhausted budgets produce the fixed redacted
`codex_completion_origin_unknown` reason, not an infinite retry or a claim that
this was definitely a background thread. A legacy-only legitimate ephemeral
thread with no rollout or trusted lifecycle therefore cannot notify completion.
The original third-party Codex notify argv/JSON/output/exit remains unchanged.

| Agent/path | Completed response and excerpt support | Remaining boundary |
| --- | --- | --- |
| Codex | Proven root and current notify `last-assistant-message` | Missing or unverifiable metadata blocks completion |
| Claude | Same root prompt cycle, Stop then idle; Stop `last_assistant_message` candidate | Missing optional field gives status only; continued tools/new prompt invalidate candidate |
| OpenCode 2.1.0 | Existing visible-root/run/route guards, exact step message cache | Missing cache/text gives status only; official isolated loading is not model execution |
| Pi 1.3.0 (also isolated load 1.5.0) | TUI current round final non-aborted settled and assistant text | Other modes, reload half-round, unknown text or aborted runs do not inherit excerpts |

Claude `agent_type` alone is not a child flag: user `--agent` roots remain valid.
For a Claude child question, Pre and Post identify the same wait by the root
and child sessions, native tool name and invocation ID, parent process identity,
and captured target. A response receipt and a matching native answer are
separate evidence. A tool result resolves only its own wait, including a
question answered locally or a read-only plan. A child Stop can close that
child's outstanding waits. When a callback is missing, normal flushes retire
expired waits and preserve pending delivery. None of these paths sends a
root completion or changes the root Stop excerpt.

When both the recorded prompt and a subsequent event provide native `prompt_id`,
conflicting IDs reject delayed old Stop/idle. Missing optional IDs retain the
existing prompt-cycle and (rich path) Stop gate;
unknown historical event formats cannot be claimed as universally validated.
Waits without safe, request-bound short natural-language titles show only the
authenticated waiting status, without serializing tool
inputs, approval parameters or full native forms.

The cross-version encrypted-summary and controlled asset activation matrix is in
[protocol v1](protocol-v1.md#optional-encrypted-message-summary) and the adapter
section above. Real model rounds, API/APNs delivery, lock-screen behavior and phone
navigation are separate validation layers; this repository's local fixtures and
isolated official-host loading do not prove them.

## Full reply capture

Install the capable CLI before refreshing managed integrations. Codex's existing
root notify supplies its current `last-assistant-message`; preserve chained
notifier arguments, streams and exit status. For Claude, a managed root Stop
hook must be active to supply the full text.
Use normal ownership-checked hook installation to enable the supported Stop
layout and reload the native Agent. Stop captures the original prompt cycle,
strong terminal identity and active recipients; the matching idle occurrence
checks them again before publication. Tools, a new prompt or a replacement
terminal cannot publish the old candidate.

Reinstall the OpenCode TUI plugin and Pi extension through the normal managed
hook installer and reload each host after changing the CLI. User-edited assets
retain the existing conflict handling. The OpenCode step must identify the
current root assistant message in its official cache. Pi correlates assistant
message start/end within the same session and round. It requires the native
assistant's normal `stopReason: stop` plus non-aborted settlement. Length-limited,
interrupted and unconfirmed native output supplies at most a summary. Only text parts travel, in original order. OpenCode and Pi include the
completion fields in the same bounded stdin packet as the activity. The CLI
accepts adapter revision 2. Reconcile and reload the installed adapters with
the CLI before enabling callbacks.

The base activity budget remains 4096 bytes, with up to eight queued events,
one notification process and the existing child deadline. Only completion adds
bounded base64 assistant text or the explicit over-limit marker. The whole
local packet stays within 1 MiB. No change to remote grants, envelope or APNs.

## Minimum-version evidence

The following historical investigations established the earlier notification-only
thresholds. The [full integration table](#notification-version-policy-and-fixed-samples)
records the current product minimums and their additional requirements.

### Codex: resume-safe native notify identity

The field boundary alone is insufficient: 0.46.0 lacks `thread-id`; 0.47.0 has
thread/turn fields but reuses process-local submission counters after restart.
The adjacent rejected version 0.99.0 still initializes `next_id` to zero,
`submit` increments it, resume preserves `conversation_id`, and the native final
notification uses that submission ID. A different turn after resuming the same
thread can therefore collide with a prior cached Mobterm event.

Official commit
[`641d5268fa581bbdff401e5e8e8cc346976b92fd`](https://github.com/openai/codex/commit/641d5268fa581bbdff401e5e8e8cc346976b92fd)
replaces that counter with UUID v7 per live submission. `git tag --contains` with
numeric stable-tag sorting establishes **rust-v0.100.0** as the first containing
stable tag. Tag names and commit IDs are distinct:

- [0.99.0 / `ec9f76ce4f854c7d4f3c78c9b1bacbe128df286e`](https://github.com/openai/codex/blob/ec9f76ce4f854c7d4f3c78c9b1bacbe128df286e/codex-rs/core/src/codex.rs):
  `Codex::spawn/submit`, `Session::new` and `InitialHistory::Resumed` show the old boundary.
- [0.100.0 / `8272f9a71ee7364d8de992418103628f8a17eb6f`](https://github.com/openai/codex/blob/8272f9a71ee7364d8de992418103628f8a17eb6f/codex-rs/core/src/codex.rs):
  `submit` uses a fresh UUID; resumed history preserves the thread, not the ID of
  a new submission. At final sampling (`!needs_follow_up`), `run_turn` dispatches
  `AfterAgent` using that same `turn_context.sub_id`.
- [0.100.0 native serializer/command](https://github.com/openai/codex/blob/8272f9a71ee7364d8de992418103628f8a17eb6f/codex-rs/hooks/src/user_notification.rs)
  maps AfterAgent to `agent-turn-complete` with `thread-id` / `turn-id`, then
  appends exactly one JSON argv to the configured `notify` argv. The configuration
  maps `config.notify` into `HooksConfig.legacy_notify_argv`.
- [0.163.0 / `83086188ae0614bd882818ff1aa23f3194962012`](https://github.com/openai/codex/blob/83086188ae0614bd882818ff1aa23f3194962012/codex-rs/core/src/session/turn.rs)
  calls `run_legacy_after_agent_hook` after final sampling/Stop continuation checks.
  [hook_runtime.rs](https://github.com/openai/codex/blob/83086188ae0614bd882818ff1aa23f3194962012/codex-rs/core/src/hook_runtime.rs)
  sends the thread and `turn_context.sub_id` to
  [legacy_notify.rs](https://github.com/openai/codex/blob/83086188ae0614bd882818ff1aa23f3194962012/codex-rs/hooks/src/legacy_notify.rs).
  `SessionIo` in `core/src/session/mod.rs` uses `new_submission_id()` (UUID v7)
  for new input; recovery can preserve an existing turn ID for the same turn.

This is evidence for the actual native notify chain, not an app-server type.
Mobterm keeps IDs opaque; it neither enforces UUID spelling nor fabricates IDs,
reads transcripts, resets caches or adds a time window. Reentry of the same source
thread/turn retains the encrypted envelope; a new turn after resume has a new
source identity. Tests model that boundary; they are not real upstream resume runs.

### Claude Code: versioned package dispatch, not changelog inference

Official npm packages were downloaded with their registry SHA-512 integrity
verified. The full executable source in `package/cli.js` was inspected through
construction, matching, command dispatch, idle scheduling, human-wait UI and
prompt submission. The changelog's 2.0.37 matcher announcement is later than the
actual package boundary. Current documentation alone does not establish old behavior.

| Official package | Tarball SHA-256 | cli.js SHA-256 |
| --- | --- | --- |
| [2.0.35](https://registry.npmjs.org/@anthropic-ai/claude-code/-/claude-code-2.0.35.tgz) | `5936d45befa5d19c9f0f939333dd1efa5288580182609eef0e60c15cdd13b4ec` | `527e5613e9f98ec45b31b93787ba8c3c575beeaba917f3e9e858e262bca7ff24` |
| [2.0.36](https://registry.npmjs.org/@anthropic-ai/claude-code/-/claude-code-2.0.36.tgz) | `42095aacc8e39d8b7d5c0162fb44d873a1cc39430681269bac492c004cfd0e13` | `d92ccfd43b894d8328b94f74011ad4a8a9efd94066650fc5725e1c10322ff869` |

Locations below are zero-based character offsets in that exact 2.0.36 `cli.js`
(UTF-8 decoded); names are minifier-local, not a supported API:

- `ER` (9933189) supplies the current `session_id`; `Mp1` (9948282) constructs
  `hook_event_name: Notification` and copies the caller's `notificationType` to
  `notification_type`. In 2.0.35, `Kp1` (9937104) constructs only message/title:
  it cannot satisfy this adapter and is the adjacent rejected version.
- `cB0` (9939906) selects Notification matchers using the input's
  `notification_type`; `pB0` (9945690) serializes it and calls `dB0` / `V2I`
  (9937142 / 9937330), which spawns the configured command and writes JSON stdin.
  This checks actual control/data flow rather than the mere presence of strings.
- `Ye1` (9948677) adds `UserPromptSubmit` using the same `ER` session identity;
  the prompt flow iterates it before the model query (9089223).
- The idle UI sends `idle_prompt` when no active response/background work requires
  attention and the native inactivity threshold has elapsed (9206611); the default
  threshold is 60000 ms. The permission UI passes `permission_prompt` (8006310)
  and the MCP form UI passes `elicitation_dialog` (8009907) to `qoA` (7694990).
  Its one-shot inactivity polling uses 6000 ms and calls `Tr` → `Mp1`.

An isolated probe evaluated the unmodified extracted `ER`, `Mp1`, `cB0` functions
with controlled session/settings/process boundaries. Only the three configured
notification types reached a child process; its allowlisted JSON had the same
session and Notification event name. This is controlled function evidence,
**not** an authenticated interactive Claude lifecycle observation. Samples retained
only `session_id`, `hook_event_name`, `notification_type`; messages and transcripts
were discarded. The allowlisted contract is:

```json
{"session_id":"controlled-session","hook_event_name":"Notification","notification_type":"permission_prompt"}
```

All three supported types already exist at this minimum; no completion or human
wait is fabricated to emulate a missing native capability. Later optional types,
including URL elicitation and background agent-view notifications, remain outside
the adapter. A future type is ignored, never inferred from message text.
