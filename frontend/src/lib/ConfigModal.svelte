<script lang="ts">
  import { config, readConfigError } from './config.svelte'
  import type FileEditor from './FileEditor.svelte'
  import { REQUEST_HEADER, requestId } from './request-id'

  interface Props {
    open: boolean
    onclose: () => void
    onerror: (e: unknown) => void
  }

  let { open, onclose, onerror }: Props = $props()

  let content: string = $state('')
  let parseError: string = $state('')
  let loading: boolean = $state(true)
  let editorRef: ReturnType<typeof FileEditor> | undefined = $state(undefined)

  // Raw fetch — same rationale as config.svelte.ts (non-jj endpoint, no op-id).
  // /api/config/raw returns the on-disk bytes verbatim (or the template on
  // missing file), so the user sees comments they wrote and the commented
  // defaults on first open. No re-stringify. A setting changed just before is
  // let into the file first (settled), so the text has it.
  $effect(() => {
    if (!open) return
    let current = true // false once closed: a reopened editor's text is its own
    loading = true
    parseError = ''
    config.settled()
      .then(() => fetch('/api/config/raw'))
      .then(r => r.ok ? r.text() : Promise.reject(new Error(`HTTP ${r.status}`)))
      .then(text => { if (current) content = text })
      .catch(e => { if (current) onerror(e) })
      .finally(() => { if (current) loading = false })
    return () => { current = false }
  })

  /** Close, asking first when the text was changed. False = stayed open. */
  export function requestClose(): boolean {
    if (editorRef) return editorRef.requestCancel()
    onclose()
    return true
  }

  async function save(text: string) {
    // Lazy-load jsonc-parser only when the user actually saves. Keeps main
    // bundle free of the ~30KB dep.
    const { parse: parseJsonc, printParseErrorCode } = await import('jsonc-parser')
    const errors: Array<{ error: number; offset: number; length: number }> = []
    const parsed = parseJsonc(text, errors, { allowTrailingComma: true }) as unknown
    if (errors.length > 0) {
      const e = errors[0]
      parseError = `${printParseErrorCode(e.error)} at offset ${e.offset}`
      return
    }
    if (parsed === null || typeof parsed !== 'object' || Array.isArray(parsed)) {
      parseError = 'config must be a JSONC object'
      return
    }
    parseError = ''
    try {
      const res = await fetch('/api/config/raw', {
        method: 'POST',
        headers: { 'Content-Type': 'text/plain', [REQUEST_HEADER]: requestId() },
        body: text,
      })
      // The server's message, not its JSON: for a read-only config it names
      // the file and where to make the change instead.
      if (!res.ok) throw new Error((await readConfigError(res)).error)
      // Take effect immediately, deleted keys included. The config save-effect
      // then echoes to localStorage. Unknown keys in `parsed` are ignored.
      // `content` is still the text the editor opened with; when that was broken,
      // jsonc-parser reads what it can of it.
      const opened = (parseJsonc(content, [], { allowTrailingComma: true }) ?? {}) as Record<string, unknown>
      config.applySavedFile(parsed as Record<string, unknown>, opened)
      if (editorRef?.saved(text) ?? true) onclose()
      else content = text // more was typed during the save: the next one goes from here
    } catch (e) {
      onerror(e)
    }
  }
</script>

{#if open}
  <div class="modal-backdrop" onclick={requestClose} role="presentation"></div>
  <div class="modal config-modal" role="dialog" aria-label="Edit config">
    <div class="modal-header">
      <span>Config <span class="path">~/.config/lightjj/config.json</span></span>
      <span class="hint"><kbd class="nav-hint">⌘S</kbd> save · <kbd class="nav-hint">Esc</kbd> cancel</span>
    </div>
    {#if loading}
      <div class="placeholder-text body">Loading…</div>
    {:else}
      <div class="body">
        {#await import('./FileEditor.svelte') then { default: FileEditor }}
          <FileEditor
            bind:this={editorRef}
            {content}
            filePath="config.json"
            changedRanges={[]}
            onsave={save}
            oncancel={onclose}
            lostOn="tab"
          />
        {/await}
      </div>
    {/if}
    {#if parseError}
      <div class="parse-error">{parseError}</div>
    {/if}
    <div class="footer">
      <a class="docs-link" href="https://github.com/chronologos/lightjj/blob/main/docs/CONFIG.md" target="_blank" rel="noreferrer">Field reference ↗</a>
      <div class="actions">
        <button class="btn" onclick={requestClose}>Cancel</button>
        <button class="btn btn-primary" onclick={() => save(editorRef?.getContent() ?? content)}>Save</button>
      </div>
    </div>
  </div>
{/if}

<style>
  .config-modal {
    width: 640px;
    max-height: 70vh;
    top: 12%;
  }
  .body {
    flex: 1;
    min-height: 240px;
    display: flex;
    overflow: hidden;
  }
  .path {
    font-family: var(--font-mono);
    font-size: var(--fs-xs);
    color: var(--overlay0);
    text-transform: none;
    letter-spacing: 0;
    margin-left: 8px;
  }
  .hint {
    font-size: var(--fs-xs);
    color: var(--overlay0);
    text-transform: none;
    letter-spacing: 0;
    font-weight: 400;
  }
  .parse-error {
    padding: 6px 16px;
    background: var(--bg-error);
    color: var(--red);
    font-family: var(--font-mono);
    font-size: var(--fs-sm);
    border-top: 1px solid var(--surface0);
  }
  .footer {
    display: flex;
    justify-content: space-between;
    align-items: center;
    padding: 8px 16px;
    border-top: 1px solid var(--surface0);
  }
  .actions { display: flex; gap: 8px; }
  .docs-link {
    color: var(--subtext0);
    font-size: var(--fs-sm);
    text-decoration: none;
  }
  .docs-link:hover { color: var(--text); text-decoration: underline; }
</style>
