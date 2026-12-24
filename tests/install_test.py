#!/usr/bin/env python3
"""Offline black-box installer tests; all network calls and HOME are isolated."""
import argparse
from concurrent.futures import ThreadPoolExecutor
import fcntl
import hashlib
import io
import json
import os
from pathlib import Path
import platform
import shutil
import signal
import stat
import struct
import subprocess
import sys
import tarfile
import tempfile
import time
import unittest

ROOT = Path(__file__).resolve().parents[1]
API = "https://api.github.com/repos/example-org/renamed-cli"
LOCATOR = "https://api.github.com/repos/mobterm/mobterm-cli"
VERSION = "v1.2.3"  # Local fixture, never a published-version claim.
REQUEST_ID = "aca1c461-b782-4737-8a0f-b3c2ed009f83"
DIST = None
COMMIT = None
DIST_VERSION = "v0.0.0"


def executable_header(system, arch):
    if system != "darwin":
        machine = {"amd64": 62, "arm64": 183, "armv7": 40}[arch]
        header = b"\x7fELF" + bytes((1 if arch == "armv7" else 2, 1, 1, 9 if system == "freebsd" else 0))
        header += bytes(8) + bytes((2, 0, machine, 0))
        if arch == "armv7":
            header += bytes(19) + b"\x05\nbuild\tGOARM=7\n"
        return header
    cpu = 7 if arch == "amd64" else 12
    return bytes.fromhex("cf fa ed fe") + bytes((cpu, 0, 0, 1)) + bytes(4) + bytes((2, 0, 0, 0)) + bytes(4)


def targets():
    return json.loads((ROOT / "internal/cli/targets.json").read_text())


def native_target():
    return next((t["os"], t["arch"]) for t in targets()
                if t["os"] == platform.system().lower() and platform.machine() in t["machines"])


PAYLOAD = executable_header("linux", "amd64")
MOCK_CURL = r'''
import hashlib, json, os, pathlib, sys
from urllib.parse import urlsplit

env = os.environ
args = sys.argv[1:]
url = args[-1]
assets = pathlib.Path(env["ASSETS"])
fixtures = pathlib.Path(env["RELEASE_FIXTURES"])
repo = json.loads((fixtures / "release-repository.json").read_text())
release = json.loads((fixtures / "release-stable.json").read_text())
original = "https://api.github.com/repos/mobterm/mobterm-cli"
canonical = "https://api.github.com/repos/" + repo["full_name"]
cdn = "https://release-assets.githubusercontent.com:443/github-production-release-asset/"
with open(env["REQUESTS"], "a") as log:
    log.write(url + "\n")
assert args[0] == "-q" and "--globoff" in args and "-L" not in args
assert args[args.index("--proto") + 1] == "=https"
headers = pathlib.Path(args[args.index("-D") + 1])
destination = pathlib.Path(args[args.index("-o") + 1])
headers.write_text("")
version = env["FIXTURE_VERSION"]
release["tag_name"] = version
for item in release["assets"]:
    item["name"] = item["name"].replace("v1.2.3", version)
    path = assets / item["name"]
    if path.exists() and env.get("INCLUDE_DIGEST"):
        item["digest"] = "sha256:" + hashlib.sha256(path.read_bytes()).hexdigest()
redirect = ""
status = 200
body = b""
if url in (original, canonical):
    kind = "locator" if url == original else "repository"
    if url == original and env.get("MOVED"):
        redirect = canonical
    if url == canonical and env.get("REUSED"):
        repo["id"] += 1
    body = json.dumps(repo).encode()
elif url.startswith(canonical + "/releases/assets/") or url.startswith(cdn):
    assert "Accept: application/octet-stream" in args
    asset_id = int(urlsplit(url).path.split("/")[-1])
    item = next(a for a in release["assets"] if a["id"] == asset_id)
    kind = item["name"]
    if env.get("CDN") and url.startswith(canonical):
        redirect = cdn + str(asset_id) + "?temporary=signature"
    else:
        body = (assets / kind).read_bytes()
elif url in (canonical + "/releases/latest", canonical + "/releases/tags/" + version):
    kind = "release"
    assert "Accept: application/vnd.github+json" in args
    body = json.dumps(release).encode()
else:
    raise ValueError(url)
if kind == env.get("OVERRIDE_KIND"):
    if "OVERRIDE_BODY" in env:
        body = pathlib.Path(env["OVERRIDE_BODY"]).read_bytes()
    if "OVERRIDE_REDIRECT" in env:
        redirect = env["OVERRIDE_REDIRECT"]
    if "OVERRIDE_STATUS" in env:
        status = int(env["OVERRIDE_STATUS"])
        headers.write_text(env.get("OVERRIDE_HEADERS", ""))
if env.get("HTTP_FAIL") in ("all", kind):
    sys.exit(7)
if redirect:
    status = 302
    body = b""
destination.write_bytes(body)
if kind == env.get("OVERRIDE_KIND") and "CURL_EXIT" in env:
    sys.exit(int(env["CURL_EXIT"]))
print(status)
print(redirect)
'''


