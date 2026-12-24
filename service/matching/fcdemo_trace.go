package matching

// Trace hooks for the task discovery demo. See common/fcdemo.
// TODO(fcidx): this is a demo hack, don't merge.

import (
	persistencespb "go.temporal.io/server/api/persistence/v1"
	"go.temporal.io/server/common/fcdemo"
)

// demoTaskTraced returns true if we should trace events for this task: only demo tasks, i.e.
// those that have per-task limiters.
func demoTaskTraced(t *persistencespb.AllocatedTaskInfo) bool {
	return t != nil && len(t.GetData().GetLimiters()) > 0
}

func demoTaskKey(t *persistencespb.AllocatedTaskInfo) string {
	return fcdemo.TaskKey(t.GetData().GetWorkflowId(), t.GetData().GetScheduledEventId())
}

func traceTasks(ev string, tasks []*persistencespb.AllocatedTaskInfo, kv ...any) {
	if !fcdemo.Enabled() || len(tasks) == 0 {
		return
	}
	var ks []string
	var ids []int64
	for _, t := range tasks {
		if demoTaskTraced(t) {
			ks = append(ks, demoTaskKey(t))
			ids = append(ids, t.TaskId)
		}
	}
	if len(ks) == 0 {
		return
	}
	fcdemo.Emit(ev, append([]any{"ks", ks, "ids", ids}, kv...)...)
}

func traceTask(ev string, task *internalTask, kv ...any) {
	if !fcdemo.Enabled() || task == nil || !demoTaskTraced(task.event.AllocatedTaskInfo) {
		return
	}
	t := task.event.AllocatedTaskInfo
	fcdemo.Emit(ev, append([]any{"k", demoTaskKey(t), "id", t.TaskId}, kv...)...)
}

func (tr *priTaskReader) demoTraced() bool {
	return fcdemo.Enabled() && fcdemo.TracedQueue(tr.backlogMgr.queueKey().PersistenceName())
}

// call with tr.lock held
func (tr *priTaskReader) traceLevelsLocked() {
	if !tr.demoTraced() {
		return
	}
	fcdemo.Emit("levels",
		"sq", int(tr.subqueue),
		"read", tr.readLevel,
		"ack", tr.ackLevel,
		"head", tr.loadedTasks,
		"nonhead", tr.nonHead.Len(),
		"blocked", tr.blocked.n.Load(),
		"maxRead", tr.backlogMgr.db.GetMaxReadLevel(tr.subqueue),
	)
}
