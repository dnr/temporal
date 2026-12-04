package matching

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/require"
	enumspb "go.temporal.io/api/enums/v1"
	"go.temporal.io/server/common/log"
	"go.temporal.io/server/common/metrics"
	"go.temporal.io/server/common/number"
	serviceerrors "go.temporal.io/server/common/serviceerror"
	"go.temporal.io/server/common/tqid"
	"google.golang.org/grpc"
	"google.golang.org/grpc/metadata"
)

// setTrailerInOpts finds the grpc.TrailerCallOption in opts and populates it.
func setTrailerInOpts(opts []grpc.CallOption, pc PartitionCounts) {
	setTrailerWithSelfInOpts(opts, pc, nil)
}

func setTrailerWithSelfInOpts(opts []grpc.CallOption, pc PartitionCounts, self *SelfBacklog) {
	v, _ := pc.encode(true, self) // trailer path (server -> client) includes backlog info
	md := metadata.Pairs(partitionCountsTrailerName, v)
	for _, opt := range opts {
		if t, ok := opt.(grpc.TrailerCallOption); ok {
			*t.TrailerAddr = md
			return
		}
	}
}

// request/response types for test
type iwpcReq struct{}
type iwpcRes struct{ value string }

func newTestCache(t *testing.T) *partitionCache {
	cache := newPartitionCache(metrics.NoopMetricsHandler)
	cache.Start()
	t.Cleanup(cache.Stop)
	return cache
}

// testPartition returns a partition-aware (root normal) partition matching the pkey used in these
// tests, so invokeWithPartitionCounts derives the same cache key internally.
func testPartition() tqid.Partition {
	return tqid.UnsafeTaskQueueFamily(testNsID, "my-tq").TaskQueue(enumspb.TASK_QUEUE_TYPE_WORKFLOW).RootPartition()
}

func TestInvokeWithPartitionCounts_CacheMissSuccess(t *testing.T) {
	t.Parallel()
	cache := newTestCache(t)

	pkey := cache.makeKey(testNsID, "my-tq", enumspb.TASK_QUEUE_TYPE_WORKFLOW)
	serverPC := PartitionCounts{Read: 4, Write: 4}

	calls := 0
	op := func(ctx context.Context, _ tqid.Partition, _ bool, pc PartitionCounts, _ *tqLoadBalancer, req *iwpcReq, opts []grpc.CallOption) (*iwpcRes, error) {
		calls++
		require.Equal(t, PartitionCounts{}, pc) // cache miss
		setTrailerInOpts(opts, serverPC)
		return &iwpcRes{value: "ok"}, nil
	}

	res, err := invokeWithPartitionCounts(context.Background(), log.NewNoopLogger(), cache, testPartition(), true, false, &iwpcReq{}, nil, op)
	require.NoError(t, err)
	require.Equal(t, "ok", res.value)
	require.Equal(t, 1, calls)

	// cache should be updated
	require.Equal(t, serverPC, cache.lookup(pkey))
}

func TestInvokeWithPartitionCounts_CacheHitSuccess(t *testing.T) {
	t.Parallel()
	cache := newTestCache(t)

	pkey := cache.makeKey(testNsID, "my-tq", enumspb.TASK_QUEUE_TYPE_WORKFLOW)
	cachedPC := PartitionCounts{Read: 4, Write: 4}
	cache.put(pkey, cachedPC)

	op := func(ctx context.Context, _ tqid.Partition, _ bool, pc PartitionCounts, _ *tqLoadBalancer, req *iwpcReq, opts []grpc.CallOption) (*iwpcRes, error) {
		require.Equal(t, cachedPC, pc)
		// server confirms same counts
		setTrailerInOpts(opts, cachedPC)
		return &iwpcRes{value: "ok"}, nil
	}

	res, err := invokeWithPartitionCounts(context.Background(), log.NewNoopLogger(), cache, testPartition(), true, false, &iwpcReq{}, nil, op)
	require.NoError(t, err)
	require.Equal(t, "ok", res.value)
	require.Equal(t, cachedPC, cache.lookup(pkey))
}