class InstallerTests(unittest.TestCase):
    installer = ROOT / "install.sh"

    def setUp(self):
        self.temp = tempfile.TemporaryDirectory(prefix="mobterm-install-test-")
        self.addCleanup(self.temp.cleanup)
        # The platform fixtures also simulate Linux on Darwin. Use the physical
        # temp path so a Darwin /var alias does not appear as a Linux symlink.
        self.root = Path(self.temp.name).resolve()
        self.home = self.root / "home with spaces"
        self.bin = self.root / "tools"
        self.assets = self.root / "assets"
        self.work = self.root / "tmp"
        for directory in (self.home, self.bin, self.assets, self.work):
            directory.mkdir()
        for tool in ("awk", "tar", "mktemp", "mkdir", "rmdir", "cat", "chmod", "mv", "rm", "gzip",
                     "sha256sum", "shasum", "sha256", "getfacl", "lockf", "wc", "tr", "cmp", "date", "od", "stat", "id", "perl", "flock", "mkfifo", "readlink", "link", "unlink"):
            source = shutil.which(tool)
            if source:
                (self.bin / tool).symlink_to(source)
        self.write_tool("curl", MOCK_CURL)
        self.write_tool("uname", 'import os, sys\nprint(os.environ["SYSTEM"] if sys.argv[1] == "-s" else os.environ["ARCH"])\n')
        self.env = dict(os.environ, HOME=str(self.home), TMPDIR=str(self.work),
                        PYTHONDONTWRITEBYTECODE="1",
                        PATH=str(self.bin), SYSTEM="Linux", ARCH="x86_64",
                        ASSETS=str(self.assets), FIXTURE_VERSION=VERSION,
                        RELEASE_FIXTURES=str(ROOT / "testdata"),
                        REQUESTS=str(self.root / "requests"),
                        CODEX_HOME=str(self.home / ".codex"),
                        CLAUDE_CONFIG_DIR=str(self.home / ".claude"),
                        OPENCODE_CONFIG_DIR=str(self.home / ".config/opencode"),
                        PI_CODING_AGENT_DIR=str(self.home / ".pi/agent"),
                        PI_PACKAGE_DIR="", MOBTERM_DEFER_INTEGRATIONS="",
                        MOBTERM_CONFIG_DIR=str(self.home / ".config/mobterm"))
        for name in (".codex/config.toml", ".claude/settings.json", ".config/mobterm/state.json",
                     ".ssh/config", ".profile", ".zshrc"):
            path = self.home / name
            path.parent.mkdir(parents=True, exist_ok=True)
            path.write_bytes(b"untouched test configuration\n")
            path.chmod(0o640)
        self.destination = self.home / ".local/bin/mobterm-cli"
        self.make_archive()
        # Header fixtures and foreign images cannot run on this host. Stub only
        # the final daemon command. Native service tests use the full installer.
        source = self.installer.read_text()
        self.assertEqual(source.count('"$destination" daemon adopt-'), 3)
        self.installer = self.root / "install.sh"
        self.installer.write_text(source.replace('"$destination" daemon adopt-', 'true daemon adopt-'))

    def write_tool(self, name, code):
        path = self.bin / name
        if path.is_symlink():
            path.unlink()
        path.write_text("#!" + sys.executable + "\n" + code)
        path.chmod(0o755)

    def make_archive(self, entries=None, system="linux", arch="amd64"):
        name = f"mobterm-cli_{VERSION}_{system}_{arch}.tar.gz"
        if entries is None:
            info = dict(version=VERSION, os=system, arch=arch, install_index=1, runtime_install=1)
            if system == "linux":
                info["runtime_system_upgrade"] = 1
            if arch == "armv7":
                info.update(goarch="arm", goarm="7")
            entries = [("mobterm-cli", tarfile.REGTYPE, executable_header(system, arch)),
                       ("LICENSE", tarfile.REGTYPE, b"license"),
                       ("build-info.json", tarfile.REGTYPE, json.dumps(info).encode())]
        with tarfile.open(self.assets / name, "w:gz", format=tarfile.USTAR_FORMAT) as archive:
            for filename, kind, data in entries:
                entry = tarfile.TarInfo(filename)
                entry.type, entry.mode = kind, 0o755
                if kind in (tarfile.SYMTYPE, tarfile.LNKTYPE):
                    entry.linkname = "LICENSE"
                else:
                    entry.size = len(data)
                archive.addfile(entry, io.BytesIO(data))
        self.update_checksums()

    def update_checksums(self):
        (self.assets / "checksums.txt").write_text("".join(
            f"{hashlib.sha256(path.read_bytes()).hexdigest()}  {path.name}\n"
            for path in sorted(self.assets.glob("*.tar.gz"))))

    def old_binary(self):
        self.destination.parent.mkdir(parents=True, exist_ok=True)
        self.destination.write_bytes(b"old executable")
        self.destination.chmod(0o755)
        image = self.destination.stat()
        meta = self.destination.parent / ".mobterm-install-v1"
        meta.mkdir(mode=0o700, exist_ok=True)
        record = meta / "image"
        record.write_text(f"{hashlib.sha256(self.destination.read_bytes()).hexdigest()} "
                          f".mobterm-cli-install.fixture {image.st_dev}:{image.st_ino}:{image.st_size}:{int(image.st_mtime)}\n")
        record.chmod(0o600)

    def home_snapshot(self):
        snapshot = {}
        for path in self.home.rglob("*"):
            mode = path.lstat().st_mode
            contents = (os.readlink(path) if stat.S_ISLNK(mode) else
                        path.read_bytes() if stat.S_ISREG(mode) else None)
            snapshot[path.relative_to(self.home).as_posix()] = (mode, contents)
        return snapshot

    def run_install(self, *args, success=True, stdin=False, extra_files=(), cleanup_expected=True):
        before = self.home_snapshot()
        command = [shutil.which("sh")]
        if stdin:
            command += ["-s", "--", *args]
        else:
            command += [str(self.installer), *args]
        result = subprocess.run(command, env=self.env, input=self.installer.read_bytes() if stdin else None,
                                capture_output=True, timeout=30)
        if success:
            self.assertEqual(result.returncode, 0, result.stderr.decode())
        else:
            self.assertNotEqual(result.returncode, 0, result.stdout.decode())
        if cleanup_expected:
            self.assertEqual(list(self.work.iterdir()), [], "temporary downloads leaked")
            self.assertEqual({path.relative_to(self.home).as_posix()
                              for path in self.home.glob(".local/bin/.mobterm-cli-install.*")},
                             {name for name in before if name.startswith(".local/bin/.mobterm-cli-install.")},
                             "staged binary leaked or historical file removed")
        after = self.home_snapshot()
        for name, original in before.items():
            if success and name in (".local/bin/mobterm-cli", ".local/bin/.mobterm-install-v1/image"):
                continue
            self.assertEqual(after.get(name), original, f"existing user path changed: {name}")
        self.assertLessEqual(set(after) - set(before),
                             {".local", ".local/bin", ".local/bin/mobterm-cli", ".local/bin/.mobterm-install-v1", ".local/bin/.mobterm-install-v1/image"} | set(extra_files),
                             "unexpected user path created")
        return result

    def assert_preserved(self, *args):
        result = self.run_install(*args, success=False)
        self.assertEqual(self.destination.read_bytes(), b"old executable")
        self.assertEqual(self.destination.stat().st_mode & 0o777, 0o755)
        return result

    def test_platforms_latest_fixed_and_repeat(self):
        for system, machine, target_system, target_arch in (
            ("Linux", "x86_64", "linux", "amd64"), ("Linux", "aarch64", "linux", "arm64"),
            ("Darwin", "x86_64", "darwin", "amd64"), ("Darwin", "arm64", "darwin", "arm64"),
            ("Linux", "arm64", "linux", "arm64")):
            with self.subTest(system=system, machine=machine):
                self.env.update(SYSTEM=system, ARCH=machine)
                self.make_archive(system=target_system, arch=target_arch)
                for args in ((), ("--version", VERSION), ("--version", VERSION)):
                    self.env["PATH"] = str(self.bin)  # PATH hint needed
                    result = self.run_install(*args, stdin=True)
                    output = result.stdout.decode()
                    self.assertIn(VERSION, output)
                    self.assertIn(str(self.destination), output)
                    self.assertIn('"' + str(self.destination) + '" version', output)
                    self.assertIn("PATH does not include", output)
                    self.assertEqual(self.destination.read_bytes(), executable_header(target_system, target_arch))
                    self.assertEqual(self.destination.stat().st_mode & 0o777, 0o755)
                    urls = Path(self.env["REQUESTS"]).read_text().splitlines()
                    asset_id = 101 + (2 if target_system == "darwin" else 0) + (target_arch == "arm64")
                    self.assertEqual(urls[-2:], [API + "/releases/assets/105", API + f"/releases/assets/{asset_id}"])
                self.env["PATH"] += ":" + str(self.destination.parent)
                self.assertNotIn("PATH does not include", self.run_install("--version", VERSION).stdout.decode())

    def freebsd_tools(self):
        if platform.system() == "FreeBSD":
            return
        acl = self.bin / "getfacl"
        acl.unlink(missing_ok=True)
        acl.write_text("""#!/bin/sh
printf '%s\\n' "${ACL:-user::rwx
group::r-x
other::r-x}"
""")
        acl.chmod(0o755)
        self.write_tool("lockf", "import fcntl,sys\nfcntl.flock(int(sys.argv[-1]), fcntl.LOCK_EX | fcntl.LOCK_NB)")

    def arm_cpu_fixture(self):
        # These tests replace uname. Supply the matching kernel evidence
        # without a production environment override for either /proc file.
        self.installer.write_text(self.installer.read_text()
                                  .replace("/proc/self/auxv", '"$ASSETS/auxv"')
                                  .replace("/proc/cpuinfo", '"$ASSETS/cpuinfo"'))
        (self.assets / "cpuinfo").write_text("Features : half vfp vfpv3\n")

    def test_arm_hardware_before_download(self):
        self.arm_cpu_fixture()
        self.env.update(SYSTEM="Linux", ARCH="armv7l")
        self.make_archive(arch="armv7")
        auxv, cpuinfo = self.assets / "auxv", self.assets / "cpuinfo"
        def caps(bits):
            return struct.pack("<6I", 6, 4096, 16, bits, 0, 0)
        for evidence, features in ((None, None), (b"", ""), (None, "CPU architecture : 7"),
                                   (None, "Features : half vfp"), (caps(64), "Features : vfp vfpv3"),
                                   (caps(8192), None), (None, "Features : vfp vfpv3\nFeatures : half vfp")):
            with self.subTest(evidence=evidence, features=features):
                auxv.unlink(missing_ok=True)
                cpuinfo.unlink(missing_ok=True)
                if evidence is not None:
                    auxv.write_bytes(evidence)
                if features is not None:
                    cpuinfo.write_text(features)
                result = self.run_install("--request-id", REQUEST_ID, success=False)
                self.assertIn(b"before_replace armv7_vfp", result.stderr)
                self.assertFalse(Path(self.env["REQUESTS"]).exists())
                self.assertFalse((self.home / ".local").exists())
        cpuinfo.unlink()
        auxv.write_bytes(caps(64 | 8192))
        self.run_install()
        self.env["ARCH"] = "armv8l"
        auxv.unlink()
        cpuinfo.write_text("Features : vfp vfpv3d16\n")
        self.run_install()

    def test_distribution_aliases_and_expected_platform(self):
        self.arm_cpu_fixture()
        self.freebsd_tools()
        for target in targets():
            system, arch = target["os"], target["arch"]
            self.make_archive(system=system, arch=arch)
            for machine in target["machines"]:
                with self.subTest(system=system, machine=machine):
                    self.env.update(SYSTEM="FreeBSD" if system == "freebsd" else system.title(), ARCH=machine)
                    output = self.run_install("--expected-platform", system+"/"+arch, stdin=True)
                    self.assertIn(f"({system}/{arch})", output.stdout.decode())
                    self.assertEqual(self.destination.read_bytes(), executable_header(system, arch))
        result = self.run_install("--expected-platform", "linux/amd64", "--request-id", REQUEST_ID, success=False)
        self.assertIn(b"before_replace target_changed", result.stderr)

    def test_new_target_missing_or_wrong(self):
        self.arm_cpu_fixture()
        self.old_binary()
        self.freebsd_tools()
        doc = json.loads((ROOT / "testdata/release-stable.json").read_text())
        doc["assets"] = [a for a in doc["assets"] if "_armv7." not in a["name"]]
        self.override("release", doc)
        # Missing archives invalidate the release even for other targets.
        self.assert_marker("before_replace", "release_unavailable")
        self.env.update(SYSTEM="Linux", ARCH="armv7l")
        self.assert_marker("before_replace", "release_unavailable")
        del self.env["OVERRIDE_KIND"], self.env["OVERRIDE_BODY"]
        arm = executable_header("linux", "armv7")
        for data in (arm.replace(b"GOARM=7", b"GOARM=6"), arm[:39]+b"\x04"+arm[40:], executable_header("linux", "arm64")):
            self.make_archive([("mobterm-cli", tarfile.REGTYPE, data)], arch="armv7")
            self.assert_marker("before_replace", "integrity")
        self.env.update(SYSTEM="FreeBSD", ARCH="amd64")
        self.make_archive([("mobterm-cli", tarfile.REGTYPE, PAYLOAD)], system="freebsd")
        self.assert_marker("before_replace", "integrity")
        self.make_archive(system="freebsd")
        if platform.system() != "FreeBSD":
            (self.bin / "getfacl").unlink()
            self.run_install()
            self.assertEqual(self.destination.read_bytes(), executable_header("freebsd", "amd64"))

    def test_package_metadata_before_replacement(self):
        self.old_binary()
        for info in (b'{"os":"freebsd"}', b'{"arch":"armv7"}', b'{"schema":2}', b'{"version":"v2.3.4"}',
                     b'{"runtime_install":0,"runtime_install":1}',
                     b'{"runtime_system_upgrade":1}',
                     b'{"runtime_system_upgrade":1,"runtime_system_upgrade":0}',
                     b'{"runtime_system_upgrade":"1"}'):
            self.make_archive([("mobterm-cli", tarfile.REGTYPE, PAYLOAD), ("build-info.json", tarfile.REGTYPE, info)])
            self.assert_marker("before_replace", "integrity")
        self.make_archive([("mobterm-cli", tarfile.REGTYPE, PAYLOAD),
                           ("build-info.json", tarfile.REGTYPE, b'{"other":{"runtime_install":1,"runtime_system_upgrade":1}}')])
        self.assert_marker("before_replace", "integrity")
        self.make_archive([("mobterm-cli", tarfile.REGTYPE, PAYLOAD)])
        self.assert_marker("before_replace", "integrity")
        self.make_archive()
        self.run_install("--version", VERSION)

    def test_system_upgrade_requires_exact_manager_refusal(self):
        # An explicit user-service install cannot invoke a system manager.
        self.old_binary()
        self.destination.write_text("""#!/bin/sh
[ "$1 $2" = "daemon install-update" ] || exit 2
printf '%s\\n' "$REPLY"
exit 1
""")
        image = self.destination.stat()
        identity = f"{image.st_dev}:{image.st_ino}:{image.st_size}:{int(image.st_mtime)}"
        digest = hashlib.sha256(self.destination.read_bytes()).hexdigest()
        record = self.destination.parent / ".mobterm-install-v1/image"
        record.write_text(f"{digest} .mobterm-cli-install.fixture {identity}\n")
        registry = tempfile.TemporaryDirectory(dir=Path("/tmp").resolve())
        self.addCleanup(registry.cleanup)
        scope = Path(registry.name) / hashlib.sha256(os.fsencode(self.destination)).hexdigest()
        scope.mkdir(mode=0o700)
        (scope / "manager").write_text(digest + "\n")
        (scope / "manager").chmod(0o600)
        source = self.installer.read_text().replace("registry=/tmp/mobterm-runtime-$runtime_uid",
                                                    'registry="$TEST_REGISTRY"')
        self.installer = self.root / "installer.sh"
        self.installer.write_text(source)
        self.env["TEST_REGISTRY"] = registry.name
        denial = '{"error":"runtime_service_administrator_required","ok":false,"v":1}'
        for reply in (denial, denial + "\nextra", denial.replace("administrator_required", "unverified")):
            with self.subTest(reply=reply):
                self.env["REPLY"] = reply
                result = self.run_install("--user-service", "--request-id", REQUEST_ID, success=False)
                self.assertEqual(b"before_replace administrator_required" in result.stderr, reply == denial)

    def test_bsd_sha256_fallback(self):
        for name in ("sha256sum", "shasum"):
            (self.bin / name).unlink(missing_ok=True)
        if platform.system() != "FreeBSD":
            self.write_tool("sha256", "import hashlib,sys\nassert sys.argv[1]=='-q'\nprint(hashlib.sha256(open(sys.argv[2],'rb').read()).hexdigest())")
        self.run_install("--version", VERSION)

    def test_shasum_fallback(self):
        if not (self.bin / "shasum").exists():
            self.skipTest("shasum unavailable on this host")
        (self.bin / "sha256sum").unlink(missing_ok=True)
        self.run_install("--version", VERSION)

    def test_no_sha_tool(self):
        self.old_binary()
        for tool in ("sha256sum", "shasum", "sha256"):
            (self.bin / tool).unlink(missing_ok=True)
        self.assert_preserved()
        self.assertFalse(Path(self.env["REQUESTS"]).exists())

    def test_optional_agent_selection(self):
        # The foreign image fixture cannot execute. Record the exact additional
        # command the installer would run after successful daemon adoption.
        self.installer.write_text(self.installer.read_text().replace(
            '"$destination" hooks ', 'echo hooks '))
        for args, expected in (((), None), (("--agents", "none"), None),
                               (("--agents", "claude,pi"), "claude,pi"),
                               (("--agents", "all"), "codex,claude,opencode,pi,antigravity,omp")):
            output = self.run_install(*args, stdin=True).stdout.decode()
            commands = [line for line in output.splitlines() if line.startswith("hooks ")]
            self.assertEqual(commands, [] if expected is None else ["hooks reconcile --agents " + expected])
            if expected is None:
                self.assertIn("hooks choose", output)
        self.env["MOBTERM_DEFER_INTEGRATIONS"] = "1"
        self.assertNotIn(b"hooks reconcile", self.run_install("--agents","all").stdout)

    def test_invalid_agent_selection(self):
        for names in ("", ",pi", "pi,", "pi,pi", "pi,all", "codex,unknown", "pi, claude", "codex;true"):
            with self.subTest(names=names):
                self.run_install("--agents", names, success=False, stdin=True)
                self.assertFalse(Path(self.env["REQUESTS"]).exists())

    def test_invalid_arguments_and_versions(self):
        self.old_binary()
        if platform.system() == "Darwin":
            self.env.setdefault("LC_ALL", "en_US.UTF-8")
        for args in (("--version",), ("--pair", "secret"), ("--version", ""),
                     ("--version", "v01.2.3"), ("--version", "1.2.3"),
                     ("--version", "v1.2.3-rc1"), ("--version", "v1.2.3\nv2.3.4"),
                     ("--version", "v1.2.3; touch /tmp/unexpected"),
                     ("--version", VERSION, "--version", VERSION), ("--expected-release-id", "74"),
                     ("--version", VERSION, "--expected-release-id", "01"),
                     ("--version", VERSION, "--expected-release-id", "1e2"),
                     ("--expected-install-state", "absent", "--expected-install-state", "absent"),
                     ("--expected-install-state", "a" * 63), ("--expected-install-state", "A" * 64),
                     ("--expected-install-state", "ä" * 64),
                     ("--request-id", "invalid"), ("--request-id", "-"*36),
                     ("--request-id", REQUEST_ID, "--request-id", REQUEST_ID)):
            with self.subTest(args=args):
                requests = Path(self.env["REQUESTS"])
                requests.unlink(missing_ok=True)
                self.assertIn(b"Usage:", self.assert_preserved(*args).stderr)
                self.assertFalse(requests.exists())

    def test_unknown_platforms(self):
        self.old_binary()
        for system, arch in (("FreeBSD", "armv7l"), ("Linux", "i686"), ("Darwin", "riscv64"),
                             ("Linux", "armv6l"), ("Linux", "arm"), ("Linux", "armv7b"), ("Darwin", "armv7l")):
            with self.subTest(system=system, arch=arch):
                self.env.update(SYSTEM=system, ARCH=arch)
                self.assert_preserved()
        self.assertFalse(Path(self.env["REQUESTS"]).exists())

    def test_interrupted_installer_input(self):
        self.old_binary()
        before = self.home_snapshot()
        # A truncated stream after the replacement statement must never
        # publish a binary without the matching ownership record.
        source = self.installer.read_bytes().split(b"committed=1\nif [ -d", 1)
        self.assertEqual(len(source), 2)
        result = subprocess.run([shutil.which("sh"), "-s"], env=self.env, input=source[0],
                                capture_output=True, timeout=30)
        self.assertNotEqual(result.returncode, 0)
        self.assertEqual(self.home_snapshot(), before)
        self.assertFalse(Path(self.env["REQUESTS"]).exists())

    def test_download_retry(self):
        self.write_tool("curl", MOCK_CURL.replace("destination.write_bytes(body)", """
if kind == env["FLAKY"] and pathlib.Path(env["REQUESTS"]).read_text().splitlines().count(url) == 1:
    destination.write_bytes(b"partial")
    print(env["STATUS"])
    print("")
    sys.exit(int(env["EXIT"]))
destination.write_bytes(body)
"""))
        requests = Path(self.env["REQUESTS"])
        for kind, status, exit_code in (("release", 502, 0), ("checksums.txt", 200, 18),
                                        (f"mobterm-cli_{VERSION}_linux_amd64.tar.gz", "000", 7)):
            with self.subTest(kind=kind):
                self.env.update(FLAKY=kind, STATUS=str(status), EXIT=str(exit_code))
                requests.write_text("")
                self.run_install("--version", VERSION, "--request-id", REQUEST_ID, stdin=True)
                self.assertEqual(self.destination.read_bytes(), PAYLOAD)
                paths = requests.read_text().splitlines()
                self.assertEqual(len(paths), 6)
                self.assertEqual(len(set(paths)), 5)
        self.write_tool("curl", MOCK_CURL)
        self.env.update(OVERRIDE_KIND="release")
        for status, headers, attempts, code in ((503, "", 2, "network"), (504, "Retry-After: 60", 1, "network"),
                                               (429, "", 1, "rate_limited")):
            self.old_binary()
            requests.write_text("")
            self.env.update(OVERRIDE_STATUS=str(status), OVERRIDE_HEADERS=headers)
            self.assert_marker("before_replace", code)
            self.assertEqual(requests.read_text().splitlines().count(API + "/releases/tags/" + VERSION), attempts)

    def test_http_failures(self):
        self.old_binary()
        for failure in ("all", "checksums.txt", f"mobterm-cli_{VERSION}_linux_amd64.tar.gz"):
            with self.subTest(failure=failure):
                self.env["HTTP_FAIL"] = failure
                self.assert_preserved()

    def assert_marker(self, phase, code):
        result = self.assert_preserved("--version", VERSION, "--expected-release-id", "74", "--request-id", REQUEST_ID)
        markers = [line for line in result.stderr.decode().splitlines() if line.startswith("MOBTERM_CLI_INSTALL_ERROR")]
        self.assertEqual(markers, [f"MOBTERM_CLI_INSTALL_ERROR_V1 {REQUEST_ID} {phase} {code}"])
        return result

    def override(self, kind, content):
        path = self.root / "metadata.json"
        path.write_bytes(content if isinstance(content, bytes) else json.dumps(content).encode())
        self.env.update(OVERRIDE_KIND=kind, OVERRIDE_BODY=str(path))

    def test_confirmed_release_after_transfer(self):
        self.env.update(MOVED="1", CDN="1", INCLUDE_DIGEST="1")
        result = self.run_install("--version", VERSION, "--request-id", REQUEST_ID, "--expected-release-id", "74", stdin=True)
        self.assertIn(f"Installed mobterm-cli {VERSION}", result.stdout.decode())
        requests = Path(self.env["REQUESTS"]).read_text().splitlines()
        self.assertEqual(requests[:2], [LOCATOR, API])
        self.assertNotIn(API + "/releases/latest", requests)
        self.assertIn(API + "/releases/tags/" + VERSION, requests)
        self.assertIn("https://release-assets.githubusercontent.com:443/github-production-release-asset/101?temporary=signature", requests)
        self.assertNotIn(b"signature", result.stdout + result.stderr)

    def test_release_identity_and_schema(self):
        self.old_binary()
        release = json.loads((ROOT / "testdata/release-stable.json").read_text())
        for field, val, code in (
                ("url", API + "/releases/75", "source_mismatch"),
                ("id", 75, "source_mismatch"), ("tag_name", "v1.2.4", "source_mismatch"),
                ("draft", True, "release_unavailable"), ("prerelease", True, "release_unavailable"),
                ("draft", 0, "metadata"), ("assets", {}, "metadata")):
            with self.subTest(field=field, val=val):
                doc = dict(release, **{field: val})
                if field == "id":
                    doc["url"] = API + "/releases/75"
                self.override("release", doc)
                self.assert_marker("before_replace", code)
        for field in ("draft", "prerelease", "id"):
            with self.subTest(absent=field):
                self.override("release", {key: val for key, val in release.items() if key != field})
                self.assert_marker("before_replace", "metadata")
        for raw in (b'{"id":1416491919,"\\u0069d":1416491919}', b'{"owner":{"id":1416491919}}',
                    b'{"id":true,"full_name":"example-org/renamed-cli"}',
                    b'{"id":"1416491919","full_name":"example-org/renamed-cli"}',
                    b'{"id":', b'{"nested":{"id":10}, "id": }',
                    b'[]', b'{"oops":"\\u0xx0"}', b'{"bad":"\xff"}',
                    b'{"id":1416491919,"full_name":"example-org/renamed-cli"}\x00extra'):
            with self.subTest(raw=raw[:60]):
                self.override("locator", raw)
                self.assert_marker("before_replace", "metadata")
        self.override("locator", b'{"notes":[{"id":"ignore me"}],"id":17,"owner":{"id":1416491919},"full_name":"example-org/renamed-cli"}')
        self.assert_marker("before_replace", "source_mismatch")
        self.override("locator", b'{"\\u0069d":1416491919,"notes":["\\uD83D\\uDE00",true,null,1.0e2,{"assets":7}], "full_name":"example-org\\/renamed-cli"}')
        self.run_install("--version", VERSION)
        self.env["REUSED"] = "1"
        self.old_binary()
        self.assert_marker("before_replace", "source_mismatch")

    def test_download_size_failure_codes(self):
        self.old_binary()
        for kind, limit, code in (("locator", 262144, "metadata"), ("checksums.txt", 16384, "integrity")):
            for count, exit_code, expected in (
                    (limit + 1, 0, code), (2 * limit + 1, 23, code),
                    (0, 63, code), (limit, 23, "network")):
                with self.subTest(kind=kind, count=count, exit_code=exit_code):
                    self.override(kind, b" " * count)
                    self.env["CURL_EXIT"] = str(exit_code)
                    self.assert_marker("before_replace", expected)

    def test_release_assets_and_digests(self):
        self.old_binary()
        for key, val, code in (
                ("url", "https://api.github.com/repos/other/cli/releases/assets/101", "source_mismatch"),
                ("url", API + "/releases/assets/102", "source_mismatch"),
                ("id", "101", "metadata"), ("id", 0, "metadata"),
                ("name", "checksums.txt", "metadata"), ("name", "other.tar.gz", "release_unavailable"),
                ("digest", "sha256:bad", "metadata"), ("digest", "sha256:" + "0"*64, "integrity")):
            with self.subTest(key=key, val=val):
                doc = json.loads((ROOT / "testdata/release-stable.json").read_text())
                doc["assets"][0][key] = val
                self.override("release", doc)
                self.assert_marker("before_replace", code)
        doc = json.loads((ROOT / "testdata/release-stable.json").read_text())
        doc["assets"][-1]["digest"] = "sha256:" + "1"*64
        self.override("release", doc)
        self.assert_marker("before_replace", "integrity")

    def test_each_redirect_and_http_error(self):
        self.old_binary()
        for kind, url in (
                ("release", "https://objects.githubusercontent.com/meta"),
                ("locator", "https://github.com/new/repo"),
                ("checksums.txt", "http://github.com/pkg"),
                ("checksums.txt", "https://api.github.com@elsewhere.invalid/pkg"),
                ("checksums.txt", "https://user@github.com/pkg"),
                ("checksums.txt", "https://example.invalid/pkg?temporary=secret"),
                ("checksums.txt", "https://api.github.com:444/pkg"),
                ("checksums.txt", API + "/releases/assets/105")):
            with self.subTest(kind=kind, redirect=url):
                self.env.update(OVERRIDE_KIND=kind, OVERRIDE_REDIRECT=url)
                self.assert_marker("before_replace", "source_mismatch")
                if url != API + "/releases/assets/105":
                    self.assertNotIn(url, Path(self.env["REQUESTS"]).read_text().splitlines())
        del self.env["OVERRIDE_REDIRECT"]
        for kind, status, headers, code in (
                ("locator", 404, "", "source_mismatch"), ("release", 404, "", "release_unavailable"),
                ("release", 429, "", "rate_limited"), ("release", 403, "X-RateLimit-Remaining: 0\r\n", "rate_limited"),
                ("release", 403, "", "network"), ("checksums.txt", 503, "", "network")):
            with self.subTest(kind=kind, status=status, headers=headers):
                self.env.update(OVERRIDE_KIND=kind, OVERRIDE_STATUS=str(status), OVERRIDE_HEADERS=headers)
                self.assert_marker("before_replace", code)

    def test_secondary_rate_limit_response(self):
        self.old_binary()
        self.env.update(OVERRIDE_STATUS="403", OVERRIDE_HEADERS="X-RateLimit-Remaining: 12\r\n")
        message = "You have exceeded a secondary rate limit"
        detail = "private-server-detail"
        body = json.dumps({"message": f"{message}. {detail}"}).encode()
        padded = body.ljust(8192)
        for response, expected in (
                (body, "rate_limited"), (padded, "rate_limited"),
                ({"message": "YOU HAVE TRIGGERED A SECONDARY RATE LIMIT"}, "rate_limited"),
                ({"message": "Access denied.", "documentation": message}, "network"),
                ({"error": {"message": message}}, "network"), ({"message": [message]}, "network"),
                ({"message": "See documentation: " + message}, "network"),
                ({"message": message + "er"}, "network"),
                (b'{"message":"denied","\\u006dessage":"' + message.encode() + b'"}', "network"),
                (body[:-1], "network"), (padded + b" ", "network")):
            with self.subTest(response=str(response)[:90], expected=expected):
                self.override("release", response)
                result = self.assert_marker("before_replace", expected)
                self.assertNotIn(detail.encode(), result.stdout + result.stderr)
        self.override("checksums.txt", body)
        self.assert_marker("before_replace", "rate_limited")
        self.env["CDN"] = "1"
        result = self.assert_marker("before_replace", "network")
        self.assertNotIn(detail.encode(), result.stdout + result.stderr)

    def test_wrong_platform_and_mv_phase(self):
        self.old_binary()
        self.make_archive([("mobterm-cli", tarfile.REGTYPE, executable_header("darwin", "amd64"))])
        self.assert_marker("before_replace", "integrity")
        self.make_archive()
        self.intercept_tool("mv", 'sys.exit(37)')
        self.assert_marker("unknown", "storage")

    def test_bad_checksums(self):
        self.old_binary()
        path = self.assets / "checksums.txt"
        good = path.read_text()
        name = f"mobterm-cli_{VERSION}_linux_amd64.tar.gz"
        for contents in ("", good + good, "0" * 64 + "  " + name + "\n",
                         "xyz  " + name + "\n", "a" * 63 + "  " + name + "\n",
                         good.strip() + " unexpected\n", good + "xyz  " + name + "\n"):
            with self.subTest(contents=contents):
                path.write_text(contents)
                self.assert_preserved()
        path.write_text(good.replace("  " + name, " *" + name))
        self.run_install()

    def test_unsafe_archives(self):
        self.old_binary()
        regular = ("mobterm-cli", tarfile.REGTYPE, PAYLOAD)
        for entries in (
            [("LICENSE", tarfile.REGTYPE, b"license")],
            [("mobterm-cli", tarfile.REGTYPE, b"")], [regular, regular],
            [regular, ("../escape", tarfile.REGTYPE, b"bad")],
            [regular, ("/absolute", tarfile.REGTYPE, b"bad")],
            [regular, ("nested/file", tarfile.REGTYPE, b"bad")],
            [regular, ("unexpected.sh", tarfile.REGTYPE, b"bad")],
            [("mobterm-cli", tarfile.SYMTYPE, b"")],
            [("mobterm-cli", tarfile.LNKTYPE, b"")],
            [("mobterm-cli", tarfile.DIRTYPE, b"")],
            [("mobterm-cli", tarfile.FIFOTYPE, b"")],
            [regular, ("LICENSE", tarfile.SYMTYPE, b"")]):
            with self.subTest(entries=[(name, kind) for name, kind, _ in entries]):
                self.make_archive(entries)
                self.assert_preserved()
        self.assertFalse((self.root / "escape").exists())

    def test_corrupt_archive(self):
        self.old_binary()
        path = self.assets / f"mobterm-cli_{VERSION}_linux_amd64.tar.gz"
        for data in (b"not gzip", path.read_bytes()[:40]):
            with self.subTest(data_length=len(data)):
                path.write_bytes(data)
                self.update_checksums()  # Integrity passes; archive validation must fail.
                self.assert_preserved()

    def test_destination_types(self):
        self.destination.parent.mkdir(parents=True)
        for target in (self.root / "missing", self.home / ".profile", self.work):
            with self.subTest(target=target):
                self.destination.symlink_to(target)
                self.run_install(success=False)
                self.assertTrue(self.destination.is_symlink())
                self.destination.unlink()
        self.destination.mkdir()
        self.run_install(success=False)
        self.destination.rmdir()
        os.mkfifo(self.destination)
        self.run_install(success=False)
        self.destination.unlink()

    def test_confirmation_binds_installation_across_download(self):
        local = self.home / ".local"
        record = self.destination.parent / ".mobterm-install-v1/image"
        # The second install has the same version and bytes, and a different
        # generation and file ID. Move its complete layout during the fetch.
        for state in ("absent", "installed"):
            with self.subTest(state=state):
                self.write_tool("curl", MOCK_CURL)
                self.run_install("--expected-install-state", "absent")
                replacement = self.root / "incoming"
                expected_record = record.read_bytes()
                expected_inode = self.destination.stat().st_ino
                local.rename(replacement)
                expectation = "absent"
                if state == "installed":
                    self.run_install("--expected-install-state", "absent")
                    expectation = hashlib.sha256(record.read_bytes()).hexdigest()
                    self.assertNotEqual(record.read_bytes(), expected_record)
                self.write_tool("curl", MOCK_CURL + """
if kind.endswith(".tar.gz"):
    target = pathlib.Path(env["HOME"]) / ".local"
    if target.exists():
        target.rename(target.parent.parent / "previous")
    (target.parent.parent / "incoming").rename(target)
""")
                r = subprocess.run([shutil.which("sh"), str(ROOT / "install.sh"),
                                    "--expected-install-state", expectation, "--request-id", REQUEST_ID],
                                   env=self.env, capture_output=True, timeout=30)
                self.assertNotEqual(r.returncode, 0)
                self.assertIn(f"{REQUEST_ID} before_replace target_changed".encode(), r.stderr)
                self.assertEqual(self.destination.read_bytes(), PAYLOAD)
                self.assertEqual(self.destination.stat().st_ino, expected_inode)
                self.assertEqual(record.read_bytes(), expected_record)
                self.assertEqual(list(record.parent.iterdir()), [record])
                self.assertEqual(list(self.work.iterdir()), [])
                shutil.rmtree(local)

    def test_confirmed_update_rechecks_locked_provenance(self):
        self.old_binary()
        record = self.destination.parent / ".mobterm-install-v1/image"
        original = record.read_bytes()
        expected = hashlib.sha256(original).hexdigest()
        # The binary itself stays unchanged. A different registration of the
        # exact same bytes cannot authorize use of the old confirmation.
        self.intercept_tool("mkfifo", """
record = pathlib.Path(os.environ["HOME"], ".local/bin/.mobterm-install-v1/image")
record.write_bytes(record.read_bytes().replace(b"install.fixture", b"install.updated"))
""")
        r = subprocess.run([shutil.which("sh"), str(ROOT / "install.sh"),
                            "--expected-install-state", expected, "--request-id", REQUEST_ID],
                           env=self.env, capture_output=True, timeout=30)
        self.assertNotEqual(r.returncode, 0)
        self.assertIn(f"{REQUEST_ID} before_replace target_changed".encode(), r.stderr)
        self.assertEqual(self.destination.read_bytes(), b"old executable")
        self.assertEqual(record.read_bytes(), original.replace(b"install.fixture", b"install.updated"))
        self.assertFalse(list(self.destination.parent.glob(".mobterm-cli-install.*")))
        self.restore_tool("mkfifo")
        self.run_install("--expected-install-state", hashlib.sha256(record.read_bytes()).hexdigest())
        self.assertEqual(self.destination.read_bytes(), PAYLOAD)

    def test_install_directory_alias_and_confirmed_target(self):
        external = self.root / "bin target"
        external.mkdir()
        self.destination.parent.parent.mkdir()
        self.destination.parent.symlink_to(external, target_is_directory=True)
        self.run_install("--expected-install-dir", str(self.root / "different"), success=False)
        self.assertEqual(list(external.iterdir()), [])
        expected = "absent"
        for _ in range(2):
            self.run_install("--expected-install-dir", str(external), "--expected-install-state", expected)
            self.assertTrue(self.destination.parent.is_symlink())
            self.assertEqual((external / "mobterm-cli").read_bytes(), PAYLOAD)
            expected = hashlib.sha256((external / ".mobterm-install-v1/image").read_bytes()).hexdigest()
        (external / "mobterm-cli").unlink()
        (external / ".mobterm-install-v1/image").unlink()
        (external / ".mobterm-install-v1").rmdir()
        self.destination.parent.unlink()
        self.destination.parent.parent.rmdir()
        self.destination.parent.parent.symlink_to(external, target_is_directory=True)
        self.run_install("--expected-install-dir", str(external / "bin"))
        self.assertEqual(self.destination.read_bytes(), PAYLOAD)

    def test_first_install_without_replacement_tools(self):
        (self.bin / "mkfifo").unlink(missing_ok=True)
        self.run_install(stdin=True)
        self.assertEqual(self.destination.read_bytes(), PAYLOAD)

    def test_group_writable_bin_install_and_update(self):
        self.home.chmod(0o700)
        directory = self.destination.parent
        directory.parent.mkdir(mode=0o700)
        directory.mkdir()
        directory.chmod(0o775)
        self.run_install(stdin=True)
        record = directory / ".mobterm-install-v1/image"
        record.parent.chmod(0o775)
        record.chmod(0o664)
        self.run_install("--expected-install-state", hashlib.sha256(record.read_bytes()).hexdigest())
        self.assertEqual(self.destination.read_bytes(), PAYLOAD)
        self.assertEqual(stat.S_IMODE(directory.stat().st_mode), 0o775)
        self.assertEqual(record.parent.stat().st_mode & 0o777, 0o775)

    def test_install_directory_alias_preserves_shared_route(self):
        target = self.root / "private bin"
        shared = self.root / "shared"
        target.mkdir()
        shared.mkdir()
        intermediary = shared / "bin"
        intermediary.symlink_to(target, target_is_directory=True)
        self.destination.parent.parent.mkdir()
        self.destination.parent.symlink_to(intermediary, target_is_directory=True)
        shared.chmod(0o777)
        self.run_install("--expected-install-dir", str(target))
        self.assertEqual(stat.S_IMODE(shared.stat().st_mode), 0o777)
        self.assertEqual(self.destination.read_bytes(), PAYLOAD)
        self.assertTrue(intermediary.is_symlink())

    @unittest.skipUnless(platform.system() == "Darwin", "requires native Darwin ACLs")
    def test_install_directory_alias_native_acl(self):
        system, arch = native_target()
        self.env.update(SYSTEM=platform.system(), ARCH=platform.machine())
        self.make_archive(system=system, arch=arch)
        target = self.root / "ACL bin"
        target.mkdir(mode=0o700)
        parent = self.destination.parent.parent
        parent.mkdir(mode=0o700)
        self.destination.parent.symlink_to(target, target_is_directory=True)
        for directory in (parent, target):
            with self.subTest(directory=directory.name):
                try:
                    subprocess.run(["/bin/chmod", "+a", "everyone allow delete_child", directory], check=True)
                    self.assertEqual(directory.stat().st_mode & 0o022, 0)
                    self.run_install("--expected-install-dir", str(target))
                    self.assertEqual(self.destination.read_bytes(), executable_header(system, arch))
                finally:
                    subprocess.run(["/bin/chmod", "-N", directory], check=True)
        owner = subprocess.check_output(["/usr/bin/id", "-un"], text=True).strip()
        try:
            for ace in ("everyone deny writeextattr", "everyone allow list,search,readattr",
                        f"user:{owner} allow add_file,delete_child"):
                subprocess.run(["/bin/chmod", "+a", ace, target], check=True)
            self.run_install("--expected-install-dir", str(target))
            self.assertEqual(self.destination.read_bytes(), executable_header(system, arch))
        finally:
            subprocess.run(["/bin/chmod", "-N", target], check=True)

    @unittest.skipUnless(platform.system() == "Linux", "requires native POSIX ACLs")
    def test_install_directory_alias_posix_acl_mask(self):
        import errno
        target = self.root / "ACL bin"
        target.mkdir(mode=0o700)
        self.destination.parent.parent.mkdir()
        self.destination.parent.symlink_to(target, target_is_directory=True)
        # Extended ACL group-class mode bits represent the mask, including
        # the maximum effective rights of the named user.
        for mask in (7, 5):
            entries = [(1, 7, 0xffffffff), (2, 7, 65533), (4, 0, 0xffffffff),
                       (16, mask, 0xffffffff), (32, 0, 0xffffffff)]
            acl = struct.pack("<I", 2) + b"".join(struct.pack("<HHI", *entry) for entry in entries)
            try:
                os.setxattr(target, "system.posix_acl_access", acl)
            except OSError as error:
                if error.errno == errno.EOPNOTSUPP:
                    self.skipTest("fixture filesystem does not support POSIX ACLs")
                raise
            self.assertEqual((target.stat().st_mode >> 3) & 7, mask)
            self.run_install("--expected-install-dir", str(target))
        self.assertEqual(self.destination.read_bytes(), PAYLOAD)

    def test_first_install_preserves_concurrently_created_executable(self):
        self.intercept_tool("link", 'pathlib.Path(args[-1]).write_bytes(b"concurrent manual installation")')
        self.run_install(success=False)
        self.assertEqual(self.destination.read_bytes(), b"concurrent manual installation")
        self.assertFalse((self.destination.parent / ".mobterm-install-v1").exists())

    def test_unmanaged_executable_retained(self):
        self.destination.parent.mkdir(parents=True)
        self.destination.write_bytes(b"installed by another manager")
        self.destination.chmod(0o755)
        r = self.run_install(success=False)
        self.assertIn(b"--adopt", r.stderr)
        self.assertEqual(self.destination.read_bytes(), b"installed by another manager")

    def test_manual_adoption_and_replacement(self):
        self.destination.parent.mkdir(parents=True)
        self.destination.write_bytes(b"manual build")
        self.destination.chmod(0o755)
        self.run_install("--adopt")
        self.assertEqual(self.destination.read_bytes(), PAYLOAD)
        self.destination.write_bytes(b"local rebuild")
        self.run_install("--adopt")
        self.assertEqual(self.destination.read_bytes(), PAYLOAD)

    def test_adoption_rotates_managed_generation(self):
        self.old_binary()
        self.destination.write_bytes(b"external build")
        self.run_install("--adopt")
        record = self.destination.parent / ".mobterm-install-v1/image"
        generation = record.read_text().split()[1]
        self.assertTrue(generation.startswith(".mobterm-cli-install."))
        self.assertNotEqual(generation, ".mobterm-cli-install.fixture")

    def test_timestamp_change_does_not_require_adoption(self):
        self.old_binary()
        os.utime(self.destination, (1000, 1000))
        self.run_install()
        self.assertEqual(self.destination.read_bytes(), PAYLOAD)

    def test_adoption_rechecks_target_before_publishing(self):
        self.old_binary()
        self.write_tool("curl", MOCK_CURL + """
if kind.endswith(".tar.gz"):
    (pathlib.Path(env["HOME"]) / ".local/bin/mobterm-cli").write_bytes(b"other build")
""")
        result = subprocess.run([shutil.which("sh"), str(self.installer), "--adopt"],
                                env=self.env, capture_output=True, timeout=30)
        self.assertNotEqual(result.returncode, 0)
        self.assertEqual(self.destination.read_bytes(), b"other build")

    def test_unwritable_paths(self):
        if os.geteuid() == 0:
            self.skipTest("root bypasses ordinary Unix write permissions")
        self.home.chmod(0o555)
        try:
            self.run_install(success=False)
            self.assertFalse((self.home / ".local").exists())
        finally:
            self.home.chmod(0o755)
        self.old_binary()
        self.destination.parent.chmod(0o555)
        try:
            self.assert_preserved()
        finally:
            self.destination.parent.chmod(0o755)
        # Rename replaces a read-only image in a writable directory.
        self.destination.chmod(0o555)
        self.run_install()
        self.assertEqual(self.destination.read_bytes(), PAYLOAD)

    def test_staging_failures(self):
        self.old_binary()
        for tool in ("mktemp", "cat", "chmod", "mv"):
            with self.subTest(tool=tool):
                source = shutil.which(tool)
                # Fail only staging creation for mktemp; allow download temp creation.
                condition = 'if "-d" not in sys.argv:' if tool == "mktemp" else 'if True:'
                self.write_tool(tool, 'import os, sys\n' + condition + '\n    sys.exit(1)\nos.execv(' + repr(source) + ', [' + repr(source) + '] + sys.argv[1:])\n')
                self.assert_preserved()
                (self.bin / tool).unlink()
                (self.bin / tool).symlink_to(source)

    def intercept_tool(self, tool, code):
        if tool == "mv":
            # Initial publication uses a non-replacing link; existing managed
            # images and private metadata use rename.
            self.intercept_tool("link", code)
        source = shutil.which(tool)
        self.write_tool(tool, 'import os, pathlib, signal, subprocess, sys\n'
                        'args = sys.argv[1:]\nreal = ' + repr(source) + '\n' + code +
                        '\nos.execv(real, [real] + args)\n')

    def restore_tool(self, tool):
        if tool == "mv":
            self.restore_tool("link")
        (self.bin / tool).unlink()
        (self.bin / tool).symlink_to(shutil.which(tool))

    def test_first_install_early_failures(self):
        for failure in ("all", "checksums.txt", f"mobterm-cli_{VERSION}_linux_amd64.tar.gz"):
            with self.subTest(failure=failure):
                self.env["HTTP_FAIL"] = failure
                self.run_install(success=False)
                self.assertFalse((self.home / ".local").exists())
        del self.env["HTTP_FAIL"]
        checks = self.assets / "checksums.txt"
        good = checks.read_bytes()
        checks.write_text("0" * 64 + f"  mobterm-cli_{VERSION}_linux_amd64.tar.gz\n")
        self.run_install(success=False)
        self.assertFalse((self.home / ".local").exists())
        checks.write_bytes(good)
        for entries in ([("mobterm-cli", tarfile.REGTYPE, b"")],
                        [("mobterm-cli", tarfile.SYMTYPE, b"")],
                        [("../escape", tarfile.REGTYPE, b"unsafe")]):
            with self.subTest(entries=entries):
                self.make_archive(entries)
                self.run_install(success=False)
                self.assertFalse((self.home / ".local").exists())

    def test_transaction_failures_first_and_existing_install(self):
        stages = (
            ("work creation", "mktemp", 'if "-d" in args: sys.exit(37)'),
            ("archive listing", "tar", 'if "-tzf" in args: sys.exit(37)'),
            ("archive extraction", "tar", 'if "-xOzf" in args: sys.exit(37)'),
            ("local creation", "mkdir", 'if args[-1].endswith("/.local"): sys.exit(37)'),
            ("bin creation", "mkdir", 'if args[-1].endswith("/.local/bin"): sys.exit(37)'),
            ("staging creation", "mktemp", 'if "-d" not in args: sys.exit(37)'),
            ("partial staging write", "cat", 'sys.stdout.buffer.write(b"partial executable"); sys.exit(37)'),
            ("chmod", "chmod", 'sys.exit(37)'),
            ("move", "mv", 'sys.exit(37)'),
        )
        for existing in (False, True):
            for stage, tool, code in stages:
                if existing and tool == "mkdir":
                    continue  # Existing directories must never be recreated.
                with self.subTest(existing=existing, stage=stage):
                    if existing:
                        self.old_binary()
                        self.destination.chmod(0o751)
                        (self.home / ".local").chmod(0o750)
                        self.destination.parent.chmod(0o711)
                    before = self.home_snapshot()
                    self.intercept_tool(tool, code)
                    try:
                        self.run_install(success=False)
                        self.assertEqual(self.home_snapshot(), before)
                    finally:
                        self.restore_tool(tool)
                        if existing:
                            shutil.rmtree(self.home / ".local")

    def test_preexisting_empty_directories_retained(self):
        for existing_bin in (False, True):
            with self.subTest(existing_bin=existing_bin):
                local = self.home / ".local"
                local.mkdir(mode=0o751)
                if existing_bin:
                    self.destination.parent.mkdir(mode=0o711)
                before = self.home_snapshot()
                self.intercept_tool("chmod", 'sys.exit(37)')
                try:
                    self.run_install(success=False)
                    self.assertEqual(self.home_snapshot(), before)
                finally:
                    self.restore_tool("chmod")
                    shutil.rmtree(local)

    def test_historical_staging_files_retained(self):
        self.destination.parent.mkdir(parents=True)
        historical = self.destination.parent / ".mobterm-cli-install.historical"
        historical.write_bytes(b"not owned by this installation")
        historical.chmod(0o640)
        self.intercept_tool("mv", 'sys.exit(37)')
        try:
            self.run_install(success=False)
        finally:
            self.restore_tool("mv")
        self.run_install()

    def test_install_directory_types(self):
        external = self.root / "external"
        external.mkdir()
        sentinel = external / "user-file"
        sentinel.write_bytes(b"external content")
        sentinel.chmod(0o640)
        for component in (self.home / ".local", self.destination.parent):
            component.parent.mkdir(exist_ok=True)
            for kind in ("dangling symlink", "file", "fifo"):
                with self.subTest(component=component.name, kind=kind):
                    if kind == "dangling symlink":
                        component.symlink_to(self.root / "missing")
                    elif kind == "file":
                        component.write_bytes(b"user file")
                    else:
                        os.mkfifo(component)
                    before = self.home_snapshot()
                    self.run_install(success=False)
                    self.assertEqual(self.home_snapshot(), before)
                    self.assertEqual(list(external.iterdir()), [sentinel])
                    self.assertEqual(sentinel.read_bytes(), b"external content")
                    self.assertEqual(sentinel.stat().st_mode & 0o777, 0o640)
                    component.unlink()

    def test_failed_mkdir_does_not_claim_concurrently_created_directory(self):
        for directory in (".local", ".local/bin"):
            with self.subTest(directory=directory):
                self.intercept_tool("mkdir", 'if args[-1].endswith(' + repr("/" + directory) + '):\n'
                                    '    subprocess.run([real] + args, check=True)\n    sys.exit(37)')
                try:
                    result = self.run_install(success=False)
                    self.assertTrue((self.home / directory).is_dir())
                    self.assertEqual(list((self.home / directory).iterdir()), [])
                    self.assertIn(b"warning: Installation directory appeared", result.stderr)
                finally:
                    self.restore_tool("mkdir")
                    shutil.rmtree(self.home / ".local")

    def test_caught_signals_before_commit(self):
        for caught in (signal.SIGHUP, signal.SIGINT, signal.SIGTERM):
            for stage in ("mktemp work", "mkdir local", "mkdir bin", "mktemp stage", "cat", "mv"):
                for existing in (False, True):
                    if existing and stage.startswith("mkdir"):
                        continue
                    with self.subTest(signal=caught.name, stage=stage, existing=existing):
                        if existing:
                            self.old_binary()
                            self.destination.chmod(0o751)
                        before = self.home_snapshot()
                        tool = stage.split()[0]
                        send = f'os.kill(os.getppid(), {int(caught)})\n'
                        if tool == "mktemp":
                            condition = '"-d" in args' if stage == "mktemp work" else '"-d" not in args'
                            code = ('if ' + condition + ':\n'
                                    '    result = subprocess.run([real] + args, check=True, capture_output=True)\n'
                                    '    sys.stdout.buffer.write(result.stdout)\n    sys.stdout.flush()\n'
                                    '    ' + send + '    sys.exit(0)')
                        elif tool == "mkdir":
                            suffix = "/.local" if stage == "mkdir local" else "/.local/bin"
                            code = ('if args[-1].endswith(' + repr(suffix) + '):\n'
                                    '    subprocess.run([real] + args, check=True)\n'
                                    '    ' + send + '    sys.exit(0)')
                        else:
                            code = send + 'sys.exit(37)'
                        self.intercept_tool(tool, code)
                        try:
                            result = self.run_install(success=False)
                            self.assertEqual(result.returncode, 1)
                            self.assertEqual(self.home_snapshot(), before)
                        finally:
                            self.restore_tool(tool)
                            if existing:
                                shutil.rmtree(self.home / ".local")

    def test_nonempty_new_directories_retained_with_warning(self):
        for directory in (".local", ".local/bin"):
            with self.subTest(directory=directory):
                foreign = directory + "/user-file"
                self.intercept_tool("mv", 'pathlib.Path(os.environ["HOME"], ' + repr(foreign) +
                                    ').write_bytes(b"concurrent user data")\nsys.exit(37)')
                try:
                    result = self.run_install(success=False, extra_files=(foreign,))
                    self.assertIn(b"Cannot atomically install", result.stderr)
                    self.assertIn(b"warning:", result.stderr)
                    self.assertIn(b"retained for manual inspection", result.stderr)
                    self.assertEqual(result.returncode, 1)
                    self.assertEqual((self.home / foreign).read_bytes(), b"concurrent user data")
                    self.assertFalse(self.destination.exists())
                    if directory == ".local":
                        self.assertFalse(self.destination.parent.exists())
                finally:
                    self.restore_tool("mv")
                    shutil.rmtree(self.home / ".local")

    def test_cleanup_failures_reported_without_masking_error(self):
        for tool in ("rmdir", "rm"):
            with self.subTest(tool=tool):
                self.intercept_tool("mv", 'sys.exit(37)')
                self.intercept_tool(tool, 'sys.exit(42)')
                try:
                    extras = ()
                    # A failed rm deliberately leaves the exact stage/downloads behind.
                    if tool == "rm":
                        self.intercept_tool("mktemp", 'if "-d" not in args:\n'
                                            '    path = pathlib.Path(os.environ["HOME"], ".local/bin/.mobterm-cli-install.test")\n'
                                            '    path.touch(mode=0o600)\n    print(path)\n    sys.exit(0)')
                        extras = (".local/bin/.mobterm-cli-install.test",)
                    result = self.run_install(success=False, extra_files=extras, cleanup_expected=False)
                    self.assertEqual(result.returncode, 1)
                    self.assertIn(b"Cannot atomically install", result.stderr)
                    self.assertIn(b"warning:", result.stderr)
                    if tool == "rm":
                        self.assertIn(b"Cannot remove staged executable", result.stderr)
                        self.assertIn(b"Cannot remove private download directory", result.stderr)
                    else:
                        self.assertIn(b"Cannot remove newly created bin", result.stderr)
                        self.assertIn(b"Cannot remove newly created .local", result.stderr)
                finally:
                    self.restore_tool("mv")
                    self.restore_tool(tool)
                    if tool == "rm":
                        self.restore_tool("mktemp")
                    shutil.rmtree(self.home / ".local")
                    for path in self.work.iterdir():
                        shutil.rmtree(path)

    def test_signal_after_successful_move_preserves_commit(self):
        for caught in (signal.SIGHUP, signal.SIGINT, signal.SIGTERM):
            with self.subTest(signal=caught.name):
                self.intercept_tool("mv", 'subprocess.run([real] + args, check=True)\n'
                                    f'os.kill(os.getppid(), {int(caught)})\nsys.exit(0)')
                try:
                    result = self.run_install(success=False)
                    self.assertEqual(self.destination.read_bytes(), PAYLOAD)
                    self.assertEqual(self.destination.stat().st_mode & 0o777, 0o755)
                    self.assertNotIn(b"warning:", result.stderr)
                finally:
                    self.restore_tool("mv")
                    shutil.rmtree(self.home / ".local")

    def test_cleanup_failure_after_commit_preserves_success(self):
        self.intercept_tool("rm", 'sys.exit(42)')
        result = self.run_install(cleanup_expected=False)
        self.assertIn(b"warning: Cannot remove private download directory", result.stderr)
        self.assertEqual(self.destination.read_bytes(), PAYLOAD)
        self.assertEqual(self.destination.stat().st_mode & 0o777, 0o755)

    def test_runtime_reinstall(self):
        if DIST is None or os.geteuid() == 0:
            self.skipTest("requires a native package and an unprivileged runtime")
        system, arch = native_target()
        self.env.update(FIXTURE_VERSION=DIST_VERSION, INCLUDE_DIGEST="1", SYSTEM=platform.system(),
                        ARCH=platform.machine())
        archive = DIST / f"mobterm-cli_{DIST_VERSION}_{system}_{arch}.tar.gz"
        shutil.copyfile(archive, self.assets / archive.name)
        self.update_checksums()
        self.run_install("--version", DIST_VERSION)
        Path(self.env["MOBTERM_CONFIG_DIR"]).chmod(0o700)

        def daemon(op, host, config=None):
            env = dict(self.env)
            if config is not None:
                env["MOBTERM_CONFIG_DIR"] = str(config)
            out = subprocess.run([self.destination, "daemon", op, "--origin", f"https://{host}.invalid", "--json"],
                                 env=env, capture_output=True, timeout=12)
            self.assertEqual(out.returncode, 0, out.stderr.decode())
            return json.loads(out.stdout)

        # Reinstall a compatible image while its first start races the actual
        # final mv, after the installer already saw no active registrations.
        observation = self.root / "start-at-replace.json"
        self.intercept_tool("mv", """if args[-1] == os.environ["FIRST_TARGET"]:
    capture = subprocess.run([args[-1], "daemon", "start", "--origin", "https://first.invalid", "--json"],
                             capture_output=True, timeout=10)
    pathlib.Path(os.environ["FIRST_OBSERVATION"]).write_bytes(capture.stdout)
""")
        self.env.update(FIRST_TARGET=str(self.destination), FIRST_OBSERVATION=str(observation))
        try:
            raced = subprocess.run([shutil.which("sh"), self.installer, "--version", DIST_VERSION],
                                   env=self.env, capture_output=True, timeout=30)
        finally:
            self.restore_tool("mv")
        self.assertEqual(raced.returncode, 0, raced.stderr.decode())
        self.assertEqual(json.loads(observation.read_bytes()).get("error"), "runtime_update_in_progress")
        self.assertEqual(daemon("status", "first")["state"], "stopped")

        first = daemon("start", "running")
        self.addCleanup(daemon, "stop", "running")
        second_config = self.root / "other-private-store"
        second = daemon("start", "running", second_config)
        self.addCleanup(daemon, "stop", "running", second_config)
        daemon("start", "stopped")
        self.assertTrue(daemon("stop", "stopped")["manual_stop"])
        stopped = daemon("status", "stopped")
        # The managed epoch and CAS metadata for the running scope should change.
        # Compare the unrelated user paths independently of that scoped store.
        # On macOS /var and /private/var are two supported spellings of one
        # store. Multiple origins in it must acquire its management lock once.
        original_store = Path(self.env["MOBTERM_CONFIG_DIR"])
        same_store = original_store.resolve()
        if system == "darwin" and str(same_store).startswith("/private/var/") and same_store == original_store:
            same_store = Path(str(same_store)[len("/private"):])
        daemon("start", "stop-during-update", same_store)
        self.addCleanup(daemon, "stop", "stop-during-update", same_store)
        alternate = self.root / "alternate-cli"
        shutil.copy2(self.destination, alternate)
        before = self.home_snapshot()
        third_env = dict(self.env, MOBTERM_CONFIG_DIR=str(self.root / "unused-store"))
        # Hold the original scope's management lock, then let the installer
        # reach its inventory. Exercise a late local grant under the scope
        # lock and a real stop from a second binary sharing the same config.
        store = Path(self.env["MOBTERM_CONFIG_DIR"])
        registry = Path("/tmp") / f"mobterm-runtime-{os.geteuid()}"
        with (store / "runtime-v1/.control").open("rb") as scope_lock:
            fcntl.flock(scope_lock, fcntl.LOCK_EX)
            with subprocess.Popen([shutil.which("sh"), self.installer, "--version", DIST_VERSION],
                                  env=third_env, stdout=subprocess.PIPE, stderr=subprocess.PIPE) as installer:
                stop = None
                try:
                    deadline = time.monotonic() + 25
                    with (registry / ".control").open("rb") as coordinator:
                        while time.monotonic() < deadline:
                            self.assertIsNone(installer.poll(), "installer ignored a scope management lock")
                            if any(self.destination.parent.glob("*.runtime-guard")):
                                try:
                                    fcntl.flock(coordinator, fcntl.LOCK_SH | fcntl.LOCK_NB)
                                    fcntl.flock(coordinator, fcntl.LOCK_UN)
                                except BlockingIOError:
                                    break
                            time.sleep(.02)
                        else:
                            self.fail("installer did not reach the shared lock")
                    name = hashlib.sha256(b"https://running.invalid").hexdigest() + ".json"
                    record_path = store / "runtime-v1" / name
                    with (store / ".lock").open("rb") as state_lock:
                        fcntl.flock(state_lock, fcntl.LOCK_EX)
                        record = json.loads(record_path.read_bytes())
                        record["grants"]["revocation_fixture_000001"] = {"generation": 7, "operation_id": "late_grant_fixture_000001"}
                        temporary = record_path.with_suffix(".tmp")
                        temporary.write_text(json.dumps(record))
                        temporary.chmod(0o600)
                        os.replace(temporary, record_path)
                    stop = subprocess.Popen([alternate, "daemon", "stop", "--origin", "https://stop-during-update.invalid", "--json"],
                                            env=self.env, stdout=subprocess.PIPE, stderr=subprocess.PIPE)
                finally:
                    fcntl.flock(scope_lock, fcntl.LOCK_UN)
                stdout, stderr = installer.communicate(timeout=30)
                self.assertEqual(installer.returncode, 0, stderr.decode())
                self.assertIsNotNone(stop)
                try:
                    stopped_output, stopped_error = stop.communicate(timeout=12)
                finally:
                    stop.stdout.close()
                    stop.stderr.close()
                self.assertEqual(stop.returncode, 0, stopped_error.decode())
                self.assertTrue(json.loads(stopped_output)["manual_stop"])
        self.assertTrue(daemon("status", "stop-during-update")["manual_stop"])
        self.assertEqual(json.loads(record_path.read_bytes())["grants"]["revocation_fixture_000001"]["generation"], 7)
        current = daemon("status", "running")
        self.assertEqual(current["state"], "running")
        self.assertEqual(current["running_version"], DIST_VERSION)
        self.assertNotEqual(current["run_epoch"], first["run_epoch"])
        other = daemon("status", "running", second_config)
        self.assertEqual(other["running_version"], DIST_VERSION)
        self.assertNotEqual(other["run_epoch"], second["run_epoch"])
        self.assertEqual(daemon("status", "stopped"), stopped)
        self.assertFalse((self.root / "unused-store").exists())
        self.assertNotIn(b'"installed_version"', stdout)
        after = self.home_snapshot()
        for name, value in before.items():
            if name == ".local/bin/.mobterm-install-v1/image":
                # Atomic reinstall replaces the image's inode. Content hash
                # and stable installation generation still identify this installation.
                mode, raw = after[name]
                previous_mode, previous = value
                self.assertEqual(mode, previous_mode)
                self.assertEqual(raw.split()[:2], previous.split()[:2])
                self.assertEqual(raw.split()[0].decode(), hashlib.sha256(self.destination.read_bytes()).hexdigest())
                image = self.destination.stat()
                self.assertEqual(raw.split()[2].decode(), f"{image.st_dev}:{image.st_ino}:{image.st_size}:{int(image.st_mtime)}")
            elif not name.startswith(".config/mobterm/runtime-v1/"):
                self.assertEqual(after.get(name), value, name)

        # The bytes still match the official release, but a different inode
        # now owns the user's path. A fresh invocation must leave it alone.
        replacement = self.destination.with_name("manual-copy")
        shutil.copy2(self.destination, replacement)
        replacement.replace(self.destination)
        rejected = self.run_install("--version", DIST_VERSION, success=False)
        self.assertIn(b"installed image identity changed", rejected.stderr)

    def test_native_install_directory_alias_lifecycle(self):
        if DIST is None or os.geteuid() == 0:
            self.skipTest("requires native package and unprivileged runtime")
        system, arch = native_target()
        archive = DIST / f"mobterm-cli_{DIST_VERSION}_{system}_{arch}.tar.gz"
        shutil.copyfile(archive, self.assets / archive.name)
        self.update_checksums()
        self.env.update(FIXTURE_VERSION=DIST_VERSION, INCLUDE_DIGEST="1", SYSTEM=platform.system(),
                        ARCH=platform.machine(), MOBTERM_CONFIG_DIR=str(self.root / "alias-store"))
        target = self.root / "managed bin"
        target.mkdir()
        target.chmod(0o775)
        self.destination.parent.parent.mkdir()
        self.destination.parent.symlink_to(target, target_is_directory=True)
        options = ("--version", DIST_VERSION, "--expected-install-dir", str(target))
        self.run_install(*options)
        self.destination.chmod(0o555)
        metadata = target / ".mobterm-install-v1"
        metadata.chmod(0o775)
        (metadata / "image").chmod(0o664)

        def cli(*args, payload=None):
            return subprocess.run([str(self.destination), *args], input=payload, env=self.env,
                                  capture_output=True, timeout=30)
        origin = ("--origin", "https://alias.invalid", "--json")
        started = cli("daemon", "start", *origin)
        self.assertEqual(started.returncode, 0, started.stderr.decode())
        try:
            self.run_install(*options)
            state = cli("daemon", "status", *origin)
            self.assertEqual(json.loads(state.stdout)["state"], "running")
        finally:
            cli("daemon", "stop", *origin)
        preview = cli("uninstall", "--dry-run", "--allow-partial", "--json")
        plan = json.loads(preview.stdout)
        self.assertEqual(plan["binary_path"], str(target / "mobterm-cli"))
        self.assertTrue(plan["allow_partial"])
        self.assertEqual(plan["blockers"], [])
        request = {key: plan[key] for key in ("v", "mode", "operation_id", "plan_digest", "allow_partial")}
        request["confirm"] = True
        raw = json.dumps(request).encode()
        result = cli("uninstall", "--stdin-frame", "--json", payload=len(raw).to_bytes(4, "big") + raw)
        self.assertEqual(result.returncode, 0, result.stdout.decode())
        self.assertEqual(json.loads(result.stdout)["state"], "standard_removed")
        self.assertFalse(self.destination.exists())
        self.assertTrue(self.destination.parent.is_symlink())
        self.assertEqual(stat.S_IMODE(target.stat().st_mode), 0o775)
        self.assertEqual(stat.S_IMODE(metadata.stat().st_mode), 0o775)

    def test_install_default_service(self):
        if DIST is None or os.geteuid() == 0:
            self.skipTest("requires native package and unprivileged runtime")
        system, arch = native_target()
        archive = DIST / f"mobterm-cli_{DIST_VERSION}_{system}_{arch}.tar.gz"
        shutil.copyfile(archive, self.assets / archive.name)
        shutil.copyfile(DIST / "checksums.txt", self.assets / "checksums.txt")
        self.env.update(FIXTURE_VERSION=DIST_VERSION, SYSTEM=platform.system(), ARCH=platform.machine())
        store = Path(self.env["MOBTERM_CONFIG_DIR"])
        store.chmod(0o700)
        self.home.chmod(0o700)
        self.destination.parent.parent.mkdir(mode=0o700)
        self.destination.parent.mkdir()
        self.destination.parent.chmod(0o775)
        # The running systemd user manager doesn't search a subprocess's
        # temporary HOME. Use its session-only unit path, leaving the real
        # account's persistent configuration and directory modes untouched.
        # TestRuntimeInstallSharedServiceDirectories covers 0775 on Linux.
        config = self.home / ".config"
        if system == "linux":
            session = Path(os.environ.get("XDG_RUNTIME_DIR") or f"/run/user/{os.geteuid()}")
            if session.is_absolute() and session.is_dir() and session.stat().st_uid == os.geteuid():
                config = session
        self.env["XDG_CONFIG_HOME"] = str(config)
        service_dir = self.home / "Library/LaunchAgents" if system == "darwin" else config / "systemd/user"
        if config == self.home / ".config":
            service_dir.mkdir(parents=True)
            service_dir.parent.chmod(0o775)
            service_dir.chmod(0o775)
        modes = {d: stat.S_IMODE(d.stat().st_mode)
                 for d in (service_dir, service_dir.parent) if d.exists()}
        origin = "https://managed.invalid"
        installer = [shutil.which("sh"), ROOT / "install.sh"]
        options = ["--version", DIST_VERSION, "--runtime-origin", origin]
        install = [*installer, "--user-service", *options]
        # Exercise the default even on a CI runner with passwordless sudo.
        # Never let this account-scoped fixture create a system service.
        automatic = [*installer, *options]
        if system == "linux":
            setpriv = shutil.which("setpriv")
            automatic = [setpriv, "--no-new-privs", "--", *automatic] if setpriv else install

        def daemon(op):
            result = subprocess.run([self.destination, "daemon", op, "--origin", origin, "--json"],
                                    env=self.env, capture_output=True, timeout=15)
            self.assertEqual(result.returncode, 0, result.stdout + result.stderr)
            return json.loads(result.stdout)
        self.addCleanup(lambda: daemon("stop") if self.destination.exists() else None)
        first = subprocess.run(automatic, env=self.env, capture_output=True, timeout=30)
        self.assertEqual(first.returncode, 0, first.stdout + first.stderr)
        status = daemon("status")
        self.assertEqual((status["policy_source"], status["state"], status["running_version"]), ("install", "running", DIST_VERSION))
        receipt = json.loads(next(line for line in first.stdout.splitlines() if line.startswith(b"{")))
        for field in ("state", "service_level", "run_epoch"):
            self.assertEqual(receipt[field], status[field], field)
        self.assertFalse(status.get("relay_connected"))
        record_path = store / "runtime-v1" / (hashlib.sha256(origin.encode()).hexdigest() + ".json")
        record = json.loads(record_path.read_bytes())
        self.assertEqual(record["grants"], {})
        definition = record.get("service_definition")
        if status["supervision_backend"] != "unavailable":
            if system == "linux" and config != self.home / ".config":
                self.assertEqual((status["service_level"], status["service_reason"]), ("session", "volatile_service_path"))
            else:
                self.assertIn(status["service_level"], ("boot", "login"))
            path = Path(definition["path"])
            self.assertEqual(path.parent.resolve(), service_dir.resolve())
            self.assertEqual(hashlib.sha256(path.read_bytes()).hexdigest(), definition["sha256"])
            self.assertNotIn(record["connector"].encode(), path.read_bytes())
            label = "com.mobterm.runtime." + hashlib.sha256(definition["token"].encode()).hexdigest()[:32]
            if system == "darwin":
                domain = f"gui/{os.geteuid()}"
                stop, start = ["/bin/launchctl", "bootout", domain + "/" + label], ["/bin/launchctl", "bootstrap", domain, str(path)]
            else:
                stop, start = (["/usr/bin/systemctl", "--user", op, label + ".service"] for op in ("stop", "start"))
            subprocess.run(stop, capture_output=True, check=True, timeout=12)
            deadline = time.monotonic() + 8
            while daemon("status")["state"] == "running" and time.monotonic() < deadline:
                time.sleep(.05)
            # Only this test installation's ephemeral records are removed.
            registry = Path("/tmp") / f"mobterm-runtime-{os.geteuid()}" / hashlib.sha256(str(self.destination.resolve()).encode()).hexdigest()
            shutil.rmtree(registry)
            subprocess.run(start, capture_output=True, check=True, timeout=12)
            while time.monotonic() < deadline:
                fresh = daemon("status")
                if fresh["state"] == "running": break
                time.sleep(.05)
            self.assertEqual(fresh["state"], "running")
            self.assertNotEqual(fresh["run_epoch"], status["run_epoch"])
            self.assertTrue((registry / "manager").is_file())
            print("Verified", system, status["service_level"], "service and cold registry recovery", flush=True)
        else:
            self.assertEqual((status["service_level"], status["service_reason"]), ("manual", "manager_unavailable"))
        # A current package must advertise its service compatibility to
        # the running installation before a live replacement can drain it.
        live = daemon("status")
        updated = subprocess.run(install, env=self.env, capture_output=True, timeout=45)
        self.assertEqual(updated.returncode, 0, updated.stdout + updated.stderr)
        restored = daemon("status")
        self.assertEqual(restored["state"], "running")
        self.assertNotEqual(restored["run_epoch"], live["run_epoch"])
        self.assertEqual(restored["service_level"], live["service_level"])
        stopped = daemon("stop")
        self.assertTrue(stopped["manual_stop"])
        if definition:
            path = Path(definition["path"])
            self.assertFalse(path.exists())
            if system == "linux":
                self.assertFalse((service_dir / "default.target.wants" / path.name).is_symlink())
        for directory, mode in modes.items():
            self.assertEqual(stat.S_IMODE(directory.stat().st_mode), mode)
        again = subprocess.run(automatic, env=self.env, capture_output=True, timeout=30)
        self.assertEqual(again.returncode, 0, again.stdout + again.stderr)
        ensured = daemon("ensure")
        self.assertEqual((ensured["state"], ensured["manual_stop"]), ("stopped", True))

    def test_install_service_directory_unavailable(self):
        if DIST is None or os.geteuid() == 0:
            self.skipTest("requires native package and unprivileged runtime")
        system, arch = native_target()
        archive = DIST / f"mobterm-cli_{DIST_VERSION}_{system}_{arch}.tar.gz"
        shutil.copyfile(archive, self.assets / archive.name)
        self.update_checksums()
        self.env.update(FIXTURE_VERSION=DIST_VERSION, SYSTEM=platform.system(), ARCH=platform.machine(),
                        XDG_CONFIG_HOME=str(self.home / ".config"))
        Path(self.env["MOBTERM_CONFIG_DIR"]).chmod(0o700)
        self.home.chmod(0o700)
        directory = self.home / ("Library/LaunchAgents" if system == "darwin" else ".config/systemd/user/default.target.wants")
        directory.mkdir(parents=True)
        directory.chmod(0o555)
        origin = "https://fallback.invalid"
        # Exercise the actual installer with every supported Agent and no
        # access to a user installation, model, pairing or remote service.
        for name, version in (("codex", "codex-cli 0.179.0"), ("claude", "2.1.353 (Claude Code)"),
                              ("opencode", "opencode v2.6.6"), ("pi", "1.10.0"), ("agy", "1.6.4"), ("omp", "omp/19.8.14")):
            self.write_tool(name, f'import sys\nassert sys.argv[1:] == ["--version"]\nprint({version!r})\n')
        (self.home / ".codex/config.toml").write_text("notify=['other-notifier']\n")
        (self.home / ".claude/settings.json").write_text('{"language":"zh"}')

        def daemon(op):
            result = subprocess.run([self.destination, "daemon", op, "--origin", origin, "--json"],
                                    env=self.env, capture_output=True, timeout=15)
            self.assertEqual(result.returncode, 0, result.stdout + result.stderr)
            return json.loads(result.stdout)

        self.addCleanup(lambda: daemon("stop") if self.destination.exists() else None)
        result = subprocess.run([shutil.which("sh"), "-s", "--", "--user-service", "--version", DIST_VERSION, "--runtime-origin", origin],
                                env=self.env, input=(ROOT / "install.sh").read_bytes(), capture_output=True, timeout=30)
        self.assertEqual(result.returncode, 0, result.stdout + result.stderr)
        installed = json.loads(next(line for line in result.stdout.splitlines() if line.startswith(b"{")))
        self.assertNotIn("integrations", installed)
        self.assertIn(b"hooks choose", result.stdout)
        self.assertEqual((self.home / ".codex/config.toml").read_text(), "notify=['other-notifier']\n")
        self.assertEqual((self.home / ".claude/settings.json").read_text(), '{"language":"zh"}')
        self.assertFalse((Path(self.env["MOBTERM_CONFIG_DIR"]) / "hooks-codex.json").exists())
        # Reinstallation can opt in to exactly two integrations in automation.
        result = subprocess.run([shutil.which("sh"), "-s", "--", "--user-service", "--version", DIST_VERSION,
                                 "--runtime-origin", origin, "--agents", "codex,pi"],
                                env=self.env, input=(ROOT / "install.sh").read_bytes(), capture_output=True, timeout=45)
        self.assertEqual(result.returncode, 0, result.stdout + result.stderr)
        receipts = [json.loads(line) for line in result.stdout.splitlines() if line.startswith(b"{")]
        self.assertEqual(len(receipts), 2)
        integrations = receipts[1]
        self.assertEqual(integrations["overall"], "complete", integrations)
        self.assertEqual([a["agent"] for a in integrations["agents"] if a["status"] == "updated"], ["codex", "pi"])
        self.assertEqual((self.home / ".claude/settings.json").read_text(), '{"language":"zh"}')
        self.assertEqual(json.loads((Path(self.env["MOBTERM_CONFIG_DIR"]) / "hooks-codex.json").read_bytes())["chain"],
                         ["other-notifier"])
        status = daemon("status")
        self.assertNotIn("integrations", status)
        self.assertEqual((status["state"], status["service_level"], status["supervision_mode"]),
                         ("running", "manual", "detached"))
        # An explicit supervision request cannot silently settle for a detached
        # process or interrupt an existing process that is already working.
        refused = subprocess.run([self.destination, "daemon", "enable-supervision", "--origin", origin, "--json"],
                                 env=self.env, capture_output=True, timeout=15)
        self.assertEqual(json.loads(refused.stdout)["error"], "runtime_supervision_unavailable")
        self.assertEqual(daemon("status")["run_epoch"], status["run_epoch"])
        stopped = daemon("stop")
        request = {k: stopped[k] for k in ("v", "api_url", "installation_id", "runtime_id", "stop_generation")}
        raw = json.dumps(dict(request, operation_id=REQUEST_ID)).encode()
        started = subprocess.run([self.destination, "daemon", "start", "--stdin-frame", "--json"],
                                 input=len(raw).to_bytes(4, "big") + raw, env=self.env, capture_output=True, timeout=15)
        self.assertEqual(started.returncode, 0, started.stdout + started.stderr)
        receipt = json.loads(started.stdout)
        self.assertEqual((receipt["state"], receipt["health"], receipt["manual_stop"]), ("running", "ready", False))
        self.assertGreater(receipt["stop_generation"], stopped["stop_generation"])
        self.assertNotEqual(receipt["run_epoch"], stopped["run_epoch"])
        self.assertNotIn("integrations", receipt)
        observed = daemon("status")
        for field in ("run_epoch", "service_level", "service_reason", "supervision_backend"):
            self.assertEqual(receipt[field], observed[field], field)
        self.assertEqual(list(directory.iterdir()), [])
        self.assertEqual(stat.S_IMODE(directory.stat().st_mode), 0o555)

        # Direct adoption has no Agent side effects even without a deferral flag.
        deferred = subprocess.run(
            [self.destination, "daemon", "adopt-install", "--user-service", "--origin", origin, "--json"],
            env=self.env, capture_output=True, timeout=30)
        self.assertEqual(deferred.returncode, 0, deferred.stdout + deferred.stderr)
        self.assertNotIn("integrations", json.loads(deferred.stdout))
        self.assertEqual((self.home / ".claude/settings.json").read_text(), '{"language":"zh"}')

    def test_real_packages(self):
        self.arm_cpu_fixture()
        if DIST is None:
            self.skipTest("pass --dist and --commit to test real package outputs")
        self.env.update(FIXTURE_VERSION=DIST_VERSION, INCLUDE_DIGEST="1")
        archives = sorted(DIST.glob(f"mobterm-cli_{DIST_VERSION}_*.tar.gz"))
        self.assertEqual(len(archives), len(targets()))
        self.freebsd_tools()
        shutil.copyfile(DIST / "checksums.txt", self.assets / "checksums.txt")
        for path in archives:
            shutil.copyfile(path, self.assets / path.name)
        native = native_target()
        for target in targets():
            system, arch = target["os"], target["arch"]
            with self.subTest(system=system, arch=arch):
                self.env.update(SYSTEM="FreeBSD" if system == "freebsd" else system.title(), ARCH=target["machines"][0])
                path = DIST / f"mobterm-cli_{DIST_VERSION}_{system}_{arch}.tar.gz"
                with tarfile.open(path, "r:gz") as archive:
                    self.assertEqual(archive.getnames(), ["mobterm-cli", "LICENSE", "README.md", "THIRD_PARTY.md", "build-info.json"])
                    self.assertEqual(archive.getmember("mobterm-cli").mode, 0o755)
                    binary = archive.extractfile("mobterm-cli").read()
                    metadata = json.load(archive.extractfile("build-info.json"))
                    expected = dict(version=DIST_VERSION, commit=COMMIT, os=system, arch=arch, install_index=1, runtime_install=1)
                    if system == "linux":
                        expected["runtime_system_upgrade"] = 1
                    if arch == "armv7":
                        expected.update(goarch="arm", goarm="7")
                    self.assertEqual(metadata, expected)
                self.run_install("--version", DIST_VERSION)
                self.assertEqual(self.destination.read_bytes(), binary)
                self.assertEqual(self.destination.stat().st_mode & 0o777, 0o755)
                if (system, arch) == native:
                    result = subprocess.run([str(self.destination), "version"], env=self.env,
                                            capture_output=True, text=True, check=True)
                    self.assertEqual(result.stdout.strip(), f"mobterm-cli {DIST_VERSION} {COMMIT} {system}/{arch}")
                    print("Native installed package version:", result.stdout.strip())


