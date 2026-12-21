# Verify managed Agent conversations

Run [the provider check](../scripts/test-agent-conversation.py) from the CLI
repository on macOS with Python 3.9 or later, `/usr/bin/sandbox-exec`, the
[project Go toolchain](../go.mod) and its dependencies already cached. Use a
trusted [supported executable](compatibility.md) outside your account home.
Codex requires a native executable and `/usr/bin/git` to initialize a disposable
trusted project. Pi needs a compatible Node.js executable outside that
directory on `PATH`.

```sh
python3 scripts/test-agent-conversation.py codex "$CODEX_BINARY"
python3 scripts/test-agent-conversation.py pi "$PI_BINARY"
python3 scripts/test-agent-conversation.py claude "$CLAUDE_BINARY"
python3 scripts/test-agent-conversation.py opencode "$OPENCODE_BINARY"
```

Each command builds a temporary test executable with a Go overlay. It calls
the production version check, argument builder and answer parser. The test
sends a first prompt over stdin, then sends a multiline Unicode reply over
stdin using the exact native session ID from the first result. It checks the
two distinct answers, the stable ID and the conversation history received by
the local model, including the first assistant answer.

The Go build uses the local module cache with `GOPROXY=off`. The test and
provider run under a separate macOS sandbox with a fresh home, project and
configuration, synthetic credentials and no inherited account environment.
The sandbox denies access to the account home and blocks outbound connections
except to the loopback model. OpenCode also needs loopback access on a
dynamic port for its private `--standalone` server. The script exits if the
sandbox is unavailable. It removes the temporary project and session data
when the check ends.

## Optional setup for Intel macOS

The following commands fetch the tested packages from the public npm
registry into a temporary directory. This setup step needs network access.
The provider checks themselves use only local services.

```sh
(
  set -eu
  fixture=$(mktemp -d /tmp/mobterm-provider.XXXXXXXX)
  trap 'rm -rf -- "$fixture"' EXIT
  mkdir "$fixture/home"
  env -i HOME="$fixture/home" PATH="$PATH" npm_config_userconfig=/dev/null \
    npm install --prefix "$fixture" --ignore-scripts --no-fund --no-audit \
      --registry=https://registry.npmjs.org/ \
      @earendil-works/pi-coding-agent@1.10.0 \
      @anthropic-ai/claude-code-darwin-x64@2.1.353 \
      @opencode/cli-darwin-x64@2.6.6
  modules="$fixture/node_modules"
  python3 scripts/test-agent-conversation.py pi "$modules/.bin/pi"
  python3 scripts/test-agent-conversation.py claude \
    "$modules/@anthropic-ai/claude-code-darwin-x64/claude"
  python3 scripts/test-agent-conversation.py opencode \
    "$modules/@opencode/cli-darwin-x64/bin/opencode"
)
```

This fixture covers native start and resume commands. For Runtime grants,
relay routing, operation recovery and interactive Agent hooks, run the
[corresponding CLI checks](validation.md).
