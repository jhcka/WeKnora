package service

import (
	"context"
	"errors"
	"testing"

	"github.com/Tencent/WeKnora/internal/types"
	"github.com/Tencent/WeKnora/internal/types/interfaces"
	"github.com/stretchr/testify/require"
)

type deleteWikiListFailureRepo struct {
	interfaces.WikiPageRepository
	err error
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
