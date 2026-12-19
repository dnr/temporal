package persistence

import (
	"context"

	enumspb "go.temporal.io/api/enums/v1"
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
		Subqueue    int
		PageSize    int
		// This request is only valid for non-fair task manager for now, so bound by task id
		// only, not pass.
		InclusiveMinTaskID int64

		Query SearchTasksQuery
	}

	SearchTasksQuery interface {
		LimiterStatus(tp enumsspb.LimiterType, key string) LimiterReadiness
	}

	SearchTasksResponse struct {
		Tasks []*persistencespb.AllocatedTaskInfo
	}

	DiscoveryTaskManager interface {
		// If possible, cheaply mark task as deleted. This should not block or do io, only
		// modify memory and flush asynchronously.
		BestEffortDeleteTask(ctx context.Context, request *BestEffortDeleteTaskRequest)
		// Search for tasks.
		Search(ctx context.Context, request *SearchTasksRequest) (*SearchTasksResponse, error)
	}
)
