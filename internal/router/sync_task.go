package router

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"reflect"
	"strconv"
	"sync"
	"time"
	"unsafe"

	"github.com/Tencent/WeKnora/internal/application/service"
	"github.com/Tencent/WeKnora/internal/logger"
	"github.com/Tencent/WeKnora/internal/middleware/asynqdl"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/Tencent/WeKnora/internal/types/interfaces"
	"github.com/google/uuid"
	"github.com/hibiken/asynq"
	"go.uber.org/dig"
)

// SyncTaskQueueEntry describes one active or queued document-processing task.
type SyncTaskQueueEntry struct {
	TaskID      string    `json:"task_id"`
	TaskType    string    `json:"task_type"`
	KnowledgeID string    `json:"knowledge_id,omitempty"`
	DocumentID  string    `json:"document_id,omitempty"`
	Position    int       `json:"position"`
	EnqueuedAt  time.Time `json:"enqueued_at"`
}

// SyncQueueSnapshot reports the current state of the Lite parse/OCR queue.
type SyncQueueSnapshot struct {
	Concurrency int                  `json:"concurrency"`
	Active      []SyncTaskQueueEntry `json:"active"`
	Queued      []SyncTaskQueueEntry `json:"queued"`
}

type queuedParseTask struct {
	entry          SyncTaskQueueEntry
	task           *asynq.Task
	options        syncTaskOptions
	idKey          string
	handler        func(context.Context, *asynq.Task) error
	onFinalFailure func(context.Context, *asynq.Task, error)
}

// SyncTaskExecutor executes tasks in-process without Redis.
// Used in Lite mode as a drop-in replacement for *asynq.Client.
// Heavy document parse/OCR tasks are serialized through a bounded FIFO queue
// (default concurrency 1) so 8GB deployments do not run parallel parses.
type SyncTaskExecutor struct {
	mu               sync.RWMutex
	handlers         map[string]func(context.Context, *asynq.Task) error
	pendingIDs       map[string]struct{}
	parseConcurrency int
	parseQueue       []*queuedParseTask
	activeParse      map[string]SyncTaskQueueEntry
	parseNotify      chan struct{}
	workersStarted   bool
	baseCtx          context.Context
	baseCancel       context.CancelFunc
	// onFinalFailure mirrors the asynq dead-letter callback: it runs once a
	// task exhausts its retries, so a document whose task gave up is marked
	// failed instead of spinning until the housekeeping sweep.
	onFinalFailure func(context.Context, *asynq.Task, error)
}

func resolveLiteParseConcurrency() int {
	if raw := os.Getenv("WEKU_LITE_PARSE_CONCURRENCY"); raw != "" {
		if n, err := strconv.Atoi(raw); err == nil && n > 0 {
			return n
		}
	}
	return 1
}

func isSerializedParseTask(taskType string) bool {
	switch taskType {
	case types.TypeDocumentProcess,
		types.TypeTemporaryDocumentProcess,
		types.TypeChunkExtract,
		types.TypeImageMultimodal:
		return true
	default:
		return false
	}
}

func extractKnowledgeID(payload []byte) string {
	if len(payload) == 0 {
		return ""
	}
	var obj struct {
		KnowledgeID string `json:"knowledge_id"`
	}
	if err := json.Unmarshal(payload, &obj); err == nil {
		return obj.KnowledgeID
	}
	return ""
}

func extractDocumentID(taskType string, payload []byte) string {
	if taskType != types.TypeTemporaryDocumentProcess || len(payload) == 0 {
		return ""
	}
	var obj struct {
		DocumentID string `json:"document_id"`
	}
	if err := json.Unmarshal(payload, &obj); err == nil {
		return obj.DocumentID
	}
	return ""
}

func NewSyncTaskExecutor() *SyncTaskExecutor {
	ctx, cancel := context.WithCancel(context.Background())
	return &SyncTaskExecutor{
		handlers:         make(map[string]func(context.Context, *asynq.Task) error),
		parseConcurrency: resolveLiteParseConcurrency(),
		activeParse:      make(map[string]SyncTaskQueueEntry),
		parseNotify:      make(chan struct{}, 1),
		baseCtx:          ctx,
		baseCancel:       cancel,
	}
}

// RegisterHandler registers a handler for a given task type pattern.
func (e *SyncTaskExecutor) RegisterHandler(pattern string, handler func(context.Context, *asynq.Task) error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.handlers[pattern] = handler
}

