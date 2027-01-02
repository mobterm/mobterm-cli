# Verifying mobterm-cli

Run these checks from the repository root. Install the Go toolchain pinned
in [go.mod](../go.mod), tmux, Python 3.12 (as `python3`) and Node.js 22.
The root [main.go](../main.go) starts the CLI. Command dispatch and Go tests live in
[internal/cli](../internal/cli/). The test fixtures provide their own
configuration, events and protocol peers.

```sh
git diff --check
test -z "$(gofmt -l .)"
go_timeout=10m
if [ "$(uname -sm)" = "Darwin x86_64" ]; then
  go_timeout=45m
fi
go vet ./...
MOBTERM_REQUIRE_TMUX=1 GORACE=atexit_sleep_ms=0 go test -race -timeout="$go_timeout" -count=1 ./...
go build -trimpath -o mobterm-cli .
./mobterm-cli version
./mobterm-cli --help
sh -n install.sh
python3 tests/install_test.py
```

## API endpoints

Run `go test -race -count=1 ./internal/cli -run '^TestEndpoint'`.
The fixtures use disposable signing keys, private stores and a local TLS
server for discovery, HTTPS checks and WebSockets. They cover origin
isolation, signed withdrawals, missed samples, primary preference, a
stalled direct connection, command output, a live connector change and
the single-attempt business transport.

## Terminal workspace directory

Run `MOBTERM_REQUIRE_TMUX=1 GORACE=atexit_sleep_ms=0 go test -race ./internal/cli -run '^Test(WorkspaceList|RuntimeWorkspaceList|LiveTmuxDirectory|RuntimeWatchNegotiatedTmuxWebSocket|WorkspaceCapabilitiesNoInitialization)' -count=1`.
The tests cover framed SSH input, parallel reads, partial results, timeouts,
cancellation, host bindings, grant checks, encrypted directory pages and
change watches. The tmux tests use isolated sockets and a local relay.

## Agent workspace

Run `go test -race ./internal/cli -run '^TestAgentWorkspace(ManagedClaudePreview|ManagedPreviewHistory|IncompleteDiscovery|PendingDiscovery|FullIndex)' -count=1`
to check project changes inside Claude transcripts, clipped previews,
multiple writes within one second, scoped discovery failures, repair and
admission of new conversations at the index limit.

Run `go test -race ./internal/cli -run '^TestWorkspaceHistory' -count=1`
to check message capabilities, incremental updates and preservation of the
original checkout. On Darwin, run the [pinned Codex fixture](agent-workspace-providers.md)
with `--mode history` to verify native forks, rewinds and edited retries.

Run `go test -race ./internal/cli -run '^Test(WorkspaceQueue|WorkspaceWriteRefusal|AgentWorkspaceIPCGreeting)' -count=1`
to check queue visibility across Pairs, pagination, preserving attachments
on edit, expiry, grant recovery and pause, overload receipts across IPC and
relay, simultaneous completion, a new daemon epoch and ACP cancellation
followed by a replacement turn. During a slow provider startup, check that
neither Pair sees the queued prompt in history until native submission.

Run `go test -race ./internal/cli -run '^TestRuntime(RelayWriter|Snapshot|Heartbeat|WorkspaceStream)' -count=1`
to check write priorities, bounded socket stalls, partial snapshot repair,
heartbeat timeouts and cursor preservation during backpressure.

On Darwin, run the [pinned Codex fixture](agent-workspace-providers.md)
with `--mode queue` to verify steering and interrupting the same running
turn and explicitly resuming a held prompt on the original thread.

Run `go test -race ./internal/cli -run '^TestWorkspaceTask' -count=1`
to check direct child selection, stale handles, duplicate requests and
individual background command termination against a scripted App Server.
On Darwin, run the [pinned Codex fixture](agent-workspace-providers.md)
with `--mode tasks` to verify a native child interrupt during a parent turn.

Run `MOBTERM_REQUIRE_TMUX=1 GORACE=atexit_sleep_ms=0 go test -race ./internal/cli -run '^Test(WorkspaceTerminal|TerminalInventory|TerminalResolution)' -count=1`
to verify terminal lookup with an isolated tmux socket and a synthetic
foreground TUI. It checks a single Escape key, refusal of synchronized
input, an inactive pane, replacement, a scoped shell
hint and lookup without prior notifications. Inventory and resolver checks
cover private and stale tmux sockets, empty, truncated and unreadable Herdr
directories, both grants, stopped and offline hosts, candidate ordering,
replacement, and the absence of private matching data in receipts.

For the real Codex path on Intel macOS, use Python 3.11+, the signed standalone
Codex 0.180.0 package, and either tmux 3.8b on PATH or the pinned Herdr 0.9.5
binary. Run from the repository root as a non-root user.

```sh
python3 -B scripts/test-terminal-manual.py tmux --codex "$CODEX_BINARY"
python3 -B scripts/test-terminal-manual.py herdr --codex "$CODEX_BINARY" --herdr "$HERDR_BINARY"
```

