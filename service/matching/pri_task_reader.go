package matching

import (
	"context"
	"errors"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/tidwall/btree"
	"go.temporal.io/api/serviceerror"
	persistencespb "go.temporal.io/server/api/persistence/v1"
	"go.temporal.io/server/common"
	"go.temporal.io/server/common/backoff"
	"go.temporal.io/server/common/clock"
	"go.temporal.io/server/common/fcdemo"
	"go.temporal.io/server/common/log"
	"go.temporal.io/server/common/log/tag"
	"go.temporal.io/server/common/metrics"
	"go.temporal.io/server/common/persistence"
	serviceerrors "go.temporal.io/server/common/serviceerror"
	"go.temporal.io/server/common/softassert"
	"go.temporal.io/server/common/util"
	"golang.org/x/sync/semaphore"
)

const (
	taskReaderThrottleRetryDelay = 3 * time.Second

	concurrentAddRetries = 10
)

type (
	// blockedCounter counts tasks blocked in a matcher. The matcher updates it under its own
	// lock, so onChange must be quick and must not take matcher locks.
	blockedCounter struct {
		n        atomic.Int64
		onChange func()
	}

	priTaskReader struct {
		backlogMgr      *priBacklogManagerImpl
		subqueue        subqueueIndex
		notifyC         chan struct{} // Used as signal to notify pump of new tasks
		logger          log.Logger
		throttledLogger log.ThrottledLogger

		lock sync.Mutex

		backoffTimer *time.Timer
		retrier      backoff.Retrier

		backlogAge backlogAgeTracker

		addRetries *semaphore.Weighted

		// blocked counts tasks from this subqueue (head or non-head) that are blocked in the
		// matcher by per-task limiters.
		blocked blockedCounter

		// ack manager state
		outstandingTasks btree.Map[int64, bool] // TaskID->acked
		loadedTasks      int
		readLevel        int64 // Maximum TaskID inserted into outstandingTasks
		ackLevel         int64 // Maximum TaskID below which all tasks are acked

		// Non-head tasks: tasks loaded by discovery, with TaskID > readLevel. These are not in
		// outstandingTasks and don't count in loadedTasks, so they don't interact with ack
		// level. When readLevel advances past one that's still loaded, it's moved into
		// outstandingTasks (see absorbNonHeadLocked). When one completes while still non-head,
		// we rely on the store's best-effort delete to filter it from future reads, so we don't
		// need to remember it.
		nonHead btree.Map[int64, struct{}]

		// gc state
		inGC       bool
		gcAckLevel int64     // last ack level GCed
		lastGCTime time.Time // last time GCed
	}
)

var addErrorRetryPolicy = backoff.NewExponentialRetryPolicy(2 * time.Second).
	WithExpirationInterval(backoff.NoInterval)

func newPriTaskReader(
	backlogMgr *priBacklogManagerImpl,
	subqueue subqueueIndex,
	initialAckLevel int64,
) *priTaskReader {
	subqueueTag := tag.Int("subqueue-id", int(subqueue))
	tr := &priTaskReader{
		backlogMgr:      backlogMgr,
		subqueue:        subqueue,
		notifyC:         make(chan struct{}, 1),
		logger:          log.With(backlogMgr.logger, subqueueTag),
		throttledLogger: log.With(backlogMgr.throttledLogger, subqueueTag),
		retrier: backoff.NewRetrier(
			common.CreateReadTaskRetryPolicy(),
			clock.NewRealTimeSource(),
		),
		addRetries: semaphore.NewWeighted(concurrentAddRetries),

		// ack manager
		readLevel: initialAckLevel,
		ackLevel:  initialAckLevel,

		// gc state
		lastGCTime: time.Now(),
	}
	tr.blocked.onChange = tr.onBlockedChange
	return tr
}

func (tr *priTaskReader) onBlockedChange() {
	// More blocked tasks may mean we should load more. Let the pump decide.
	tr.SignalTaskLoading()
	tr.backlogMgr.ensureDriver()
	tr.backlogMgr.signalDriver()
}

