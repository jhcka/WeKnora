package service

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"testing"

	"github.com/Tencent/WeKnora/internal/application/repository"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/Tencent/WeKnora/internal/types/interfaces"
	"github.com/hibiken/asynq"
	"github.com/stretchr/testify/require"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
)

type datasourceReplacementChunks struct {
	replaceFileChunks
	deleted int
	err     error
}

func (c *datasourceReplacementChunks) DeleteByKnowledgeList(context.Context, uint64, []string) error {
	c.deleted++
	return c.err
}

type datasourceReplacementTenant struct{ interfaces.TenantRepository }

func (datasourceReplacementTenant) AdjustStorageUsed(context.Context, uint64, int64) error {
	return nil
}

type datasourceReplacementQueue struct {
	t              *testing.T
	repo           interfaces.KnowledgeRepository
	oldID          string
	queued         int
	deleteRetry    *asynq.Task
	deleteRetryErr error
}

func (q *datasourceReplacementQueue) Enqueue(task *asynq.Task, _ ...asynq.Option) (*asynq.TaskInfo, error) {
	if task.Type() == types.TypeDocumentProcess {
		var payload types.DocumentProcessPayload
		require.NoError(q.t, json.Unmarshal(task.Payload(), &payload))
		_, err := q.repo.GetKnowledgeByID(context.Background(), 7, q.oldID)
		require.Error(q.t, err, "retirement must commit before a worker can start")
		created, err := q.repo.GetKnowledgeByID(context.Background(), 7, payload.KnowledgeID)
		require.NoError(q.t, err, "replacement must commit before a worker can start")
		require.Equal(q.t, "ds-1", created.GetMetadata()["datasource_id"])
		require.Equal(q.t, "doc-1", created.GetMetadata()["external_id"])
		q.queued++
	} else if task.Type() == types.TypeKnowledgeListDelete {
		var payload types.KnowledgeListDeletePayload
		require.NoError(q.t, json.Unmarshal(task.Payload(), &payload))
		require.Equal(q.t, []string{q.oldID}, payload.KnowledgeIDs)
		if q.deleteRetryErr != nil {
			return nil, q.deleteRetryErr
		}
		q.deleteRetry = asynq.NewTask(task.Type(), task.Payload())
	}
	return &asynq.TaskInfo{ID: "task-1", Queue: types.QueueDefault}, nil
}

func datasourceReplacementFixture(t *testing.T) (
	*replaceFileHarness, *gorm.DB, *datasourceReplacementChunks, *datasourceReplacementQueue,
) {
	t.Helper()
	h := newReplaceFileHarness(t)
	db, err := gorm.Open(sqlite.Open(filepath.Join(t.TempDir(), "datasource.db")), &gorm.Config{})
	require.NoError(t, err)
	sqlDB, err := db.DB()
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, sqlDB.Close()) })
	require.NoError(t, db.AutoMigrate(&types.Tenant{}, &types.Knowledge{}, &types.KnowledgeTag{}, &types.KnowledgeTagRelation{}))
	require.NoError(t, db.Create(&types.Tenant{ID: 7, Name: "workspace"}).Error)
	repo := repository.NewKnowledgeRepository(db)
	h.original.Metadata = types.JSON(`{"datasource_id":"ds-1","external_id":"doc-1"}`)
	require.NoError(t, repo.CreateKnowledge(h.ctx, &h.original))
	h.svc.repo = repo
	chunks := &datasourceReplacementChunks{}
	h.svc.chunkRepo = chunks
	h.svc.tenantRepo = datasourceReplacementTenant{TenantRepository: repository.NewTenantRepository(db)}
	queue := &datasourceReplacementQueue{t: t, repo: repo, oldID: h.original.ID}
	h.svc.task = queue
	return h, db, chunks, queue
}

