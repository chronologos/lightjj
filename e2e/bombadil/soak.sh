#!/usr/bin/env bash
# Long local fuzz campaign: several run.sh runs at once, over and over.
#
# Usage:
#   ./soak.sh [results-dir]
#   LANES=3 RUNS=12 DURATION=300 SPEC=spec-wide.ts ./soak.sh /tmp/soak
#
#   LANES     runs in parallel (default 3; each is a Chromium + a lightjj +
#             jj, so about one per core, minus one)
#   RUNS      runs per lane (default 4)
#   DURATION  seconds per run (default 300)
#   SPEC      spec.ts (CI's, default) or spec-wide.ts (wider action pool)
#   BASE_PORT first port (default 4100); run k uses BASE_PORT + k
#
# Every run is a fresh random exploration on a fresh fixture (Bombadil has no
# seed flag, so more runs = more "seeds"), and stops at its first violation.
# Put the jj you want on PATH first (CI's e2e uses v0.40.0); the lightjj
# binary must already be built (see run.sh's prereqs).
#
# Use a new or scratch results-dir: each run replaces <results-dir>/<run>.
#
# Output: <results-dir>/results.txt has one line per run
#   <run> <clean|VIOLATION: names|NO TRACE> actions=<n> secs=<s>
# and <results-dir>/<run>/ keeps the trace. Screenshots are kept only for
# runs with a violation (a clean 5-minute run's are ~70 MB). Replay one with
# the `bombadil browser test ... --reproduce <results-dir>/<run>` line at the
# end of <results-dir>/<run>.log.

set -uo pipefail
HERE="$(cd "$(dirname "$0")" && pwd)"
RESULTS="${1:-$HERE/out-soak}"
LANES="${LANES:-3}"
RUNS="${RUNS:-4}"
DURATION="${DURATION:-300}"
SPEC="${SPEC:-spec.ts}"
BASE_PORT="${BASE_PORT:-4100}"
FIXTURES="${FIXTURES:-/tmp/lightjj-soak}"

mkdir -p "$RESULTS" "$FIXTURES"
RESULTS="$(cd "$RESULTS" && pwd)"
: > "$RESULTS/results.txt"

one_run() {
  local k=$1 fix="$FIXTURES/run$1" out="$RESULTS/$1" start rc status actions names
  start=$(date +%s)
  FIXTURE="$fix" PORT=$((BASE_PORT + k)) OUT="$out" DURATION="$DURATION" SPEC="$SPEC" \
    BOMBADIL_FLAGS="${BOMBADIL_FLAGS:---no-sandbox}" \
    "$HERE/run.sh" > "$RESULTS/$k.log" 2>&1
  rc=$?
  if [ -f "$out/trace.jsonl" ]; then
    actions=$(jq -r '.action // empty | keys[0]' "$out/trace.jsonl" 2>/dev/null | wc -l | tr -d ' ')
  else
    actions=0
  fi
  case $rc in
    0) status=clean; rm -rf "$out/screenshots" ;;
    1) names=$(jq -r 'select(.violations != []) | .violations[].name' "$out/trace.jsonl" 2>/dev/null | sort -u | tr '\n' ' ')
       status="VIOLATION: ${names:-(none named, run.sh failed: see $k.log)}" ;;
    *) status="NO TRACE (run.sh exit $rc)" ;;
  esac
  echo "$k $status actions=$actions secs=$(( $(date +%s) - start ))" >> "$RESULTS/results.txt"
  rm -rf "$fix" "$fix-ws2" "$fix-home"
}

lane() {
  local lane=$1 i
  for i in $(seq 0 $((RUNS - 1))); do one_run $((i * LANES + lane)); done
}

echo "soak: $LANES lanes x $RUNS runs x ${DURATION}s, spec $SPEC, $(jj --version 2>/dev/null) -> $RESULTS"
for l in $(seq 0 $((LANES - 1))); do lane "$l" & done
wait

sort -n "$RESULTS/results.txt"
echo "clean: $(grep -c ' clean ' "$RESULTS/results.txt") of $((LANES * RUNS))"
! grep -qv ' clean ' "$RESULTS/results.txt"