// Start priTaskReader background goroutines.
func (tr *priTaskReader) Start() {
	go tr.getTasksPump()
}

func (c *blockedCounter) add(blocked bool) {
	if blocked {
		c.n.Add(1)
	} else {
		c.n.Add(-1)
	}
	if c.onChange != nil {
		c.onChange()
	}
}

func (tr *priTaskReader) SignalTaskLoading() {
	select {
	case tr.notifyC <- struct{}{}:
	default: // channel already has an event, don't block
	}
}

func (tr *priTaskReader) getOldestBacklogTime() time.Time {
	tr.lock.Lock()
	defer tr.lock.Unlock()
	return tr.backlogAge.oldestTime()
}

func (tr *priTaskReader) completeTask(task *internalTask, res taskResponse) {
	recordDroppedTask(tr.backlogMgr.metricsHandler, res.dropReason)

	err := res.err()

	// We can handle some transient errors by just putting the task back in the matcher to
	// match again. Note that for forwarded tasks, it's expected to get DeadlineExceeded when
	// the task doesn't match on the root after backlogTaskForwardTimeout, and also expected to
	// get errRemoteSyncMatchFailed, which is a serviceerror.Canceled error.
	if err != nil && (common.IsServiceClientTransientError(err) ||
		common.IsContextDeadlineExceededErr(err) ||
		common.IsContextCanceledErr(err) ||
		isFlowControlBlocked(err)) {
		// TODO(pri): if this was a start error (not a forwarding error): consider adding a
		// per-task backoff here, in case the error was workflow busy, we don't want to end up
		// trying the same task immediately. maybe also: after a few attempts on the same task,
		// let it get cycled to the end of the queue, in case there's some task/wf-specific
		// thing.
		traceTask("requeue", task)
		tr.addTaskToMatcher(task)
		return
	}

	// On other errors: ask backlog manager to re-spool to persistence
	if err != nil {
		if tr.backlogMgr.respoolTaskAfterError(task.event.Data) != nil {
			return // task queue will unload now
		}
	}

	tr.bestEffortDelete(task.event.TaskId)

	tr.lock.Lock()
	defer tr.lock.Unlock()

	tr.backlogAge.record(task.event.Data.CreateTime, -1)

	if _, ok := tr.nonHead.Delete(task.event.TaskId); ok {
		// Completed a non-head task. It doesn't affect ack level, but it does reduce the
		// backlog count.
		traceTask("done", task, "nonhead", true)
		tr.traceLevelsLocked()
		tr.backlogMgr.db.updateAckLevelAndBacklogStats(tr.subqueue, tr.ackLevel, -1, tr.backlogAge.oldestTime())
		tr.backlogMgr.signalDriver()
		return
	}

	numAcked := tr.ackTaskLocked(task.event.TaskId)
	traceTask("done", task, "nonhead", false)
	tr.traceLevelsLocked()

	tr.maybeGCLocked()

	if ok, _ := tr.shouldLoadLocked(); ok {
		tr.SignalTaskLoading()
	}
	tr.backlogMgr.signalDriver()

	tr.backlogMgr.db.updateAckLevelAndBacklogStats(tr.subqueue, tr.ackLevel, -numAcked, tr.backlogAge.oldestTime())
}

// nolint:revive // can simplify later
func (tr *priTaskReader) getTasksPump() {
	ctx := tr.backlogMgr.tqCtx

	tr.SignalTaskLoading() // prime pump
	for {
		select {
		case <-ctx.Done():
			return
		case <-tr.notifyC:
		}

		tr.lock.Lock()
		load, pageSize := tr.shouldLoadLocked()
		tr.lock.Unlock()
		if !load {
			// Enough loaded already, or no room. Ignore this signal. We'll get another signal
			// when tasks complete or blocked tasks change.
			continue
		}

		batch, err := tr.getTaskBatch(ctx, pageSize)
		tr.backlogMgr.signalIfFatal(err)
		if err != nil {
			// TODO: Should we ever stop retrying on db errors?
			if common.IsResourceExhausted(err) {
				tr.backoffSignal(taskReaderThrottleRetryDelay)
			} else {
				tr.backoffSignal(tr.retrier.NextBackOff(err))
			}
			continue
		}
		tr.retrier.Reset()

		if len(batch.tasks) == 0 {
			tr.setReadLevelAfterGap(batch.readLevel)
			if !batch.isReadBatchDone {
				tr.SignalTaskLoading()
			}
			continue
		}

		tr.processTaskBatch(batch.tasks)
		tr.backlogMgr.signalDriver()
		// There may be more tasks.
		tr.SignalTaskLoading()
	}
}

