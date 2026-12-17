"""Supervise exactly one dispatched Mac. Only an unallocated runner can be waived."""
import json
import os
import subprocess
import time
from pathlib import Path

QUEUE_SECONDS = 120
NO_RUNNER = "The job was not acquired by Runner of type hosted even after multiple attempts"


def api(path, body=None):
    args = ["gh", "api", "-H", "X-GitHub-Api-Version: 2026-03-10",
            f"repos/{os.environ['GITHUB_REPOSITORY']}/{path}"]
    if body is not None:
        args += ["--method", "POST", "--input", "-"]
    # Never retry a dispatch or cancellation after an ambiguous response.
    for attempt in range(3):
        try:
            raw = subprocess.check_output(args, input=None if body is None else json.dumps(body).encode(), timeout=20)
            break
        except (subprocess.CalledProcessError, subprocess.TimeoutExpired):
            if body is not None or attempt == 2:
                raise
            time.sleep(2)
    return json.loads(raw) if raw.strip() else None


def unassigned(job):
    # started_at can equal created_at even when no machine ever took the job.
    return (job.get("runner_id") in (0, None) and not job.get("runner_name")
            and job.get("steps") == [])


def wait_for_mac(run_id, label):
    path = f"actions/runs/{run_id}"
    deadline = time.monotonic() + QUEUE_SECONDS
    cancelled_at = None
    assigned = False
    while True:
        data = api(path + "/attempts/1/jobs")
        jobs = data["jobs"]
        if data["total_count"] != len(jobs) or len(jobs) > 1:
            raise RuntimeError("Expected a single Mac job")
        now = time.monotonic()
        if jobs:
            job = jobs[0]
            if job["labels"] != [label] or job["run_id"] != run_id:
                raise RuntimeError("Unexpected native runner or workflow identity")
            if not unassigned(job):
                assigned = True
            if job["status"] == "completed":
                result = job["conclusion"]
                if result == "success" and assigned and job["steps"]:
                    return "passed"
                if result == "cancelled" and not assigned and job.get("runner_id") == 0:
                    if cancelled_at is not None:
                        return "skipped (unassigned after 120s)"
                    notes = api(f"check-runs/{job['id']}/annotations")
                    if any(n["message"] == NO_RUNNER for n in notes):
                        return "skipped (GitHub could not allocate a runner)"
                raise RuntimeError(f"Native check ended with {result} without a capacity exemption")
            if not assigned and now >= deadline and cancelled_at is None:
                if job["status"] != "queued":
                    raise RuntimeError("Unconfirmed runner state after queue deadline")
                api(path + "/cancel", {})
                cancelled_at = now
                # A runner may have picked up the job during cancellation. Recheck.
            if cancelled_at is not None and now - cancelled_at > 60:
                raise RuntimeError("GitHub did not confirm cancellation")
        elif now >= deadline:
            raise RuntimeError("Mac job never appeared")
        time.sleep(10 if assigned else 5)


def main():
    env = os.environ
    label = env["MAC_LABEL"]
    inputs = {"source-run": env["GITHUB_RUN_ID"], "commit": env["GITHUB_SHA"],
              "artifact-id": env["ARTIFACT_ID"], "version": env["PACKAGE_VERSION"],
              "runner": label, "full": env["FULL"] == "true"}
    dispatch = api("actions/workflows/macos.yml/dispatches", {"ref": env["WORKFLOW_REF"], "inputs": inputs})
    run_id = int(dispatch["workflow_run_id"])
    url = f"{env['GITHUB_SERVER_URL']}/{env['GITHUB_REPOSITORY']}/actions/runs/{run_id}"
    print(f"Following {label} at {url}", flush=True)
    with Path(env["GITHUB_STEP_SUMMARY"]).open("a") as summary:
        print(f"[{label}]({url}) for artifact {inputs['artifact-id']}", file=summary, flush=True)
        try:
            result = wait_for_mac(run_id, label)
        except KeyboardInterrupt:
            # Retiring a superseded CI attempt should also retire its child.
            api(f"actions/runs/{run_id}/cancel", {})
            raise
        print(result, file=summary)
    print(f"{label} {result}")


if __name__ == "__main__":
    main()