// SetFinalFailureHook installs the callback run after a task's last failed
// attempt. It receives the error of that attempt, including asynq.SkipRetry.
func (e *SyncTaskExecutor) SetFinalFailureHook(fn func(context.Context, *asynq.Task, error)) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.onFinalFailure = fn
}

// syncTaskOptions is the subset of asynq options the executor honours.
type syncTaskOptions struct {
	taskID   string
	queue    string
	delay    time.Duration
	maxRetry int
	timeout  time.Duration
	deadline time.Time
}

// resolveSyncTaskOptions merges the options given to asynq.NewTask with the
// ones given to Enqueue, the latter winning, as asynq.Client does.
//
// Unlike asynq, a task with neither Timeout nor Deadline gets no default
// timeout: Lite has always run those unbounded (large imports on a laptop),
// and the document pipeline sets its own timeouts explicitly.
func resolveSyncTaskOptions(task *asynq.Task, opts []asynq.Option) syncTaskOptions {
	resolved := syncTaskOptions{maxRetry: 25, queue: "default"} // asynq default
	all := append(append([]asynq.Option{}, asynqTaskOptions(task)...), opts...)
	for _, opt := range all {
		switch opt.Type() {
		case asynq.TaskIDOpt:
			resolved.taskID, _ = opt.Value().(string)
		case asynq.QueueOpt:
			resolved.queue, _ = opt.Value().(string)
		case asynq.ProcessInOpt:
			if d, ok := opt.Value().(time.Duration); ok {
				resolved.delay = d
			}
		case asynq.ProcessAtOpt:
			if at, ok := opt.Value().(time.Time); ok {
				resolved.delay = time.Until(at)
			}
		case asynq.MaxRetryOpt:
			if n, ok := opt.Value().(int); ok {
				resolved.maxRetry = n
			}
		case asynq.TimeoutOpt:
			if d, ok := opt.Value().(time.Duration); ok {
				resolved.timeout = d
			}
		case asynq.DeadlineOpt:
			if at, ok := opt.Value().(time.Time); ok {
				resolved.deadline = at
			}
		}
	}
	if resolved.maxRetry < 0 {
		resolved.maxRetry = 0
	}
	return resolved
}

// asynqTaskOptions returns the options passed to asynq.NewTask. asynq keeps
// them in an unexported field and only merges them inside Client.Enqueue, so
// an executor standing in for the client has to read the field itself.
// Without this, every Lite task ran with 25 retries and no timeout, since
// callers put MaxRetry / Timeout on NewTask. TestAsynqTaskOptionsReadsNewTaskOptions
// breaks if an asynq upgrade renames the field.
func asynqTaskOptions(task *asynq.Task) []asynq.Option {
	if task == nil {
		return nil
	}
	field := reflect.ValueOf(task).Elem().FieldByName("opts")
	if !field.IsValid() || field.Type() != reflect.TypeOf([]asynq.Option(nil)) {
		return nil
	}
	return *(*[]asynq.Option)(unsafe.Pointer(field.UnsafeAddr()))
}

// attemptContext bounds one attempt the way asynq does: by the task's
// Timeout, and by its Deadline when that comes first.
func (o syncTaskOptions) attemptContext(ctx context.Context) (context.Context, context.CancelFunc) {
	var deadline time.Time
	if o.timeout > 0 {
		deadline = time.Now().Add(o.timeout)
	}
	if !o.deadline.IsZero() && (deadline.IsZero() || o.deadline.Before(deadline)) {
		deadline = o.deadline
	}
	if deadline.IsZero() {
		return context.WithCancel(ctx)
	}
	return context.WithDeadline(ctx, deadline)
}

// QueueSnapshot returns a point-in-time view of active and queued parse tasks.
func (e *SyncTaskExecutor) QueueSnapshot() SyncQueueSnapshot {
	e.mu.RLock()
	defer e.mu.RUnlock()

	active := make([]SyncTaskQueueEntry, 0, len(e.activeParse))
	for _, item := range e.activeParse {
		item.Position = 0
		active = append(active, item)
	}
	queued := make([]SyncTaskQueueEntry, 0, len(e.parseQueue))
	for i, item := range e.parseQueue {
		entry := item.entry
		entry.Position = i + 1
		queued = append(queued, entry)
	}
	conc := e.parseConcurrency
	if conc <= 0 {
		conc = 1
	}
	return SyncQueueSnapshot{
		Concurrency: conc,
		Active:      active,
		Queued:      queued,
	}
}

