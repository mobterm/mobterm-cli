#!/usr/bin/env python3
"""Exercise the distribution and tag gates without uploading or publishing."""
import hashlib
import io
import json
import os
from pathlib import Path
import subprocess
import tarfile
import tempfile
import unittest

ROOT = Path(__file__).resolve().parents[1]
TARGETS = json.loads((ROOT / "internal/cli/targets.json").read_text())
COMMIT = "1" * 40
VERSION = "v0.0.1"


class DistributionTests(unittest.TestCase):
    def setUp(self):
        temp = tempfile.TemporaryDirectory()
        self.addCleanup(temp.cleanup)
        self.dist = Path(temp.name)
        for target in TARGETS:
            self.archive(target["os"], target["arch"])
        self.checksums()

    def archive(self, system, arch, *, commit=COMMIT, mode=0o755, readme=None, runtime_install=1, runtime_system_upgrade=1, goarm="7"):
        path = self.dist / f"mobterm-cli_{VERSION}_{system}_{arch}.tar.gz"
        metadata = dict(version=VERSION, commit=commit, os=system, arch=arch, install_index=1, runtime_install=runtime_install)
        if system == "linux":
            metadata["runtime_system_upgrade"] = runtime_system_upgrade
        with tarfile.open(path, "w:gz") as archive:
            image = f"build\tGOOS={system}\nbuild\tCGO_ENABLED=0\n"
            if arch == "armv7":
                metadata.update(goarch="arm", goarm="7")
                image += f"build\tGOARCH=arm\nbuild\tGOARM={goarm}\n"
            else:
                image += f"build\tGOARCH={arch}\n"
            entries = [("mobterm-cli", image.encode(), mode), ("LICENSE", (ROOT / "LICENSE").read_bytes(), 0o644),
                       ("README.md", readme or (ROOT / "README.md").read_bytes(), 0o644),
                       ("THIRD_PARTY.md", (ROOT / "THIRD_PARTY.md").read_bytes(), 0o644),
                       ("build-info.json", json.dumps(metadata).encode(), 0o644)]
            for name, data, permissions in entries:
                info = tarfile.TarInfo(name)
                info.mode, info.size = permissions, len(data)
                archive.addfile(info, io.BytesIO(data))

    def checksums(self):
        (self.dist / "checksums.txt").write_text("".join(
            f"{hashlib.sha256(path.read_bytes()).hexdigest()}  {path.name}\n"
            for path in sorted(self.dist.glob("*.tar.gz"))))

    def verify(self, error=None):
        result = subprocess.run(["python3", ROOT / "scripts/package.py", "--verify-only",
                                 "--output", self.dist, "--version", VERSION, "--commit", COMMIT],
                                capture_output=True, text=True)
        if error is None:
            self.assertEqual(result.returncode, 0, result.stderr)
        else:
            self.assertNotEqual(result.returncode, 0)
            self.assertIn(error, result.stderr)

    def test_exact_files_and_checksums(self):
        self.verify()
        extra = self.dist / "old.tar.gz"
        extra.write_bytes(b"")
        self.verify("exactly the expected archives")
        extra.unlink()
        path = next(self.dist.glob("*.tar.gz"))
        path.write_bytes(b"damaged")
        self.verify("checksums.txt does not match")
        path.unlink()
        self.checksums()
        self.verify("exactly the expected archives")

    def test_supported_targets_and_guest_matrix(self):
        targets = {(t["os"], t["arch"]) for t in TARGETS}
        guests = {("freebsd", "amd64"), ("freebsd", "arm64"), ("linux", "armv7")}
        self.assertEqual(targets, guests | {(os, arch) for os in ("darwin", "linux") for arch in ("amd64", "arm64")})
        matrix = json.loads(subprocess.check_output(["python3", ROOT / "scripts/package.py", "--vm-matrix"]))
        self.assertEqual({(t["system"], t["arch"]) for t in matrix["include"]}, guests)

    def test_wrong_arm_build_despite_matching_metadata(self):
        self.archive("linux", "armv7", goarm="6")
        self.checksums()
        self.verify("executable build setting mismatch: GOARM=7")

    def test_inconsistent_package_despite_valid_digest(self):
        for changes, error in [({"commit": "2" * 40}, "incorrect build-info"),
                               ({"runtime_install": 0}, "incorrect build-info"),
                               ({"runtime_system_upgrade": 0}, "incorrect build-info"),
                               ({"mode": 0o644}, "permissions"), ({"readme": b"stale"}, "README.md differs")]:
            with self.subTest(changes=changes):
                self.archive("linux", "amd64", **changes)
                self.checksums()
                self.verify(error)


