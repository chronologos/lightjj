#!/usr/bin/env bash
# Orchestrate: fixture repo → lightjj server → bombadil fuzz.
#
# Usage:
#   ./run.sh              # 60s headless run, exit on first violation
#   HEADED=1 ./run.sh     # visible browser (watch the chaos)
#   DURATION=300 ./run.sh # longer run
#   SPEC=spec-wide.ts OUT=/tmp/o PORT=4001 FIXTURE=/tmp/fx1 ./run.sh
#                         # another spec / output dir / port / fixture
#                         # (what soak.sh uses to run several at once)
#   WATCH=1 ./run.sh      # keep lightjj's watcher + snapshot loop on
#   EXTERNAL=1 ./run.sh   # ...and change the repo from outside (external.sh)
#   LIGHTJJ=/path/to/lightjj ./run.sh  # fuzz another build (default: repo root)
#
# Output lands in ./out/ — trace.bin is Bombadil's binary trace, and
# trace.jsonl the same states as JSON lines (every state + any violations).
# Grep for trouble:
#   jq -r 'select(.violations != []) | .violations[]' out/trace.jsonl
# A failed run also gets out/screenshots/<state index>.jpeg.
#
# Prereqs:
#   - bombadil binary >= 0.9.0 on PATH (https://github.com/antithesishq/bombadil/releases)
#     0.9 added Shift/Ctrl/Alt/Meta to PressKey, which the shortcut generators
#     need; Click/DoubleClick take the element's fingerprint since 0.7, and
#     traces are binary since 0.8. (0.5.0 replaced fixed timeouts with
#     quiescence timers and auto-accepts dialogs.)
#   - lightjj built at repo root (go build -tags embed ./cmd/lightjj), or LIGHTJJ
#   - jq
#   - pnpm install in this dir (for @antithesishq/bombadil@0.9.x types)

set -euo pipefail
HERE="$(cd "$(dirname "$0")" && pwd)"
ROOT="$(cd "$HERE/../.." && pwd)"

BV=$(bombadil --version 2>/dev/null | awk '{print $2}')
case "$BV" in
  0.[0-8].*|"") echo "bombadil >= 0.9.0 required (found '${BV:-none}'); 0.9 added PressKey modifiers and needs a fingerprint on Click — see prereqs above" >&2; exit 1 ;;
esac

