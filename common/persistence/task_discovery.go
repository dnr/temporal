package persistence

import (
	"context"

	commonpb "go.temporal.io/api/common/v1"
	enumspb "go.temporal.io/api/enums/v1"
	"go.temporal.io/api/serviceerror"
	enumsspb "go.temporal.io/server/api/enums/v1"
	persistencespb "go.temporal.io/server/api/persistence/v1"
)

const (
	// SearchCoverageIncomplete means Search excluded some candidate tasks based on a
	// non-definite limiter status (e.g. the query ran out of budget to resolve unknown
	// limiters), so searching again may find more tasks.
	SearchCoverageIncomplete SearchCoverage = iota
	// SearchCoveragePageFull means Search stopped because it filled the page.
	SearchCoveragePageFull
	// SearchCoverageComplete means Search considered all candidate tasks and made a definite
	// decision about each of them.
	SearchCoverageComplete
)

type (
	SearchCoverage int

	// LimiterStatus is the result of a limiter query from SearchTasksQuery.
	LimiterStatus struct {
		// Tokens is the number of tasks that may be included for this limiter. Zero means
		// exclude tasks that use this limiter.
		Tokens int32
		// Definite is false if this status is a guess, e.g. because the limiter state could
		// not be resolved (budget exhausted or error).
		Definite bool
	}

	BestEffortDeleteTaskRequest struct {
		NamespaceID string
		TaskQueue   string
		TaskType    enumspb.TaskQueueType
		Subqueue    int
		Pass        int64
		TaskID      int64
	}

	SearchTasksRequest struct {
		NamespaceID string
		TaskQueue   string
		TaskType    enumspb.TaskQueueType
		// TODO(fcidx): consider requesting multiple subqueues at once
		Subqueue int
		PageSize int
		// This request is only valid for non-fair task manager for now, so bound by task id
		// only, not pass.
		InclusiveMinTaskID int64
		// Task IDs that the caller already has loaded. The store should not return them.
		// Sorted ascending.
		ExcludeTaskIDs []int64

		Query SearchTasksQuery
	}

	SearchTasksQuery interface {
		// LimiterStatus returns the status of the requested limiter, as a number of tasks that
		// may be included. The limiter is considered in the NamespaceID in the
		// SearchTasksRequest that this query is inside.
		//
		// This may block to resolve the state of a limiter (subject to a budget managed by the
		// query implementation), so the store should call it on candidate tasks in task id
		// order. It's safe to call concurrently.
		//
		// The store should include a candidate task only if all of its limiters have tokens
		// remaining (counting tasks already included in this search). If it excludes a task
		// because of a non-Definite status, the response coverage must be Incomplete.
		LimiterStatus(ctx context.Context, tp enumsspb.LimiterType, key string) LimiterStatus
	}

	SearchTasksResponse struct {
		Tasks    []*persistencespb.AllocatedTaskInfo
		Coverage SearchCoverage
	}

	InternalSearchTasksResponse struct {
		Tasks    []*commonpb.DataBlob
		Coverage SearchCoverage
	}

	// DiscoveryTaskStore is the store-level counterpart of the discovery methods of
	// TaskManager. A TaskStore may optionally implement it; if it does, TaskManager will
	// pass calls through.
	DiscoveryTaskStore interface {
		// BestEffortDeleteTask marks a task as deleted. The store should filter deleted tasks
		// out of both Search and GetTasks results.
		BestEffortDeleteTask(ctx context.Context, request *BestEffortDeleteTaskRequest)
		// Note that Search may return partial results on error, i.e. not full page size.
		Search(ctx context.Context, request *SearchTasksRequest) (*InternalSearchTasksResponse, error)
	}
)

var errDiscoveryUnimplemented = serviceerror.NewUnimplemented("task store does not support discovery")

func (m *taskManagerImpl) BestEffortDeleteTask(ctx context.Context, request *BestEffortDeleteTaskRequest) {
	if m.discoveryStore != nil {
		m.discoveryStore.BestEffortDeleteTask(ctx, request)
	}
}

func (s SearchCoverage) String() string {
	switch s {
	case SearchCoverageIncomplete:
		return "Incomplete"
	case SearchCoveragePageFull:
		return "PageFull"
	case SearchCoverageComplete:
		return "Complete"
	default:
		return "Unknown"
	}
}

func (m *taskManagerImpl) Search(ctx context.Context, request *SearchTasksRequest) (*SearchTasksResponse, error) {
	if m.discoveryStore == nil {
		return nil, errDiscoveryUnimplemented
	}
	internalResp, err := m.discoveryStore.Search(ctx, request)
	if err != nil {
		return nil, err
	}
	tasks := make([]*persistencespb.AllocatedTaskInfo, len(internalResp.Tasks))
	for i, taskBlob := range internalResp.Tasks {
		task, err := m.serializer.TaskInfoFromBlob(taskBlob)
		if err != nil {
			return nil, serviceerror.NewUnavailablef("Search failed to deserialize task: %s", err.Error())
		}
		tasks[i] = task
	}
	return &SearchTasksResponse{Tasks: tasks, Coverage: internalResp.Coverage}, nil
}
