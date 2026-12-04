package matching

import (
	"context"
	"sync"
	"time"

	"github.com/google/uuid"
	enumspb "go.temporal.io/api/enums/v1"
	"go.temporal.io/server/common/goro"
	"go.temporal.io/server/common/metrics"
)

// Shards should be a power of 2.
const partitionCacheNumShards = 8

// How long for a full rotation of the cache.
const partitionCacheRotateInterval = time.Hour

// partitionCache is a cache of client state for task queues: partition counts learned from
// trailers, and outstanding polls for read load balancing.
// It uses a sharded map+mutex and periodic rotation for efficiency. Entries that aren't used
// for a full rotation interval are dropped.
type partitionCache struct {
	shards [partitionCacheNumShards]partitionCacheShard

	metricsHandler metrics.Handler
	rotate         *goro.Handle
}

type partitionCacheShard struct {
	lock   sync.RWMutex
	active map[string]*taskQueueState
	prev   map[string]*taskQueueState
	_      [64 - 24 - 8 - 8]byte // force to different cache lines to eliminate false sharing
}

// taskQueueState is the matching client's state for one task queue (of one type).
//
// Entries are only dropped from the cache after not being used for a full rotation interval,
// which is much longer than any RPC, so anyone holding a *taskQueueState for the duration of
// an RPC (e.g. a poll that will release its partition) can keep using it.
type taskQueueState struct {
	lock   sync.Mutex
	counts PartitionCounts // merged view from trailers (see PartitionCounts.mergeTrailer)

	lb tqLoadBalancer // outstanding polls, for read load balancing (has its own lock)
}

// newPartitionCache returns a new partitionCache. Start() must be called before using it.
func newPartitionCache(
	metricsHandler metrics.Handler,
) *partitionCache {
	return &partitionCache{
		metricsHandler: metricsHandler,
	}
}

func (c *partitionCache) Start() {
	for i := range c.shards {
		c.shards[i].rotate()
	}
	c.rotate = goro.NewHandle(context.Background()).Go(func(ctx context.Context) error {
		t := time.NewTicker(partitionCacheRotateInterval / partitionCacheNumShards)
		defer t.Stop()
		for i := 0; ; i = (i + 1) % partitionCacheNumShards {
			select {
			case <-t.C:
				c.shards[i].rotate()
				c.emitMetrics()
			case <-ctx.Done():
				return ctx.Err()
			}
		}
	})
}

func (c *partitionCache) Stop() {
	c.rotate.Cancel()
	<-c.rotate.Done()
}

func (c *partitionCache) emitMetrics() {
	totalSize := 0
	for i := range c.shards {
		totalSize += c.shards[i].size()
	}
	metrics.PartitionCacheSize.With(c.metricsHandler).Record(float64(totalSize))
}

func (*partitionCache) makeKey(
	nsid, tqname string, tqtype enumspb.TaskQueueType,
) string {
	// note we don't need delimiters to make unambiguous keys: nsid is always the same length,
	// the last byte is tqtype, and everything in between is the name.
	nsidBytes, err := uuid.Parse(nsid)
	if err != nil {
		// this shouldn't fail, but use the string form as a backup, append a 0xff to differentiate
		return nsid + string([]byte{0xff}) + tqname + string([]byte{byte(tqtype), 0xff})
	}
	return string(nsidBytes[:]) + tqname + string([]byte{byte(tqtype)})
}

func (*partitionCache) shardFromKey(key string) int {
	// mix a few bits to pick a shard
	l := len(key)
	shard := int(key[min(14, l-3)] ^ key[l-2] ^ key[l-1])
	return shard % partitionCacheNumShards
}

// get returns the state for key. If there's no state for key, it creates it if create is true,
// otherwise returns nil.
func (c *partitionCache) get(key string, create bool) *taskQueueState {
	return c.shards[c.shardFromKey(key)].get(key, create)
}

// lookup returns the partition counts for key, or the zero value if there are none.
func (c *partitionCache) lookup(key string) PartitionCounts {
	return c.get(key, false).getCounts()
}

// put replaces the partition counts for key.
func (c *partitionCache) put(key string, pc PartitionCounts) {
	if e := c.get(key, pc.Valid()); e != nil {
		e.setCounts(pc)
	}
}

func (s *partitionCacheShard) get(key string, create bool) *taskQueueState {
	s.lock.RLock()
	e := s.active[key]
	s.lock.RUnlock()
	if e != nil {
		return e
	}

	s.lock.Lock()
	defer s.lock.Unlock()
	if e = s.active[key]; e != nil {
		return e
	} else if e = s.prev[key]; e != nil {
		delete(s.prev, key) // promote to active
	} else if create {
		e = &taskQueueState{}
	} else {
		return nil
	}
	s.active[key] = e
	return e
}

func (s *partitionCacheShard) rotate() {
	s.lock.Lock()
	defer s.lock.Unlock()
	s.prev = s.active
	s.active = make(map[string]*taskQueueState)
}

func (s *partitionCacheShard) size() int {
	s.lock.RLock()
	defer s.lock.RUnlock()
	return len(s.prev) + len(s.active)
}

// getCounts returns the current partition counts. It's safe to call on a nil receiver, which
// returns the zero value.
func (e *taskQueueState) getCounts() PartitionCounts {
	if e == nil {
		return PartitionCounts{}
	}
	e.lock.Lock()
	defer e.lock.Unlock()
	return e.counts
}

// setCounts replaces the partition counts. Invalid counts mean the server disabled this
// mechanism, so they're stored as the zero value.
func (e *taskQueueState) setCounts(pc PartitionCounts) {
	if !pc.Valid() {
		pc = PartitionCounts{}
	}
	e.lock.Lock()
	defer e.lock.Unlock()
	e.counts = pc
}

// merge merges counts from a trailer (and optionally a self-report) into the current counts
// (see PartitionCounts.mergeTrailer), and returns the new value.
func (e *taskQueueState) merge(t PartitionCounts, self *SelfBacklog) PartitionCounts {
	e.lock.Lock()
	defer e.lock.Unlock()
	merged := e.counts.mergeTrailer(t, self)
	if !merged.Valid() {
		merged = PartitionCounts{}
	}
	e.counts = merged
	return merged
}

// loadBalancer returns the poll tracking state, or nil for a nil receiver.
func (e *taskQueueState) loadBalancer() *tqLoadBalancer {
	if e == nil {
		return nil
	}
	return &e.lb
}
