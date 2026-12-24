package backlogdriver

import (
	"context"
	"errors"
	"time"

	"go.temporal.io/server/common/fcdemo"
	"go.temporal.io/server/common/persistence"
)

// TODO(fcidx): make these configurable
const (
	// simpleTick is how often the driver re-evaluates even without a change signal.
	simpleTick = time.Second
	// simpleResolveBudget is the number of limiters to resolve per search.
	simpleResolveBudget = 100
	// simpleMaxNonHead is the most non-head tasks we'll load per subqueue.
	simpleMaxNonHead = 1000
	// simpleExhaustedRetry is how long to wait before searching a subqueue again after a
	// search covered all candidates and found nothing (unless something changes sooner).
	//
	// TODO(fcidx): This matters a lot more than it looks. While new tasks are arriving, each
	// write changes MaxReadLevel and ends the exhausted state, so we search often. But once
	// the backlog is draining (no new tasks), nothing else wakes us when limiters free up:
	// matching only hears about releases (via readiness Wait) for limiters that have tasks
	// blocked in memory, and the ready tasks in the rest of the backlog use other limiters.
	// Completions of non-head tasks help a little (see exhaustedState.nonHead), but those are
	// counted at dispatch, not when the task finishes on the worker and releases its slot. So
	// while draining, this timeout alone paces dispatch of the eligible part of the backlog:
	// the demo showed throughput dropping to waves every 5s with the old value. 1s is better
	// but still arbitrary. This should probably be dynamic: e.g. based on observed task
	// durations or release rates, backing off only while searches keep finding nothing, or
	// using a cheap signal from the concurrency service for limiters we've excluded.
	simpleExhaustedRetry = time.Second
	// simpleErrorBackoff is how long to wait after a search error.
	simpleErrorBackoff = time.Second
)

// NewSimpleDriver returns a Driver with a simple policy:
//
// Discovery runs only while pollers are waiting. Subqueues are considered in priority order.
// A subqueue with enough eligible (not blocked) tasks loaded stops the walk: lower priorities
// aren't needed. A subqueue whose head isn't full is left to sequential loading, which also
// stops the walk. A subqueue whose head is full and mostly blocked is searched. If a search
// covers all candidates and finds nothing, the subqueue is considered exhausted for a while
// (until new tasks are written, blocked tasks change, or a timeout), and the walk falls through
// to lower priorities.
//
// Limiters are resolved pessimistically: unknown limiters (beyond the resolve budget) are
// excluded, and we search again immediately if the search was incomplete.
func NewSimpleDriver() Driver {
	return &simpleDriver{
		exhausted: make(map[int]exhaustedState),
	}
}

type (
	simpleDriver struct {
		exhausted map[int]exhaustedState
	}

	exhaustedState struct {
		until        time.Time
		maxReadLevel int64
		blocked      int
		nonHead      int
	}
)

func (d *simpleDriver) Run(ctx context.Context, b Backlog) {
	ticker := time.NewTicker(simpleTick)
	defer ticker.Stop()

	again := false
	for {
		if !again {
			select {
			case <-ctx.Done():
				return
			case <-b.Changed():
			case <-ticker.C:
			}
		}
		again = false

		snap := b.Snapshot()
		if !snap.DiscoverySupported {
			return
		}
		if fcdemo.DiscoveryDisabled() {
			// TODO(fcidx): demo hack
			continue
		}
		sq, ok := d.pick(snap, time.Now())
		if !ok {
			continue
		}

		res, err := b.Discover(ctx, DiscoverRequest{
			Subqueue:         sq.ID,
			PageSize:         min(snap.BatchSize, simpleMaxNonHead-sq.NonHead),
			ResolveBudget:    simpleResolveBudget,
			OptimisticTokens: 0,
		})
		switch {
		case errors.Is(err, ErrDiscoveryUnsupported):
			return
		case errors.Is(err, ErrBusy):
			// shouldn't happen since we're the only caller, but wait for the next signal
		case err != nil:
			if ctx.Err() != nil {
				return
			}
			d.exhausted[sq.ID] = exhaustedState{
				until:        time.Now().Add(simpleErrorBackoff),
				maxReadLevel: sq.MaxReadLevel,
				blocked:      sq.Blocked,
				nonHead:      sq.NonHead,
			}
		case res.Found > 0:
			delete(d.exhausted, sq.ID)
		case res.Coverage == persistence.SearchCoverageIncomplete:
			// Excluded some candidates due to unknown limiters, but resolved some limiters
			// in the process. Search again right away (the backlog paces searches).
			again = true
		default:
			// Covered everything and found nothing.
			d.exhausted[sq.ID] = exhaustedState{
				until:        time.Now().Add(simpleExhaustedRetry),
				maxReadLevel: sq.MaxReadLevel,
				blocked:      sq.Blocked,
				nonHead:      sq.NonHead,
			}
		}
	}
}

func (d *simpleDriver) pick(snap Snapshot, now time.Time) (SubqueueState, bool) {
	if !snap.HasWaitingPoller {
		// no demand
		return SubqueueState{}, false
	}
	for _, sq := range snap.Subqueues {
		eligible := sq.Head + sq.NonHead - sq.Blocked
		if eligible > snap.ReloadAt {
			// This level has enough ready tasks loaded; don't search here or below.
			return SubqueueState{}, false
		}
		if !sq.HasMore {
			// Nothing beyond what's loaded: fall through to lower priorities.
			continue
		}
		if !sq.HeadFull {
			// Sequential loading can make progress here.
			return SubqueueState{}, false
		}
		if sq.NonHead >= simpleMaxNonHead {
			// No room for more non-head tasks (until we can evict blocked ones).
			continue
		}
		if ex, ok := d.exhausted[sq.ID]; ok {
			// Retry early if anything changed that might make more tasks ready or findable: new
			// tasks, fewer blocked tasks, or non-head tasks dispatched (see simpleExhaustedRetry).
			if now.Before(ex.until) && sq.MaxReadLevel == ex.maxReadLevel && sq.Blocked >= ex.blocked &&
				sq.NonHead >= ex.nonHead {
				continue
			}
			delete(d.exhausted, sq.ID)
		}
		return sq, true
	}
	return SubqueueState{}, false
}