// QueuedKnowledgeIDs satisfies the queue inspector probe used by
// HousekeepingService so Lite mode can report stall_state="queued".
// Active tasks are included for parity with the asynq inspector, which scans
// pending/scheduled/retry/active.
func (e *SyncTaskExecutor) QueuedKnowledgeIDs(_ context.Context) (map[string]struct{}, error) {
	return e.queuedIDs(func(entry SyncTaskQueueEntry) string { return entry.KnowledgeID }), nil
}

// QueuedDocumentIDs returns temporary document IDs currently queued or active in
// the Lite parse executor without conflating them with knowledge IDs.
func (e *SyncTaskExecutor) QueuedDocumentIDs(_ context.Context) (map[string]struct{}, error) {
	return e.queuedIDs(func(entry SyncTaskQueueEntry) string { return entry.DocumentID }), nil
}

func (e *SyncTaskExecutor) queuedIDs(extract func(SyncTaskQueueEntry) string) map[string]struct{} {
	e.mu.RLock()
	defer e.mu.RUnlock()

	out := make(map[string]struct{}, len(e.parseQueue)+len(e.activeParse))
	for _, item := range e.parseQueue {
		if id := extract(item.entry); id != "" {
			out[id] = struct{}{}
		}
	}
	for _, entry := range e.activeParse {
		if id := extract(entry); id != "" {
			out[id] = struct{}{}
		}
	}
	return out
}

// CancelQueuedTasksForKnowledge removes queued parse tasks referencing
// knowledgeID from the in-memory queue and releases their reserved task IDs.
// Active tasks cannot be cancelled: the checkpoint-based abort flag remains
// the stop signal for those, mirroring Lite-mode semantics.
func (e *SyncTaskExecutor) CancelQueuedTasksForKnowledge(knowledgeID string) int {
	if knowledgeID == "" {
		return 0
	}
	return e.cancelQueuedTasks(func(entry SyncTaskQueueEntry) bool {
		return entry.KnowledgeID == knowledgeID
	})
}

// CancelQueuedTasksForDocument removes queued temporary-document parse tasks
// matching documentID and releases their reserved task IDs.
func (e *SyncTaskExecutor) CancelQueuedTasksForDocument(documentID string) int {
	if documentID == "" {
		return 0
	}
	return e.cancelQueuedTasks(func(entry SyncTaskQueueEntry) bool {
		return entry.DocumentID == documentID
	})
}

func (e *SyncTaskExecutor) cancelQueuedTasks(match func(SyncTaskQueueEntry) bool) int {
	e.mu.Lock()
	defer e.mu.Unlock()

	kept := e.parseQueue[:0]
	deleted := 0
	for _, item := range e.parseQueue {
		if match(item.entry) {
			if item.idKey != "" {
				delete(e.pendingIDs, item.idKey)
			}
			deleted++
			continue
		}
		kept = append(kept, item)
	}
	e.parseQueue = kept
	return deleted
}

func (e *SyncTaskExecutor) releasePendingID(idKey string) {
	if idKey == "" {
		return
	}
	e.mu.Lock()
	delete(e.pendingIDs, idKey)
	e.mu.Unlock()
}

// Shutdown cancels in-flight and queued Lite tasks on application exit.
// Queued entries are dropped and their reserved task IDs released so a
// restart never sees stale pendingIDs conflicts.
func (e *SyncTaskExecutor) Shutdown(_ context.Context) {
	e.mu.Lock()
	cancel := e.baseCancel
	dropped := e.parseQueue
	e.parseQueue = nil
	for _, item := range dropped {
		if item.idKey != "" {
			delete(e.pendingIDs, item.idKey)
		}
	}
	e.mu.Unlock()
	if cancel != nil {
		cancel()
	}
}

func (e *SyncTaskExecutor) ensureParseWorkersLocked() {
	if e.workersStarted {
		return
	}
	e.workersStarted = true
	if e.parseNotify == nil {
		e.parseNotify = make(chan struct{}, 1)
	}
	if e.activeParse == nil {
		e.activeParse = make(map[string]SyncTaskQueueEntry)
	}
	if e.baseCtx == nil {
		e.baseCtx, e.baseCancel = context.WithCancel(context.Background())
	}
	workers := e.parseConcurrency
	if workers <= 0 {
		workers = 1
	}
	for i := 0; i < workers; i++ {
		go e.runParseWorker()
	}
}

