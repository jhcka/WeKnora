package router

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Tencent/WeKnora/internal/types"
	"github.com/hibiken/asynq"
)

func TestSyncTaskExecutorSerializesParseQueueAndExposesVisibility(t *testing.T) {
	executor := NewSyncTaskExecutor()
	defer executor.Shutdown(context.Background())

	var activeCount int32
	var maxObserved int32
	releaseFirst := make(chan struct{})
	firstStarted := make(chan struct{})
	doneCh := make(chan string, 3)

	executor.RegisterHandler(types.TypeDocumentProcess, func(ctx context.Context, task *asynq.Task) error {
		cur := atomic.AddInt32(&activeCount, 1)
		for {
			prev := atomic.LoadInt32(&maxObserved)
			if cur <= prev || atomic.CompareAndSwapInt32(&maxObserved, prev, cur) {
				break
			}
		}
		defer atomic.AddInt32(&activeCount, -1)

		kid := extractKnowledgeID(task.Payload())
		if kid == "k-1" {
			close(firstStarted)
			<-releaseFirst
			return errors.New("broken pdf")
		}
		doneCh <- kid
		return nil
	})

	failedCh := make(chan string, 1)
	executor.SetFinalFailureHook(func(_ context.Context, task *asynq.Task, err error) {
		if err != nil {
			failedCh <- extractKnowledgeID(task.Payload())
		}
	})

	t1 := asynq.NewTask(types.TypeDocumentProcess, []byte(`{"knowledge_id":"k-1"}`), asynq.MaxRetry(0))
	t2 := asynq.NewTask(types.TypeDocumentProcess, []byte(`{"knowledge_id":"k-2"}`), asynq.MaxRetry(0))
	t3 := asynq.NewTask(types.TypeDocumentProcess, []byte(`{"knowledge_id":"k-3"}`), asynq.MaxRetry(0))

	if _, err := executor.Enqueue(t1); err != nil {
		t.Fatalf("enqueue t1: %v", err)
	}
	<-firstStarted

	if _, err := executor.Enqueue(t2); err != nil {
		t.Fatalf("enqueue t2: %v", err)
	}
	if _, err := executor.Enqueue(t3); err != nil {
		t.Fatalf("enqueue t3: %v", err)
	}

	snap := executor.QueueSnapshot()
	if snap.Concurrency != 1 {
		t.Fatalf("concurrency = %d, want 1", snap.Concurrency)
	}
	if len(snap.Active) != 1 || snap.Active[0].KnowledgeID != "k-1" {
		t.Fatalf("active = %+v, want [k-1]", snap.Active)
	}
	if len(snap.Queued) != 2 || snap.Queued[0].KnowledgeID != "k-2" || snap.Queued[1].KnowledgeID != "k-3" {
		t.Fatalf("queued = %+v, want [k-2, k-3]", snap.Queued)
	}

	queuedIDs, err := executor.QueuedKnowledgeIDs(context.Background())
	if err != nil {
		t.Fatalf("QueuedKnowledgeIDs: %v", err)
	}
	if _, ok := queuedIDs["k-2"]; !ok {
		t.Fatalf("expected k-2 in QueuedKnowledgeIDs, got %+v", queuedIDs)
	}

	close(releaseFirst)

	select {
	case got := <-failedCh:
		if got != "k-1" {
			t.Fatalf("failed = %q, want k-1", got)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for k-1 final failure")
	}

	for _, want := range []string{"k-2", "k-3"} {
		select {
		case got := <-doneCh:
			if got != want {
				t.Fatalf("completed = %q, want %q", got, want)
			}
		case <-time.After(2 * time.Second):
			t.Fatalf("timed out waiting for %s", want)
		}
	}

	if got := atomic.LoadInt32(&maxObserved); got != 1 {
		t.Fatalf("maxObserved concurrent = %d, want 1", got)
	}
}

func TestSyncTaskExecutorPanicIsolationKeepsQueueDraining(t *testing.T) {
	executor := NewSyncTaskExecutor()
	defer executor.Shutdown(context.Background())

	doneCh := make(chan string, 1)
	failedCh := make(chan string, 1)
	executor.RegisterHandler(types.TypeDocumentProcess, func(ctx context.Context, task *asynq.Task) error {
		kid := extractKnowledgeID(task.Payload())
		if kid == "k-boom" {
			panic("unexpected parse crash")
		}
		doneCh <- kid
		return nil
	})
	executor.SetFinalFailureHook(func(_ context.Context, task *asynq.Task, err error) {
		if err != nil {
			failedCh <- extractKnowledgeID(task.Payload())
		}
	})

	boom := asynq.NewTask(types.TypeDocumentProcess, []byte(`{"knowledge_id":"k-boom"}`), asynq.MaxRetry(0))
	ok := asynq.NewTask(types.TypeDocumentProcess, []byte(`{"knowledge_id":"k-ok"}`), asynq.MaxRetry(0))
	if _, err := executor.Enqueue(boom); err != nil {
		t.Fatalf("enqueue boom: %v", err)
	}
	if _, err := executor.Enqueue(ok); err != nil {
		t.Fatalf("enqueue ok: %v", err)
	}

	select {
	case got := <-failedCh:
		if got != "k-boom" {
			t.Fatalf("final failure = %q, want k-boom", got)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for k-boom final failure")
	}
	select {
	case got := <-doneCh:
		if got != "k-ok" {
			t.Fatalf("completed = %q, want k-ok", got)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("queue did not drain after a panicking task")
	}
}

func TestSyncTaskExecutorReparseFanoutRunsOutsideParseQueue(t *testing.T) {
	executor := NewSyncTaskExecutor()
	defer executor.Shutdown(context.Background())

	releaseFirst := make(chan struct{})
	firstStarted := make(chan struct{})
	reparseDone := make(chan struct{})
	executor.RegisterHandler(types.TypeDocumentProcess, func(ctx context.Context, task *asynq.Task) error {
		close(firstStarted)
		<-releaseFirst
		return nil
	})
	executor.RegisterHandler(types.TypeKnowledgeListReparse, func(ctx context.Context, task *asynq.Task) error {
		close(reparseDone)
		return nil
	})

	parse := asynq.NewTask(types.TypeDocumentProcess, []byte(`{"knowledge_id":"k-1"}`), asynq.MaxRetry(0))
	reparse := asynq.NewTask(types.TypeKnowledgeListReparse, []byte(`{"knowledge_ids":["k-1"]}`))
	if _, err := executor.Enqueue(parse); err != nil {
		t.Fatalf("enqueue parse: %v", err)
	}
	<-firstStarted
	if _, err := executor.Enqueue(reparse); err != nil {
		t.Fatalf("enqueue reparse: %v", err)
	}

	// The reparse fan-out is lightweight: it must run while the single parse
	// slot is still occupied by the blocking document task.
	select {
	case <-reparseDone:
	case <-time.After(2 * time.Second):
		t.Fatal("reparse fan-out waited behind the serialized parse queue")
	}
	close(releaseFirst)
}

func TestSyncTaskExecutorDelayDoesNotBlockWorker(t *testing.T) {
	executor := NewSyncTaskExecutor()
	defer executor.Shutdown(context.Background())

	doneCh := make(chan string, 2)
	executor.RegisterHandler(types.TypeDocumentProcess, func(ctx context.Context, task *asynq.Task) error {
		doneCh <- extractKnowledgeID(task.Payload())
		return nil
	})

	delayed := asynq.NewTask(types.TypeDocumentProcess, []byte(`{"knowledge_id":"k-slow"}`), asynq.MaxRetry(0))
	immediate := asynq.NewTask(types.TypeDocumentProcess, []byte(`{"knowledge_id":"k-fast"}`), asynq.MaxRetry(0))
	if _, err := executor.Enqueue(delayed, asynq.ProcessIn(500*time.Millisecond)); err != nil {
		t.Fatalf("enqueue delayed: %v", err)
	}
	if _, err := executor.Enqueue(immediate); err != nil {
		t.Fatalf("enqueue immediate: %v", err)
	}

	select {
	case got := <-doneCh:
		if got != "k-fast" {
			t.Fatalf("first completed = %q, want k-fast", got)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for the immediate task")
	}
	select {
	case got := <-doneCh:
		if got != "k-slow" {
			t.Fatalf("second completed = %q, want k-slow", got)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("delayed task never ran")
	}
}

func TestSyncTaskExecutorShutdownReleasesReservedIDs(t *testing.T) {
	executor := NewSyncTaskExecutor()
	defer executor.Shutdown(context.Background())

	// A queued entry still holds its reserved ID: Shutdown must release it so
	// a restart never trips over stale pendingIDs conflicts.
	executor.pendingIDs = map[string]struct{}{"default\x00dup-1": {}}
	executor.parseQueue = append(executor.parseQueue, &queuedParseTask{
		idKey: "default\x00dup-1",
		entry: SyncTaskQueueEntry{TaskID: "dup-1"},
	})
	executor.Shutdown(context.Background())
	if _, exists := executor.pendingIDs["default\x00dup-1"]; exists {
		t.Fatal("Shutdown left a queued task's reserved ID in pendingIDs")
	}
}

func TestSyncTaskExecutorShutdownReleasesDelayedReservedIDs(t *testing.T) {
	executor := NewSyncTaskExecutor()
	defer executor.Shutdown(context.Background())
	executor.RegisterHandler(types.TypeDocumentProcess, func(ctx context.Context, task *asynq.Task) error {
		return nil
	})

	delayed := asynq.NewTask(types.TypeDocumentProcess, []byte(`{"knowledge_id":"k-1"}`), asynq.MaxRetry(0))
	if _, err := executor.Enqueue(delayed, asynq.TaskID("dup-2"), asynq.ProcessIn(5*time.Second)); err != nil {
		t.Fatalf("enqueue delayed: %v", err)
	}
	executor.Shutdown(context.Background())

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		executor.mu.RLock()
		_, exists := executor.pendingIDs["default\x00dup-2"]
		executor.mu.RUnlock()
		if !exists {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("Shutdown left a delayed task's reserved ID in pendingIDs")
}

func TestLiteTaskInspectorAnswersQueueProbesAndCancelsQueued(t *testing.T) {
	executor := NewSyncTaskExecutor()
	defer executor.Shutdown(context.Background())

	releaseFirst := make(chan struct{})
	firstStarted := make(chan struct{})
	executor.RegisterHandler(types.TypeDocumentProcess, func(ctx context.Context, task *asynq.Task) error {
		kid := extractKnowledgeID(task.Payload())
		if kid == "k-1" {
			close(firstStarted)
			<-releaseFirst
		}
		return nil
	})

	inspector := NewLiteTaskInspector(executor)

	t1 := asynq.NewTask(types.TypeDocumentProcess, []byte(`{"knowledge_id":"k-1"}`), asynq.MaxRetry(0))
	t2 := asynq.NewTask(types.TypeDocumentProcess, []byte(`{"knowledge_id":"k-2"}`), asynq.MaxRetry(0))
	if _, err := executor.Enqueue(t1); err != nil {
		t.Fatalf("enqueue t1: %v", err)
	}
	<-firstStarted
	if _, err := executor.Enqueue(t2); err != nil {
		t.Fatalf("enqueue t2: %v", err)
	}

	ids, err := inspector.QueuedKnowledgeIDs(context.Background())
	if err != nil {
		t.Fatalf("QueuedKnowledgeIDs: %v", err)
	}
	if _, ok := ids["k-2"]; !ok {
		t.Fatalf("expected k-2 in inspector QueuedKnowledgeIDs, got %+v", ids)
	}
	has, err := inspector.HasQueuedTasksForKnowledge(context.Background(), "k-2")
	if err != nil || !has {
		t.Fatalf("HasQueuedTasksForKnowledge(k-2) = (%v, %v), want true", has, err)
	}

	deleted, cancelled, err := inspector.CancelTasksForKnowledge(context.Background(), "k-2")
	if err != nil || deleted != 1 || cancelled != 0 {
		t.Fatalf("CancelTasksForKnowledge = (%d, %d, %v), want (1, 0, nil)", deleted, cancelled, err)
	}
	has, err = inspector.HasQueuedTasksForKnowledge(context.Background(), "k-2")
	if err != nil || has {
		t.Fatalf("HasQueuedTasksForKnowledge(k-2) after cancel = (%v, %v), want false", has, err)
	}

	stats, supported, err := inspector.QueueStats(context.Background())
	if err != nil || !supported || len(stats) != 1 {
		t.Fatalf("QueueStats = (%+v, %v, %v), want one supported lane", stats, supported, err)
	}
	if stats[0].Active != 1 || stats[0].Pending != 0 {
		t.Fatalf("QueueStats lane = %+v, want active=1 pending=0", stats[0])
	}

	close(releaseFirst)
}
