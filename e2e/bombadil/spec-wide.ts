// Wide variant of spec.ts, for long local soak runs (./soak.sh), not CI.
//
// spec.ts keeps a narrow action pool so a 60 s CI run spends its budget on
// the traps it was written for. This file re-exports every property and
// generator from it and widens what the fuzzer can do:
//   - more lowercase keys (e/c/v/w/t/g/n/u/f/p, `/`, arrows, Tab, Backspace…)
//   - Shift shortcuts (R/S/M/J/K/B/C/E/O/F, @ { } | ?) and Ctrl shortcuts
//     (Ctrl+K palette, Ctrl+F diff search, Ctrl+E/Y/D/U diff scroll, Ctrl+S,
//     Ctrl+Enter, Ctrl+Z): Bombadil 0.9's PressKey takes modifiers
//   - right-click menus on every surface that has one (graph rows and their
//     bookmark/workspace badges, tabs, bookmarks panel, oplog, evolog, diff
//     lines and file headers, split/squash file rows, conflict queue), through
//     a custom action that dispatches `contextmenu` (Bombadil has no right
//     button)
//   - symbol peek (Ctrl + pointer over an identifier in a diff)
//   - doc mode: the "Open as document" button, View/Edit, selecting a word
//     (which offers "💬 Comment"), typing into the document and its comment box
//   - a click on any visible button, tab, menu item or list row
//   - scrolling the graph and diff, double-clicking rows
//   - typing short revset fragments
//   - resizing the viewport (narrow layouts, virtualized graph)
// Mutations (commit, describe, abandon via buttons, slide, undo) do happen.
// The fixture is fresh per run, so drift is bounded to one run.
//
// Bombadil runs every exported property and action generator. A local export
// below shadows the one of the same name from spec.ts (ES `export *` rule),
// which is how this file replaces the properties the wider pool breaks:
//   - tabCountMonotonic: buttons include the tab ✕, and the tab menu has
//     "Close tab", so the count may fall.
//   - selectedIndexInBounds: scrolling/resizing leaves only part of the
//     virtualized graph in the DOM, so the rendered row count undercounts;
//     this version bounds against the status bar's "N revisions".
//   - clickDismiss: also clicks a message's action button ("Update stale"),
//     the only way to clear a message that has no ✕.
// And it adds one: draftsNotDroppedSilently (below).
// Escape layers: spec.ts's POPUPS lists the description editor for this file.

import { always, now, next } from "@antithesishq/bombadil";
import {
  extract, actions, weighted, getFingerprint, registerCustomAction,
} from "@antithesishq/bombadil/browser";
import {
  escapeKeys, navKeys, modeKeys, commitKeys, megamergeKeys,
  clickRows, clickEditParents, clickTriggers, clickWsIcon, clickWsMenuItem, clickInputs,
} from "./spec.ts";

export * from "./spec.ts";

const press = (code: number) => ({ PressKey: { code } } as const);
const shift = (code: number) => ({ PressKey: { code, shift: true } } as const);
const ctrl = (code: number) => ({ PressKey: { code, ctrl: true } } as const);

type Target = { fingerprint: ReturnType<typeof getFingerprint>; point: { x: number; y: number } };

