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
	LimiterReadinessUnknown = iota
	LimiterReadinessReady
	LimiterReadinessBlocked
)

type (
	LimiterReadiness int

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

		Query SearchTasksQuery
	}

	SearchTasksQuery interface {
		// LimiterStatus returns the cached status for the requested limiter, which may be
		// ready, blocked, or unknown. The limiter is considered in the NamespaceID in the
		// SearchTasksRequest that this query is inside.
		// TODO(fcidx): add batch query interface
		LimiterStatus(tp enumsspb.LimiterType, key string) LimiterReadiness
	}

	SearchTasksResponse struct {
		Tasks []*persistencespb.AllocatedTaskInfo
	}

	InternalSearchTasksResponse struct {
		Tasks []*commonpb.DataBlob
	}

	// DiscoveryTaskStore is the store-level counterpart of the discovery methods of
	// TaskManager. A TaskStore may optionally implement it; if it does, TaskManager will
	// pass calls through.
	DiscoveryTaskStore interface {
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
	return &SearchTasksResponse{Tasks: tasks}, nil
}
