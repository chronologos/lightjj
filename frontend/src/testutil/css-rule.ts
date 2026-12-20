import { readFileSync } from 'node:fs'

/** The declarations of `selector`'s rule in a component's <style>. jsdom applies
 *  no component CSS, so a layout rule can only be checked in the source. */
export function cssRule(file: string, selector: string): string {
  const src = readFileSync(file, 'utf8')
  const m = src.match(new RegExp(`\\n\\s*${selector.replace(/[.*+?^${}()|[\]\\]/g, '\\$&')}\\s*\\{([^}]*)\\}`))
  if (!m) throw new Error(`${selector} not found in ${file}`)
  return m[1]
}
