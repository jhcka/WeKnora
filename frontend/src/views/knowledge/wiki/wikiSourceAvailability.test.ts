import assert from 'node:assert/strict'
import { readFileSync } from 'node:fs'
import test from 'node:test'
import * as marked from 'marked'
import * as literalTilde from '../../../utils/markedLiteralTilde.ts'
import { fixture, flush } from '../../../test-utils/vueFixture.ts'

function deferred<T>() {
  let resolve!: (value: T) => void
  let reject!: (reason: unknown) => void
  const promise = new Promise<T>((res, rej) => { resolve = res; reject = rej })
  return { promise, resolve, reject }
}

function page(source_refs: string[], overrides = {}) {
  return {
    id: 'page-1', slug: 'entity/one', title: 'One', page_type: 'entity',
    source_refs, in_links: [], out_links: [], content: '', version: 1, ...overrides,
  }
}

test('source footer renders status-specific actions and the no-source notice', () => {
  const source = readFileSync(new URL('./WikiBrowser.vue', import.meta.url), 'utf8')
  const footer = source.slice(source.indexOf('<!-- Page footer: backlinks + sources -->'), source.indexOf('<!-- System view: index overview'))
  assert.match(footer, /v-if="ref\.status === 'available'"/)
  assert.match(footer, /@click\.prevent="openSourceRef\(ref\)"/)
  assert.match(footer, /sourceStatusLabel\(ref\.status\)/)
  assert.match(footer, /v-if="ref\.status === 'unavailable'"[^]*@click="retrySourceRef\(ref\.sourceRef\)"/)
  assert.match(footer, /showUnlinkedSourceNotice/)
})

test('checks legacy source refs and requires a matching detail before marking them available', async t => {
  const f = fixture(t)
  const detail = deferred<any>()
  const getKnowledgeDetails = t.mock.fn((_id: string) => detail.promise)
  const { vm } = f.component(new URL('./WikiBrowser.vue', import.meta.url), {
    marked,
    'vue-router': { useRouter: () => ({}), useRoute: () => ({ query: {} }) },
    'vue-i18n': { useI18n: () => ({ t: (key: string) => key }) },
    'tdesign-vue-next': { MessagePlugin: { error: assert.fail } },
    '@/stores/assistant': { useAssistantStore: () => ({ visible: false }) },
    '@/composables/useAssistantPageContext': { useAssistantPageContext() {} },
    '@/stores/settings': { useSettingsStore: () => ({}) },
    '@/api/wiki': {
      getWikiIndex: async () => ({ groups: [] }), getWikiStats: async () => ({}),
      listWikiIssues: async () => [], listWikiPages: async () => ({ pages: [], total: 0 }),
      listWikiFolders: async () => ({ folders: [] }),
    },
    '@/api/knowledge-base': { getKnowledgeDetails },
    '@/api/chat': {},
    '@/utils/security': { sanitizeMarkdownHTML: (html: string) => html, hydrateProtectedFileImages: async () => {} },
    '@/utils/markedLiteralTilde': literalTilde,
    'vue-virtual-scroller': {},
  }, { knowledgeBaseId: 'kb-a' })
  await flush()

  vm.selectedPage = page(['doc-1|Cached title'])
  await flush()

  assert.equal(getKnowledgeDetails.mock.callCount(), 1, 'legacy title must not bypass authorized detail verification')
  assert.equal(getKnowledgeDetails.mock.calls[0].arguments[0], 'doc-1')
  assert.equal(vm.parsedSourceRefs[0].status, 'checking')

  detail.resolve({ success: true, data: { id: 'another-doc', title: 'Cached title' } })
  await flush()
  assert.equal(vm.parsedSourceRefs[0].status, 'unavailable', 'a title without the matching knowledge ID is not proof of availability')
})

