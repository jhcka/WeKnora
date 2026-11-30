import assert from 'node:assert/strict'
import { readFileSync } from 'node:fs'
import { createRequire } from 'node:module'
import { fileURLToPath } from 'node:url'
import { runInNewContext } from 'node:vm'
import test from 'node:test'
import { compileScript, compileTemplate, parse } from '@vue/compiler-sfc'
import ts from 'typescript'
import { createRenderer, defineComponent, h, nextTick, reactive, ref } from 'vue'
import * as XLSX from 'xlsx'
import * as filePreview from '../utils/filePreview'
import * as sourceLocator from '../utils/sourceLocator'

const require = createRequire(import.meta.url)
const sfcFilename = fileURLToPath(new URL('./document-preview.vue', import.meta.url))
const { descriptor } = parse(readFileSync(sfcFilename, 'utf8'), { filename: sfcFilename })
const compiledScript = compileScript(descriptor, {
  id: 'preview-legacy-office-test',
}).content
  .replace('__expose();', '')
  .replace('return __returned__', '__expose(__returned__); return __returned__')
const compiledTemplate = compileTemplate({
  source: descriptor.template!.content,
  filename: sfcFilename,
  id: 'preview-legacy-office-test',
  compilerOptions: {
    bindingMetadata: compileScript(descriptor, { id: 'preview-legacy-office-test' }).bindings,
  },
})
assert.deepEqual(compiledTemplate.errors, [])
const compiled = ts.transpileModule(compiledScript, {
  compilerOptions: { module: ts.ModuleKind.CommonJS, target: ts.ScriptTarget.ES2022 },
}).outputText
const compiledRender = ts.transpileModule(compiledTemplate.code, {
  compilerOptions: { module: ts.ModuleKind.CommonJS, target: ts.ScriptTarget.ES2022 },
}).outputText

const fixturePath = new URL('../../../internal/sourceloc/testdata/office_python312.json', import.meta.url)
const officeFixture = JSON.parse(readFileSync(fixturePath, 'utf8')) as {
  originals: Record<string, { input_base64: string; sha256: string; md5: string }>
  records: Array<{
    original_file: string
    upload_type: string
    parser_engine: string
    content: string
    source_blocks: Array<{ start: number; end: number; locator: Record<string, any> }>
  }>
}

function originalBytes(name: string): Uint8Array {
  const entry = officeFixture.originals[name]
  assert.ok(entry, `missing original ${name}`)
  return new Uint8Array(Buffer.from(entry.input_base64, 'base64'))
}

function recordQuote(originalFile: string, uploadType: string, blockOrSlide: number): string {
  const rec = officeFixture.records.find(r => r.original_file === originalFile && r.upload_type === uploadType)
  assert.ok(rec, `missing record for ${originalFile} / ${uploadType}`)
  const blk = rec.source_blocks.find(b => (b.locator.block ?? b.locator.slide) === blockOrSlide)
  assert.ok(blk, `missing block/slide ${blockOrSlide} for ${originalFile}`)
  return rec.content.slice(blk.start, blk.end)
}

type HostNode = {
  tag?: string
  props: Record<string, any>
  parent?: HostNode
  children: HostNode[]
  text?: string
}

function nodeText(root: HostNode): string {
  const parts: string[] = []
  const walk = (n: HostNode) => {
    if (n.text) parts.push(n.text)
    for (const child of n.children) walk(child)
  }
  walk(root)
  return parts.join('\n')
}

const flush = async () => {
  await new Promise(resolve => setImmediate(resolve))
  await nextTick()
  await new Promise(resolve => setImmediate(resolve))
  await nextTick()
}

