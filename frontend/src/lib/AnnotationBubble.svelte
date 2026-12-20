<script lang="ts">
  import { tick, untrack } from 'svelte'
  import { FILE_LEVEL, type Annotation, type AnnotationSeverity, type DiffSide } from './api'

  interface Props {
    open: boolean
    /** Render in-flow (inside an .inline-review-row) instead of as a fixed
     *  popup at (x,y). Backdrop + viewport-clamp are skipped. */
    inline?: boolean
    x?: number
    y?: number
    /** Existing annotation for edit; null for create-new. */
    editing: Annotation | null
    /** Prefilled line context (for create-new). */
    lineContext?: { filePath: string; lineNum: number; side?: DiffSide; lineContent: string }
    /** Text so far. Bound by a host that may move the composer between inline and
     *  popup while it is open (two instances), so the move doesn't lose it. */
    draft?: { comment: string; severity: AnnotationSeverity }
    onsave: (comment: string, severity: AnnotationSeverity) => void
    onresolve?: () => void
    ondelete?: () => void
    onclose: () => void
    /** Asked before a close that would drop typed text (Escape, ×, Cancel, a click
     *  outside); false keeps the composer open. */
    confirmClose?: () => boolean
  }

  let { open = $bindable(false), inline = false, x = 0, y = 0, editing, lineContext, draft = $bindable(), onsave, onresolve, ondelete, onclose, confirmClose }: Props = $props()

  let comment = $state('')
  let severity = $state<AnnotationSeverity>('suggestion')
  let textareaEl: HTMLTextAreaElement | undefined = $state()
  let bubbleEl: HTMLDivElement | undefined = $state()
  let adjustedX = $state(0)
  let adjustedY = $state(0)

  // 'reviewed' is NOT offered here — the file-header checkbox is the sole
  // affordance for the marker. Offering it in the bubble created a second
  // path to the same backend object with divergent semantics (no dedup, no
  // auto-collapse, bumps loadGen).
  const SEVERITIES: AnnotationSeverity[] = ['must-fix', 'suggestion', 'question', 'nitpick']
  const MARGIN = 8

  let contextLabel = $derived(
    !lineContext ? ''
    : lineContext.lineNum === FILE_LEVEL ? lineContext.filePath
    : `${lineContext.filePath}:${lineContext.lineNum}${lineContext.side === 'old' ? ' (deleted line)' : ''}`
  )

  $effect(() => {
    if (!open) { draft = undefined; return }
    // Populate from editing or reset for create
    const d = untrack(() => draft)
    comment = d?.comment ?? editing?.comment ?? ''
    severity = d?.severity ?? editing?.severity ?? 'suggestion'
    adjustedX = x
    adjustedY = y
    tick().then(() => {
      if (!inline && bubbleEl) {
        const rect = bubbleEl.getBoundingClientRect()
        if (rect.right > window.innerWidth - MARGIN) {
          adjustedX = Math.max(MARGIN, window.innerWidth - rect.width - MARGIN)
        }
        if (rect.bottom > window.innerHeight - MARGIN) {
          adjustedY = Math.max(MARGIN, window.innerHeight - rect.height - MARGIN)
        }
      }
      textareaEl?.focus()
      if (inline) bubbleEl?.scrollIntoView({ block: 'nearest' })
    })
  })

  $effect(() => { if (open) draft = { comment, severity } })

  function handleSubmit() {
    const trimmed = comment.trim()
    if (!trimmed) return
    onsave(trimmed, severity)
    open = false
    onclose()
  }

  /** Close without saving: Escape, ×, Cancel, or a click outside the popup. */
  function cancel() {
    if (confirmClose && !confirmClose()) return
    open = false
    onclose()
  }
  /** The host's Escape for a composer that no longer has focus: the same
   *  cancel, so typed text is asked about first. */
  export function requestClose() { if (open) cancel() }

  function handleKeydown(e: KeyboardEvent) {
    if (e.key === 'Escape') {
      e.preventDefault()
      cancel()
    } else if (e.key === 'Enter' && (e.metaKey || e.ctrlKey)) {
      e.preventDefault()
      handleSubmit()
    }
  }