type getTasksBatchResponse struct {
	tasks           []*persistencespb.AllocatedTaskInfo
	readLevel       int64
	isReadBatchDone bool
}

// Returns a batch of tasks from persistence starting form current read level.
// Also return a number that can be used to update readLevel
// Also return a bool to indicate whether read is finished
func (tr *priTaskReader) getTaskBatch(ctx context.Context, pageSize int) (getTasksBatchResponse, error) {
	tr.lock.Lock()
	readLevel := tr.readLevel
	tr.lock.Unlock()

	maxReadLevel := tr.backlogMgr.db.GetMaxReadLevel(tr.subqueue)

	// counter i is used to break and let caller check whether taskqueue is still alive and needs to resume read.
	for i := 0; i < 10 && readLevel < maxReadLevel; i++ {
		upper := min(readLevel+tr.backlogMgr.config.RangeSize, maxReadLevel)
		response, err := tr.backlogMgr.db.GetTasks(
			ctx,
			tr.subqueue,
			readLevel+1,
			upper+1,
			pageSize,
		)
		if err != nil {
			return getTasksBatchResponse{}, err
		}
		// return as long as it grabs any tasks
		if len(response.Tasks) > 0 {
			return getTasksBatchResponse{tasks: response.Tasks}, nil
		}
		readLevel = upper
	}
	return getTasksBatchResponse{
		tasks:           nil,
		readLevel:       readLevel,
		isReadBatchDone: readLevel == maxReadLevel,
	}, nil // caller will update readLevel when no task grabbed
}

func (tr *priTaskReader) shouldDropTaskOnRead(t *persistencespb.AllocatedTaskInfo) bool {
	if IsTaskExpired(t) {
		// task expired when we read it
		recordDroppedTask(tr.backlogMgr.metricsHandler, dropReasonExpiredRead)
		return true
	}

	// We may race to read tasks with signalNewTasks. If it wins, we may end up seeing
	// tasks twice. In that case, we should just ignore them. If we win (based on
	// readLevel), signalNewTasks will give up and signal us.
	//
	// It's even possible for a task from signalNewTasks to be acked, and the ack level
	// advanced, before we see it here. This would show up as a task below the ack level.
	if t.TaskId <= tr.ackLevel {
		tr.throttledLogger.Info("ignoring already-acked task read from persistence",
			tag.TaskID(t.TaskId),
			tag.Any("ack-level", tr.ackLevel))
		return true
	}

	// If it was added to outstandingTasks but the ack level has not advaned over it,
	// it would show up here.
	_, found := tr.outstandingTasks.Get(t.TaskId)
	return found
}

func (tr *priTaskReader) processTaskBatch(tasks []*persistencespb.AllocatedTaskInfo) {
	tr.lock.Lock()

	tasks = slices.DeleteFunc(tasks, func(t *persistencespb.AllocatedTaskInfo) bool {
		tr.readLevel = max(tr.readLevel, t.TaskId)
		if _, ok := tr.nonHead.Get(t.TaskId); ok {
			// already loaded by discovery, absorbNonHeadLocked will move it to the head
			return true
		}
		return tr.shouldDropTaskOnRead(t)
	})

	tr.absorbNonHeadLocked()
	tr.recordNewTasksLocked(tasks)
	traceTasks("load", tasks, "src", "head", "via", "read")
	tr.traceLevelsLocked()

	tr.lock.Unlock()

	tr.addNewTasks(tasks)
}

