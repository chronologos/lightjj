// The second click of a double click is a press of whatever lies under the pointer by
// then. When the first one took its own button away or moved it (Cancel closes the
// editor, a discarded file leaves the list, a message's × lets the files move up), that
// is a button nobody aimed at, and some of them drop work without asking: a file's
// Discard, a comment's ✕.

const STRAY_MS = 1000 // a slow double click is well within it
const STRAY_PX = 24 // about a button

/** A capture-phase click listener for the window (a first click can be on a menu or a
 *  dialog above the area). In `area`, it drops a click that follows another within a
 *  second at the same place, on another button, if the first button is no longer where it
 *  was pressed; then the next one too, until a pause. Another click on the same button is
 *  meant, and so is one on its neighbour while nothing moved. */
export function createStrayClickGuard(area: () => Element | undefined): (e: MouseEvent) => void {
  let last: { at: number; x: number; y: number; button: Element | null } | undefined
  return e => {
    if (e.detail === 0) return // the keyboard's
    const target = e.target as Element
    const button = target.closest('button')
    if (last?.button && button !== last.button
      && e.timeStamp - last.at < STRAY_MS
      && Math.hypot(e.clientX - last.x, e.clientY - last.y) < STRAY_PX
      && !isAt(last.button, last.x, last.y)
      && area()?.contains(target)) {
      last.at = e.timeStamp
      e.preventDefault()
      e.stopPropagation()
      return
    }
    last = { at: e.timeStamp, x: e.clientX, y: e.clientY, button }
  }
}

/** Is `el` (still) at that point of the window? Never once it is out of the page. */
function isAt(el: Element, x: number, y: number): boolean {
  const r = el.getBoundingClientRect()
  return x >= r.left && x <= r.right && y >= r.top && y <= r.bottom
}
