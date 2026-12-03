"""Run a CI npm install, retrying only the observed public registry idle timeout."""

import os
import subprocess
import sys


def install(args):
    # Keep request-level retries out of this accounting. Install scripts and
    # integrity errors retain npm's original exit status and diagnostics.
    env = dict(os.environ, npm_config_fetch_retries="0", NO_COLOR="1")
    for attempt in (1, 2):
        print(f"npm {args[0]} attempt {attempt}/2", flush=True)
        codes = set()
        idle_registry = False
        with subprocess.Popen(
            ["npm", *args], env=env, stdout=subprocess.PIPE, stderr=subprocess.STDOUT,
            text=True, errors="replace",
        ) as npm:
            for line in npm.stdout:
                print(line, end="", flush=True)
                for prefix in ("npm error ", "npm ERR! "):
                    if line.startswith(prefix):
                        message = line[len(prefix):].rstrip()
                        if message.startswith("code "):
                            codes.add(message[5:])
                        if message == "Idle timeout reached for host `registry.npmjs.org:443`":
                            idle_registry = True
            status = npm.wait()
        print(f"npm {args[0]} attempt {attempt} exited {status}", flush=True)
        if status == 0 or codes != {"EIDLETIMEOUT"} or not idle_registry:
            return status
    return status


if __name__ == "__main__":
    if len(sys.argv) < 2 or sys.argv[1] not in {"install", "ci"}:
        sys.exit("expected npm install or ci arguments")
    sys.exit(install(sys.argv[1:]))