// To add tasks to the matcher: call recordNewTasksLocked with tr.lock held, then release the
// lock and call addNewTasks. We call addTaskToMatcher outside tr.lock since it may take other
// locks to redirect the task.
func (tr *priTaskReader) recordNewTasksLocked(tasks []*persistencespb.AllocatedTaskInfo) {
	// After we get to this point, we must eventually call task.finish or
	// task.finishForwarded, which will call tr.completeTask.
	for _, t := range tasks {
		tr.outstandingTasks.Set(t.TaskId, false)
		tr.loadedTasks++
		tr.backlogAge.record(t.Data.CreateTime, 1)
	}
}

// To add tasks to the matcher: call recordNewTasksLocked with tr.lock held, then release the
// lock and call addNewTasks. We call addTaskToMatcher outside tr.lock since it may take other
// locks to redirect the task.
func (tr *priTaskReader) addNewTasks(tasks []*persistencespb.AllocatedTaskInfo) {
	for _, t := range tasks {
		task := newInternalTaskFromBacklog(t, tr.completeTask)
		task.blockedCounter = &tr.blocked
		tr.backlogMgr.setPriority(task)
		tr.addTaskToMatcher(task)
	}
}

func (tr *priTaskReader) addTaskToMatcher(task *internalTask) {
	task.resetMatcherState()
	err := tr.backlogMgr.addSpooledTask(task)
	if err == nil {
		return
	}

	if dropReason := tr.addErrorBehavior(task, err); dropReason != dropReasonUnspecified {
		task.finish(dropReason)
		return
	}
	// This should only be due to persistence problems. Retry in a new goroutine
	// to not block other tasks, up to some concurrency limit.
	if tr.addRetries.Acquire(tr.backlogMgr.tqCtx, 1) != nil {
		return
	}
	go tr.retryAddAfterError(task)
}

// addErrorBehavior takes an error from addSpooledTask and returns either:
// dropReasonUnspecified to retry the add (in a while), or another dropReason to drop the task.
// For a task of a workflow bound to a multi-session worker that the sticky queue refuses, it first asks History to
// unbind the workflow.
func (tr *priTaskReader) addErrorBehavior(task *internalTask, err error) dropReason {
	// addSpooledTask can only fail due to:
	// - the task queue is closed (errTaskQueueClosed or context.Canceled)
	// - ValidateDeployment failed (InvalidArgument)
	// - versioning wants to get a versioned queue and it can't be initialized
	// - versioning wants to re-spool the task on a different queue and that failed
	// - versioning says StickyWorkerUnavailable
	if errors.Is(err, errTaskQueueClosed) || common.IsContextCanceledErr(err) {
		// maybe we tried to add a task to a versioned queue as it was unloading, and have to
		// retry here. if tqCtx is closing, addTaskToMatcher will give up.
		return dropReasonUnspecified // retry
	}
	if _, ok := errors.AsType[*serviceerrors.StickyWorkerUnavailable](err); ok {
		sessionDirective := task.event.GetData().GetSessionDirective()
		if sessionDirective == nil {
			return dropReasonStickyWorkerUnavailable // drop the task
		}
		if sessionDirective.GetIsExclusiveWorkerAssigned() {
			// A pinned single-session workflow's task is never refused, and auto-upgrade is not supported on single-session
			// workers. An unversioned single-session workflow's task is refused once its task queue gets a Current version.
			// TODO (Shivam): such a backlogged task is dropped and the workflow stays bound when its task queue goes from
			// unversioned to versioned. Handle it with versioning and sessions (MTC-934).
			tr.throttledLogger.Warn("dropping a spooled task of a workflow bound to a single-session worker that the sticky queue refused")
			return dropReasonStickyWorkerUnavailable // drop the task
		}
		// The workflow's target version changed while this task waited on its previously bound multi-session worker's
		// queue. Unbind the workflow before dropping the task, so History sends its tasks to the normal queue, where a
		// worker on the target version binds it. A bound workflow's task has no schedule-to-start timeout, so a task
		// dropped while the workflow stays bound is never scheduled again. The task is dropped once History has unbound
		// the workflow, or will not unbind it here (a standby cluster); on any other error it is retried.
		// TODO (Shivam): This calls History inline and holds up the tasks behind this one; move it off the reader.
		unbindErr := tr.backlogMgr.unbindSession(task.event.AllocatedTaskInfo)
		if unbindDropsTask(unbindErr) || unbindStopsDrain(unbindErr) {
			return dropReasonStickyWorkerUnavailable // drop the task
		}
		tr.throttledLogger.Error("retryable error unbinding the workflow of a spooled session task", tag.Error(unbindErr))
		return dropReasonUnspecified // retry
	}
	if _, ok := errors.AsType[*serviceerror.InvalidArgument](err); ok {
		tr.throttledLogger.Error("nonretryable error processing spooled task", tag.Error(err))
		return dropReasonInvalid // drop the task
	}
	if _, ok := errors.AsType[*serviceerror.Internal](err); ok {
		tr.throttledLogger.Error("nonretryable error processing spooled task", tag.Error(err))
		return dropReasonInternalError // drop the task
	}
	// For any other error (this should be very rare), we can retry.
	tr.throttledLogger.Error("retryable error processing spooled task", tag.Error(err))
	return dropReasonUnspecified // retry
}

