# mobterm-cli engineering guidelines

Within the task scope, choose the file layout, adapter internals and operating defaults that best fit the change. Preserve user-visible behavior, trust boundaries, private state and published wire contracts. Version incompatible protocol changes. Dated validation records describe the samples and environments exercised.

## Commands and local state

- Keep ordinary commands and hooks short-lived. An explicitly enabled Remote Runtime may run as a single unprivileged process per verified installation, user, configuration and API environment. Use restricted local IPC and authenticated outbound transport for versioned, allowlisted capabilities. Individually authorized, end-to-end encrypted `agent.reply/v1` and `agent.append/v2` may share the original source, grant, expiry, atomic claim and receipt handlers with trusted SSH. A presence grant alone never grants a business capability. Preserve SSH and query uncertain decisions without resending them. Prohibit public listeners, generic execution, terminal content collection and automatic boot registration.
- The root [main.go](main.go) passes build information to [internal/cli/main.go](internal/cli/main.go). The `internal/cli` package handles protocol and requests in `protocol*.go` and `api*.go`, events and configuration in `events.go` and `hooks.go`, and run state and bounded dispatch in `activity*.go`. Native approval and interaction have separate handlers in `approval*.go` and `interaction*.go`. Target verification, persistence and upgrades currently live in `target.go`, `store.go` and `upgrade.go`.
- Check actual Agent versions and event schemas against [hook compatibility](docs/compatibility.md) before extending support. Preserve existing notifiers, unrelated settings, and later user edits. Leave unknown configuration shapes intact.
- Accept pairing secrets only through bounded stdin frames. Preserve private permissions, locking, and atomic writes. If verification fails, stop without guessing a pane or creating a terminal. Keep credentials, keys, and hook payloads out of logs and Git. Keep build artifacts out of Git.

## Code and Verification

- Use the toolchain pinned in `go.mod` and [.github/workflows/ci.yml](.github/workflows/ci.yml). Retain `go.sum`. During Go development, run focused tests for the affected package or command. Before delivering Go changes, run the following checks from the root. Build with `go build -trimpath -o mobterm-cli .` and exercise the changed command. Use isolated temporary configuration in tests.

  ```sh
  test -z "$(gofmt -l .)"
  go test ./...
  go vet ./...
  go test -race ./...
  ```

- CI runs native Linux and macOS jobs. For tmux interoperability, use a real tmux fixture. CI sets `MOBTERM_REQUIRE_TMUX=1` so a missing dependency fails the check. Record any skipped live checks in the verification result.
- For packaging or upgrade changes, run `python3 scripts/package.py --version v0.0.0 --commit "$(git rev-parse HEAD)"`. Verify the Linux/macOS archives for both amd64 and arm64 in `dist/`. The [build and verification guide](docs/validation.md#release-packages-and-installer) includes the offline installer test. Publishing a stable version tag triggers the release workflow and requires separate release authorization.
- Update affected docs. For documentation-only edits verify facts, links and anchors, run any test that consumes the changed document, and run `git diff --check`. Use the [verification guide](docs/validation.md) for independent test commands.

## Public protocols and compatibility

This repository owns [v1 pairing and targets](docs/protocol-v1.md), [v2 state/inbox/badge and legacy approval](docs/protocol-v2.md), and [interaction wire v1](docs/interaction-v1.md). Use [native interactions](docs/native-interactions.md) for action support, [compatibility](docs/compatibility.md) for notification samples, [security](docs/security.md) for trust boundaries, and the [CLI reference](docs/cli-reference.md#notification-api-request-deadlines) for command deadlines.

- For changes to SSH stdin frames, CLI JSON, REST authorization or state (including `token_generation`), envelopes/AAD, target identities, or APNs fields, trace the affected writer and reader against the published contracts. Check old/new combinations. Document the supported versions and upgrade order for breaking changes.
- Keep pairing, notifications, revocation and navigation working. Update affected code, docs and regression tests together. For encryption changes check the [public protocol vectors](testdata/) and exercise the notification and target-verification paths.
- Report which delivery stages you observed. Distinguish API acceptance, APNs acceptance, phone display, and navigation. Identify any unavailable client or environment when reporting compatibility or delivery.
- Keep grants default-off. A migrated Pair may activate reviewed standard scopes together after explicit consent using [remote access v1](docs/remote-access-v1.md). Pi’s extra execution gate requires separate consent. Legacy Pairs retain per-Agent/kind grants. Bind cancellation and late results to the original request, target, and owner. Notification envelope versions, approval command wire v3, and interaction wire v1 evolve independently. Preserve HMAC purposes and fixture names, including `mobterm/approval/2` and `approval-v2.json`.

## Documentation maintenance

- Keep the [README](README.md) focused on what a visitor needs to install and get started. Put changed user workflows in [usage](docs/usage.md) and installation procedures in the [installation guide](docs/install.md). Keep the [documentation index](docs/README.md) navigable from the homepage.
- Maintain options in command help, output and budgets in the CLI reference, trust boundaries in security, Agent support in compatibility and the relevant action guide, wire changes in their protocol, and test procedures in validation. Describe version-specific changes in the published release notes.
- When Runtime lifecycle or supervision changes, update usage, installation and the CLI reference together. For changes to a capability, grant or wire format, update its security and protocol contracts and verify compatibility.
- Check changed claims against source and release scope, follow local links and old anchors, and link to the authoritative section for details. Keep private material and implementation or test histories out of the homepage.