test('only a successful detail envelope with its matching data.id authorizes a source', async t => {
  const f = fixture(t)
  const responses: Record<string, any> = {
    valid: { success: true, data: { id: 'valid', title: 'Real detail' } },
    'outer-false': { success: false, data: { id: 'outer-false', title: 'Failed operation' } },
    'knowledge-id-only': { success: true, data: { knowledge_id: 'knowledge-id-only', title: 'Not a detail ID' } },
    'id-missing': { success: true, data: { title: 'No detail ID' } },
    'null-data': { success: true, id: 'null-data', title: 'Outer identity', data: null },
  }
  const getKnowledgeDetails = t.mock.fn(async (id: string) => responses[id])
  const opened: string[] = []
  const { vm } = f.component(new URL('./WikiBrowser.vue', import.meta.url), {
    marked,
    'vue-router': { useRouter: () => ({}), useRoute: () => ({ query: {} }) },
    'vue-i18n': { useI18n: () => ({ t: (key: string) => key }) },
    'tdesign-vue-next': { MessagePlugin: { error: assert.fail } },
    '@/stores/assistant': { useAssistantStore: () => ({ visible: false }) },
    '@/composables/useAssistantPageContext': { useAssistantPageContext() {} },
    '@/stores/settings': { useSettingsStore: () => ({}) },
    '@/api/wiki': {
      getWikiIndex: async () => ({ groups: [] }), getWikiStats: async () => ({}),
      listWikiIssues: async () => [], listWikiPages: async () => ({ pages: [], total: 0 }),
      listWikiFolders: async () => ({ folders: [] }),
    },
    '@/api/knowledge-base': { getKnowledgeDetails },
    '@/api/chat': {},
    '@/utils/security': { sanitizeMarkdownHTML: (html: string) => html, hydrateProtectedFileImages: async () => {} },
    '@/utils/markedLiteralTilde': literalTilde,
    'vue-virtual-scroller': {},
  }, { knowledgeBaseId: 'kb-a', onOpenSourceDoc: (id: string) => opened.push(id) })
  await flush()

  vm.selectedPage = page(['valid', 'outer-false', 'knowledge-id-only', 'id-missing', 'null-data'])
  await flush()
  await flush()
  assert.deepEqual(vm.parsedSourceRefs.map((ref: any) => ref.status), [
    'available', 'unavailable', 'unavailable', 'unavailable', 'unavailable',
  ])
  for (const ref of vm.parsedSourceRefs) vm.openSourceRef(ref)
  assert.deepEqual(opened, ['valid'])
})

test('renders no-source status for content pages but not the index page', async t => {
  const f = fixture(t)
  const { vm } = f.component(new URL('./WikiBrowser.vue', import.meta.url), {
    marked,
    'vue-router': { useRouter: () => ({}), useRoute: () => ({ query: {} }) },
    'vue-i18n': { useI18n: () => ({ t: (key: string) => key }) },
    'tdesign-vue-next': { MessagePlugin: { error: assert.fail } },
    '@/stores/assistant': { useAssistantStore: () => ({ visible: false }) },
    '@/composables/useAssistantPageContext': { useAssistantPageContext() {} },
    '@/stores/settings': { useSettingsStore: () => ({}) },
    '@/api/wiki': {
      getWikiIndex: async () => ({ groups: [] }), getWikiStats: async () => ({}),
      listWikiIssues: async () => [], listWikiPages: async () => ({ pages: [], total: 0 }),
      listWikiFolders: async () => ({ folders: [] }),
    },
    '@/api/knowledge-base': { getKnowledgeDetails: assert.fail },
    '@/api/chat': {},
    '@/utils/security': { sanitizeMarkdownHTML: (html: string) => html, hydrateProtectedFileImages: async () => {} },
    '@/utils/markedLiteralTilde': literalTilde,
    'vue-virtual-scroller': {},
  }, { knowledgeBaseId: 'kb-a' })
  await flush()

  vm.selectedPage = page([])
  await flush()
  assert.equal(vm.showUnlinkedSourceNotice, true)
  vm.selectedPage = page([], { page_type: 'index', slug: 'index' })
  await flush()
  assert.equal(vm.showUnlinkedSourceNotice, false)
})