func (tr *priTaskReader) retryAddAfterError(task *internalTask) {
	defer tr.addRetries.Release(1)
	metrics.BufferThrottlePerTaskQueueCounter.With(tr.backlogMgr.metricsHandler).Record(1)

	// initial sleep since we just tried once
	util.InterruptibleSleep(tr.backlogMgr.tqCtx, time.Second)

	_ = backoff.ThrottleRetryContext(
		tr.backlogMgr.tqCtx,
		func(context.Context) error {
			if IsTaskExpired(task.event.AllocatedTaskInfo) {
				task.finish(dropReasonExpiredMemory)
				return nil
			}
			err := tr.backlogMgr.addSpooledTask(task)
			if err == nil {
				return nil
			}
			if dropReason := tr.addErrorBehavior(task, err); dropReason != dropReasonUnspecified {
				task.finish(dropReason)
				return nil
			}
			metrics.BufferThrottlePerTaskQueueCounter.With(tr.backlogMgr.metricsHandler).Record(1)
			return err
		},
		addErrorRetryPolicy,
		nil,
	)
}

func (tr *priTaskReader) signalNewTasks(resp subqueueCreateTasksResponse) {
	tr.lock.Lock()

	// We have to be very careful not to increment the read level past an ID that will somehow
	// end up in the database, otherwise we might lose a task. We do this by verifying that our
	// read level was equal to the previous max read level (i.e. we were at the end of the
	// queue), and then we set it to the max read level as of CreateTasks.
	// We also check that there's room in memory.
	canAddDirect := tr.readLevel == resp.maxReadLevelBefore &&
		(tr.loadedTasks+len(resp.tasks)) <= tr.backlogMgr.config.GetTasksBatchSize() &&
		!slices.ContainsFunc(resp.tasks, func(t *persistencespb.AllocatedTaskInfo) bool {
			// Because we checked readLevel, we know that getTasksPump can't have beat us to
			// adding these tasks to outstandingTasks. So they should definitely not be there.
			_, found := tr.outstandingTasks.Get(t.TaskId)
			softassert.That(tr.logger, !found, "newly-written task already present in outstanding tasks")
			return found
		})

	if !canAddDirect {
		tr.lock.Unlock()
		tr.SignalTaskLoading()
		return
	}

	tr.readLevel = resp.maxReadLevelAfter

	tr.absorbNonHeadLocked()
	tr.recordNewTasksLocked(resp.tasks)
	traceTasks("load", resp.tasks, "src", "head", "via", "write")
	tr.traceLevelsLocked()

	tr.lock.Unlock()

	tr.addNewTasks(resp.tasks)
}