func TestDataSourceReplacementPreservesOldResourcesOnFailure(t *testing.T) {
	for _, stage := range []string{"validation", "json", "storage", "insert"} {
		t.Run(stage, func(t *testing.T) {
			h, db, chunks, queue := datasourceReplacementFixture(t)
			item := &types.FetchedItem{ExternalID: "doc-1", Content: []byte("new content"), FileName: "doc.md"}
			switch stage {
			case "validation":
				item.FileName = "doc.unsupported"
			case "json":
				item.FileName, item.Content = "doc.json", []byte("invalid JSON")
			case "storage":
				h.store.saveErr = errors.New("storage unavailable")
			case "insert":
				require.NoError(t, db.Exec(`CREATE TRIGGER fail_replacement BEFORE INSERT ON knowledges
					BEGIN SELECT RAISE(FAIL, 'forced insert failure'); END`).Error)
			}
			ds := &DataSourceService{knowledgeService: h.svc}
			_, err := ds.ingestItem(h.ctx,
				&types.DataSource{ID: "ds-1", TenantID: 7, KnowledgeBaseID: "kb-1"}, item, nil)
			require.Error(t, err)
			old, err := h.svc.repo.GetKnowledgeByID(h.ctx, 7, h.original.ID)
			require.NoError(t, err)
			require.Equal(t, h.original.FilePath, old.FilePath)
			require.Equal(t, types.ParseStatusCompleted, old.ParseStatus)
			require.Zero(t, chunks.deleted)
			require.Zero(t, queue.queued)
			for _, path := range h.store.deleted {
				require.NotEqual(t, h.original.FilePath, path)
			}
			if stage == "insert" {
				require.Equal(t, []string{"new/file.md"}, h.store.deleted, "discard only the staged new file")
			}
		})
	}
}

func TestDataSourceReplacementCommitsBeforeEnqueueAndCleanup(t *testing.T) {
	for _, kind := range []string{"file", "url", "file_url"} {
		t.Run(kind, func(t *testing.T) {
			h, db, chunks, queue := datasourceReplacementFixture(t)
			tenant := h.ctx.Value(types.TenantInfoContextKey).(*types.Tenant)
			tenant.StorageQuota, tenant.StorageUsed = 100, 100
			require.NoError(t, db.Model(&types.Tenant{}).Where("id = ?", tenant.ID).Update("storage_used", 100).Error)
			require.NoError(t, h.svc.repo.UpdateKnowledgeColumn(h.ctx, h.original.ID, "storage_size", int64(10)))
			item := &types.FetchedItem{ExternalID: "doc-1", FileName: "doc.md"}
			switch kind {
			case "file":
				item.Content = []byte("new content")
			case "url":
				item.URL, item.FileName = "https://example.com/doc", ""
			case "file_url":
				item.URL = "https://example.com/doc.md"
			}
			ds := &DataSourceService{knowledgeService: h.svc}
			updated, err := ds.ingestItem(h.ctx,
				&types.DataSource{ID: "ds-1", TenantID: 7, KnowledgeBaseID: "kb-1"}, item, nil)
			require.NoError(t, err)
			require.True(t, updated)
			require.Equal(t, 1, queue.queued)
			require.Equal(t, 1, chunks.deleted)
			require.Contains(t, h.store.deleted, h.original.FilePath)
			var storedTenant types.Tenant
			require.NoError(t, db.First(&storedTenant, tenant.ID).Error)
			require.EqualValues(t, 90, storedTenant.StorageUsed, "retiring the previous version releases its stored bytes")
			created, err := h.svc.repo.FindByDataSourceExternalID(h.ctx, 7, "kb-1", "ds-1", "doc-1")
			require.NoError(t, err)
			require.NotNil(t, created)
			require.Equal(t, kind, created.Type)
			require.NotEqual(t, h.original.ID, created.ID)
		})
	}
}

