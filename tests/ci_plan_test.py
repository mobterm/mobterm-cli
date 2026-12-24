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
        for path, extras in {
            "README.md": {"packages"}, "LICENSE": {"packages"}, "THIRD_PARTY.md": {"packages"},
            "internal/cli/message_body.go": set(), "main.go": set(),
            "internal/cli/outbox.go": {"agents", "adapters"},
            "internal/cli/omp_hooks.go": {"agents", "adapters"},
            "internal/cli/antigravity_hooks.go": {"agents", "adapters"},
            "internal/cli/runtime.go": {"packages", "installer"},
            "internal/cli/upgrade_test.go": {"packages", "installer"},
            "internal/cli/uninstall.go": {"packages", "installer"},
            "internal/cli/runtime_machine_darwin.go": {"packages", "installer", "macos"},
            "internal/cli/native_host_linux.go": {"packages", "agents", "adapters"},
            "internal/cli/message_body_arm64_test.go": {"packages"},
            "internal/cli/native_host_freebsd.go": {"packages", "agents", "adapters"},
            "internal/cli/targets.json": {"packages"}, "go.mod": {"packages"}, "go.sum": {"packages"},
            "scripts/package.py": {"packages"}, "install.sh": {"installer", "macos", "packages"},
            "tests/install_test.py": {"installer", "packages"}, "tests/ci_guest.py": set(),
            "internal/cli/native_host_linux_amd64.go": {"packages", "agents", "adapters"},
            "adapters/sample_darwin_arm64_test.go": {"packages", "macos", "agents", "adapters"},
            "internal/cli/help_windows.go": {"packages"}, "adapters/shared/tool.py": {"agents", "adapters"},
            "scripts/test-native-adapters.mjs": {"adapters"},
            "testdata/compatibility-samples.json": {"agents", "adapters"},
            ".github/workflows/ci.yml": set(), "scripts/ci_plan.py": set(), "tests/ci_helpers_test.py": set(),
            "docs/new.txt": set(plan.EXTRAS),
        }.items():
            with self.subTest(path=path):
                self.assertEqual(plan.classify({path: plan.path_checks(path)}), ("daily", extras))
        docs = {path: plan.path_checks(path) for path in ("docs/compatibility.md", "docs/install.md", "AGENTS.md")}
        self.assertEqual(plan.classify(docs), ("docs", set()))
        self.assertEqual(plan.classify(docs, {"main.go": plan.path_checks("main.go")}), ("daily", set()))
        self.assertEqual(plan.classify({}), ("daily", set()))

    def test_workflow_outputs(self):
        head = "a" * 40
        with tempfile.TemporaryDirectory() as tmp:
            event, outputs, summary = (Path(tmp) / file for file in ("event", "outputs", "summary"))
            event.write_text('{"ref":"refs/heads/main"}')
            env = dict(GITHUB_EVENT_PATH=str(event), GITHUB_SHA=head, GITHUB_RUN_ATTEMPT="1", GITHUB_RUN_NUMBER="2",
                       GITHUB_OUTPUT=str(outputs), GITHUB_STEP_SUMMARY=str(summary), GITHUB_REPOSITORY="example/fixture")
            for profile, extras in (("docs", set()), ("daily", {"packages", "installer"}),
                                    ("full", set(plan.EXTRAS)), ("superseded", set())):
                outputs.write_text("")
                with (patch.dict(os.environ, **env, GITHUB_EVENT_NAME="push"),
                      patch.object(plan, "git", return_value=head.encode()),
                      patch.object(plan, "overlaps", return_value=([], profile == "superseded")),
                      patch.object(plan, "select", return_value=(profile, extras, "test")) as select,
                      patch("sys.stdout", new=None)):
                    plan.main()
                self.assertEqual(select.called, profile != "superseded")
                result = dict(line.split("=") for line in outputs.read_text().splitlines())
                self.assertEqual(result.pop("profile"), profile)
                self.assertEqual(result, {k: ("true" if k in extras else "false") for k in
                                          ("packages", "installer", "agents", "adapters", "macos")})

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
            fallback = ("daily", set(plan.EXTRAS))
            for tested, expected in ((base, ("daily", {"agents", "adapters"})), (code, ("docs", set())), (None, fallback)):
                with patch.object(plan, "successful_base", return_value=tested):
                    self.assertEqual(plan.select("push", event, tip)[:2], expected)
            with patch.object(plan, "successful_base", side_effect=subprocess.TimeoutExpired("gh", 20)):
                self.assertEqual(plan.select("push", event, tip)[:2], fallback)
        # Inspect committed blobs even when the working tree is on a newer revision.
        prior = commit("internal/cli/help.go", "package cli")
        self.assertEqual(plan.classify(plan.changed(tip, prior)), ("daily", set()))  # newly added
        ordinary = commit("internal/cli/help.go", "package cli\n// update")
        constrained = commit("internal/cli/help.go", "//go:build linux && arm64\n\npackage cli")
        still_constrained = commit("internal/cli/help.go", "//go:build linux && arm64\n\npackage cli\n// update")
        removed = commit("internal/cli/help.go", "package cli")
        legacy = commit("internal/cli/help.go", "// +build arm64\n\npackage cli")
        bom = commit("internal/cli/help.go", "\ufeff  //go:build amd64\n\npackage cli")
        darwin = commit("internal/cli/help.go", "//go:build darwin\n\npackage cli")
        launchd = commit("internal/cli/help.go", 'package cli\nconst backend = "launchd"')
        for a, b in [(ordinary, constrained), (constrained, still_constrained), (still_constrained, removed),
                     (removed, legacy), (removed, bom)]:
            self.assertEqual(plan.classify(plan.changed(a, b)), ("daily", {"packages"}))
        for a, b in [(ordinary, darwin), (darwin, ordinary), (ordinary, launchd), (launchd, ordinary)]:
            self.assertEqual(plan.classify(plan.changed(a, b)), ("daily", {"packages", "macos"}))
        plan.git("checkout", "-qb", "topic")
        plan.git("mv", "internal/cli/outbox.go", "docs/moved.md")
        feature = commit("docs/usage.md", "more")
        plan.git("checkout", "-q", "main")
        base = commit("docs/other.md", "main")
        plan.git("merge", "--no-ff", "-qm", "test merge", "topic")
        merge = plan.git("rev-parse", "HEAD").decode().strip()
        pr = dict(pull_request=dict(base=dict(sha=base), head=dict(sha=feature)))
        self.assertEqual(plan.select("pull_request", pr, merge)[:2], ("daily", {"agents", "adapters"}))
        self.assertEqual(plan.select("pull_request", pr, feature)[:2], fallback)
        for event_name in ("schedule", "workflow_dispatch"):
            self.assertEqual(plan.select(event_name, {}, merge)[:2], ("full", set(plan.EXTRAS)))


if __name__ == "__main__":
    unittest.main()
