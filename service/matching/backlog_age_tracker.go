package matching

import (
	"time"

	"github.com/tidwall/btree"
	"go.temporal.io/server/common/util"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// backlogAgeTracker is not safe for concurrent use. The zero value is ready to use.
// Do not copy a non-empty backlogAgeTracker: copies share btree nodes.
type backlogAgeTracker struct {
	tree btree.Map[int64, int] // unix nano -> count
}

// record adds or removes a task from the tracker.
func (b *backlogAgeTracker) record(ts *timestamppb.Timestamp, delta int) {
	if ts == nil {
		return
	}

	createTime := ts.AsTime().UnixNano()
	prev, _ := b.tree.Get(createTime)
	if count := max(0, prev+delta); count == 0 {
		b.tree.Delete(createTime)
	} else {
		b.tree.Set(createTime, count)
	}
}

// oldestTime returns the time of the oldest task in this backlog, or
// the zero Time if empty.
func (b *backlogAgeTracker) oldestTime() time.Time {
	k, _, ok := b.tree.Min()
	if !ok {
		return time.Time{}
	}
	return time.Unix(0, k)
}

// minNonZeroTime returns the minimum time of a and b, ignoring zero times.
// If both a and b are zero, it returns zero.
func minNonZeroTime(a, b time.Time) time.Time {
	if a.IsZero() {
		return b
	} else if b.IsZero() {
		return a
	}
	return util.MinTime(a, b)
}
