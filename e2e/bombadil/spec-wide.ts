// Wide variant of spec.ts, for long local soak runs (./soak.sh), not CI.
//
// spec.ts keeps a narrow action pool so a 60 s CI run spends its budget on
// the traps it was written for. This file re-exports every property and
// generator from it and widens what the fuzzer can do:
//   - more lowercase keys (e/c/v/w/t/g/n/u/f/p, `/`, arrows, Tab, Backspace…)
//   - a click on any visible button, tab, menu item or list row
//   - scrolling the graph and diff, double-clicking rows
//   - typing short revset fragments
//   - resizing the viewport (narrow layouts, virtualized graph)
// Mutations (commit, describe, abandon via buttons, undo) do happen. The
// fixture is fresh per run, so drift is bounded to one run.
//
// Bombadil runs every exported property and action generator. A local export
// below shadows the one of the same name from spec.ts (ES `export *` rule),
// which is how this file replaces the properties the wider pool breaks:
//   - tabCountMonotonic: buttons include the tab ✕, so the count may fall.
//   - selectedIndexInBounds: scrolling/resizing leaves only part of the
//     virtualized graph in the DOM, so the rendered row count undercounts;
//     this version bounds against the status bar's "N revisions".
//   - clickDismiss: also clicks a message's action button ("Update stale"),
//     the only way to clear a message that has no ✕.
// Escape layers: spec.ts's POPUPS lists the description editor for this file.
//
// Not reachable here either: uppercase shortcuts (R/S/M/E/O…) and modifier
// keys, because Bombadil 0.6's PressKey carries a keyCode only.

import { always } from "@antithesishq/bombadil";
import { extract, actions, weighted } from "@antithesishq/bombadil/browser";
import {
  escapeKeys, navKeys, modeKeys, commitKeys, megamergeKeys,
  clickRows, clickEditParents, clickTriggers, clickWsIcon, clickWsMenuItem, clickInputs,
} from "./spec.ts";

export * from "./spec.ts";

const press = (code: number) => ({ PressKey: { code } } as const);

// Center points of visible elements matching `selector` (first `cap`).
const centers = (selector: string, cap = 20) => extract((s) =>
  Array.from(s.document.querySelectorAll(selector))
    .map((el) => {
      const r = (el as HTMLElement).getBoundingClientRect();
      return r.width > 0 && r.height > 0 && r.top >= 0 && r.left >= 0
        ? { x: r.left + r.width / 2, y: r.top + r.height / 2 }
        : null;
    })
    .filter((p): p is { x: number; y: number } => p !== null)
    .slice(0, cap)
);

// ---- replaced properties -------------------------------------------------

export const tabCountMonotonic = always(() => true);

const statusCount = extract((s) => {
  const m = (s.document.querySelector(".statusbar")?.textContent ?? "").match(/(\d+) revisions?\b/);
  return m ? Number(m[1]) : -1;
});
const selectedEntry = extract((s) => {
  const el = s.document.querySelector(".graph-row.selected");
  return el ? Number(el.getAttribute("data-entry") ?? -1) : -1;
});
export const selectedIndexInBounds = always(() => {
  const idx = selectedEntry.current;
  const count = statusCount.current;
  if (count < 0) return true; // status bar shows a mode, not the count
  return idx === -1 || (idx >= 0 && idx < count);
});

// ---- replaced / added generators -------------------------------------------

const dismissCenters = centers(".dismiss, .welcome-dismiss, .message-bar .action-btn");
export const clickDismiss = actions(() =>
  dismissCenters.current.map((point, i) => ({ Click: { name: `dismiss-${i}`, point } }))
);

// keyCodes: e v w t g n c u f p / Tab ←↑→↓ Backspace Delete PgUp PgDn Home End
// a d h i l o q x y z 6 7 8 9 0 = -
export const moreKeys = actions(() => [
  69, 86, 87, 84, 71, 78, 67, 85, 70, 80, 191, 9, 37, 38, 39, 40, 8, 46, 33, 34, 36, 35,
  65, 68, 72, 73, 76, 79, 81, 88, 89, 90, 54, 55, 56, 57, 48, 187, 189,
].map(press));

const buttonCenters = centers(
  'button:not([disabled]), [role="button"], .tab, .ctx-item, summary, .bp-row, .oplog-row, .evolog-row, .cq-item, .file-row',
  80,
);
export const clickButtons = actions(() =>
  buttonCenters.current.map((point, i) => ({ Click: { name: `btn-${i}`, point } }))
);

const scrollTargets = centers(".revision-panel-wrapper, .diff-panel, .panel");
export const scrolls = actions(() =>
  scrollTargets.current.flatMap((origin) => [
    { ScrollDown: { origin, distance: 400 } },
    { ScrollUp: { origin, distance: 400 } },
  ])
);

export const viewports = actions(() => [
  { SetViewport: { width: 640, height: 480 } },
  { SetViewport: { width: 1024, height: 768 } },
  { SetViewport: { width: 1600, height: 1000 } },
  { SetViewport: { width: 420, height: 800 } },
]);

export const typing = actions(() => [
  { TypeText: { text: "@", delayMillis: 5 } },
  { TypeText: { text: "main", delayMillis: 5 } },
  { TypeText: { text: "x", delayMillis: 5 } },
  { TypeText: { text: "::", delayMillis: 5 } },
]);

const rowCenters = centers(".graph-row[data-entry]");
export const dblRows = actions(() =>
  rowCenters.current.map((point, i) => ({ DoubleClick: { name: `dbl-${i}`, point, delayMillis: 20 } }))
);

// These weights apply only INSIDE this generator. Bombadil 0.6 picks among all
// exported generators equally (~19 here, every sub-generator included), so
// each is drawn about 1 time in 19 whatever its weight, and this list only
// tilts that one extra branch. See the README's "Action weights".
export const lightjjActions = weighted([
  [30, escapeKeys],
  [25, navKeys],
  [20, clickButtons],
  [16, clickDismiss],
  [15, moreKeys],
  [12, clickRows],
  [8, clickEditParents],
  [8, clickTriggers],
  [6, clickWsIcon],
  [6, modeKeys],
  [5, clickWsMenuItem],
  [5, clickInputs],
  [5, typing],
  [4, scrolls],
  [4, commitKeys],
  [2, dblRows],
  [2, megamergeKeys],
  [1, viewports],
]);