test('marks a matching bare-id detail available and only then emits the original preview event', async t => {
  const f = fixture(t)
  const detail = deferred<any>()
  const getKnowledgeDetails = t.mock.fn((_id: string) => detail.promise)
  const opened: string[] = []
  const { vm } = f.component(new URL('./WikiBrowser.vue', import.meta.url), {
    marked,
    'vue-router': { useRouter: () => ({}), useRoute: () => ({ query: {} }) },
    'vue-i18n': { useI18n: () => ({ t: (key: string) => key }) },
    'tdesign-vue-next': { MessagePlugin: { error: assert.fail } },
    '@/stores/assistant': { useAssistantStore: () => ({ visible: false }) },
    '@/composables/useAssistantPageContext': { useAssistantPageContext() {} },
    '@/stores/settings': { useSettingsStore: () => ({}) },
    '@/api/wiki': {
      getWikiIndex: async () => ({ groups: [] }), getWikiStats: async () => ({}),
      listWikiIssues: async () => [], listWikiPages: async () => ({ pages: [], total: 0 }),
      listWikiFolders: async () => ({ folders: [] }),
    },
    '@/api/knowledge-base': { getKnowledgeDetails },
    '@/api/chat': {},
    '@/utils/security': { sanitizeMarkdownHTML: (html: string) => html, hydrateProtectedFileImages: async () => {} },
    '@/utils/markedLiteralTilde': literalTilde,
    'vue-virtual-scroller': {},
  }, { knowledgeBaseId: 'kb-a', onOpenSourceDoc: (id: string) => opened.push(id) })
  await flush()

  vm.selectedPage = page(['doc-1'])
  await flush()
  assert.equal(vm.parsedSourceRefs[0].status, 'checking')
  vm.openSourceRef(vm.parsedSourceRefs[0])
  assert.deepEqual(opened, [], 'checking source must not open')

  detail.resolve({ success: true, data: { id: 'doc-1', title: 'Verified title' } })
  await flush()
  assert.equal(vm.parsedSourceRefs[0].status, 'available')
  assert.equal(vm.parsedSourceRefs[0].title, 'Verified title')
  vm.openSourceRef(vm.parsedSourceRefs[0])
  assert.deepEqual(opened, ['doc-1'])
})

test('failure is safe and explicit retry can recover', async t => {
  const f = fixture(t)
  const retry = deferred<any>()
  const opened: string[] = []
  let initial = true
  const getKnowledgeDetails = t.mock.fn(async () => {
    if (initial) { initial = false; throw new Error('private server secret') }
    return retry.promise
  })
  const { vm } = f.component(new URL('./WikiBrowser.vue', import.meta.url), {
    marked,
    'vue-router': { useRouter: () => ({}), useRoute: () => ({ query: {} }) },
    'vue-i18n': { useI18n: () => ({ t: (key: string) => key }) },
    'tdesign-vue-next': { MessagePlugin: { error: assert.fail } },
    '@/stores/assistant': { useAssistantStore: () => ({ visible: false }) },
    '@/composables/useAssistantPageContext': { useAssistantPageContext() {} },
    '@/stores/settings': { useSettingsStore: () => ({}) },
    '@/api/wiki': {
      getWikiIndex: async () => ({ groups: [] }), getWikiStats: async () => ({}),
      listWikiIssues: async () => [], listWikiPages: async () => ({ pages: [], total: 0 }),
      listWikiFolders: async () => ({ folders: [] }),
    },
    '@/api/knowledge-base': { getKnowledgeDetails },
    '@/api/chat': {},
    '@/utils/security': { sanitizeMarkdownHTML: (html: string) => html, hydrateProtectedFileImages: async () => {} },
    '@/utils/markedLiteralTilde': literalTilde,
    'vue-virtual-scroller': {},
  }, { knowledgeBaseId: 'kb-a', onOpenSourceDoc: (id: string) => opened.push(id) })
  await flush()

  vm.selectedPage = page(['doc-1|Original label'])
  await flush()
  await flush()
  assert.equal(vm.parsedSourceRefs[0].status, 'unavailable')
  assert.equal(vm.parsedSourceRefs[0].title, 'Original label')
  assert.equal(JSON.stringify(vm.parsedSourceRefs).includes('private server secret'), false)
  vm.openSourceRef(vm.parsedSourceRefs[0])
  assert.deepEqual(opened, [])

  vm.retrySourceRef(vm.parsedSourceRefs[0].sourceRef)
  await flush()
  assert.equal(vm.parsedSourceRefs[0].status, 'checking')
  retry.resolve({ success: true, data: { id: 'doc-1', title: 'Recovered' } })
  await flush()
  assert.equal(vm.parsedSourceRefs[0].status, 'available')
  assert.equal(getKnowledgeDetails.mock.callCount(), 2)
})

