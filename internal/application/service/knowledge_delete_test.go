package service

import (
	"context"
	"errors"
	"testing"

	"github.com/Tencent/WeKnora/internal/types"
	"github.com/Tencent/WeKnora/internal/types/interfaces"
	"github.com/hibiken/asynq"
	"github.com/stretchr/testify/require"
)

type deleteWikiListFailureRepo struct {
	interfaces.WikiPageRepository
	err error
}

type mixedDeleteWikiRepo struct{ interfaces.WikiPageRepository }

func (mixedDeleteWikiRepo) ListBySourceRef(_ context.Context, _ string, knowledgeID string) ([]*types.WikiPage, error) {
	if knowledgeID == "doc-2" {
		return nil, errors.New("wiki lookup failed for doc-2")
	}
	return nil, nil
}

type deleteNoopTaskEnqueuer struct{}

func (deleteNoopTaskEnqueuer) Enqueue(*asynq.Task, ...asynq.Option) (*asynq.TaskInfo, error) {
	return &asynq.TaskInfo{ID: "task", Queue: types.QueueDefault}, nil
}

type deleteCatalog struct {
	interfaces.ResourceCatalog
	refs []string
	err  error
}

func (c *deleteCatalog) ListReferencesByOwner(context.Context, string, ...string) ([]string, error) {
	return append([]string(nil), c.refs...), c.err
}

func TestKnowledgeDeleteCatalogLookupFailureRemainsRetryable(t *testing.T) {
	f := newDocumentWriteFixture(t)
	lookupErr := errors.New("resource catalog unavailable")
	f.svc.resourceCatalog = &deleteCatalog{refs: []string{"resource://only-catalog-ref"}, err: lookupErr}
	require.ErrorIs(t, f.svc.DeleteKnowledge(f.ctx, "doc"), lookupErr)
	row, err := f.repo.GetKnowledgeByID(f.ctx, 7, "doc")
	require.NoError(t, err)
	require.Equal(t, types.ParseStatusFailed, row.ParseStatus)
	require.NotContains(t, f.files.deleted, "resource://only-catalog-ref")
}

func (c *deleteCatalog) Release(_ context.Context, ref, _, _ string) (int64, error) {
	c.refs = nil
	return 0, nil
}

func (r deleteWikiListFailureRepo) ListBySourceRef(context.Context, string, string) ([]*types.WikiPage, error) {
	return nil, r.err
}

func TestRemoveChunkRefs(t *testing.T) {
	got := removeChunkRefs(
		types.StringArray{"chunk-a", "chunk-b", "chunk-c"},
		map[string]bool{"chunk-b": true},
	)

	require.Equal(t, types.StringArray{"chunk-a", "chunk-c"}, got)
}

func TestRemoveChunkRefsNoRemovedSet(t *testing.T) {
	refs := types.StringArray{"chunk-a", "chunk-b"}

	got := removeChunkRefs(refs, nil)

	require.Equal(t, refs, got)
}

func TestBuildKnowledgeVectorDeleteGroupsSeparatesBoundStores(t *testing.T) {
	storeA := "store-a"
	storeB := "store-b"
	kbs := map[string]*types.KnowledgeBase{
		"kb-default": {ID: "kb-default"},
		"kb-a":       {ID: "kb-a", VectorStoreID: &storeA},
		"kb-b":       {ID: "kb-b", VectorStoreID: &storeB},
	}
	knowledges := []*types.Knowledge{
		{ID: "default-1", KnowledgeBaseID: "kb-default", EmbeddingModelID: "model-1", Type: "file"},
		{ID: "store-a-1", KnowledgeBaseID: "kb-a", EmbeddingModelID: "model-1", Type: "file"},
		{ID: "store-a-2", KnowledgeBaseID: "kb-a", EmbeddingModelID: "model-1", Type: "file"},
		{ID: "store-b-1", KnowledgeBaseID: "kb-b", EmbeddingModelID: "model-1", Type: "file"},
	}

	groups := buildKnowledgeVectorDeleteGroups(knowledges, kbs)

	actual := make(map[string][]string, len(groups))
	for _, group := range groups {
		actual[group.VectorStoreID] = group.KnowledgeIDs
	}
	require.Equal(t, []string{"default-1"}, actual[""])
	require.Equal(t, []string{"store-a-1", "store-a-2"}, actual["store-a"])
	require.Equal(t, []string{"store-b-1"}, actual["store-b"])
}

func TestKnowledgeDeleteReportsWikiSourceLookupFailure(t *testing.T) {
	f := newDocumentWriteFixture(t)
	listErr := errors.New("wiki database unavailable")
	f.kbs.values["kb"].IndexingStrategy.WikiEnabled = true
	f.svc.wikiRepo = deleteWikiListFailureRepo{err: listErr}
	require.NoError(t, f.db.Model(&types.Knowledge{}).Where("id = ?", "doc").Update("file_path", "local://7/docs/doc.md").Error)

	err := f.svc.DeleteKnowledge(f.ctx, "doc")
	require.ErrorIs(t, err, listErr)
	row, err := f.repo.GetKnowledgeByID(f.ctx, 7, "doc")
	require.NoError(t, err, "Wiki cleanup failure must remain visible to the delete task")
	require.Equal(t, types.ParseStatusFailed, row.ParseStatus)
	require.Contains(t, row.ErrorMessage, listErr.Error())
	require.Empty(t, f.files.deleted)
}