class TagTests(unittest.TestCase):
    def test_publish_requires_matching_event_tag_commit_and_absent_release(self):
        with tempfile.TemporaryDirectory() as temp:
            repo = Path(temp)
            def git(*args):
                return subprocess.check_output(["git", *args], cwd=repo, text=True).strip()

            git("init", "-q")
            git("config", "user.name", "fixture")
            git("config", "user.email", "fixture@example.invalid")
            git("-c", "commit.gpgsign=false", "commit", "-q", "--allow-empty", "-m", "sample")
            first = git("rev-parse", "HEAD")
            git("-c", "tag.gpgSign=false", "tag", "-a", VERSION, "-m", "sample")
            tag = git("rev-parse", VERSION)
            git("remote", "add", "origin", repo.as_uri())
            event = repo / "event.json"
            event.write_text(json.dumps({"after": tag}))
            env = dict(os.environ, GITHUB_REF_NAME=VERSION, GITHUB_REF="refs/tags/" + VERSION,
                       GITHUB_SHA=first, GITHUB_EVENT_PATH=str(event))

            def verify(**overrides):
                return subprocess.run(["bash", ROOT / "scripts/package-tag.sh"], cwd=repo,
                                      env=dict(env, **overrides), capture_output=True, text=True)

            result = verify()
            self.assertEqual(result.returncode, 0, result.stderr)
            self.assertEqual(result.stdout.strip(), tag)
            event.write_text(json.dumps({"after": first}))
            self.assertEqual(verify(GITHUB_SHA=tag).returncode, 0)
            self.assertNotEqual(verify(GITHUB_SHA="0" * 40).returncode, 0)
            self.assertNotEqual(verify(GITHUB_REF="refs/heads/" + VERSION).returncode, 0)
            self.assertNotEqual(verify(GITHUB_REF_NAME="v0.0.1-rc1").returncode, 0)
            # The publication entry point uses a local gh stub; no remote is contacted.
            gh = repo / "gh"
            gh.write_text("""#!/bin/sh
case "$1" in
  api) echo "$EXISTING_TAGS"; exit "$API_STATUS" ;;
  release) echo "$@" > called ;;
  *) exit 99 ;;
esac
""")
            gh.chmod(0o755)
            publish_env = dict(env, PATH=str(repo) + os.pathsep + env["PATH"], GH_REPO="mobterm/mobterm-cli",
                               GITHUB_EVENT_NAME="push", GITHUB_REPOSITORY="mobterm/mobterm-cli",
                               RELEASE_COMMIT=first, TAG_OBJECT=tag, API_STATUS="0", EXISTING_TAGS="")

            def publish(**overrides):
                return subprocess.run(["bash", ROOT / "scripts/package-publish.sh"], cwd=repo,
                                      env=dict(publish_env, **overrides), capture_output=True, text=True)

            called = repo / "called"
            for overrides in ({"EXISTING_TAGS": VERSION}, {"API_STATUS": "1"}, {"TAG_OBJECT": "0" * 40},
                              {"GH_REPO": "example/other"}, {"GITHUB_EVENT_NAME": "workflow_dispatch"}):
                self.assertNotEqual(publish(**overrides).returncode, 0)
                self.assertFalse(called.exists())
            published = publish()
            self.assertEqual(published.returncode, 0, published.stderr)
            self.assertIn("release create " + VERSION + " --verify-tag --target " + first, called.read_text())
            git("-c", "commit.gpgsign=false", "commit", "-q", "--allow-empty", "-m", "other")
            self.assertNotEqual(verify().returncode, 0)


if __name__ == "__main__":
    unittest.main()