test('403, 404 and network failures share the safe unavailable state', async t => {
  const f = fixture(t)
  const getKnowledgeDetails = t.mock.fn(async (id: string) => {
    if (id === 'doc-false') return { success: true, data: { id, title: 'Unsuccessful response', success: false } }
    const status = id === 'doc-403' ? 403 : id === 'doc-404' ? 404 : undefined
    throw Object.assign(new Error('private backend detail'), { response: { status } })
  })
  const { vm } = f.component(new URL('./WikiBrowser.vue', import.meta.url), {
    marked,
    'vue-router': { useRouter: () => ({}), useRoute: () => ({ query: {} }) },
    'vue-i18n': { useI18n: () => ({ t: (key: string) => key }) },
    'tdesign-vue-next': { MessagePlugin: { error: assert.fail } },
    '@/stores/assistant': { useAssistantStore: () => ({ visible: false }) },
    '@/composables/useAssistantPageContext': { useAssistantPageContext() {} },
    '@/stores/settings': { useSettingsStore: () => ({}) },
    '@/api/wiki': {
      getWikiIndex: async () => ({ groups: [] }), getWikiStats: async () => ({}),
      listWikiIssues: async () => [], listWikiPages: async () => ({ pages: [], total: 0 }),
      listWikiFolders: async () => ({ folders: [] }),
    },
    '@/api/knowledge-base': { getKnowledgeDetails },
    '@/api/chat': {},
    '@/utils/security': { sanitizeMarkdownHTML: (html: string) => html, hydrateProtectedFileImages: async () => {} },
    '@/utils/markedLiteralTilde': literalTilde,
    'vue-virtual-scroller': {},
  }, { knowledgeBaseId: 'kb-a' })
  await flush()

  vm.selectedPage = page(['doc-403', 'doc-404', 'doc-network', 'doc-false'])
  await flush()
  await flush()
  assert.deepEqual(vm.parsedSourceRefs.map((ref: any) => ref.status), ['unavailable', 'unavailable', 'unavailable', 'unavailable'])
  assert.deepEqual(vm.parsedSourceRefs.map((ref: any) => vm.sourceStatusLabel(ref.status)), [
    'knowledgeEditor.wikiBrowser.sourceUnavailable',
    'knowledgeEditor.wikiBrowser.sourceUnavailable',
    'knowledgeEditor.wikiBrowser.sourceUnavailable',
    'knowledgeEditor.wikiBrowser.sourceUnavailable',
  ])
  assert.equal(JSON.stringify(vm.parsedSourceRefs).includes('private backend detail'), false)
})

test('late response from a previously selected page cannot overwrite the current source', async t => {
  const f = fixture(t)
  const requests = new Map<string, ReturnType<typeof deferred<any>>>()
  const getKnowledgeDetails = t.mock.fn((id: string) => {
    const request = deferred<any>()
    requests.set(id, request)
    return request.promise
  })
  const { vm } = f.component(new URL('./WikiBrowser.vue', import.meta.url), {
    marked,
    'vue-router': { useRouter: () => ({}), useRoute: () => ({ query: {} }) },
    'vue-i18n': { useI18n: () => ({ t: (key: string) => key }) },
    'tdesign-vue-next': { MessagePlugin: { error: assert.fail } },
    '@/stores/assistant': { useAssistantStore: () => ({ visible: false }) },
    '@/composables/useAssistantPageContext': { useAssistantPageContext() {} },
    '@/stores/settings': { useSettingsStore: () => ({}) },
    '@/api/wiki': {
      getWikiIndex: async () => ({ groups: [] }), getWikiStats: async () => ({}),
      listWikiIssues: async () => [], listWikiPages: async () => ({ pages: [], total: 0 }),
      listWikiFolders: async () => ({ folders: [] }),
    },
    '@/api/knowledge-base': { getKnowledgeDetails },
    '@/api/chat': {},
    '@/utils/security': { sanitizeMarkdownHTML: (html: string) => html, hydrateProtectedFileImages: async () => {} },
    '@/utils/markedLiteralTilde': literalTilde,
    'vue-virtual-scroller': {},
  }, { knowledgeBaseId: 'kb-a' })
  await flush()

  vm.selectedPage = page(['doc-a'])
  await flush()
  vm.selectedPage = page(['doc-b'], { id: 'page-2', slug: 'entity/two' })
  await flush()
  requests.get('doc-a')!.resolve({ success: true, data: { id: 'doc-a', title: 'Stale A' } })
  requests.get('doc-b')!.resolve({ success: true, data: { id: 'doc-b', title: 'Current B' } })
  await flush()
  assert.equal(vm.parsedSourceRefs[0].id, 'doc-b')
  assert.equal(vm.parsedSourceRefs[0].title, 'Current B')
  assert.equal(vm.parsedSourceRefs[0].status, 'available')
})