func TestKnowledgeDeleteRetryRetainsCatalogOnlyImageHandle(t *testing.T) {
	f := newDocumentWriteFixture(t)
	ref := "resource://catalog-only-image"
	catalog := &deleteCatalog{refs: []string{ref}}
	f.svc.resourceCatalog = catalog
	f.files.deleteErrs = map[string]error{ref: errors.New("temporary blob outage")}
	require.ErrorContains(t, f.svc.DeleteKnowledge(f.ctx, "doc"), "temporary blob outage")

	f.files.deleteErrs = nil
	require.NoError(t, f.svc.DeleteKnowledgeList(f.ctx, []string{"doc"}))
	require.Contains(t, f.files.deleted, ref, "the retry must recover a catalog-only handle after its owner binding was released")
}

func TestKnowledgeBatchDeleteDeduplicatesSharedCatalogHandle(t *testing.T) {
	f := newDocumentWriteFixture(t)
	second := &types.Knowledge{ID: "doc-2", TenantID: 7, KnowledgeBaseID: "kb", Title: "second", Type: types.KnowledgeTypeManual}
	require.NoError(t, f.db.Create(second).Error)
	ref := "resource://shared-image"
	f.svc.resourceCatalog = &deleteCatalog{refs: []string{ref}}
	require.NoError(t, f.svc.DeleteKnowledgeList(f.ctx, []string{"doc", "doc-2"}))
	count := 0
	for _, deleted := range f.files.deleted {
		if deleted == ref {
			count++
		}
	}
	require.Equal(t, 1, count, "a shared handle is released once for the KB batch")
}

func TestFailedCleanupDoesNotRestoreRetiredDatasourceRow(t *testing.T) {
	f := newDocumentWriteFixture(t)
	f.kbs.values["kb"].IndexingStrategy.WikiEnabled = true
	f.svc.wikiRepo = deleteWikiListFailureRepo{err: errors.New("wiki database unavailable")}
	plan, err := f.svc.planKnowledgeDelete(f.ctx, []string{"doc"})
	require.NoError(t, err)
	require.NoError(t, f.repo.DeleteKnowledgeList(f.ctx, 7, []string{"doc"}))
	plan.rowsDeleted = true // Data-source replacement committed this tombstone before cleanup.

	err = f.svc.executeKnowledgeDelete(plan, true)
	require.ErrorContains(t, err, "wiki database unavailable")
	_, err = f.repo.GetKnowledgeByID(f.ctx, 7, "doc")
	require.Error(t, err, "failed cleanup must not resurrect the retired version")
	var tombstone types.Knowledge
	require.NoError(t, f.db.Unscoped().Where("tenant_id = ? AND id = ?", 7, "doc").First(&tombstone).Error)
	require.True(t, tombstone.DeletedAt.Valid)
}

func TestKnowledgeBatchWikiFailureRestoresEverySelectedRow(t *testing.T) {
	f := newDocumentWriteFixture(t)
	second := &types.Knowledge{
		ID: "doc-2", TenantID: 7, KnowledgeBaseID: "kb", Title: "second",
		Type: types.KnowledgeTypeManual, ParseStatus: types.ManualKnowledgeStatusDraft,
	}
	require.NoError(t, f.db.Create(second).Error)
	f.kbs.values["kb"].IndexingStrategy.WikiEnabled = true
	f.svc.wikiRepo = mixedDeleteWikiRepo{}
	f.svc.task = deleteNoopTaskEnqueuer{}

	err := f.svc.DeleteKnowledgeList(f.ctx, []string{"doc", "doc-2"})
	require.ErrorContains(t, err, "wiki lookup failed for doc-2")
	for _, id := range []string{"doc", "doc-2"} {
		row, getErr := f.repo.GetKnowledgeByID(f.ctx, 7, id)
		require.NoError(t, getErr)
		require.Equal(t, types.ParseStatusFailed, row.ParseStatus, "aborted batch rows must leave deleting state")
		require.Contains(t, row.ErrorMessage, "wiki lookup failed for doc-2")
	}
	assertion := require.New(t)
	assertion.Empty(f.files.deleted)
}

func TestKnowledgeDeleteChunkCleanupFailureRestoresVisibleState(t *testing.T) {
	f := newDocumentWriteFixture(t)
	f.chunkRepo.deleteByKnowledgeErr = errors.New("chunk cleanup unavailable")

	err := f.svc.DeleteKnowledge(f.ctx, "doc")
	require.ErrorContains(t, err, "chunk cleanup unavailable")
	row, getErr := f.repo.GetKnowledgeByID(f.ctx, 7, "doc")
	require.NoError(t, getErr)
	require.Equal(t, types.ParseStatusFailed, row.ParseStatus)
	require.Contains(t, row.ErrorMessage, "chunk cleanup unavailable")
}
