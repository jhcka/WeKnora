/** Short stable label for distinguishing documents with the same file name. */
export function getKnowledgeIdentityLabel(knowledgeId: string | undefined): string {
  const id = String(knowledgeId || '').trim()
  return id ? id.slice(-8) : ''
}
