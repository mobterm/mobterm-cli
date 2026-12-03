"""Stream go test -json output and add timing, failures and skips to the job summary."""

import json
import os
import sys


def report(events, summary, log):
    packages = []
    tests = []
    skipped = []
    failed = []
    for line in events:
        event = json.loads(line)
        output = event.get("Output")
        if output:
            log.write(output)
        action = event["Action"]
        if action not in ("pass", "skip", "fail"):
            continue
        package = event["Package"]
        test = event.get("Test", "")
        name = f"{package} {test}".strip()
        if action == "fail":
            failed.append(name)
        if action == "skip":
            skipped.append(name)
        if not test:
            packages.append((event.get("Elapsed", 0), package, action))
        elif "/" not in test:
            tests.append((event.get("Elapsed", 0), test, action))

    print("### Go tests", file=summary)
    print(f"Go module/build cache exact hit: {os.getenv('GO_CACHE_HIT') or 'unknown'}. "
          "Test result reuse disabled by `-count=1`.\n", file=summary)
    for heading, rows in (("Packages", packages), ("Slowest top-level tests", tests)):
        print(f"**{heading}**\n", file=summary)
        for elapsed, name, action in sorted(rows, reverse=True)[:12]:
            print(f"- `{name}` {elapsed:.2f}s ({action})", file=summary)
        print(file=summary)
    for heading, names in (("Failed", failed), ("Skipped", skipped)):
        print(f"**{heading} ({len(names)})**\n", file=summary)
        for name in names:
            print(f"- `{name}`", file=summary)
        print(file=summary)


if __name__ == "__main__":
    with open(os.environ["GITHUB_STEP_SUMMARY"], "a", encoding="utf-8") as summary:
        report(sys.stdin, summary, sys.stdout)