func (tr *priTaskReader) backoffSignal(duration time.Duration) {
	tr.lock.Lock()
	defer tr.lock.Unlock()

	if tr.backoffTimer == nil {
		tr.backoffTimer = time.AfterFunc(duration, func() {
			tr.lock.Lock()
			defer tr.lock.Unlock()

			tr.SignalTaskLoading() // re-enqueue the event
			tr.backoffTimer = nil
		})
	}
}

// discovery

// discover searches for tasks beyond the read level that may be ready, and loads them as
// non-head tasks. It returns the number of tasks loaded and the search coverage.
func (tr *priTaskReader) discover(
	ctx context.Context,
	query persistence.SearchTasksQuery,
	pageSize int,
) (int, persistence.SearchCoverage, error) {
	db := tr.backlogMgr.db // TODO(fcidx): move into db

	tr.lock.Lock()
	readLevel := tr.readLevel
	exclude := make([]int64, 0, tr.nonHead.Len())
	tr.nonHead.Scan(func(id int64, _ struct{}) bool {
		exclude = append(exclude, id)
		return true
	})
	tr.lock.Unlock()

	res, err := db.store.Search(ctx, &persistence.SearchTasksRequest{
		NamespaceID:        db.queue.NamespaceId(),
		TaskQueue:          db.queue.PersistenceName(),
		TaskType:           db.queue.TaskType(),
		Subqueue:           int(tr.subqueue),
		PageSize:           pageSize,
		InclusiveMinTaskID: readLevel + 1,
		ExcludeTaskIDs:     exclude,
		Query:              query,
	})
	if err != nil {
		return 0, persistence.SearchCoverageIncomplete, err
	}

	tr.lock.Lock()
	tasks := slices.DeleteFunc(res.Tasks, tr.shouldDropDiscoveredTaskLocked)
	tr.recordNonHeadTasksLocked(tasks)
	traceTasks("load", tasks, "src", "nonhead", "via", "search")
	tr.traceLevelsLocked()
	tr.lock.Unlock()

	tr.addNewTasks(tasks)
	return len(tasks), res.Coverage, nil
}

// shouldDropDiscoveredTaskLocked returns true if a task returned from discovery should not be
// loaded: either sequential reading has already passed it (so it's either loaded, acked, or
// was dropped), or it's already loaded as a non-head task.
func (tr *priTaskReader) shouldDropDiscoveredTaskLocked(t *persistencespb.AllocatedTaskInfo) bool {
	if t.TaskId <= tr.readLevel {
		return true
	}
	if _, ok := tr.nonHead.Get(t.TaskId); ok {
		return true
	}
	// Leave expired tasks for sequential reading to drop.
	return IsTaskExpired(t)
}

// recordNonHeadTasksLocked is like recordNewTasksLocked for tasks loaded by discovery.
func (tr *priTaskReader) recordNonHeadTasksLocked(tasks []*persistencespb.AllocatedTaskInfo) {
	for _, t := range tasks {
		tr.nonHead.Set(t.TaskId, struct{}{})
		tr.backlogAge.record(t.Data.CreateTime, 1)
	}
}

// absorbNonHeadLocked moves non-head tasks that readLevel has advanced past into
// outstandingTasks, so that the ack level can't advance past them until they complete.
func (tr *priTaskReader) absorbNonHeadLocked() {
	for {
		id, _, ok := tr.nonHead.Min()
		if !ok || id > tr.readLevel {
			return
		}
		tr.nonHead.PopMin()
		tr.outstandingTasks.Set(id, false)
		tr.loadedTasks++
		if tr.demoTraced() {
			fcdemo.Emit("absorb", "id", id)
		}
	}
}

func (tr *priTaskReader) bestEffortDelete(taskID int64) {
	ctx := tr.backlogMgr.tqCtx
	db := tr.backlogMgr.db // FIXME: move into db
	db.store.BestEffortDeleteTask(ctx, &persistence.BestEffortDeleteTaskRequest{
		NamespaceID: db.queue.NamespaceId(),
		TaskQueue:   db.queue.PersistenceName(),
		TaskType:    db.queue.TaskType(),
		Subqueue:    int(tr.subqueue),
		TaskID:      taskID,
	})
}

