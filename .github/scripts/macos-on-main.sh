#!/usr/bin/env bash
# Usage: macos-on-main.sh OWNER/REPO COMMIT
#
# Says whether the macOS jobs of test.yml and nix.yml have run on COMMIT, from
# every run on it that isn't a pull request's (theirs test a merge with main).
# For macos-on-main.yml. Prints one line per job and writes test=true|false and
# nix=true|false, whether that workflow still has to run, to $GITHUB_OUTPUT.
# Exits 1 if a macOS job really failed: running it again could hide that.
#
# A job that GitHub found no machine for is "cancelled" with runner_id 0. One
# that got a machine and was then cancelled reached its time limit or was
# stopped by hand, so it counts as failed. Only a run's latest attempt counts,
# as on GitHub's own page.
set -euo pipefail

[ "$#" -eq 2 ] || { echo "usage: macos-on-main.sh OWNER/REPO COMMIT" >&2; exit 2; }
repo="$1" sha="$2"

runs="$(gh api "repos/$repo/actions/runs?head_sha=$sha&per_page=100" \
  --jq '.workflow_runs[] | select(.event != "pull_request") | .id')"

# One "<state> <job name> <url>" line per macOS job, tab-separated. A job of a
# called workflow is named "<caller's job> / <name>"; keep the name.
jobs="$(for id in $runs; do
  gh api "repos/$repo/actions/runs/$id/jobs?per_page=100" --jq '
    .jobs[] | select(any(.labels[]; startswith("macos"))) | [
      (if .status != "completed" then "waiting"
       elif .conclusion == "success" then "passed"
       elif .conclusion == "cancelled" and (.runner_id // 0) == 0 then "never-started"
       else "failed" end),
      (.name | sub("^.* / "; "")), .html_url] | @tsv' || exit 1
done)"
printf '%s\n' "${jobs:-No macOS job on $sha yet.}"

# state NAME: a job's state over all its runs.
state() {
  local s
  for s in failed passed waiting; do
    if awk -F'\t' -v s="$s" -v n="$1" '$1 == s && $2 == n { f = 1 } END { exit !f }' <<<"$jobs"; then
      echo "$s"
      return
    fi
  done
  echo missing
}

# due PREFIX: whether a macOS job whose name starts with PREFIX is still to
# run, or there is none at all (a commit that started no workflow).
due() {
  local name names
  names="$(awk -F'\t' -v p="$1" 'index($2, p) == 1 { print $2 }' <<<"$jobs" | sort -u)"
  [ -n "$names" ] || { echo true; return; }
  while IFS= read -r name; do
    [ "$(state "$name")" != missing ] || { echo true; return; }
  done <<<"$names"
  echo false
}

if awk -F'\t' '$1 == "failed" { f = 1 } END { exit !f }' <<<"$jobs"; then
  echo "::error::A macOS job failed on $sha (above). Not running it again."
  exit 1
fi

test="$(due 'go (macos')"
nix="$(due 'build (macos')"
printf 'test=%s\nnix=%s\n' "$test" "$nix" | tee -a "${GITHUB_OUTPUT:-/dev/null}"