function mountPreview(options: {
  initialProps: Record<string, any>
  fetchPreview?: (id: string) => Promise<Blob>
}) {
  const docxCalls: Blob[] = []
  const pptxPrepCalls: ArrayBuffer[] = []
  const pptxMountCount = { value: 0 }
  const previewApiCalls: string[] = []
  const locatedEvents: Array<Record<string, any>> = []

  const PptxStub = defineComponent({
    props: ['src'],
    setup() {
      pptxMountCount.value += 1
      return () => h('div', { class: 'pptx-stub' })
    },
  })

  const exports: any = {}
  runInNewContext(compiled, {
    exports,
    Blob,
    Uint8Array,
    ArrayBuffer,
    DataView,
    TextDecoder,
    TextEncoder,
    URL: {
      createObjectURL: () => 'blob:test-url',
      revokeObjectURL: () => {},
    },
    console: { ...console, error: () => {}, warn: () => {} },
    document: {
      addEventListener() {},
      removeEventListener() {},
      activeElement: {},
      body: { style: { overflow: '' } },
      fullscreenElement: null,
    },
    window: { addEventListener() {}, removeEventListener() {} },
    require(name: string) {
      if (name === 'vue') return require('vue')
      if (name === 'xlsx') return XLSX
      if (name === 'highlight.js') return { default: { getLanguage: () => false, highlightAuto: (t: string) => ({ value: t }) } }
      if (name.endsWith('.css')) return {}
      if (name === 'vue-i18n') {
        return {
          useI18n: () => ({
            t: (key: string, params?: Record<string, unknown>) =>
              params ? `${key}:${JSON.stringify(params)}` : key,
          }),
        }
      }
      if (name === '@/utils/filePreview') return filePreview
      if (name === '@/utils/sourceLocator') return sourceLocator
      if (name === '@/utils/security') {
        return {
          sanitizeHTML: (html: string) => html,
          sanitizeMarkdownHTML: (html: string) => html,
          hydrateProtectedFileImages: async () => {},
        }
      }
      if (name === '@/api/knowledge-base/index') {
        return {
          getKnowledgeDetails: async () => ({ data: {} }),
          listKnowledgeFiles: async () => ({ data: [], total: 0 }),
          previewKnowledgeFile: async (id: string) => {
            previewApiCalls.push(id)
            if (options.fetchPreview) return options.fetchPreview(id)
            throw new Error(`No fetchPreview stub for ${id}`)
          },
        }
      }
      if (name === 'docx-preview') {
        return {
          renderAsync: async (blob: Blob) => {
            docxCalls.push(blob)
          },
        }
      }
      if (name === '@vue-office/pptx') return PptxStub
      if (name === '@/utils/pptxPreview') {
        return {
          preparePptxPreview: async (buf: ArrayBuffer) => {
            pptxPrepCalls.push(buf)
            return { data: buf, slideCount: 2 }
          },
          isCompletePptxRender: () => true,
        }
      }
      if (name === '@/utils/sourceImage') return { indexEmbeddedSourceImages: async () => {} }
      if (name === '@/utils/sourceLocatorDom') {
        return {
          buildTextIndex: () => ({ text: '', nodes: [] }),
          findTextRange: () => null,
          highlightElements: () => () => {},
          highlightRanges: () => () => {},
          rangeForOffsets: () => null,
          scrollRectIntoContainer: () => {},
        }
      }
      if (name.startsWith('@/utils/')) return {}
      if (name.startsWith('./') || name.startsWith('@/components/')) return { render: () => null }
      if (name.startsWith('@/api/')) return {}
      return {}
    },
  })

  const renderExports: any = {}
  runInNewContext(compiledRender, {
    exports: renderExports,
    require(name: string) {
      if (name === 'vue') return require('vue')
      throw new Error(`Unexpected render import: ${name}`)
    },
  })

  const Component = exports.default
  Component.render = renderExports.render
  const node = (tag?: string): HostNode => ({ tag, props: {}, children: [] })
  const root = node('root')
  const renderer = createRenderer<HostNode, HostNode>({
    createElement: (tag) => node(tag),
    createText: (text) => ({ ...node('#text'), text }),
    createComment: (text) => ({ ...node('#comment'), text }),
    insert(child, parent, anchor) {
      child.parent = parent
      if (anchor) {
        const idx = parent.children.indexOf(anchor)
        if (idx >= 0) {
          parent.children.splice(idx, 0, child)
          return
        }
      }
      parent.children.push(child)
    },
    remove(child) {
      const siblings = child.parent?.children
      if (siblings) {
        const idx = siblings.indexOf(child)
        if (idx >= 0) siblings.splice(idx, 1)
      }
    },
    setElementText(el, text) { el.text = text },
    setText(el, text) { el.text = text },
    patchProp(el, key, _prev, next) { el.props[key] = next },
    parentNode: (el) => el.parent || null,
    nextSibling: (el) => {
      const siblings = el.parent?.children
      if (!siblings) return null
      const idx = siblings.indexOf(el)
      return idx >= 0 && idx + 1 < siblings.length ? siblings[idx + 1]! : null
    },
    querySelector: () => root,
  })

  const stateProps = reactive({ active: true, ...options.initialProps })
  const vmRef = ref<any>()
  const app = renderer.createApp({
    setup: () => () => h(Component, {
      ...stateProps,
      ref: vmRef,
      onLocated: (res: Record<string, any>) => locatedEvents.push(res),
    }),
  })
  app.config.globalProperties.$t = (key: string, params?: Record<string, unknown>) =>
    params ? `${key}:${JSON.stringify(params)}` : key
  for (const tag of ['t-icon', 't-button', 't-loading']) {
    app.component(tag, { render: () => null })
  }
  app.mount(root)

  return {
    vm: vmRef,
    props: stateProps,
    root,
    docxCalls,
    pptxPrepCalls,
    pptxMountCount,
    previewApiCalls,
    locatedEvents,
    text: () => nodeText(root),
    dispose: () => app.unmount(),
  }
}