func TestDataSourceReplacementCleanupFailureKeepsCommittedReplacement(t *testing.T) {
	h, db, chunks, queue := datasourceReplacementFixture(t)
	chunks.err = errors.New("index cleanup unavailable")
	ds := &DataSourceService{knowledgeService: h.svc}
	updated, err := ds.ingestItem(h.ctx, &types.DataSource{ID: "ds-1", TenantID: 7, KnowledgeBaseID: "kb-1"},
		&types.FetchedItem{ExternalID: "doc-1", Content: []byte("new content"), FileName: "doc.md"}, nil)
	require.ErrorContains(t, err, "index cleanup unavailable")
	require.False(t, updated, "a committed replacement with incomplete cleanup must be reported as a failed sync item")
	require.Equal(t, 1, queue.queued)
	require.NotContains(t, h.store.deleted, h.original.FilePath)
	var retired types.Knowledge
	require.NoError(t, db.Unscoped().First(&retired, "id = ?", h.original.ID).Error)
	require.True(t, retired.DeletedAt.Valid)
	require.True(t, retired.DeleteCleanupPending, "retired version remains discoverable for a full cleanup retry")
	require.NotNil(t, queue.deleteRetry)
	created, err := h.svc.repo.FindByDataSourceExternalID(h.ctx, 7, "kb-1", "ds-1", "doc-1")
	require.NoError(t, err)
	require.NotNil(t, created)
}

func TestDataSourceReplacementQueuesExactIDRetryAndAccountsOnce(t *testing.T) {
	h, db, chunks, queue := datasourceReplacementFixture(t)
	h.store.deleteErr = errors.New("disk full")
	imageInfoCalls := 0
	chunks.replaceFileChunks.imageInfo = func() []interfaces.ChunkImageInfo {
		imageInfoCalls++
		if imageInfoCalls == 1 {
			return []interfaces.ChunkImageInfo{{KnowledgeID: h.original.ID, ImageInfo: `[{"url":"local://legacy-image"}]`}}
		}
		return nil
	}
	require.NoError(t, h.svc.repo.UpdateKnowledgeColumn(h.ctx, h.original.ID, "storage_size", int64(10)))
	require.NoError(t, db.Model(&types.Tenant{}).Where("id = ?", 7).Update("storage_used", 10).Error)

	updated, err := (&DataSourceService{knowledgeService: h.svc}).ingestItem(h.ctx,
		&types.DataSource{ID: "ds-1", TenantID: 7, KnowledgeBaseID: "kb-1"},
		&types.FetchedItem{ExternalID: "doc-1", Content: []byte("new content"), FileName: "doc.md"}, nil)
	require.ErrorContains(t, err, "disk full")
	require.False(t, updated)
	require.NotNil(t, queue.deleteRetry, "failed cleanup must enqueue the retired identity for retry")
	var tombstone types.Knowledge
	require.NoError(t, db.Unscoped().First(&tombstone, "id = ?", h.original.ID).Error)
	require.True(t, tombstone.DeletedAt.Valid)
	require.True(t, tombstone.DeleteCleanupPending)

	h.store.deleteErr = nil
	require.NoError(t, h.svc.ProcessKnowledgeListDelete(h.ctx, queue.deleteRetry))
	require.Equal(t, 2, chunks.deleted, "retry reruns the idempotent chunk cleanup stage")
	require.Contains(t, h.store.deleted, "local://legacy-image",
		"retry uses the image manifest saved before the source chunks disappeared")
	var storedTenant types.Tenant
	require.NoError(t, db.First(&storedTenant, 7).Error)
	require.Zero(t, storedTenant.StorageUsed)
	require.Error(t, db.Unscoped().First(&tombstone, "id = ?", h.original.ID).Error,
		"completed retry physically removes the retired row")
}