// Click targets (fingerprint + center point) of visible elements matching
// `selector` whose center is inside the viewport (first `cap`).
const centers = (selector: string, cap = 20) => extract((s) =>
  Array.from(s.document.querySelectorAll(selector))
    .map((el) => {
      const r = (el as HTMLElement).getBoundingClientRect();
      const x = r.left + r.width / 2, y = r.top + r.height / 2;
      return r.width > 0 && r.height > 0 && x >= 0 && y >= 0 && x < s.window.innerWidth && y < s.window.innerHeight
        ? { fingerprint: getFingerprint(el), point: { x, y } }
        : null;
    })
    .filter((t): t is Target => t !== null)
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

// ---- added property: typed drafts are never dropped without asking --------
//
// CLAUDE.md's unsaved rule, and #94's bug class: text the user typed into a
// composer is either submitted or discarded after a confirm(). Bombadil
// accepts every confirm() itself, so the spec counts them: the extractor below
// wraps window.confirm once per page load (an extractor side effect, but an
// idempotent one that changes no app state).
//
// A draft is a composer whose text differs from what it opened with: a review
// comment (annotation bubble; opens empty or on the comment being edited) or
// a doc comment; and doc mode with unsaved edits (its ● marker). Not the
// description editor: its draft is bound to its revision and only HIDDEN when
// the cursor, a check or another view takes the header, then shown again with
// the text kept (App's descEdit), which a DOM check can't tell from a drop. The text each
// composer opened with is remembered per element, in a WeakMap on the page:
// the state right after the action that opened it is the first one to see it.
// When a draft's composer closes (or doc mode closes on unsaved edits), the
// step must have shown a confirm(), or been a submit: Enter, Ctrl+Enter or
// Ctrl+S, or a click on a button that saves. Editing a draft back to clean
// isn't a drop: the composer is still open.
const confirmCount = extract((s) => {
  const w = s.window as Window & { __ljConfirms?: number; __ljWrapped?: boolean };
  if (!w.__ljWrapped) {
    const orig = w.confirm.bind(w);
    w.__ljConfirms = 0;
    w.confirm = (msg?: string) => { w.__ljConfirms = (w.__ljConfirms ?? 0) + 1; return orig(msg); };
    w.__ljWrapped = true;
  }
  return w.__ljConfirms ?? 0;
});

const DRAFTS: ReadonlyArray<readonly [string, string]> = [
  ["review comment", ".annotation-bubble textarea"],
  ["doc comment", ".doc-comment-bubble textarea"],
];
const drafts = extract((s) => {
  const w = s.window as Window & { __ljOpenedWith?: WeakMap<Element, string> };
  const openedWith = (w.__ljOpenedWith ??= new WeakMap());
  const out: Record<string, string> = {};
  for (const [name, sel] of DRAFTS) {
    const el = s.document.querySelector(sel) as HTMLTextAreaElement | null;
    if (!el) continue;
    if (!openedWith.has(el)) openedWith.set(el, el.value);
    if (el.value.trim() && el.value !== openedWith.get(el)) out[name] = el.value;
  }
  if (s.document.querySelector(".doc-dirty")) out["doc"] = "unsaved edits";
  return out;
});
// Which composers are open at all (a draft edited back to clean is not lost).
const composersOpen = extract((s) => {
  const open = DRAFTS.filter(([, sel]) => s.document.querySelector(sel)).map(([name]) => name);
  if (s.document.querySelector(".doc-view")) open.push("doc");
  return open;
});

// The step that produced this state could have submitted a draft.
const SUBMIT_LABEL = /^(add|save|describe|commit|update|✓ resolve|resolve|delete|create|ok)\b/i;
const maybeSubmit = extract((s) => {
  const a = s.lastAction as unknown;
  if (typeof a !== "object" || a === null) return false;
  if ("PressKey" in a) {
    const k = (a as { PressKey: { code: number; ctrl?: boolean; meta?: boolean } }).PressKey;
    return k.code === 13 || (k.code === 83 && (!!k.ctrl || !!k.meta)); // Enter (any), Ctrl/Cmd+S
  }
  if ("Click" in a) {
    const f = (a as { Click: { fingerprint: { textContent: string | null; accessibleName: string | null } } }).Click.fingerprint;
    return SUBMIT_LABEL.test((f.textContent ?? f.accessibleName ?? "").trim());
  }
  return false;
});

export const draftsNotDroppedSilently = always(now(() => {
  const before = drafts.current;
  const names = Object.keys(before);
  if (names.length === 0) return true;
  const c = confirmCount.current;
  return next(() => {
    const open = composersOpen.current;
    const dropped = names.filter((n) => !open.includes(n));
    if (dropped.length === 0) return true;
    return confirmCount.current !== c || maybeSubmit.current;
  });
}));

// ---- replaced / added generators -------------------------------------------

const dismissCenters = centers(".dismiss, .welcome-dismiss, .message-bar .action-btn");
export const clickDismiss = actions(() =>
  dismissCenters.current.map(({ fingerprint, point }) => ({ Click: { fingerprint, point } }))
);

// keyCodes: e v w t g n c u f p / Tab ←↑→↓ Backspace Delete PgUp PgDn Home End
// a d h i l o q x y z 6 7 8 9 0 = -
export const moreKeys = actions(() => [
  69, 86, 87, 84, 71, 78, 67, 85, 70, 80, 191, 9, 37, 38, 39, 40, 8, 46, 33, 34, 36, 35,
  65, 68, 72, 73, 76, 79, 81, 88, 89, 90, 54, 55, 56, 57, 48, 187, 189,
].map(press));

// Shift shortcuts — App's handleLogKeys: R rebase, S squash, M megamerge,
// J/K slide, B set bookmark, C comment visibility, E/O evolog/oplog, F file
// tree; @ (Shift+2) jump to @, { } step annotations, | split view, ? (help).
// Shift+Enter steps search matches backwards in the diff search box.
export const shiftKeys = actions(() => [
  82, 83, 77, 74, 75, 66, 67, 69, 79, 70, 50, 219, 221, 220, 191, 13, 9,
].map(shift));

// Ctrl shortcuts — App's handleGlobalOverrides (K palette, F diff search) and
// handleDiffScroll (E/Y/D/U); Ctrl+S/Enter/Z land in editors (file editor,
// doc mode, comment composers) when one has focus.
export const ctrlKeys = actions(() => [
  75, 70, 69, 89, 68, 85, 83, 13, 90,
].map(ctrl));

// Right-click. Bombadil only presses the left button, so this custom action
// dispatches the `contextmenu` event a right-click would, at the same point,
// on whatever element is on top there (as a real click would hit). Svelte's
// delegated `oncontextmenu` handlers don't check isTrusted.
const rightClick = registerCustomAction(
  "rightClick",
  async (document, window, x: number, y: number) => {
    const el = document.elementFromPoint(x, y);
    if (!el) return;
    const init = { bubbles: true, cancelable: true, composed: true, clientX: x, clientY: y, button: 2, buttons: 2, view: window };
    el.dispatchEvent(new MouseEvent("mousedown", init));
    el.dispatchEvent(new MouseEvent("mouseup", { ...init, buttons: 0 }));
    el.dispatchEvent(new MouseEvent("contextmenu", init));
  },
);
const RIGHT_CLICK_SURFACES = [
  ".graph-row[data-entry]", ".bookmark-badge", ".workspace-badge", ".tab",
  ".bp-row", ".oplog-entry", ".evolog-entry", ".file-select-row", ".cq-item",
  ".diff-line", ".diff-file-header",
].join(", ");
const rightClickTargets = centers(RIGHT_CLICK_SURFACES, 40);
export const rightClicks = actions(() =>
  rightClickTargets.current.map(({ point }) => rightClick(point.x, point.y))
);

// Symbol peek: DiffFileView opens the definition card on a pointermove with
// Cmd or Ctrl held over an identifier (`[data-sym]`). A custom action, since
// Bombadil's Hover has no modifiers.
const symbolHover = registerCustomAction(
  "symbolHover",
  async (document, window, x: number, y: number) => {
    const el = document.elementFromPoint(x, y);
    if (!el) return;
    el.dispatchEvent(new PointerEvent("pointermove", {
      bubbles: true, cancelable: true, composed: true, clientX: x, clientY: y, ctrlKey: true, view: window,
    }));
  },
);
const symbolTargets = centers("[data-sym]", 20);
export const symbolPeeks = actions(() =>
  symbolTargets.current.map(({ point }) => symbolHover(point.x, point.y))
);

// Doc mode. "Open as document" is on every markdown file's header in the
// diff (README.md in the fixture). Inside: View/Edit, Save, ×, the comment
// rail; a double-click on a word selects it, which offers "💬 Comment".
const docOpenCenters = centers('button[title^="Open as document"]');
export const openDoc = actions(() =>
  docOpenCenters.current.map(({ fingerprint, point }) => ({ Click: { fingerprint, point } }))
);
const docTextCenters = centers(".doc-view p, .doc-view li, .doc-view h1, .doc-view h2", 10);
export const docSelect = actions(() =>
  docTextCenters.current.map(({ fingerprint, point }) => ({ DoubleClick: { fingerprint, point } }))
);
export const docTyping = actions(() => [
  { TypeText: { text: { Regexp: "fuzz" } } },
  { TypeText: { text: { Regexp: " word" } } },
  press(13), press(8),
]);

const buttonCenters = centers(
  'button:not([disabled]), [role="button"], .tab, .ctx-item, summary, .bp-row, .oplog-entry, .evolog-entry, .cq-item, .file-select-row, .seg-btn, .palette-item',
  80,
);
export const clickButtons = actions(() =>
  buttonCenters.current.map(({ fingerprint, point }) => ({ Click: { fingerprint, point } }))
);

const scrollTargets = centers(".revision-panel-wrapper, .diff-panel, .panel, .doc-view");
export const scrolls = actions(() =>
  scrollTargets.current.flatMap(({ point: origin }) => [
    { Scroll: { origin, delta: { x: 0, y: 400 } } },
    { Scroll: { origin, delta: { x: 0, y: -400 } } },
  ])
);

export const viewports = actions(() => [
  { SetViewport: { width: 640, height: 480 } },
  { SetViewport: { width: 1024, height: 768 } },
  { SetViewport: { width: 1600, height: 1000 } },
  { SetViewport: { width: 420, height: 800 } },
]);

export const typing = actions(() => [
  { TypeText: { text: { Regexp: "@" } } },
  { TypeText: { text: { Regexp: "main" } } },
  { TypeText: { text: { Regexp: "x" } } },
  { TypeText: { text: { Regexp: "::" } } },
]);

const rowCenters = centers(".graph-row[data-entry]");
export const dblRows = actions(() =>
  rowCenters.current.map(({ fingerprint, point }) => ({ DoubleClick: { fingerprint, point } }))
);

// These weights apply only INSIDE this generator. Bombadil picks among all
// exported generators equally (~26 here, every sub-generator included), so
// each is drawn about 1 time in 26 whatever its weight, and this list only
// tilts that one extra branch. See the README's "Action weights".
export const lightjjActions = weighted([
  [30, escapeKeys],
  [25, navKeys],
  [20, clickButtons],
  [16, clickDismiss],
  [15, moreKeys],
  [12, clickRows],
  [10, shiftKeys],
  [10, rightClicks],
  [8, clickEditParents],
  [8, clickTriggers],
  [6, ctrlKeys],
  [6, clickWsIcon],
  [6, modeKeys],
  [5, clickWsMenuItem],
  [5, clickInputs],
  [5, typing],
  [4, openDoc],
  [4, docSelect],
  [4, docTyping],
  [4, scrolls],
  [4, commitKeys],
  [3, symbolPeeks],
  [2, dblRows],
  [2, megamergeKeys],
  [1, viewports],
]);
