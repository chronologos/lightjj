import { beforeEach, describe, expect, it } from 'vitest'
import { createStrayClickGuard } from './stray-click'

// jsdom lays nothing out: each button is where `place` puts it.
const place = (b: Element, left: number, top: number) => {
  b.getBoundingClientRect = () => (b.isConnected ? new DOMRect(left, top, 50, 24) : new DOMRect())
}

describe('createStrayClickGuard', () => {
  let area: HTMLElement, first: HTMLElement, second: HTMLElement, outside: HTMLElement
  let pressed: string[], clock: number, guard: (e: MouseEvent) => void

  beforeEach(() => {
    document.body.innerHTML = '<button id="outside"></button><div><button id="first"></button><button id="second"><i></i></button></div>'
    area = document.querySelector('div')!
    ;[outside, first, second] = ['outside', 'first', 'second'].map(id => document.getElementById(id)!)
    for (const b of [outside, first]) place(b, 100, 200)
    place(second, 150, 200)
    pressed = []
    clock = 5000
    for (const b of [outside, first, second]) b.addEventListener('click', () => pressed.push(b.id))
    guard = createStrayClickGuard(() => area)
  })

  function click(el: Element, { after = 200, x = 120, y = 210, detail = 1 } = {}) {
    const e = new MouseEvent('click', { bubbles: true, cancelable: true, detail, clientX: x, clientY: y })
    Object.defineProperty(e, 'timeStamp', { value: clock += after })
    // As the window's capture listener: ahead of the button's own.
    const onCapture = (ev: Event) => guard(ev as MouseEvent)
    window.addEventListener('click', onCapture, { capture: true, once: true })
    el.dispatchEvent(e)
    return e.defaultPrevented
  }

  it.each([['at once', 60, 2], ['slowly', 900, 1]])('the first button went, second click %s: dropped, on what is inside a button too', (_name, after, detail) => {
    click(first)
    first.remove()
    expect(click(second.querySelector('i')!, { after, detail })).toBe(true)
    expect(pressed).toEqual(['first'])
  })

  it('the first button moved: dropped', () => {
    click(first)
    place(first, 100, 229)
    expect(click(second)).toBe(true)
    expect(pressed).toEqual(['first'])
  })

  it('a first click outside the area counts, a second one there is left alone', () => {
    click(outside)
    outside.remove()
    expect(click(first)).toBe(true)
    document.body.append(outside)
    click(first, { after: 1000 })
    first.remove()
    expect(click(outside)).toBe(false)
    expect(pressed).toEqual(['outside', 'first', 'outside'])
  })

  it('each dropped click drops the next one too, until a pause of a second', () => {
    click(first)
    first.remove()
    for (let i = 0; i < 4; i++) expect(click(second, { after: 900 })).toBe(true)
    expect(click(second, { after: 1000 })).toBe(false)
    expect(pressed).toEqual(['first', 'second'])
  })

  it.each([
    ['a button beside the first, which stayed', () => {}, { x: 135 }],
    ['the pointer elsewhere', () => first.remove(), { x: 150 }],
    ['the keyboard', () => first.remove(), { detail: 0 }],
    ['a pause', () => first.remove(), { after: 1000 }],
  ])('not dropped: %s', (_name, change, how) => {
    click(first)
    change()
    expect(click(second, how)).toBe(false)
    expect(pressed).toEqual(['first', 'second'])
  })

  it('not dropped: the same button again, wherever it went', () => {
    click(first)
    place(first, 100, 229)
    expect(click(first)).toBe(false)
    expect(pressed).toEqual(['first', 'first'])
  })
})
