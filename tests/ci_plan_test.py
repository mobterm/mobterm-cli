import os
from pathlib import Path
import subprocess
import sys
import tempfile
import unittest
from unittest.mock import patch

sys.path.insert(0, str(Path(__file__).resolve().parents[1] / "scripts"))
import ci_plan as plan


class PlanTest(unittest.TestCase):
    def test_consumers_and_unknown_changes(self):
        for path, profile in {
            "docs/compatibility.md": "docs", "docs/install.md": "docs", "README.md": "daily",
            "LICENSE": "daily", "THIRD_PARTY.md": "daily", "internal/cli/message_body.go": "daily",
            "internal/cli/outbox.go": "integration", "internal/cli/runtime.go": "full",
            "internal/cli/native_host_linux.go": "full", "internal/cli/message_body_arm64_test.go": "full",
            "internal/cli/native_host_freebsd.go": "full", "internal/cli/targets.json": "full",
            "scripts/package.py": "full", "install.sh": "full", "tests/ci_guest.py": "full",
            "internal/cli/native_host_linux_amd64.go": "full", "adapters/sample_darwin_arm64_test.go": "full",
            "internal/cli/help_windows.go": "full", "adapters/shared/tool.py": "full",
            "testdata/compatibility-samples.json": "full",
            ".github/workflows/ci.yml": "full", "scripts/ci_plan.py": "full", "docs/new.txt": "full",
        }.items():
            with self.subTest(path=path):
                self.assertEqual(plan.path_profile(path), profile)
        self.assertEqual(plan.classify(set()), "full")

    def test_history_requires_successful_code_gate(self):
        job = dict(name="CI gate", head_sha="a", conclusion="success",
                   steps=[dict(name="Record validated code", conclusion="success")])
        self.assertTrue(plan.code_gate([job], "a"))
        self.assertFalse(plan.code_gate([job], "b"))
        for result in ("skipped", "cancelled", "neutral", "failure"):
            self.assertFalse(plan.code_gate([dict(job, conclusion=result)], "a"))
            self.assertFalse(plan.code_gate([dict(job, steps=[dict(job["steps"][0], conclusion=result)])], "a"))

    def test_cumulative_push_and_merge(self):
        with tempfile.TemporaryDirectory() as tmp:
            before = Path.cwd()
            try:
                os.chdir(tmp)
                self.exercise_git_events()
            finally:
                os.chdir(before)

    def exercise_git_events(self):
        def commit(file, text):
            path = Path(file)
            path.parent.mkdir(parents=True, exist_ok=True)
            path.write_text(text)
            plan.git("add", "-A")
            plan.git("commit", "-qm", "sample")
            return plan.git("rev-parse", "HEAD").decode().strip()

        plan.git("init", "-qb", "main")
        plan.git("config", "user.name", "Fixture")
        plan.git("config", "user.email", "fixture@example.invalid")
        commit("internal/cli/outbox.go", "original")
        base = commit("docs/install.md", "base")
        code = commit("internal/cli/outbox.go", "code")
        tip = commit("docs/install.md", "docs")
        ref = "refs/heads/main"
        event = dict(after=tip, before=code, ref=ref)
        with patch.dict(os.environ, GITHUB_REF=ref, GITHUB_REPOSITORY="example/fixture"):
            for tested, expected in ((base, "integration"), (code, "docs"), (None, "full")):
                with patch.object(plan, "successful_base", return_value=tested):
                    self.assertEqual(plan.select("push", event, tip)[0], expected)
            with patch.object(plan, "successful_base", side_effect=subprocess.TimeoutExpired("gh", 20)):
                self.assertEqual(plan.select("push", event, tip)[0], "full")
        # Inspect committed blobs even when the working tree is on a newer revision.
        prior = commit("internal/cli/help.go", "package cli")
        self.assertEqual(plan.classify(plan.changed(tip, prior)), "full")  # newly added
        ordinary = commit("internal/cli/help.go", "package cli\n// update")
        constrained = commit("internal/cli/help.go", "//go:build linux && arm64\n\npackage cli")
        still_constrained = commit("internal/cli/help.go", "//go:build linux && arm64\n\npackage cli\n// update")
        removed = commit("internal/cli/help.go", "package cli")
        legacy = commit("internal/cli/help.go", "// +build arm64\n\npackage cli")
        bom = commit("internal/cli/help.go", "\ufeff  //go:build amd64\n\npackage cli")
        for a, b, profile in [(prior, ordinary, "daily"), (ordinary, constrained, "full"),
                              (constrained, still_constrained, "full"), (still_constrained, removed, "full"),
                              (removed, legacy, "full"), (removed, bom, "full")]:
            self.assertEqual(plan.classify(plan.changed(a, b)), profile)
        plan.git("checkout", "-qb", "topic")
        plan.git("mv", "internal/cli/outbox.go", "docs/moved.md")
        feature = commit("docs/usage.md", "more")
        plan.git("checkout", "-q", "main")
        base = commit("docs/other.md", "main")
        plan.git("merge", "--no-ff", "-qm", "test merge", "topic")
        merge = plan.git("rev-parse", "HEAD").decode().strip()
        pr = dict(pull_request=dict(base=dict(sha=base), head=dict(sha=feature)))
        self.assertEqual(plan.select("pull_request", pr, merge)[0], "full")
        self.assertEqual(plan.select("pull_request", pr, feature)[0], "full")
        for event_name in ("schedule", "workflow_dispatch"):
            self.assertEqual(plan.select(event_name, {}, merge)[0], "full")


if __name__ == "__main__":
    unittest.main()
