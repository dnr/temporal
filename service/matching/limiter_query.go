package matching

import (
	"context"
	"sync"
	"sync/atomic"

	enumsspb "go.temporal.io/server/api/enums/v1"
	"go.temporal.io/server/common/metrics"
	"go.temporal.io/server/common/namespace"
	"go.temporal.io/server/common/persistence"
	"go.temporal.io/server/service/matching/fc"
)

// limiterQuery implements persistence.SearchTasksQuery on top of the flow control readiness
// cache. Cached state that's fresh enough is returned directly. Otherwise, up to a budget of
// limiters are resolved by calling the concurrency service, and the results are fed into the
// readiness cache. Once the budget is used up (or on error), it returns a non-definite guess.
//
// A limiterQuery is used for a single Search call.
type limiterQuery struct {
	readiness        *fc.Readiness
	nsID             namespace.ID
	optimisticTokens int32
	metricsHandler   metrics.Handler

	budget atomic.Int32

	lock sync.Mutex
	memo map[fc.LimiterKey]*limiterQueryEntry
}

type limiterQueryEntry struct {
	done   chan struct{}
	status persistence.LimiterStatus
}

var _ persistence.SearchTasksQuery = (*limiterQuery)(nil)

func newLimiterQuery(
	readiness *fc.Readiness,
	nsID namespace.ID,
	resolveBudget int,
	optimisticTokens int32,
	metricsHandler metrics.Handler,
) *limiterQuery {
	q := &limiterQuery{
		readiness:        readiness,
		nsID:             nsID,
		optimisticTokens: optimisticTokens,
		metricsHandler:   metricsHandler,
		memo:             make(map[fc.LimiterKey]*limiterQueryEntry),
	}
	q.budget.Store(int32(resolveBudget))
	return q
}

func (q *limiterQuery) LimiterStatus(ctx context.Context, tp enumsspb.LimiterType, key string) persistence.LimiterStatus {
	k := fc.LimiterKey{Key: key, Type: tp}

	q.lock.Lock()
	if e, ok := q.memo[k]; ok {
		q.lock.Unlock()
		select {
		case <-e.done:
			return e.status
		case <-ctx.Done():
			return q.guess()
		}
	}
	e := &limiterQueryEntry{done: make(chan struct{})}
	q.memo[k] = e
	q.lock.Unlock()

	e.status = q.resolve(ctx, tp, key)
	close(e.done)
	return e.status
}

func (q *limiterQuery) resolve(ctx context.Context, tp enumsspb.LimiterType, key string) persistence.LimiterStatus {
	if tp != enumsspb.LIMITER_TYPE_CONCURRENCY {
		// We only know how to resolve concurrency limiters.
		q.record("unsupported_type")
		return q.guess()
	}
	if tokens, ok := q.readiness.CachedConcurrencyStatus(q.nsID, key); ok {
		q.record("cached")
		return persistence.LimiterStatus{Tokens: tokens, Definite: true}
	}
	if q.budget.Add(-1) < 0 {
		q.record("budget_exhausted")
		return q.guess()
	}
	tokens, err := q.readiness.ResolveConcurrencyStatus(ctx, q.nsID, key)
	if err != nil {
		q.record("error")
		return q.guess()
	}
	q.record("resolved")
	return persistence.LimiterStatus{Tokens: tokens, Definite: true}
}

func (q *limiterQuery) guess() persistence.LimiterStatus {
	return persistence.LimiterStatus{Tokens: q.optimisticTokens, Definite: false}
}

func (q *limiterQuery) record(outcome string) {
	metrics.TaskDiscoveryLimiterQueries.With(q.metricsHandler).Record(1, metrics.OutcomeTag(outcome))
}
