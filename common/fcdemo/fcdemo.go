// Package fcdemo holds hooks used by the task discovery demo/visualization. Everything here is
// a no-op unless a demo driver running in the same process sets it up.
//
// TODO(fcidx): this is a demo hack, don't merge.
package fcdemo

import (
	"strings"
	"sync"
	"sync/atomic"

	taskqueuepb "go.temporal.io/api/taskqueue/v1"
	enumsspb "go.temporal.io/server/api/enums/v1"
	taskqueuespb "go.temporal.io/server/api/taskqueue/v1"
)

type (
	// Event is a structured trace event. Keys are short since there are a lot of these.
	Event map[string]any

	limitEntry struct {
		limit   int32
		version int64
	}
)

var (
	sink atomic.Pointer[func(Event)]

	limitLock     sync.Mutex
	limits        map[string]limitEntry
	limitsVersion int64

	discoveryDisabled atomic.Bool
)

// SetSink sets the function that receives trace events. Pass nil to disable.
func SetSink(f func(Event)) {
	if f == nil {
		sink.Store(nil)
	} else {
		sink.Store(&f)
	}
}

// Enabled returns true if tracing is on. Use this to avoid building events when it's off.
func Enabled() bool {
	return sink.Load() != nil
}

// Emit sends a trace event, if tracing is on.
func Emit(ev string, kv ...any) {
	f := sink.Load()
	if f == nil {
		return
	}
	e := make(Event, len(kv)/2+1)
	e["ev"] = ev
	for i := 0; i+1 < len(kv); i += 2 {
		if k, ok := kv[i].(string); ok {
			e[k] = kv[i+1]
		}
	}
	(*f)(e)
}

// TaskKey is the identity of a task used in trace events: workflow id and scheduled event id.
func TaskKey(workflowID string, scheduledEventID int64) string {
	var b strings.Builder
	b.WriteString(workflowID)
	b.WriteByte('#')
	b.WriteString(itoa(scheduledEventID))
	return b.String()
}

func itoa(i int64) string {
	if i == 0 {
		return "0"
	}
	var buf [20]byte
	n := len(buf)
	neg := i < 0
	if neg {
		i = -i
	}
	for i > 0 {
		n--
		buf[n] = byte('0' + i%10)
		i /= 10
	}
	if neg {
		n--
		buf[n] = '-'
	}
	return string(buf[n:])
}

// LimiterKeys returns the keys of the limiters in refs.
func LimiterKeys(refs []*taskqueuespb.LimiterRef) []string {
	out := make([]string, len(refs))
	for i, r := range refs {
		out[i] = r.GetKey()
	}
	return out
}

// ActivityIDPrefix marks an activity id that carries per-task limiters:
// "fclim:<key1>[,<key2>...]:<anything>". Each key becomes a per-task concurrency limiter.
const ActivityIDPrefix = "fclim:"

// LimitersFromActivityID parses per-task limiters out of a specially formatted activity id.
func LimitersFromActivityID(activityID string) []*taskqueuespb.LimiterRef {
	rest, ok := strings.CutPrefix(activityID, ActivityIDPrefix)
	if !ok {
		return nil
	}
	keys, _, _ := strings.Cut(rest, ":")
	if keys == "" {
		return nil
	}
	var out []*taskqueuespb.LimiterRef
	for k := range strings.SplitSeq(keys, ",") {
		if k == "" {
			continue
		}
		out = append(out, &taskqueuespb.LimiterRef{
			LimiterType: enumsspb.LIMITER_TYPE_CONCURRENCY,
			Key:         "demo/" + k,
		})
	}
	return out
}

// SetLimits sets concurrency limits for per-task limiters, by key (as in the activity id,
// without the "demo/" prefix). Keys not present have no limit. Each call bumps the config
// version so the new values take effect on the concurrency service.
func SetLimits(m map[string]int32) {
	limitLock.Lock()
	defer limitLock.Unlock()
	limitsVersion++
	limits = make(map[string]limitEntry, len(m))
	for k, v := range m {
		limits["demo/"+k] = limitEntry{limit: v, version: limitsVersion}
	}
}

// unlimited is what we send for keys with no limit (the concurrency service's own default).
const unlimited = 1_000_000

// ConcurrencyConfig returns the configured limit for a per-task concurrency limiter key, as a
// ConcurrencyLimit and version, or nil if the key is not a demo key or SetLimits was never
// called.
func ConcurrencyConfig(key string) (*taskqueuepb.ConcurrencyLimit, int64) {
	if !strings.HasPrefix(key, "demo/") {
		return nil, 0
	}
	limitLock.Lock()
	defer limitLock.Unlock()
	if limitsVersion == 0 {
		return nil, 0
	}
	if e, ok := limits[key]; ok {
		return &taskqueuepb.ConcurrencyLimit{ConcurrentTasks: e.limit}, e.version
	}
	return &taskqueuepb.ConcurrencyLimit{ConcurrentTasks: unlimited}, limitsVersion
}

// SetDiscoveryDisabled turns task discovery off (or back on).
func SetDiscoveryDisabled(v bool) {
	discoveryDisabled.Store(v)
}

// DiscoveryDisabled returns true if task discovery has been turned off by the demo.
func DiscoveryDisabled() bool {
	return discoveryDisabled.Load()
}

var tracedQueue atomic.Pointer[string]

// SetTracedQueue sets the (persistence) name of the task queue whose backlog-level events
// should be traced.
func SetTracedQueue(name string) {
	tracedQueue.Store(&name)
}

// TracedQueue returns true if backlog-level events for this queue should be traced.
func TracedQueue(name string) bool {
	p := tracedQueue.Load()
	return p != nil && *p == name
}
