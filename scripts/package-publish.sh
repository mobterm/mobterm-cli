#!/usr/bin/env bash
# Called only by the official tag job after validation of its artifact.
set -euo pipefail
[[ "$GITHUB_EVENT_NAME" == push && "$GH_REPO" == mobterm/mobterm-cli && "$GITHUB_REPOSITORY" == "$GH_REPO" ]]
[[ "$RELEASE_COMMIT" == "$(git rev-parse HEAD)" ]]
# Include drafts; a request failure must also stop publication.
tags=$(gh api --paginate "repos/$GH_REPO/releases?per_page=100" --jq '.[].tag_name')
if grep -Fxq -- "$GITHUB_REF_NAME" <<< "$tags"; then
  echo 'Release already exists; refusing to overwrite it.' >&2
  exit 1
fi
remote_tag=$(bash "$(dirname "$0")/package-tag.sh")
test "$remote_tag" = "$TAG_OBJECT"
gh release create "$GITHUB_REF_NAME" --verify-tag --target "$RELEASE_COMMIT" \
  --title "mobterm-cli $GITHUB_REF_NAME" \
  --notes "Choose the archive for your host from the installation guide. Verify checksums.txt before installation. macOS binaries are unsigned and not notarized." \
  dist/*.tar.gz dist/checksums.txt
