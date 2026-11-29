import assert from 'node:assert/strict'
import { readFileSync } from 'node:fs'
import { createRequire } from 'node:module'
import { fileURLToPath } from 'node:url'
import { runInNewContext } from 'node:vm'
import test from 'node:test'
import { compileScript, parse } from '@vue/compiler-sfc'
import ts from 'typescript'
import { createRenderer, h, ref } from 'vue'
import * as filePreview from '../utils/filePreview'
import * as htmlSourceLocate from '../utils/htmlSourceLocate'

const require = createRequire(import.meta.url)
const filename = fileURLToPath(new URL('./document-preview.vue', import.meta.url))
const { descriptor } = parse(readFileSync(filename, 'utf8'), { filename })
const script = compileScript(descriptor, { id: 'preview-html-locate-test' }).content
  .replace('__expose();', '')
  .replace('return __returned__', '__expose(__returned__); return __returned__')
const compiled = ts.transpileModule(script, {
  compilerOptions: { module: ts.ModuleKind.CommonJS, target: ts.ScriptTarget.ES2022 },
}).outputText

const source = '<table><tr><td>重要数据</td><td>安全评估</td></tr></table>'

// Node lacks the DOM globals the real rangeForOffsets references.
;(globalThis as unknown as { NodeFilter?: unknown }).NodeFilter ??= { SHOW_TEXT: 4 }

// The pieces of a DOM the real rangeForOffsets in htmlSourceLocate needs.
function fakeSourceDom(text: string) {
  const textNode = { nodeValue: text, parentElement: null }
  const doc = {
    createTreeWalker() {
      let done = false
      return { nextNode: () => (done ? null : ((done = true), textNode)) }
    },
    createRange() {
      const range: any = {
        collapsed: false,
        setStart(_node: unknown, offset: number) { range._start = offset },
        setEnd(_node: unknown, offset: number) { range._end = offset },
        getBoundingClientRect() { return { top: 0, bottom: 0 } },
        toString() { return text },
      }
      return range
    },
  }
  const code = { textContent: text, ownerDocument: doc }
  return { code, doc, box: { querySelector: (sel: string) => (sel === 'code' ? code : null) } }
}

function fixture(located: Array<unknown>) {
  const highlights: unknown[] = []
  const exports: any = {}
  runInNewContext(compiled, {
    exports,
    require(name: string) {
      if (name === 'vue') return require(name)
      if (name === 'vue-i18n') return { useI18n: () => ({ t: (key: string) => key }) }
      if (name === '@/utils/filePreview') return filePreview
      if (name === '@/utils/security') return { sanitizeHTML: (html: string) => html }
      if (name === '@/utils/htmlSourceLocate') return htmlSourceLocate
      if (name === '@/utils/sourceLocatorDom') {
        return {
          buildTextIndex: () => ({ text: '', nodes: [] }),
          findTextRange: () => null,
          highlightRanges: (ranges: unknown[]) => { highlights.push(ranges); return () => {} },
          highlightElements: () => () => {},
          rangeForOffsets: () => null,
          scrollRectIntoContainer: () => {},
        }
      }
      return {}
    },
    Blob, TextDecoder, URL, console,
    document: { addEventListener() {}, removeEventListener() {}, activeElement: {} },
    window: { addEventListener() {}, removeEventListener() {} },
  })
  const component = exports.default
  component.render = () => null
  const renderer = createRenderer<any, any>({
    createElement: () => ({}), createText: () => ({}), createComment: () => ({}),
    insert() {}, remove() {}, setElementText() {}, setText() {}, patchProp() {},
    parentNode: () => null, nextSibling: () => null,
  })
  const instance = ref<any>()
  const app = renderer.createApp({
    render: () => h(component, {
      ref: instance,
      sourceBlob: new Blob([new TextEncoder().encode(source)]),
      fileName: 'locate.html', fileType: 'html',
      active: false,
      locate: { quotes: ['重要数据 安全评估'], locators: [] },
      onLocated: (result: unknown) => located.push(result),
    }),
  })
  app.mount({})
  return { vm: instance.value, close: () => app.unmount(), highlights }
}

test('locateText on html preview finds a table row quote', () => {
  const located: unknown[] = []
  const f = fixture(located)
  try {
    const { code, box } = fakeSourceDom(source)
    f.vm.previewType = 'html'
    f.vm.previewContent = box
    f.vm.applyLocate()
    assert.equal((located[0] as any)?.found, true)
    assert.equal(f.highlights.length, 1)
    // The single range maps the quote back to the raw source text.
    assert.equal(code.textContent.slice(f.highlights[0][0]._start, f.highlights[0][0]._end).replace(/<[^>]*>/g, ''), '重要数据安全评估')
  } finally {
    f.close()
  }
})
