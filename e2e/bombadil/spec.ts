// Bombadil spec for lightjj — LTL properties + action generators.
//
// Run via ./run.sh (creates fixture repo, starts server, invokes bombadil).
//
// Property design: each `always`/`eventually` encodes a class of bug the
// unit-test suite has historically missed — trap states (escapeUnwindsLayers),
// layout regressions (rowsAlwaysEighteen), stale-state glitches
// (selectedIndexInBounds). Bombadil finds these by random action sequences
// the hand-written tests never tried.

// Bombadil 0.6.x module layout: the LTL operators live at the package root;
// the browser-typed extract/actions/weighted (State/Action-aware) and the
// default browser properties moved under `@antithesishq/bombadil/browser`.
import { always, eventually, next, now } from "@antithesishq/bombadil";
import { extract, actions, weighted, getFingerprint } from "@antithesishq/bombadil/browser";

// Default PROPERTIES only — noHttpErrorCodes, noUncaughtExceptions,
// noUnhandledPromiseRejections, noConsoleErrors. NOT /browser/defaults/actions:
// the default reload/back/forward generators ate ~20% of action budget in the
// first spike; our own generators below give better exploration density.
export * from "@antithesishq/bombadil/browser/defaults/properties";

// -------------------------------------------------------------------------
// Extractors — DOM state snapshots. Each returns a Cell<T> that Bombadil
// re-reads after every action + DOM mutation.
// -------------------------------------------------------------------------

// Modal/panel overlays, as [label, selector]. `.panel` alone is too broad
// (DiffPanel, RevisionGraph are permanent .panel elements); the overlays we
// care about are dialogs + the slide-in/drawer panels + full-screen takeovers
// that sit above (or replace) the log view. `.doc-view` is the ProseMirror
// doc-mode editor (Escape closes it via App's `docEscape`); `.sym-card` is
// the ⌘+hover symbol-peek card (position:fixed, z-index:80 — a stuck one
// is a trap exactly like a modal). `.welcome-modal` is the first-run welcome
// screen (no role="dialog"; it takes Escape before anything beneath it). The
// label names the layer in
// escapeLayers' snapshots, so a violation says what was left open.
const OVERLAYS: ReadonlyArray<readonly [string, string]> = [
  ["dialog", '[role="dialog"]'],
  ["divergence", ".divergence-panel"],
  ["evolog", ".evolog-panel"],
  ["oplog", ".oplog-panel"],
  ["file-history", ".fh-root"],
  ["menu", ".ctx-menu"],
  ["doc", ".doc-view"],
  ["symbol-peek", ".sym-card"],
  ["welcome", ".welcome-modal"],
];

const modalOpen = extract((s) =>
  s.document.querySelector(OVERLAYS.map(([, sel]) => sel).join(", ")) !== null
);

// Selected revision index via data-entry attr. `.graph-row` appears once
// per flattened graph line; the node-row variant is the one carrying the
// selection class. -1 when nothing selected (initial load, empty revset).
const selectedIdx = extract((s) => {
  const el = s.document.querySelector(".graph-row.selected");
  return el ? Number(el.getAttribute("data-entry") ?? -1) : -1;
});

// Revisions with at least one row in the DOM. The graph is virtualized (a
// window of rows around the viewport, plus overscan), so this is a lower
// bound, not the log's length: the fixture's 16 revisions already overflow
// the 1024x768 window, and once the cursor reaches the last row the first
// one leaves the DOM. Good for "anything rendered" (appMounts), never as a
// bound on the cursor; that is logLength.
const revisionCount = extract((s) =>
  new Set(
    Array.from(s.document.querySelectorAll(".graph-row[data-entry]"))
      .map((el) => el.getAttribute("data-entry"))
  ).size
);

// The log's length, from the Revisions panel's header badge ("16", or
// "16 (3 checked)"): RevisionGraph's revisions.length, the same list its rows
// are drawn from. The badge is shown in every mode, including the inline ones
// where j/k move a destination cursor and the status bar shows the mode
// instead of "N revisions". It is absent for an empty log (0) and the panel
// is absent in the merge view (0), where no row can be selected either.
const logLength = extract((s) => {
  const badge = s.document.querySelector(".revisions-panel .panel-badge");
  const m = (badge?.textContent ?? "").match(/^\s*(\d+)/);
  return m ? Number(m[1]) : 0;
});

