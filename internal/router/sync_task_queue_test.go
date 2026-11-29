package router

import (
	"context"
	"errors"
	"sync"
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

func TestSyncTaskExecutorSerializesTemporaryDocumentWithKnowledgeParse(t *testing.T) {
	t.Run("knowledge_then_temporary", func(t *testing.T) {
		executor := NewSyncTaskExecutor()
		defer executor.Shutdown(context.Background())

		var activeCount int32
		var maxObserved int32
		firstStarted := make(chan struct{})
		releaseFirst := make(chan struct{})
		secondStarted := make(chan struct{})
		doneCh := make(chan string, 2)

		trackConcurrency := func() func() {
			cur := atomic.AddInt32(&activeCount, 1)
			for {
				prev := atomic.LoadInt32(&maxObserved)
				if cur <= prev || atomic.CompareAndSwapInt32(&maxObserved, prev, cur) {
					break
				}
			}
			return func() { atomic.AddInt32(&activeCount, -1) }
		}

		executor.RegisterHandler(types.TypeDocumentProcess, func(ctx context.Context, task *asynq.Task) error {
			defer trackConcurrency()()
			close(firstStarted)
			<-releaseFirst
			doneCh <- "doc"
			return nil
		})
		executor.RegisterHandler(types.TypeTemporaryDocumentProcess, func(ctx context.Context, task *asynq.Task) error {
			defer trackConcurrency()()
			close(secondStarted)
			doneCh <- "temp"
			return nil
		})

		kbTask := asynq.NewTask(types.TypeDocumentProcess, []byte(`{"knowledge_id":"k-1"}`), asynq.MaxRetry(0))
		tempTask := asynq.NewTask(types.TypeTemporaryDocumentProcess, []byte(`{"tenant_id":1,"document_id":"doc-1"}`), asynq.MaxRetry(0))

		if _, err := executor.Enqueue(kbTask); err != nil {
			t.Fatalf("enqueue kbTask: %v", err)
		}
		<-firstStarted
		if _, err := executor.Enqueue(tempTask); err != nil {
			t.Fatalf("enqueue tempTask: %v", err)
		}

		select {
		case <-secondStarted:
			t.Fatal("temporary document parse ran in parallel with active knowledge parse")
		case <-time.After(100 * time.Millisecond):
		}

		snap := executor.QueueSnapshot()
		if len(snap.Active) != 1 || snap.Active[0].KnowledgeID != "k-1" {
			t.Fatalf("active = %+v, want [k-1]", snap.Active)
		}
		if len(snap.Queued) != 1 || snap.Queued[0].TaskType != types.TypeTemporaryDocumentProcess {
			t.Fatalf("queued = %+v, want temporary document task queued", snap.Queued)
		}

		close(releaseFirst)
		for _, want := range []string{"doc", "temp"} {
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
			t.Fatalf("maxObserved = %d, want 1", got)
		}
	})

	t.Run("temporary_then_temporary", func(t *testing.T) {
		executor := NewSyncTaskExecutor()
		defer executor.Shutdown(context.Background())

		var activeCount int32
		var maxObserved int32
		firstStarted := make(chan struct{})
		releaseFirst := make(chan struct{})
		secondStarted := make(chan struct{})

		executor.RegisterHandler(types.TypeTemporaryDocumentProcess, func(ctx context.Context, task *asynq.Task) error {
			cur := atomic.AddInt32(&activeCount, 1)
			for {
				prev := atomic.LoadInt32(&maxObserved)
				if cur <= prev || atomic.CompareAndSwapInt32(&maxObserved, prev, cur) {
					break
				}
			}
			defer atomic.AddInt32(&activeCount, -1)

			if extractDocumentID(task.Type(), task.Payload()) == "doc-1" {
				close(firstStarted)
				<-releaseFirst
			} else {
				close(secondStarted)
			}
			return nil
		})

		t1 := asynq.NewTask(types.TypeTemporaryDocumentProcess, []byte(`{"tenant_id":1,"document_id":"doc-1"}`), asynq.MaxRetry(0))
		t2 := asynq.NewTask(types.TypeTemporaryDocumentProcess, []byte(`{"tenant_id":1,"document_id":"doc-2"}`), asynq.MaxRetry(0))
		if _, err := executor.Enqueue(t1); err != nil {
			t.Fatalf("enqueue t1: %v", err)
		}
		<-firstStarted
		if _, err := executor.Enqueue(t2); err != nil {
			t.Fatalf("enqueue t2: %v", err)
		}

		select {
		case <-secondStarted:
			t.Fatal("second temporary document parse ran in parallel with first")
		case <-time.After(100 * time.Millisecond):
		}

		close(releaseFirst)
		select {
		case <-secondStarted:
		case <-time.After(2 * time.Second):
			t.Fatal("second temporary document never ran")
		}
		if got := atomic.LoadInt32(&maxObserved); got != 1 {
			t.Fatalf("maxObserved = %d, want 1", got)
		}
	})
}

func TestSyncTaskExecutorTemporaryDocumentIdentityDoesNotSpoofKnowledgeID(t *testing.T) {
	executor := NewSyncTaskExecutor()
	defer executor.Shutdown(context.Background())

	firstStarted := make(chan struct{})
	releaseFirst := make(chan struct{})
	ranDoc2 := make(chan struct{})
	executor.RegisterHandler(types.TypeDocumentProcess, func(ctx context.Context, task *asynq.Task) error {
		close(firstStarted)
		<-releaseFirst
		return nil
	})
	executor.RegisterHandler(types.TypeTemporaryDocumentProcess, func(ctx context.Context, task *asynq.Task) error {
		close(ranDoc2)
		return nil
	})

	blocker := asynq.NewTask(types.TypeDocumentProcess, []byte(`{"knowledge_id":"k-busy"}`), asynq.MaxRetry(0))
	tempTask := asynq.NewTask(types.TypeTemporaryDocumentProcess, []byte(`{"tenant_id":1,"document_id":"shared-id"}`), asynq.MaxRetry(0))
	if _, err := executor.Enqueue(blocker); err != nil {
		t.Fatalf("enqueue blocker: %v", err)
	}
	<-firstStarted
	if _, err := executor.Enqueue(tempTask); err != nil {
		t.Fatalf("enqueue tempTask: %v", err)
	}

	snap := executor.QueueSnapshot()
	if len(snap.Queued) != 1 {
		t.Fatalf("queued len = %d, want 1", len(snap.Queued))
	}
	if snap.Queued[0].KnowledgeID != "" {
		t.Fatalf("temporary task spoofed KnowledgeID = %q, want empty", snap.Queued[0].KnowledgeID)
	}
	if snap.Queued[0].DocumentID != "shared-id" {
		t.Fatalf("temporary task DocumentID = %q, want shared-id", snap.Queued[0].DocumentID)
	}

	kIDs, err := executor.QueuedKnowledgeIDs(context.Background())
	if err != nil {
		t.Fatalf("QueuedKnowledgeIDs: %v", err)
	}
	if _, ok := kIDs["shared-id"]; ok {
		t.Fatalf("temporary document ID leaked into QueuedKnowledgeIDs: %+v", kIDs)
	}
	if cancelled := executor.CancelQueuedTasksForKnowledge("shared-id"); cancelled != 0 {
		t.Fatalf("CancelQueuedTasksForKnowledge(shared-id) = %d, want 0", cancelled)
	}

	dIDs, err := executor.QueuedDocumentIDs(context.Background())
	if err != nil {
		t.Fatalf("QueuedDocumentIDs: %v", err)
	}
	if _, ok := dIDs["shared-id"]; !ok {
		t.Fatalf("expected shared-id in QueuedDocumentIDs, got %+v", dIDs)
	}
	if cancelled := executor.CancelQueuedTasksForDocument("shared-id"); cancelled != 1 {
		t.Fatalf("CancelQueuedTasksForDocument(shared-id) = %d, want 1", cancelled)
	}

	close(releaseFirst)
	select {
	case <-ranDoc2:
		t.Fatal("cancelled temporary document task should not have executed")
	case <-time.After(100 * time.Millisecond):
	}
}

func TestSyncTaskExecutorRejectsEnqueueAfterShutdown(t *testing.T) {
	executor := NewSyncTaskExecutor()
	var ran int32
	executor.RegisterHandler(types.TypeDocumentProcess, func(ctx context.Context, task *asynq.Task) error {
		atomic.AddInt32(&ran, 1)
		return nil
	})
	executor.RegisterHandler(types.TypeTemporaryDocumentProcess, func(ctx context.Context, task *asynq.Task) error {
		atomic.AddInt32(&ran, 1)
		return nil
	})
	executor.RegisterHandler(types.TypeKnowledgeListReparse, func(ctx context.Context, task *asynq.Task) error {
		atomic.AddInt32(&ran, 1)
		return nil
	})

	executor.Shutdown(context.Background())

	for _, tc := range []struct {
		name string
		task *asynq.Task
		opts []asynq.Option
	}{
		{
			name: "document_process",
			task: asynq.NewTask(types.TypeDocumentProcess, []byte(`{"knowledge_id":"k-lost"}`), asynq.MaxRetry(0)),
			opts: []asynq.Option{asynq.TaskID("lost-doc")},
		},
		{
			name: "delayed_document_process",
			task: asynq.NewTask(types.TypeDocumentProcess, []byte(`{"knowledge_id":"k-lost-delay"}`), asynq.MaxRetry(0)),
			opts: []asynq.Option{asynq.ProcessIn(50 * time.Millisecond), asynq.TaskID("lost-delay")},
		},
		{
			name: "temporary_document_process",
			task: asynq.NewTask(types.TypeTemporaryDocumentProcess, []byte(`{"tenant_id":1,"document_id":"d-lost"}`), asynq.MaxRetry(0)),
		},
		{
			name: "lightweight_fanout",
			task: asynq.NewTask(types.TypeKnowledgeListReparse, []byte(`{"knowledge_ids":["k-1"]}`)),
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := executor.Enqueue(tc.task, tc.opts...); !errors.Is(err, ErrExecutorShutdown) {
				t.Fatalf("Enqueue after Shutdown err = %v, want ErrExecutorShutdown", err)
			}
		})
	}

	snap := executor.QueueSnapshot()
	if len(snap.Queued) != 0 || len(snap.Active) != 0 || len(snap.Scheduled) != 0 {
		t.Fatalf("QueueSnapshot after Shutdown not empty: %+v", snap)
	}
	time.Sleep(80 * time.Millisecond)
	if got := atomic.LoadInt32(&ran); got != 0 {
		t.Fatalf("handlers ran %d times after Shutdown, want 0", got)
	}
}