func TestInvokeWithPartitionCounts_ServerUpdatesCount(t *testing.T) {
	t.Parallel()
	cache := newTestCache(t)

	pkey := cache.makeKey(testNsID, "my-tq", enumspb.TASK_QUEUE_TYPE_WORKFLOW)
	cache.put(pkey, PartitionCounts{Read: 4, Write: 4})
	newPC := PartitionCounts{Read: 8, Write: 8}

	op := func(ctx context.Context, _ tqid.Partition, _ bool, pc PartitionCounts, _ *tqLoadBalancer, req *iwpcReq, opts []grpc.CallOption) (*iwpcRes, error) {
		// server returns different counts
		setTrailerInOpts(opts, newPC)
		return &iwpcRes{value: "ok"}, nil
	}

	_, err := invokeWithPartitionCounts(context.Background(), log.NewNoopLogger(), cache, testPartition(), true, false, &iwpcReq{}, nil, op)
	require.NoError(t, err)

	// cache should be updated
	require.Equal(t, newPC, cache.lookup(pkey))
}

func TestInvokeWithPartitionCounts_StaleRetry_Succeeds(t *testing.T) {
	t.Parallel()
	cache := newTestCache(t)

	pkey := cache.makeKey(testNsID, "my-tq", enumspb.TASK_QUEUE_TYPE_WORKFLOW)
	serverPC := PartitionCounts{Read: 8, Write: 8}

	calls := 0
	op := func(ctx context.Context, _ tqid.Partition, _ bool, pc PartitionCounts, _ *tqLoadBalancer, req *iwpcReq, opts []grpc.CallOption) (*iwpcRes, error) {
		calls++
		setTrailerInOpts(opts, serverPC)
		if calls == 1 {
			require.Equal(t, PartitionCounts{}, pc) // cache miss
			return nil, serviceerrors.NewStalePartitionCounts("stale")
		}
		require.Equal(t, serverPC, pc) // retry with updated counts
		return &iwpcRes{value: "ok"}, nil
	}

	res, err := invokeWithPartitionCounts(context.Background(), log.NewNoopLogger(), cache, testPartition(), true, false, &iwpcReq{}, nil, op)
	require.NoError(t, err)
	require.Equal(t, "ok", res.value)
	require.Equal(t, 2, calls)
	require.Equal(t, serverPC, cache.lookup(pkey))
}

func TestInvokeWithPartitionCounts_StaleRetry_Fails(t *testing.T) {
	t.Parallel()
	cache := newTestCache(t)

	serverPC := PartitionCounts{Read: 8, Write: 8}

	calls := 0
	op := func(ctx context.Context, _ tqid.Partition, _ bool, pc PartitionCounts, _ *tqLoadBalancer, req *iwpcReq, opts []grpc.CallOption) (*iwpcRes, error) {
		calls++
		setTrailerInOpts(opts, serverPC)
		if calls == 1 {
			return nil, serviceerrors.NewStalePartitionCounts("stale first")
		}
		// second attempt: different non-stale error
		return nil, errors.New("error")
	}

	_, err := invokeWithPartitionCounts(context.Background(), log.NewNoopLogger(), cache, testPartition(), true, false, &iwpcReq{}, nil, op)
	require.Error(t, err)
	require.Equal(t, 2, calls)
}

func TestInvokeWithPartitionCounts_OtherErrorNoRetry(t *testing.T) {
	t.Parallel()
	cache := newTestCache(t)

	pkey := cache.makeKey(testNsID, "my-tq", enumspb.TASK_QUEUE_TYPE_WORKFLOW)
	serverPC := PartitionCounts{Read: 4, Write: 4}

	calls := 0
	op := func(ctx context.Context, _ tqid.Partition, _ bool, pc PartitionCounts, _ *tqLoadBalancer, req *iwpcReq, opts []grpc.CallOption) (*iwpcRes, error) {
		calls++
		// even on error, server sends trailer
		setTrailerInOpts(opts, serverPC)
		return nil, errors.New("error")
	}

	_, err := invokeWithPartitionCounts(context.Background(), log.NewNoopLogger(), cache, testPartition(), true, false, &iwpcReq{}, nil, op)
	require.Error(t, err)
	require.Equal(t, 1, calls) // no retry

	// cache should still be updated from trailer
	require.Equal(t, serverPC, cache.lookup(pkey))
}