FIXTURE="${FIXTURE:-/tmp/lightjj-bombadil-fixture}"
PORT="${PORT:-3456}"
DURATION="${DURATION:-60}"
OUT="${OUT:-$HERE/out}"
SPEC="${SPEC:-spec.ts}"
case "$SPEC" in /*) ;; *) SPEC="$HERE/$SPEC" ;; esac

# --- isolated home ---------------------------------------------------------
# fixture.sh's jj, the lightjj server and external.sh run with their own HOME
# and every XDG base directory: lightjj (os.UserConfigDir) and jj both prefer
# XDG_CONFIG_HOME when it is set, so HOME alone left a developer's real
# lightjj state.json (open tabs → this fixture), config.json (the fuzzer's
# theme toggle) and jj's per-repo entries to be written on every run; and
# lightjj writes its session files under XDG_RUNTIME_DIR.
# Set per command (env), not exported: bombadil keeps the real HOME (browser
# cache). The home sits BESIDE the repo, never inside it: inside, every file
# written there was snapshotted into the fixture's working-copy commit.
FIXTURE_HOME="$FIXTURE-home"
rm -rf "$FIXTURE_HOME"
mkdir -p "$FIXTURE_HOME/.config" "$FIXTURE_HOME/.local/share" "$FIXTURE_HOME/.local/state" "$FIXTURE_HOME/.cache"
mkdir -m 700 "$FIXTURE_HOME/run"
ISOLATED=(
  HOME="$FIXTURE_HOME"
  XDG_CONFIG_HOME="$FIXTURE_HOME/.config"
  XDG_DATA_HOME="$FIXTURE_HOME/.local/share"
  XDG_STATE_HOME="$FIXTURE_HOME/.local/state"
  XDG_CACHE_HOME="$FIXTURE_HOME/.cache"
  XDG_RUNTIME_DIR="$FIXTURE_HOME/run"
)

# --- fixture -------------------------------------------------------------
env "${ISOLATED[@]}" "$HERE/fixture.sh" "$FIXTURE"

# --- server --------------------------------------------------------------
# By default --no-watch + --snapshot-interval 0: no background refresh or
# snapshots to race Bombadil's timing. WATCH=1 keeps lightjj's watcher and a
# 1 s snapshot loop on, and EXTERNAL=1 (implies WATCH) also runs external.sh,
# which changes the repo from outside with jj and file writes while the
# fuzzer drives the UI: the auto-refresh and staleness paths.
# `env` execs lightjj, so SERVER_PID is lightjj's own PID.
WATCH_FLAGS=(--no-watch --snapshot-interval 0)
[ -n "${EXTERNAL:-}" ] && WATCH=1
[ -n "${WATCH:-}" ] && WATCH_FLAGS=(--snapshot-interval 1s)
env "${ISOLATED[@]}" "${LIGHTJJ:-$ROOT/lightjj}" \
  -R "$FIXTURE" \
  --addr "localhost:$PORT" \
  --no-browser \
  "${WATCH_FLAGS[@]}" &
SERVER_PID=$!
EXTERNAL_PID=
trap 'kill $SERVER_PID $EXTERNAL_PID 2>/dev/null; wait $SERVER_PID $EXTERNAL_PID 2>/dev/null || true' EXIT

# Wait for server up. lightjj has no /health, so poll the root.
for _ in $(seq 50); do
  curl -sf "http://localhost:$PORT/" >/dev/null && break
  sleep 0.1
done

# Defensive: pre-warm the API before fuzzing. Polling `/` above only confirms
# the HTTP server has bound — it doesn't run the first (cold) `jj log`
# subprocess. bombadil's time-windowed liveness properties (e.g. appMounts'
# `eventually(...).within(5,"seconds")`) advance on a per-captured-state clock,
# so warming the cold path here keeps a slow first `jj log` (+ op-id seed) from
# eating into that budget on a contended runner. The API is tab-scoped — the
# `-R` repo mounts as tab "0", so /tab/0/api/log is the real log route
# (bare /api/log 404s; only /api/config + /api/state live at the root). Not
# load-bearing for the stub-binary bug this directory's history documents
# (missing `-tags embed` in e2e.yml) — just removes a cold-start flake class.
for _ in $(seq 50); do
  curl -sf "http://localhost:$PORT/tab/0/api/log" >/dev/null && break
  sleep 0.1
done

if [ -n "${EXTERNAL:-}" ]; then
  env "${ISOLATED[@]}" "$HERE/external.sh" "$FIXTURE" > "$FIXTURE_HOME/external.log" 2>&1 &
  EXTERNAL_PID=$!
fi

# --- bombadil ------------------------------------------------------------
rm -rf "$OUT"
HEADLESS_FLAG="--headless"
[ -n "${HEADED:-}" ] && HEADLESS_FLAG=""

# `--time-limit` is bombadil's own graceful stop (an external `timeout` would
# hard-kill it before the trace is flushed). `--output-path` names the binary
# trace FILE (0.8+); `--output-path-overwrite` lets a re-run reuse ./out.
# `--device-scale-factor 1` keeps screenshots small; HEADED=1 for a visible
# browser. `--no-sandbox` (CI, Linux) is passed through BOMBADIL_FLAGS.
mkdir -p "$OUT"
BRC=0
bombadil browser test \
  "http://localhost:$PORT" \
  "$SPEC" \
  --output-path "$OUT/trace.bin" \
  --output-path-overwrite \
  --time-limit "${DURATION}s" \
  --exit-on-violation \
  --device-scale-factor 1 \
  $HEADLESS_FLAG \
  ${BOMBADIL_FLAGS:-} \
  || BRC=$?  # nonzero on a counterexample AND on a spec/driver error; the report below tells them apart

# --- report --------------------------------------------------------------
# The binary trace becomes trace.jsonl: one state per line, with `index`,
# `action`, `violations` and `snapshots` (every extractor's value, by name)
# at the top level, like 0.6's trace.jsonl. Screenshots are written only
# when something failed (a clean 5-minute run's are ~70 MB).
# A run can end with one more record that has no state, only why it stopped
# (`{"error":{"kind":"time_limit"}}`); it is left out of trace.jsonl and
# reported below when the reason is anything but the time limit.
END_KIND=""
if [ -f "$OUT/trace.bin" ]; then
  bombadil trace --json "$OUT/trace.bin" > "$OUT/trace.raw.jsonl"
  jq -c 'select(.metadata) | .metadata + {index}' "$OUT/trace.raw.jsonl" > "$OUT/trace.jsonl"
  END_KIND=$(jq -r 'select(.metadata == null) | .error.kind? // empty' "$OUT/trace.raw.jsonl" | tail -1)
  rm -f "$OUT/trace.raw.jsonl"
fi
if [ -s "$OUT/trace.jsonl" ]; then
  VIOLATED=$(jq -r 'select(.violations != []) | .violations[].name' "$OUT/trace.jsonl" 2>/dev/null | sort -u)
  ACTIONS=$(jq -r 'select(.action != null) | .index' "$OUT/trace.jsonl" 2>/dev/null | wc -l | tr -d ' ')
  if [ -n "$VIOLATED" ] || [ "$BRC" -ne 0 ]; then
    mkdir -p "$OUT/screenshots"
    bombadil trace "$OUT/trace.bin" --screenshots "$OUT/screenshots" > /dev/null 2>&1 || true
  fi
  if [ -n "$VIOLATED" ]; then
    echo
    echo "=== VIOLATIONS ==="
    echo "$VIOLATED"
    echo
    echo "full detail:"
    jq -c 'select(.violations != []) | {index, violations}' "$OUT/trace.jsonl" | head -5
    exit 1
  fi
  if [ "$BRC" -ne 0 ]; then
    echo "bombadil failed (exit $BRC${END_KIND:+, ended by $END_KIND}) without a violation after ${ACTIONS} actions: a spec or driver error, see its last lines above" >&2
    exit 2
  fi
  if [ -n "$END_KIND" ] && [ "$END_KIND" != time_limit ]; then
    echo "bombadil stopped early ($END_KIND) after ${ACTIONS} actions, without a violation" >&2
    exit 2
  fi
  echo "✓ no violations in ${DURATION}s (${ACTIONS} actions)"
else
  echo "no trace produced — bombadil may have failed to start" >&2
  exit 2
fi
