package fc

import (
	"time"

	enumsspb "go.temporal.io/server/api/enums/v1"
)

// LimiterSource is used to recognize limiters from config sources so that they can be properly
// removed or updated when the config changes.
type LimiterSource int32

const (
	// not valid limiter
	LimiterSourceInvalid LimiterSource = iota
	// limiter came from task queue config
	LimiterSourceConfig
	// limiter came from the task itself (TaskInfo.limiters)
	LimiterSourceTask
	// future: namespace policy, etc.
)

// LimiterKey identifies one flow control limiter.
// LimiterKey is implicitly scoped to one namespace by the task that it's attached to.
type LimiterKey struct {
	Key  string
	Type enumsspb.LimiterType
}

// Limiter identifies one flow control limiter, as attached to a task, with configuration.
type Limiter struct {
	LimiterKey
	Source LimiterSource
	// Config is *taskqueuepb.ConcurrencyLimit for LIMITER_TYPE_CONCURRENCY or
	// *simplelimiter.Params for LIMITER_TYPE_LOCAL_RATE_LIMIT. These are pointers so that
	// storing them in an `any` doesn't allocate. The pointed-to values must not be modified.
	Config        any
	ConfigVersion int64
}

// fcTask is the interface that flow control needs from a task.
// *matching.internalTask implements this.
type fcTask interface {
	// Limiters returns the limiters that apply to the task. NewTx may reorder the returned
	// slice in place, so the caller must have exclusive access to it.
	Limiters() []Limiter
	PriorityAndAge() (int32, time.Time) // TODO(fc): consider moving to ReadinessCallback
}

// ReadinessCallback is something we can notify when we think the readiness state of a limiter
// may have changed.
// Note: because of how we store callbacks, the concrete type implementing ReadinessCallback
// _must_ be a pointer type. Currently it's always *matcherData (except in tests).
type ReadinessCallback interface {
	// OnReady is called when a limiter the callback was waiting on may have room for num more
	// tasks. Readiness drops the callback's registration on that limiter before calling it. It
	// should return true if it still has tasks waiting on that limiter: then readiness
	// registers it again (with the same wake priority), so it'll be woken again later.
	OnReady(key LimiterKey, num int) (stillWaiting bool)
}