func TestSyncTaskExecutorConcurrentEnqueueAndShutdown(t *testing.T) {
	for iter := 0; iter < 20; iter++ {
		executor := NewSyncTaskExecutor()
		var accepted int32
		var executed int32
		executor.RegisterHandler(types.TypeDocumentProcess, func(ctx context.Context, task *asynq.Task) error {
			atomic.AddInt32(&executed, 1)
			return nil
		})
		executor.RegisterHandler(types.TypeKnowledgeListReparse, func(ctx context.Context, task *asynq.Task) error {
			atomic.AddInt32(&executed, 1)
			return nil
		})

		var wg sync.WaitGroup
		for g := 0; g < 8; g++ {
			wg.Add(1)
			go func(id int) {
				defer wg.Done()
				for j := 0; j < 10; j++ {
					var task *asynq.Task
					if j%2 == 0 {
						task = asynq.NewTask(types.TypeDocumentProcess, []byte(`{"knowledge_id":"k-race"}`), asynq.MaxRetry(0))
					} else {
						task = asynq.NewTask(types.TypeKnowledgeListReparse, []byte(`{"knowledge_ids":["k-race"]}`))
					}
					if _, err := executor.Enqueue(task); err == nil {
						atomic.AddInt32(&accepted, 1)
					} else if !errors.Is(err, ErrExecutorShutdown) {
						t.Errorf("unexpected Enqueue error: %v", err)
					}
				}
			}(g)
		}
		time.Sleep(time.Millisecond)
		executor.Shutdown(context.Background())
		wg.Wait()

		// After Shutdown returns, no accepted task may remain stranded in queue.
		snap := executor.QueueSnapshot()
		if len(snap.Queued) != 0 || len(snap.Scheduled) != 0 || len(snap.Active) != 0 {
			t.Fatalf("iter %d: non-empty QueueSnapshot after Shutdown: %+v", iter, snap)
		}
		// Any further enqueue must fail.
		if _, err := executor.Enqueue(asynq.NewTask(types.TypeDocumentProcess, []byte(`{}`))); !errors.Is(err, ErrExecutorShutdown) {
			t.Fatalf("iter %d: post-Shutdown Enqueue err = %v", iter, err)
		}
		_ = accepted
		_ = executed
	}
}

