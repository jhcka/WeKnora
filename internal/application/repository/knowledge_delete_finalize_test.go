package repository

import (
	"context"
	"sync"
	"testing"

	"github.com/Tencent/WeKnora/internal/types"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
)

func TestFinalizeKnowledgeDeleteConcurrentCallsDecrementStorageOnce(t *testing.T) {
	dsn := "file:" + uuid.NewString() + "?mode=memory&cache=shared"
	db, err := gorm.Open(sqlite.Open(dsn), &gorm.Config{})
	require.NoError(t, err)
	sqlDB, err := db.DB()
	require.NoError(t, err)
	sqlDB.SetMaxOpenConns(1)
	t.Cleanup(func() { _ = sqlDB.Close() })
	require.NoError(t, db.AutoMigrate(&types.Tenant{}, &types.Knowledge{}))

	ctx := context.Background()
	tenant := &types.Tenant{ID: 1, Name: "tenant", StorageUsed: 100}
	require.NoError(t, db.Create(tenant).Error)
	knowledge := &types.Knowledge{
		ID: uuid.NewString(), TenantID: tenant.ID, KnowledgeBaseID: uuid.NewString(),
		Type: "file", Title: "document.txt", StorageSize: 5,
		DeleteCleanupPending: true, DeletedAt: gorm.DeletedAt{Valid: true},
	}
	require.NoError(t, db.Unscoped().Create(knowledge).Error)

	repo := NewKnowledgeRepository(db)
	start := make(chan struct{})
	var wg sync.WaitGroup
	errs := make(chan error, 2)
	for range 2 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			errs <- repo.FinalizeKnowledgeDelete(ctx, tenant.ID, []string{knowledge.ID}, false)
		}()
	}
	close(start)
	wg.Wait()
	close(errs)
	for err := range errs {
		require.NoError(t, err)
	}

	var gotTenant types.Tenant
	require.NoError(t, db.First(&gotTenant, tenant.ID).Error)
	require.EqualValues(t, 95, gotTenant.StorageUsed)
	var gotKnowledge types.Knowledge
	require.NoError(t, db.Unscoped().First(&gotKnowledge, "id = ?", knowledge.ID).Error)
	require.False(t, gotKnowledge.DeleteCleanupPending)
}
