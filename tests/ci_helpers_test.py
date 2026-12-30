"""Regression coverage for CI reports, installer batches and npm downloads."""

from datetime import datetime, timezone
import io
import json
import os
from pathlib import Path
import runpy
import subprocess
import sys
import tempfile
import unittest
from unittest.mock import patch

import install_test


SCRIPTS = Path(__file__).resolve().parents[1] / "scripts"


class CIHelpers(unittest.TestCase):
    def test_standalone_agents_must_report_the_pinned_banners(self):
        data = SCRIPTS.parent / "testdata"
        samples = json.loads((data / "compatibility-samples.json").read_text())
        fixture = (data / "agents-discovery-v1.json").read_text()
        env = {f"{name.upper()}_TEST_VERSION": version for name, version in samples["current"].items()}

        def check(discovery, expected):
            result = subprocess.run(
                ["jq", "-se", "-f", SCRIPTS / "test-standalone-agents.jq"],
                env={**os.environ, **env}, input=json.dumps(discovery), capture_output=True, text=True,
            )
            self.assertEqual(result.returncode, expected, result.stderr)

        check(json.loads(fixture), 0)
        for agent, prefix, wrong_prefix in (("antigravity", "", "omp/"), ("omp", "omp/", "")):
            with self.subTest(agent=agent):
                discovery = json.loads(fixture)
                capability = discovery["capabilities"][agent]
                del capability["actual_version"]
                check(discovery, 1)
                if samples["minimum"][agent] != samples["current"][agent]:
                    capability["actual_version"] = prefix + samples["minimum"][agent]
                    check(discovery, 1)
                capability["actual_version"] = wrong_prefix + samples["current"][agent]
                check(discovery, 1)

    def test_parallel_installer_runs_every_case_once_and_propagates_failures(self):
        expected = unittest.defaultTestLoader.getTestCaseNames(install_test.InstallerTests)
        for failure in (None, "test_bad_checksums", "test_runtime_reinstall"):
            batches = []

            def run(suite):
                batch = [test.id().split(".")[-1] for test in suite]
                batches.append(batch)
                result = unittest.TestResult()
                if failure in batch:
                    result.failures.append((failure, "fixture failure"))
                return result

            with self.subTest(failure=failure), patch.object(unittest.TextTestRunner, "run", side_effect=run):
                self.assertEqual(install_test.run_parallel(), failure is None)
            self.assertCountEqual([case for batch in batches for case in batch], expected)
            self.assertCountEqual(batches[-1], [
                "test_install_default_service", "test_install_service_directory_unavailable",
                "test_native_install_directory_alias_lifecycle", "test_real_packages", "test_runtime_reinstall",
            ])

    def test_attempt_timing_separates_dependencies_queueing_and_runner_time(self):
        summarize = runpy.run_path(SCRIPTS / "ci_timing.py")["summarize"]
        # Build job from run 47039166260; accompanying partial/cancelled records
        # exercise timestamps present even when no runner has been allocated.
        build = dict(id=144023081022, name="packages / build", conclusion="success",
                     runner_id=1000000387, created_at="2026-12-03T04:59:08Z",
                     started_at="2026-12-03T04:59:10Z", completed_at="2026-12-03T05:00:22Z")
        jobs = [build, dict(build, name="stopped", conclusion="cancelled"),
                dict(build, name="never assigned", conclusion="cancelled", runner_id=0, started_at=build["created_at"]),
                dict(build, name="not selected", conclusion="skipped", runner_id=0),
                dict(build, name="in progress", status="in_progress", conclusion=None, completed_at=None),
                dict(build, name="missing creation time", created_at=None),
                dict(build, name="unknown assignment", runner_id=None)]
        summary = summarize(dict(run_attempt=1, run_started_at="2026-12-03T04:58:35Z"), jobs,
                            datetime(2026, 12, 3, 5, 0, 35, tzinfo=timezone.utc))
        self.assertIn("Attempt 1: 120s elapsed", summary)
        self.assertIn("| packages / build | success | 1000000387 | 33s | 2s | 72s |", summary)
        self.assertIn("| stopped | cancelled | 1000000387 | 33s | 2s | 72s |", summary)
        self.assertIn("| never assigned | cancelled | unassigned | 33s | 74s | unknown |", summary)
        self.assertIn("| not selected | skipped | unassigned | 33s | unknown | unknown |", summary)
        self.assertIn("| unknown assignment | success | unknown | 33s | unknown | unknown |", summary)
        self.assertIn("| in progress | in_progress | 1000000387 | 33s | 2s | unknown |", summary)
        self.assertIn("| missing creation time | success | 1000000387 | unknown | unknown | 72s |", summary)
        self.assertIn("216s across 3 completed allocated jobs", summary)

    def test_rerun_excludes_previous_execution_even_with_new_creation_time(self):
        summarize = runpy.run_path(SCRIPTS / "ci_timing.py")["summarize"]
        attempt = dict(run_attempt=2, run_started_at="2026-12-14T06:07:14Z")
        build = dict(name="build", conclusion="success", runner_id=1,
                     created_at="2026-12-14T06:07:16Z", started_at="2026-12-14T05:42:33Z",
                     completed_at="2026-12-14T05:44:26Z")
        guest = dict(build, name="guest", started_at="2026-12-14T06:07:19Z", completed_at="2026-12-14T06:23:01Z")
        summary = summarize(attempt, [build, guest], datetime(2026, 12, 14, 6, 23, 27, tzinfo=timezone.utc))
        self.assertNotIn("| build |", summary)
        self.assertIn("| guest | success | 1 | 2s | 3s | 942s |", summary)
        self.assertIn("942s across 1 completed allocated job.", summary)
        self.assertIn("Excluded 1 job completed before this attempt.", summary)

    def test_go_report_keeps_package_and_top_level_times_separate(self):
        events = [
            {"Package": "cli", "Action": "output", "Output": "fixture: failure details\n"},
            {"Package": "cli", "Test": "TestTLS/slow", "Action": "skip", "Elapsed": 0},
            {"Package": "cli", "Test": "TestTLS/failure", "Action": "fail", "Elapsed": 1},
            {"Package": "cli", "Test": "TestTLS", "Action": "fail", "Elapsed": 2},
            {"Package": "cli", "Action": "fail", "Elapsed": 3},
        ]
        log = io.StringIO()
        summary = io.StringIO()
        report = runpy.run_path(SCRIPTS / "go-test-report.py")["report"]
        report(map(json.dumps, events), summary, log)
        times, failures = summary.getvalue().split("**Failed")
        self.assertIn("`TestTLS` 2.00s", times)
        self.assertIn("`cli` 3.00s", times)
        self.assertNotIn("TestTLS/", times)
        self.assertIn("cli TestTLS/failure", failures)
        self.assertIn("cli TestTLS/slow", failures)
        self.assertEqual(log.getvalue(), "fixture: failure details\n")

    def test_registry_idle_timeout_is_the_only_install_retry(self):
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            npm = root / "npm"
            npm.write_text(r"""#!/bin/sh
echo invoked >> "$CALLS"
echo "npm error code $CODE" >&2
echo "npm error Idle timeout reached for host \`$HOST\`" >&2
if [ "$RECOVER" = yes ] && [ "$(wc -l < "$CALLS")" -ge 2 ]; then exit 0; fi
exit 7
""")
            npm.chmod(0o755)
            calls = root / "calls"
            for code, host, recover, expected, attempts in [
                ("EIDLETIMEOUT", "registry.npmjs.org:443", "yes", 0, 2),
                ("EIDLETIMEOUT", "registry.npmjs.org:443", "no", 7, 2),
                ("EIDLETIMEOUT", "another.example:443", "yes", 7, 1),
                ("EINTEGRITY", "registry.npmjs.org:443", "yes", 7, 1),
                ("1", "registry.npmjs.org:443", "yes", 7, 1),
            ]:
                with self.subTest(code=code, host=host, recover=recover):
                    calls.write_text("")
                    env = dict(os.environ, PATH=str(root) + os.pathsep + os.environ["PATH"],
                               CALLS=str(calls), CODE=code, HOST=host, RECOVER=recover)
                    result = subprocess.run(
                        [sys.executable, SCRIPTS / "ci-npm.py", "install", "fixture"],
                        env=env, stdout=subprocess.PIPE, stderr=subprocess.STDOUT, text=True,
                    )
                    self.assertEqual(result.returncode, expected, result.stdout)
                    self.assertEqual(len(calls.read_text().splitlines()), attempts)
                    self.assertIn(f"npm error code {code}", result.stdout)
                    self.assertIn(f"attempt {attempts} exited {expected}", result.stdout)


if __name__ == "__main__":
    unittest.main()
