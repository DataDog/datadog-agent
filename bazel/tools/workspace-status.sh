#!/usr/bin/env bash
set -u

# Emits STABLE_VCS* keys for rules_go stamped build info.
# Fails open (exits 0 without emitting invalid provenance) if git is unavailable
# or the worktree is unreadable (e.g. host worktree mounted in a container).

if ! rev=$(git rev-parse HEAD 2>/dev/null) || [ -z "$rev" ]; then
  if [ -n "${CI_COMMIT_SHA-}" ]; then
    echo "STABLE_VCS git"
    echo "STABLE_VCS_REVISION $CI_COMMIT_SHA"
  fi
  exit 0
fi

echo "STABLE_VCS git"
echo "STABLE_VCS_REVISION $rev"

if commit_time=$(git show -s --format=%cI HEAD 2>/dev/null) && [ -n "$commit_time" ]; then
  echo "STABLE_VCS_TIME $commit_time"
fi

if status_out=$(git status --porcelain --untracked-files=normal 2>/dev/null); then
  if [ -z "$status_out" ]; then
    echo "STABLE_VCS_MODIFIED false"
  else
    echo "STABLE_VCS_MODIFIED true"
  fi
fi