// .graph-row is the 18px-locked row. Virtualization means only ~viewport
// rows exist in the DOM; that's fine — we only need to check the ones
// that are rendered.
const rowHeights = extract((s) =>
  Array.from(s.document.querySelectorAll(".graph-row"))
    .map((el) => (el as HTMLElement).getBoundingClientRect().height)
);

// StatusBar mode indicator — lets us gate "inline mode active" without
// parsing App.svelte's internal state. `.mode-badge` only renders when
// rebase/squash/split is active (StatusBar's {#if} gates). It's StatusBar-
// only now — RevisionGraph's per-row "<< from >>"/"<< into >>" role markers
// use `.role-marker` (renamed v1.25.0 to kill the old name collision).
const inlineModeActive = extract((s) =>
  s.document.querySelector(".mode-badge") !== null
);

// Megamerge (M): mode-badge text is 'megamerge' only while editing a commit's
// parent set in place. A distinct extractor (not just inlineModeActive) lets
// the megamerge-specific properties gate precisely on that mode.
const megamergeActive = extract((s) =>
  s.document.querySelector(".mode-badge")?.textContent?.trim() === "megamerge"
);

// Count of destination/parent badges rendered in the graph. In megamerge EVERY
// row in the chosen parent set carries a `.role-marker.badge-target` (matched
// by commit_id); rebase/squash render at most one. Virtualization can hide
// off-screen in-set rows, so this is a LOWER bound on the true parent count —
// properties may assert rendered <= claimed, never equality.
const parentBadgeCount = extract((s) =>
  s.document.querySelectorAll(".badge-target").length
);

// StatusBar's authoritative selected-parent count ("N parent(s)"). Same render
// pass as the megamerge mode-badge (both under StatusBar's activeMode gate), so
// it reads consistent with megamergeActive. Leading integer; -1 when absent.
const mmParentCount = extract((s) => {
  const t = s.document.querySelector(".mm-parent-count")?.textContent ?? "";
  const n = parseInt(t, 10);
  return Number.isNaN(n) ? -1 : n;
});

// Rows that are BOTH a source (the commit being edited) and a parent — must
// always be zero: a commit can't be its own parent, and the source/target
// roles are mutually exclusive per row in every mode. The megamerge multi-badge
// model (parent set matched by commit_id against every row) is where a
// matching-logic slip would first surface.
const sourceTargetSameRow = extract((s) =>
  Array.from(s.document.querySelectorAll(".graph-row"))
    .filter((el) => el.querySelector(".badge-source") && el.querySelector(".badge-target"))
    .length
);

// MessageBar presence. `eventually dismissable` is the guarantee — an
// error that never clears is a trap for the user too.
const messageBarShown = extract((s) =>
  s.document.querySelector(".message-bar") !== null
);

// Change_id rendered in RevisionHeader (8 chars). null when no header
// (multi-check mode, DivergencePanel replaces DiffPanel, initial load).
const headerChangeId = extract((s) =>
  s.document.querySelector(".detail-change-id")?.textContent?.trim() ?? null
);

// Change_id of the selected graph row. .change-id span renders 12 chars +
// optional /N divergence offset; slice(0,8) matches header's truncation.
const selectedChangeId = extract((s) =>
  s.document.querySelector(".graph-row.selected .change-id")
    ?.textContent?.slice(0, 8) ?? null
);

// Number of open tabs. The tab strip (`.tab`) lives OUTSIDE the {#key} remount,
// so this is stable across tab switches. Used by tabCountMonotonic below.
const tabCount = extract((s) => s.document.querySelectorAll(".tab").length);

