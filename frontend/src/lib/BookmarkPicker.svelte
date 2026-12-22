<script lang="ts">
  // Shared autocomplete bookmark picker — the input-modal-with-suggestions
  // skeleton that BookmarkInput and DestinationInput previously hand-rolled
  // (~80% line-for-line identical, with drift: only one had tick()-deferred
  // focus, only one stopped key propagation). This component is the union of
  // the safe behaviors:
  //   - tick()-deferred input focus ({#if open} hasn't mounted when the open
  //     $effect fires — a synchronous focus() silently no-ops on first open)
  //   - stopPropagation on every key (inline modes' handleInlineNav swallows
  //     ALL keys; anything that bubbles from here would be re-dispatched as a
  //     mode key — `d` typed in this input would flip rebase targetMode to -d)
  // Wrappers own: ranking/capping the suggestion list, row rendering, recency
  // recording, and whether picking closes the modal.
  import { tick } from 'svelte'
  import type { Snippet } from 'svelte'
  import { api, type Bookmark } from './api'
  import { createListCursor } from './list-cursor.svelte'

  interface Props {
    open: boolean
    /** Header text (uppercased by CSS). */
    title: string
    placeholder: string
    /** Footer hint line. */
    hint: string
    /** Filter + sort + cap the suggestion list for the current input value. */
    rank: (bookmarks: Bookmark[], value: string) => Bookmark[]
    /** Resolved pick: the highlighted suggestion's name, or the trimmed raw
     *  input. `isBookmark` says the text is exactly a known bookmark's name, not a
     *  change_id or revset. */
    onpick: (name: string, isBookmark: boolean) => void
    /** Close (and restore focus) before onpick fires. Default false —
     *  BookmarkInput stays open until App's mutation closes it. */
    closeOnPick?: boolean
    /** Render bookmark-fetch errors inline. Default false = silent
     *  (suggestions stay empty; typing + submitting still works). */
    showError?: boolean
    /** Suggestion row content. */
    row: Snippet<[Bookmark]>
  }

  let { open = $bindable(false), title, placeholder, hint, rank, onpick, closeOnPick = false, showError = false, row }: Props = $props()

  let value: string = $state('')
  let inputEl: HTMLInputElement | undefined = $state(undefined)
  let bookmarks: Bookmark[] = $state([])
  let error: string = $state('')
  let previousFocus: HTMLElement | null = null

  let filtered = $derived(open ? rank(bookmarks, value) : [])

  // Suggestion highlight via the shared cursor factory. -1 = nothing
  // highlighted (Enter submits the raw typed value). The input always holds
  // focus, so inputFocused: () => true makes j/k type while ArrowUp/ArrowDown
  // move the highlight. Arrows do NOT write `value` — that would flip
  // `filtered` from the default-sort branch to the fuzzy-filter branch,
  // collapsing the list to items matching the first selection's name.
  // submit() reads filtered[cursor.index] first, so the highlight is enough.
  // Hover is the PANEL pattern (separate, dimmer `.hovered` — JS-tracked via
  // delegated mousemove over [data-idx], never a :hover rule), NOT
  // hoverMovesCursor: index -1 is semantic here ("Enter submits the raw
  // text" / "empty → no-op"), so a mouse grazing a row must never change what
  // Enter does — that would turn a typed revset prefix into a bookmark pick,
  // or an empty-input Enter into a mutation. Click still picks the row.
  const cursor = createListCursor({
    count: () => filtered.length,
    initialIndex: -1,
    inputFocused: () => true,
    onEnter: () => submit(),
    onEscape: () => close(),
  })

  $effect(() => {
    if (!open) return
    previousFocus = document.activeElement as HTMLElement | null
    value = ''
    cursor.index = -1
    error = ''
    api.bookmarks({ local: true })
      .then((bms: Bookmark[]) => { bookmarks = bms })
      .catch((e: unknown) => { error = e instanceof Error ? e.message : 'Failed to load bookmarks' })
    // {#if open} hasn't mounted when this fires; defer the focus.
    tick().then(() => inputEl?.focus())
  })

  function close() {
    open = false
    previousFocus?.focus()
  }

  // Enter: the highlighted row, else the typed text.
  function submit() {
    pick(filtered[cursor.index]?.name ?? value.trim())
  }

  // A click picks the clicked row by name, not through the highlight: writing
  // `value` re-ranks `filtered`, so an arrow-highlighted index would then name
  // whichever bookmark sits there in the new list. The click also drops the
  // highlight, for when the picker stays open (BookmarkInput's set refused
  // while another operation runs): Enter then submits the typed name.
  function pickRow(name: string) {
    value = name
    cursor.index = -1
    pick(name)
  }

  function pick(name: string) {
    if (!name) return
    if (closeOnPick) close()
    onpick(name, bookmarks.some(b => b.name === name))
  }

  function handleKeydown(e: KeyboardEvent) {
    // stopPropagation on every key — see the header comment.
    e.stopPropagation()
    cursor.handleKey(e)
  }
