# Security and privacy

Each installation has a random local ID. Each paired phone has an independent
32-byte sending credential and AES-256 key. Credentials and keys are local mode
0600 files in a mode 0700 directory. The API stores credential hashes and cannot
decrypt target locators or message summaries. The CLI does not contain global service secrets.

The [MIT license](../LICENSE) permits building, modifying and distributing the CLI.
The official hosted service checks each caller’s scoped credential and current grant.
Self-built CLIs use the same Pair credentials and host-side consent as release binaries.
Instance verification belongs to the app's hosted registration and sensitive management
actions. A CLI installation, MIT license or purchase receipt alone grants no hosted or
remote execution rights.

Keep product catalogs and purchase verification in the app and hosted service.
Keep service signing keys on the server. The CLI and Runtime enforce
local consent, process and target identity, Pair scope and message integrity.
The [publication check](validation.md#check-staged-files-and-commits) flags
common signs of service code entering the host build.

A user can submit a [QuickCommand job](quick-command-job-v1.md) via
authenticated SSH or a separately authorized [Runtime submission](runtime-business-v1.md#foreground-and-background-quickcommand-execution).
Each grant (`quick.execute/v1` or `quick.submit/v2`)
permits arbitrary command execution under the installation account, including
access to its files and processes. A result grant alone permits no submission.
The foreground lease limits tracking time after disconnection. An account
allowed to run arbitrary code can independently launch other processes.

SSH workers inherit the trusted session's directory and environment.
Runtime [protocol 3](quick-command-job-v1.md#submit-protocol-3) can
sample exported login paths and selected tool settings locally, use a
requested working directory and apply non-secret variables. The probe
runs account startup scripts, which can have side effects. Pair and grant
checks precede sampling and run again before executing the command.
The CLI keeps its own credentials, control pipes and service environment
isolated from the shell. Commands run without a PTY or interactive input.

The worker retains a 4 KiB combined stdout/stderr tail. Protocol 3 also
supports [paged output](quick-command-result-v1.md#output-pages) via an
independent authenticated local socket and a bounded encrypted terminal
archive. Commands, job keys, login values and output stay out of logs.
Neither command text nor job keys enter the outbox or a plaintext remote
spool. The request digest binds the key and execution settings to the job.
Completion push requires its own Pair
and policy grant. UID-level access to the target account retains normal authority
over its own processes and files.

A [QuickCommand result receipt](quick-command-result-v1.md) uses an independent
per-job key. The SSH reader returns at most one authenticated-encryption envelope
bound to the original installation, job, command and request digest. It reads
an existing private receipt without writing a result key or extending its expiry.
The optional encrypted completion notification carries a bounded display name.
The App authenticates the event against its original Pair and job binding,
including when multiple configurations have the same display name.

The worker can serve a [running output sample](quick-command-result-v1.md#running-output-samples)
on a mode-0600 Unix socket inside a private mode-0700 directory. Both ends
check the peer UID. The Runtime also verifies the original worker PID and
process birth identity. The socket accepts no commands and returns only a
bounded sample sealed with the job key and a separate AAD purpose. The worker
closes the socket on completion. Collection of a dead job can also remove a
stale socket. Only encrypted replies enter the normal Runtime replay journal.

Notification envelopes expose routing metadata (opaque IDs, event kind, expiry
and ciphertext length) to the API and APNs. The encrypted payload travels with
that metadata. Encryption does not hide timing, kind, or traffic volume. Server,
username and terminal coordinates remain in the encrypted/local parts. Native
Agent payloads may include responses, prompts, tool arguments and transcript
paths; ordinary observations decode explicit lifecycle fields. Completion extracts
only the current attributed assistant text, cleans it to at most 120 Unicode
scalars / 512 UTF-8 bytes, and encrypts that bounded excerpt end to end. The
[original reply](#local-historical-message-bodies) can be retained locally for
a separate authenticated read over an authorized, end-to-end encrypted
Runtime connection or trusted SSH. Completion does not collect full conversations, user prompts, reasoning, raw tool output or
terminal screens. Codex attribution may read only the canonical first session
metadata record under the resolved Codex home; it never reads subsequent
conversation records or opens an arbitrary hook transcript path. This bounded
read-only source header is distinct from conversation collection.

The opt-in [v2 approval bridge](protocol-v2.md) keeps a bounded snapshot of
the full native request locally for the short-lived waiter. With native
permission, an explicit inspection can retrieve the details over an
[authorized, end-to-end encrypted Runtime connection](runtime-business-v1.md#notification-source-and-human-decisions)
or trusted SSH. The relay cannot read the snapshot. The notification payload
and APNs omit the full request. Terminal request transitions scrub it.
If the process is killed, the next local approval cleanup scrubs expired
snapshots. There is no guaranteed background cleanup.

For a default Codex completion with no verified pane, the paired CLI checks the
private Unix endpoint, kernel peer UID/PID, immediate callback parent and
process birth. It reads canonical root metadata and asks that runtime for exact
main thread metadata and the newest turn with items disabled. The private
record stores its home, endpoint and process identity; no navigation locator
or write grant is inferred. A separate append lease can authorize one literal message for the original thread. Later user turns can run before that message.

The native Codex notify interface itself puts its JSON input in argv. The CLI
cannot change that upstream contract and preserves it when composing a user's
existing notifier. Mobterm pairing secrets never use argv or environment variables.

QuickCommand completion metadata uses a separate v3 authenticated domain. Both
QC generations and the original Pair and event are bound to the ciphertext.
That ciphertext contains the original job identity, command display name and
terminal state. The result key, command text, stdout and stderr stay outside
the notification protocol. See the [wire contract](notification-v3.md).

Setup and target verification run over an independently authenticated, non-PTY
SSH channel. They never write to a foreground terminal. The CLI protects private state and credential-bearing adapter files with restrictive permissions. User Agent settings are inspected as bounded regular files, including through configured file and directory aliases. Existing mode, ownership and group-write access alone do not identify a configuration conflict.

A configuration edit locks the physical target, verifies the recorded content and file identity, and opens the original for writing before publishing a replacement. It preserves supported permissions, owner, group, ACLs and extended attributes. If the filesystem cannot preserve them, the target changes during verification, or replacement would break a hard link, the CLI leaves that file in place and reports the local maintenance failure. New files use restrictive permissions. The locks coordinate Mobterm writers. Other editors do not participate in those locks.

The account controls access to its Agent configuration and user service directories.
The CLI uses the account’s actual access and leaves directory permissions unchanged.
Anyone able to replace entries there may change the hooks or services the account runs.
Keep write access limited to people you trust.

No global service credential can authorize a command. The service cannot invoke
this CLI or read SSH keys. Notifications do not grant host trust, bypass an
authentication prompt, grant input permission or take over a Herdr controller.
The phone rechecks its local pair and connection binding before opening a target.

Hook errors are quiet on stdout, sanitized on stderr, and return zero. An existing
Codex notifier is invoked with its original argv/input and its own output/exit
status preserved. The [current command-budget reference](cli-reference.md#notification-api-request-deadlines)
covers network, local discovery, observation, approval, interaction and upgrade
commands; local-only commands do not all share a ten-second limit. Shorter parent
deadlines and cancellation win. A disabled permission Hook durably records its
observation and may launch the bounded `activity dispatch` child without waiting
for HTTP: 12 seconds total, including at most 5 seconds of network draining.
It has no listener, scheduled idle wakeup or recursive child creation. Installed
Agent-managed Hook timeouts may cancel a CLI earlier; upgrading the binary does
not change installed Agent configuration or adapter deadlines.
Completion, test and explicit flush commands allow at most two POST attempts per
event within the command budget, sharing that limit across fresh sending and
recovery. Jittered backoff respects Retry-After and cancellation and waits outside
store locks. Short observation callers remain single-attempt. Later events or
explicit flush can recover up to 32 due deliveries, with at most four requests at once.
A running Runtime can retry locally admitted Agent events for active Pairs
in its installation and API origin. Each request rechecks the current Pair,
Runtime epoch and stop state. It uses the original notification sender
credential and native eligibility checks. It never invokes a remote
management operation, executes a command or resubmits a reply or decision.
A delivery reserves at most 12 POST attempts across calls. Durable owner leases
and exact-envelope reuse protect concurrent hook/flush operations. Per-event
service handoff ends local POST recovery; receipt refresh only performs GETs. Interactive test/status expose failures instead of
reporting a phone receipt. The original user notifier remains under the user's
own timeout/exit semantics.

Pairing classifies typed network timeouts and response-body cancellation/timeouts
using the existing fixed `timeout`/`cancelled` codes, with cancellation first.
Underlying causes are kept only internally: displayed response-read errors remain
`invalid API response`, and transport errors remain `API unavailable`. Raw error
text, URLs, credentials and response bodies are never added to failure metadata.
Ordinary body-read errors, invalid JSON and oversized responses keep their previous
safe behavior; they are not relabeled as connection failures.

Failed API requests emit allowlisted network diagnostics to stderr; setting
`MOBTERM_NETWORK_DIAGNOSTICS=1` includes successful requests. Only fixed method,
phase/outcome, timings, connection reuse, protocol, HTTP status and a strictly
validated UUID request ID are emitted. No URLs, addresses, credentials, hook
payloads, arbitrary headers or raw server/network errors are retained. There is
no CLI diagnostic file and no change to stdout JSON. HTTP error responses retain
status and Retry-After even when their body is unreadable, using a fixed fallback
code instead of response content.

New tmux occupant proofs hash OS boot identity, pane PID and exact kernel process
birth. On FreeBSD this uses the kernel's random `kern.boot_id` and the start time
relative to boot, so adjusting the wall clock preserves the identity of a live
process. No command line, environment or terminal content is collected. Resolve is
restricted to the original tmux session, or Herdr namespace/socket incarnation.
Missing/ambiguous/replaced identity never falls back to names or guessed panes.
Optional Agent metadata stays inside authenticated ciphertext and outside target
identity comparisons. Existing public envelope/AAD and credential separation
remain unchanged. Local retired-pair summaries contain only digests, status and
time, and never sending tokens or encryption keys.

V2 state indexes additionally expose an opaque random Pair-scoped stream ID and
monotonic revision. Finite encrypted state/reminder retention and per-device
read/badge bookkeeping are described in protocol-v2. SSH approval actions require
a purpose-separated HKDF/HMAC proof, the exact full-operation digest, live waiter,
strong target and current Pair eligibility at submission and consumption. This
does not isolate an attacker already controlling the same SSH account or make
cloud revocation and native consumption atomic. A submitted decision is not proof
of successful native execution. The approval wire covers Codex and Claude. Other native prompts require their own interaction grants. Neither approval nor
release writes keys into a terminal.

## API endpoint trust

The official Production and Sandbox origins have separate embedded Ed25519
public keys. The CLI accepts a signed `GET /v1/endpoints` response only
for the original environment. It checks the primary, hostname namespace,
revision, issuance and expiry. The exact signed input is the UTF-8 encoding
of `mobterm-endpoints-v1`, the environment, decimal revision, decimal Unix
issuance and expiry seconds, then each host in order, separated by LF with
no trailing newline. The signature is unpadded base64url. The primary must
be first. Each additional name is a single `api-REGION` label under
`mobterm.app` in Production or `api-sandbox-REGION` in Sandbox. The first
region segment `sandbox` is reserved in Production.

The list and `/v1/endpoints/probe` use anonymous HTTPS. WebSocket probes
use `wss://HOST/runtime/v1/connect/probe` on the Runtime connector path.
These checks use port 443 and carry no Pair, installation or device identifier.
The destination can see the host's source address. No redirect is followed.
Until the CLI verifies a list, only the primary can receive business traffic.
If a refresh fails, the last valid list remains usable until expiry. Expiry
restores the primary and retains the signed revision floor.

The private configuration directory holds
`api-endpoints-production-v1.json` and `api-endpoints-sandbox-v1.json`
as needed. Each 0600 file contains the signed list, conditional tag,
preference, current route and aggregate observations. It contains no
credentials, request bodies, local addresses or network identifiers.
Local writers lock and atomically replace it. A concurrent stale result
cannot restore a withdrawn host or overwrite a newer manual selection.

A selected proxy terminates TLS and can see request metadata and bearer
headers. Treat it as part of the API trust boundary. The Pair and Runtime
continue signing and verifying the original origin. End-to-end encryption
of notification and business payloads is unchanged. A transport failure
never authorizes repeating an uncertain action on another endpoint.

## Remote interaction decisions

Interaction wire v1 uses a separate HKDF/HMAC purpose domain and length-prefixed
fields, binding the exact request and answer bytes, pairing, kind/action,
revision, generation, expiry and decision ID. It never accepts an App-selected
native endpoint or command. Requests are globally unique per native continuation
on the host; separate phones compete on the same durable CAS.

`dispatching` is persisted before native I/O. An uncertain delivery cannot be
retried, released or reopened as pending. The policy is rechecked immediately
before dispatch, but cannot be an atomic transaction with the remote Agent;
revocation cannot recall an already delivered decision. Native completion and
actual tool execution remain separate evidence. The private store strips full
request/answer content after settlement and retains minimal anti-replay records
until the native runtime has exited and the replay window has elapsed.

Questions, schemas and labels are untrusted display data. Unsupported constraints,
ambiguous Claude question text/labels and unsafe numeric precision fail closed.
No URL is fetched automatically. Pi's opt-in gate is an additional extension gate;
allow returns control to the host's remaining trusted extensions rather than
bypassing them. OpenCode native deny affects the session's pending permission
batch. It requires the explicit scope in the native interaction.
See [the protocol and bounded lifecycle](interaction-v1.md).

## Message summaries and preview consent

A summary is an Agent output excerpt, not MobTerm's verification of claims such
as “tests passed”. Authenticated event/state enums determine status: completion
means this response ended, not that the overall task succeeded. Summaries do not
participate in occurrence/event IDs, Locator hashes, SSH targets, approval or
interaction digests, policy, or request selection. The existing candidate and frozen event excerpt remain bounded. Full replies are
separate private files; outbox metadata retains only the local archive reference,
size, content digest and exact envelope binding; logs and additional APNs/userInfo/spool fields contain
no plaintext summary. Same-event re-entry and retries reuse the original envelope.

App records show the original authenticated event's excerpt independently of
later run snapshots. Some requests include an encrypted
[question excerpt](protocol-v2.md#question-excerpts) under the same bounds.
The current App defaults to showing message excerpts, preserves an explicit
choice and follows system preview settings. Agent and connection-name
visibility have separate controls. A locked extension can show permitted
excerpts after first unlock without adding Agent, tool or connection names. The extension also checks the current pair,
installation, keys, validity, system previews and publication revision. Turning
summary preview off retracts delivered detailed notifications which actually
contained a summary, respecting revision races; it does not delete App history,
unread records, generic reminders or change remote notification/action grants.
System lock-screen policy retains final control over subsequent presentation.

## Local historical message bodies

An attributed original reply stays on the CLI installation in a private 0700
directory and 0600 file. The notification envelope and APNs omit the full text. The local bounds are 512 KiB of UTF-8 per reply, 500 files and 64 MiB
of reply bytes across the installation, including unpublished candidates.
The original creation time limits reads to seven days. Related writes and
explicit outbox maintenance prune expired entries and then evict oldest
entries (filename tie-break). Idle machines can retain expired files until
maintenance. Pair retirement removes its candidates/files and denies future
reads even if physical cleanup fails. Installation replacement fences the old
identity.

The SSH read command opens the existing lock and files only. It does not
initialize, prune, contact the API or update a run, terminal, request or
read receipt. This path enforces locally known revocations, so cloud-only
changes take effect when either endpoint learns of them. An encrypted
[Runtime read](runtime-business-v1.md#read-a-selected-notification-body)
requires a current grant for each page.
A historical read does not grant an approval, answer or navigation right.

## Latest-source ordinary replies

Ordinary replies require an activation bound to this Pair and the current
cloud policy generation. On a legacy Pair the user enables each action.
A [unified Pair](remote-access-v1.md) coordinates the standard scopes from
one explicit consent. Only the verified source holding the associated
activation token can receive a reply. Only the verified current live native adapter receives
the decision through the bounded helper. New work requires the Agent’s
[full integration minimum](compatibility.md). OpenCode attests both the TUI and
the serving process. Source identity, terminal liveness, grants and receipt
queries retain their own checks. The adapter never sends reply text to an argv, shell, PTY, terminal
clipboard, notification service or APNs. A matching durable receipt can
advance evidence after delivery uncertainty; losing the result cannot create
another dispatch. See [reply wire v1](reply-v1.md).

A Codex completion produced by a shared daemon may have trustworthy thread and turn provenance but no current terminal binding. The paired host checks the callback parent, peer and birth, exact user thread, main-session metadata and completed turn before admitting that form. The stable event key covers the installation, canonical configuration entry, thread and completed turn across Pair copies. The host freezes the original daemon incarnation and binds each sealed envelope to the slot before delivery. Its private record survives outbox cleanup. For an authorized append over SSH or `agent.append/v2`, the host reconnects only to that endpoint, checks the kernel peer UID, PID and birth, Codex process image and returned home, and acquires a current scoped grant. A matching native ACK or an unresolved dispatch survives disable and daemon exit. See [reply wire v2](reply-v2.md).


A shared-daemon Codex question is scoped to the original installation and
native call. The helper verifies the live Hook image, launch session and
daemon peer before the Hook exits. An inherited terminal environment grants
no authority. The host compares the transcript path from native metadata
without opening it. Blocking reminders require a current native wait and
never authorize input. Only an accepted async request may enter the
[existing gated follow-up path](native-interactions.md#original-tui-paths)
on the original socket. A decoder registration grants neither remote access
nor permission to send. The hint contains no request text. Only a short first question can travel in the separate encrypted preview field. Answers never enter the preview.
A push already handed off cannot be withdrawn by the host.

## Navigation on a visible notice

A signed `reply latest` request names one Pair, event and envelope digest.
Trusted SSH and [`notification.source/v1`](runtime-business-v1.md#notification-source-and-human-decisions)
both require evidence for the original source. Only its live native owner, verified as the foreground process-group leader, can return the current strong locator. A four-second nonce in the private store is addressed to the unique registered PID for the original session and physical storage. A real child of that process must sample the native session, verify pane ancestry and controlling session, then confirm the same session after the sample. The requester checks the owner birth, foreground process group, Pair-scoped logical session and visible head again. The receipt is valid for at most five seconds. The marker contains no message body or reply decision. A changed logical session, stale or ambiguous host, mismatched physical storage, expired challenge or ambiguous default Codex session leaves navigation unavailable.


Managed adapter revision 6 installs a private per-Agent random credential in its owned asset and local ownership record. Session activation registers through a direct child of the live host. The CLI verifies the installation, credential, owned asset fingerprints, configuration namespace and kernel process birth. Local host state and credentials stay on the paired machine. The trust boundary includes that machine’s user account and installed Agent plugins. A caller that only knows the session ID, storage path and turn cannot register. File metadata identifies the storage without reading the transcript or database. A fresh navigation challenge verifies the current session on both sides of strong terminal sampling. Reply rebind additionally requires the current completed turn, fresh policy, an unclaimed source and a one-time wake marker.

## Release source verification

The installer on `main` installs a stable release binary. Its own verification
logic and the logic compiled into that binary can differ. For example,
[v0.1.22](https://github.com/mobterm/mobterm-cli/releases/tag/v0.1.22)
checks the release tag, repository download URLs, archive checksum and
executable platform during upgrade. Repository-ID lookup and asset-ID
downloads were added after that tag.

In the current source tree, the installer and `upgrade` resolve the repository
name over the GitHub REST API and check repository ID `1416491919`. A transfer or rename can resolve
through an HTTPS redirect on `api.github.com`. If the old name belongs to a
different repository, verification fails. The clients check the current name
again after reading the Release. With no version specified, both use the
latest Release endpoint. The upgrader requires a stable `vX.Y.Z` tag,
rejects drafts and prereleases, and takes the tag and asset IDs from the
same response. A specified tag must match exactly. Both the installer and the CLI require all seven platform archives in the
[target list](../internal/cli/targets.json) and `checksums.txt`. They verify
the selected package metadata before replacement.
Each selected asset must have its own ID and
an API URL belonging to that repository. Binary redirects are limited to five
hops among `api.github.com`, `github.com`, `release-assets.githubusercontent.com`
and `objects.githubusercontent.com` over HTTPS.

The archive must match the selected Release’s unique checksum record. When
GitHub supplies SHA-256 digests, the clients also verify the downloaded archive
and checksum file against them. These checks trust the GitHub repository and
its authorized publishers. A mutable Release can retain its ID while its tag
or assets change. There is no independent package signature.

The installer checks archive entries, available build metadata and executable
platform before staging. Linux and FreeBSD use distinct ELF OS ABI values.
ARMv7 requires 32-bit ARM EABI5 and the Go ARM level in the image.
These checks catch accidental mismatches. They do not authenticate the publisher.
The installer verifies physical directory aliases and rejects symlink or non-regular
executable destinations. The user chooses the permissions on the executable
directory and its ancestors. Anyone able to replace entries on that path
may change what runs under the account. Installation, upgrade and uninstall
use the account's actual access to the executable and installation records.
The installer creates private records by default. Keep their directory
writable only by people you trust to change the installation. Runtime
registrations and credentials have separate access requirements.
FreeBSD uses native ACLs for the runtime registry and an inherited directory
lock that the verified image converts to shared mode during admission. A failure before atomic replacement
preserves the existing file and mode. Once replacement succeeds, cleanup or
output failure cannot roll it back.

On failure or a caught HUP, INT or TERM, the installer attempts to clean up
its downloads and staged file. It removes only newly created installation
directories that remain empty, preserving existing directories and modes.
Check cleanup warnings after interruption. SIGKILL, power loss and concurrent
changes to installation paths can leave files requiring manual inspection.
Read back the installed version before retrying and leave unfamiliar files alone.

A caller can pass the installer `--version vX.Y.Z --expected-release-id ID`
to bind installation to a previously selected tag and Release. Pass
`--expected-platform OS/ARCH` to reject a change from the confirmed remote
platform before fetching the release. An optional
`--request-id UUID` correlates a handled failure with the caller’s operation.
On such failures, stderr includes one machine-readable line:

```text
MOBTERM_CLI_INSTALL_ERROR_V1 <request-id> <phase> <code>
```

The phases are `before_replace`, `unknown` and `after_replace` for runtime setup or rollback. The installer switches to
`unknown` immediately before attempting the atomic replacement. Codes are
`source_mismatch`, `release_unavailable`, `network`, `rate_limited`, `integrity`,
`unsupported`, `armv7_vfp`, `target_changed`, `dependency`, `storage`, `administrator_required`,
`runtime_start` and `metadata`. A complete preflight denial from the verified
manager with the original image still in place can report `before_replace`
and `administrator_required` even after entering runtime coordination.
A verified restoration of the original executable and service reports
`after_replace runtime_rolled_back`. Recheck runtime status since its epoch
has changed. An interrupted or unverified recovery remains `unknown`.
`armv7_vfp` means the installer could not verify ARMv7 floating-point support.
A caller should only
use a matching, unique mark from a complete, normally failed invocation of
its trusted installer. Missing or contradictory output, a signal or a lost
connection requires a fresh read-only check. On success, read back the reported
absolute executable path and verify its version and platform.

## Optional runtime presence

A supported [installation](install.md) or trusted local start can launch
one same-account, unprivileged process for each installation, private
configuration identity and HTTPS origin. Starting it grants no Pair access. The
process takes a lifetime file lock, detaches from the SSH session and serves
status on a private Unix socket. Both ends verify the peer UID. The
caller matches the socket peer PID, process birth identity, runtime ID and
epoch. If the kernel reports a disconnect while reading peer credentials,
the caller discards that socket and its data and tries one fresh connection.
The new connection requires all the same checks. Stop persists the intent
before waking the server and waits for its
lifetime lock to be released. Optional crash recovery binds the OS job to a
private single-use service identity for this scope; each admitted incarnation
revalidates durable intent and obtains a fresh epoch. An explicit manager stop
checks the session job, registered process birth, effective UID and executable
image before removing a live service. The Linux unit uses `KillMode=process`;
the macOS job uses `AbandonProcessGroup` to protect other process-group members.
An unverifiable or edited service is reported for recovery. Network outage
does not trigger process replacement. Recovery does not replay operations or
grant any additional capability.

The [Agent workspace](agent-workspace-v1.md) grants a confirmed Pair access
to the host account's discovered Agent conversations, including pre-existing
history, project files, supported local previews and native decisions.
Grant access only to devices trusted for that account. The daemon checks
an active Pair and the independent workspace grant on each transport.
Disabling notifications leaves the grant in place. Revoke the Pair or
stop the daemon to withdraw access. A running native turn may already have
submitted work. Queued turns require a fresh grant before dispatch.

This grant also permits [targeted task controls](agent-workspace-v1.md#individual-tasks-and-tmux-interruption).
The daemon can stop a verified Codex child turn or an individual background
command. A separate, explicit terminal interrupt may send one Escape to an
exactly verified foreground Agent in tmux. Terminal navigation, text from
tool results and manually selected panes cannot direct these operations.

An explicit [pause or stop with retention](agent-workspace-v1.md#mid-turn-input-and-the-managed-queue)
seals unsent messages with a separate key derived from the originating
Pair. The host index contains no reusable authorization for those messages.
Only the original Pair can inspect, edit or release the held queue.
The daemon never dispatches it automatically after restart.

A [native history action](agent-workspace-v1.md#native-history-and-checkpoint-recovery)
creates a separate Codex thread at a verified turn boundary. Only an
explicit edited retry submits a prompt. The optional Git checkpoint stores
an existing commit ID locally and restores tracked content only to a new
detached worktree. The host never resets the original checkout or deletes a
partially created destination after an uncertain outcome.

An enrolled device can request a [session reference](agent-workspace-v1.md#session-references)
for one workspace conversation. Its provider ID and conversation excerpts
travel inside the authenticated SSH channel or encrypted Runtime receipt.
Native transcript paths and physical storage bindings stay on the host.
Copying a reference to a clipboard or sharing an excerpt with another
provider can disclose information outside that channel.

A [live history subscription](agent-workspace-v1.md#live-history) exposes
the original request ID, routing metadata, update timing and frame sizes to
the relay. The session ID, messages and watermarks stay encrypted. A live
lease can deliver pending changes briefly after a phone closes the view.
The phone discards unsubscribed frames. The daemon drops leases on connection
loss, explicit stop, changed run or binding and expires them within 90 seconds.
Approval targets and action results still require authenticated reads.

While a workspace grant is active, the daemon can query local Agent status
and inspect bounded portions of matching session records to validate
[external events](agent-workspace-providers.md#notifications-for-manually-started-sessions).
The notification contains a Pair-specific session digest and state. It
excludes native session IDs, transcript text, credentials and terminal
targets. Correlation records store only digests, expiry and source flags.
The daemon checks the workspace grant, mute, integration preference and
notification policy on delivery. No observer can submit a decision.

The private `agent-workspace-v1` directory stores session metadata, managed
messages, recent external context for active turns, operation receipts,
uploaded files and media. The directory uses owner-only permissions.
This content can be sensitive. An archive or close operation preserves
history. Explicit data purge includes these records. A fork or handoff
intentionally shares a bounded excerpt with the selected provider.

[Managed conversations](agent-session-v2.md) use a separate, explicitly
confirmed encrypted relay grant. The SSH fallback requires authenticated
local IPC. The host verifies the Pair, policy, workspace and current turn,
owns the launch arguments and passes the message through stdin. Legacy
interactive launches still use private tmux. [Foreground close](agent-session-v1.md)
requires the verified original process and never stops a shared Agent server.

On Linux with systemd, local installation first checks for user boot
startup under the existing linger policy. A positive check requires a
reachable user manager and a persistent unit path in its search list.
The CLI never changes linger. Search results can only select the account's
XDG directory, the default configuration directory or a persistent
configuration under its home with both regular and control paths in the
manager search list. Existing services can reuse their verified XDG
directory across SSH sessions. When system registration is needed, local
installation checks noninteractive sudo and
the [permissions for each command](https://man7.org/linux/man-pages/man8/sudo.8.html)
before switching to system management. If these checks fail, a new
installation uses user-level startup. An existing or pending system
registration stays under administrator control. Authorized registration
uses sudo to publish a root-owned unit, reload the system manager and
enable the exact service. A fixed shell script receives the unit through stdin, stages it in
the system unit directory and refuses to replace any existing path. The
unit specifies the non-root installation UID. Its environment and executable
path are visible to local users. Pair credentials and the connector remain
in the private store. Registration checks the unit's owner and digest,
enabled state and manager PID against the authenticated local process.
Framed daemon commands cannot request this privileged registration.

For [system service upgrades](install.md#system-service-upgrades), the
installer may select the verified Linux candidate as coordinator before
running any update command. It pins its open descriptor and checks the
candidate digest. The candidate checks its own version, staged executable,
installed image and trusted manager record. Local and online upgrades preflight
noninteractive sudo for the exact stop and start commands before draining
any runtime. Only the system manager runs those commands with privileges.
The CLI remains unprivileged. It preserves the root-owned unit, account
and enablement, then verifies the new process and service registration.
The Linux filesystem must support atomic name exchange for this path.
Recovery checks both file identities and digests before restoring an old
image. For an online upgrade the host requires a confirmed upgrade grant,
one [configuration and managing origin in use](runtime-business-v1.md#managed-upgrades)
and one running system unit. It
checks the effective service account, unit definition and termination policy.
Only the two fixed systemctl operations use the host's existing `sudo -n`
authorization. The request cannot select a command, unit or password.
Each service change requires its own authorization. A lifecycle grant
can stop or restart a verified Linux system service, disable supervision
or restore the retained unit while the daemon is running. The host binds
the original account, configuration, executable, service definition,
effective manager settings and process registration. Only a confirmed
uninstall plan covering the unit may remove its root-owned file. It checks
permission for `disable --now`, unlinking that exact path and reloading systemd
before admission is fenced. Registering a new unit remains a host action.

The CLI resolves user service directory aliases to physical paths before
publishing a launch agent, systemd unit or enablement link. It verifies the
current route against the saved path before cleanup. A different destination
or edited definition requires review.

Runtime records bind the installation ID, private store and installation file
identities, account and a local machine digest. Timestamp changes alone leave
the binding intact. The CLI uses the system machine identifier locally and
falls back to the hostname on systems without one. Neither the identifier nor
its digest enters the wire protocol. A missing binding cannot establish ownership and is never filled in automatically.

If a restored record has the same installation ID but its ownership cannot be
verified, direct SSH and local `daemon status` report `runtime_identity_changed`.
An explicit `daemon stop` can persist a stop for that record. It leaves manager
jobs for verified cleanup and does not transfer the old connector or grants.
Managed requests and launches still require a matching binding.

A presence grant for an active Pair permits an authenticated outbound WSS
connection. Redirects and compression are disabled. The CLI accepts a fixed JSON
challenge schema up to 4096 bytes. The relay caps a proof challenge at
2048 bytes. The signed response
contains identity, freshness and process generation. Local Pair keys,
activation state and the current epoch are checked for each proof. A
bounded nonce cache covers the current epoch and survives reconnects within
it. The relay cannot sign a receipt. Read the [presence contract](runtime-presence-v1.md).

Negotiated [change hints](runtime-presence-v1.md#optional-change-hints)
expose the Pair ID, grant generation, topic and timing to the relay. A recent
authorized read limits the lifetime and scope of local observation. The host
checks the current Pair, key binding, capability, grant generation and
Runtime incarnation before sending. Each subsequent read repeats the ordinary
authorization checks. A hint carries no authority to inspect or execute.

A confirmed lifecycle or eligible status grant allows the daemon to
publish [encrypted status snapshots](runtime-business-v1.md#proactive-runtime-snapshots)
without a recent read. This happens on compatible connections even when
the App is closed. The relay can observe routing identity, generations,
operation class, timing and size. It holds the latest encrypted report per
Pair for at most five minutes. Version, executable path, capabilities and
service details stay inside the Pair envelope. Only lifecycle grants can
receive installation details. A status-only report exposes only the
running version to the authorized App. Reports cannot authorize
a lifecycle action or serve as completion receipts.

The running daemon [checks Pair retirement](runtime-presence-v1.md#pair-retirement)
using the original sender credential over HTTPS. A relay disconnect or
refusal only schedules a check. A terminal response must identify both
the original Pair and installation. Pair retirement and Runtime enrollment
use the same store lock. Enrollment
rechecks the active Pair at commit. A durable retirement marker prevents a
late claim or enrollment from reactivating the Pair. A missing Pair alone
cannot authorize automatic cleanup of an older grant. See
[Pair recovery](protocol-v1.md#ssh-diagnostics-and-recovery).
The installation retains its connector identity after the last Pair is
removed. The [credential check](runtime-presence-v1.md#connector-rotation-recovery)
can confirm a completed rotation in that state. It grants no connection,
business operation or new rotation.

Explicit per-Pair grants select the permitted [business wire v1](runtime-business-v1.md)
operations. The host can return status and inventory, handle authorized Agent
and notification requests, manage integrations and service state, list workspaces
and recover existing jobs. Runtime enrollment does not authorize new shell
commands or increases in host permissions. Only an explicit
[upgrade grant](runtime-business-v1.md#managed-upgrades) permits a verified
update of an eligible installation. It accepts a newer stable release tag
and its official numeric ID. The host chooses the repository, platform
archive and installation path. The verified release takes over under
the same installation locks. Its one-use input arrives over stdin and
must match the original operation and both executable digests. The new
CLI verifies the original account, installation and grants again before
replacement. It retains the original binary for rollback until service
verification ends. For a Linux system
service the old executable keeps its file identity in a private staging
directory. Online success requires a verified relay reconnection.
The authenticated running process advertises its supported operations through
a versioned local status exchange before a new business grant is accepted.
Requests and receipts use independent HKDF/AES-GCM domains; business plaintext
never enters relay storage or logs. Native source, lease, Agent grant and activation
checks remain shared with trusted SSH. A persisted transport digest prevents a
second handler invocation, and the original source store arbitrates all transports.
Before a new native claim, the host rechecks cloud consent and then local stop,
epoch and grant under the same lock as the source claim. For an uncertain native
Decision, query the original outcome. Cloud revocation and native consumption
are separate transactions.

A [native access grant](runtime-business-v1.md#native-access) permits
inspection and restriction. Expanding the scope requires trusted SSH.
[Existing job recovery](runtime-business-v1.md#existing-quickcommand-jobs)
binds the original identity and result key inside an encrypted request.
The host checks the key digest and any original Pair binding. Submitting a
new command requires trusted host access.

A separately granted `runtime.status/v1` accepts only a versioned, parameterless
request for the running daemon's state and binary version. Its encrypted receipt
uses a distinct key domain and binds the active Pair, installation, connector
and grant generations, run epoch, request and deadline. A missing receipt leaves
the current process state unknown. Existing presence and native reply grants
keep their original scopes.

The separate `notification.body/v1` grant allows a read of one selected
notification whose Pair key authenticates the native message request. Each page
requires current cloud authorization and rechecks the local grant and epoch
under the same lock used for Pair revocation and body eviction. Only bytes from
the matching event and envelope are included in the encrypted page receipt.
The original body expiry applies to every page.

For [paired delivery](runtime-business-v1.md#paired-notification-delivery),
each worker checks the Pair, generation and current cloud grant before
contacting the delivery API. A receipt refresh verifies the grant again
before updating local state. A confirmed POST handoff remains recorded
against its original event owner. The host authorizes the summary
separately and omits counts it cannot verify.

A Pair with `management.doctor/v1` can inspect the host and select an action
offered by Doctor for an existing managed integration. A repair must match
the host-derived target, plan digest and current ownership checks. The
logical claim binds the confirmed input to the original Pair and installation.
The host rechecks connector authority before entering the mutation lock, then
checks local grant, run epoch, stop intent and the expiry at the write.
Only inspection and the original operation query are appropriate after a
possible write whose receipt was lost.

### Local uninstall authority

The current account can uninstall locally or through trusted SSH. A running
host can also accept a confirmed standard uninstall under an explicit
`management.lifecycle/v1` grant. Shared configurations and purge require
trusted host access. A cloud retirement receipt proves route withdrawal.
Local cleanup requires separate evidence from the original host. The
read-only preview binds confirmation to the verified installation image,
registered configurations, runtime generations, hook ownership and mode.
The installer records a private image identity next to the managed executable.
A directory alias is resolved to a physical destination. Remote management and automatic replacement require a matching installer
record and image identity. A local upgrade, explicit installer adoption or
confirmed App replacement pins the current executable and previous record
for this operation. A manual install gains no purge rights. If an
Agent configuration cannot be safely cleaned up, a negotiated partial uninstall
retains the executable, credentials and ownership records needed by those hooks.
Status may expose its opaque installation generation as a same-host hint.
Destructive execution checks the full digest, paths, device, inode and
the installation ID of each configuration. A fresh standard preview may
include a restored copy of the selected store with that ID. Purge requires
the original registered directory identity.
The receipt carries diagnostic scope identifiers and steps, without Pair
credentials or business payloads. Standard preserves cloud and local pairing
responsibilities. Purge blocks on unresolved decisions, jobs or active pairs.
The local CLI cannot revoke other devices. Purge checks the filename, request
identity, native record and installation of each approval or interaction.
An uninstall that includes runtime route withdrawal sends a host-authenticated
request to each confirmed origin. It disables management bindings for that
runtime across its Pairs. Pair, notification and other installation
credentials keep their existing authority. The replacement connector stays
in the private local runtime record. Local and cloud uninstall receipts
contain no connector or controller credentials.
A verified cancellation of an unstarted operation invalidates older plan
digests under the same exclusive installation lock. Presence or absence of
the executable alone cannot resolve an interrupted action.
See [uninstall](install.md#uninstall).

### Notification source and human decisions

A `notification.source/v1` read joins the original notification evidence
to its Pair and installation before probing its exact terminal. The
`agent.interaction/v3` grant permits a human response to a named native
question or form. It preserves the original Agent policy, waiter, target,
expiry, answer schema, Decision identity and action-specific HMAC. The same
grant also permits Claude form acceptance and OpenCode
group denial. The host rechecks the original schema or affected set.
The grant also permits a single message to an accepted Codex
async question. It requires the original live waiter and its own native
permission. Synchronous Codex questions stay read-only. Native
tool execution approvals remain with the original Agent. The host records the selected Decision and its source fingerprint
under the same native CAS lock used by trusted SSH.