func (e *SyncTaskExecutor) popNextParseTask() (*queuedParseTask, bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if len(e.parseQueue) == 0 {
		return nil, false
	}
	next := e.parseQueue[0]
	e.parseQueue = e.parseQueue[1:]
	e.activeParse[next.entry.TaskID] = next.entry
	return next, true
}

func (e *SyncTaskExecutor) finishActiveParseTask(taskID string) {
	e.mu.Lock()
	delete(e.activeParse, taskID)
	e.mu.Unlock()
}

func (e *SyncTaskExecutor) runParseWorker() {
	for {
		if e.baseCtx != nil && e.baseCtx.Err() != nil {
			return
		}
		item, ok := e.popNextParseTask()
		if !ok {
			select {
			case <-e.baseCtx.Done():
				return
			case <-e.parseNotify:
				continue
			}
		}
		e.runTaskItem(item.task, item.options, item.entry.TaskID, item.idKey, item.handler, item.onFinalFailure)
		e.finishActiveParseTask(item.entry.TaskID)
	}
}

// Enqueue satisfies interfaces.TaskEnqueuer.
// Heavy document parse/OCR tasks are queued through a bounded FIFO worker pool
// (default 1); lightweight tasks run immediately in a goroutine.
func (e *SyncTaskExecutor) Enqueue(task *asynq.Task, opts ...asynq.Option) (*asynq.TaskInfo, error) {
	e.mu.RLock()
	handler, ok := e.handlers[task.Type()]
	onFinalFailure := e.onFinalFailure
	e.mu.RUnlock()

	if !ok {
		return nil, fmt.Errorf("sync task executor: no handler registered for type %q", task.Type())
	}

	options := resolveSyncTaskOptions(task, opts)
	taskID := uuid.New().String()
	idKey := ""
	if options.taskID != "" {
		taskID = options.taskID
		// Task IDs stay reserved through delays and retries, matching Redis
		// queue acceptance. Queue scoping allows the same ID in another pool.
		idKey = options.queue + "\x00" + taskID
		e.mu.Lock()
		if _, exists := e.pendingIDs[idKey]; exists {
			e.mu.Unlock()
			return nil, asynq.ErrTaskIDConflict
		}
		if e.pendingIDs == nil {
			e.pendingIDs = make(map[string]struct{})
		}
		e.pendingIDs[idKey] = struct{}{}
		e.mu.Unlock()
	}
	info := &asynq.TaskInfo{
		ID:    taskID,
		Queue: "sync",
		Type:  task.Type(),
	}

	if isSerializedParseTask(task.Type()) {
		item := &queuedParseTask{
			entry: SyncTaskQueueEntry{
				TaskID:      taskID,
				TaskType:    task.Type(),
				KnowledgeID: extractKnowledgeID(task.Payload()),
				DocumentID:  extractDocumentID(task.Type(), task.Payload()),
				EnqueuedAt:  time.Now(),
			},
			task:           task,
			options:        options,
			idKey:          idKey,
			handler:        handler,
			onFinalFailure: onFinalFailure,
		}
		// A scheduled parse task waits outside the worker: sleeping inside
		// runTaskItem would occupy the single parse slot for the whole delay.
		if options.delay > 0 {
			item.options.delay = 0
			go e.enqueueParseItemAfterDelay(item, options.delay)
			return info, nil
		}
		e.enqueueParseItem(item)
		return info, nil
	}

	go e.runTaskItem(task, options, taskID, idKey, handler, onFinalFailure)
	return info, nil
}

func (e *SyncTaskExecutor) enqueueParseItem(item *queuedParseTask) {
	e.mu.Lock()
	e.ensureParseWorkersLocked()
	e.parseQueue = append(e.parseQueue, item)
	notify := e.parseNotify
	e.mu.Unlock()
	select {
	case notify <- struct{}{}:
	default:
	}
}