func TestInvokeWithPartitionCounts_ZeroTrailerRemovesCache(t *testing.T) {
	t.Parallel()
	cache := newTestCache(t)

	pkey := cache.makeKey(testNsID, "my-tq", enumspb.TASK_QUEUE_TYPE_WORKFLOW)
	cache.put(pkey, PartitionCounts{Read: 4, Write: 4})

	op := func(ctx context.Context, _ tqid.Partition, _ bool, pc PartitionCounts, _ *tqLoadBalancer, req *iwpcReq, opts []grpc.CallOption) (*iwpcRes, error) {
		// server signals "dynamic partitioning off"
		setTrailerInOpts(opts, PartitionCounts{Read: 0, Write: 0})
		return &iwpcRes{value: "ok"}, nil
	}

	_, err := invokeWithPartitionCounts(context.Background(), log.NewNoopLogger(), cache, testPartition(), true, false, &iwpcReq{}, nil, op)
	require.NoError(t, err)

	// cache entry should be removed
	require.Equal(t, PartitionCounts{}, cache.lookup(pkey))
}

func TestInvokeWithPartitionCounts_NoTrailerRemovesCache(t *testing.T) {
	t.Parallel()
	cache := newTestCache(t)

	pkey := cache.makeKey(testNsID, "my-tq", enumspb.TASK_QUEUE_TYPE_WORKFLOW)
	originalPC := PartitionCounts{Read: 4, Write: 4}
	cache.put(pkey, originalPC)

	op := func(ctx context.Context, _ tqid.Partition, _ bool, pc PartitionCounts, _ *tqLoadBalancer, req *iwpcReq, opts []grpc.CallOption) (*iwpcRes, error) {
		// no trailer set
		return &iwpcRes{value: "ok"}, nil
	}

	_, err := invokeWithPartitionCounts(context.Background(), log.NewNoopLogger(), cache, testPartition(), true, false, &iwpcReq{}, nil, op)
	require.NoError(t, err)

	// cache entry should be removed
	require.Equal(t, PartitionCounts{}, cache.lookup(pkey))
}

func TestInvokeWithPartitionCounts_ParseErrorRemovesCache(t *testing.T) {
	t.Parallel()
	cache := newTestCache(t)

	pkey := cache.makeKey(testNsID, "my-tq", enumspb.TASK_QUEUE_TYPE_WORKFLOW)
	originalPC := PartitionCounts{Read: 4, Write: 4}
	cache.put(pkey, originalPC)

	op := func(ctx context.Context, _ tqid.Partition, _ bool, pc PartitionCounts, _ *tqLoadBalancer, req *iwpcReq, opts []grpc.CallOption) (*iwpcRes, error) {
		for _, opt := range opts {
			if t, ok := opt.(grpc.TrailerCallOption); ok {
				*t.TrailerAddr = metadata.Pairs(partitionCountsTrailerName, "this is an invalid proto message")
			}
		}
		return &iwpcRes{value: "ok"}, nil
	}

	_, err := invokeWithPartitionCounts(context.Background(), log.NewNoopLogger(), cache, testPartition(), true, false, &iwpcReq{}, nil, op)
	require.NoError(t, err)

	// cache entry should be removed
	require.Equal(t, PartitionCounts{}, cache.lookup(pkey))
}

func TestInvokeWithPartitionCounts_OutgoingContextHasHeader(t *testing.T) {
	t.Parallel()
	cache := newTestCache(t)

	pkey := cache.makeKey(testNsID, "my-tq", enumspb.TASK_QUEUE_TYPE_WORKFLOW)
	cachedPC := PartitionCounts{Read: 6, Write: 4}
	cache.put(pkey, cachedPC)

	op := func(ctx context.Context, _ tqid.Partition, _ bool, _ PartitionCounts, _ *tqLoadBalancer, _ *iwpcReq, opts []grpc.CallOption) (*iwpcRes, error) {
		// verify the outgoing context has the partition counts header
		md, ok := metadata.FromOutgoingContext(ctx)
		require.True(t, ok)
		vals := md.Get(partitionCountsHeaderName)
		require.Len(t, vals, 1)
		parsed, self, err := parsePartitionCounts(vals[0])
		require.NoError(t, err)
		require.Equal(t, cachedPC, parsed)
		require.Nil(t, self)

		setTrailerInOpts(opts, cachedPC)
		return &iwpcRes{value: "ok"}, nil
	}

	_, err := invokeWithPartitionCounts(context.Background(), log.NewNoopLogger(), cache, testPartition(), true, false, &iwpcReq{}, nil, op)
	require.NoError(t, err)
}

