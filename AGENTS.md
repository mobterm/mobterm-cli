# mobterm-cli engineering guidelines

## CLI and local state

- Keep the single-line `version` probe, JSON, stdin frames and Agent callbacks free of terminal decoration. See [terminal output](docs/cli-reference.md#terminal-output).
- Accept pairing secrets only through bounded stdin frames. Keep credentials, keys and hook payloads out of logs and Git. Use private storage, locking and atomic writes for secrets.
- Verify the exact terminal target before delivery. Never guess a pane or create a terminal on verification failure.
- Check [Agent compatibility](docs/compatibility.md) before changing hooks. Preserve other notifiers, user edits and unknown configuration shapes.

## Runtime and protocols

- Respect explicit stops and opt-outs. Run one unprivileged process per installation, user, configuration and API environment. System services require administrator authority and a fixed non-root account. Use restricted local IPC and authenticated outbound transport. Keep terminal contents private.
- Check [Runtime capabilities](docs/runtime-business-v1.md) against [host routes](internal/cli/runtime_business_wire.go). Require explicit grants and end-to-end encryption. Neither presence nor a new capability expands a grant.
- Follow [remote access v1](docs/remote-access-v1.md) for Pair migration and [native interactions](docs/native-interactions.md) for Agent-specific consent. Preserve legacy grants, Pi’s extra execution gate and explicit interaction enrollment.
- Bind requests, cancellation and late results to the original Pair, input and target. After an uncertain SSH or WSS send, [query the original operation or Decision](docs/runtime-business-v1.md#relay-and-execution-semantics) without resending.
- Version [pairing and targets](docs/protocol-v1.md), [notification envelopes and legacy approval](docs/protocol-v2.md) and [interactions](docs/interaction-v1.md) independently. Preserve HMAC purposes and [fixture names](testdata/). Check supported client combinations and document upgrade order for incompatible changes.

## Verification and release

- Use the [pinned Go toolchain](go.mod) and isolated temporary configuration. See [validation](docs/validation.md) for Go tests, non-Race command checks, Race and tmux fixtures.
- For installer, packaging or upgrade changes, [build and verify release packages and run the offline installer suite](docs/validation.md#release-packages-and-installer). After changing [targets](internal/cli/targets.json), run `python3 scripts/package.py --sync-targets`.
- Keep this repository independently buildable with public documentation and synthetic fixtures. Follow the [publication checks](docs/validation.md#check-staged-files-and-commits) before committing or pushing. Publishing a stable tag triggers a release.