The harness opens two interactive shells in the same project on a private
named server, starts plain `codex` in each and verifies two loaded threads on
one daemon. For each thread it expects the `shared_daemon` reason and both
panes as manual choices, with stable IDs across reads.
A separate `codex --no-daemon` run must return an exact target. Synthetic
pairing begins only after the TUIs are running. The direct workspace handler,
encrypted Runtime handler and offline terminal resolver use test grants.
No integration, notification, production API, SSH transport or iPhone is
involved.

Each run has a disposable home, a copied package, file-only credential
storage and a loopback Responses model. The embedded TUI also runs under
Seatbelt. The shared daemon needs the system's setuid `ps` at startup and
uses the isolated environment from the [daemon fixture](../tests/codex_daemon_fixture.py).

Run `go test -race ./internal/cli -run '^TestRuntime(WorkspaceStream|Lanes|DirectoryCache)' -count=1`
to exercise targeted WebSocket updates over a local TLS connector,
concurrent directory and history streams, ambient sampling with and without
a stream, scoped history fallback, legacy hints, native prompt isolation,
stream recovery and replacement, revocation, restart, negotiated host
capacity, immediate bursts, transfer and control reservations, request
cancellation and directory snapshot isolation.

Run `go test ./internal/cli -run '^$' -bench '^BenchmarkWorkspaceDirectoryDelta$' -benchmem`
for a local two-Pair directory benchmark at 100, 500 and 2000 sessions.
Each iteration changes one conversation and projects both devices' updates.
The benchmark reports JSON bytes per Pair for a 60-row head and its delta,
plus elapsed time and allocations for both projections together. It excludes
provider discovery, disk reads, encryption and network transport.

Run `go test -race ./internal/cli -run '^Test(AgentWorkspace|WorkspaceProject|WorkspaceProvider|RuntimeBusinessRoutesAndJournalKinds)' -count=1`
to check session discovery, history paging, media transfers, confirmed
grants, multiple devices, native replies, pending decisions, streaming,
queue cancellation and cross-transport deduplication with local fixtures.
Session reference checks cover consent, action discovery, managed and
external prompts, a large Codex rollout, long Codex question responses,
missing Antigravity chunks, replacement of a bound transcript and omission
of private fields from ordinary reads. The stream tests exercise reference
picker pagination, search and isolation from active chat subscriptions.
The activity tests compare Pair-scoped routes and shared positions, including
same-second appends, history before list refresh, metadata changes, restarts
and omission of an optional reminder ID at the size limit.

Run `go test -race ./internal/cli -run '^TestExternal' -count=1` for the
daemon notification path. It covers a simulated CLI without hooks, a
loopback OpenCode server, duplicate delivery, multiple Pairs, mute, opt-out
and revocation. The [native Codex fixture](agent-workspace-providers.md)
also verifies observation on a shared socket while another client answers.

## Agent session lifecycle

Run `MOBTERM_REQUIRE_TMUX=1 GORACE=atexit_sleep_ms=0 go test -race ./internal/cli -run '^Test(AgentSession|Conversation)' -count=1`.
The fixture uses a private installation, temporary HOME, a loopback TLS
service, real tmux servers and synthetic Agent processes. It checks explicit
Runtime stops, working directories, replay, daemon restart, native target
changes and preservation of the user's shell. Managed turn tests cover
provider output, exact continuation, competing replies, recovery and a
close while the child is running. See the [isolated native conversation
checks](agent-conversation-validation.md) for local model fixtures.

## QuickCommand execution and recovery

Run `go test -race ./internal/cli -run '^Test(Quick|RuntimeQuick|RuntimeBusinessIndependentWireVector|RuntimeBusinessRoutesAndJournalKinds)' -count=1`.
The fixtures exercise temporary login profiles, local TLS and WSS, explicit
grants, cross-mode rejection, execution deduplication, live output, foreground
leases, large command bodies, page offsets and byte limits, metadata-only
lease renewals and watches, live tails, cross-record tails, stream masks,
archive tampering, required WSS sample negotiation, delivery limits and revocation.
The `TestRuntimeQuickStreamTailFollowCancel` fixture runs a real `tail -f`
against an isolated log. It checks two 96 KiB bursts, sample cadence and
frame limits, cancellation of the original follower, process exit and a
final archived read that includes output written after delivery stopped.
The synthetic login tests use Bash, Zsh, sh and dash when installed.

## Original job and interaction history recovery

Run `go test -race ./internal/cli -run 'TestInteractionStatusRebuildsDamagedExpiryCursor|TestQuickJobExpiredStatusAndCancelRequireOriginalTerminalRecord' -count=1`
to exercise two recovery paths. Named interaction status drives two bounded
maintenance turns after a malformed or unsupported cursor, erases expired
request and response content, and retains the original decision identity.
Quick job status and cancel exercise the structured expiry error and the
separate outcomes for missing, mismatched and unconfirmed records.

## Pair remote interaction consent

Run `go test -race ./internal/cli -run TestRemoteAccess -count=1` for signed
SSH frames against a local TLS service fixture. The tests cover legacy reads,
atomic activation, other-Pair isolation, operation replay, proof checks,
interrupted cleanup, offline deny and retirement. The [protocol](remote-access-v1.md)
describes the separate evidence needed for a live native action.

## Agent integration ownership

Run the focused ownership checks from the repository root:

```sh
go test -race ./internal/cli -run '^Test(IntegrationChoice|AllIntegrationSetup|ReplacedCLIReconcile|UpgradeSkipsIntegrationsInAutomation)' -count=1
go test -race ./internal/cli -run 'Test(HooksAfterManual|DiscoveryUsesParsedNotifier|CodexRepairKeepsNativeState|UninstallAfterManualHookRemoval|ManagedHookChangeKeepsOriginalReceipt)' -count=1
go test ./internal/cli -run 'Test(CodexOwnershipAfterFormatting|CodexTOMLUpgradePreservesSourceAndOrder|CodexHandlerExecutionScopeAndTrust|CodexJSONUpdatesOnlyOwnedGroup|ClaudeEquivalentEncodingKeepsUserBytes|CurrentAdapterPreservesPostInstallSettings|UninstallHookOwnershipAndCapturedRoot)$'
go test -race ./internal/cli -run 'Test(CodexMoved|OwnershipRecordFieldAliases|ClaudeStatusAndCheck|ClassicPlanChecksExistingLocks)'
go test -race ./internal/cli -run 'Test(UserConfig|CodexLayoutMaintainsLinkedHooksJSON|PartialCleanupRetainsInstallation|InterruptedPartialOnlyReleasesItsFences)' -count=1
```

Run the file-maintenance cases under a normal user account. They exercise
linked settings, preserved metadata, read-only and hard-linked targets, and
interrupted writes. The partial-uninstall cases check that remaining hooks can
still reach their CLI and that a later maintenance operation can proceed.

