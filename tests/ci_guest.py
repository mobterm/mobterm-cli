"""Exercise one verified archive inside a fresh, disposable test VM."""
import hashlib
import json
import os
from pathlib import Path
import platform
import pwd
import re
import subprocess
import sys
import tarfile
import time

from install_test import MOCK_CURL

ROOT = Path(__file__).resolve().parents[1]
ORIGIN = "https://guest.invalid"


def check_guest(system, arch):
    host = (platform.system(), platform.machine())
    print("Guest:", platform.uname(), flush=True)
    if system == "linux":
        assert arch == "armv7" and host == ("Linux", "armv7l") and sys.maxsize == 2**31 - 1
    else:
        assert system == "freebsd" and host == ("FreeBSD", arch)
        assert platform.release().startswith("15.1-" if arch == "arm64" else "14.5-")


def check_rc_service(daemon, run, uid):
    # This is the only administrator action in the disposable FreeBSD guest.
    # The packaged CLI always runs as the test account.
    plan = daemon("prepare-system")["system_service"]
    path = Path(plan["path"])
    data = plan["definition"].encode()
    assert re.fullmatch(r"/usr/local/etc/rc\.d/mobterm_[0-9a-f]{32}", str(path))
    assert plan["uid"] == uid and hashlib.sha256(data).hexdigest() == plan["sha256"]
    path.parent.mkdir(parents=True, exist_ok=True)
    with path.open("xb") as file:
        file.write(data)
    path.chmod(0o755)
    subprocess.run(["sysrc", path.name + "_enable=YES"], check=True)
    epoch = ""
    for operation in ("start", "restart"):
        subprocess.run(["service", path.name, operation], check=True, timeout=45)
        started = time.monotonic()
        assert run("/sbin/sysctl", "-n", "security.jail.jailed").strip() == b"0"
        run("/usr/sbin/service", path.name, "enabled")
        print(f"Unprivileged rc.d probe took {time.monotonic() - started:.2f}s.", flush=True)
        deadline = time.monotonic() + 30
        while True:
            status = daemon("status")
            if status["state"] == "running" and status["service_level"] == "boot" and status["run_epoch"] != epoch:
                epoch = status["run_epoch"]
                break
            if time.monotonic() >= deadline:
                raise RuntimeError(f"rc.d {operation} failed: {status.get('state')} {status.get('health')} "
                                   f"{status.get('reason')} {status.get('service_reason')}")
            time.sleep(0.5)
    # A slow rc.conf must still distinguish a disabled service from a failed
    # probe, even when the same process remains healthy and running.
    override = Path("/etc/rc.conf.d") / path.name
    override.parent.mkdir(exist_ok=True)
    with override.open("x") as config:
        config.write(f"/bin/sleep 1\n{path.name}_enable=NO\n")
    try:
        override.chmod(0o644)
        for query in ("status", "prepare-system"):
            status = daemon(query)
            assert status["state"] == "running" and status["run_epoch"] == epoch
            assert status["service_level"] == "manual" and status["service_reason"] == "service_disabled"
    finally:
        override.unlink()
    print("Verified slow rc.d configuration and disabled boot policy.", flush=True)
    subprocess.run(["service", path.name, "stop"], check=True, timeout=45)
    subprocess.run(["sysrc", "-x", path.name + "_enable"], check=True)
    assert path.read_bytes() == data
    path.unlink()
    assert daemon("stop")["manual_stop"]
    print("Verified rc.d start, restart, service level and retirement.", flush=True)