// shouldLoadLocked returns true if the pump should load more tasks sequentially, and how many.
//
// We load more when the number of loaded tasks that are not blocked by per-task limiters is at
// or below ReloadAt, as long as there's room in the head for a reasonable batch. If the head
// is full of blocked tasks, we can't load more sequentially, and it's up to discovery.
func (tr *priTaskReader) shouldLoadLocked() (bool, int) {
	reloadAt := tr.backlogMgr.config.GetTasksReloadAt()
	batchSize := tr.backlogMgr.config.GetTasksBatchSize()
	if tr.eligibleLocked() > reloadAt || tr.headFullLocked() {
		return false, 0
	}
	return true, min(batchSize, tr.headRoomLocked())
}

// headRoomLocked returns how many more tasks the head may hold. The head may hold up to
// batchSize+reloadAt tasks (same as before blocked tasks were considered).
func (tr *priTaskReader) headRoomLocked() int {
	return tr.backlogMgr.config.GetTasksBatchSize() + tr.backlogMgr.config.GetTasksReloadAt() - tr.loadedTasks
}

// headFullLocked returns true if there's not enough room in the head for a reasonable batch.
func (tr *priTaskReader) headFullLocked() bool {
	return tr.headRoomLocked() < max(tr.backlogMgr.config.GetTasksReloadAt(), 1)
}

// eligibleLocked returns the number of loaded tasks (head and non-head) that aren't blocked by
// per-task limiters.
func (tr *priTaskReader) eligibleLocked() int {
	return tr.loadedTasks + tr.nonHead.Len() - int(tr.blocked.n.Load())
}

// ack manager

func (tr *priTaskReader) getLoadedTasks() int {
	tr.lock.Lock()
	defer tr.lock.Unlock()
	return tr.loadedTasks
}

// isDrained returns true if this subqueue has been fully drained:
// - We've read to the end of the queue (readLevel >= maxReadLevel)
// - No tasks are outstanding (in flight)
// Note: outstandingTasks.Len() == 0 implies loadedTasks == 0
func (tr *priTaskReader) isDrained() bool {
	tr.lock.Lock()
	defer tr.lock.Unlock()
	return tr.isDrainedLocked()
}

func (tr *priTaskReader) isDrainedLocked() bool {
	return tr.outstandingTasks.Len() == 0 && tr.readLevel >= tr.backlogMgr.db.GetMaxReadLevel(tr.subqueue)
}

func (tr *priTaskReader) ackTaskLocked(taskId int64) int64 {
	wasAlreadyAcked, found := tr.outstandingTasks.Get(taskId)
	if !softassert.That(tr.logger, found, "completed task not found in oustandingTasks") {
		return 0
	}
	if !softassert.That(tr.logger, !wasAlreadyAcked, "completed task was already acked") {
		return 0
	}

	tr.outstandingTasks.Set(taskId, true)
	tr.loadedTasks--

	// Adjust the ack level as far as we can
	var numAcked int64
	for {
		minId, acked, ok := tr.outstandingTasks.Min()
		if !ok || !acked {
			break
		}
		tr.ackLevel = minId
		tr.outstandingTasks.PopMin()
		numAcked += 1
	}

	// Also if we're completely drained, we can move the ack level up to the read level.
	if tr.isDrainedLocked() {
		tr.ackLevel = tr.readLevel
	}

	return numAcked
}