These fixtures install in temporary configuration directories, modify settings
and check the on-disk result. They cover no-op writes, targeted template
updates and removal with user content present. Version-probe fixtures exercise
CLI decisions. The [Agent lifecycle checks](#agent-lifecycle-on-linux-and-macos)
exercise the selected official packages. A clean disk check cannot confirm the
running Agent's trust or loading state.

## Short Runtime resource checks

Run `go test -race ./internal/cli -run '^TestRuntime(Journal|ManualRotation|ConnectorRotation|PersistentConnector)' -count=1`
for connector recovery, explicit stops and journal bounds. Run
`go test ./internal/cli -run '^$' -bench '^BenchmarkRuntimeCrossJournalMiss$' -benchmem`
to compare a fresh decode with a repeated lookup against a mutation
journal containing 12,000 retained digests.

Run `GORACE=atexit_sleep_ms=0 go test -race ./internal/cli -run '^Test(PendingPair|RuntimePairRecovery)' -count=1`
for interrupted setup, retirement after a crash, quarantine, bounded retries
and daemon startup without a relay grant. The tests use isolated stores and
local TLS and WebSocket servers. They cover the daemon status capability,
relay refusal and policy close, multiple senders, strict terminal proof
and independent recovery of pending attempts. They also check that a late
response cannot overwrite an activation, cancellation, installation
change or manual stop.

Run `GORACE=atexit_sleep_ms=0 go test -race ./internal/cli -run '^TestRuntime(Snapshot|MaintenanceHelper)' -count=1`
to verify both independent snapshot vectors, negotiation, local authorization
fences, renewal and installation changes. The maintenance test uses a
temporary installed executable under the current non-root account. It
observes encrypted status from an actual WSS connector before and after
a managed restart and verifies the worker receipt independently.

`go test -race ./internal/cli -run 'Test(StoreCancellation|StoreCrossProcess|Runtime)'` exercises
contended cancellation while an independent lock is still held, encrypted WSS
requests, native claim arbitration, overload and expiry. The lock test records
FD and goroutine counts before releasing the external owner. Another process
queues for the same store and verifies that the releasing owner cannot overtake
its pending write. Supervision tests hold the store beyond one admission timeout,
then verify local recovery or a superseding stop. These bounded
samples measure cleanup of the exercised paths.

Run `go test -race ./internal/cli -run 'TestRuntime(BusinessRoutes|WorkerDeadline|Delivery|Rotation|PersistentConnector|RejectsRetiredWireVectors|RetiredGrants)' -count=1`
for [route classification](../testdata/runtime-routes-v1.json), deadlines
observed during real local WSS requests, parallel delivery beyond the
two-second grant window and connector recovery after Pair removal. The
delivery checks use a virtual clock and local HTTP fixtures to simulate
revocation during a receipt query or before reading the queue summary.

Run `go test -race ./internal/cli -run '^TestRuntime(Reconnect|Heartbeat|EnrollmentBeforeBinding|BusinessGrantReadRecovery)' -count=1`
to check a silent connection loss followed by a half-open socket conflict,
network return, server cooldowns, opaque gateway denials and the two-second
grant window. The virtual clock and in-memory WebSocket peer exercise the
retry sequence without changing the machine's network settings.

`TestRuntimeSupervisedChildCrashFreezeAndFences` freezes a verified child
and holds the configuration lock throughout a status query. The existing
scope must report unresponsive IPC while that lock is still held.

Run `GORACE=atexit_sleep_ms=0 go test -race ./internal/cli -run '^TestRuntime(Systemd|SupervisedManagerShutdown|SupervisionPersistent|ServicePiPackage|SystemInstall|AdministratorSelection)' -count=1`
to check SSH user manager discovery, user boot selection, service paths,
orderly shutdown versus crashes and administrator plan replay. These tests
use temporary account state and synthetic registration checks. The persisted
systemd route test requires Linux. A separate installer fixture uses the
Linux user's runtime directory for a session-only service so the test can
exercise a real manager without changing persistent account settings.

## Managed upgrade and rollback

The following offline test runs a temporary installation under a non-root
account. It uses synthetic release metadata, a local TLS relay and a
separately built replacement CLI. The handoff tests check request and
image binding, single consumption and recovery of the candidate's result.
A simulated grant timeout checks that one fresh read can succeed after
admission while the transfer deadline and grant freshness still apply.
The first service run verifies rejection of a
mismatched release ID, successful WSS upgrade after a temporary configuration
was removed and an unused origin was queried, retained enrollment and
the original operation lookup on the new run. Only the selected Codex
integration is installed alongside the upgrade. The second run selects
no Agents and verifies that both Codex and Claude Code remain untouched.
The final run refuses the replacement connection and verifies rollback
of both image and service.

```sh
fixture=$(mktemp -d) || exit 1
go build -trimpath -buildvcs=false -ldflags '-s -w -X main.version=v1.2.3 -X main.commit=fixture' -o "$fixture/target" .
MOBTERM_UPGRADE_TEST_BINARY="$fixture/target" GORACE=atexit_sleep_ms=0 go test -race ./internal/cli -run '^TestRuntimeUpgrade(GrantRetry|GrantScope|ScopeOwnership|UnusedOrigin|Handoff.*|InstalledService)$' -count=1
rm "$fixture/target"
rmdir "$fixture"
```

On a disposable Linux systemd runner with noninteractive sudo, set
`MOBTERM_TEST_SYSTEMD_INSTALL=1` and use the same replacement binary for
`TestRuntimeUpgradeSystemService`. This opt-in test registers a temporary
system service and exercises the encrypted upgrade through its real daemon.
It checks loss of sudo permission after inspection, a successful upgrade,
a failed relay reconnection and revocation of the grant between stop and
replacement. It verifies the original service
token, boot policy, executable identity on rollback and the final receipt
after reconnecting. Cleanup verifies the test unit before removing it.

On the same disposable runner, `TestRuntimeMaintenanceSystemService` verifies
encrypted restart, supervision changes, stop and confirmed removal. It also
checks explicit local restart after an external stop, manual stop persistence,
duplicate and stale frames, active and disabled unit cleanup and denial with
`setpriv --no-new-privs` before any maintenance fence.

## Release packages and installer

```sh
revision=$(git rev-parse HEAD)
python3 scripts/package.py --version v0.0.0 --commit "$revision"
python3 scripts/package.py --verify-only --version v0.0.0 --commit "$revision"
python3 tests/install_test.py --parallel --dist dist --commit "$revision"
```

For a versioned rehearsal, pass the same stable version to the packager and the installer suite (`--version vX.Y.Z`). The installer defaults to `v0.0.0`.

`--parallel` runs the isolated installer fixtures in three batches, then
exercises the native packages and shared service manager serially. Omit
the flag to run sequentially or select individual tests.

The offline installer suite uses local archives and simulated GitHub API and
asset responses. The synthetic [repository identity](../testdata/release-repository.json)
and [stable release](../testdata/release-stable.json) cover a renamed project.
The suite substitutes mismatched identities, malformed metadata, rejected redirects,
incorrect digests and interrupted replacement while checking the previous installation. With `--dist` it checks every [distribution target](../internal/cli/targets.json)
and executes the installed native binary. The package script sets `CGO_ENABLED=0`,
records the source revision, platform and version, normalizes tar/gzip metadata
and produces the checksum manifest.

### Native CI runners

| Target | Native GitHub-hosted Runner |
| --- | --- |
| Linux amd64 | `ubuntu-22.04`, `ubuntu-24.04` |
| Linux arm64 | `ubuntu-22.04-arm`, `ubuntu-24.04-arm` |
| macOS amd64 | `macos-15-intel`, `macos-26-intel` |
| macOS arm64 | `macos-15`, `macos-26` |

Native CI and the Linux ARMv7 and FreeBSD guests build [tmux 3.8b](https://github.com/tmux/tmux/releases/tag/3.8b)
from the same [SHA-256 verified source archive](../scripts/ci-tmux.sh).
The build checks `tmux -V` before installing the fixture. On Intel macOS the
[build helper](../scripts/ci-intel-tmux.sh) links the pinned MacPorts archives
statically. For a local run, use `bin=$(mktemp -d)`, `sh scripts/ci-tmux.sh "$bin"`
and `export PATH="$bin:$PATH"` before running the live tests. Linux requires
libevent and ncurses development packages, a C toolchain and yacc.

The [CI workflow](../.github/workflows/ci.yml) scans each push and pull request independently, including committed content removed later in the event range. New daily runs can cancel obsolete validation on the same branch or PR. Each validation attempt owns a separate concurrency group. Newer runs retire only older first-attempt validation groups identified in recent history. If that lookup is unavailable, concurrent validation continues. PRs validate the test merge. A branch with an open PR can have both branch and merge checks. Weekly and manual runs select the full profile.

| Profile | Checks |
| --- | --- |
| Documentation | Public history scan and compatibility document contract. README, LICENSE and THIRD_PARTY are package inputs and select daily validation with packaging. |
| Daily | Ubuntu 24.04 amd64 short Race suite with real tmux, formatting, vet, shell syntax and CI fixtures. Further checks depend on the affected files. |
| Release | Ubuntu 24.04 amd64 full Race suite, minimum and current Agent samples, adapter contracts, all packages, Linux installation and upgrade tests, and a short macOS 26 ARM suite with installation and Runtime reinstall. |
| Full | Weekly and manual CI requests cover all eight native environments, full Race and installer suites, minimum Agent samples, fixed references and [system guests](#full-system-guests). |

The [planner](../scripts/ci_plan.py) combines both sides of a rename, Go
build constraints and the affected consumers. Agent changes add adapter
contracts and a pinned Linux host sample. Installation, upgrade and Runtime
changes add Linux installation and upgrade tests. Packaging and toolchain
changes build and verify every target. Darwin and launchd changes also
request a short Mac run. Unknown input types or unavailable history enable
all daily checks. A push compares against a successful ancestor on the same
branch whose **CI gate** recorded code validation. A documentation-only or
cancelled attempt cannot establish that baseline. Full runs are independent
of daily history. The gate requires the public scan and all selected checks.

Linux [Go checks](../.github/workflows/native.yml) start alongside packaging.
Each requested Mac has a [separate run](../.github/workflows/macos.yml) that
checks out the parent commit and downloads its immutable artifact by run
and artifact ID. The [supervisor](../scripts/ci_macos.py) follows only the
run returned by GitHub. After two minutes queued without a runner, it
requests cancellation and verifies that no runner or steps started. It
also accepts GitHub's explicit hosted-runner acquisition failure for an
unassigned job. The parent records a skip and links the cancelled run.
A skip provides no native coverage for that host. Test failures, execution
timeouts, operator cancellations and ambiguous results fail validation.
Fork PRs and Dependabot have read-only credentials and cross-compile the
Darwin tests instead of dispatching a Mac.

Use `-short` locally to reproduce the daily Go selection. The unshortened suite exercises the 112,000-entry outbox reopen, real discovery and TLS deadlines and expanded launcher combinations. Both suites use temporary configuration. Race runs set `GORACE=atexit_sleep_ms=0` to avoid a one-second exit delay in each instrumented child. The [Go setup action](../.github/actions/setup-go/action.yml) separates build caches by platform, toolchain, dependencies and workload. Only the default branch saves them. Each suite runs with `-count=1`.

CI Go summaries show package and individual test timings, skips and failures.
The attempt summary separates wall time, job creation offsets, runner waits
and allocated execution time. For a cancelled job without a runner, the
wait ends at cancellation and contributes no execution time. Rerun summaries
exclude jobs completed before the current attempt.

A stable tag in the official repository runs [release validation](../.github/workflows/release.yml) at its verified commit. The [package workflow](../.github/workflows/packages.yml) builds all archives once. Every installer and guest job downloads that artifact ID, verifies its checksum manifest, metadata and contents, then installs and runs its target binary. Ubuntu 24.04 amd64 and the guests also feed their package to the Go upgrader and execute the installed image. After the full checks and public scan succeed, the publication job verifies that same artifact and tag identity again and refuses to replace an existing release. Manual dispatch of the release workflow exercises the same release validation with a rehearsal version. Publication requires a stable tag push. Public downloads and end-user Gatekeeper behavior require separate evidence.

On Linux with `setpriv`, the offline installer suite uses
`setpriv --no-new-privs` to check default startup without sudo and
preservation of an explicit stop across reinstall. It checks the observed
service level, the unpaired daemon and a user-level upgrade.

The Ubuntu 24.04 amd64 upgrader step sets `MOBTERM_TEST_SYSTEMD_INSTALL=1`
on a disposable runner with passwordless sudo. It builds
`MOBTERM_TEST_SYSTEMD_BASELINE` from the same source with a distinct
`MOBTERM_TEST_SYSTEMD_BASELINE_VERSION`. Only the baseline adoption receives
an isolated user bus so a lingering user manager cannot replace the required
administrator-managed boot service. The system manager and sudo remain
available. The separate fresh-install check uses the runner's normal user
session. Tests upgrade a live system service via the Go upgrader and the
installer's verified candidate with its guard and directory lock held.
The installer test uses `setpriv --no-new-privs` to check that an authorization
denial preserves the original service. Successful upgrades must retain the
unit, installation and runtime identities, change the run epoch and report
the new version with administrator policy and boot startup. Cleanup
verifies the unit against the test installation before disabling and removing
it. Only enable this test on a disposable systemd host. Guests without systemd
still check the unprivileged installation policy.

### Full-system guests

`python3 scripts/package.py --vm-matrix` lists the targets without matching
hosted runners. Each uses one Ubuntu 24.04 job in weekly and manual full CI runs. The job has a 40-minute
limit. Use its actual runner times in the CI attempt summary for cost comparisons.

| Target | Guest | Service check |
| --- | --- | --- |
| FreeBSD amd64 | FreeBSD 14.5 VM | Detached fallback and administrator-installed rc.d |
| FreeBSD arm64 | FreeBSD 15.1 VM | Detached fallback and administrator-installed rc.d |
| Linux armv7 | [QEMU Cortex-A15](../scripts/ci_armv7.sh), Debian armhf kernel and userspace | Detached fallback without a user manager |

FreeBSD package installation sets `PKG_RWHICH_DATABASE=no` to skip the
remote file index used by `pkg rwhich`. The guests still refresh the
package catalogue and install dependencies in a fresh VM.

The [guest harness](../tests/ci_guest.py) verifies the kernel, machine and
archive digest. It runs the installer under an unprivileged account against
offline GitHub responses, checks the installed bytes, version and commit, and
exercises status, offline Doctor, running-image replacement, explicit stop,
reinstall and uninstall. Only the disposable FreeBSD guest administrator
installs the proposed rc.d service and checks start, restart and retirement.
The service itself runs as the same unprivileged account. The guest also
disables boot startup through a slow per-service rc.conf override and checks
that the running process stays healthy while its boot status changes.

A [separate target test binary](../scripts/ci_guest.sh) exercises the Go
updater, real tmux discovery and process identity, background work, pairing
and notification delivery against local peers. Missing or skipped selected
tests fail the job. Shared Race coverage stays on the native runners. These
guests do not establish physical reboot, hardware, external notification
delivery or third-party Agent availability. See [compatibility](compatibility.md)
for the conditions on native integrations.

## Agent lifecycle on Linux and macOS

The Ubuntu 24.04 Agent jobs check the minimum and current samples of the four npm-distributed
integrations. The current job also [verifies the Linux x64 binaries](../scripts/test-standalone-agents.sh)
for Antigravity CLI and Oh My Pi against pinned digests. Before installing or removing hooks
in a disposable home, it checks both reference versions and the exact `actual_version`
banners from discovery, including the `omp/` prefix. Run `python3 tests/ci_helpers_test.py`
with jq installed to check rejection of stale or missing banners offline.
The full profile checks both Codex and Claude samples on all eight native
environments, reusing results on overlapping hosts. Intel macOS 15 also loads
the adapters in both OpenCode and Pi samples. Each sample uses a separate
installation prefix and home directory. See the
[sample manifest](../testdata/compatibility-samples.json). Antigravity CLI
ships as a separate native binary. The [isolated ACP fixture](agent-workspace-providers.md)
checks its reference build. Run `go test ./internal/cli -run '^TestAntigravity'`
for its synthetic version, configuration and notification checks.

Run `go test -race ./internal/cli -run 'Test(OMP|WorkspaceProviderOMP|ConversationProviderResults)'`
for synthetic Oh My Pi profile selection, terminal completions, ACP turns,
permission decisions, history isolation and headless output. Run
`node scripts/test-native-adapters.mjs` for the extension callback contract.

To reproduce the minimum Linux lifecycle or macOS configuration load/unload
check with isolated Agent installations:

```sh
(
  set -eu
  work=$(mktemp -d)
  trap 'rm -rf "$work"' EXIT
  mkdir -p "$work/home"
  go build -trimpath -o "$work/mobterm-cli" .
  case "$(uname -s)" in
    Darwin) sample=minimum; set -- --config-only --agent-prefix "$work/agents" ;;
    Linux)  sample=minimum; set -- ;;
    *) exit 1 ;;
  esac
  python3.12 tests/select_agent_samples.py "$sample" > "$work/versions.env"
  . "$work/versions.env"
  HOME="$work/home" npm install --global --prefix "$work/agents" --no-audit --no-fund \
    "@openai/codex@$CODEX_TEST_VERSION" "@anthropic-ai/claude-code@$CLAUDE_TEST_VERSION"
  PATH="$work/agents/bin:$PATH" python3.12 tests/linux_lifecycle_test.py \
    --binary "$work/mobterm-cli" "$@" --expect-codex-version "$CODEX_TEST_VERSION" \
    --expect-claude-version "$CLAUDE_TEST_VERSION" -v
)
```

Use `sample=current` for the fixed reference endpoint. On macOS the selector refuses Codex samples before 0.119.0.
The harness checks the prefix, package, binary signature and execution policy
before probing the version. It allows 30 seconds for signature and notarization
verification and 90 seconds for the Gatekeeper scan. A rejection, timeout or
inconclusive result stops the test. If it reports a mismatched installation, repeat
with a fresh prefix and the pinned macOS configuration sample. If system
policy rejects that sample, record the diagnostic and use a host where the
official sample passes with protections enabled.

Each test gets a fresh home and configuration. On macOS the tests reuse one
temporary CLI installation path to avoid repeated first launches at new
paths. The harness disables Claude updates and nonessential traffic and uses
loopback HTTPS on Linux. These checks use no Agent login credentials or real
model/APNs requests.

## Agent compatibility

The [validation workflow](../.github/workflows/validation.yml) selects the
samples. The [Agent action](../.github/actions/agent-sample/action.yml) runs
the Linux asdf probe, macOS configuration checks and official OpenCode/Pi
host loading commands. Run the adapter contracts locally with these commands.

```sh
python3 tests/select_agent_samples_test.py
python3 tests/darwin_codex_test.py
npm ci --prefix scripts/native-adapter-tests --ignore-scripts --no-audit --no-fund
node scripts/test-native-adapters.mjs
```

The adapter runner invokes the source-bound native reply suite first. To
run just that suite, use
`node --input-type=module -e "import { testNativeReply } from './scripts/test-native-reply.mjs'; await testNativeReply()"`.

Run `go test -race ./internal/cli -run '^TestCodexQuestion' -count=1` for
native root and turn checks, wait transitions, cancellation races, duplicate
delivery, old decoder behavior, independent completion and question streams,
and read-only versus actionable Pair bindings. To verify the actual callback,
use a disposable home, loopback provider and test Pair with a registered v2
decoder. Start plain `codex` in two panes, issue a blocking question in the
second and inspect its authenticated hint. Answer locally before retrying
delivery. For an accepted async question also check the envelope after the
turn completes, first with no grant and then with explicit follow-up consent.
Verify a repeated decision returns the existing native receipt.

For the real Codex TUI and shared daemon, supply the verified standalone
Codex 0.180.0 Darwin x86_64 executable in `CODEX_BINARY`. The harness
uses an isolated home, local synthetic services and its own terminal server.
The tmux and shell cases require tmux 3.8b on PATH. Check it with `sh scripts/ci-tmux.sh --check`. The shell case uses tmux to drive two test PTYs. It removes both tmux
environment variables before starting each shell and checks that the
callbacks have no inherited tmux or Herdr pane ID.

Run each command with the built CLI:

```sh
python3 scripts/test-codex-shared-daemon.py tmux --cli ./mobterm-cli --codex "$CODEX_BINARY"
python3 scripts/test-codex-shared-daemon.py shell --cli ./mobterm-cli --codex "$CODEX_BINARY"
python3 scripts/test-codex-shared-daemon.py tmux --cli ./mobterm-cli --codex "$CODEX_BINARY" --first-registration
python3 scripts/test-codex-shared-daemon.py tmux --cli ./mobterm-cli --codex "$CODEX_BINARY" --no-daemon
python3 scripts/test-codex-shared-daemon.py shell --cli ./mobterm-cli --codex "$CODEX_BINARY" --embedded-reply
python3 scripts/test-codex-shared-daemon.py tmux --cli ./mobterm-cli --codex "$CODEX_BINARY" --embedded-reply
python3 scripts/test-codex-shared-daemon.py tmux --cli ./mobterm-cli --codex "$CODEX_BINARY" --queue-lifecycle
```

For Herdr, replace `tmux` with `herdr` and pass `--herdr "$HERDR_BINARY"`.
The two-pane run waits for both authenticated deliveries before testing queue races.
On timeout, check `notify_diagnostics` for CLI error codes. The loopback API must
return the required [v2 capability fields](protocol-v2.md), including the explicit
`notifications_enabled` boolean. A callback entering the fixture alone does not
prove delivery.
The `--embedded-reply` check needs OpenSSL with `req -addext` support.
It starts a loopback HTTPS relay and isolated MobTerm daemon, verifies
explicit consent, submits a signed follow-up to the original TUI, checks
the duplicate receipt and closes the TUI using the current notification.
The previous notification must fail to close it.
For native replies, run [the Claude test](../scripts/test-claude-native-reply.py)
or [the Pi/OpenCode test](../scripts/test-plugin-native-reply.py) using the
invocation in each script and a supported native executable. Run each test
with and without `--resume` to cover a restored native session and a live
turn. The synthetic provider verifies the resulting conversation. Pi's
uncorrelated submission still has a `delivery_unknown` receipt.
The [hook measurement tool](../scripts/measure-codex-hooks.py) documents its
fixture and real-tmux scenarios in `--help`. Its synthetic dispatch executable
reports the manifest's current Codex version to the hook probe. The report
records that version separately from the measured MobTerm CLI build.

To check ordinary replies without a terminal locator, set `CLAUDE_BINARY`,
`OPENCODE_BINARY` or `PI_BINARY` to a supported absolute executable path and run
`go test ./internal/cli -run '^TestLive(Claude|OpenCode|Pi)ShellReply$' -count=1 -v`.
An unset binary skips its case. Each case uses an isolated tmux PTY with the
multiplexer variables removed, a local model and a test relay. The checks
cover notification, unavailable navigation, reply inspection, submission,
native message history and status after exit.

Run `go test ./internal/cli -run '^TestLiveOpenCodePermissionScope$' -count=1 -v`
with `OPENCODE_BINARY` set to the standalone executable. Both cases start two
read requests in one assistant message. The ordered case waits for the first
reminder before registering the second and requires both relay events. In the
concurrent case the newer request can supersede the first before delivery.
Both cases require a current reminder, two matching native waiters, rejection
of a stale decision and the original receipt for a repeated decision.

Report the revision, OS/architecture, Agent and terminal versions, commands,
and observed results. Separate fixture checks and real host loading from API
acceptance, APNs acceptance, phone display and navigation. Record any skipped
or unavailable platform.

## Check staged files and commits

Install [Gitleaks v8.30.1](https://github.com/gitleaks/gitleaks/releases/tag/v8.30.1)
and verify the archive against that release's checksums. With the binary on
your PATH, scan the staged files before committing. Before pushing, scan the
commits from the previous remote tip through the local tip.

```sh
python3 scripts/check-public-boundary.py
python3 scripts/check-public-boundary.py --base "$BASE_SHA" --head "$HEAD_SHA"
```

Use full commit IDs for both revisions. The public CI repeats the check independently of
package building. The gate requires a successful scan even when no build is selected. Review the affected file locally when a rule
reports a finding.

The check also flags common service routes, signing keys, purchase data and
paid access decisions in host code, embedded adapters, Go dependency files,
the installer and release build inputs. These rules recognize literal markers
and simple string concatenation. Review new dependencies and dynamically
assembled requests for the same [security boundary](security.md). Secret
scanning still applies to tests and documentation. Exercise the scanner with
`python3 tests/public_boundary_test.py` using synthetic repositories.

The scan includes member names and contents in ZIP (stored or deflated), tar
and gzip-compressed tar archives. It reads members as data, including nested
archives up to two levels. Links, unsupported encodings, invalid archives and
limit overruns fail the check. Recognized unsupported 7z, RAR, bzip2, xz
and Zstandard inputs also fail. Git blobs are limited to 64 MiB, each archive
input to 16 MiB, and the scan to 1,024 members and 64 MiB of expansion
(including decoded tar streams, member names/metadata and nested data).

Each finding prints a SHA-256 location ID, line and rule. To resolve IDs, rerun
the same check locally with a new output file in a private directory. Add the
same `--base` and `--head` arguments when investigating a commit range.

```sh
locations_dir=$(mktemp -d)
python3 scripts/check-public-boundary.py --locations-file "$locations_dir/findings.json"
```

The owner-only JSON file maps each ID to its Git object and path components.
The first component identifies the tracked path, commit message or tag. Further
components give the members of each nested archive. For a blob from a commit
range, use `git log --all --format=%H --find-object="$BLOB_SHA"` to find commits
that changed its presence. A staged blob can exist only in the index. Inspect
the map locally and remove it after use. Filenames can themselves contain
sensitive data.

## Remote Runtime

`MOBTERM_REQUIRE_TMUX=1 go test -race ./internal/cli -run '^(TestRuntimeWatch|TestQuickProgress|TestQuickWorkerLiveOutput)' -count=1`
checks negotiated change hints over a loopback TLS WebSocket and an isolated
real tmux server, Herdr snapshot projection, installation and policy changes,
grant loss, bounded subscriptions and a real job's running and final output.
The query budget test encodes ten minutes of five-second full-tail reads.

Native CI runs live directory discovery with [Herdr 0.9.5](../tests/herdr_fixture.py).
For the same sample locally, set `HERDR_BINARY=$(python3 tests/herdr_fixture.py "$(mktemp -d)")`.
The helper checks the official release digest before running the binary. The Codex
daemon fixture checks the same digest when selecting Herdr. Run
`MOBTERM_DISCOVERY_TEST_HERDR="$HERDR_BINARY" go test -race ./internal/cli -run '^TestLiveHerdrDirectory$' -count=1`.
Use an absolute path. The test starts an isolated namespace and checks that
creating, renaming and closing a workspace each change the managed snapshot.

`go test -race ./internal/cli -run '^TestRuntime(BusinessIndependentWireVector|BoundNotificationAndHumanQuestion|InteractionV2BoundResponses)$' -count=1`
checks both native interaction versions, signed responses, scope and field
binding, and retrieval of the original Decision over a loopback TLS WebSocket.

`go test ./internal/cli -run TestRuntime -count=1` exercises real detached
processes, competing ensures, epoch and generation checks, a persistent stop,
Pair grant retry/revocation and a local TLS WebSocket challenge/receipt. The
public wire vector checks request and receipt proofs across implementations.
Run process tests as an unprivileged account on the target OS. The scoped
checks use private temporary configuration; they make no request to a
production service. A local TLS fixture does not measure deployed relay
latency, provider hibernation or device energy use.

`go test ./internal/cli -run 'TestRuntimeBusiness|TestRuntimeQueryCapacity|TestReply|TestAppend' -count=1`
checks the independently generated AES-GCM request/receipt vector, strict schemas,
separate business consent, original native handler dispatch, cross-transport source
claims, lost-response recovery, stop/claim serialization, cloud revocation before
local synchronization, independent query/send capacity and retention, and a real local TLS WebSocket exchange. Run the
same selection with `-race`. Existing reply and append tests remain the authority
for native eligibility, queue acknowledgment and literal-body semantics. These
fixtures do not replace real Agent, device or production-network validation.

Run `go test -race ./internal/cli -run '^TestUninstall' -count=1` to check
read-only previews, confirmation drift, shared configurations, retained
state, purge and installation ownership against isolated fixtures. These
tests also verify that purge waits for endpoint writers, removes both
environment caches and preserves the lock inode. Crash recovery covers
journals with and without an endpoint lock and rejects a replaced lock.
