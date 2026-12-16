# mobterm-cli

This public Go CLI runs on the user's host. Keep it independently buildable with public dependencies and synthetic examples.

## Host behavior

- The App parses the one-line `version` probe. Keep [machine output](docs/cli-reference.md#terminal-output), stdin frames and Agent callbacks free of terminal decoration.
- Accept pairing secrets through bounded stdin frames only. Protect private state with restrictive permissions, locking and atomic writes. Keep keys, hook payloads and terminal content out of logs.
- When managing [Agent integrations](docs/compatibility.md), update only CLI-owned entries. Preserve user changes and other notifiers. Verify the exact terminal before delivery. A missing target must not redirect input or create a pane.
- Run one [unprivileged Runtime](docs/security.md#optional-runtime-presence) per installation, account, configuration and API origin. Respect explicit stops and enforce [host consent](docs/native-interactions.md), including Pi's separate execution gate. Presence and advertised capabilities grant no access. Authenticate local IPC and keep relayed requests and receipts end-to-end encrypted.
- If a reply or decision may have reached the host, [query its status](docs/runtime-business-v1.md#relay-and-execution-semantics) with the original Pair, decision and target. Never replay the action over another transport.

## Compatibility and checks

- Check supported clients against the [affected contract](docs/README.md#implementing-a-protocol-client) and [test vectors](testdata/). The [publication scanner](scripts/check-public-boundary.py) recognizes synthetic key lines by fixture path and digest.
- Use [go.mod](go.mod) and isolated test configuration. Run focused Go tests in `./internal/cli` and select [Race, tmux or installer checks](docs/validation.md) for the change. After editing `internal/cli/targets.json`, run `python3 scripts/package.py --sync-targets`.
- Follow the [public repository checks](docs/validation.md#check-staged-files-and-commits) before committing or pushing. Pushing a stable tag triggers the release workflow.
