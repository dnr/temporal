// Package backlogdriver defines the interface between a matching backlog (one physical task
// queue) and a driver that decides when to run task discovery on it. Matching provides the
// mechanism (counters, snapshots, and the discovery action); a Driver provides the policy.
//
// Task discovery finds tasks further out in the backlog that may be ready, when the tasks at
// the head of the backlog are blocked by per-task flow control limiters.
package backlogdriver

import (
	"context"
	"errors"

	"go.temporal.io/server/common/persistence"
)

type (
	// Driver decides when to run task discovery for one backlog.
	Driver interface {
		// Run runs the driver until ctx is canceled. It's called on its own goroutine.
		Run(ctx context.Context, b Backlog)
	}

	// Factory creates a Driver for a backlog. It may return nil to not run any driver.
	Factory func() Driver

	// Backlog is the view of a backlog that a Driver gets.
	Backlog interface {
		// Changed returns a channel that receives a value when the state of the backlog may
		// have changed. This is level-triggered: multiple changes may be merged into one
		// signal, the driver should take a new Snapshot.
		Changed() <-chan struct{}
		// Snapshot returns the current state of the backlog.
		Snapshot() Snapshot
		// Discover runs one discovery search on one subqueue, and loads the results. It
		// blocks until the search is done. Only one search may run at a time per backlog
		// (others get ErrBusy). If the task store doesn't support discovery, it returns
		// ErrDiscoveryUnsupported, now and forever.
		Discover(ctx context.Context, req DiscoverRequest) (DiscoverResult, error)
	}

	Snapshot struct {
		// Subqueues, in priority order (highest priority first).
		Subqueues []SubqueueState
		// HasWaitingPoller is true if there are pollers waiting for tasks, i.e. unmet demand.
		HasWaitingPoller bool
		// DiscoverySupported is false if discovery is disabled or known to be unsupported.
		DiscoverySupported bool
		// Config values for sequential loading.
		ReloadAt  int
		BatchSize int
	}

	SubqueueState struct {
		ID       int
		Priority int32
		// Head is the number of tasks loaded by sequential reading (and still outstanding).
		Head int
		// NonHead is the number of tasks loaded by discovery (beyond the read level).
		NonHead int
		// Blocked is the number of loaded tasks (head or non-head) that are blocked by per-task
		// limiters.
		Blocked int
		// HeadFull is true if the head has no room to load more tasks sequentially.
		HeadFull bool
		// HasMore is true if there are tasks in the backlog beyond the read level.
		HasMore bool
		// MaxReadLevel is the highest task id written to this subqueue. It changes when new
		// tasks are written.
		MaxReadLevel int64
	}

	DiscoverRequest struct {
		Subqueue int
		// PageSize is the maximum number of tasks to load.
		PageSize int
		// ResolveBudget is the maximum number of limiters whose state may be resolved by
		// calling the limiter service during the search. Limiters with fresh cached state
		// don't count against the budget.
		ResolveBudget int
		// OptimisticTokens is the number of tasks to include for a limiter whose state isn't
		// known (budget exhausted or error). Zero means exclude them.
		OptimisticTokens int32
	}

	DiscoverResult struct {
		// Found is the number of tasks loaded.
		Found    int
		Coverage persistence.SearchCoverage
	}
)

var (
	ErrDiscoveryUnsupported = errors.New("task discovery is not supported")
	ErrBusy                 = errors.New("task discovery already in progress")
)
