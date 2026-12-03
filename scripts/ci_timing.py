"""Report the allocated runner time of completed jobs in this attempt."""
from datetime import datetime
import json
import os
import subprocess


def instant(value):
    return datetime.fromisoformat(value.replace("Z", "+00:00"))


def summarize(attempt, jobs, now):
    started = instant(attempt["run_started_at"])
    wall = int((now - started).total_seconds())
    rows = [f"Attempt {attempt['run_attempt']}: {wall}s elapsed through this report. "
            "Start offsets include dependencies and runner queueing. Active time is counted only for allocated jobs.",
            "", "| Job | Result | Start offset | Allocated time |", "| --- | --- | ---: | ---: |"]
    total = 0
    for job in jobs:
        active = offset = "—"
        if job["runner_id"] and job["started_at"] and job["completed_at"]:
            start = instant(job["started_at"])
            elapsed = int((instant(job["completed_at"]) - start).total_seconds())
            total += elapsed
            active, offset = f"{elapsed}s", f"{int((start - started).total_seconds())}s"
        rows.append(f"| {job['name']} | {job['conclusion'] or job['status']} | {offset} | {active} |")
    rows.extend(["", f"Completed allocated jobs total {total}s. Concurrent jobs overlap in wall time."])
    return "\n".join(rows)


def api(path):
    return json.loads(subprocess.check_output(["gh", "api", path], timeout=20))


if __name__ == "__main__":
    endpoint = (f"repos/{os.environ['GITHUB_REPOSITORY']}/actions/runs/{os.environ['GITHUB_RUN_ID']}"
                f"/attempts/{os.environ['GITHUB_RUN_ATTEMPT']}")
    try:
        attempt = api(endpoint)
        jobs = api(endpoint + "/jobs?per_page=100")
        if jobs["total_count"] != len(jobs["jobs"]):
            raise ValueError("incomplete job list")
        report = summarize(attempt, jobs["jobs"], datetime.now().astimezone())
    except (OSError, subprocess.SubprocessError, KeyError, TypeError, ValueError):
        report = "Attempt timing is unavailable. See the Actions job timeline."
    with open(os.environ["GITHUB_STEP_SUMMARY"], "a") as summary:
        print(report, file=summary)
