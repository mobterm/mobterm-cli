"""Select CI coverage against the last proven code tree or the PR test merge."""
import json
import os
import re
import subprocess
from pathlib import Path, PurePosixPath
from urllib.parse import urlencode

from ci_order import overlaps


def git(*args):
    return subprocess.check_output(["git", *args])


def sha(value):
    if not re.fullmatch("[0-9a-f]{40}", value or "") or value == "0" * 40:
        raise ValueError("invalid commit ID")
    return value


PROFILES = ("docs", "daily", "integration", "full")
# Go's implicit filename constraints, including _GOOS_GOARCH and _test variants.
GO_PLATFORM_SUFFIXES = set("""
    aix android darwin dragonfly freebsd hurd illumos ios js linux nacl netbsd openbsd plan9 solaris wasip1 windows zos
    386 amd64 amd64p32 arm armbe arm64 arm64be loong64 mips mipsle mips64 mips64le mips64p32 mips64p32le
    ppc ppc64 ppc64le riscv riscv64 s390 s390x sparc sparc64 wasm
""".split())
GO_BUILD_CONSTRAINT = re.compile(rb"(?m)^(?:\xef\xbb\xbf)?[ \t]*//(?:go:build|[ \t]*\+build)\b")


def changed(base, head):
    # NUL-delimited status/path pairs. A rename is a deletion plus an addition.
    fields = iter(git("diff", "--no-renames", "--name-status", "-z", base, head, "--").split(b"\0")[:-1])
    changes = set()
    for raw_status in fields:
        path = os.fsdecode(next(fields))
        status = raw_status.decode("ascii")
        profile = path_profile(path)
        if status != "M" and profile != "docs":
            profile = "full"
        elif path.endswith(".go") and profile != "full":
            # Read both immutable blobs: adding, removing or retaining a build
            # constraint can change which native runner compiles or runs a test.
            if any(GO_BUILD_CONSTRAINT.search(git("cat-file", "blob", f"{rev}:{path}")) for rev in (base, head)):
                profile = "full"
        changes.add((path, profile))
    return changes


def path_profile(path):
    p = PurePosixPath(path)
    if path in {"CONTRIBUTING.md", "AGENTS.md"} or (p.parent == PurePosixPath("docs") and p.suffix == ".md"):
        return "docs"
    if path in {"LICENSE", "README.md", "THIRD_PARTY.md"}:
        return "daily"  # package.py embeds these files
    name = p.stem.removesuffix("_test")
    if p.suffix == ".go" and name.rpartition("_")[2] in GO_PLATFORM_SUFFIXES:
        return "full"
    if p.parts[0] == "adapters" and p.suffix in {".go", ".js", ".ts", ".json"}:
        return "integration"
    if p.parent == PurePosixPath("internal/cli") and p.suffix == ".go":
        if name.startswith(("message_", "protocol", "human_results", "help", "visible_notice")):
            return "daily"
        if name.startswith(("api", "compatibility", "discovery", "native_", "codex_", "claude_",
                            "opencode_", "hook", "reconcile", "outbox", "activity", "events")):
            return "integration"
    return "full"


def classify(changes):
    return max((profile for _, profile in changes), key=PROFILES.index, default="full")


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
        return classify(files), f"PR head {tip}, merge {head}, base {base}, {len({p for p, _ in files})} paths"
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
    try:
        pr = event.get("pull_request")
        newer = False
        if event_name in ("push", "pull_request") and os.environ["GITHUB_RUN_ATTEMPT"] == "1":
            _, newer = overlaps(event_name, pr["head"]["ref"] if pr else event["ref"][11:],
                                pr["head"]["repo"]["full_name"] if pr else os.environ["GITHUB_REPOSITORY"],
                                pr["number"] if pr else 0, int(os.environ["GITHUB_RUN_NUMBER"]))
    except (KeyError, TypeError, ValueError, OSError, subprocess.SubprocessError):
        newer = False
        print("Run ordering unavailable; retaining concurrent validation.")
    if newer:
        profile, why = "superseded", "a higher-numbered run exists for this branch or PR"
    else:
        profile, why = select(event_name, event, head)
    descriptions = {
        "superseded": "Obsolete validation skipped; this run cannot establish a passing gate.",
        "docs": "Documentation contract only. No code or packaged inputs changed.",
        "daily": "Two primary native hosts, short Go suites, adapters and all release packages.",
        "integration": "Two primary hosts, unshortened Go suites and pinned real Agent integrations.",
        "full": "Eight native environments, full Go suites, pinned real Agents, installers and target OS guests.",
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
