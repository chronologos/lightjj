<script lang="ts">
  // Stands in for an editor that is on its way (unsaved.ts, `opening`): a text field
  // that has the focus from the press on, so what is typed before the editor's text
  // has arrived is text, not shortcuts. The editor takes both over (`arrived`).
  import { onMount, untrack } from 'svelte'
  import type { OnItsWay } from './unsaved'

  interface Props {
    /** Fixed for this mount (App keys on it). */
    editor: OnItsWay
    /** It isn't coming: this is only here for the text. */
    failed: boolean
    oncalloff: () => void
  }
  let { editor, failed, oncalloff }: Props = $props()

  let el: HTMLTextAreaElement | undefined = $state()
  /** A key pressed after a click beside it is meant for the editor all the same. */
  export function focus() { el?.focus() }
  onMount(() => {
    untrack(() => {
      el!.value = editor.typed
      if (editor.asked) focus()
      editor.asked = false
    })
  })
</script>

<div class="type-ahead" class:failed>
  <label for="type-ahead">
    {#if failed}
      The editor for {editor.label} didn't open. Your text is still here: open it again to take it along, or copy it.
    {:else}
      Opening {editor.label}… You can type already.
    {/if}
    <kbd class="nav-hint">Esc</kbd> {failed ? 'discards it' : 'cancels'}
  </label>
  <textarea
    id="type-ahead"
    bind:this={el}
    rows="3"
    oninput={(e) => { editor.typed = e.currentTarget.value }}
    onkeydown={(e) => {
      // It would lead into the filter, and what is typed next with it. Once `failed`,
      // this is a field like any other, which Tab leaves.
      if (e.key === 'Tab' && !failed) e.preventDefault()
      if (e.key !== 'Escape') return
      e.preventDefault() // handled: nothing beneath may close too
      oncalloff()
    }}
  ></textarea>
</div>

<style>
  .type-ahead {
    position: absolute;
    /* Clear of the panel's buttons, which open the editor again, and of the message
       bar, which lies over the bottom and says why it didn't open. */
    bottom: 48px;
    right: 24px;
    z-index: 20;
    width: min(460px, 60%);
    display: flex;
    flex-direction: column;
    gap: 6px;
    padding: 8px 12px;
    background: var(--mantle);
    border: 1px solid var(--surface1);
    border-radius: 6px;
    box-shadow: 0 4px 16px rgba(0, 0, 0, 0.25);
    /* Most editors are there before anyone could read this. */
    animation: type-ahead-in 120ms 250ms both;
  }
  .type-ahead.failed { border-color: var(--red); }
  @keyframes type-ahead-in {
    from { opacity: 0; pointer-events: none; }
  }
  label { font-size: var(--fs-sm); color: var(--subtext0); }
  textarea {
    background: var(--base);
    color: var(--text);
    border: 1px solid var(--surface1);
    border-radius: 3px;
    padding: 6px 8px;
    font-family: var(--font-mono);
    font-size: var(--fs-md);
    resize: vertical;
  }
  textarea:focus { outline: none; border-color: var(--amber); }
</style>