test('mislabeled OLE2 .docx never reaches docx-preview and renders legacy fallback with quote and block metadata', async t => {
  const bytes = originalBytes('control.doc')
  const quote = recordQuote('control.doc', 'docx', 2)
  const m = mountPreview({
    initialProps: {
      sourceBlob: new Blob([bytes]),
      fileName: 'mislabeled.docx',
      fileType: 'docx',
      locate: {
        token: 1,
        locators: [{ type: 'docx', block: 2, mapping: 'exact', quote }],
        quotes: [quote],
      },
    },
  })
  t.after(m.dispose)
  await flush()

  assert.equal(m.docxCalls.length, 0, 'real OLE2 bytes must never be sent to docx-preview')
  assert.equal(m.vm.value.previewType, 'unsupported')
  assert.equal(m.vm.value.unsupportedReason, 'legacy-office')
  const text = m.text()
  assert.ok(text.includes('preview.legacyOfficeUnsupported'), `missing legacy title in: ${text}`)
  assert.ok(text.includes('preview.legacyOfficeDownloadHint'), `missing download hint in: ${text}`)
  assert.ok(text.includes('preview.legacyOfficeBlock:{"block":2}'), `missing block position in: ${text}`)
  assert.ok(text.includes(quote), `missing quote in: ${text}`)
  assert.deepEqual({ ...m.locatedEvents.at(-1) }, {
    found: false,
    precise: false,
    reason: 'legacy-office-unsupported',
  })
})

test('mislabeled OLE2 .pptx with pptx type or octet-stream MIME never mounts vue-office/pptx and renders slide fallback', async t => {
  const bytes = originalBytes('control.ppt')
  const quote = recordQuote('control.ppt', 'pptx', 2)
  for (const fileType of ['pptx', 'application/octet-stream']) {
    const m = mountPreview({
      initialProps: {
        sourceBlob: new Blob([bytes], { type: fileType === 'pptx' ? '' : fileType }),
        fileName: 'mislabeled.pptx',
        fileType,
        locate: {
          token: 1,
          locators: [{ type: 'slide', slide: 2, mapping: 'exact', quote }],
          quotes: [quote],
        },
      },
    })
    t.after(m.dispose)
    await flush()

    assert.equal(m.pptxPrepCalls.length, 0, `${fileType}: real OLE2 bytes must never enter preparePptxPreview`)
    assert.equal(m.pptxMountCount.value, 0, `${fileType}: real OLE2 bytes must never mount vue-office/pptx`)
    assert.equal(m.vm.value.previewType, 'unsupported')
    assert.equal(m.vm.value.unsupportedReason, 'legacy-office')
    const text = m.text()
    assert.ok(text.includes('preview.legacyOfficeUnsupported'))
    assert.ok(text.includes('preview.legacyOfficeDownloadHint'))
    assert.ok(text.includes('preview.legacyOfficeSlide:{"slide":2}'))
    assert.ok(text.includes(quote))
    assert.deepEqual({ ...m.locatedEvents.at(-1) }, {
      found: false,
      precise: false,
      reason: 'legacy-office-unsupported',
    })
  }
})

