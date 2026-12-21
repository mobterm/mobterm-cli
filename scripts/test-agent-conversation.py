#!/usr/bin/env python3
"""Check a real print-mode provider on macOS with an isolated, local model.

Usage and prerequisites are in docs/agent-conversation-validation.md.
"""
import argparse
import http.server
import json
import os
from pathlib import Path
import pwd
import shutil
import signal
import subprocess
import sys
import tempfile
import threading


REPO = Path(__file__).resolve().parents[1]
SEED = "MobTerm fixture 中文"
REPLY = "回复 🧪\n{{keep}} /literal"
FIRST = "fixture first answer"
SECOND = "fixture second answer"

# Compile the actual argument builder and result parser into a disposable test
# executable. The overlay adds only this test, leaving the checkout untouched.
PROBE = r'''package cli

import (
    "os"
    "os/exec"
    "strings"
    "testing"
)

func TestManagedProviderCLI(t *testing.T) {
    agent := os.Getenv("FIXTURE_AGENT")
    run := func(input string, args ...string) []byte {
        cmd := exec.Command(os.Getenv("FIXTURE_BINARY"), args...)
        cmd.Stdin = strings.NewReader(input)
        data, err := cmd.Output()
        if err != nil {
            t.Fatalf("%s invocation failed: %v", agent, err)
        }
        return data
    }
    version := strings.TrimSpace(string(run("", "--version")))
    if reason := agentCompatibilities[agent].evaluate(version); reason != "" {
        t.Fatal(reason)
    }
    t.Log(agent, version)
    id := ""
    for _, turn := range []string{"FIRST", "SECOND"} {
        data := run(os.Getenv("PROMPT_"+turn), conversationArgs(agent, id)...)
        answer, ok := conversationAnswer(agent, id, data)
        if !ok || answer.id == "" || id != "" && id != answer.id ||
            answer.truncated || answer.text != os.Getenv("ANSWER_"+turn) {
            t.Fatalf("%s turn %s: unexpected native session or answer", agent, turn)
        }
        id = answer.id
    }
}
'''


class Model(http.server.BaseHTTPRequestHandler):
    def log_message(self, *args):
        pass

    def event(self, kind, data):
        if kind:
            self.wfile.write(f"event: {kind}\n".encode())
            data["type"] = kind
        self.wfile.write(f"data: {json.dumps(data)}\n\n".encode())

    def respond(self, value=None):
        self.send_response(200)
        self.send_header("Content-Type", "application/json" if value else "text/event-stream")
        self.end_headers()
        if value:
            self.wfile.write(json.dumps(value).encode())

    def do_POST(self):
        size = int(self.headers.get("Content-Length", 0))
        if not 0 < size <= 2 << 20:
            self.send_error(413)
            return
        request = json.loads(self.rfile.read(size))
        if "count_tokens" in self.path:
            self.respond({"input_tokens": 10})
            return
        history = []
        for message in request.get("messages", request.get("input", [])):
            content = message.get("content", [])
            parts = [content] if isinstance(content, str) else [p.get("text") for p in content]
            history.extend((message["role"], text) for text in parts if text in (SEED, REPLY, FIRST))
        self.server.histories.append(history)
        answer = SECOND if ("user", REPLY) in history else FIRST
        if self.server.agent == "codex":
            self.respond()
            suffix = str(len(self.server.histories))
            response = {"id": "resp_" + suffix}
            self.event("response.created", {"response": response})
            self.event("response.output_item.done", {"item": {
                "type": "message", "id": "msg_" + suffix, "role": "assistant",
                "content": [{"type": "output_text", "text": answer}],
            }})
            self.event("response.completed", {"response": {
                **response, "usage": {"input_tokens": 1, "output_tokens": 1, "total_tokens": 2},
            }})
        elif self.server.agent == "claude":
            self.anthropic(request, answer)
        else:
            self.respond()
            for delta, finish in [({"role": "assistant", "content": answer}, None), ({}, "stop")]:
                self.event(None, {
                    "id": "fixture", "model": "fixture", "created": 1, "object": "chat.completion.chunk",
                    "choices": [{"index": 0, "delta": delta, "finish_reason": finish}],
                })
            self.wfile.write(b"data: [DONE]\n\n")

    def anthropic(self, request, answer):
        message = {
            "id": f"msg_fixture_{len(self.server.histories)}", "model": request.get("model", "fixture"),
            "type": "message", "role": "assistant", "content": [], "stop_reason": None,
            "usage": {"input_tokens": 10, "output_tokens": 1},
        }
        if not request.get("stream"):
            self.respond({**message, "content": [{"type": "text", "text": answer}], "stop_reason": "end_turn"})
            return
        self.respond()
        self.event("message_start", {"message": message})
        self.event("content_block_start", {"index": 0, "content_block": {"type": "text", "text": ""}})
        self.event("content_block_delta", {"index": 0, "delta": {"type": "text_delta", "text": answer}})
        self.event("content_block_stop", {"index": 0})
        self.event("message_delta", {"delta": {"stop_reason": "end_turn"}, "usage": {"output_tokens": 3}})
        self.event("message_stop", {})


