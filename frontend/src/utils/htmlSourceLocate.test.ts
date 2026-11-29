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