func TestSyncTaskExecutorShutdownCancelsRetryBackoff(t *testing.T) {
	executor := NewSyncTaskExecutor()
	var attempts int32
	firstAttemptFailed := make(chan struct{})
	executor.RegisterHandler(types.TypeDocumentProcess, func(ctx context.Context, task *asynq.Task) error {
		if atomic.AddInt32(&attempts, 1) == 1 {
			close(firstAttemptFailed)
			return errors.New("transient failure")
		}
		return nil
	})

	task := asynq.NewTask(types.TypeDocumentProcess, []byte(`{"knowledge_id":"k-retry"}`), asynq.MaxRetry(3))
	if _, err := executor.Enqueue(task); err != nil {
		t.Fatalf("enqueue: %v", err)
	}
	<-firstAttemptFailed
	time.Sleep(20 * time.Millisecond)

	start := time.Now()
	executor.Shutdown(context.Background())
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Fatalf("Shutdown waited %v on retry backoff sleep", elapsed)
	}
	if got := atomic.LoadInt32(&attempts); got != 1 {
		t.Fatalf("attempts = %d, want 1 (retry must not run after Shutdown)", got)
	}
}

func TestSyncTaskExecutorShutdownRespectsContextTimeout(t *testing.T) {
	executor := NewSyncTaskExecutor()
	started := make(chan struct{})
	unblock := make(chan struct{})
	defer close(unblock)

	executor.RegisterHandler(types.TypeDocumentProcess, func(ctx context.Context, task *asynq.Task) error {
		close(started)
		<-unblock
		return nil
	})

	if _, err := executor.Enqueue(asynq.NewTask(types.TypeDocumentProcess, []byte(`{"knowledge_id":"k-stuck"}`), asynq.MaxRetry(0))); err != nil {
		t.Fatalf("enqueue: %v", err)
	}
	<-started

	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	start := time.Now()
	executor.Shutdown(ctx)
	if elapsed := time.Since(start); elapsed > 500*time.Millisecond {
		t.Fatalf("Shutdown exceeded context bound: %v", elapsed)
	}
}