func TestInvokeWithPartitionCounts_NoLoadBalanceSkipsNegotiation(t *testing.T) {
	t.Parallel()
	cache := newTestCache(t)

	// prime the cache to show it is neither read nor written when not load-balancing
	pkey := cache.makeKey(testNsID, "my-tq", enumspb.TASK_QUEUE_TYPE_WORKFLOW)
	cachedPC := PartitionCounts{Read: 4, Write: 4}
	cache.put(pkey, cachedPC)

	calls := 0
	op := func(ctx context.Context, _ tqid.Partition, loadBalance bool, pc PartitionCounts, _ *tqLoadBalancer, _ *iwpcReq, opts []grpc.CallOption) (*iwpcRes, error) {
		calls++
		require.False(t, loadBalance)
		require.Equal(t, PartitionCounts{}, pc) // no cached counts consulted
		// no partition-counts header should be attached to the outgoing context
		md, ok := metadata.FromOutgoingContext(ctx)
		require.False(t, ok && len(md.Get(partitionCountsHeaderName)) > 0)
		// even if the server sends a trailer, it must be ignored
		setTrailerInOpts(opts, PartitionCounts{Read: 8, Write: 8})
		return &iwpcRes{value: "ok"}, nil
	}

	// note the trailer capture opt is never added, so setTrailerInOpts above is a no-op; the point
	// is that the cache is left untouched.
	res, err := invokeWithPartitionCounts(context.Background(), log.NewNoopLogger(), cache, testPartition(), false, false, &iwpcReq{}, nil, op)
	require.NoError(t, err)
	require.Equal(t, "ok", res.value)
	require.Equal(t, 1, calls)
	require.Equal(t, cachedPC, cache.lookup(pkey)) // cache unchanged
}

func TestInvokeWithPartitionCounts_MergesSelfBacklog(t *testing.T) {
	t.Parallel()
	cache := newTestCache(t)

	pkey := cache.makeKey(testNsID, "my-tq", enumspb.TASK_QUEUE_TYPE_WORKFLOW)
	rootPC := PartitionCounts{Read: 3, Write: 3, BacklogCap: 50, BacklogCount: []byte{10, 20, 30}, BacklogStamp: 100}
	cache.put(pkey, rootPC)

	op := func(ctx context.Context, _ tqid.Partition, _ bool, pc PartitionCounts, _ *tqLoadBalancer, _ *iwpcReq, opts []grpc.CallOption) (*iwpcRes, error) {
		setTrailerWithSelfInOpts(opts, rootPC, &SelfBacklog{PartitionID: 1, BacklogCount: 5, SampleTime: 150})
		return &iwpcRes{value: "ok"}, nil
	}

	_, err := invokeWithPartitionCounts(context.Background(), log.NewNoopLogger(), cache, testPartition(), true, false, &iwpcReq{}, nil, op)
	require.NoError(t, err)

	got := cache.lookup(pkey)
	require.Equal(t, []byte{10, 5, 30}, got.BacklogCount)
	require.Equal(t, int64(100), got.BacklogStamp)
	require.Equal(t, []byte{10, 20, 30}, rootPC.BacklogCount, "must not mutate shared slice")
}

