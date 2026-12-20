# Bombadil UI fuzzing

Property-based fuzzing of the real app ([Bombadil](https://github.com/antithesishq/bombadil)) against a fresh jj fixture repo.

| File | What it is |
| --- | --- |
| `fixture.sh` | Builds the fixture repo (divergence, conflict, merge, second workspace). |
| `run.sh` | One run: fixture → lightjj server → bombadil. CI's `e2e.yml` runs it for 60 s. |
| `spec.ts` | The properties and CI's action pool. |
| `spec-wide.ts` | `spec.ts` with a much wider action pool (more keys, Shift and Ctrl shortcuts, right-click menus, symbol peek, doc mode, every button, scroll, resize) and one more property. For local soaks only. |
| `soak.sh` | Many runs of `run.sh`, several at once. |
| `external.sh` | Changes the fixture from outside while a run goes on (`EXTERNAL=1`): files, `jj describe/new/abandon/undo`, bookmarks, a stale working copy. |

Prereqs: `bombadil` 0.9.0 or newer and `jj` on `PATH` (CI uses jj v0.40.0, plus the newest), lightjj built with the frontend (`go build -tags embed ./cmd/lightjj` at the repo root, after `pnpm run build` in `frontend/`), and `pnpm install` here. `jq` is needed for the reports.

## One run

```bash
./run.sh                      # 60 s, CI's spec
DURATION=300 SPEC=spec-wide.ts ./run.sh
WATCH=1 ./run.sh              # keep lightjj's file watcher and 1 s snapshot loop on
EXTERNAL=1 ./run.sh           # ...and change the repo from outside (external.sh)
LIGHTJJ=/path/to/lightjj ./run.sh   # fuzz another build
```

By default the server runs with `--no-watch --snapshot-interval 0`, so nothing but the fuzzer changes the repo. `WATCH`/`EXTERNAL` turn on the auto-refresh, staleness and stale-working-copy paths. The fuzzer can't see what `external.sh` did, so those runs check the same properties under a moving repo.

The server, `fixture.sh` and `external.sh` get their own `HOME` and every `XDG_*` directory under `$FIXTURE-home`, so a run never reads or writes your jj or lightjj config, state or session files.

## A long campaign

CI runs the fuzz for only a minute per pull request. Bugs that need a rarer sequence of actions show up in longer runs: on 2026-12-19, about 50 five-minute runs found two bugs (#92, #94) and one harness problem (#93) that CI had not. A second campaign the same day, with `spec-wide.ts` reaching shortcuts, right-click menus, symbol peek and doc mode, found five more (#97–#101).

```bash
LANES=3 RUNS=12 DURATION=300 ./soak.sh /tmp/soak-ci            # CI's spec: 3 h of fuzzing
LANES=3 RUNS=12 DURATION=300 SPEC=spec-wide.ts ./soak.sh /tmp/soak-wide
EXTERNAL=1 LANES=1 RUNS=8 DURATION=300 SPEC=spec-wide.ts ./soak.sh /tmp/soak-ext
```

- Bombadil has no seed flag, so each run is a fresh random exploration. More runs means more seeds.
- Use about one lane per core, minus one. Each lane runs a Chromium, a lightjj and jj.
- `results.txt` lists one line per run. Each run stops at its first violation and keeps its trace and screenshots. Replay one with the `--reproduce` command at the end of `<run>.log`.
- To fuzz another jj version, put it first on `PATH`.

## Action weights

Bombadil uses every property **and every action generator** that the top-level spec exports, and picks among the generators equally. Both specs export each sub-generator (`escapeKeys`, `navKeys`, `clickRows`, …) as well as the `weighted([...])` `lightjjActions`. So each sub-generator is drawn about once per N actions (N = the number of exported generators: 13 in `spec.ts`, 26 in `spec-wide.ts`; bombadil 0.9's verifier still gives every exported generator weight 1), and the weights only shape the one `lightjjActions` branch. The traces confirm it: in a wide run, viewport changes (weight 1) were 16 of 298 actions.

Making the weights real means exporting only `lightjjActions`, for example by moving the sub-generators into a module the specs import but don't re-export. That changes the mix CI's 60-second run draws from: Escape would be drawn far more often, while `s` (split), input clicks and Enter would be drawn far less. So it needs its own check that the known traps (for example #53 reverted) are still caught. It hasn't been done.

## Triage

A violation is a counterexample, but not always a product bug. Before fixing anything, look at the states around it and decide which of these it is. `run.sh` turns bombadil's binary `trace.bin` into `trace.jsonl` (one state per line: `index`, `action`, `violations`, and every extractor's value under `snapshots`) and, when the run failed, writes the screenshots to `<run>/screenshots/` (`bombadil trace <run>/trace.bin --screenshots DIR` does it by hand). For example, the actions and open Escape layers before a violation at state 3125:

```bash
jq -c 'select(.index >= 3115 and .index <= 3125) | {index, action, layers: (.snapshots[] | select(.name == "escapeLayers") | .value)}' <run>/trace.jsonl
```

Then:

- **A product bug.** Fix it with a unit or interaction test that fails without the fix.
- **A property that assumed too much.** For example, a layer that Escape correctly closes but that `escapeLayers` doesn't list, or a count that only sees the virtualized rows on screen. Fix the spec.
- **Chance.** `messageBarDismissable` needs the fuzzer to click ✕ on a warning within 15 s. A very wide pool can miss that by luck. Rerun the run to check.

`spec-wide.ts` replaces the three properties its wider pool would break (see its header). Its other findings are as real as `spec.ts`'s. Its own property, `draftsNotDroppedSilently`, fails when a typed review comment, doc comment or doc edit disappears in a step that neither asked (`confirm()`) nor submitted. It found #97 and #98.