func TestSyncTaskExecutorDelayedParseIsVisibleAndCancellable(t *testing.T) {
	executor := NewSyncTaskExecutor()
	defer executor.Shutdown(context.Background())
	inspector := NewLiteTaskInspector(executor)

	var delayedRan int32
	immediateDone := make(chan struct{})
	executor.RegisterHandler(types.TypeDocumentProcess, func(ctx context.Context, task *asynq.Task) error {
		kid := extractKnowledgeID(task.Payload())
		if kid == "k-delayed" {
			atomic.AddInt32(&delayedRan, 1)
			return nil
		}
		if kid == "k-immediate" {
			close(immediateDone)
		}
		return nil
	})

	delayed := asynq.NewTask(types.TypeDocumentProcess, []byte(`{"knowledge_id":"k-delayed"}`), asynq.MaxRetry(0))
	if _, err := executor.Enqueue(delayed, asynq.ProcessIn(150*time.Millisecond), asynq.TaskID("delayed-dup")); err != nil {
		t.Fatalf("enqueue delayed: %v", err)
	}

	// Duplicate TaskID must still conflict while scheduled.
	if _, err := executor.Enqueue(delayed, asynq.TaskID("delayed-dup")); !errors.Is(err, asynq.ErrTaskIDConflict) {
		t.Fatalf("duplicate delayed taskID err = %v, want ErrTaskIDConflict", err)
	}

	// Immediate task must not wait behind scheduled delay.
	immediate := asynq.NewTask(types.TypeDocumentProcess, []byte(`{"knowledge_id":"k-immediate"}`), asynq.MaxRetry(0))
	if _, err := executor.Enqueue(immediate); err != nil {
		t.Fatalf("enqueue immediate: %v", err)
	}
	select {
	case <-immediateDone:
	case <-time.After(100 * time.Millisecond):
		t.Fatal("immediate task blocked by scheduled delay")
	}

	ids, err := inspector.QueuedKnowledgeIDs(context.Background())
	if err != nil {
		t.Fatalf("QueuedKnowledgeIDs: %v", err)
	}
	if _, ok := ids["k-delayed"]; !ok {
		t.Fatalf("delayed task missing from QueuedKnowledgeIDs: %+v", ids)
	}
	has, err := inspector.HasQueuedTasksForKnowledge(context.Background(), "k-delayed")
	if err != nil || !has {
		t.Fatalf("HasQueuedTasksForKnowledge(k-delayed) = (%v, %v), want true", has, err)
	}

	snap := executor.QueueSnapshot()
	if len(snap.Scheduled) != 1 || snap.Scheduled[0].KnowledgeID != "k-delayed" {
		t.Fatalf("QueueSnapshot.Scheduled = %+v, want [k-delayed]", snap.Scheduled)
	}
	stats, supported, err := inspector.QueueStats(context.Background())
	if err != nil || !supported || len(stats) != 1 || stats[0].Scheduled != 1 || stats[0].Size < 1 {
		t.Fatalf("QueueStats = (%+v, %v, %v), want Scheduled=1", stats, supported, err)
	}

	deleted, cancelled, err := inspector.CancelTasksForKnowledge(context.Background(), "k-delayed")
	if err != nil || deleted != 1 || cancelled != 0 {
		t.Fatalf("CancelTasksForKnowledge(k-delayed) = (%d, %d, %v), want (1, 0, nil)", deleted, cancelled, err)
	}
	has, err = inspector.HasQueuedTasksForKnowledge(context.Background(), "k-delayed")
	if err != nil || has {
		t.Fatalf("HasQueuedTasksForKnowledge after cancel = (%v, %v), want false", has, err)
	}

	// Reserved TaskID must be released on cancel, allowing reuse.
	if _, err := executor.Enqueue(
		asynq.NewTask(types.TypeDocumentProcess, []byte(`{"knowledge_id":"k-reused"}`), asynq.MaxRetry(0)),
		asynq.TaskID("delayed-dup"),
	); err != nil {
		t.Fatalf("reuse cancelled TaskID: %v", err)
	}

	time.Sleep(200 * time.Millisecond)
	if got := atomic.LoadInt32(&delayedRan); got != 0 {
		t.Fatalf("cancelled delayed task executed %d times, want 0", got)
	}
}