// The tab WORKSPACE menu is open — a `.ctx-menu` whose items include the `◇`
// per-workspace rows / "Add workspace" / "Update all". This is the ONLY context
// menu Bombadil can reach: every other ctx-menu surface (revision rows, bookmark
// badges, diff lines) is right-click-only, and Bombadil cannot right-click
// (antithesishq/bombadil#251). So a rendered `.ctx-menu` here is proof the
// LEFT-click `◇N` icon opened the workspace menu — the trace evidence the run
// asserts. (It's also a layer in escapeLayers → escapeUnwindsLayers checks
// that Escape closes it.)
const wsMenuOpen = extract((s) => {
  const menu = s.document.querySelector(".ctx-menu");
  if (!menu) return false;
  return Array.from(menu.querySelectorAll(".ctx-label"))
    .some((el) => (el.textContent ?? "").includes("◇") ||
                  (el.textContent ?? "").includes("workspace"));
});

// document.activeElement is a text input. The v1.12.1 bug class: focus
// stuck in the revset filter / search input → j/k route to the input via
// keyboard-gate's inInput slot, graph nav dead. The gate is correct; the
// bug is when nothing BLURS the input on submit/escape.
const focusInInput = extract((s) => {
  const a = s.document.activeElement;
  return a !== null && (
    a.tagName === "INPUT" || a.tagName === "TEXTAREA" ||
    (a as HTMLElement).isContentEditable
  );
});

// Views that Escape leaves for the log view: BookmarksPanel closes on Escape,
// the merge view exits on it (App's mergeEscape). Not overlays: modalOpen
// would wrongly gate diffMatchesCursor on them.
const VIEWS: ReadonlyArray<readonly [string, string]> = [
  ["branches view", ".bp-root"],
  ["merge view", ".merge-mode-layout"],
];

// Popups that Escape closes but that aren't overlays (modalOpen would gate
// diffMatchesCursor on them): the revset help and the review jump list close
// on Escape from a document listener wherever focus is; the bookmark picker
// (`B` set-bookmark, `/` destination in a mode; no role="dialog") closes on
// it too. No action in THIS spec opens any of them. They're listed so that a
// generator which does (spec-wide.ts) can't flag a correct Escape as a trap.
//
// BookmarkModal's and BookmarksPanel's armed delete/forget/untrack confirm
// (`d`/`f`/`t` once: "d again to delete … · Esc to cancel") is a layer too:
// the first Escape disarms it.
//
// The diff panel's layers close on an unfocused Escape too, ahead of an
// inline mode or drawer: through App's closeDiffLayer, the search results list
// (`.sr-dropdown`, also the first Escape in the search input), the inline
// review comment and the compare picker; through closeUnfocusedModal, the
// review comment's popup (a modal since #118). The review comment
// (`.annotation-bubble`) and the compare picker (`.fcp-root`) are
// role="dialog", so OVERLAYS counts them too; their entries here only name
// them in a violation. The
// search bar itself takes Escape only from its own input (the focused-field
// layer below).
//
// Doc mode's comment box (select a word → 💬 Comment) closes on Escape before
// doc mode does, focused or not (it asks first if a comment was typed). The
// command palette is already a layer (the "dialog" overlay), but its submenus
// (Theme… ›) are a layer inside it: Escape there goes back to the full list,
// same dialog, same empty input.
//
// MergePanel ignores Escape while a save is in flight: escapeInert (below)
// exempts that Escape instead of a layer here.
const POPUPS: ReadonlyArray<readonly [string, string]> = [
  ["revset help", ".revset-help-popover"],
  ["doc comment box", ".doc-comment-bubble"],
  ["palette submenu", ".palette-crumb"],
  ["review jump list", ".rj-dropdown"],
  ["bookmark picker", ".bm-set-modal"],
  // The description/commit editor (`e`/`c`, Describe). App's closeDiffLayer
  // closes it on an unfocused Escape (asking first if a draft was typed).
  // Reached only by spec-wide.ts, which presses `e`/`c` and clicks buttons.
  ["description editor", ".desc-editor"],
  ["search results", ".sr-dropdown"],
  ["review comment", ".annotation-bubble"],
  ["compare picker", ".fcp-root"],
  ["armed confirm", ".bm-confirm, .bp-confirm"],
];