func (tr *priTaskReader) setReadLevelAfterGap(newReadLevel int64) {
	tr.lock.Lock()
	defer tr.lock.Unlock()
	if newReadLevel < tr.readLevel {
		// The levels that getTaskBatch based this call on are stale: signalNewTasks advanced
		// readLevel past the range we scanned while the read was in flight, and may have loaded
		// tasks in it. Applying the read level (or ack level) update here would move it backwards.
		//
		// Technically we don't have to do another read here: if signalNewTasks did advance read
		// level, it advanced it to the max. But that couples the logic more than desired, so just
		// defensively signal another read here.
		tr.SignalTaskLoading()
		return
	}
	tr.readLevel = newReadLevel
	tr.traceLevelsLocked()
	// There shouldn't be any loaded non-head tasks in the gap (the read would have returned
	// them), but be defensive.
	tr.absorbNonHeadLocked()
	if tr.outstandingTasks.Len() == 0 {
		// The scan found no tasks up to newReadLevel. The stale-read guard above
		// handles signalNewTasks advancing readLevel during that scan. Tasks through readLevel
		// are already acked, expired, or in outstandingTasks, so an empty map means everything
		// through newReadLevel can be acknowledged. This also advances idle queues over gaps
		// left by range ID changes.
		tr.ackLevel = newReadLevel
		// Push the updated ack level to the db. If we didn't do this here, the updated ack level
		// wouldn't reach the db until another task is written and acked, which could be far in the
		// future. This also lets the approximate backlog count reset if we've reached max read level.
		tr.backlogMgr.db.updateAckLevelAndBacklogStats(tr.subqueue, tr.ackLevel, 0, tr.backlogAge.oldestTime())
	}
}

func (tr *priTaskReader) getLevels() (readLevel, ackLevel int64) {
	tr.lock.Lock()
	defer tr.lock.Unlock()
	return tr.readLevel, tr.ackLevel
}

// gc

func (tr *priTaskReader) maybeGCLocked() {
	if !tr.shouldGCLocked() {
		return
	}
	tr.inGC = true
	tr.lastGCTime = time.Now()
	// gc in new goroutine so poller doesn't have to wait
	go tr.doGC(tr.ackLevel)
}

func (tr *priTaskReader) shouldGCLocked() bool {
	if tr.inGC {
		return false
	} else if gcGap := int(tr.ackLevel - tr.gcAckLevel); gcGap == 0 {
		return false
	} else if gcGap >= tr.backlogMgr.config.MaxTaskDeleteBatchSize() {
		return true
	}
	return time.Since(tr.lastGCTime) > tr.backlogMgr.config.TaskDeleteInterval()
}

// called in new goroutine
func (tr *priTaskReader) doGC(ackLevel int64) {
	wasComplete, err := tr.doGCAt(ackLevel)

	tr.lock.Lock()
	defer tr.lock.Unlock()

	tr.inGC = false
	if err != nil {
		return
	}
	if wasComplete {
		tr.gcAckLevel = ackLevel
	}
}

func (tr *priTaskReader) doGCAt(ackLevel int64) (bool, error) {
	batchSize := tr.backlogMgr.config.MaxTaskDeleteBatchSize()

	ctx, cancel := context.WithTimeout(tr.backlogMgr.tqCtx, ioTimeout)
	defer cancel()

	n, err := tr.backlogMgr.db.CompleteTasksLessThan(ctx, ackLevel+1, batchSize, tr.subqueue)
	if err != nil {
		tr.logger.Warn("failed to gc tasks", tag.Error(err))
		return false, err
	}

	// implementation behavior for CompleteTasksLessThan:
	// - unit test, cassandra: always return UnknownNumRowsAffected (in this case means "all")
	// - sql: return number of rows affected (should be <= batchSize)
	// if we get UnknownNumRowsAffected or a smaller number than our limit, we know we got
	// everything <= ackLevel, so we can reset ours. if not, we may have to try again.
	wasComplete := n == persistence.UnknownNumRowsAffected || n < batchSize
	return wasComplete, err
}

// finalGC does a single synchronous gc.
// Used when unloading a draining queue that won't be reloaded.
func (tr *priTaskReader) finalGC() {
	tr.lock.Lock()
	ackLevel := tr.ackLevel
	tr.lock.Unlock()
	if ackLevel == 0 {
		return
	}
	_, _ = tr.doGCAt(ackLevel)
}
