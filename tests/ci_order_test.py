import sys
import unittest
from pathlib import Path
from unittest.mock import patch

sys.path.insert(0, str(Path(__file__).resolve().parents[1] / "scripts"))
from ci_order import retire_targets


def run_row(number, **values):
    row = dict(event="push", head_branch="Topic", head_repository={"full_name": "org/repo"},
               run_attempt=1, run_number=number, id=number + 1000, status="in_progress", display_title="Validate Topic")
    return dict(row, **values)


class ValidationOrder(unittest.TestCase):
    def targets(self, current, visible):
        with patch("ci_order.recent_runs", return_value=visible):
            return retire_targets(current)

    def test_both_arrival_orders_can_only_evict_old_slots(self):
        old, new = run_row(7), run_row(8)
        self.assertEqual(self.targets(old, [old]), [])
        self.assertEqual(self.targets(old, [old, new]), ["ci-validation-push-0-1007-1"])
        self.assertEqual(self.targets(new, [new, old]), ["ci-validation-push-0-1007-1"])
        self.assertEqual(self.targets(dict(new, run_attempt=2), [old, new]), [])

    def test_distinct_branches_events_attempts_and_prs(self):
        rows = [run_row(7, **change) for change in [
            dict(head_branch="topic"), dict(event="pull_request"), dict(run_attempt=2), dict(event="schedule"),
            dict(event="workflow_dispatch"), dict(head_repository={"full_name": "other/repo"})]]
        self.assertEqual(self.targets(run_row(8), rows), [])
        for event in ("schedule", "workflow_dispatch"):
            self.assertEqual(self.targets(run_row(8, event=event), [run_row(7)]), [])
        pr_runs = [run_row(n, event="pull_request", display_title=f"Validate PR #{p}")
                   for n, p in [(7, 40), (8, 42), (10, 41)]]
        self.assertEqual(self.targets(run_row(9, event="pull_request", display_title="Validate PR #42"), pr_runs),
                         ["ci-validation-pull_request-42-1008-1"])
        self.assertEqual(self.targets(run_row(9, event="pull_request", display_title="unknown"), pr_runs), [])


if __name__ == "__main__":
    unittest.main()