// Everything open that Escape is supposed to back out of, one entry per
// layer, sorted: each overlay, popup and non-log view, any text typed into a
// filter inside one (BookmarkModal's and BookmarksPanel's first Escape clears
// the query), the inline mode, the revset completion popup (RevsetInput's first
// Escape closes only that), an editor still loading, and a focused text field
// with its text (Escape blurs it). escapeUnwindsLayers compares this list across
// one Escape.
const escapeLayers = extract((s) => {
  const d = s.document;
  const layers: string[] = [];
  for (const [name, sel] of [...OVERLAYS, ...POPUPS, ...VIEWS]) {
    d.querySelectorAll(sel).forEach((el) => {
      layers.push(name);
      el.querySelectorAll('input[type="text"], input:not([type])').forEach((input) => {
        const v = (input as HTMLInputElement).value;
        if (v) layers.push(`${name} filter: ${v}`);
      });
    });
  }
  const mode = d.querySelector(".mode-badge")?.textContent?.trim();
  if (mode) layers.push(`mode: ${mode}`);
  if (d.querySelector(".revset-suggestions")) layers.push("revset suggestions");
  // The box that stands in for an editor still loading, or for one that didn't
  // open (TypeAhead.svelte). Escape calls that editor off, focused or not (App's
  // closeDiffLayer), asking first if text was typed for it. If another one is
  // still loading, the box then stands for that, hence the label. Reached only by
  // spec-wide.ts.
  const loading = d.querySelector(".type-ahead label")?.textContent?.trim();
  if (loading) layers.push(`editor on its way: ${loading}`);
  const a = d.activeElement as HTMLElement | null;
  if (a && (a.tagName === "INPUT" || a.tagName === "TEXTAREA" || a.isContentEditable)) {
    const text = "value" in a ? ` "${(a as HTMLInputElement).value}"` : "";
    layers.push(`focus: ${a.tagName.toLowerCase()}.${a.classList[0] ?? ""}${text}`);
  }
  return layers.sort();
});

// Escape is deliberately inert here: the merge panel ignores it while its save
// is in flight, the same way it disables its Cancel button (MergePanel's
// tryCancel returns while busy). Over SSH a save is slow enough for the fuzzer
// to press Escape into it, and that is not a trap: Escape works again once the
// save lands.
const escapeInert = extract((s) =>
  s.document.querySelector('.merge-panel button[title="Cancel (Esc)"]:disabled') !== null
);

// The action that produced this state was Escape.
const escapePressed = extract((s) => {
  const a = s.lastAction;
  return typeof a === "object" && a !== null && "PressKey" in a && a.PressKey.code === 27;
});

// -------------------------------------------------------------------------
// Properties
// -------------------------------------------------------------------------

// Liveness guard — the app must actually mount and load revisions.
// Without this, a blank page (JS doesn't execute, API fails, etc.)
// vacuously satisfies every other property: rowHeights=[] → .every()
// passes, modalOpen=false → .implies() trivially true. This property
// fails fast so we don't burn 300s pressing keys into an empty <div>.
//
// revisionCount>0 proves both Svelte-mount AND API round-trip; a bare
// `.panel` check would miss the server-side-broken case. 5s is generous
// for a 12-commit localhost fixture — provided the binary actually serves
// the SPA. The May–June 2026 "appMounts timed out" runs were NOT this
// property being too tight: e2e.yml built the stub binary (missing
// `-tags embed`), so the page was a static help stub with zero rows. The
// fix is in the workflow, not this deadline.
export const appMounts = eventually(() =>
  revisionCount.current > 0
).within(5, "seconds");

// Escape always backs out of something. Whenever a layer is open (a modal,
// drawer, menu, view, inline mode, completion popup or focused text field),
// the state right after an Escape must have a different layer list. A trap
// is an Escape that leaves every layer exactly as it was. Catches: the
// DivergencePanel Escape dead zone (v1.4.2, and again in #53: once focus left
// the panel, the modal gate swallowed Escape and the keyboard stayed dead),
// focus-trap bugs where Escape fires but the wrong element has focus, an
// inline mode that can't be cancelled (a soft-lock: no j/k until exit), and
// any future panel or view that forgets its onclose path.
//
// Judged per Escape, not by a wall-clock deadline. The old form ("an open
// modal closes within 10s") failed runs with no trap in them: the fuzzer
// reopens menus and panels faster than it draws Escape, so SOME layer was
// always open even though every Escape closed one. Here how often Escape is
// drawn only changes how soon a trap is found, never whether a run passes.
//
// "Different", not "one shorter": the list can legitimately keep its length
// or grow. Closing a menu hands focus back to the element that opened it,
// which can be a text field; leaving the merge or branches view shows the
// oplog/evolog drawers again, which stay open but render only in the log
// view. Nor does it check that Escape closes the TOP layer, or only one: an
// Escape that also cancels the mode beneath a panel passes here. An Escape
// pressed while the merge panel is saving is exempt (escapeInert).
export const escapeUnwindsLayers = always(now(() => {
  const before = escapeLayers.current;
  if (before.length === 0 || escapeInert.current) return true;
  return next(() => {
    if (!escapePressed.current) return true;
    const after = escapeLayers.current;
    return after.join("\n") !== before.join("\n");
  });
}));

