# Native interaction adapters (interaction wire v1)

The [full integration minimum](compatibility.md#notification-version-policy-and-fixed-samples)
applies to all actions of each Agent. After version admission, the action needs
its own original source, grant, host mode and native schema.

| Agent | Structured interactions | Ordinary reply to the current source |
| --- | --- | --- |
| Codex | Native permission hooks and async follow-up questions | Original thread and verified shared daemon or embedded foreground TUI via [reply v2](reply-v2.md). |
| Claude Code | Classic Hooks for permissions, questions and forms | Loaded interactive Mod and verified completed prompt |
| OpenCode V2 | TUI plugin permission and session Form APIs | Current root session, execution and location |
| Pi | Optional extension-owned tool gate | Idle extension in the verified session and settled run |

[Pair remote access](remote-access-v1.md) coordinates these native scopes after explicit consent. The optional Pi tool gate requires a separate decision. Codex append uses a verified completion notification and its own default-off local grant. It can queue behind active work, a Question or approval, or wait for the user to restore an unloaded thread. See [reply v2](reply-v2.md).

For a held Hook, `decision_recorded` means the host saved a choice. Before
consuming an approval or dispatching an answer it checks the original grant
and target again. If the grant read encounters a network failure, HTTP 408,
429 or a server error, the waiter can repeat the check twice with backoff.
Each attempt has a two-second budget. The full check stops within eight
seconds or at the earlier request or callback deadline. A longer
`Retry-After` ends the check. Revocation, a changed target or generation,
and invalid grants stop dispatch. Exhaustion cancels the unconsumed choice.
After consumption or dispatch starts, only the original receipt can be
queried. The CLI never retries the native action.

For Claude, OpenCode and Pi follow [reply wire v1](reply-v1.md). A real host event
registers one source. After its initial helper exits, an authorized inspection
can wake the current host to create a fresh short lease. A user-restored session can acquire a new unclaimed waiter after the adapter proves the same native storage, session and completed turn. Claude uses one Mod timer,
OpenCode watches the private store during plugin setup/cleanup, and Pi watches
from session start to shutdown. The source notification and completion
remain the existing event, independently of body-cache success.

Selecting Claude Code during CLI installation or upgrade configures the
classic hooks and reply Mod when a supported Claude launcher is detected. Use
`mobterm-cli hooks install --agent claude` to repair or re-enable them.
Start a fresh interactive `claude` session. Claude
loads the Mod from `skills/mobterm-message-reply` under its user configuration
directory. [Organization policies](https://code.claude.com/docs/en/plugins/org)
can block skills-directory plugins. Mobterm leaves these settings unchanged.

Earlier installations used a private `native/claude-reply` plugin directory.
Selecting Claude Code, `hooks reconcile --all` or an explicit reinstall adds automatic
loading and keeps the verified copy for existing launch commands.
Owned-only reconciliation retains the original layout. Uninstall removes only unmodified managed files. The status value
`health.claude.reply_adapter=installed_load_unverified` describes
the files. Only a live source-bound opportunity proves that the Mod loaded for
this message. It captures the classic prompt ID at main turn start, requires
the same native turn at completion, and calls `$.prompt.submit({text,asUser:true})`.
After `/clear` or an in-process resume, the Mod cancels the old opportunity.
The next root turn in a different session can open its own opportunity after
the Mod verifies the terminal surface and matches the session to its hook environment.
When [Claude provides workspace and state information](https://github.com/anthropics/claude-code/blob/v2.1.358/mods/types/claude-code.d.ts#L17611-L17698),
the Mod excludes remote workspaces and requires an idle prompt for submission.
It checks these fields again after authorization.
Classic Question and Elicitation check the executable image of the running Claude ancestor. A PATH upgrade alone cannot enable its native schema. A drop is a native rejection. The Mod never repeats a dropped submission.

OpenCode specifies a stable input ID and `delivery:"queue"` on the original
host's `session.prompt`. Its matching admission result and
`session.inbox.delivered` event carry distinct receipt states.
[OpenCode 2.7.0](https://github.com/anomalyco/opencode/blob/v2.7.0/packages/client/src/solid/data.ts#L2578-L2638)
can omit empty permission or form lists from the TUI cache. For such sessions,
including children, the plugin verifies both lists on the original server
before offering a reply, at preflight and again after authorization. Each
check queries at most four sessions concurrently with a shared 2.5-second
deadline. Pending requests, unreadable results or a changed session family
prevent submission.

Pi uses
`pi.sendUserMessage(text,{expandPromptTemplates:false})`; the API has no
caller-supplied correlation ID, so returning from it leaves delivery unknown.
Pi marks the current run ineligible as soon as it observes new input, even
before a reply helper exists. It rechecks the session file and completed
assistant entry on the current branch after authorization.
That run can still emit its completion notification. The next real `agent_start`
begins a new run with its own eligibility.
All three paths invalidate their captured source on input, native requests
or owner change. Native final checks and submission have a race with other
inputs on hosts that lack an expected-source precondition.

## Original TUI paths

- Codex/Claude permission Hooks retain approval v3. Codex supports the canonical
  `mcp__server__tool` name and the complete original argument object, as well as
  Bash/apply_patch. Permission sets and special connection verification are not
  flattened into allow-once. The native Hook has no tool-use ID for Codex
  permission requests; the live held invocation and process birth bind it.
- With the verified shared daemon, a synchronous `request_user_input` is a
  read-only notification. The Hook returns before the tool waits. A bounded
  helper checks the same root, turn, transcript identity and native wait flag,
  and the sender checks again before handoff. PostToolUse closes the original
  call and blocks delayed registration. The thread-wide flag cannot identify
  a response handle. A later Hook can still change a proposed question.
  Inspect the observed wording and options on an authorized connection and
  answer in the original terminal.
- Codex request_user_input_async offers a subsequent new user message.
  Only an accepted PostToolUse result and its final complete questions create the
  follow-up opportunity. A default-off, finite helper waits at most 300 seconds;
  the original Hook waits only for bounded owner/thread discovery. It reads the
  existing official CODEX_HOME default Unix rendezvous, verifies its exact alias,
  private directory/socket modes and UID, and verifies kernel peer PID, UID,
  process birth and ancestry while the original Hook is alive. It neither creates
  nor repairs a daemon endpoint. It keeps that same socket, verifies the negotiated
  server version, and uses loaded/list plus metadata-only thread/read to require
  one live direct-input-capable thread matching session_id, optional agent_id and
  exact transcript_path. It never reads the transcript file or resumes a thread.
  Unavailable, ambiguous, paginated or unsupported discovery falls back to the
  terminal. For [daemon questions](protocol-v2.md#shared-daemon-codex-questions)
  with verified notification provenance, the original accepted request can
  still be read without a queue action. A later completion does not cancel
  the request. An [authorized workspace history read](agent-workspace-providers.md#session-ownership)
  can retire the opportunity after observing a complete TUI answer on that
  same shared daemon. It cannot withdraw an already recorded decision.
  The App can send over an authorized
  [Runtime v3 interaction channel](runtime-business-v1.md#notification-source-and-human-decisions)
  or trusted SSH. Before queue/add the helper rechecks the captured thread, owner, target,
  deadline and local/remote policy. A durable dispatch claim permits only one
  queue/add; missing or invalid acknowledgment is delivery_unknown, with no
  reconnect, retry or inferred failure from queue/list. clientUserMessageId is
  correlation only. A matching queue receipt proves response_written, not native
  consumption or which concurrent message won. Synchronous questions remain
  unavailable. Custom socket locations are not guessed.
- Claude's single managed PreToolUse dispatcher handles AskUserQuestion and
  observes other tools. It preserves the entire original input and replaces only
  `answers`, keyed by original question text. Duplicate question text is
  unavailable. Typed multi-select is mapped to the documented classic Hook comma
  string only for comma-free option labels; arbitrary multi-select Other and
  labels containing commas are unavailable. SDK array examples do not establish
  the classic TUI consumption contract. Single-choice Other text is passed as the
  user's actual string. Elicitation form uses action/content; URL mode returns to
  native authentication. Direct Elicitation answers have no consumer ACK.
- Claude Question and Elicitation have a 300-second local maximum and a managed
  Hook timeout of 330 seconds. Installation migrates only owned commands, preserves
  user-added commands, and keeps ownership checks. Already-running Agent sessions
  must load the configuration through their own reload/restart procedure.
- OpenCode uses the existing TUI plugin client. Session/Form ID, location,
  immutable schema and pending state are checked before a single reply. Field
  types include string, number, integer, boolean, multiselect and external steps;
  optional/missing, false, zero and empty values remain distinct. `when` conditions
  are ANDed and multiselect conditions test membership. Native string limits use
  UTF-16 units. Pattern/unknown constraints and hidden input requirements fall
  back instead of being discarded; displayed defaults are never auto-submitted.
  External fields require an explicit true acknowledgment, not an OAuth success
  claim. Expiring the mobile lease never invokes form.cancel.
- OpenCode approval uses the running server's version and process identity from
  `client.server.info()`. The TUI version still gates the plugin. The managed
  host registration verifies the server's relationship to the local TUI and
  open database. On supported stable servers before 2.3.1, reject affects all
  pending permissions in the session. From stable 2.3.1 onward the known contract affects the
  session's pending requests with the same `source.messageID`; a request
  without `source` affects every other pending request without a source in
  that session. Missing process proof, unknown server semantics and malformed
  sources leave the original permission available locally. Independently
  supported allow-once and release remain available.
- Before waiting and again before dispatch the plugin reads the original
  permission and takes the applicable batch from the authoritative list. A
  changed original request, target set, server, route, user input or grant
  cancels the held decision. Other steps can continue independently. The
  native API receives one `decision: "reject"` and can also reject concurrent
  arrivals within the same scope at execution time. All OpenCode permissions use the interaction wire. See [request compatibility](interaction-v1.md#opencode-approval-request-contents).
- Pi adds its own tool_call gate only after explicit local and remote opt-in.
  The installed extension asks the CLI for effective local grants on each built-in
  bash/read/write/edit/grep/find/ls call. A migrated Pair uses its bound unified
  grant and separate Pi consent. Other Pairs retain their legacy policy. An
  unreadable authority blocks when no verified grant can own the request.
  Enabled requests expose their complete input and cwd.
  Allow returns undefined so later extension gates still decide. Denial, invalid
  identity, failure and timeout block the current enabled invocation. A release
  uses this extension's own bounded confirm and the captured AbortSignal;
  confirmations are serialized, still consuming the original deadline. The CLI
  rechecks the releasing Pair and its original grant after local confirmation. Session
  shutdown/reload/fork invalidates captured epochs and settles waiters independently
  of child-close delivery. Native nested IDs may contain slashes. The gate cannot
  prevent other trusted extensions from changing event.input after it returns.

## Evidence and unsupported contracts

The following are deliberately unavailable, with original terminal fallback:

- Codex synchronous request_user_input, including isBlocking=false: the observed
  PreToolUse event is not a pending-response handle. `thread/resume` has a cold
  recovery branch, and the public protocol has no atomic attach-only operation.
- Claude whole-question `response` and ExitPlanMode: classic docs describe answer
  replacement and expose the full plan, but do not establish this adapter's exact
  response/permission-mode combination. Plan text is shown read-only from the
  original tool_input; arbitrary planFilePath is not dereferenced. The SDK's
  indefinitely pending callback and -p defer semantics are not ordinary TUI Hook
  capabilities. No extra -p process, inbox reverse-engineering or Mod is used.
- OpenCode global MCP form has no original session owner and is not reassigned to
  the selected session. Pi third-party UI events lack the resolver, full fields
  and native request identity. No global ctx.ui patch or terminal input injection
  is used. RPC and App Server owner modes remain separate architecture choices.

Hook stdout/HTTP success records delivery only. Claude same-call PostToolUse
answers can confirm the answer digest. OpenCode built-in question confirmation
requires the exact session, assistant message and tool ID and actual
metadata.answers from session.tool.success. form.replied/GET cache are not a
consumer ACK; concurrent native replies can publish a value different from the
Deferred value. Equal actual answers prove the value, not which device won.

## Primary sources

- [Codex 0.166.0 release](https://github.com/openai/codex/releases/tag/rust-v0.166.0)
  and [official Hook reference](https://developers.openai.com/codex/hooks).
- [Codex permission payload](https://github.com/openai/codex/blob/6ff1e1ca3b30fc8b914720681fcf5fe62e95f856/codex-rs/core/src/tools/approvals.rs),
  [Hook schema](https://github.com/openai/codex/blob/6ff1e1ca3b30fc8b914720681fcf5fe62e95f856/codex-rs/hooks/src/schema.rs),
  [queue endpoint](https://github.com/openai/codex/blob/6ff1e1ca3b30fc8b914720681fcf5fe62e95f856/codex-rs/app-server/src/request_processors/thread_queue_processor.rs),
  [socket safety](https://github.com/openai/codex/blob/6ff1e1ca3b30fc8b914720681fcf5fe62e95f856/codex-rs/app-server-transport/src/transport/unix_socket.rs),
  [async tool result](https://github.com/openai/codex/blob/6ff1e1ca3b30fc8b914720681fcf5fe62e95f856/codex-rs/core/src/tools/handlers/request_user_input_async.rs),
  [thread metadata](https://github.com/openai/codex/blob/6ff1e1ca3b30fc8b914720681fcf5fe62e95f856/codex-rs/app-server-protocol/src/protocol/v2/thread_data.rs).
- [Claude classic Hooks](https://code.claude.com/docs/en/hooks),
  [SDK input contract](https://code.claude.com/docs/en/agent-sdk/user-input),
  [2.1.317 delta](https://github.com/anthropics/claude-code/releases/tag/v2.1.317).
  The core engine is closed; these are public contract checks, not a claim of
  complete engine source review or a successful model-driven TUI answer.
- OpenCode reject implementations for [2.3.0](https://github.com/anomalyco/opencode/blob/a6b15d33daf6ab7d35569f6d711fdb630b9f04e7/packages/core/src/permission.ts), [2.3.1](https://github.com/anomalyco/opencode/blob/c769de83007e3584b5b395176c9fcde2d3231e88/packages/core/src/permission.ts) and [2.3.2](https://github.com/anomalyco/opencode/blob/c0ad18b402eb2827fc1ee71c171b1177b3fc02d1/packages/core/src/permission.ts), with the [permission source](https://github.com/anomalyco/opencode/blob/c0ad18b402eb2827fc1ee71c171b1177b3fc02d1/packages/schema/src/permission.ts) and [server identity](https://github.com/anomalyco/opencode/blob/c0ad18b402eb2827fc1ee71c171b1177b3fc02d1/packages/protocol/src/groups/server.ts).
- [OpenCode Form schema](https://github.com/anomalyco/opencode/blob/9bbb8ce18c80f099e0e448775f59d965ead40a21/packages/schema/src/form.ts),
  [validation/Deferred lifecycle](https://github.com/anomalyco/opencode/blob/9bbb8ce18c80f099e0e448775f59d965ead40a21/packages/core/src/form.ts),
  [client decision and reply](https://github.com/anomalyco/opencode/blob/9bbb8ce18c80f099e0e448775f59d965ead40a21/packages/client/src/promise/generated/client.ts),
  [Question consumer](https://github.com/anomalyco/opencode/blob/9bbb8ce18c80f099e0e448775f59d965ead40a21/packages/core/src/tool/plugin/question.ts),
  [exact result event](https://github.com/anomalyco/opencode/blob/9bbb8ce18c80f099e0e448775f59d965ead40a21/packages/core/src/session/runner/publish-llm-event.ts).
- [Pi 1.5.0 release](https://github.com/earendil-works/pi/releases/tag/v1.5.0),
  [extension types](https://github.com/earendil-works/pi/blob/v1.5.0/packages/coding-agent/src/core/extensions/types.ts),
  [extension runner](https://github.com/earendil-works/pi/blob/v1.5.0/packages/coding-agent/src/core/extensions/runner.ts),
  [agent loop](https://github.com/earendil-works/pi/blob/v1.5.0/packages/agent/src/agent-loop.ts).
  The runner and agent-loop files were byte-identical between 1.4.0 and 1.5.0;
  types and AgentSession deltas did not change this gate's callback, signal or
  session-shutdown contract.

## Local verification scope

On 2026-12-30, the [fixed samples](compatibility.md#notification-version-policy-and-fixed-samples)
ran in disposable homes on Darwin x86_64. Codex 0.180.0, Claude Code 2.1.358,
OpenCode 2.7.0 and Pi 1.12.0 passed [start and resume](agent-conversation-validation.md)
with a loopback model. The [workspace fixtures](agent-workspace-providers.md)
verified Codex questions and follow-ups, including queued input in tmux 3.8b,
OpenCode permissions and forms, and Pi tool decisions and abort. The official
OpenCode and Pi TUIs loaded the generated adapters. Antigravity CLI 1.6.6 and
Oh My Pi 19.9.0 passed discovery, integration install and removal, and ACP
initialization without login or a model prompt.

With both Herdr 0.9.5 and tmux 3.8b, two Codex 0.180.0 TUIs shared one
daemon. Both notification callbacks inherited the first pane's environment.
The [shared daemon fixture](validation.md#agent-compatibility) verified two
authenticated completions and distinct append bindings. Each follow-up appeared
only in its own pane. When another turn started between the check and the native
write, Codex still accepted the queued input on the same thread. After observing
that turn, the guard issued zero additional writes.

In an earlier Darwin x86_64 run with a loopback model, Codex 0.179.0 ran its shared daemon with two terminal sessions, a verified
thread append, queue limits, a cold resume and an interrupted append.
With `--no-daemon`, Codex 0.171.0 in tmux and 0.179.0 in both a plain shell
and Herdr 0.9.5 consumed a signed reply in the original TUI. Repeating the decision returned
the same queue receipt. Only the current completion could close the TUI.
Claude Code 2.1.353, OpenCode 2.6.6 and Pi 1.10.0 processed follow-ups in
both original and restored native sessions. The checks observed the exact
messages in the synthetic conversation. Pi still reported unknown delivery.
OpenCode 2.0.6, 2.3.2 and 2.6.6 passed the [parallel permission checks](validation.md#agent-compatibility)
for both ordered and concurrent registration, including a stale decision
and a repeated decision with the original receipt.
These runs used no hosted model account, production relay, APNs or phone.

The controlled Node harness exercises form false/zero/custom/multiselect values,
precise question consumer receipts, lifecycle cancellation, Pi disabled/enabled
and explicit local release, OpenCode permission revocation and authoritative batch
scope changes. It also reproduces the shared Go/Swift request/response digests,
UTF-8 length-prefixed signature input and HKDF/HMAC proof from
`testdata/interaction-v1.json`. These are E1 contracts, not a real model session.

Controlled Go Unix socket tests cover Codex peer credentials, guarded alias and
permissions, final async payloads, unique thread mapping and rejection, and one
queue mutation with matching, missing or mismatched receipts. These are E1
protocol tests; no actual Codex daemon, model turn or phone interaction was used.

In the earlier loading-only run, official OpenCode 2.2.5 and Pi 1.5.0 were installed in a disposable directory and
started with isolated configuration and no model request. OpenCode loaded the
plugin through its official setup/restart lifecycle; Pi discovered/imported the
extension and loaded its nine listeners in the real TUI. This is E2 loading
proof only. No E3 real-model question/approval or E4 phone/network/background
interaction is claimed. One initial OpenCode probe timed out during parallel
host load and passed unchanged on retry. The existing user configuration and
sessions were not used.

The full-integration baseline was also exercised on Darwin x86_64 with official
packages in temporary homes and a loopback synthetic model. OpenCode 2.0.6
loaded the managed TUI plugin on startup and restart. The original and restored
TUI submitted an ordinary reply on the same session and received a matching
native delivery event. Tests exercised a real session Form (including false),
the native question tool and its answer receipt, allow-once, session-scoped
reject and release, plus started, interrupted and completed execution and the
original response body. Pi 1.5.1 loaded the managed extension, handled replies
in the original and restored TUI, and produced the expected unknown delivery
receipt. Its enabled tool gate blocked one native write, allowed another, and
returned a third to the original TUI for local cancellation. Normal completion
carried the synthetic response body; an interrupted turn reported an aborted
settlement without a completion body. The harness supplied local authorization
decisions. These runs cover native execution, independently of notification
transport, remote authorization or phone presentation.
