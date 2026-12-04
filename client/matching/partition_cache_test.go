package matching

import (
	"sync"
	"testing"

	"github.com/stretchr/testify/require"
	enumspb "go.temporal.io/api/enums/v1"
	"go.temporal.io/server/common/metrics"
)

// Using a fixed UUID so tests are deterministic. Must be valid UUID format for makeKey.
const testNsID = "f47ac10b-58cc-4372-a567-0e02b2c3d479"

func TestPartitionCache_BasicPutLookup(t *testing.T) {
	t.Parallel()
	c := newPartitionCache(metrics.NoopMetricsHandler)
	c.Start()
	defer c.Stop()

	key := c.makeKey(testNsID, "my-tq", enumspb.TASK_QUEUE_TYPE_WORKFLOW)
	keyb := c.makeKey(testNsID, "my-tq-b", enumspb.TASK_QUEUE_TYPE_WORKFLOW)

	pc4 := PartitionCounts{Read: 4, Write: 4}
	pc8 := PartitionCounts{Read: 8, Write: 8}

	c.put(key, pc4)
	c.put(keyb, pc8)
	require.Equal(t, pc4, c.lookup(key))
	require.Equal(t, pc8, c.lookup(keyb))

	c.put(key, pc8)
	require.Equal(t, pc8, c.lookup(key))

	// missing key
	keyc := c.makeKey(testNsID, "nonexistent", enumspb.TASK_QUEUE_TYPE_WORKFLOW)
	require.Equal(t, PartitionCounts{}, c.lookup(keyc))

	// invalid PartitionCounts clears counts
	c.put(key, PartitionCounts{Read: -3, Write: -5})
	require.Equal(t, PartitionCounts{}, c.lookup(key))
}

func TestPartitionCache_Rotate(t *testing.T) {
	t.Parallel()
	c := newPartitionCache(metrics.NoopMetricsHandler)
	c.Start()
	defer c.Stop()

	key := c.makeKey(testNsID, "my-tq", enumspb.TASK_QUEUE_TYPE_WORKFLOW)
	pc := PartitionCounts{Read: 8, Write: 8}
	c.put(key, pc)

	// Rotate the shard — entry moves to prev
	c.shards[c.shardFromKey(key)].rotate()

	// Lookup should still find it (promotes from prev to active)
	require.Equal(t, pc, c.lookup(key))

	// After promotion, rotate again — it should still be in active
	c.shards[c.shardFromKey(key)].rotate()
	require.Equal(t, pc, c.lookup(key))

	// Rotate twice without any lookup — entry should be gone
	c.shards[c.shardFromKey(key)].rotate()
	c.shards[c.shardFromKey(key)].rotate()

	require.Equal(t, PartitionCounts{}, c.lookup(key))

	// Put another value after rotate
	pc4 := PartitionCounts{Read: 4, Write: 4}
	c.put(key, pc4)

	// Lookup should find it
	require.Equal(t, pc4, c.lookup(key))
}

func TestPartitionCache_ConcurrentAccess(t *testing.T) {
	t.Parallel()
	c := newPartitionCache(metrics.NoopMetricsHandler)
	c.Start()
	defer c.Stop()

	var wg sync.WaitGroup
	for g := range 20 {
		wg.Go(func() {
			for range 1000 {
				key := c.makeKey(testNsID, "tq", enumspb.TASK_QUEUE_TYPE_WORKFLOW)
				pc := PartitionCounts{Read: int32(g + 1), Write: int32(g + 1)}
				c.put(key, pc)
				c.lookup(key)
			}
		})
	}
	wg.Wait()
	// no panic or data races detected
}

func TestPartitionCache_StatePerTaskQueue(t *testing.T) {
	t.Parallel()
	c := newPartitionCache(metrics.NoopMetricsHandler)
	c.Start()
	defer c.Stop()

	key := c.makeKey(testNsID, "my-tq", enumspb.TASK_QUEUE_TYPE_WORKFLOW)
	require.Nil(t, c.get(key, false), "get without create doesn't create state")

	s := c.get(key, true)
	require.NotNil(t, s)
	require.Same(t, s, c.get(c.makeKey(testNsID, "my-tq", enumspb.TASK_QUEUE_TYPE_WORKFLOW), false),
		"state should be based on the key content")
	require.NotSame(t, s, c.get(c.makeKey(testNsID, "my-tq", enumspb.TASK_QUEUE_TYPE_ACTIVITY), true),
		"separate state should be created for each task type")
	require.NotSame(t, s, c.get(c.makeKey(testNsID, "other-tq", enumspb.TASK_QUEUE_TYPE_WORKFLOW), true),
		"separate state should be created for each task queue")
}

func TestPartitionCache_InvalidCountsKeepPollState(t *testing.T) {
	t.Parallel()
	c := newPartitionCache(metrics.NoopMetricsHandler)
	c.Start()
	defer c.Stop()

	key := c.makeKey(testNsID, "my-tq", enumspb.TASK_QUEUE_TYPE_WORKFLOW)
	s := c.get(key, true)
	s.merge(PartitionCounts{Read: 4, Write: 4}, nil)
	s.loadBalancer().pickReadPartition(4, 4, nil, 0, 0)

	// server disables partition counts: counts are cleared, but outstanding polls are kept
	require.Equal(t, PartitionCounts{}, s.merge(PartitionCounts{}, nil))
	require.Equal(t, PartitionCounts{}, c.lookup(key))
	require.Same(t, s, c.get(key, false))
	require.Equal(t, 1, maxPollerCount(s.loadBalancer()))
}

func TestPartitionCache_RotateKeepsStateInUse(t *testing.T) {
	t.Parallel()
	c := newPartitionCache(metrics.NoopMetricsHandler)
	c.Start()
	defer c.Stop()

	key := c.makeKey(testNsID, "my-tq", enumspb.TASK_QUEUE_TYPE_WORKFLOW)
	shard := &c.shards[c.shardFromKey(key)]
	s := c.get(key, true)

	shard.rotate()
	require.Same(t, s, c.get(key, false), "used state is promoted from prev")
	shard.rotate()
	shard.rotate()
	require.Nil(t, c.get(key, false), "unused state is dropped after two rotations")
}