// Graph rows are hard-locked to 18px — the load-bearing constraint that
// keeps gutter pipes continuous. Any inline badge/button that blows row
// height breaks the graph visually; bughunter has missed this class
// repeatedly (it's a computed-style check, not a logic check).
//
// Sub-pixel tolerance for DPI scaling. Empty array (no rows rendered yet)
// passes trivially via .every.
export const rowsAlwaysEighteen = always(() =>
  rowHeights.current.every((h) => Math.abs(h - 18) < 0.5)
);

// The row drawn as selected belongs to the log: its data-entry (the entry
// index RevisionGraph draws `.selected` on) is below the log's length, or no
// row is selected (-1: initial load, empty revset, the row scrolled out of the
// virtualized window). Catches a `.selected` row the graph renders for an
// entry the log no longer has, such as rows drawn from a stale list after a
// revset filter or a mutation shrank it.
//
// It sees the DOM, not App's cursor: a cursor past the end draws no
// `.selected` row, reads -1 and passes. That cursor can't happen today,
// because App derives selectedIndex by identity (a findIndex over revisions,
// else the working copy's index), so this checks the rendering side only.
//
// Bounded by the badge, not by the rows in the DOM: with the rendered count,
// selecting the last revision (j to the bottom of the fixture's log) scrolled
// the first one out of the window and failed with "selectedIdx = 15,
// revisionCount = 15" on a 16-revision log (PR #150's CI run). Nor by the
// status bar's "N revisions", which an inline mode replaces, leaving the
// property unchecked in about half of all states.
export const selectedIndexInBounds = always(() => {
  const idx = selectedIdx.current;
  return idx === -1 || (idx >= 0 && idx < logLength.current);
});

// State-machine form: between any two captured states, selectedIndex moves
// by 0 (stutter — reload, unrelated click), ±1 (j/k), or to a valid jump
// target (click, search). No uncontrolled drift. The `or` chain is the
// standard Bombadil state-machine idiom.
const selUnchanged = now(() => {
  const c = selectedIdx.current;
  return next(() => selectedIdx.current === c);
});
const selStep = now(() => {
  const c = selectedIdx.current;
  return next(() => Math.abs(selectedIdx.current - c) === 1);
});
// Jump covers: mouse click on a row, /-search, revset filter reset.
// The only constraint is it lands in-bounds — checked by selectedIndexInBounds.
const selJump = now(() =>
  next(() => selectedIdx.current >= -1)
);
export const selectedIndexTransitions = always(
  selUnchanged.or(selStep).or(selJump)
);

// MessageBar errors are dismissable — either auto-clear or the ✕ button
// works. A permanently-stuck error bar blocks the 24px above StatusBar.
export const messageBarDismissable = always(
  now(() => messageBarShown.current).implies(
    eventually(() => !messageBarShown.current).within(15, "seconds")
  )
);

// Megamerge badge/count coherence. Every rendered parent badge corresponds to a
// commit_id in the mode's parent set, so the count of `.badge-target` markers
// can never EXCEED StatusBar's authoritative parent count. Targets the bug
// class where the badge predicate matches the wrong identity (keying by
// change_id instead of commit_id, or badging the target/non-parent rows) —
// that over-renders badges → violation. `<=` not `===`: virtualization can hide
// in-set rows that scrolled off-screen, so rendered is a lower bound.
export const megamergeBadgeCoherent = always(() =>
  !megamergeActive.current || parentBadgeCount.current <= mmParentCount.current
);