</script>

{#if open}
  <div class="modal-backdrop" onclick={close} role="presentation"></div>
  <div class="bm-set-modal">
    <div class="bm-set-header">{title}</div>
    <input
      bind:this={inputEl}
      bind:value
      class="bm-set-input"
      type="text"
      {placeholder}
      onkeydown={handleKeydown}
      oninput={() => { cursor.index = -1 }}
    />
    {#if error && showError}
      <div class="bm-set-error">⚠ {error}</div>
    {:else if filtered.length > 0}
      <!-- svelte-ignore a11y_no_static_element_interactions -- container only
           delegates hover tracking; the buttons inside are the interactive bits -->
      <div class="bm-set-suggestions" onmousemove={cursor.onRowsMouseMove} onmouseleave={cursor.onRowsMouseLeave}>
        {#each filtered as bm, i (bm.name)}
          <button
            class="bm-set-suggestion"
            class:active={i === cursor.index}
            class:hovered={i === cursor.hovered && i !== cursor.index}
            data-idx={i}
            onmousedown={(e: MouseEvent) => { e.preventDefault(); pickRow(bm.name) }}
          >
            {@render row(bm)}
          </button>
        {/each}
      </div>
    {/if}
    <div class="bm-set-hint">{hint}</div>
  </div>
{/if}

<style>
  .bm-set-modal {
    position: fixed;
    top: 25%;
    left: 50%;
    transform: translateX(-50%);
    width: 400px;
    background: var(--base);
    border: 1px solid var(--surface1);
    border-radius: 8px;
    box-shadow: var(--shadow-heavy);
    z-index: 101;
    overflow: hidden;
  }

  .bm-set-header {
    padding: 10px 16px 6px;
    font-size: var(--fs-md);
    font-weight: 700;
    color: var(--subtext0);
    text-transform: uppercase;
    letter-spacing: 0.05em;
  }

  .bm-set-input {
    width: 100%;
    background: var(--mantle);
    color: var(--text);
    border: none;
    border-bottom: 1px solid var(--surface0);
    padding: 10px 16px;
    font-family: inherit;
    font-size: var(--fs-lg);
    outline: none;
  }

  .bm-set-input::placeholder {
    color: var(--text-faint);
  }

  .bm-set-suggestions {
    border-bottom: 1px solid var(--surface0);
  }

  .bm-set-suggestion {
    display: block;
    width: 100%;
    padding: 6px 16px;
    background: transparent;
    border: none;
    color: var(--text);
    font-family: inherit;
    font-size: var(--font-size);
    text-align: left;
    cursor: pointer;
  }

  /* No :hover rule — JS-tracked .hovered (dimmer, pointer affordance only)
     vs .active (the keyboard cursor = what Enter submits). */
  .bm-set-suggestion.hovered {
    background: color-mix(in srgb, var(--surface0) 50%, transparent);
  }
  .bm-set-suggestion.active {
    background: var(--surface0);
  }

  .bm-set-error {
    padding: 8px 16px;
    font-size: var(--fs-md);
    color: var(--red);
    border-bottom: 1px solid var(--surface0);
  }

  .bm-set-hint {
    padding: 6px 16px;
    font-size: var(--fs-sm);
    color: var(--text-faint);
  }
</style>
