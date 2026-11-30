import assert from 'node:assert/strict'
import { readFileSync } from 'node:fs'
import { createRequire } from 'node:module'
import { runInNewContext } from 'node:vm'
import test from 'node:test'
import { compileScript, parse } from '@vue/compiler-sfc'
import ts from 'typescript'
import { createRenderer, defineComponent, h, nextTick, reactive } from 'vue'
import { resolveReferenceSource, type ReferenceSourceTarget } from '../utils/referenceSources.ts'

const require = createRequire(import.meta.url)
const { descriptor } = parse(readFileSync(new URL('./ChatReferenceSourceView.vue', import.meta.url), 'utf8'))
const compiled = ts.transpileModule(compileScript(descriptor, {
  id: 'reference-source-test', inlineTemplate: true,
}).content, { compilerOptions: { module: ts.ModuleKind.CommonJS, target: ts.ScriptTarget.ES2022 } }).outputText
const flush = async () => { await new Promise(resolve => setImmediate(resolve)); await nextTick() }
const renderedText = (node: any): string => `${node.text || ''}${node.children.map(renderedText).join('')}`
const citedMarkdown = '| Model | Flagged as AI | Judged human |\n| --- | --- | --- |\n| v2 | 11 / 210 (5%) | 95% |\n\nFlagged less than half as often as the previous release.'
const refs = [{ id: 'chunk-1', knowledge_id: 'manual-doc', knowledge_title: 'Model card', knowledge_source: 'manual', chunk_type: 'text', content: citedMarkdown }]
const target = resolveReferenceSource(refs, { chunkId: 'chunk-1', anchorText: '本次版本被标记的次数不到上一版本的一半。', openSource: true })!

async function fixture(options: { details?: Record<string, unknown>; chunk?: Record<string, unknown>; target?: ReferenceSourceTarget } = {}) {
  const props = reactive({ target: options.target || target, active: true })
  const requests: string[] = [], events: string[] = []
  let preview: any, mounts = 0, triggerLocated: ((res: unknown) => void) | undefined
  const exports: any = {}
  const Preview = defineComponent({
    props: { knowledgeId: String, fileType: String, fileName: String, locate: Object, sourceMode: Boolean, active: Boolean, toolbarTarget: Object, fillHeight: Boolean },
    emits: ['located'],
    setup(p, { emit }) {
      preview = p
      triggerLocated = (res: unknown) => emit('located', res)
      mounts++
      return () => h('preview')
    },
  })
  runInNewContext(compiled, { exports, console, require(name: string) {
    if (name === 'vue') return require('vue')
    if (name === 'vue-i18n') return { useI18n: () => ({ t: (key: string) => key }) }
    if (name === 'vue-router') return { useRouter: () => ({ resolve: () => ({ href: '/knowledge' }) }) }
    // The KB-name lookup rides the shared keyed cache; in the sandbox it
    // resolves instantly so the provenance line renders deterministically.
    if (name === '@/stores/chatResources') return {
      useChatResourcesStore: () => ({ fetchKnowledgeBaseById: async () => ({ name: '测试知识库' }) }),
    }
    if (name === '@/api/knowledge-base/index') return {
      getKnowledgeDetails: async (id: string) => {
        requests.push(`details:${id}`)
        return { data: { type: 'manual', source: 'manual', file_type: 'manual', file_name: 'Model card.md', file_path: '', ...options.details } }
      },
      getChunkByIdOnly: async (id: string) => {
        requests.push(`chunk:${id}`)
        return { data: { knowledge_id: props.target.knowledgeId, chunk_type: 'text', content_revision: 0, content: id === 'chunk-2' ? 'The second cited paragraph.' : citedMarkdown, source_locators: null, ...options.chunk } }
      },
    }
    if (name === '@/components/document-preview.vue') return Preview
    if (name.endsWith('.vue')) return { render: () => null }
    if (name.startsWith('@/utils/')) return require(`../utils/${name.slice('@/utils/'.length)}.ts`)
    throw new Error(`Unexpected import: ${name}`)
  } })
  type Host = { parent?: Host; children: Host[]; text?: string }
  const node = (): Host => ({ children: [] })
  const renderer = createRenderer<Host, Host>({
    createElement: node, createText: (text: string) => ({ ...node(), text }), createComment: node,
    insert(child, parent) { child.parent = parent; parent.children.push(child) },
    remove(child) { const siblings = child.parent?.children; if (siblings) siblings.splice(siblings.indexOf(child), 1) },
    setElementText(el, text) { el.text = text }, setText(el, text) { el.text = text }, patchProp() {}, parentNode: el => el.parent || null, nextSibling: () => null,
  })
  const app = renderer.createApp({ setup: () => () => h(exports.default, { ...props, onUnavailable: () => events.push('unavailable') }) })
  for (const name of ['t-button', 't-icon', 't-loading']) app.component(name, { render: () => null })
  const root = node()
  app.mount(root)
  await flush()
  return { props, requests, events, preview: () => preview, triggerLocated: (res: unknown) => triggerLocated?.(res), mounts: () => mounts, dispose: () => app.unmount(), root }
}