func TestPartitionCounts_MergeTrailer(t *testing.T) {
	t.Parallel()

	root := func(stamp int64, counts ...byte) PartitionCounts {
		return PartitionCounts{Read: int32(len(counts)), Write: int32(len(counts)), BacklogCap: 50, BacklogCount: counts, BacklogStamp: stamp}
	}
	self := func(id int32, count byte, sampleTime int64) *SelfBacklog {
		return &SelfBacklog{PartitionID: id, BacklogCount: number.Compact8(count), SampleTime: sampleTime}
	}

	t.Run("empty view takes trailer", func(t *testing.T) {
		got := PartitionCounts{}.mergeTrailer(root(100, 10, 20, 30), nil)
		require.True(t, got.Equal(root(100, 10, 20, 30)))
	})

	t.Run("self-report overrides its own entry", func(t *testing.T) {
		got := PartitionCounts{}.mergeTrailer(root(100, 10, 20, 30), self(2, 7, 110))
		require.Equal(t, []byte{10, 20, 7}, got.BacklogCount)
		require.Equal(t, int64(100), got.BacklogStamp)
	})

	t.Run("self-report older than snapshot is ignored", func(t *testing.T) {
		got := PartitionCounts{}.mergeTrailer(root(100, 10, 20, 30), self(2, 7, 90))
		require.True(t, got.Equal(root(100, 10, 20, 30)))
	})

	t.Run("later self-report replaces earlier one", func(t *testing.T) {
		view := PartitionCounts{}.mergeTrailer(root(100, 10, 20, 30), self(1, 2, 120))
		got := view.mergeTrailer(root(100, 10, 20, 30), self(1, 5, 130))
		require.Equal(t, []byte{10, 5, 30}, got.BacklogCount)
	})

	t.Run("self-report matching current entry returns same view", func(t *testing.T) {
		view := PartitionCounts{}.mergeTrailer(root(100, 10, 20, 30), self(1, 2, 120))
		got := view.mergeTrailer(root(100, 10, 20, 30), self(1, 2, 130))
		require.True(t, got.Equal(view))
	})

	t.Run("same or older snapshot keeps merged view", func(t *testing.T) {
		view := PartitionCounts{}.mergeTrailer(root(100, 10, 20, 30), self(0, 1, 110))
		got := view.mergeTrailer(root(100, 10, 20, 30), self(1, 2, 120))
		require.Equal(t, []byte{1, 2, 30}, got.BacklogCount)
		got = got.mergeTrailer(root(90, 99, 99, 99), nil)
		require.Equal(t, []byte{1, 2, 30}, got.BacklogCount)
		require.Equal(t, int64(100), got.BacklogStamp)
	})

	t.Run("newer snapshot replaces self-reports", func(t *testing.T) {
		view := PartitionCounts{}.mergeTrailer(root(100, 10, 20, 30), self(0, 1, 150))
		view = view.mergeTrailer(root(100, 10, 20, 30), self(1, 2, 250))
		require.Equal(t, []byte{1, 2, 30}, view.BacklogCount)

		// even self-reports sampled after the new snapshot are replaced
		got := view.mergeTrailer(root(200, 11, 21, 31), nil)
		require.True(t, got.Equal(root(200, 11, 21, 31)))

		// and a self-report in the same trailer is applied on top of the new snapshot
		got = view.mergeTrailer(root(200, 11, 21, 31), self(2, 3, 260))
		require.Equal(t, []byte{11, 21, 3}, got.BacklogCount)
		require.Equal(t, int64(200), got.BacklogStamp)
	})

	t.Run("read/write/cap always come from trailer", func(t *testing.T) {
		view := PartitionCounts{}.mergeTrailer(root(100, 10, 20, 30), nil)
		tr := root(90, 1, 2, 3)
		tr.Write, tr.BacklogCap = 2, 60
		got := view.mergeTrailer(tr, nil)
		require.Equal(t, int32(2), got.Write)
		require.Equal(t, number.Compact8(60), got.BacklogCap)
		require.Equal(t, []byte{10, 20, 30}, got.BacklogCount)
	})

	t.Run("no stamp replaces everything", func(t *testing.T) {
		view := PartitionCounts{}.mergeTrailer(root(100, 10, 20, 30), self(1, 2, 110))
		got := view.mergeTrailer(root(0, 1, 2, 3), self(0, 9, 120))
		require.True(t, got.Equal(root(0, 1, 2, 3)))
	})

	t.Run("invalid trailer clears view", func(t *testing.T) {
		view := PartitionCounts{}.mergeTrailer(root(100, 10, 20, 30), nil)
		got := view.mergeTrailer(PartitionCounts{}, self(0, 1, 110))
		require.False(t, got.Valid())
	})

	t.Run("out of range self-report is ignored", func(t *testing.T) {
		got := PartitionCounts{}.mergeTrailer(root(100, 10, 20, 30), self(3, 7, 110))
		require.True(t, got.Equal(root(100, 10, 20, 30)))
	})

	t.Run("ambiguous zero self-report for draining partition is ignored", func(t *testing.T) {
		draining := func(enc bool) PartitionCounts {
			pc := root(100, 10, 20, 30)
			pc.Write = 2
			pc.DrainedEncoding = enc
			return pc
		}
		// partition 2 is draining: zero is ambiguous without the drained encoding
		got := PartitionCounts{}.mergeTrailer(draining(false), self(2, 0, 110))
		require.Equal(t, []byte{10, 20, 30}, got.BacklogCount)
		got = PartitionCounts{}.mergeTrailer(draining(true), self(2, 0, 110))
		require.Equal(t, []byte{10, 20, 0}, got.BacklogCount)
		require.True(t, got.DrainedEncoding)
		// non-zero, or writable partitions, are fine either way
		got = PartitionCounts{}.mergeTrailer(draining(false), self(2, 1, 110))
		require.Equal(t, []byte{10, 20, 1}, got.BacklogCount)
		got = PartitionCounts{}.mergeTrailer(draining(false), self(1, 0, 110))
		require.Equal(t, []byte{10, 0, 30}, got.BacklogCount)
	})

	t.Run("does not mutate inputs", func(t *testing.T) {
		tr := root(100, 10, 20, 30)
		view := PartitionCounts{}.mergeTrailer(tr, self(0, 1, 250))
		_ = view.mergeTrailer(root(200, 11, 21, 31), self(2, 3, 260))
		_ = view.mergeTrailer(tr, self(1, 3, 270))
		require.Equal(t, []byte{10, 20, 30}, tr.BacklogCount)
		require.Equal(t, []byte{1, 20, 30}, view.BacklogCount)
	})
}

