# Managed Agent conversations v2

Start a project chat from the App with a server, Agent, working directory and
first message. The user account needs a running MobTerm daemon, a compatible
installed CLI for the selected Agent, its usual credentials and a trusted
project. The daemon uses the account's configured executables, local profiles
and native session stores. It needs no terminal or tmux for these chats.

For sessions started in a shell, tmux or Herdr, keep using the original
[ordinary reply](reply-v1.md) or [Codex append](reply-v2.md) and the
[verified foreground close](agent-session-v1.md). Those operations require
fresh native evidence. A matching process name or directory is insufficient.
The host never types into a shell or archives a shared Codex thread.

## Transport and consent

The App tries the authorized encrypted HTTPS/WSS [Runtime route](runtime-business-v1.md)
first. Its separate `agent.session/v1` grant has the domain `agent-session/1`.
Both the local and relay grant must be current, with host enrollment confirmed.
The controller does not enable it when upgrading an existing grant. The server
checks the active Pair and any unified access policy. If no route is configured
or the relay is offline before submission, use verified non-PTY SSH with the
same installation, account, Pair and operation. A denial, explicit stop,
invalid receipt or uncertain dispatch never authorizes another submission.

| Relay operation | Inner frame |
| --- | --- |
| `send` | `{"operation":"start","request":{…}}`, `reply` or `close` |
| `inspect` | `{"operation":"inspect","request":{…}}` |
| `status` | `{"operation":"status","request":{…}}` |

The relay also accepts **v1** close and status. Only SSH can start an old
interactive v1 session. The installed binary advertises
`agent_session_protocols:[1,2]`. For SSH run
`mobterm-cli agent-session start|reply|inspect|close|status --stdin-frame`
with the inner request alone, one big-endian uint32 byte length, at most
16 KiB of strict JSON and EOF. Local IPC must acknowledge greeting byte 3 for
v2 or byte 2 for v1 before receiving the frame. SSH and Runtime share the same
daemon and host journal.

## Requests and receipts

Each request includes `v:2`, `api_url`, `installation_id`, `pair_id` and
a lowercase UUID `operation_id`. The origin and identifiers have the same
rules as [v1](agent-session-v1.md). Additional fields are exact.

| Command | Fields | Effect |
| --- | --- | --- |
| `start` | `agent`, `directory`, `text` | Run one initial turn. Its operation ID becomes the start ID. |
| `reply` | `agent`, `start_id`, `previous_turn_id`, `text` | Continue the verified native session after the latest ready turn only. |
| `inspect` | None | Read that turn by its original operation ID, including a verified answer when available. |
| `close` | `agent`, `start_id`, `previous_turn_id` | End this chat, asking an active child to exit if needed. |
| `status` | None | Recover the original operation state, without message content. |

The first previous-turn ID is the start ID. Every explicit reply and close
requires a fresh operation ID. A previous turn can have only one successor.
The host rejects an old reply or close after another action wins that race.
Each new turn verifies the same physical working directory. Only an existing
absolute path, `~` or a path under `~/` is accepted. Messages are nonblank,
up to 4096 UTF-8 bytes with tabs and line breaks allowed. Shell syntax and
leading dashes remain literal input. The host supplies stdin and a fixed argv.

A host receipt echoes the five common fields. Successful operations also
include `agent`, `start_id`, the physical `directory` and `state`.
A `working` receipt confirms dispatch. While the chat is visible, call
`inspect` with bounded backoff. Only `ready` with a verified `answer`
enables the next reply. The App checks the original host, Pair, Agent, start
and operation. Answers are capped at 32 KiB of UTF-8 or 48 KiB JSON-encoded,
with `truncated:true` when shortened. A `turn_failed` receipt means no
verified answer was produced. The caller can close that chat. A `closing`
receipt requires status checks until `closed`. Closing a settled chat
retires its continuation, retaining native history.

For an uncertain outcome keep the original operation ID and use only
`status`. Once recovered, a fresh authorized `inspect` can read the reply.
An interrupted claim may stay `unknown`. A definitive pre-dispatch refusal
is `failed` with a bounded `error` such as `target_unverified`,
`directory_unavailable`, `agent_unavailable`, `session_busy` or
`pair_unavailable`. A missing operation or conflict never permits automatic
resubmission.

## Execution and storage

The daemon runs one noninteractive native command per turn. A disconnected
controller does not cancel that worker. The host limits a turn to one hour
and the captured event stream to 16 MiB. At most eight active turns are
admitted per installation. Only the child PID and its kernel birth identity
can authorize an active close. Daemon shutdown cancels its workers. An
interrupted turn is never restarted implicitly.

| Agent | Turn and continuation |
| --- | --- |
| [Codex](https://developers.openai.com/codex/noninteractive) | `exec --json` and `resume` with the original thread UUID. Choose a trusted Git directory. |
| [Claude Code](https://code.claude.com/docs/en/headless) | `--print --output-format json` with the original `--resume` UUID on subsequent turns. |
| [OpenCode](https://opencode.ai/docs/cli/commands/) | `run --standalone --format json` and the exact `--session` ID. |
| [Pi](https://github.com/earendil-works/pi/blob/main/packages/coding-agent/docs/cli-integration.md) | `--print --mode json --no-tools` with the original `--session` UUID. Interactive tool-gate consent cannot grant unattended tool execution. |
| [Oh My Pi](compatibility.md#oh-my-pi) | `omp --print --mode json --no-extensions --no-tools` with a fresh `--session-id` on creation and the original `--resume` UUID on subsequent turns. |
| [Antigravity CLI](https://antigravity.google/docs/cli/headless/) | `agy --input-format stream-json --output-format stream-json --disable-slash-commands` with the exact `--conversation` UUID on later turns. The host writes one user message to stdin and checks the conversation ID and successful result. |

The Agent identifier is `antigravity`. Sign in with `agy` on the host first.
Use the [workspace](agent-workspace-v1.md) for interactive ACP permissions.
The optional Stop hook for terminal sessions supplies no v1 close or native
reply authorization.

Only verified assistant text reaches the controller. The private mode-0600
journal stores operation digests, account binding, provider ID, workspace
identity, answer and status. It excludes prompt text, raw event streams,
stderr and tool arguments. It holds up to 1024 entries and 16 MiB. Finished
records are eligible for collection after seven days. Agent-owned transcripts
follow the provider's own retention. The Worker receives ciphertext and
routing metadata. No new background push or terminal indexing is required.