test('manual citation opens Markdown with raw chunk evidence even without source locators', async t => {
  const f = await fixture(); t.after(f.dispose)
  assert.deepEqual(f.events, [])
  const preview = f.preview()
  assert.ok(preview, 'manual entries must not fall back to the reference list')
  assert.equal(preview.knowledgeId, 'manual-doc', 'use the existing authenticated preview endpoint')
  assert.equal(preview.fileType, 'md', 'manual is a storage type, not a preview extension')
  assert.equal(preview.sourceMode, true)
  assert.equal(preview.locate.sourceMarkdown, citedMarkdown)
  assert.equal(preview.locate.sentence, target.anchorText)
  assert.equal(preview.locate.unavailable, false)
  assert.equal(preview.locate.locators.length, 0)
})

test('source header displays the exact imported document identity', async t => {
  const f = await fixture({ target: { ...target, knowledgeId: 'version-id-12345678' } }); t.after(f.dispose)
  assert.match(renderedText(f.root), /12345678/)
})

test('another citation in the same manual document updates location without remounting', async t => {
  const f = await fixture(); t.after(f.dispose)
  const firstToken = f.preview().locate.token
  f.props.target = { ...target, chunkId: 'chunk-2', anchorText: 'The second cited paragraph.' }
  await flush()
  assert.equal(f.mounts(), 1)
  assert.equal(f.requests.filter(r => r.startsWith('details:')).length, 1)
  assert.equal(f.preview().locate.sourceMarkdown, 'The second cited paragraph.')
  assert.ok(f.preview().locate.token > firstToken)
})

test('manual documents without a file name still open as Markdown', async t => {
  const f = await fixture({ details: { file_name: '' } }); t.after(f.dispose)
  assert.equal(f.preview().fileName, 'Model card')
  assert.equal(f.preview().fileType, 'md')
})

for (const chunk of [{ content_revision: 1 }, { knowledge_id: 'another-document' }]) {
  test(`manual citations reject stale or mismatched evidence: ${JSON.stringify(chunk)}`, async t => {
    const f = await fixture({ chunk }); t.after(f.dispose)
    assert.equal(f.preview().locate.unavailable, true)
    assert.equal(f.preview().locate.sourceMarkdown, undefined)
    assert.equal(f.preview().locate.quotes.length, 0)
  })
}

test('manual document cards and summaries open without inventing a passage', async t => {
  for (const options of [{ target: { ...target, chunkId: undefined } }, { chunk: { chunk_type: 'summary' } }]) {
    const f = await fixture(options); t.after(f.dispose)
    assert.ok(f.preview())
    assert.equal(f.preview().locate, null)
  }
})

test('FAQ still falls back to the source list even with manual source metadata', async t => {
  const f = await fixture({ details: { type: 'faq' } }); t.after(f.dispose)
  assert.equal(f.preview(), undefined)
  assert.deepEqual(f.events, ['unavailable'])
})

test('uploaded files keep their original preview format', async t => {
  const f = await fixture({ details: { type: 'file', source: 'upload', file_type: 'pdf', file_name: 'Report.pdf' }, target: { ...target, knowledgeSource: 'upload' } }); t.after(f.dispose)
  assert.equal(f.preview().fileType, 'pdf')
})

function nodeText(root: any): string {
  const walk = (n: any): string => (n.text || '') + (n.children || []).map(walk).join('')
  return walk(root)
}

