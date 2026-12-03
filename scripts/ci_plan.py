"""Select CI coverage against the last proven code tree or the PR test merge."""
import json
import os
import re
import subprocess
from pathlib import Path, PurePosixPath
from urllib.parse import urlencode


def git(*args):
    return subprocess.check_output(["git", *args])


def sha(value):
    if not re.fullmatch("[0-9a-f]{40}", value or "") or value == "0" * 40:
        raise ValueError("invalid commit ID")
    return value


def changed(base, head):
    # Without rename detection Git returns both paths, even for a pure rename.
    names = git("diff", "--no-renames", "--name-only", "-z", base, head, "--")
    return {os.fsdecode(name) for name in names.split(b"\0") if name}


def path_profile(path):
    p = PurePosixPath(path)
    if path in {"CONTRIBUTING.md", "AGENTS.md"} or (p.parent == PurePosixPath("docs") and p.suffix == ".md"):
        return "docs"
    if path in {"LICENSE", "README.md", "THIRD_PARTY.md"}:
        return "daily"  # package.py embeds these files
    if p.parts[0] == "adapters":
        return "integration"
    if p.parent == PurePosixPath("internal/cli") and p.suffix == ".go":
        name = p.stem.removesuffix("_test")
        if name.endswith(("_linux", "_darwin")):
            return "full"
        if name.startswith(("message_", "protocol", "human_results", "help", "visible_notice")):
            return "daily"
        if name.startswith(("api", "compatibility", "discovery", "native_", "codex_", "claude_",
                            "opencode_", "hook", "reconcile", "outbox", "activity", "events")):
            return "integration"
    return "full"


PROFILES = ("docs", "daily", "integration", "full")


def classify(files):
    return max((path_profile(p) for p in files), key=PROFILES.index, default="full")


def api(endpoint):
    return json.loads(subprocess.check_output(["gh", "api", endpoint], timeout=20))


def code_gate(jobs, commit_id):
    return any(job["name"] == "CI gate" and job["head_sha"] == commit_id
               and job["conclusion"] == "success"
               and any(s["name"] == "Record validated code" and s["conclusion"] == "success"
                       for s in job["steps"]) for job in jobs)


def successful_base(repo, branch, head):
    prefix = f"repos/{repo}/actions"
    query = urlencode(dict(branch=branch, event="push", status="success", per_page=12))
    runs = api(f"{prefix}/workflows/ci.yml/runs?{query}")["workflow_runs"]
    for run in runs:
        candidate = sha(run["head_sha"])
        if (run["head_branch"] != branch or run["event"] != "push" or run["conclusion"] != "success"
                or run["head_repository"]["full_name"] != repo or candidate == head):
            continue
        if subprocess.run(["git", "merge-base", "--is-ancestor", candidate, head],
                          stderr=subprocess.DEVNULL).returncode != 0:
            continue
        jobs = api(f'{prefix}/runs/{int(run["id"])}/attempts/{int(run["run_attempt"])}/jobs?per_page=100')
        if code_gate(jobs["jobs"], candidate):
            return candidate
    return None


def select(event_name, event, head):
    if event_name in ("schedule", "workflow_dispatch"):
        return "full", "explicit full run"
    if event_name == "pull_request":
        pr = event["pull_request"]
        base, tip = sha(pr["base"]["sha"]), sha(pr["head"]["sha"])
        parents = git("show", "-s", "--format=%P", head).decode().split()
        if parents != [base, tip]:
            return "full", "unrecognized PR merge parents"
        common = git("merge-base", base, tip).decode().strip()
        files = changed(common, tip) | changed(base, head)
        return classify(files), f"PR head {tip}, merge {head}, base {base}, {len(files)} paths"
    if event_name != "push" or sha(event["after"]) != head or event["ref"] != os.environ["GITHUB_REF"]:
        raise ValueError("unsupported event or push identity mismatch")
    if not event["ref"].startswith("refs/heads/"):
        raise ValueError("expected a branch push")
    try:
        base = successful_base(os.environ["GITHUB_REPOSITORY"], event["ref"][11:], head)
    except (ValueError, KeyError, TypeError, OSError, subprocess.SubprocessError):
        return "full", "successful code validation history unavailable"
    if not base:
        return "full", "no proven code ancestor among recent successful push runs"
    files = changed(base, head)
    return classify(files), f"cumulative changes since validated {base}, {len(files)} paths"


def main():
    head = git("rev-parse", "HEAD").decode().strip()
    if head != sha(os.environ["GITHUB_SHA"]):
        raise ValueError("checkout differs from event commit")
    event_name = os.environ["GITHUB_EVENT_NAME"]
    event = json.loads(Path(os.environ["GITHUB_EVENT_PATH"]).read_bytes())
    profile, why = select(event_name, event, head)
    descriptions = {
        "docs": "Documentation contract only. No code or packaged inputs changed.",
        "daily": "Two primary native hosts, short Go suites, adapters and four packages.",
        "integration": "Two primary hosts, unshortened Go suites and pinned real Agent integrations.",
        "full": "Eight native environments, full Go suites, pinned real Agents and installer coverage.",
    }
    report = (f"**{profile}** · {event_name} · `{head}` · attempt {os.environ['GITHUB_RUN_ATTEMPT']}\n\n"
              f"{why}. {descriptions[profile]} Public history is scanned independently.")
    print(report)
    with open(os.environ["GITHUB_OUTPUT"], "a") as output:
        print(f"profile={profile}", file=output)
    with open(os.environ["GITHUB_STEP_SUMMARY"], "a") as summary:
        print(report, file=summary)


if __name__ == "__main__":
    main()
