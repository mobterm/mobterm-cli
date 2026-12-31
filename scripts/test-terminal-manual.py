#!/usr/bin/env python3
"""Check manual Codex terminal discovery with no integration or previous notice.

Run with Python 3.11+ on Intel macOS. Only the temporary multiplexer receives
synthetic input. No app, credentials, hosted model or notification API is used.
"""
import argparse
from contextlib import ExitStack
import json
from pathlib import Path
import shlex
import shutil
import subprocess
import sys
import tempfile

REPO = Path(__file__).resolve().parents[1]
sys.path.insert(0, str(REPO / "tests"))
from codex_daemon_fixture import Client, CodexFixture, digest, prepare_runner, until


class ManualFixture(CodexFixture):
    def tm(self, *args, **kwargs):
        # Use a named socket in a private TMUX_TMPDIR, without registering it.
        self.env["TMUX_TMPDIR"] = str(self.root)
        return self.cmd("tmux", "-f", "/dev/null", "-L", "manual", *args, **kwargs)

    def configure(self, embedded):
        root = self.root
        (root / "tmp").mkdir()
        # The signed standalone package is copied before entering the sandbox.
        # This also isolates the shared daemon's updater from the original install.
        package = root / "package"
        shutil.copytree(self.native.parent.parent, package, symlinks=True)
        copied = package / "bin/codex"
        if digest(copied) != digest(self.native):
            raise ValueError("standalone Codex changed during copy")
        self.native = copied
        self.env.update(
            TMPDIR=str(root / "tmp"), TMUX_TMPDIR=str(root), LANG="en_US.UTF-8",
            PATH=str(copied.parent) + ":" + self.env["PATH"].split(":", 1)[1],
        )
        (self.profile / "config.toml").write_text(f'''cli_auth_credentials_store = "file"
model = "gpt-5.1"
model_provider = "localprobe"
approval_policy = "never"
sandbox_mode = "read-only"
check_for_update_on_startup = false
[analytics]
enabled = false
[model_providers.localprobe]
name = "localprobe"
base_url = "http://127.0.0.1:{self.model_port}/v1"
wire_api = "responses"
request_max_retries = 0
stream_max_retries = 0
[projects."{self.work}"]
trust_level = "trusted"
''')
        policy = root / "fixture.sb"
        policy.write_text(f'''(version 1)
(allow default)
(deny network-outbound)
(allow network-outbound (remote ip "localhost:{self.model_port}") (subpath "{root}"))
(deny file-read* file-write* (subpath {json.dumps(str(Path.home()))}))
(deny mach-lookup (global-name "com.apple.securityd") (global-name "com.apple.securityd.xpc") (global-name "com.apple.trustd"))
''')
        # The managed daemon requires Darwin's setuid ps to record its own PID.
        # Use the shared-daemon fixture's isolated environment for that path.
        self.shell = ["/bin/sh", "-i"]
        if embedded:
            self.shell = ["/usr/bin/sandbox-exec", "-f", policy, *self.shell]
        if not self.tmux_driver:
            self.mux = subprocess.Popen(
                [self.herdr, "--session", "proof", "server"], cwd=self.work, env=self.env,
                stdin=subprocess.DEVNULL, stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL,
            )
            until(lambda: (root / "config/herdr/sessions/proof/herdr.sock").is_socket(), 10)

    def start(self, number, embedded):
        if self.tmux_driver:
            action = ["new-session", "-s", "manual", "-x", "280", "-y", "55"] if number == 1 else ["split-window", "-h", "-t", "manual"]
            pane = self.tm(*action, "-d", "-P", "-F", "#{pane_id}", "-c", self.work, "--", *self.shell)
        else:
            previous = {p["pane_id"] for p in self.snap()["panes"]}
            self.hd("workspace", "create", "--cwd", self.work, "--label", "demo-" + str(number))
            pane, = (p["pane_id"] for p in self.snap()["panes"] if p["pane_id"] not in previous)
            self.enter(pane, "export PATH=" + shlex.quote(self.env["PATH"]))
            self.enter(pane, "exec " + shlex.join(list(map(str, self.shell))))
        # Type the actual command in a running interactive shell. There is no
        # wrapper, notify, per-pane config or SID passed to the resolver.
        self.stop_daemon = not embedded
        self.enter(pane, "codex --no-daemon" if embedded else "codex")
        self.ready(pane)
        self.enter(pane, f"fixture-turn-{number}")
        until(lambda: "fixture-response-" in self.visible(pane))
        return pane


def run(args, tests, embedded):
    with ExitStack() as stack:
        fixture = ManualFixture(stack, args.mux, tests, args.codex, args.herdr)
        fixture.configure(embedded)
        panes = [fixture.start(1, embedded)]
        if not embedded:
            panes.append(fixture.start(2, False))
            observer = Client(fixture.profile)
            stack.callback(observer.close)
            # The native daemon can load additional housekeeping threads.
            # Compare the two fixture transcripts with its live thread list.
            def both_loaded():
                threads = set()
                for log in (fixture.profile / "sessions").glob("*/*/*/*.jsonl"):
                    lines = log.read_text()
                    if "fixture-turn-" in lines and "task_complete" in lines:
                        threads.add(json.loads(lines.splitlines()[0])["payload"]["id"])
                return len(threads) == 2 and threads <= set(observer.rpc("thread/loaded/list", {})["data"])
            until(both_loaded, 15)
        # First discovery and generation of the synthetic Pair happen *after*
        # both native TUIs are running. The test binary sees no original HOME.
        env = dict(fixture.env, MOBTERM_MANUAL_TERMINAL=args.mux, MOBTERM_MANUAL_PANES=",".join(panes))
        subprocess.run(
            [tests, "-test.run", "^TestWorkspaceTerminalManualCodex$", "-test.v", "-test.timeout", "60s"],
            cwd=fixture.work, env=env, check=True, timeout=65,
        )
        for pane in panes:
            if "fixture-response-" not in fixture.visible(pane):
                raise AssertionError("resolver changed the live terminal")
        print(args.mux, "embedded" if embedded else "shared", "passed", flush=True)


def main():
    prepare_runner()
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("mux", choices=("tmux", "herdr"))
    parser.add_argument("--codex", type=Path, required=True)
    parser.add_argument("--herdr", type=Path)
    args = parser.parse_args()
    if args.mux == "herdr" and not args.herdr:
        parser.error("herdr needs --herdr")
    if sys.platform != "darwin":
        parser.error("requires Darwin sandbox-exec")
    with tempfile.TemporaryDirectory(prefix="mt-jump-", dir="/tmp") as tmp:
        tests = Path(tmp).resolve() / "cli.test"
        subprocess.run(["go", "test", "-c", "-o", tests, "./internal/cli"], check=True, cwd=REPO)
        for embedded in (False, True):
            run(args, tests, embedded)


if __name__ == "__main__":
    main()
