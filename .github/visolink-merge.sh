#!/usr/bin/env bash
set -euo pipefail
tag=$1
commit=$2
git fetch --no-tags https://github.com/SagerNet/sing-box.git "refs/tags/$tag"
test "$(git rev-parse 'FETCH_HEAD^{commit}')" = "$commit"
git config user.name 'github-actions[bot]'
git config user.email '41898282+github-actions[bot]@users.noreply.github.com'
git merge --no-ff --no-commit "$commit"
# Fork-owned workflows must not be replaced by upstream release automation.
if ! git diff --cached --quiet HEAD -- .github/workflows; then
  echo 'Skipped upstream workflow changes:' >> "$GITHUB_STEP_SUMMARY"
  git diff --cached --name-status HEAD -- .github/workflows >> "$GITHUB_STEP_SUMMARY"
  git restore --source=HEAD --staged --worktree -- .github/workflows
fi
