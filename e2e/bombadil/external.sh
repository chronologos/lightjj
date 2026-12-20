#!/usr/bin/env bash
# Change the fixture repo from outside lightjj while the fuzzer drives the UI,
# the way a terminal or an agent beside the app would: file writes, describe,
# new, abandon, undo, bookmark moves, and now and then a rewrite of the
# default workspace's @ from the second workspace (which makes the server's
# working copy stale). run.sh starts it with EXTERNAL=1 and stops it at exit.
#
# Usage: ./external.sh <fixture-dir>   (stop with a signal)
# One change every 1–3 s; each is logged with its exit status. Failures are
# expected (a concurrent lightjj command holds the lock, @ isn't empty, there
# is nothing to undo...) and don't stop the loop.

set -uo pipefail
REPO="${1:?usage: external.sh <fixture-dir>}"
WS2="$REPO-ws2"
export JJ_USER="External Bot"
export JJ_EMAIL="external@lightjj.test"

jjr() { jj --color never -R "$REPO" "$@"; }

n=0
while :; do
  n=$((n + 1))
  case $((RANDOM % 12)) in
    0|1) cmd="write ext-$((n % 5)).txt"; printf 'external %s\n' "$n" > "$REPO/ext-$((n % 5)).txt"; rc=$? ;;
    2)   cmd="edit README.md"; printf '\nexternal edit %s\n' "$n" >> "$REPO/README.md"; rc=$? ;;
    3)   cmd="describe @"; jjr describe -m "external: change $n" >/dev/null 2>&1; rc=$? ;;
    4)   cmd="new"; jjr new >/dev/null 2>&1; rc=$? ;;
    5)   cmd="new trunk"; jjr new trunk -m "external: on trunk $n" >/dev/null 2>&1; rc=$? ;;
    6)   cmd="abandon @ if empty"; jjr abandon -r '@ & empty() & description(exact:"")' >/dev/null 2>&1; rc=$? ;;
    7)   cmd="undo"; jjr undo >/dev/null 2>&1; rc=$? ;;
    8)   cmd="bookmark set ext"; jjr bookmark set ext -r @- --allow-backwards >/dev/null 2>&1; rc=$? ;;
    9)   cmd="bookmark delete ext"; jjr bookmark delete ext >/dev/null 2>&1; rc=$? ;;
    10)  cmd="rm ext files"; rm -f "$REPO"/ext-*.txt; rc=$? ;;
    11)  # From ws2, rewrite the default workspace's @: the server's working
         # copy goes stale until something updates it.
         cmd="ws2 describe default@"; jj --color never -R "$WS2" describe -r 'default@' -m "external: from ws2 $n" >/dev/null 2>&1; rc=$? ;;
  esac
  echo "$(date +%T) $n $cmd -> $rc"
  sleep "$((1 + RANDOM % 3))"
done