test('citation header shows the source knowledge base name', async t => {
  // 多库/跨租户检索的溯源: 引用卡头部应显示被引文档所属知识库。
  const kbTarget = { ...target, knowledgeBaseId: 'kb-77' }
  const f = await fixture({ target: kbTarget }); t.after(f.dispose)
  await flush()
  assert.ok(nodeText(f.root).includes('测试知识库'), 'KB name line must render under the title')

  // 无 KB id 的引用(如手工知识)不应渲染空行
  const f2 = await fixture(); t.after(f2.dispose)
  await flush()
  assert.ok(!nodeText(f2.root).includes('测试知识库'), 'no KB id, no provenance line')
})

test('legacy doc and ppt citations mount DocumentPreview through resolveMode and report unsupported status without claiming missing or matched', async t => {
  for (const spec of [
    { fileName: 'control.doc', fileType: 'doc', locator: { type: 'docx', block: 2, mapping: 'exact', source_hash: 'md5-doc', quote: 'Paragraph two quote' } },
    { fileName: 'control.ppt', fileType: 'ppt', locator: { type: 'slide', slide: 2, mapping: 'exact', source_hash: 'md5-ppt', quote: 'Slide two quote' } },
  ]) {
    const legacyTarget: ReferenceSourceTarget = {
      ...target,
      knowledgeId: `kb-${spec.fileType}`,
      knowledgeBaseId: 'kb-1',
      knowledgeSource: 'upload',
      fileName: spec.fileName,
      title: spec.fileName,
      content: spec.locator.quote,
    }
    const f = await fixture({
      target: legacyTarget,
      details: { type: 'file', source: 'upload', file_type: spec.fileType, file_name: spec.fileName, file_hash: spec.locator.source_hash },
      chunk: { knowledge_id: legacyTarget.knowledgeId, content: spec.locator.quote, source_locators: [spec.locator] },
    })
    t.after(f.dispose)
    assert.deepEqual(f.events, [], `${spec.fileType} citation must mount fallback instead of emitting unavailable`)
    const preview = f.preview()
    assert.ok(preview, `${spec.fileType} must mount DocumentPreview`)
    assert.equal(preview.knowledgeId, legacyTarget.knowledgeId)
    assert.equal(preview.fileName, spec.fileName)
    assert.equal(preview.fileType, spec.fileType)
    assert.equal(preview.locate.unavailable, false)
    assert.deepEqual(preview.locate.locators, [spec.locator])

    f.triggerLocated({ found: false, precise: false, reason: 'legacy-office-unsupported' })
    await flush()
    const rendered = nodeText(f.root)
    assert.ok(rendered.includes('preview.legacyOfficeStatus'), `expected legacyOfficeStatus in ${rendered}`)
    assert.ok(!rendered.includes('chat.referenceSourceNotFound'), 'must not claim quote missing in original')
    assert.ok(!rendered.includes('chat.referenceSourceExact'), 'must not claim exact match')
  }
})

test('invalidated legacy doc citation stays unavailable and stale even when child reports legacy-office-unsupported', async t => {
  const legacyTarget: ReferenceSourceTarget = {
    ...target,
    knowledgeId: 'kb-doc-stale',
    knowledgeBaseId: 'kb-1',
    knowledgeSource: 'upload',
    fileName: 'control.doc',
    title: 'control.doc',
    content: 'Old quote',
  }
  for (const caseOpts of [
    {
      name: 'source_hash mismatch',
      details: { type: 'file', source: 'upload', file_type: 'doc', file_name: 'control.doc', file_hash: 'new-md5' },
      chunk: { knowledge_id: 'kb-doc-stale', content_revision: 0, content: 'Old quote', source_locators: [{ type: 'docx', block: 2, mapping: 'exact', source_hash: 'old-md5', quote: 'Old quote' }] },
    },
    {
      name: 'edited chunk without locators',
      details: { type: 'file', source: 'upload', file_type: 'doc', file_name: 'control.doc', file_hash: 'same-md5' },
      chunk: { knowledge_id: 'kb-doc-stale', content_revision: 1, content: 'Edited text', source_locators: [] },
    },
  ]) {
    const f = await fixture({ target: legacyTarget, ...caseOpts })
    t.after(f.dispose)
    const preview = f.preview()
    assert.ok(preview, `${caseOpts.name}: should mount preview`)
    assert.equal(preview.locate.unavailable, true, `${caseOpts.name}: locate must remain unavailable`)
    assert.equal(preview.locate.locators.length, 0)
    assert.equal(preview.locate.quotes.length, 0)
    f.triggerLocated({ found: false, precise: false, reason: 'unavailable' })
    await flush()
    const rendered = nodeText(f.root)
    assert.ok(rendered.includes('chat.referenceSourceStale'), `${caseOpts.name}: must stay stale`)
    assert.ok(!rendered.includes('preview.legacyOfficeStatus'))
  }
})

