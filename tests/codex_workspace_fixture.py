"""Exercise the workspace providers with a real disposable Darwin Codex TUI.

Only the copied, digest-pinned native binary runs. Codex and every child run
under a deny-by-default network profile with a loopback Responses fixture.
"""

import argparse
import contextlib
import fcntl
import json
import os
import pty
import select
import shutil
import struct
import subprocess
import sys
import tempfile
import termios
import threading
import time
from pathlib import Path

sys.path.insert(0, str(Path(__file__).resolve().parent))
from codex_daemon_fixture import CURRENT_CODEX, Client, NATIVE_SHA256, digest, prepare_runner, require_tmux, start_model, until

WORKSPACE_BINARIES = {NATIVE_SHA256[CURRENT_CODEX, cpu] for cpu in ("x64", "arm64")}


def terminate(process):
    if process.poll() is None:
        process.terminate()
        try:
            process.wait(timeout=3)
        except subprocess.TimeoutExpired:
            process.kill()
            process.wait()


def tui_session(stack, command, env, work, socket, profile, mode):
    embedded = mode == "embedded"
    if not embedded:
        server = subprocess.Popen(
            command + ["app-server", "--listen", "unix://" + str(socket)],
            cwd=work, env=env, start_new_session=True, stdin=subprocess.DEVNULL,
            stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL,
        )
        stack.callback(terminate, server)
        until(socket.exists)
        command[2] = command[2].replace(str(socket), str(socket.resolve(strict=True)))
    master, slave = pty.openpty()
    stack.callback(os.close, master)
    fcntl.ioctl(slave, termios.TIOCSWINSZ, struct.pack("HHHH", 45, 128, 0, 0))

    def control():
        os.setsid()
        fcntl.ioctl(0, termios.TIOCSCTTY, 0)

    try:
        route = ["--no-daemon"] if embedded else ["--remote", "unix://" + str(socket)]
        # Exercise the same shared server when the terminal belongs to
        # tmux. Use a private socket and never load the user's tmux config.
        if mode == "working":
            tmux = require_tmux()
            server = [tmux, "-f", "/dev/null", "-S", str(work.parent / "tmux.sock")]
            stack.callback(subprocess.run, server + ["kill-server"], env=env, stderr=subprocess.DEVNULL)
            command = server + ["new-session", "-s", "workspace-test"] + command
            print("Running the isolated TUI in tmux", flush=True)
        tui = subprocess.Popen(
            command + route + ["--no-alt-screen"],
            cwd=work, env=env, stdin=slave, stdout=slave, stderr=slave, preexec_fn=control,
        )
    finally:
        os.close(slave)
    stack.callback(terminate, tui)
    ready = threading.Event()

    def terminal():
        output = bytearray()
        while tui.poll() is None:
            try:
                if select.select([master], [], [], 0.2)[0]:
                    block = os.read(master, 16384)
                    if not block:
                        break
                    output.extend(block)
                    if b"\x1b[6n" in block:
                        os.write(master, b"\x1b[1;1R")
                    if b"shortcuts" in output:
                        ready.set()
            except OSError:
                break

    threading.Thread(target=terminal, daemon=True).start()
    if not ready.wait(timeout=30):
        raise TimeoutError("Codex TUI did not become ready")
    time.sleep(1)
    prompt = {"working": b"mobile-probe-race-terminal", "embedded": b"probe-primary"}.get(mode, b"probe-question")
    os.write(master, prompt)
    time.sleep(0.3)
    os.write(master, b"\r")
    if embedded:
        def completed():
            logs = list((profile / "sessions").glob("*/*/*/*.jsonl"))
            if len(logs) == 1 and "task_complete" in logs[0].read_text():
                return json.loads(logs[0].read_text().splitlines()[0])["payload"]["id"]
        return until(completed, timeout=30)

    client = Client(profile)
    stack.callback(client.close)

    def waiting_thread():
        for identifier in client.rpc("thread/loaded/list", {})["data"]:
            thread = client.rpc("thread/read", {"threadId": identifier})["thread"]
            if mode == "working" and thread["status"]["type"] == "active":
                return identifier
            if "waitingOnUserInput" in thread["status"].get("activeFlags", []):
                return identifier

    return until(waiting_thread, timeout=30)