func TestSyncTaskExecutorDelayedTemporaryDocumentVisibleAndCancellable(t *testing.T) {
	executor := NewSyncTaskExecutor()
	defer executor.Shutdown(context.Background())

	var ran int32
	executor.RegisterHandler(types.TypeTemporaryDocumentProcess, func(ctx context.Context, task *asynq.Task) error {
		atomic.AddInt32(&ran, 1)
		return nil
	})

	delayed := asynq.NewTask(types.TypeTemporaryDocumentProcess, []byte(`{"tenant_id":1,"document_id":"temp-delayed"}`), asynq.MaxRetry(0))
	if _, err := executor.Enqueue(delayed, asynq.ProcessAt(time.Now().Add(150*time.Millisecond))); err != nil {
		t.Fatalf("enqueue delayed temporary doc: %v", err)
	}

	dIDs, err := executor.QueuedDocumentIDs(context.Background())
	if err != nil {
		t.Fatalf("QueuedDocumentIDs: %v", err)
	}
	if _, ok := dIDs["temp-delayed"]; !ok {
		t.Fatalf("delayed temp doc missing from QueuedDocumentIDs: %+v", dIDs)
	}
	if got := executor.CancelQueuedTasksForDocument("temp-delayed"); got != 1 {
		t.Fatalf("CancelQueuedTasksForDocument = %d, want 1", got)
	}

	time.Sleep(200 * time.Millisecond)
	if got := atomic.LoadInt32(&ran); got != 0 {
		t.Fatalf("cancelled delayed temporary doc ran %d times, want 0", got)
	}
}