test('generic unsupported reason from non-OLE .ppt renders generic unsupported copy without claiming missing, matched, or legacy binary', async t => {
  const pptTarget: ReferenceSourceTarget = {
    ...target,
    knowledgeId: 'review-ppt',
    knowledgeBaseId: 'kb-1',
    knowledgeSource: 'upload',
    fileName: 'actually-zip.ppt',
    title: 'actually-zip.ppt',
    content: 'Present quote',
  }
  const f = await fixture({
    target: pptTarget,
    details: { type: 'file', source: 'upload', file_type: 'ppt', file_name: 'actually-zip.ppt' },
    chunk: { knowledge_id: 'review-ppt', content: 'Present quote', source_locators: [] },
  })
  t.after(f.dispose)
  assert.ok(f.preview(), 'declared .ppt must mount DocumentPreview')
  f.triggerLocated({ found: false, precise: false, reason: 'unsupported' })
  await flush()

  const rendered = nodeText(f.root)
  assert.ok(rendered.includes('preview.unsupported'), `expected generic preview.unsupported in: ${rendered}`)
  assert.ok(!rendered.includes('chat.referenceSourceNotFound'), `must not claim quote missing in: ${rendered}`)
  assert.ok(!rendered.includes('preview.legacyOfficeStatus'), `must not claim legacy binary without OLE proof in: ${rendered}`)
  assert.ok(!rendered.includes('chat.referenceSourceExact'), `must not claim exact match in: ${rendered}`)

  // Unavailable/stale priority still wins even if child emits unsupported.
  const staleF = await fixture({
    target: pptTarget,
    details: { type: 'file', source: 'upload', file_type: 'ppt', file_name: 'actually-zip.ppt', file_hash: 'new-hash' },
    chunk: { knowledge_id: 'review-ppt', content: 'Present quote', source_locators: [{ type: 'slide', slide: 1, source_hash: 'old-hash', quote: 'Present quote' }] },
  })
  t.after(staleF.dispose)
  staleF.triggerLocated({ found: false, precise: false, reason: 'unsupported' })
  await flush()
  assert.ok(nodeText(staleF.root).includes('chat.referenceSourceStale'))
})

test('parent resolveMode admits generic octet-stream metadata for all four Word/PPT extensions and keeps specific xls', async t => {
  for (const fileName of ['contract.doc', 'contract.docx', 'deck.ppt', 'deck.pptx']) {
    const genericTarget: ReferenceSourceTarget = {
      ...target,
      knowledgeId: `kb-generic-${fileName}`,
      knowledgeBaseId: 'kb-1',
      knowledgeSource: 'upload',
      fileName,
      title: fileName,
      content: 'Cited passage',
    }
    const f = await fixture({
      target: genericTarget,
      details: { type: 'file', source: 'upload', file_type: 'application/octet-stream', file_name: fileName },
      chunk: { knowledge_id: genericTarget.knowledgeId, content: 'Cited passage', source_locators: [] },
    })
    t.after(f.dispose)
    assert.deepEqual(f.events, [], `${fileName} with application/octet-stream must not emit unavailable`)
    assert.ok(f.preview(), `${fileName} with application/octet-stream must mount DocumentPreview`)
  }

  // Specific Excel MIME with conflicting Word display name still mounts preview with Excel type.
  const xlsTarget: ReferenceSourceTarget = {
    ...target,
    knowledgeId: 'kb-xls-conflict',
    knowledgeBaseId: 'kb-1',
    knowledgeSource: 'upload',
    fileName: 'report.docx',
    title: 'report.docx',
  }
  const fXls = await fixture({
    target: xlsTarget,
    details: { type: 'file', source: 'upload', file_type: 'application/vnd.ms-excel', file_name: 'report.docx' },
    chunk: { knowledge_id: 'kb-xls-conflict', content: 'Row 1', source_locators: [] },
  })
  t.after(fXls.dispose)
  assert.ok(fXls.preview(), 'specific Excel MIME must mount preview even with .docx filename')
  assert.equal(fXls.preview().fileType, 'application/vnd.ms-excel')
})
