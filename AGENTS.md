# mobterm-cli engineering guidelines

The current task sets the product goal. Commands, integrations, workflows and defaults can evolve beyond what the current guides describe. Check affected callers against published contracts and use a new protocol version for incompatible changes.

Trace reported behavior from the invoked command, its input and the active configuration. Check the cause against the handler and the resulting state.

## Commands and local state

- Check latency and process lifetime when changing commands or hooks. Keep optional integrations and unrelated history maintenance off their critical path. Verify the original target and authority at each consequential write.
- [main.go](main.go) passes build information to [command dispatch](internal/cli/main.go). In `internal/cli/`, follow frames and requests through `protocol*.go` and `api*.go`, events and configuration through `events.go` and `hooks.go`, and bounded dispatch through `activity*.go`. Approval and interaction have separate handlers in `approval*.go` and `interaction*.go`. See `target.go`, `store.go` and `upgrade.go` for target verification, persistence and upgrades.
- Check actual Agent versions and event schemas against [hook compatibility](docs/compatibility.md) before extending support. Preserve existing notifiers, unrelated settings, and later user edits. Leave unknown configuration shapes intact.
- Accept pairing secrets only through bounded stdin frames. Preserve private permissions, locking, and atomic writes. If verification fails, stop without guessing a pane or creating a terminal. Keep credentials, keys, and hook payloads out of logs and Git. Keep build artifacts out of Git.

### Remote Runtime

- Respect explicit stops and opt-outs when changing installation or service startup. Run one unprivileged process per verified installation, user, configuration and API environment. System service registration requires administrator authority and a fixed non-root account. Use restricted local IPC and authenticated outbound transport. Exclude public listeners and terminal content collection.
- Check the [business protocol](docs/runtime-business-v1.md) and [host routes](internal/cli/runtime_business_wire.go) for the capability, version and allowed operation. Presence and advertised support grant no business access. Verify explicit grants and end-to-end encryption across affected transports.
- Preserve source verification, grant, expiry, atomic claim and receipt semantics across SSH and WSS for `agent.reply/v1` and `agent.append/v2`. Keep the original Agent gates and Decision for [native interactions](docs/runtime-business-v1.md#notification-source-and-human-decisions). OpenCode group denial and Claude form acceptance require explicit `agent.interaction/v2` enrollment.
- Bind each operation to the original input and Pair. After an uncertain send, [query the original operation or Decision](docs/runtime-business-v1.md#relay-and-execution-semantics) without resending it through either channel. For recovery changes, verify that losing a receipt cannot cause a second execution.
- The `runtime.status/v1` and `notification.body/v1` grants authorize reads only. Authenticate the running version for status. Preserve the signed event binding, size, digest and expiry across body pages. Check the original notification and exact target for `notification.source/v1`. Scope `notification.delivery/v1` tests, flushes and receipt refreshes to the requesting Pair and the original event where applicable.
- The `management.doctor/v1` grant covers only bounded diagnostics and confirmed repair of a verified managed integration. Adding capabilities must not silently expand existing grants.

## Code and Verification

- Use the toolchain pinned in [go.mod](go.mod) and retain `go.sum`. Run focused tests with isolated temporary configuration. Before delivering code, check formatting and vet, exercise the changed command in a non-Race build and run the relevant Go suite. Use Race for concurrency and real tmux for terminal interoperability. See the [verification guide](docs/validation.md) for daily and unshortened suites, native environments and fixtures.
- On Intel Macs, prefer MacPorts when installing command-line tools such as `tmux` for tests. Homebrew no longer builds new bottles for Intel macOS.
- For [terminal output](docs/cli-reference.md#terminal-output) changes, check human and machine paths separately. Verify stdout, stderr and exit status with the affected TTY, redirected and `--json` modes. Keep progress and decoration out of machine output, stdin frames, Agent callbacks and the single-line `version` probe.
- For packaging or upgrade changes, run `python3 scripts/package.py --version v0.0.0 --commit "$(git rev-parse HEAD)"`. Verify all [distribution targets](internal/cli/targets.json) in `dist/`. After changing targets, run `python3 scripts/package.py --sync-targets` to update installer mappings and the installation guide. The [build and verification guide](docs/validation.md#release-packages-and-installer) includes the offline installer test. Publishing a stable version tag triggers the release workflow and requires separate release authorization.
- Update affected docs. For documentation-only edits verify facts, links and anchors, run any test that consumes the changed document, and run `git diff --check`. Use the [verification guide](docs/validation.md) for independent test commands.

## Public protocols and compatibility

This repository owns [v1 pairing and targets](docs/protocol-v1.md), [v2 state/inbox/badge and legacy approval](docs/protocol-v2.md), and [interaction wire v1](docs/interaction-v1.md). Use [native interactions](docs/native-interactions.md) for action support, [compatibility](docs/compatibility.md) for notification samples, [security](docs/security.md) for trust boundaries, and the [CLI reference](docs/cli-reference.md#notification-api-request-deadlines) for command deadlines.

- For changes to SSH stdin frames, CLI JSON, REST authorization or state (including `token_generation`), Runtime grants or receipts, envelopes/AAD, target identities, or APNs fields, trace the affected writer and reader against the published contracts. Check old/new combinations. Document the supported versions and upgrade order for breaking changes.
- Check affected pairing, notification, revocation and navigation flows against the intended behavior. Update affected code, docs and regression tests together. For encryption changes check the [public protocol vectors](testdata/) and exercise the notification and target-verification paths.
- Report the checks actually run and their environments. Distinguish local queuing, API acceptance, APNs acceptance, phone display and navigation. For Runtime, distinguish relay acceptance, a host receipt and native consumption. When a client or fixture is unavailable, finish independent checks and state which stages remain unverified.
- Keep grants default-off. A migrated Pair may activate reviewed standard scopes together after explicit consent using [remote access v1](docs/remote-access-v1.md). Pi’s extra execution gate requires separate consent. Legacy Pairs retain per-Agent/kind grants. Bind cancellation and late results to the original request, target, and owner. Notification envelope versions, approval command wire v3, and interaction wire v1 evolve independently. Preserve HMAC purposes and fixture names, including `mobterm/approval/2` and `approval-v2.json`.

## Documentation maintenance

- Keep the [README](README.md) focused on what a visitor needs to install and get started. Put changed user workflows in [usage](docs/usage.md) and installation procedures in the [installation guide](docs/install.md). Keep the [documentation index](docs/README.md) navigable from the homepage.
- Maintain options in command help, output and budgets in the CLI reference, trust boundaries in security, Agent support in compatibility and the relevant action guide, wire changes in their protocol, and test procedures in validation. Describe version-specific changes in the published release notes.
- When Runtime lifecycle or supervision changes, update usage, installation and the CLI reference together. For changes to a capability, grant or wire format, update its security and protocol contracts and verify compatibility.
- Check claims against source and release scope. Follow local links and old anchors, and link to the authoritative section for details. Use synthetic examples and keep private material out of public files. Keep implementation and test histories off the homepage. Follow the [publication checks](docs/validation.md#check-staged-files-and-commits) before committing or pushing.
