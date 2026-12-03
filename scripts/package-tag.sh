#!/usr/bin/env bash
# Verify the tag object and its peeled commit against the push and checkout.
set -euo pipefail
[[ "$GITHUB_REF_NAME" =~ ^v(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)$ ]]
[[ "$GITHUB_REF" == "refs/tags/$GITHUB_REF_NAME" ]]
git fetch --quiet --no-tags --depth=1 origin "$GITHUB_REF"
tag=$(git rev-parse FETCH_HEAD)
commit=$(git rev-parse 'FETCH_HEAD^{commit}')
[[ "$commit" == "$(git rev-parse HEAD)" ]]
after=$(jq -er '.after' "$GITHUB_EVENT_PATH")
for oid in "$GITHUB_SHA" "$after"; do
  [[ "$oid" == "$tag" || "$oid" == "$commit" ]]
done
echo "$tag"