func TestClientAvoidsDrainedPartitions(t *testing.T) {
	t.Parallel()
	toIncoming := func(ctx context.Context) context.Context {
		md, _ := metadata.FromOutgoingContext(ctx)
		return metadata.NewIncomingContext(context.Background(), md)
	}
	// sent with counts, and without (cache miss)
	ctx := PartitionCounts{Read: 4, Write: 4}.appendToOutgoingContext(context.Background())
	require.True(t, ClientAvoidsDrainedPartitions(toIncoming(ctx)))
	ctx = PartitionCounts{}.appendToOutgoingContext(context.Background())
	require.True(t, ClientAvoidsDrainedPartitions(toIncoming(ctx)))
	// older clients
	require.False(t, ClientAvoidsDrainedPartitions(context.Background()))
}

func TestInvokeWithPartitionCounts_TaskQueueState(t *testing.T) {
	t.Parallel()
	cache := newTestCache(t)
	pkey := cache.makeKey(testNsID, "my-tq", enumspb.TASK_QUEUE_TYPE_WORKFLOW)

	var gotTqlb *tqLoadBalancer
	noTrailer := func(ctx context.Context, _ tqid.Partition, _ bool, _ PartitionCounts, tqlb *tqLoadBalancer, _ *iwpcReq, _ []grpc.CallOption) (*iwpcRes, error) {
		gotTqlb = tqlb
		return &iwpcRes{value: "ok"}, nil
	}

	// writes without partition counts don't create state
	_, err := invokeWithPartitionCounts(context.Background(), log.NewNoopLogger(), cache, testPartition(), true, false, &iwpcReq{}, nil, noTrailer)
	require.NoError(t, err)
	require.Nil(t, gotTqlb)
	require.Nil(t, cache.get(pkey, false))

	// reads always get state, even without partition counts
	_, err = invokeWithPartitionCounts(context.Background(), log.NewNoopLogger(), cache, testPartition(), true, true, &iwpcReq{}, nil, noTrailer)
	require.NoError(t, err)
	require.NotNil(t, gotTqlb)
	require.Same(t, cache.get(pkey, false).loadBalancer(), gotTqlb)

	// and keep using the same state
	first := gotTqlb
	_, err = invokeWithPartitionCounts(context.Background(), log.NewNoopLogger(), cache, testPartition(), true, true, &iwpcReq{}, nil, noTrailer)
	require.NoError(t, err)
	require.Same(t, first, gotTqlb)
}
