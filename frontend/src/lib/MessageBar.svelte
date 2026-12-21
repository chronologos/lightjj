<script module lang="ts">
  import { StreamError } from './api-error'

  export interface Message {
    kind: 'error' | 'warning' | 'success'
    text: string
    /** Multi-line jj output; presence triggers the [+N] expand affordance. */
    details?: string
    /** Inline action button (e.g. "Update stale" for workspace-stale warning). */
    action?: { label: string; onClick: () => void }
  }

  /** How long a success message stays before clearing itself. Errors and
   *  warnings stay until dismissed or replaced. Every host of a MessageBar
   *  (App's setMessage, AppShell's setShellMessage) applies it: a success
   *  that never clears sits on top of the other host's bar at the same fixed
   *  position and hides its errors. */
  export const SUCCESS_CLEAR_MS = 3000

  /** Unknown → error Message. Shared coercion for catch blocks. A streamed
   *  command's output goes in the details, unless it's the one line shown. */
  export const errorMessage = (e: unknown): Message => ({
    kind: 'error',
    text: e instanceof Error ? e.message : String(e),
    ...(e instanceof StreamError && !e.message.endsWith(e.output.replace(/^error:\s*/i, '')) ? { details: e.output } : {}),
  })
</script>

<script lang="ts">
  interface Props {
    message: Message
    expanded?: boolean
    onDismiss: () => void
    /** Omit to hide the expand affordance entirely (e.g. shell errors never
     *  have details, so AppShell passes only onDismiss). */
    onExpandToggle?: () => void
  }
  let { message, expanded = false, onDismiss, onExpandToggle }: Props = $props()

  const icons = { error: '✕', warning: '⚠', success: '✓' }
  // Count newlines (no array alloc) — only reachable when details is set.
  let detailLines = $derived(message.details ? (message.details.match(/\n/g)?.length ?? 0) + 1 : 0)

  function copyDetails() {
    if (message.details) navigator.clipboard.writeText(message.details)
  }
</script>

<div class="message-bar kind-{message.kind}">
  <div class="message-main">
    <span class="message-icon" aria-hidden="true">{icons[message.kind]}</span>
    <span class="message-text" role={message.kind === 'success' ? 'status' : 'alert'}>{message.text}</span>
    {#if message.details && onExpandToggle}
      <button
        class="expand-badge"
        onclick={onExpandToggle}
        aria-expanded={expanded}
        aria-label={expanded ? 'Hide details' : `Show details (${detailLines} lines)`}
      >
        {expanded ? '−' : `+${detailLines}`}
      </button>
    {/if}
    {#if message.action}
      <button class="action-btn" onclick={message.action.onClick}>{message.action.label}</button>
    {:else}
      <!-- `dismiss` is kept alongside the shared .close-btn: e2e/bombadil/spec.ts
           (clickDismiss) targets it. -->
      <button class="close-btn dismiss" onclick={onDismiss} aria-label="Dismiss">✕</button>
    {/if}
  </div>
  {#if expanded && message.details}
    <div class="message-details">
      <pre>{message.details}</pre>
      <div class="details-actions">
        <button class="btn btn-sm" onclick={copyDetails}>Copy</button>
      </div>
    </div>
  {/if}
</div>

<style>
  .message-bar {
    /* Fixed overlay above StatusBar (24px) — no layout shift on mount/unmount.
       column-reverse keeps .message-main anchored at bottom; expanded details
       grow upward into workspace space. */
    position: fixed;
    bottom: 24px;
    left: 0;
    right: 0;
    z-index: 50;
    display: flex;
    flex-direction: column-reverse;
    /* --msg-bg vars are translucent tints (theme.css: rgba ~0.1 alpha). As a
       fixed overlay it sits on top of panel footers (BookmarksPanel kbd hints
       bleed through). Layer the tint over opaque --base via linear-gradient
       stacking so the result is opaque regardless of what's underneath. */
    background: linear-gradient(var(--msg-bg), var(--msg-bg)), var(--base);
    border-left: 3px solid var(--msg-fg);
    border-top: 1px solid color-mix(in srgb, var(--msg-fg) 30%, transparent);
    color: var(--msg-fg);
    font-size: var(--fs-md);
    animation: slide-up var(--anim-duration) var(--anim-ease);
    box-shadow: 0 -2px 8px rgba(0, 0, 0, 0.15);
  }

  .kind-error   { --msg-fg: var(--red);   --msg-bg: var(--bg-error); }
  .kind-warning { --msg-fg: var(--amber); --msg-bg: var(--bg-warning); }
  .kind-success { --msg-fg: var(--green); --msg-bg: var(--bg-success); }

  .message-main {
    display: flex;
    align-items: center;
    gap: 8px;
    padding: 6px 12px;
  }

  .message-icon {
    font-weight: 700;
    flex-shrink: 0;
  }

  /* Wraps, up to three lines: a message often ends with what to do next ("Save
     again to overwrite it"), which a one-line ellipsis cut off in a narrow
     window. Longer output belongs in the expandable details. */
  .message-text {
    flex: 1;
    min-width: 0;
    overflow: hidden;
    overflow-wrap: anywhere;
    display: -webkit-box;
    -webkit-box-orient: vertical;
    -webkit-line-clamp: 3;
    line-clamp: 3;
  }

  .expand-badge {
    background: transparent;
    border: 1px solid var(--msg-fg);
    color: var(--msg-fg);
    padding: 0 6px;
    border-radius: 3px;
    cursor: pointer;
    font-family: inherit;
    font-size: var(--fs-xs);
    font-weight: 600;
    line-height: 1.5;
  }

  .expand-badge:hover {
    background: color-mix(in srgb, var(--msg-fg) 15%, transparent);
  }

  .action-btn {
    background: color-mix(in srgb, var(--msg-fg) 10%, transparent);
    border: 1px solid var(--msg-fg);
    color: var(--msg-fg);
    padding: 2px 8px;
    border-radius: 3px;
    cursor: pointer;
    font-family: inherit;
    font-size: var(--fs-sm);
    font-weight: 600;
  }

  .action-btn:hover {
    background: color-mix(in srgb, var(--msg-fg) 20%, transparent);
  }

  /* Shared .close-btn, tinted to the bar's kind color (same as DiffPanel's
     .edit-error-dismiss). Padding keeps the old bordered button's hit-area —
     dismiss is this overlay's primary interaction. */
  .dismiss {
    color: inherit;
    padding: 2px 8px;
  }
  /* Restated: the scoped `color: inherit` above ties theme.css's
     .close-btn:hover on specificity and wins on source order, which would
     otherwise leave hover with no feedback. */
  .dismiss:hover { color: var(--text); }

  .message-details {
    border-bottom: 1px solid color-mix(in srgb, var(--msg-fg) 30%, transparent);
    padding: 6px 12px;
    position: relative;
  }

  .message-details pre {
    margin: 0;
    font-family: var(--font-mono);
    font-size: var(--fs-sm);
    color: var(--text);
    max-height: 30vh;
    overflow-y: auto;
    white-space: pre-wrap;
    word-break: break-word;
  }

  .details-actions {
    position: absolute;
    top: 6px;
    right: 12px;
    display: flex;
    gap: 4px;
  }


  .expand-badge:focus-visible,
  .action-btn:focus-visible,
  .dismiss:focus-visible,
  :global(.btn):focus-visible {
    outline: 2px solid var(--msg-fg);
    outline-offset: 1px;
  }
</style>