// No row is simultaneously source and parent-target — a commit is never its own
// parent (the toggle guards the target's commit_id), and source/target roles
// are per-row exclusive in every mode. Virtualization-safe (only inspects
// rendered rows). Holds across rebase/squash too, but the megamerge multi-badge
// path is where a matching slip would first break it.
export const noSelfParentRow = always(() =>
  sourceTargetSameRow.current === 0
);

// Diff/cursor coherence — the #1 historical bug class in this codebase.
// revGen await-gap, post-await identity guards, navigateCached double-rAF
// scheduling all exist to prevent "cursor is on C, diff shows A". When
// neutral (no inline mode freezing diff on source, no panel replacing
// DiffPanel) and both ids are rendered, the header eventually matches the
// cursor. eventually-within covers the intentional double-rAF paint-first
// deferral + localhost API round-trip; mismatch beyond that is stale state.
// Null on either side → antecedent false (multi-check / initial-load).
export const diffMatchesCursor = always(
  now(() =>
    !inlineModeActive.current && !modalOpen.current &&
    headerChangeId.current !== null && selectedChangeId.current !== null
  ).implies(
    eventually(() =>
      headerChangeId.current === selectedChangeId.current
    ).within(3, "seconds")
  )
);

// Input focus is escapable. Catches v1.12.1's exact regression: Enter in
// the revset filter applied-but-stayed-focused → j/k dead until click-out.
// Escape is weighted 30 in lightjjActions; if 10s of that can't blur an
// input, the input is swallowing Escape without yielding focus.
export const focusEscapable = always(
  now(() => focusInInput.current).implies(
    eventually(() => !focusInInput.current).within(10, "seconds")
  )
);

// Tab count is monotonic non-decreasing across the fuzzable action set. The only
// tab-CLOSING paths are the ✕ button (no generator targets it) and the RIGHT-
// click tab menu's "Close tab" / "Close group" (unreachable — #251). So the one
// tab surface Bombadil CAN drive is the LEFT-click `◇N` workspace menu, whose
// items only switch to / open / add workspaces — never close one. A decrease
// therefore means a workspace-menu action wrongly tore a tab down. `>=` (not
// `===`): "open in new tab" / "add workspace" legitimately grow the count, and
// the initial mount grows it 0→1. wsMenuOpen anchors this to the menu surface in
// the trace (referenced so it is snapshotted every state).
const tabCountKept = now(() => {
  const c = tabCount.current;
  void wsMenuOpen.current; // keep the menu-open snapshot in the trace
  return next(() => tabCount.current >= c);
});
export const tabCountMonotonic = always(tabCountKept);

// -------------------------------------------------------------------------
// Action generators
// -------------------------------------------------------------------------

// KeyboardEvent.keyCode values. Bombadil's PressKey uses the numeric code.
const KEY = {
  ESC: 27, ENTER: 13, SPACE: 32,
  j: 74, k: 75, m: 77, r: 82, s: 83, b: 66,
  n1: 49, n2: 50, n3: 51, n4: 52, n5: 53,
  LBRACKET: 219, RBRACKET: 221,
} as const;

const press = (code: number) => ({ PressKey: { code } } as const);

// Navigation keys — safe, read-only. High weight: this is the primary
// exploration driver.
export const navKeys = actions(() => [
  press(KEY.j), press(KEY.k),
  press(KEY.LBRACKET), press(KEY.RBRACKET),
  press(KEY.n1), press(KEY.n2), press(KEY.n3),  // log / branches / merge view
  press(KEY.n4), press(KEY.n5),  // oplog / evolog drawers
  press(KEY.SPACE),              // check/uncheck
  press(KEY.m),                  // markdown preview
]);

// Escape — the trap detector. Separate generator so it can be weighted
// independently high: escapeUnwindsLayers only judges states that an Escape
// produced, so a pass means little unless Escape is drawn often while layers
// are open. (`q` was here originally as a vim-ism — lightjj doesn't bind it,
// removed.)
export const escapeKeys = actions(() => [press(KEY.ESC)]);

