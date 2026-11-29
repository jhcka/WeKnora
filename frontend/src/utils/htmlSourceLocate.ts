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

/** Visible text projection of raw HTML source: tags dropped, common entities
 * decoded. pos[i] is the source code-point offset of the i-th UTF-16 code
 * unit of text, so a match in `text` maps back to a range in the source. */
export function projectVisibleText(source: string): { text: string; pos: number[] } {
  let text = ''
  const pos: number[] = []
  const push = (ch: string, at: number) => {
    text += ch
    for (let k = 0; k < ch.length; k++) pos.push(at)
  }
  let i = 0
  while (i < source.length) {
    const c = source[i]
    if (c === '<') {
      i = tagEnd(source, i)
      continue
    }
    if (c === '&') {
      const semi = source.indexOf(';', i + 1)
      if (semi > i && semi - i <= 10) {
        const name = source.slice(i + 1, semi)
        if (name[0] === '#') {
          const code =
            name[1] === 'x' || name[1] === 'X'
              ? parseInt(name.slice(2), 16)
              : parseInt(name.slice(1), 10)
          if (Number.isFinite(code)) {
            push(String.fromCodePoint(code), i)
            i = semi + 1
            continue
          }
        } else if (name in COMMON_ENTITIES) {
          push(COMMON_ENTITIES[name]!, i)
          i = semi + 1
          continue
        }
      }
      push(c, i)
      i++
      continue
    }
    push(c, i)
    i++
  }
  return { text, pos }
}

/** Source code-point range covering the first quote that uniquely matches
 * the source's visible text, or null when none does. */
export function locateInHtmlSource(
  source: string,
  quotes: string[],
): { start: number; end: number } | null {
  const { text, pos } = projectVisibleText(source)
  for (const quote of quotes) {
    if (!quote) continue
    const hit = findInText(text, quote)
    if (!hit) continue
    const start = pos[hit.start]
    const end = pos[hit.end - 1]
    if (start === undefined || end === undefined) return null
    return { start, end: end + 1 }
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
    const ranges = valid
      .map((l) => rangeForOffsets(code, l.start || 0, l.end || 0))
      .filter((r): r is Range => {
        if (!r) return false
        const { text } = projectVisibleText(r.toString())
        return !!l.quote && !!findInText(text, l.quote)
      })
    if (ranges.length) return ranges
  }
  const hit = locateInHtmlSource(source, quotes)
  if (!hit) return null
  const range = rangeForOffsets(code, hit.start, hit.end)
  return range ? [range] : null
}