</script>

{#if open}
  {#if !inline}
    <!-- svelte-ignore a11y_click_events_have_key_events -->
    <div class="bubble-backdrop" onclick={cancel} role="presentation"></div>
  {/if}
  <div
    bind:this={bubbleEl}
    class="annotation-bubble"
    class:inline
    style={inline ? undefined : `left: ${adjustedX}px; top: ${adjustedY}px`}
    onkeydown={handleKeydown}
    role="dialog"
    aria-label="Annotation"
    tabindex="-1"
  >
    <div class="bubble-header">
      <select bind:value={severity} class="severity-select severity-{severity}">
        {#each SEVERITIES as s}
          <option value={s}>{s}</option>
        {/each}
      </select>
      {#if lineContext}
        <span class="bubble-context">{contextLabel}</span>
      {/if}
      <button class="close-btn" onclick={cancel} aria-label="Close">×</button>
    </div>
    <textarea
      bind:this={textareaEl}
      bind:value={comment}
      class="bubble-input"
      placeholder="Review comment… (⌘Enter to save)"
      rows="3"
    ></textarea>
    <div class="bubble-actions">
      {#if editing && ondelete}
        <button class="btn btn-danger bubble-delete" onclick={() => { ondelete(); open = false; onclose() }}>Delete</button>
      {/if}
      {#if editing && onresolve && editing.status !== 'resolved'}
        <button class="btn bubble-resolve" onclick={() => { onresolve(); open = false; onclose() }} title="Mark as resolved — hides from open list, kept for history">✓ Resolve</button>
      {/if}
      <button class="btn" onclick={cancel}>Cancel</button>
      <button class="btn btn-primary" onclick={handleSubmit} disabled={!comment.trim()}>Save</button>
    </div>
  </div>
{/if}

<style>
  .bubble-backdrop {
    position: fixed;
    inset: 0;
    z-index: 90;
  }

  .annotation-bubble {
    position: fixed;
    z-index: 91;
    width: 360px;
    background: var(--mantle);
    border: 1px solid var(--surface1);
    border-radius: 6px;
    box-shadow: 0 4px 16px rgba(0, 0, 0, 0.3);
    padding: 10px;
    font-size: var(--fs-md);
    font-family: var(--font-ui);
  }
  .annotation-bubble.inline {
    position: static;
    z-index: auto;
    width: 100%;
    background: var(--base);
    border-left: 3px solid var(--ann-accent, var(--amber));
    box-shadow: 0 1px 3px color-mix(in srgb, var(--text) 8%, transparent);
    padding: 10px 12px;
  }

  .bubble-header {
    display: flex;
    align-items: center;
    gap: 8px;
    margin-bottom: 8px;
  }

  .severity-select {
    background: var(--surface0);
    border: 1px solid var(--surface1);
    border-left: 3px solid var(--ann-accent, var(--surface2));
    color: var(--text);
    border-radius: 4px;
    padding: 2px 6px;
    font-size: var(--fs-sm);
    font-family: inherit;
  }

  .bubble-context {
    flex: 1;
    font-family: var(--font-mono);
    color: var(--subtext0);
    font-size: var(--fs-xs);
    overflow: hidden;
    text-overflow: ellipsis;
    white-space: nowrap;
  }

  .bubble-input {
    width: 100%;
    background: var(--base);
    border: 1px solid var(--surface1);
    color: var(--text);
    border-radius: 4px;
    padding: 6px;
    font-family: inherit;
    font-size: var(--fs-md);
    resize: vertical;
    min-height: 60px;
  }
  .bubble-input:focus {
    outline: none;
    border-color: var(--amber);
  }

  .bubble-actions {
    display: flex;
    gap: 6px;
    margin-top: 8px;
    justify-content: flex-end;
  }

  .bubble-delete { margin-right: auto; }
  .bubble-resolve { color: var(--green); border-color: var(--green); }
  .bubble-resolve:hover { background: color-mix(in srgb, var(--green) 15%, transparent); }
</style>