def run_fixture(mode, native, tests):
    with contextlib.ExitStack() as stack:
        root = Path(stack.enter_context(tempfile.TemporaryDirectory(prefix="mt-a-", dir="/tmp"))).resolve()
        copied = root / "codex"
        shutil.copyfile(native, copied)
        if digest(copied) not in WORKSPACE_BINARIES:
            raise ValueError("expected a pinned Darwin Codex workspace executable")
        copied.chmod(0o700)
        work, profile = root / "work", root / "p"
        for path in (work, root / "home", root / "tmp", profile / "app-server-control"):
            path.mkdir(parents=True, mode=0o700)
        socket = profile / "app-server-control/app-server-control.sock"
        requests = []
        gate = root / "followup-queued" if mode == "followup" else None
        port, waiting, release = start_model(stack, True, workspace_requests=requests, followup_gate=gate,
                                             child_probe=mode == "tasks")
        # The bundled native catalog advertises request_user_input_async
        # on this model. All Responses traffic stays on the local fixture.
        model = "gpt-6.3-astra" if gate else "gpt-5.1"
        (profile / "config.toml").write_text(f'''model = "{model}"
model_provider = "localprobe"
approval_policy = "on-request"
sandbox_mode = "read-only"
check_for_update_on_startup = false
[features]
default_mode_request_user_input = true
{"multi_agent = true" if mode == "tasks" else ""}
[analytics]
enabled = false
[model_providers.localprobe]
name = "localprobe"
base_url = "http://127.0.0.1:{port}/v1"
wire_api = "responses"
request_max_retries = 0
stream_max_retries = 0
[projects."{work}"]
trust_level = "trusted"
''')
        sandbox = f'''(version 1)
(allow default)
(deny network-outbound)
(allow network-outbound (remote ip "localhost:{port}"))
(allow network-outbound (literal "{socket}"))
(deny file-read* file-write* (subpath {json.dumps(str(Path.home()))}))
(deny mach-lookup (global-name "com.apple.securityd") (global-name "com.apple.securityd.xpc") (global-name "com.apple.trustd"))
'''
        env = dict(
            HOME=str(root / "home"), CODEX_HOME=str(profile), PWD=str(work), TMPDIR=str(root / "tmp"),
            PATH=f"{root}:/usr/bin:/bin:/usr/sbin:/sbin", SHELL="/bin/sh", LANG="en_US.UTF-8",
            XDG_CONFIG_HOME=str(root / "config"), XDG_CACHE_HOME=str(root / "cache"),
            XDG_DATA_HOME=str(root / "data"), XDG_STATE_HOME=str(root / "state"),
            NO_PROXY="127.0.0.1,localhost", HTTP_PROXY="http://127.0.0.1:9", HTTPS_PROXY="http://127.0.0.1:9",
            OTEL_SDK_DISABLED="true", TERM="xterm-256color", NO_COLOR="1", RUST_LOG="off",
        )
        command = ["/usr/bin/sandbox-exec", "-p", sandbox]
        if mode in ("external", "embedded", "working"):
            identifier = tui_session(stack, command + [str(copied)], env, work, socket, profile, mode)
            if mode == "working" and not waiting.wait(5):
                raise TimeoutError("model did not hold the active turn")
            # Darwin disallows /bin/ps under Seatbelt. The read/write client
            # verifies the daemon's image via ps and talks only to its private
            # socket. Both native processes remain sandboxed above.
            command = []
            env["MOBTERM_FIXTURE_THREAD"] = identifier
            env["MOBTERM_FIXTURE_SANDBOX"] = sandbox
        if mode in ("tasks", "queue"):
            def signal_ready():
                if waiting.wait(30) and root.is_dir():
                    (root / "queue-ready").touch()

            threading.Thread(target=signal_ready, daemon=True).start()
            stack.callback(release.set)
        env.update(MOBTERM_WORKSPACE_FIXTURE=str(root), MOBTERM_FIXTURE_MODE=mode)
        subprocess.run(
            command + [str(tests), "-test.run", "^TestWorkspaceProviderCodexIsolatedFixture$", "-test.v", "-test.timeout", "70s"],
            cwd=work, env=env, check=True, timeout=75,
        )
        if mode == "tasks":
            if not waiting.is_set():
                raise AssertionError("no child turn")
            print(mode, "child history and individual stop confirmed while parent remains active", flush=True)
            return
        if mode == "queue":
            resumed = [json.dumps(batch) for batch in requests if "fixture-queue-resume" in json.dumps(batch)]
            if len(resumed) != 1 or not waiting.is_set():
                raise AssertionError("resume lost or repeated")
            print(mode, "native steer, interrupt, queue hold and same-thread resume confirmed", flush=True)
            return
        if mode == "history":
            retried = [json.dumps(batch) for batch in requests if "fixture-retry" in json.dumps(batch)]
            if len(requests) != 3 or len(retried) != 1 or "fixture-first" not in retried[0] or "fixture-second" in retried[0]:
                raise AssertionError("wrong native fork boundary or duplicate turn")
            print(mode, "fork, rewind, isolated Git restore and edited retry confirmed", flush=True)
            return
        if gate:
            if not gate.exists() or not any("send_user_message_question_reply" in json.dumps(batch)
                                           and "call_fixture" in json.dumps(batch)
                                           and "Other answer" in json.dumps(batch) for batch in requests):
                raise AssertionError("missing same-thread async answer")
            print(mode, "native question, queue handoff and typed answer confirmed", flush=True)
            return
        if mode in ("working", "embedded"):
            release.set()
            until(lambda: any("probe-follow-up" in json.dumps(batch) for batch in requests), timeout=22)
            print(mode, "native queue consumed by original TUI", flush=True)
            return
        if not any("Second" in str(item.get("output"))
                   for batch in requests for item in batch if item.get("type") == "function_call_output"):
            raise AssertionError("missing native answer in model input")
        if not any("probe-follow-up" in json.dumps(batch) for batch in requests):
            raise AssertionError("missing follow-up")
        print(mode, "native answer and same-thread follow-up confirmed", flush=True)


def main():
    prepare_runner()
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--native", type=Path, required=True)
    parser.add_argument("--mode", choices=("external", "managed", "embedded", "working", "followup", "history", "queue", "tasks"))
    args = parser.parse_args()
    if sys.platform != "darwin":
        raise SystemExit("requires the pinned Darwin binary and sandbox-exec")
    with tempfile.TemporaryDirectory(prefix="mt-cli-", dir="/tmp") as temp:
        tests = Path(temp).resolve() / "cli.test"
        subprocess.run(["go", "test", "-c", "-o", tests, "./internal/cli"], check=True, cwd=Path(__file__).resolve().parents[1])
        for mode in ([args.mode] if args.mode else ["external", "managed", "embedded", "working", "followup", "history", "queue", "tasks"]):
            run_fixture(mode, args.native.resolve(strict=True), tests)


if __name__ == "__main__":
    main()
