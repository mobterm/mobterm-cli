"""Report the allocated runner time of completed jobs in this attempt."""
from datetime import datetime
import json
import os
import subprocess


def instant(value):
    if value:
        parsed = datetime.fromisoformat(value.replace("Z", "+00:00"))
        if parsed.tzinfo is not None:
            return parsed
    return None


def seconds(begin, end):
    if begin is not None and end is not None and end >= begin:
        return int((end - begin).total_seconds())
    return None


def duration(seconds):
    return "unknown" if seconds is None else f"{seconds}s"


def summarize(attempt, jobs, now):
    started = instant(attempt.get("run_started_at"))
    wall = seconds(started, now)
    rows = [f"Attempt {attempt['run_attempt']}: {duration(wall)} elapsed through this report. "
            "Creation offset is relative to attempt start. Runner wait ends at assignment "
            "or cancellation for jobs that never received a runner.",
            "", "| Job | Result | Runner | Creation offset | Runner wait | Active time |",
            "| --- | --- | --- | ---: | ---: | ---: |"]
    total = 0
    measured = 0
    reused = 0
    for job in jobs:
        end = instant(job.get("completed_at"))
        # A failed-job rerun copies successful jobs with new IDs and creation
        # timestamps but retains the earlier attempt's actual execution times.
        if attempt["run_attempt"] > 1 and started and end and end < started:
            reused += 1
            continue
        created = instant(job.get("created_at"))
        runner_id = job.get("runner_id")
        start = instant(job.get("started_at")) if runner_id else None
        # Actions can set started_at to created_at even without an allocation.
        unassigned = runner_id == 0 and job["conclusion"] == "cancelled"
        wait = seconds(created, end if unassigned else start)
        active = seconds(start, end)
        if active is not None:
            total += active
            measured += 1
        assignment = "unassigned" if runner_id == 0 else str(runner_id or "unknown")
        rows.append(f"| {job['name']} | {job['conclusion'] or job['status']} | {assignment} | "
                    f"{duration(seconds(started, created))} | {duration(wait)} | "
                    f"{duration(active)} |")
    noun = "job" if measured == 1 else "jobs"
    rows.extend(["", f"Measured active time totals {total}s across {measured} completed allocated {noun}. "
                 "Concurrent jobs overlap in wall time."])
    if reused:
        noun = "job" if reused == 1 else "jobs"
        rows.append(f"Excluded {reused} {noun} completed before this attempt.")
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