func (e *SyncTaskExecutor) enqueueParseItemAfterDelay(item *queuedParseTask, delay time.Duration) {
	timer := time.NewTimer(delay)
	defer timer.Stop()
	var done <-chan struct{}
	if e.baseCtx != nil {
		done = e.baseCtx.Done()
	}
	select {
	case <-timer.C:
		if done != nil {
			select {
			case <-done:
				e.releasePendingID(item.idKey)
				return
			default:
			}
		}
		e.enqueueParseItem(item)
	case <-done:
		e.releasePendingID(item.idKey)
	}
}

func (e *SyncTaskExecutor) runTaskItem(
	task *asynq.Task,
	options syncTaskOptions,
	taskID string,
	idKey string,
	handler func(context.Context, *asynq.Task) error,
	onFinalFailure func(context.Context, *asynq.Task, error),
) {
	if idKey != "" {
		defer e.releasePendingID(idKey)
	}
	// CallRecovered only covers the handler: a panic anywhere else here (or
	// in a delayed-timer path) would kill the single parse worker and strand
	// the rest of the queue. Convert any panic into the normal final-failure
	// path so the slot is freed and the worker keeps draining.
	var lastErr error
	func() {
		defer func() {
			if r := recover(); r != nil {
				lastErr = fmt.Errorf("task panicked: %v", r)
				logger.Errorf(context.Background(), "[SyncTask] Task panicked type=%s id=%s: %v",
					task.Type(), taskID, r)
			}
		}()
		lastErr = e.runTaskAttempts(task, options, taskID, handler)
	}()
	if lastErr != nil {
		e.invokeFinalFailure(task, taskID, lastErr, onFinalFailure)
	}
}

func (e *SyncTaskExecutor) runTaskAttempts(
	task *asynq.Task,
	options syncTaskOptions,
	taskID string,
	handler func(context.Context, *asynq.Task) error,
) error {
	maxRetry := options.maxRetry
	if options.delay > 0 {
		time.Sleep(options.delay)
	}

	// Tag as a background worker execution so the per-model concurrency
	// governor throttles Lite-mode ingestion/enrichment LLM calls, mirroring
	// the asynq backgroundTaskMiddleware in the Redis path.
	base := e.baseCtx
	if base == nil {
		base = context.Background()
	}
	ctx := types.WithBackgroundTask(base)
	start := time.Now()
	logger.Infof(ctx, "[SyncTask] Executing task type=%s id=%s", task.Type(), taskID)

	var lastErr error
	var attemptCtx context.Context
	for attempt := 0; attempt <= maxRetry; attempt++ {
		if attempt > 0 {
			backoff := time.Duration(attempt) * 5 * time.Second
			if backoff > 30*time.Second {
				backoff = 30 * time.Second
			}
			logger.Infof(ctx, "[SyncTask] Retrying task type=%s id=%s attempt=%d/%d backoff=%s",
				task.Type(), taskID, attempt, maxRetry, backoff)
			time.Sleep(backoff)
		}

		var cancel context.CancelFunc
		attemptCtx, cancel = options.attemptContext(types.WithTaskRetryMetadata(ctx, attempt, maxRetry))
		lastErr = asynqdl.CallRecovered(attemptCtx, task, handler)
		cancel()
		if lastErr == nil {
			logger.Infof(ctx, "[SyncTask] Task completed type=%s id=%s elapsed=%v",
				task.Type(), taskID, time.Since(start))
			return nil
		}
		if errors.Is(lastErr, asynq.SkipRetry) {
			break
		}
	}
	return lastErr
}

// invokeFinalFailure runs the dead-letter callback after the last failed
// attempt (including a recovered panic). The attempt's own context may be
// past its deadline; the callback only writes status, so give it a fresh
// bound.
func (e *SyncTaskExecutor) invokeFinalFailure(
	task *asynq.Task,
	taskID string,
	lastErr error,
	onFinalFailure func(context.Context, *asynq.Task, error),
) {
	logger.Errorf(context.Background(), "[SyncTask] Task failed (exhausted retries) type=%s id=%s err=%v",
		task.Type(), taskID, lastErr)
	if onFinalFailure == nil {
		return
	}
	cbCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	func() {
		defer func() {
			if r := recover(); r != nil {
				logger.Errorf(cbCtx, "[SyncTask] final-failure hook panicked for type=%s id=%s: %v",
					task.Type(), taskID, r)
			}
		}()
		onFinalFailure(cbCtx, task, lastErr)
	}()
}

