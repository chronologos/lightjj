#!/usr/bin/env bash
# Usage: refuse-published.sh <tag>
#
# Fails if the tag is already on GitHub. release.yml runs it right before it
# publishes, because check-version's look can be old by then: re-running one
# job of an old release run reuses that run's first answer, "not published
# yet", and the publishing action replaces the files of a release it finds.
# Fails too when GitHub doesn't answer.
set -euo pipefail

found="$(git ls-remote origin "refs/tags/$1")"
if [ -n "$found" ]; then
  echo "::error title=Release::$1 is already published. Nothing was changed."
  exit 1
fi
echo "$1 is not published yet."