def run_parallel():
    # Mock installers own separate homes and tool directories. Keep the real
    # binaries together because they share the user service manager and locks.
    native = ["test_install_default_service", "test_install_service_directory_unavailable", "test_native_install_directory_alias_lifecycle",
              "test_real_packages", "test_runtime_reinstall"]
    names = unittest.defaultTestLoader.getTestCaseNames(InstallerTests)
    fixtures = [name for name in names if name not in native]

    def run_batch(batch):
        output = io.StringIO()
        suite = unittest.TestSuite(InstallerTests(name) for name in batch)
        result = unittest.TextTestRunner(stream=output, verbosity=2).run(suite)
        sys.stderr.write(output.getvalue())
        return result.wasSuccessful()

    with ThreadPoolExecutor(max_workers=3) as workers:
        results = list(workers.map(run_batch, [fixtures[i::3] for i in range(3)]))
    return run_batch(native) and all(results)


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--dist", type=Path)
    parser.add_argument("--commit")
    parser.add_argument("--version", default=DIST_VERSION, help="expected version of --dist archives")
    parser.add_argument("--parallel", action="store_true", help="run isolated fixture batches concurrently")
    parser.add_argument("tests", nargs="*", help="optional unittest test names")
    args = parser.parse_args()
    if bool(args.dist) != bool(args.commit):
        parser.error("--dist and --commit must be supplied together")
    DIST = args.dist.resolve() if args.dist else None
    COMMIT = args.commit
    DIST_VERSION = args.version
    if args.parallel:
        if args.tests:
            parser.error("--parallel requires the complete suite")
        sys.exit(0 if run_parallel() else 1)
    unittest.main(argv=[sys.argv[0], *args.tests], verbosity=2)
