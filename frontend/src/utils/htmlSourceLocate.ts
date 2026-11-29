import { findInText } from './sourceLocator'
import { rangeForOffsets } from './sourceLocatorDom'
import type { SourceLocator } from './sourceLocator'

const COMMON_ENTITIES: Record<string, string> = {
  amp: '&',
  lt: '<',
  gt: '>',
  quot: '"',
  apos: "'",
  nbsp: '\u00a0',
}

/** Visible text with UTF-16 projection indexes mapped to source code points. */
export function projectVisibleText(source: string): { text: string; pos: number[]; endPos: number[] } {
  let text = '', rune = 0, i = 0, inHead = false
  const pos: number[] = [], endPos: number[] = []
  const push = (value: string, start: number, end: number) => {
    text += value
    for (let k = 0; k < value.length; k++) { pos.push(start); endPos.push(end) }
  }
  const advance = (end: number) => {
    rune += Array.from(source.slice(i, end)).length
    i = end
  }
  while (i < source.length) {
    if (source.startsWith('<!--', i)) {
      const close = source.indexOf('-->', i + 4)
      advance(close < 0 ? source.length : close + 3)
      continue
    }
    if (source[i] === '<' && /^<(?:[a-z/]|!|\?)/i.test(source.slice(i, i + 2))) {
      let end = tagEnd(source, i)
      const tag = /^<(\/?)([a-z][a-z0-9:-]*)(?=[\s/>])/i.exec(source.slice(i, end))
      const name = tag?.[2]?.toLowerCase()
      if (name === 'head') inHead = tag?.[1] !== '/'
      else if (name && tag?.[1] !== '/' && inHead && !['html', 'base', 'basefont', 'bgsound', 'link', 'meta', 'title', 'noscript', 'noframes', 'script', 'style', 'template'].includes(name)) inHead = false
      if (tag?.[1] !== '/' && name && ['script', 'style', 'title'].includes(name)) {
        const close = new RegExp('</\\s*' + name + '\\s*>', 'ig')
        close.lastIndex = end
        end = close.exec(source) ? close.lastIndex : source.length
      }
      advance(end)
      continue
    }
    if (inHead) {
      if (/\s/.test(source[i]!)) { advance(i + 1); continue }
      inHead = false
    }
    if (source[i] === '&') {
      const entity = /^&(#(?:x[0-9a-f]+|[0-9]+)|[a-z]+);/i.exec(source.slice(i))
      if (entity) {
        const name = entity[1]!
        let value = COMMON_ENTITIES[name]
        if (name[0] === '#') {
          const code = /^#x/i.test(name) ? parseInt(name.slice(2), 16) : parseInt(name.slice(1), 10)
          value = String.fromCodePoint(code > 0 && code <= 0x10ffff && !(code >= 0xd800 && code <= 0xdfff) ? code : 0xfffd)
        }
        if (value !== undefined) {
          const end = i + entity[0].length
          push(value, rune, rune + entity[0].length)
          advance(end)
          continue
        }
      }
    }
    const char = String.fromCodePoint(source.codePointAt(i)!)
    push(char, rune, rune + 1)
    advance(i + char.length)
  }
  return { text, pos, endPos }
}

/** Source code-point range covering the first quote that uniquely matches
 * the source's visible text, or null when none does. */
export function locateInHtmlSource(
  source: string,
  quotes: string[],
): { start: number; end: number } | null {
  const { text, pos, endPos } = projectVisibleText(source)
  for (const quote of quotes) {
    if (!quote) continue
    const hit = findInText(text, quote)
    if (!hit) continue
    const start = pos[hit.start]
    const end = endPos[hit.end - 1]
    if (start === undefined || end === undefined) return null
    return { start, end }
  }
  return null
}

function tagEnd(source: string, from: number): number {
  let quote = ''
  for (let j = from + 1; j < source.length; j++) {
    const c = source[j]
    if (quote) {
      if (c === quote) quote = ''
    } else if (c === '"' || c === "'") {
      quote = c
    } else if (c === '>') {
      return j + 1
    }
  }
  return source.length
}

/** DOM ranges over a raw-HTML source preview: stored text locators first
 * (validated against their quote in the visible text), then quote matching
 * over the tag-stripped projection. */
export function locateHtmlSource(
  code: Node,
  quotes: string[],
  locators: SourceLocator[],
): Range[] | null {
  const source = code.textContent || ''
  const valid = (locators || []).filter(
    (l) => l.type === 'text' && !l.partial && (l.end || 0) > (l.start || 0),
  )
  if (valid.length) {
    const projection = projectVisibleText(source)
    const ranges = valid.flatMap((locator) => {
      const start = locator.start || 0, end = locator.end || 0
      if (!locator.quote) return []
      // Validate with full-document visibility; a script's raw text alone
      // would otherwise look like ordinary visible text.
      let visible = ''
      for (let i = 0; i < projection.text.length; i++) {
        if (projection.pos[i]! >= start && projection.endPos[i]! <= end) visible += projection.text[i]
      }
      if (!findInText(visible, locator.quote)) return []
      const range = rangeForOffsets(code, start, end)
      return range ? [range] : []
    })
    if (ranges.length) return ranges
  }
  const hit = locateInHtmlSource(source, quotes)
  if (!hit) return null
  const range = rangeForOffsets(code, hit.start, hit.end)
  return range ? [range] : null
}