test('declared .doc and .ppt fetch original knowledgeId without conversion and render readonly fallback', async t => {
  const docBytes = originalBytes('control.doc')
  const quote = recordQuote('control.doc', 'doc', 3)
  const originalBlob = new Blob([docBytes])
  const m = mountPreview({
    initialProps: {
      knowledgeId: 'know-doc-1',
      fileName: 'contract.doc',
      fileType: 'doc',
      locate: {
        token: 1,
        locators: [{ type: 'docx', block: 3, mapping: 'exact', quote }],
        quotes: [quote],
      },
    },
    fetchPreview: async () => originalBlob,
  })
  t.after(m.dispose)
  await flush()

  assert.deepEqual(m.previewApiCalls, ['know-doc-1'])
  assert.equal(originalBlob.size, docBytes.byteLength, 'header inspection must not alter original blob')
  assert.equal(m.vm.value.previewType, 'unsupported')
  assert.equal(m.vm.value.unsupportedReason, 'legacy-office')
  assert.ok(m.text().includes('preview.legacyOfficeBlock:{"block":3}'))
  assert.ok(m.text().includes(quote))
  assert.equal(m.locatedEvents.at(-1)?.found, false)
  assert.equal(m.locatedEvents.at(-1)?.precise, false)
})

test('truncated OLE magic and OOXML-mislabeled-as-ppt stay generic unsupported without claiming legacy-office or OOXML', async t => {
  const truncated = Uint8Array.from([0xD0, 0xCF, 0x11, 0xE0])
  const mTrunc = mountPreview({
    initialProps: {
      sourceBlob: new Blob([truncated]),
      fileName: 'truncated.doc',
      fileType: 'doc',
    },
  })
  t.after(mTrunc.dispose)
  await flush()
  assert.equal(mTrunc.vm.value.previewType, 'unsupported')
  assert.equal(mTrunc.vm.value.unsupportedReason, '')
  assert.ok(mTrunc.text().includes('preview.unsupported'))
  assert.ok(!mTrunc.text().includes('preview.legacyOfficeUnsupported'))

  const pptxBytes = originalBytes('control.pptx')
  const mFakePpt = mountPreview({
    initialProps: {
      sourceBlob: new Blob([pptxBytes]),
      fileName: 'actually-zip.ppt',
      fileType: 'ppt',
      locate: {
        token: 1,
        locators: [{ type: 'slide', slide: 2, mapping: 'exact', quote: 'Slide two quote' }],
        quotes: ['Slide two quote'],
      },
    },
  })
  t.after(mFakePpt.dispose)
  await flush()
  assert.equal(mFakePpt.pptxPrepCalls.length, 0)
  assert.equal(mFakePpt.vm.value.previewType, 'unsupported')
  assert.equal(mFakePpt.vm.value.unsupportedReason, '')
  assert.ok(mFakePpt.text().includes('preview.unsupported'))
  assert.ok(!mFakePpt.text().includes('preview.legacyOfficeUnsupported'))
  assert.deepEqual({ ...mFakePpt.locatedEvents.at(-1) }, {
    found: false,
    precise: false,
    reason: 'unsupported',
  })
})