func TestDataSourceReplacementRetriesLegacyImageDeleteFailure(t *testing.T) {
	h, db, chunks, queue := datasourceReplacementFixture(t)
	chunks.replaceFileChunks.imageInfo = func() []interfaces.ChunkImageInfo {
		return []interfaces.ChunkImageInfo{{KnowledgeID: h.original.ID, ImageInfo: `[{"url":"local://legacy-image"}]`}}
	}
	imageErr := errors.New("image blob unavailable")
	h.store.deleteErrs = map[string]error{"local://legacy-image": imageErr}
	require.NoError(t, h.svc.repo.UpdateKnowledgeColumn(h.ctx, h.original.ID, "storage_size", int64(10)))
	require.NoError(t, db.Model(&types.Tenant{}).Where("id = ?", 7).Update("storage_used", 10).Error)

	_, err := (&DataSourceService{knowledgeService: h.svc}).ingestItem(h.ctx,
		&types.DataSource{ID: "ds-1", TenantID: 7, KnowledgeBaseID: "kb-1"},
		&types.FetchedItem{ExternalID: "doc-1", Content: []byte("new content"), FileName: "doc.md"}, nil)
	require.ErrorIs(t, err, imageErr)
	require.NotNil(t, queue.deleteRetry)
	var tenant types.Tenant
	require.NoError(t, db.First(&tenant, 7).Error)
	require.EqualValues(t, 10, tenant.StorageUsed, "failed image cleanup retains pending storage accounting")

	h.store.deleteErrs = nil
	require.NoError(t, h.svc.ProcessKnowledgeListDelete(h.ctx, queue.deleteRetry))
	require.Contains(t, h.store.deleted, "local://legacy-image")
	require.NoError(t, db.First(&tenant, 7).Error)
	require.Zero(t, tenant.StorageUsed)
}

func TestDataSourceDeletionHardDeletesInFinalization(t *testing.T) {
	h, db, _, _ := datasourceReplacementFixture(t)
	require.NoError(t, h.svc.repo.UpdateKnowledgeColumn(h.ctx, h.original.ID, "storage_size", int64(10)))
	require.NoError(t, db.Model(&types.Tenant{}).Where("id = ?", 7).Update("storage_used", 10).Error)
	result := &types.SyncResult{}
	_, err := (&DataSourceService{knowledgeService: h.svc}).applyFetchedItem(h.ctx,
		&types.DataSource{ID: "ds-1", TenantID: 7, KnowledgeBaseID: "kb-1", SyncDeletions: true},
		&types.FetchedItem{ExternalID: "doc-1", IsDeleted: true}, nil, result)
	require.NoError(t, err)
	require.Equal(t, 1, result.Deleted)
	var deleted types.Knowledge
	require.Error(t, db.Unscoped().First(&deleted, "id = ?", h.original.ID).Error,
		"datasource deletion should hard-delete atomically with storage finalization")
	var tenant types.Tenant
	require.NoError(t, db.First(&tenant, 7).Error)
	require.Zero(t, tenant.StorageUsed)
}

func TestDataSourceDeletionRetryKeepsHardDeleteIntent(t *testing.T) {
	h, db, _, queue := datasourceReplacementFixture(t)
	require.NoError(t, db.Model(&types.Knowledge{}).Where("id = ?", h.original.ID).Update("file_path", "local://old-source").Error)
	require.NoError(t, h.svc.repo.UpdateKnowledgeColumn(h.ctx, h.original.ID, "storage_size", int64(10)))
	require.NoError(t, db.Model(&types.Tenant{}).Where("id = ?", 7).Update("storage_used", 10).Error)
	h.store.deleteErr = errors.New("temporary source outage")
	result := &types.SyncResult{}
	_, err := (&DataSourceService{knowledgeService: h.svc}).applyFetchedItem(h.ctx,
		&types.DataSource{ID: "ds-1", TenantID: 7, KnowledgeBaseID: "kb-1", SyncDeletions: true},
		&types.FetchedItem{ExternalID: "doc-1", IsDeleted: true}, nil, result)
	require.NoError(t, err)
	require.Equal(t, 1, result.DeletionFailed)
	require.NotNil(t, queue.deleteRetry)
	var payload types.KnowledgeListDeletePayload
	require.NoError(t, json.Unmarshal(queue.deleteRetry.Payload(), &payload))
	require.True(t, payload.HardDelete)

	h.store.deleteErr = nil
	require.NoError(t, h.svc.ProcessKnowledgeListDelete(h.ctx, queue.deleteRetry))
	var deleted types.Knowledge
	require.Error(t, db.Unscoped().First(&deleted, "id = ?", h.original.ID).Error)
	var tenant types.Tenant
	require.NoError(t, db.First(&tenant, 7).Error)
	require.Zero(t, tenant.StorageUsed)
}