// Mode-entry keys. These open inline modes / modals — needed for
// escapeUnwindsLayers to have anything to check. Lower
// weight than nav: we want to enter modes occasionally, not constantly.
//
// Deliberately excluded: Enter (executes the mode — mutates fixture),
// `n` (new commit), `d` (describe — opens editor). Mutations would
// accumulate across the run and eventually break the fixture structure.
// If we want mutation coverage, that's a separate spec against a
// `jj op restore`-on-loop fixture.
//
// These press LOWERCASE keys on purpose: keyCode 82/83 without `shift` are
// `r` (REFRESH) and `s` (SPLIT — an inline mode, which is what exercises
// escapeUnwindsLayers). Uppercase `R` (rebase) and `S` (squash) need
// `shift: true`, which PressKey takes since Bombadil 0.9; spec-wide.ts's
// shiftKeys drives them, CI's pool doesn't. `b` opens the bookmark modal.
export const modeKeys = actions(() => [
  press(KEY.r),  // 'r' → refresh (NOT rebase — that's Shift+R, in spec-wide.ts)
  press(KEY.s),  // 's' → split mode (an inline mode — reachable)
  press(KEY.b),  // 'b' → bookmark modal
]);

// Megamerge entry: Shift+M (keyCode 77 with `shift`, Bombadil 0.9+). Before
// 0.9, PressKey had no modifiers and TypeText("M") sent no keydown, so the
// mode was reachable only through clickEditParents (below), which stays in
// the pool as the mouse path. Once in the mode, Space (navKeys) toggles the
// cursor row in/out of the parent set, Enter (commitKeys) executes, Escape
// cancels.
export const megamergeKeys = actions(() => [
  { PressKey: { code: 77, shift: true } } as const,
]);

// Enter — executes the active inline mode (megamerge → rebase the parent set;
// split → split) or, in normal mode, (re)loads the diff (harmless). The base
// spec excluded Enter to keep the fixture pristine; megamerge execute coverage
// needs it. Kept low-weight, and the fixture is recreated fresh per run so
// mutation drift is bounded to one session. Megamerge Enter with an unchanged
// set is a no-op exit (no mutation); a toggled set rewrites parents, and any
// illegal target (cycle/descendant/immutable) surfaces as a dismissable
// MessageBar — messageBarDismissable already guards that path.
export const commitKeys = actions(() => [press(KEY.ENTER)]);

// Selector → click targets (center point + element fingerprint) for visible
// elements whose center is inside the viewport (Bombadil 0.9 rejects a
// negative coordinate, and ends the run on it: a graph row scrolled above the
// panel has one). Capped at 20 — virtualized lists can be arbitrarily long
// and we only need "somewhere to click", not every row. 0.9's Click takes the
// element's fingerprint (it names the action in the trace and lets shrinking
// and replay match the same element again); getFingerprint runs in the page,
// so it has to be called here, inside the extractor.
const centers = (selector: string) => extract((s) =>
  Array.from(s.document.querySelectorAll(selector))
    .map((el) => {
      const r = (el as HTMLElement).getBoundingClientRect();
      const x = r.left + r.width / 2, y = r.top + r.height / 2;
      return r.width > 0 && r.height > 0 && x >= 0 && y >= 0 && x < s.window.innerWidth && y < s.window.innerHeight
        ? { fingerprint: getFingerprint(el), point: { x, y } }
        : null;
    })
    .filter((t) => t !== null)
    .slice(0, 20)
);
type Centers = ReturnType<typeof centers>;
const clicks = (cs: Centers) => actions(() =>
  cs.current.map(({ fingerprint, point }) => ({ Click: { fingerprint, point } }))
);

// Revision rows — exercises mouse selection + onselect → selectRevision.
const rowCenters = centers(".graph-row[data-entry]");
export const clickRows = clicks(rowCenters);

// Dismiss buttons — welcome modal, message bar ✕. Keeps the explorer from
// getting stuck behind a first-run welcome screen. Panel close buttons
// (.close-btn, .fh-close) deliberately NOT here: trap properties should
// test *keyboard* closure. At weight 30 Escape gets ~3× the attempts of
// any click, so keyboard is the primary close path under test.
const dismissCenters = centers(".dismiss, .welcome-dismiss");
export const clickDismiss = clicks(dismissCenters);