test('authentic native .docx and .pptx still reach native renderers', async t => {
  const docxBytes = originalBytes('control.docx')
  const mDocx = mountPreview({
    initialProps: {
      sourceBlob: new Blob([docxBytes]),
      fileName: 'control.docx',
      fileType: 'docx',
    },
  })
  t.after(mDocx.dispose)
  await flush()
  assert.equal(mDocx.vm.value.previewType, 'docx')
  assert.equal(mDocx.docxCalls.length, 1)
  assert.equal(mDocx.docxCalls[0]!.size, docxBytes.byteLength)

  const pptxBytes = originalBytes('control.pptx')
  const mPptx = mountPreview({
    initialProps: {
      sourceBlob: new Blob([pptxBytes]),
      fileName: 'control.pptx',
      fileType: 'pptx',
    },
  })
  t.after(mPptx.dispose)
  await flush()
  assert.equal(mPptx.vm.value.previewType, 'pptx')
  assert.equal(mPptx.pptxPrepCalls.length, 1)
  assert.equal(mPptx.pptxMountCount.value, 1)
})

test('OLE2 .xls spreadsheet still renders natively via SheetJS and is not blocked by Word/PPT fallback', async t => {
  const wb = XLSX.utils.book_new()
  XLSX.utils.book_append_sheet(wb, XLSX.utils.aoa_to_sheet([['Metric', 'Value'], ['OLE-XLS', '42']]), 'Sheet1')
  const xlsBytes = new Uint8Array(XLSX.write(wb, { type: 'buffer', bookType: 'xls' }))
  assert.equal(filePreview.hasOle2Signature(xlsBytes), true, 'sanity: BIFF8 xls starts with OLE2 magic')

  const m = mountPreview({
    initialProps: {
      sourceBlob: new Blob([xlsBytes]),
      fileName: 'legacy.xls',
      fileType: 'xls',
    },
  })
  t.after(m.dispose)
  await flush()

  assert.equal(m.vm.value.previewType, 'excel')
  assert.equal(m.vm.value.unsupportedReason, '')
  assert.ok(m.vm.value.excelHtml.includes('OLE-XLS'))
  assert.ok(m.vm.value.excelHtml.includes('42'))

  // Specific xls / Excel MIME must win over misleading .docx display filename even for BIFF8 OLE bytes.
  const wbConflict = XLSX.utils.book_new()
  XLSX.utils.book_append_sheet(wbConflict, XLSX.utils.aoa_to_sheet([['Metric', 'Value'], ['REAL_EXCEL', '42']]), 'Sheet1')
  const conflictBytes = new Uint8Array(XLSX.write(wbConflict, { type: 'buffer', bookType: 'xls' }))
  assert.equal(filePreview.hasOle2Signature(conflictBytes), true)
  for (const fileType of ['xls', 'application/vnd.ms-excel']) {
    const mConflict = mountPreview({
      initialProps: {
        sourceBlob: new Blob([conflictBytes]),
        fileName: 'report.docx',
        fileType,
      },
    })
    t.after(mConflict.dispose)
    await flush()
    assert.equal(mConflict.docxCalls.length, 0, `${fileType}: xls must never hit docx-preview`)
    assert.equal(mConflict.vm.value.previewType, 'excel', `${fileType}: specific xls must render as excel despite .docx display name`)
    assert.equal(mConflict.vm.value.unsupportedReason, '')
    assert.ok(mConflict.vm.value.excelHtml.includes('REAL_EXCEL'))
  }
})

