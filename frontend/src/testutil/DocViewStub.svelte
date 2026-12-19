<script lang="ts">
  // Stands in for DocView in App.doc-leave.test.ts. The real one places its
  // "💬 Comment" affordance with ProseMirror's coordsAtPos, which needs a
  // layout jsdom doesn't have; here it is a plain button with the same class.
  let { onaddcomment }: { onaddcomment?: (from: number, to: number, x: number, y: number) => void } = $props()
  export function scrollTo(_pos: number) {}
  export function applyReplace(_from: number, _to: number, _text: string) {}
</script>

<div class="doc-view">
  <button class="doc-add-comment" onclick={() => onaddcomment?.(1, 3, 10, 10)}>💬 Comment</button>
</div>