func TestDataSourceSyncRecoversPendingRetirementWhenRetryEnqueueFails(t *testing.T) {
	h, db, _, queue := datasourceReplacementFixture(t)
	h.store.deleteErr = errors.New("disk full")
	queue.deleteRetryErr = errors.New("queue unavailable")
	require.NoError(t, h.svc.repo.UpdateKnowledgeColumn(h.ctx, h.original.ID, "storage_size", int64(10)))
	require.NoError(t, db.Model(&types.Tenant{}).Where("id = ?", 7).Update("storage_used", 10).Error)

	item := &types.FetchedItem{ExternalID: "doc-1", Content: []byte("new content"), FileName: "doc.md"}
	_, err := (&DataSourceService{knowledgeService: h.svc}).ingestItem(h.ctx,
		&types.DataSource{ID: "ds-1", TenantID: 7, KnowledgeBaseID: "kb-1"}, item, nil)
	require.ErrorContains(t, err, "queue unavailable")
	queue.deleteRetryErr = nil
	h.store.deleteErr = nil
	item.Content = []byte("newer content")

	_, err = (&DataSourceService{knowledgeService: h.svc}).ingestItem(h.ctx,
		&types.DataSource{ID: "ds-1", TenantID: 7, KnowledgeBaseID: "kb-1"}, item, nil)
	require.NoError(t, err)
	var storedTenant types.Tenant
	require.NoError(t, db.First(&storedTenant, 7).Error)
	require.Zero(t, storedTenant.StorageUsed)
	var retired types.Knowledge
	require.Error(t, db.Unscoped().First(&retired, "id = ?", h.original.ID).Error,
		"the next sync must fully clean and remove the previously retired row")
}

type uncertainReplacementRepo struct {
	interfaces.KnowledgeRepository
	committed bool
	failReads bool
}

func (r *uncertainReplacementRepo) ReplaceKnowledge(
	ctx context.Context, before, after *types.Knowledge, tags []string,
) error {
	if err := r.KnowledgeRepository.ReplaceKnowledge(ctx, before, after, tags); err != nil {
		return err
	}
	r.committed = true
	return errors.New("commit acknowledgement lost")
}

func (r *uncertainReplacementRepo) GetKnowledgeByID(
	ctx context.Context, tenant uint64, id string,
) (*types.Knowledge, error) {
	if r.committed && r.failReads {
		return nil, errors.New("database unavailable")
	}
	return r.KnowledgeRepository.GetKnowledgeByID(ctx, tenant, id)
}

func TestDataSourceReplacementRetainsFileOnUncertainCommit(t *testing.T) {
	for _, failReads := range []bool{false, true} {
		t.Run(map[bool]string{false: "commit confirmed", true: "reads unavailable"}[failReads], func(t *testing.T) {
			h, _, chunks, queue := datasourceReplacementFixture(t)
			h.svc.repo = &uncertainReplacementRepo{KnowledgeRepository: h.svc.repo, failReads: failReads}
			ds := &DataSourceService{knowledgeService: h.svc}
			_, err := ds.ingestItem(h.ctx, &types.DataSource{ID: "ds-1", TenantID: 7, KnowledgeBaseID: "kb-1"},
				&types.FetchedItem{ExternalID: "doc-1", Content: []byte("new content"), FileName: "doc.md"}, nil)
			require.NotContains(t, h.store.deleted, "new/file.md", "a committed row may reference this file")
			if failReads {
				require.ErrorContains(t, err, "commit acknowledgement lost")
				require.Zero(t, queue.queued)
				require.Zero(t, chunks.deleted)
			} else {
				require.NoError(t, err)
				require.Equal(t, 1, queue.queued)
				require.Equal(t, 1, chunks.deleted)
			}
		})
	}
}