test('generic octet-stream metadata falls back consistently across all four Word/PPT extensions by inspecting actual bytes', async t => {
  const docOle = originalBytes('control.doc')
  const pptOle = originalBytes('control.ppt')
  const docxZip = originalBytes('control.docx')
  const pptxZip = originalBytes('control.pptx')

  for (const spec of [
    { fileName: 'contract.doc', bytes: docOle, expectType: 'unsupported', expectReason: 'legacy-office', expectDocx: 0, expectPptx: 0 },
    { fileName: 'fake.docx', bytes: docOle, expectType: 'unsupported', expectReason: 'legacy-office', expectDocx: 0, expectPptx: 0 },
    { fileName: 'real.docx', bytes: docxZip, expectType: 'docx', expectReason: '', expectDocx: 1, expectPptx: 0 },
    { fileName: 'deck.ppt', bytes: pptOle, expectType: 'unsupported', expectReason: 'legacy-office', expectDocx: 0, expectPptx: 0 },
    { fileName: 'real.pptx', bytes: pptxZip, expectType: 'pptx', expectReason: '', expectDocx: 0, expectPptx: 1 },
  ]) {
    const m = mountPreview({
      initialProps: {
        sourceBlob: new Blob([spec.bytes], { type: 'application/octet-stream' }),
        fileName: spec.fileName,
        fileType: 'application/octet-stream',
      },
    })
    t.after(m.dispose)
    await flush()
    assert.equal(m.vm.value.previewType, spec.expectType, spec.fileName)
    assert.equal(m.vm.value.unsupportedReason, spec.expectReason, spec.fileName)
    assert.equal(m.docxCalls.length, spec.expectDocx, spec.fileName)
    assert.equal(m.pptxPrepCalls.length, spec.expectPptx, spec.fileName)
  }
})

test('unavailable/stale locate hides invalidated positions and quotes and emits unavailable', async t => {
  const bytes = originalBytes('control.doc')
  const m = mountPreview({
    initialProps: {
      sourceBlob: new Blob([bytes]),
      fileName: 'stale.doc',
      fileType: 'doc',
      locate: {
        token: 1,
        unavailable: true,
        locators: [{ type: 'docx', block: 2, mapping: 'exact', quote: 'INVALIDATED_SECRET_QUOTE' }],
        quotes: ['INVALIDATED_SECRET_QUOTE'],
        scope: 'INVALIDATED_SECRET_QUOTE',
      },
    },
  })
  t.after(m.dispose)
  await flush()

  const text = m.text()
  assert.ok(text.includes('preview.legacyOfficeStale'))
  assert.ok(!text.includes('INVALIDATED_SECRET_QUOTE'), 'stale source quote must not be shown')
  assert.ok(!text.includes('preview.legacyOfficeBlock'), 'stale source block position must not be shown')
  assert.deepEqual({ ...m.locatedEvents.at(-1) }, {
    found: false,
    precise: false,
    reason: 'unavailable',
  })
})

test('quote text escapes HTML markup via Vue text interpolation without v-html', async t => {
  const bytes = originalBytes('control.doc')
  const xssQuote = '<img src=x onerror=alert(1)>'
  const m = mountPreview({
    initialProps: {
      sourceBlob: new Blob([bytes]),
      fileName: 'xss.doc',
      fileType: 'doc',
      locate: {
        token: 1,
        locators: [{ type: 'docx', block: 1, mapping: 'exact', quote: xssQuote }],
        quotes: [xssQuote],
      },
    },
  })
  t.after(m.dispose)
  await flush()

  assert.ok(m.text().includes(xssQuote), 'raw quote text must render as escaped text node, not parsed HTML')
})

test('switching OLE <-> OOXML with same filename resets state and stale async fetches cannot overwrite newer document', async t => {
  const oleBytes = originalBytes('control.doc')
  const ooxmlBytes = originalBytes('control.docx')
  const resolvers: Record<string, (blob: Blob) => void> = {}

  const m = mountPreview({
    initialProps: {
      knowledgeId: 'k-ole',
      fileName: 'shared-name.docx',
      fileType: 'docx',
    },
    fetchPreview: (id) => new Promise<Blob>((resolve) => { resolvers[id] = resolve }),
  })
  t.after(m.dispose)
  await nextTick()

  // Switch to OOXML before k-ole finishes loading.
  m.props.knowledgeId = 'k-ooxml'
  await nextTick()

  // Resolve newer k-ooxml first, then stale k-ole later.
  resolvers['k-ooxml']!(new Blob([ooxmlBytes]))
  await flush()
  assert.equal(m.vm.value.previewType, 'docx')
  assert.equal(m.vm.value.unsupportedReason, '')
  assert.equal(m.docxCalls.length, 1)

  resolvers['k-ole']!(new Blob([oleBytes]))
  await flush()
  assert.equal(m.vm.value.previewType, 'docx', 'stale OLE fetch must not overwrite active OOXML preview')
  assert.equal(m.vm.value.unsupportedReason, '')

  // Now switch cleanly from OOXML -> OLE with the same filename via a new knowledgeId.
  m.props.knowledgeId = 'k-ole-2'
  await nextTick()
  resolvers['k-ole-2']!(new Blob([oleBytes]))
  await flush()
  assert.equal(m.vm.value.previewType, 'unsupported')
  assert.equal(m.vm.value.unsupportedReason, 'legacy-office')
  assert.equal(m.docxCalls.length, 1, 'second OLE load must not call docx-preview')
})

