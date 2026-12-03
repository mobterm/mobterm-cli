"""Find lower-numbered CI attempts which can be superseded without cancelling their history scan."""
import json
import os
from pathlib import Path
import re
import subprocess
from urllib.parse import urlencode


def recent_runs(branch, event):
    query = urlencode(dict(branch=branch, event=event, per_page=30))
    endpoint = f"repos/{os.environ['GITHUB_REPOSITORY']}/actions/workflows/ci.yml/runs?{query}"
    response = subprocess.check_output(["gh", "api", endpoint], timeout=20)
    return json.loads(response)["workflow_runs"]


def overlaps(event, branch, source, pr, number):
    older = []
    newer = False
    for run in recent_runs(branch, event):
        if (run["event"] != event or run["head_branch"] != branch or run["run_attempt"] != 1
                or (run["head_repository"] or {}).get("full_name") != source):
            continue
        # Fork run payloads may omit pull_requests. CI supplies the exact PR
        # number in its run-name, and the validation group includes it as well.
        if pr and run["display_title"] != f"Validate PR #{pr}":
            continue
        if run["run_number"] < number and run["status"] in ("queued", "in_progress", "waiting", "pending"):
            older.append(int(run["id"]))
        if run["run_number"] > number:
            newer = True
    return older, newer


def retire_targets(run):
    event = run["event"]
    if event not in ("push", "pull_request") or run["run_attempt"] != 1:
        return []
    pr = 0
    if event == "pull_request":
        match = re.fullmatch(r"Validate PR #([1-9][0-9]*)", run["display_title"])
        if not match:
            return []
        pr = int(match[1])
    older, newer = overlaps(event, run["head_branch"], run["head_repository"]["full_name"], pr, run["run_number"])
    if newer:
        older.append(int(run["id"]))
    return [f"ci-validation-{event}-{pr}-{run_id}-1" for run_id in older]


if __name__ == "__main__":
    run = json.loads(Path(os.environ["GITHUB_EVENT_PATH"]).read_bytes())["workflow_run"]
    try:
        slots = retire_targets(run)
    except (KeyError, TypeError, ValueError, OSError, subprocess.SubprocessError):
        print("CI history unavailable; retaining concurrent validation.")
        slots = []
    with open(os.environ["GITHUB_OUTPUT"], "a") as output:
        print(f"slots={json.dumps(slots)}", file=output)
