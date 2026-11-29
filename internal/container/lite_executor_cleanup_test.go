package container

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Tencent/WeKnora/internal/router"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/hibiken/asynq"
)

func TestLiteTaskExecutorCleanupRunsFirstAndRejectsPostShutdown(t *testing.T) {
	cleaner := NewResourceCleaner()
	var events []string
	cleaner.RegisterWithName("AntsPool", func() error {
		events = append(events, "AntsPool")
		return nil
	})

	syncExec := router.NewSyncTaskExecutor()
	started := make(chan struct{})
	cancelled := make(chan struct{})
	syncExec.RegisterHandler(types.TypeDocumentProcess, func(ctx context.Context, _ *asynq.Task) error {
		close(started)
		<-ctx.Done()
		close(cancelled)
		return ctx.Err()
	})

	registerLiteTaskExecutorCleanup(syncExec, cleaner)
	cleaner.Promote(liteTaskExecutorCleanupName)

	if _, err := syncExec.Enqueue(asynq.NewTask(types.TypeDocumentProcess, []byte(`{"knowledge_id":"k-1"}`), asynq.MaxRetry(0))); err != nil {
		t.Fatalf("enqueue: %v", err)
	}
	<-started

	var hookDone int32
	if errs := cleaner.Cleanup(context.Background()); len(errs) != 0 {
		t.Fatalf("Cleanup errs = %v", errs)
	}
	atomic.StoreInt32(&hookDone, 1)

	select {
	case <-cancelled:
	case <-time.After(time.Second):
		t.Fatal("active task context was not cancelled by ResourceCleaner")
	}

	if _, err := syncExec.Enqueue(asynq.NewTask(types.TypeDocumentProcess, []byte(`{"knowledge_id":"k-2"}`))); !errors.Is(err, router.ErrExecutorShutdown) {
		t.Fatalf("post-cleanup Enqueue err = %v, want ErrExecutorShutdown", err)
	}
	if atomic.LoadInt32(&hookDone) != 1 || len(events) != 1 || events[0] != "AntsPool" {
		t.Fatalf("unexpected cleanup sequence: %v", events)
	}
}
