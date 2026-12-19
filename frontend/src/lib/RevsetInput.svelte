<script lang="ts">
  import { tick } from 'svelte'
  import { createListCursor } from './list-cursor.svelte'
  import { applyCompletion, completeRevset, type Completion, type CompletionResult, type RevsetSources } from './revset-complete'

  // Revset filter input with completion (issue #46). The draft text stays owned
  // by App; this component owns only the suggestion popup.
  //
  // Enter submits what's typed unless a suggestion was picked with the arrows
  // (cursor -1 = none), so a complete expression is never rewritten on submit.
  // Tab takes the highlighted suggestion, or the first one.

  interface Props {
    value: string
    placeholder: string
    sources: RevsetSources
    oninput: (value: string) => void
    onsubmit: (value: string) => void
    onclear: () => void
    /** The input gained or lost focus — App loads the completion sources. */
    onfocuschange: (focused: boolean) => void
  }
  let { value, placeholder, sources, oninput, onsubmit, onclear, onfocuschange }: Props = $props()

  let inputEl: HTMLInputElement | undefined = $state()
  let listEl: HTMLElement | undefined = $state()
  // Where completion was last asked for; null = popup closed. The result is
  // derived, so sources that arrive late fill in an open popup.
  let request = $state<{ caret: number; explicit: boolean } | null>(null)
  let result: CompletionResult | null = $derived(
    request ? completeRevset(value, request.caret, sources, request.explicit) : null,
  )
  let items = $derived(result?.items ?? [])

  // Hover is tracked separately from the cursor: a mouse resting on a row must
  // not change what Enter does.
  const cursor = createListCursor({
    count: () => items.length,
    initialIndex: -1,
    container: () => listEl,
    inputFocused: () => true,
  })

  function suggest(explicit = false) {
    cursor.index = -1
    request = { caret: inputEl?.selectionStart ?? value.length, explicit }
  }

  function close() {
    request = null
    cursor.index = -1
  }

  async function setText(text: string, caret: number) {
    oninput(text)
    await tick()
    inputEl?.focus()
    inputEl?.setSelectionRange(caret, caret)
  }

  async function accept(item: Completion) {
    if (!result) return
    const next = applyCompletion(value, result, item)
    close()
    await setText(next.text, next.caret)
    // A function or pattern opens the next thing to fill in.
    if (item.kind === 'function' || item.kind === 'alias' || item.kind === 'pattern') suggest()
  }

  function handleKeydown(e: KeyboardEvent) {
    if (e.isComposing) return
    // Down as well: macOS takes Ctrl+Space when several input sources are set up.
    if ((e.key === ' ' && e.ctrlKey) || (e.key === 'ArrowDown' && items.length === 0)) {
      e.preventDefault()
      suggest(true)
      return
    }
    if (items.length > 0) {
      if (e.key === 'ArrowDown' || e.key === 'ArrowUp') {
        cursor.handleKey(e)
        return
      }
      if (e.key === 'Tab' && !e.shiftKey) {
        e.preventDefault()
        void accept(items[Math.max(0, cursor.index)])
        return
      }
      if (e.key === 'Enter' && cursor.index >= 0) {
        e.preventDefault()
        void accept(items[cursor.index])
        return
      }
      if (e.key === 'Escape') {
        e.preventDefault()
        e.stopPropagation()
        close()
        return
      }
    }
    if (e.key === 'Enter') {
      e.preventDefault()
      close()
      onsubmit(value)
      inputEl?.blur()
    } else if (e.key === 'Escape') {
      e.preventDefault()
      close()
      onclear()
      inputEl?.blur()
    } else if (e.key === 'ArrowLeft' || e.key === 'ArrowRight' || e.key === 'Home' || e.key === 'End') {
      close()
    }
  }

  export function focus() {
    inputEl?.focus()
  }

  /** Insert `text` at the caret (the help popover's list), leaving the caret
   *  `caret` characters into it. */
  export async function insert(text: string, caret = text.length) {
    const at = inputEl?.selectionStart ?? value.length
    const end = inputEl?.selectionEnd ?? at
    await setText(value.slice(0, at) + text + value.slice(end), at + caret)
    suggest()
  }
</script>

