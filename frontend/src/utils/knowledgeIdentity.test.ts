import assert from 'node:assert/strict'
import test from 'node:test'
import { getKnowledgeIdentityLabel } from './knowledgeIdentity'

test('knowledge identity is a stable short suffix for display', () => {
  assert.equal(getKnowledgeIdentityLabel('version-a-1234abcd'), '1234abcd')
  assert.equal(getKnowledgeIdentityLabel('short'), 'short')
  assert.equal(getKnowledgeIdentityLabel(''), '')
})