test('same-page refresh starts a fresh check instead of retaining stale availability', async t => {
  const f = fixture(t)
  const details = [deferred<any>(), deferred<any>()]
  const getKnowledgeDetails = t.mock.fn((_id: string) => details[getKnowledgeDetails.mock.callCount()].promise)
  const { vm } = f.component(new URL('./WikiBrowser.vue', import.meta.url), {
    marked,
    'vue-router': { useRouter: () => ({}), useRoute: () => ({ query: {} }) },
    'vue-i18n': { useI18n: () => ({ t: (key: string) => key }) },
    'tdesign-vue-next': { MessagePlugin: { error: assert.fail } },
    '@/stores/assistant': { useAssistantStore: () => ({ visible: false }) },
    '@/composables/useAssistantPageContext': { useAssistantPageContext() {} },
    '@/stores/settings': { useSettingsStore: () => ({}) },
    '@/api/wiki': {
      getWikiIndex: async () => ({ groups: [] }), getWikiStats: async () => ({}),
      listWikiIssues: async () => [], listWikiPages: async () => ({ pages: [], total: 0 }),
      listWikiFolders: async () => ({ folders: [] }),
    },
    '@/api/knowledge-base': { getKnowledgeDetails },
    '@/api/chat': {},
    '@/utils/security': { sanitizeMarkdownHTML: (html: string) => html, hydrateProtectedFileImages: async () => {} },
    '@/utils/markedLiteralTilde': literalTilde,
    'vue-virtual-scroller': {},
  }, { knowledgeBaseId: 'kb-a' })
  await flush()

  vm.selectedPage = page(['doc-1'])
  await flush()
  details[0].resolve({ success: true, data: { id: 'doc-1', title: 'First verification' } })
  await flush()
  assert.equal(vm.parsedSourceRefs[0].status, 'available')

  vm.selectedPage = page(['doc-1'], { version: 2 })
  await flush()
  assert.equal(vm.parsedSourceRefs[0].status, 'checking')
  assert.equal(getKnowledgeDetails.mock.callCount(), 2)
  details[1].resolve({ success: true, data: { id: 'doc-1', title: 'Refreshed verification' } })
  await flush()
  assert.equal(vm.parsedSourceRefs[0].title, 'Refreshed verification')
  assert.equal(vm.parsedSourceRefs[0].status, 'available')
})

test('same ref is isolated by knowledge base and an older KB response cannot win', async t => {
  const f = fixture(t)
  const requests: ReturnType<typeof deferred<any>>[] = []
  const getKnowledgeDetails = t.mock.fn((_id: string) => {
    const request = deferred<any>()
    requests.push(request)
    return request.promise
  })
  const { vm } = f.component(new URL('./WikiBrowser.vue', import.meta.url), {
    marked,
    'vue-router': { useRouter: () => ({}), useRoute: () => ({ query: {} }) },
    'vue-i18n': { useI18n: () => ({ t: (key: string) => key }) },
    'tdesign-vue-next': { MessagePlugin: { error: assert.fail } },
    '@/stores/assistant': { useAssistantStore: () => ({ visible: false }) },
    '@/composables/useAssistantPageContext': { useAssistantPageContext() {} },
    '@/stores/settings': { useSettingsStore: () => ({}) },
    '@/api/wiki': {
      getWikiIndex: async () => ({ groups: [] }), getWikiStats: async () => ({}),
      listWikiIssues: async () => [], listWikiPages: async () => ({ pages: [], total: 0 }),
      listWikiFolders: async () => ({ folders: [] }),
    },
    '@/api/knowledge-base': { getKnowledgeDetails },
    '@/api/chat': {},
    '@/utils/security': { sanitizeMarkdownHTML: (html: string) => html, hydrateProtectedFileImages: async () => {} },
    '@/utils/markedLiteralTilde': literalTilde,
    'vue-virtual-scroller': {},
  }, { knowledgeBaseId: 'kb-a' })
  await flush()

  vm.selectedPage = page(['doc-1'])
  await flush()
  vm.$.props.knowledgeBaseId = 'kb-b'
  await flush()
  assert.equal(getKnowledgeDetails.mock.callCount(), 2)
  requests[0].resolve({ success: true, data: { id: 'doc-1', title: 'KB A title' } })
  await flush()
  assert.equal(vm.parsedSourceRefs[0].status, 'checking')
  requests[1].resolve({ success: true, data: { id: 'doc-1', title: 'KB B title' } })
  await flush()
  assert.equal(vm.parsedSourceRefs[0].title, 'KB B title')
  assert.equal(vm.parsedSourceRefs[0].status, 'available')
})
