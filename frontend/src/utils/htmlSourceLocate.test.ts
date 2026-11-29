import test from 'node:test'
import assert from 'node:assert/strict'

import { locateInHtmlSource, projectVisibleText } from './htmlSourceLocate.ts'

test('projectVisibleText strips tags and decodes entities with position map', () => {
  const src = '<p>甲 &amp; 乙</p><table><td>丙</td></table>'
  const { text, pos } = projectVisibleText(src)
  assert.equal(text, '甲 & 乙丙')
  assert.equal(src[pos[0]], '甲')
  const amp = text.indexOf('&')
  assert.equal(src.slice(pos[amp], pos[amp] + 5), '&amp;')
  assert.equal(src[pos[text.length - 1]], '丙')
})

test('locateInHtmlSource finds a table row quote across tags', () => {
  const src = '<table><tr><td>重要数据</td><td>安全评估</td></tr></table>'
  const hit = locateInHtmlSource(src, ['重要数据 安全评估'])
  assert.ok(hit)
  assert.equal(src.slice(hit.start, hit.end).replace(/<[^>]*>/g, ''), '重要数据安全评估')
})

test('locateInHtmlSource falls back to the next quote', () => {
  const src = '<p>甲</p><p>乙丙</p><p>丁</p>'
  const hit = locateInHtmlSource(src, ['不存在', '乙丙'])
  assert.ok(hit)
  assert.equal(src.slice(hit.start, hit.end).replace(/<[^>]*>/g, ''), '乙丙')
})

test('stored HTML locators validate their own quote without throwing', async () => {
  const { locateHtmlSource } = await import('./htmlSourceLocate.ts')
  ;(globalThis as any).NodeFilter ??= { SHOW_TEXT: 4 }
  const source = '<p>正文</p>'
  const node = { nodeValue: source, parentElement: null }
  const code = {
    textContent: source,
    ownerDocument: {
      createTreeWalker: () => { let done = false; return { nextNode: () => done ? null : (done = true, node) } },
      createRange: () => {
        let start = 0, end = 0
        return { setStart: (_: unknown, n: number) => { start = n }, setEnd: (_: unknown, n: number) => { end = n },
          toString: () => source.slice(start, end) }
      },
    },
  }
  const ranges = locateHtmlSource(code as unknown as Node, [], [{ type: 'text', start: 3, end: 5, quote: '正文' }])
  assert.equal(ranges?.[0]?.toString(), '正文')
})

test('HTML projection ignores hidden text and comments', () => {
  const src = '<HEAD><title>正文</title></HEAD><!--正文--><SCRIPT>正文</SCRIPT><style>正文</style><p>正文</p>'
  const hit = locateInHtmlSource(src, ['正文'])
  assert.equal(hit?.start, Array.from(src.slice(0, src.lastIndexOf('正文'))).length)
})

test('HTML quote offsets use code points and include complete entities', () => {
  const src = '<p>😀开头</p><p>正文 &#x4e59;</p>'
  const hit = locateInHtmlSource(src, ['正文 乙'])
  assert.ok(hit)
  assert.equal(Array.from(src).slice(hit.start, hit.end).join(''), '正文 &#x4e59;')
})

test('invalid numeric HTML entities do not throw', () => {
  assert.doesNotThrow(() => projectVisibleText('<p>&#x110000;</p>'))
})

test('HTML with omitted head close and literal comparison text remains locatable', () => {
  for (const src of [
    '<html><head><title>标题</title><body><p>可见正文</p></body></html>',
    '<p>甲 < 乙，丙 > 丁。</p>',
  ]) {
    const quote = src.includes('可见正文') ? '可见正文' : '甲 < 乙，丙 > 丁'
    assert.ok(locateInHtmlSource(src, [quote]))
  }
})

test('stored locator inside script is rejected even when its quote occurs in body', async () => {
  const { locateHtmlSource } = await import('./htmlSourceLocate.ts')
  ;(globalThis as any).NodeFilter ??= { SHOW_TEXT: 4 }
  const source = '<script>可见正文</script><p>可见正文</p>'
  const node = { nodeValue: source, parentElement: null }
  const code = { textContent: source, ownerDocument: {
    createTreeWalker: () => { let done = false; return { nextNode: () => done ? null : (done = true, node) } },
    createRange: () => { let start = 0, end = 0; return {
      setStart: (_: unknown, n: number) => { start = n }, setEnd: (_: unknown, n: number) => { end = n },
      toString: () => source.slice(start, end),
    } },
  } }
  assert.equal(locateHtmlSource(code as unknown as Node, [], [{ type: 'text', start: 8, end: 12, quote: '可见正文' }]), null)
})
