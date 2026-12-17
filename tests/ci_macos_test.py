"""Runner assignment, cancellation attribution and isolated dispatch."""
import os
from pathlib import Path
import sys
import tempfile
import unittest
from unittest.mock import patch

sys.path.insert(0, str(Path(__file__).resolve().parents[1] / "scripts"))
import ci_macos as mac


LABEL = "macos-26"
RUN = 42
PATH = f"actions/runs/{RUN}"
JOBS = PATH + "/attempts/1/jobs"


def response(status="completed", conclusion="cancelled", **fields):
    job = dict(id=91, run_id=RUN, labels=[LABEL], runner_id=0, runner_name="", steps=[],
               status=status, conclusion=conclusion)
    job.update(fields)
    return dict(total_count=1, jobs=[job])


class MacCheck(unittest.TestCase):
    def simulate(self, *responses):
        events = iter(responses)

        def api(path, body=None):
            expected, payload = next(events)
            self.assertEqual(path, expected)
            self.assertEqual(body, {} if expected.endswith("/cancel") else None)
            return payload

        with patch.object(mac, "api", side_effect=api), patch.object(mac.time, "sleep"), \
                patch.object(mac.time, "monotonic", side_effect=[0, 119, 120, 125, 200]):
            return mac.wait_for_mac(RUN, LABEL)

    def test_hosted_capacity_only(self):
        notes = "check-runs/91/annotations"
        result = self.simulate((JOBS, response()), (notes, [{"message": mac.NO_RUNNER}]))
        self.assertIn("skipped", result)
        for message in ("The run was canceled by a user.", "Canceling since a higher priority waiting request",
                        "Due to capacity constraints, jobs targeting macOS arm64 runners may experience longer queue times."):
            with self.assertRaises(RuntimeError):
                self.simulate((JOBS, response()), (notes, [{"message": message}]))

    def test_deadline_waits_for_confirmed_cancellation(self):
        queued = (JOBS, response("queued", None))
        requests = [queued, queued, (PATH + "/cancel", None)]
        self.assertIn("skipped", self.simulate(*requests, (JOBS, response())))
        with self.assertRaises(RuntimeError):
            self.simulate(*requests, (JOBS, response(runner_id=11, steps=[{}])))
        with self.assertRaises(RuntimeError):
            self.simulate(*requests, queued, queued)

    def test_assigned_before_deadline_can_finish_later(self):
        self.assertEqual("passed", self.simulate(
            (JOBS, response("queued", None)), (JOBS, response("in_progress", None, runner_id=11)),
            (JOBS, response(conclusion="success", runner_id=11, steps=[{}]))))

    def test_no_waiver_for_test_or_identity_failures(self):
        for fields in (dict(conclusion="failure"), dict(conclusion="timed_out"), dict(runner_id=11),
                       dict(steps=[{}]), dict(labels=["ubuntu-24.04"]), dict(run_id=5), dict(conclusion="skipped")):
            with self.subTest(fields=fields), self.assertRaises(RuntimeError):
                self.simulate((JOBS, response(**fields)))

    def test_dispatch_binds_build_and_tracks_only_returned_run(self):
        with tempfile.TemporaryDirectory() as tmp:
            summary = Path(tmp) / "summary"
            env = dict(GITHUB_RUN_ID="41", GITHUB_SHA="a"*40, WORKFLOW_REF="v1.0.0", FULL="false",
                       GITHUB_SERVER_URL="https://example.org", GITHUB_REPOSITORY="owner/repo",
                       PACKAGE_VERSION="v1.0.0", ARTIFACT_ID="123", MAC_LABEL=LABEL, GITHUB_STEP_SUMMARY=str(summary))
            with patch.dict(os.environ, env), patch.object(mac, "api", return_value={"workflow_run_id": RUN}) as api, \
                    patch.object(mac, "wait_for_mac", return_value="passed") as wait:
                mac.main()
            api.assert_called_once_with("actions/workflows/macos.yml/dispatches",
                {"ref": "v1.0.0", "inputs": {"source-run": "41", "artifact-id": "123", "commit": "a"*40,
                                             "version": "v1.0.0", "runner": LABEL, "full": False}})
            wait.assert_called_once_with(RUN, LABEL)
            self.assertIn("passed", summary.read_text())


if __name__ == "__main__":
    unittest.main()