def configure(root, server, binary):
    agent = server.agent
    base = f"http://127.0.0.1:{server.server_port}"
    config = root / "config"
    project = root / "demo project"
    for directory in [config, project, root / "home", root / "tmp"]:
        directory.mkdir(mode=0o700)
    env = {
        "HOME": str(root / "home"), "PATH": "/usr/bin:/bin:/usr/sbin:/sbin", "PWD": str(project),
        "TMPDIR": str(root / "tmp"), "NO_PROXY": "127.0.0.1,localhost", "NO_COLOR": "1",
        "XDG_CONFIG_HOME": str(root / "xdg"), "XDG_DATA_HOME": str(root / "data"),
        "XDG_STATE_HOME": str(root / "state"), "XDG_CACHE_HOME": str(root / "cache"),
        "FIXTURE_AGENT": agent, "FIXTURE_BINARY": str(binary), "LANG": "en_US.UTF-8",
        "PROMPT_FIRST": SEED, "PROMPT_SECOND": REPLY, "ANSWER_FIRST": FIRST, "ANSWER_SECOND": SECOND,
    }
    if agent == "codex":
        env.update(CODEX_HOME=str(config))
        subprocess.run(["/usr/bin/git", "init", "-q"], cwd=project, env=env, check=True)
        (config / "config.toml").write_text(f"""model = "gpt-5.1"
model_provider = "fixture"
sandbox_mode = "read-only"
check_for_update_on_startup = false
[analytics]
enabled = false
[model_providers.fixture]
name = "fixture"
base_url = "{base}/v1"
wire_api = "responses"
request_max_retries = 0
stream_max_retries = 0
[projects."{project}"]
trust_level = "trusted"
""")
    elif agent == "pi":
        node = shutil.which("node")
        if not node:
            raise SystemExit("Pi requires Node.js on PATH")
        env.update(PATH=str(Path(node).resolve().parent) + ":" + env["PATH"],
                   PI_CODING_AGENT_DIR=str(config), PI_OFFLINE="1", PI_SKIP_VERSION_CHECK="1")
        (config / "models.json").write_text(json.dumps({"providers": {"fixture": {
            "baseUrl": base + "/v1", "api": "openai-completions", "apiKey": "fixture-local",
            "models": [{"id": "fixture"}],
        }}}))
        (config / "settings.json").write_text(json.dumps({"defaultProvider": "fixture", "defaultModel": "fixture"}))
    elif agent == "opencode":
        env.update(OPENCODE_CONFIG_DIR=str(config), OPENCODE_DISABLE_AUTOUPDATE="1",
                   MOBTERM_FIXTURE_KEY="local-placeholder")
        (config / "opencode.json").write_text(json.dumps({
            "model": "fixture/fixture", "update": "disable", "providers": {"fixture": {
                "package": "@opencode/ai/providers/openai-compatible", "env": ["MOBTERM_FIXTURE_KEY"],
                "settings": {"baseURL": base + "/v1"}, "models": {"fixture": {
                    "name": "Fixture", "limit": {"context": 32000, "output": 1024},
                    "capabilities": {"tools": True, "input": ["text"], "output": ["text"]},
                }},
            }},
        }))
    else:
        env.update(CLAUDE_CONFIG_DIR=str(config), DISABLE_AUTOUPDATER="1",
                   CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC="1", ANTHROPIC_API_KEY="offline-fixture",
                   ANTHROPIC_BASE_URL=base)
        (config / ".claude.json").write_text(json.dumps({
            "hasCompletedOnboarding": True, "theme": "dark",
            "projects": {str(project): {"hasTrustDialogAccepted": True}},
            "customApiKeyResponses": {"approved": ["offline-fixture"]},
        }))
    return project, env


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("agent", choices=["codex", "pi", "opencode", "claude"])
    parser.add_argument("binary", type=Path)
    args = parser.parse_args()
    if sys.platform != "darwin" or not os.access("/usr/bin/sandbox-exec", os.X_OK):
        raise SystemExit("This fixture requires macOS sandbox-exec")
    binary = args.binary.resolve(strict=True)
    home = Path(pwd.getpwuid(os.getuid()).pw_dir).resolve()
    if home in binary.parents or not os.access(binary, os.X_OK):
        raise SystemExit("Provide a trusted executable outside your account home directory")
    with tempfile.TemporaryDirectory(prefix="mobterm-conversation-", dir="/tmp") as tmp:
        root = Path(tmp).resolve()
        probe = root / "provider_test.go"
        probe.write_text(PROBE)
        overlay = root / "overlay.json"
        target = REPO / "internal/cli/managed_provider_fixture_test.go"
        overlay.write_text(json.dumps({"Replace": {str(target): str(probe)}}))
        test = root / "provider.test"
        subprocess.run(["go", "test", "-c", "-overlay=" + str(overlay), "-o", test, "./internal/cli"],
                       cwd=REPO, env={**os.environ, "GOPROXY": "off"}, check=True)
        with http.server.ThreadingHTTPServer(("127.0.0.1", 0), Model) as server:
            server.agent, server.histories = args.agent, []
            project, env = configure(root, server, binary)
            # OpenCode --standalone connects to its own ephemeral loopback server.
            port = "*" if args.agent == "opencode" else str(server.server_port)
            profile = root / "fixture.sb"
            profile.write_text(f"""(version 1)
(allow default)
(deny network-outbound)
(allow network-outbound (remote ip "localhost:{port}"))
(deny file-read* file-write* (subpath (param "ACCOUNT_HOME")))
(deny mach-lookup (global-name "com.apple.securityd") (global-name "com.apple.securityd.xpc")
                 (global-name "com.apple.trustd"))
""")
            threading.Thread(target=server.serve_forever, daemon=True).start()
            try:
                cmd = ["/usr/bin/sandbox-exec", "-D", f"ACCOUNT_HOME={home}", "-f", profile,
                       test, "-test.run", "^TestManagedProviderCLI$", "-test.v"]
                process = subprocess.Popen(cmd, cwd=project, env=env, start_new_session=True)
                try:
                    if process.wait(timeout=120):
                        raise SystemExit("Native provider check failed")
                except BaseException:
                    if process.poll() is None:
                        os.killpg(process.pid, signal.SIGKILL)
                        process.wait()
                    raise
            finally:
                server.shutdown()
            if [("user", SEED)] not in server.histories or [
                ("user", SEED), ("assistant", FIRST), ("user", REPLY)
            ] not in server.histories:
                raise SystemExit("Local model did not receive the expected conversation history")
            print(f"{args.agent}: first turn, explicit resume, answer and history verified")


if __name__ == "__main__":
    main()