<!-- Suggest only while focused: with nothing focused, the browser's own undo
     (Ctrl/Cmd+Z) edits the input last typed in, and a popup opened then had
     nothing to close it — Escape and blur both act on the focused input. -->
<input
  bind:this={inputEl}
  {value}
  oninput={(e) => { oninput(e.currentTarget.value); if (document.activeElement === e.currentTarget) suggest() }}
  class="revset-input"
  type="text"
  autocomplete="off"
  spellcheck="false"
  role="combobox"
  aria-expanded={items.length > 0}
  aria-controls="revset-suggestions"
  aria-activedescendant={cursor.index >= 0 && items.length > 0 ? `revset-suggestion-${cursor.index}` : undefined}
  {placeholder}
  onkeydown={handleKeydown}
  onfocus={() => onfocuschange(true)}
  onblur={() => { close(); onfocuschange(false) }}
  onclick={close}
/>
{#if items.length > 0}
  <!-- mousedown: keep focus in the input, whose blur closes the popup. -->
  <div class="revset-suggestions" id="revset-suggestions" role="listbox" tabindex="-1" aria-label="Revset suggestions"
       bind:this={listEl}
       onmousedown={(e) => e.preventDefault()}
       onmousemove={cursor.onRowsMouseMove} onmouseleave={cursor.onRowsMouseLeave}>
    {#each items as item, i (`${item.kind}:${item.label}:${i}`)}
      <button
        class="revset-suggestion"
        class:active={i === cursor.index}
        class:hovered={i === cursor.hovered && i !== cursor.index}
        id="revset-suggestion-{i}"
        data-idx={i}
        role="option"
        aria-selected={i === cursor.index}
        tabindex="-1"
        onclick={() => accept(item)}
      >
        <span class="rs-label">{item.label}</span>
        <span class="rs-detail">{item.detail}</span>
        <span class="rs-kind">{item.kind}</span>
      </button>
    {/each}
    <div class="rs-hint">Tab to complete · ↑↓ select · Enter to apply filter</div>
  </div>
{/if}

<style>
  .revset-input {
    flex: 1;
    min-width: 0;
    background: var(--base);
    color: var(--text);
    border: 1px solid var(--surface1);
    border-radius: 3px;
    padding: 3px 6px;
    font-family: inherit;
    font-size: var(--fs-md);
    outline: none;
    transition: border-color var(--anim-duration) var(--anim-ease);
  }
  .revset-input:focus { border-color: var(--amber); }
  .revset-input::placeholder { color: var(--surface1); }

  .revset-suggestions {
    position: absolute;
    top: 100%;
    left: 8px;
    right: 8px;
    max-height: min(320px, 50vh);
    overflow-y: auto;
    background: var(--mantle);
    border: 1px solid var(--surface1);
    border-radius: 6px;
    box-shadow: 0 4px 16px rgba(0,0,0,0.25);
    z-index: 11; /* above the help popover */
    user-select: none;
  }
  .revset-suggestion {
    display: flex;
    align-items: baseline;
    gap: 8px;
    width: 100%;
    padding: 3px 8px;
    background: transparent;
    border: none;
    color: var(--text);
    font-family: var(--font-mono);
    font-size: var(--fs-sm);
    text-align: left;
    cursor: pointer;
  }
  /* No :hover rule — see BookmarkPicker: .hovered is the pointer, .active is
     what Enter takes. */
  .revset-suggestion.hovered { background: color-mix(in srgb, var(--surface0) 50%, transparent); }
  .revset-suggestion.active { background: var(--surface0); }
  .rs-label { flex-shrink: 0; max-width: 70%; overflow: hidden; text-overflow: ellipsis; white-space: nowrap; }
  .rs-detail {
    flex: 1;
    min-width: 0;
    overflow: hidden;
    text-overflow: ellipsis;
    white-space: nowrap;
    font-family: var(--font-ui);
    color: var(--text-faint);
  }
  .rs-kind { flex-shrink: 0; font-family: var(--font-ui); font-size: var(--fs-xs); color: var(--text-faint); }
  .rs-hint {
    position: sticky;
    bottom: 0;
    padding: 4px 8px;
    background: var(--mantle);
    border-top: 1px solid var(--surface0);
    font-size: var(--fs-xs);
    color: var(--text-faint);
  }
</style>