test('stale header-read and same-size sourceBlob OLE <-> OOXML switching preserve isolation', async t => {
  const oleBytes = originalBytes('control.doc')
  const ooxmlBytes = originalBytes('control.docx')
  // Pad the shorter buffer so both Blobs have the exact same byte length and fileName.
  const maxLen = Math.max(oleBytes.length, ooxmlBytes.length)
  const paddedOle = new Uint8Array(maxLen)
  paddedOle.set(oleBytes)
  const paddedOoxml = new Uint8Array(maxLen)
  paddedOoxml.set(ooxmlBytes)

  let releaseHeaderRead!: () => void
  const slowHeaderBlob = {
    size: maxLen,
    type: '',
    slice() {
      return {
        arrayBuffer: () => new Promise<ArrayBuffer>((resolve) => {
          releaseHeaderRead = () => resolve(paddedOle.slice(0, 8).buffer)
        }),
      }
    },
    arrayBuffer: async () => paddedOle.buffer,
  } as unknown as Blob

  const m = mountPreview({
    initialProps: {
      knowledgeId: 'k-header-slow',
      fileName: 'same-size.docx',
      fileType: 'docx',
    },
    fetchPreview: async (id) => id === 'k-header-slow' ? slowHeaderBlob : new Blob([paddedOoxml]),
  })
  t.after(m.dispose)
  await flush()

  // While slowHeaderBlob's slice().arrayBuffer() is still pending, switch to k-fast-ooxml.
  m.props.knowledgeId = 'k-fast-ooxml'
  await flush()
  assert.equal(m.vm.value.previewType, 'docx')
  assert.equal(m.vm.value.unsupportedReason, '')
  assert.equal(m.docxCalls.length, 1)

  // Resolving the stale header-read must not overwrite k-fast-ooxml.
  releaseHeaderRead()
  await flush()
  assert.equal(m.vm.value.previewType, 'docx')
  assert.equal(m.vm.value.unsupportedReason, '')

  // Also test switching sourceBlob directly between same-size OLE and OOXML Blobs.
  const blobHost = mountPreview({
    initialProps: {
      sourceBlob: new Blob([paddedOle]),
      fileName: 'same-size.docx',
      fileType: 'docx',
    },
  })
  t.after(blobHost.dispose)
  await flush()
  assert.equal(blobHost.vm.value.previewType, 'unsupported')
  assert.equal(blobHost.vm.value.unsupportedReason, 'legacy-office')
  assert.equal(blobHost.docxCalls.length, 0)

  blobHost.props.sourceBlob = new Blob([paddedOoxml])
  await flush()
  assert.equal(blobHost.vm.value.previewType, 'docx')
  assert.equal(blobHost.vm.value.unsupportedReason, '')
  assert.equal(blobHost.docxCalls.length, 1)

  blobHost.props.sourceBlob = new Blob([paddedOle])
  await flush()
  assert.equal(blobHost.vm.value.previewType, 'unsupported')
  assert.equal(blobHost.vm.value.unsupportedReason, 'legacy-office')
  assert.equal(blobHost.docxCalls.length, 1)
})