def exercise(system, arch, version, commit, account):
    home = Path(account.pw_dir).resolve()
    binary = home / ".local/bin/mobterm-cli"
    dist = ROOT / "dist"
    archive = dist / f"mobterm-cli_{version}_{system}_{arch}.tar.gz"
    assert hashlib.sha256(archive.read_bytes()).hexdigest() == (ROOT / "archive.sha256").read_text().strip()
    # Reuse the offline GitHub fixture. Run real uname, stat, tar, hash and locking tools.
    tools = ROOT / "tools"
    tools.mkdir()
    curl = tools / "curl"
    curl.write_text("#!" + sys.executable + "\n" + MOCK_CURL)
    curl.chmod(0o755)
    env = dict(HOME=str(home), USER=account.pw_name, SHELL=account.pw_shell, TERM="xterm", LANG="C.UTF-8",
               PATH=f"{tools}:/usr/local/bin:/usr/bin:/bin:/usr/sbin:/sbin", ASSETS=str(dist),
               FIXTURE_VERSION=version, INCLUDE_DIGEST="1", RELEASE_FIXTURES=str(ROOT / "testdata"),
               REQUESTS=str(home / "requests"), MOBTERM_CONFIG_DIR=str(home / ".config/mobterm"))

    def run(*args, payload=None):
        result = subprocess.run(args, cwd=home, env=env, input=payload, stdout=subprocess.PIPE, timeout=180,
                                user=account.pw_uid, group=account.pw_gid, extra_groups=[])
        if result.returncode:
            print(result.stdout.decode(errors="replace"), file=sys.stderr)
            result.check_returncode()
        return result.stdout

    def daemon(op):
        return json.loads(run(binary, "daemon", op, "--origin", ORIGIN, "--json"))

    def install():
        run("sh", ROOT / "install.sh", "--version", version, "--runtime-origin", ORIGIN)
        with tarfile.open(archive, "r:gz") as package:
            assert binary.read_bytes() == package.extractfile("mobterm-cli").read()
        assert run(binary, "version").decode().strip() == f"mobterm-cli {version} {commit} {system}/{arch}"

    print("Installing the guest package and checking its identity.", flush=True)
    install()
    installation = json.loads(run(binary, "status", "--installation-json"))["installation_id"]
    assert installation and json.loads(run(binary, "doctor", "--scope", "core", "--offline", "--json"))["complete"]
    initial = daemon("status")
    assert initial["state"] == "running" and initial["running_version"] == version
    assert initial["service_level"] == "manual" and not initial.get("relay_connected")
    print("Replacing an active Runtime.", flush=True)
    install()
    current = daemon("status")
    assert current["state"] == "running" and current["run_epoch"] != initial["run_epoch"]
    assert current["installation_id"] == installation
    assert daemon("stop")["manual_stop"]
    print("Reinstalling after an explicit stop.", flush=True)
    install()
    assert daemon("ensure")["state"] == "stopped"
    if system == "freebsd":
        check_rc_service(daemon, run, account.pw_uid)
    plan = json.loads(run(binary, "uninstall", "--dry-run", "--allow-partial", "--json"))
    assert not plan["blockers"] and plan["binary_path"] == str(binary)
    request = {key: plan[key] for key in ("v", "mode", "operation_id", "plan_digest", "allow_partial")}
    raw = json.dumps(dict(request, confirm=True)).encode()
    removed = json.loads(run(binary, "uninstall", "--stdin-frame", "--json", payload=len(raw).to_bytes(4, "big") + raw))
    assert removed["state"] == "standard_removed" and not binary.exists()
    print("Verified installation, Doctor, Runtime replacement, explicit stop and removal.", flush=True)


def integration(system, version, commit, account):
    env = dict(HOME=account.pw_dir, USER=account.pw_name, SHELL=account.pw_shell, TERM="xterm", LANG="C.UTF-8",
               PATH="/usr/local/bin:/usr/bin:/bin:/usr/sbin:/sbin", MOBTERM_TEST_DIST=str(ROOT / "dist"),
               MOBTERM_TEST_VERSION=version, MOBTERM_TEST_COMMIT=commit, MOBTERM_REQUIRE_TMUX="1")
    tests = ["TestUpgradeDistributionPackage", "TestDistributionLegacyRelease", "TestSetupLostReplyAndConfirmedExpiry",
             "TestRuntimeDeliveryUsesOriginalPairEventAndOperation", "TestQuickWorkerRunsOriginalCommand",
             "TestLiveTmuxDirectory", "TestLiveTmuxIdentity", "TestRuntimeAdministratorSelectionRemainsUnprivileged"]
    if system == "freebsd":
        tests.extend(["TestFreeBSD.*", "TestRuntimeFreeBSD.*", "TestUninstallPurgeAndDrift"])
    print("Running guest integration tests.", flush=True)
    command = ["./cli.test", "-test.v", "-test.timeout=8m", "-test.run=^(" + "|".join(tests) + ")$"]
    result = subprocess.run(command, cwd=ROOT / "internal/cli", env=env, stdout=subprocess.PIPE, text=True,
                            user=account.pw_uid, group=account.pw_gid, extra_groups=[])
    print(result.stdout, flush=True)
    result.check_returncode()
    assert "--- SKIP:" not in result.stdout
    for name in tests:
        assert re.search(r"^--- PASS: " + name + r" ", result.stdout, re.M), name


if __name__ == "__main__":
    if not __debug__ or os.geteuid() != 0 or ROOT not in (Path("/tmp/mtci"), Path("/mtci")):
        raise SystemExit("For the ephemeral package workflow guests only")
    user = pwd.getpwnam("mtci")
    assert user.pw_uid > 0 and user.pw_shell == "/bin/sh"
    osname, target_arch, tag, revision = (ROOT / "target").read_text().splitlines()
    check_guest(osname, target_arch)
    exercise(osname, target_arch, tag, revision, user)
    integration(osname, tag, revision, user)
    print(f"Verified {osname}/{target_arch} at {tag} {revision}", flush=True)