// Panel-entry buttons — the reachability layer for escapeUnwindsLayers on
// DivergencePanel. `.alert-badge-click` is the per-row "Resolve divergence"
// button (RevisionGraph; only renders on divergent rows — the fixture has
// one). Clicking it opens DivergencePanel directly: v1.25.0 moved the
// trigger from RevisionHeader (`.divergent-btn`, now gone) into the graph
// row, so the old nav-first 2-step chain is no longer needed. The bare
// `.alert-badge` (no `-click`) is a display-only conflict label `<span>`,
// deliberately excluded — clicking it does nothing, just wastes budget.
const triggerCenters = centers(".alert-badge-click");
export const clickTriggers = clicks(triggerCenters);

// "Edit parents" button (RevisionHeader) — the mouse-driven megamerge entry.
// This is what makes megamerge REACHABLE by Bombadil: the mode's `M` shortcut
// is uppercase and undriveable (see megamergeKeys), but a left-Click is in the
// action vocabulary. The button renders only on a mutable single-revision
// target, so the generator returns [] when it's absent. Clicking it enters the
// mode; Space (navKeys) toggles a parent, Enter (commitKeys) executes, Escape
// (escapeKeys) cancels — exercising megamergeBadgeCoherent / escapeUnwindsLayers
// non-vacuously. Weighted a bit higher than clickTriggers so the mode is reached
// with reasonable density.
const editParentsCenters = centers(".edit-parents-btn");
export const clickEditParents = clicks(editParentsCenters);

// Not in THIS action pool: doc mode (the "Open as document" button) and the
// symbol peek (Ctrl+pointer over an identifier). spec-wide.ts reaches both
// (bombadil 0.9's PressKey takes modifiers, and a custom action sends the
// Ctrl+pointermove), so the `.doc-view` / `.sym-card` layers of
// escapeUnwindsLayers are exercised in soaks, not in CI's 60 s run.

// Text inputs — reachability for focusEscapable. Without this the property
// is vacuous (no action focuses an input). .revset-input is the v1.12.1
// regression site; .modal-input covers BookmarkModal/GitModal; the bare
// input[type=text] catches anything else. Low weight: we want to ENTER
// input focus occasionally, not type into it (keypresses while focused
// type chars into the field, harmless but wastes action budget).
const inputCenters = centers('.revset-input, .modal-input, input[type="text"]');
export const clickInputs = clicks(inputCenters);

// `◇N` workspace icon (left-click) → opens the tab workspace menu. This is the
// reachability layer for the tab-workspace surface: the fixture's second
// workspace makes the icon render on tab 0, and a left-Click is in Bombadil's
// vocabulary (unlike the right-click tab menu — #251). Opening it exercises
// escapeUnwindsLayers's menu layer and tabCountMonotonic non-vacuously.
const wsIconCenters = centers(".ws-tab-icon");
export const clickWsIcon = clicks(wsIconCenters);

// Workspace-menu items. `.ctx-item` is ONLY ever the workspace menu here (all
// other ctx-menus are right-click-only → unreachable), so this drives the menu's
// actions: switch to / open a workspace (tab churn), Add (prompt — auto-accepted
// empty → no-op), Update all (idempotent update-stale). Disabled items excluded.
const wsMenuItemCenters = centers(".ctx-item:not(.ctx-item-disabled)");
export const clickWsMenuItem = clicks(wsMenuItemCenters);

// Weighted composition. Escape is weighted highest — it's the universal
// "get me out" key, and the more often it lands while layers are open, the
// sooner escapeUnwindsLayers finds a trap. Nav second (primary exploration). Mode entry lowest
// (occasional, to create states worth escaping from).
export const lightjjActions = weighted([
  [30, escapeKeys],
  [25, navKeys],
  [15, clickRows],
  [12, clickEditParents], // reach megamerge via the RevisionHeader button (Click)
  [10, clickTriggers],
  [9,  clickWsIcon],    // open the tab workspace menu (◇N icon — left-click)
  [8,  clickDismiss],
  [7,  clickWsMenuItem],// drive the workspace menu's actions (switch/open/add)
  [6,  megamergeKeys],  // reach megamerge by keyboard (Shift+M)
  [5,  modeKeys],
  [4,  clickInputs],
  [3,  commitKeys],     // Enter — execute inline modes (megamerge/split)
]);