type SyncTaskParams struct {
	dig.In

	Executor             *SyncTaskExecutor
	KnowledgeService     interfaces.KnowledgeService
	KnowledgeBaseService interfaces.KnowledgeBaseService
	TagService           interfaces.KnowledgeTagService
	DataSourceService    interfaces.DataSourceService
	SpanTracker          service.SpanTracker
	ChunkExtractor       interfaces.TaskHandler `name:"chunkExtractor"`
	DataTableSummary     interfaces.TaskHandler `name:"dataTableSummary"`
	ImageMultimodal      interfaces.TaskHandler `name:"imageMultimodal"`
	KnowledgePostProcess interfaces.TaskHandler `name:"knowledgePostProcess"`
	KnowledgeAutoTag     interfaces.TaskHandler `name:"knowledgeAutoTag"`
	KnowledgeBaseProfile interfaces.TaskHandler `name:"knowledgeBaseProfile"`
	WikiIngest           interfaces.TaskHandler `name:"wikiIngest"`
	TemporaryDocument    interfaces.TemporaryDocumentService
	MemoryService        interfaces.MemoryService
}

// RegisterSyncHandlers registers all task handlers on the SyncTaskExecutor.
// Used in Lite mode instead of RunAsynqServer.
func RegisterSyncHandlers(params SyncTaskParams) {
	// Same callback the asynq dead-letter middleware runs in standard mode.
	if failer := newDeadLetterKnowledgeFailer(params.KnowledgeService, params.SpanTracker); failer != nil {
		params.Executor.SetFinalFailureHook(failer)
	}
	params.Executor.RegisterHandler(types.TypeChunkExtract, params.ChunkExtractor.Handle)
	params.Executor.RegisterHandler(types.TypeDataTableSummary, params.DataTableSummary.Handle)
	params.Executor.RegisterHandler(types.TypeDocumentProcess, params.KnowledgeService.ProcessDocument)
	params.Executor.RegisterHandler(types.TypeTemporaryDocumentProcess, params.TemporaryDocument.Process)
	params.Executor.RegisterHandler(types.TypeManualProcess, params.KnowledgeService.ProcessManualUpdate)
	params.Executor.RegisterHandler(types.TypeFAQImport, params.KnowledgeService.ProcessFAQImport)
	params.Executor.RegisterHandler(types.TypeQuestionGeneration, params.KnowledgeService.ProcessQuestionGeneration)
	params.Executor.RegisterHandler(types.TypeSummaryGeneration, params.KnowledgeService.ProcessSummaryGeneration)
	params.Executor.RegisterHandler(types.TypeKBClone, params.KnowledgeService.ProcessKBClone)
	params.Executor.RegisterHandler(types.TypeKnowledgeMove, params.KnowledgeService.ProcessKnowledgeMove)
	params.Executor.RegisterHandler(types.TypeKnowledgeListDelete, params.KnowledgeService.ProcessKnowledgeListDelete)
	params.Executor.RegisterHandler(types.TypeKnowledgeListReparse, params.KnowledgeService.ProcessKnowledgeListReparse)
	params.Executor.RegisterHandler(types.TypeIndexDelete, params.TagService.ProcessIndexDelete)
	params.Executor.RegisterHandler(types.TypeKBDelete, params.KnowledgeBaseService.ProcessKBDelete)
	params.Executor.RegisterHandler(types.TypeImageMultimodal, params.ImageMultimodal.Handle)
	params.Executor.RegisterHandler(types.TypeKnowledgePostProcess, params.KnowledgePostProcess.Handle)
	params.Executor.RegisterHandler(types.TypeKnowledgeAutoTag, params.KnowledgeAutoTag.Handle)
	params.Executor.RegisterHandler(types.TypeKnowledgeBaseProfile, params.KnowledgeBaseProfile.Handle)
	params.Executor.RegisterHandler(types.TypeDataSourceSync, params.DataSourceService.ProcessSync)
	params.Executor.RegisterHandler(types.TypeWikiIngest, params.WikiIngest.Handle)
	params.Executor.RegisterHandler(types.TypeWikiFinalize, params.WikiIngest.Handle)
	params.Executor.RegisterHandler(types.TypeMemoryExtract, params.MemoryService.Handle)
	logger.Infof(context.Background(), "[SyncTask] All task handlers registered (Lite mode, no Redis)")
}
