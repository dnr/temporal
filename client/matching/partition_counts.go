package matching

import (
	"bytes"
	"context"
	"errors"
	"slices"
	"strconv"

	taskqueuespb "go.temporal.io/server/api/taskqueue/v1"
	"go.temporal.io/server/common/log"
	"go.temporal.io/server/common/log/tag"
	"go.temporal.io/server/common/number"
	serviceerrors "go.temporal.io/server/common/serviceerror"
	"go.temporal.io/server/common/tqid"
	"google.golang.org/grpc"
	"google.golang.org/grpc/metadata"
	"google.golang.org/protobuf/proto"
)

// The "-bin" suffix instructs grpc to base64-encode the value, so we can use binary.
const partitionCountsHeaderName = "pcnt-bin"
const partitionCountsTrailerName = "pcnt-bin"
const estimatedTasksAllPartitionsHeaderName = "etap"

// PartitionCounts is a smaller version of taskqueuespb.ClientPartitionCounts that we can more
// easily pass around and put in a map.
//
// Values in the client cache are a merged view: BacklogCount comes from the root's snapshot
// (identified by BacklogStamp), with entries overridden by self-reports from individual
// partitions received since that snapshot. Slices are shared between copies and must not be
// mutated.
type PartitionCounts struct {
	Read, Write int32
	BacklogCap  number.Compact8
	// DrainedEncoding means that zero backlog counts for draining partitions (id >= Write)
	// mean that the partition is fully drained (see PartitionScaleInfo.drained_encoding).
	DrainedEncoding bool
	// ExplorePct is the percent of polls to send to uniformly random writable partitions
	// when picking read partitions by backlog.
	ExplorePct   int32
	BacklogCount []number.Compact8
	BacklogStamp int64
}

// SelfBacklog is a partition's report of its own backlog count, sent in trailers.
type SelfBacklog struct {
	PartitionID  int32
	BacklogCount number.Compact8
	// SampleTime is comparable to PartitionCounts.BacklogStamp (unix nanos).
	SampleTime int64
}

func (pc PartitionCounts) Valid() bool {
	return pc.Read > 0 && pc.Write > 0
}

func (pc PartitionCounts) encode(includeBacklogInfo bool, self *SelfBacklog) (string, error) {
	cpc := taskqueuespb.ClientPartitionCounts{
		Read:  pc.Read,
		Write: pc.Write,
	}
	if !includeBacklogInfo {
		// header (client -> server): tell the server that we don't poll drained partitions
		// (see pickReadPartition).
		cpc.AvoidsDrained = true
	} else {
		cpc.BacklogCap = int32(pc.BacklogCap)
		cpc.BacklogCount = pc.BacklogCount
		cpc.BacklogStamp = pc.BacklogStamp
		cpc.DrainedEncoding = pc.DrainedEncoding
		cpc.PollExplorePercent = pc.ExplorePct
		if self != nil {
			cpc.SelfBacklog = &taskqueuespb.PartitionSelfBacklog{
				PartitionId:  self.PartitionID,
				BacklogCount: int32(self.BacklogCount),
				SampleTime:   self.SampleTime,
			}
		}
	}
	b, err := proto.Marshal(&cpc)
	if err != nil {
		return "", err
	}
	return string(b), nil
}

func (pc PartitionCounts) appendToOutgoingContext(ctx context.Context) context.Context {
	v, err := pc.encode(false, nil) // don't include backlog info in header (client -> server)
	if err != nil {
		return ctx
	}
	return metadata.AppendToOutgoingContext(ctx, partitionCountsHeaderName, v)
}

// SetTrailer sets the partition counts trailer (server -> client), including backlog info
// and optionally the responding partition's self-reported backlog.
func (pc PartitionCounts) SetTrailer(ctx context.Context, self *SelfBacklog) error {
	v, err := pc.encode(true, self)
	if err != nil {
		return err
	}
	return grpc.SetTrailer(ctx, metadata.Pairs(partitionCountsTrailerName, v))
}

func (pc PartitionCounts) Equal(other PartitionCounts) bool {
	return pc.Read == other.Read &&
		pc.Write == other.Write &&
		pc.BacklogCap == other.BacklogCap &&
		pc.BacklogStamp == other.BacklogStamp &&
		pc.DrainedEncoding == other.DrainedEncoding &&
		pc.ExplorePct == other.ExplorePct &&
		bytes.Equal(pc.BacklogCount, other.BacklogCount)
}

// mergeTrailer returns the result of merging counts received in a trailer (and optionally a
// self-report from the responding partition) into the current view pc. It doesn't modify pc.
//
// Read, write, cap, and the drained encoding flag always come from the trailer. For backlog counts, a newer root
// snapshot (identified by its stamp) replaces our whole view, including any self-reports
// applied to it. A self-report replaces its own partition's entry if it was sampled after the
// current snapshot. Root stamps and self-report sample times are both in unix nanos.
//
// We don't track which entries came from self-reports, to keep the cached view small. That
// means a new snapshot may replace a self-report that's more recent than it, and a stale
// self-report may persist as long as the snapshot doesn't change. Both are benign: snapshots
// are at most a propagation delay old when they arrive, and self-reports are refreshed by any
// RPC to that partition, which entries with non-zero weight will get. A zero-weight entry
// (fully drained draining partition) can't go back to having backlog, since draining
// partitions reject writes.
//
// A self-report of zero for a draining partition, from a partition that doesn't use the
// drained encoding, is ambiguous (it may have a small backlog), so we ignore it. Otherwise it
// could stay in our view after a later trailer turns on the drained encoding.
//
// If the trailer has no stamp (from an older server), its counts replace ours entirely.
func (pc PartitionCounts) mergeTrailer(t PartitionCounts, self *SelfBacklog) PartitionCounts {
	if !t.Valid() || t.BacklogStamp == 0 {
		return t
	}
	out := t
	if t.BacklogStamp <= pc.BacklogStamp {
		// trailer has the same or an older root snapshot, keep our merged view
		out.BacklogCount, out.BacklogStamp = pc.BacklogCount, pc.BacklogStamp
	}

	if self == nil || self.PartitionID < 0 || int(self.PartitionID) >= len(out.BacklogCount) ||
		self.SampleTime <= out.BacklogStamp || out.BacklogCount[self.PartitionID] == self.BacklogCount {
		return out
	}
	if !t.DrainedEncoding && self.PartitionID >= t.Write && self.BacklogCount == 0 {
		return out
	}
	out.BacklogCount = slices.Clone(out.BacklogCount)
	out.BacklogCount[self.PartitionID] = self.BacklogCount
	return out
}

func parsePartitionCounts(hdr string) (PartitionCounts, *SelfBacklog, error) {
	var cpc taskqueuespb.ClientPartitionCounts
	err := proto.Unmarshal([]byte(hdr), &cpc)
	if err != nil {
		return PartitionCounts{}, nil, err
	}
	var self *SelfBacklog
	if sb := cpc.GetSelfBacklog(); sb != nil {
		self = &SelfBacklog{
			PartitionID:  sb.GetPartitionId(),
			BacklogCount: number.Compact8(sb.GetBacklogCount()),
			SampleTime:   sb.GetSampleTime(),
		}
	}
	return PartitionCounts{
		Read:            cpc.GetRead(),
		Write:           cpc.GetWrite(),
		BacklogCap:      number.Compact8(cpc.GetBacklogCap()),
		BacklogCount:    cpc.GetBacklogCount(),
		BacklogStamp:    cpc.GetBacklogStamp(),
		DrainedEncoding: cpc.GetDrainedEncoding(),
		ExplorePct:      cpc.GetPollExplorePercent(),
	}, self, nil
}

func ParsePartitionCountsFromIncomingContext(ctx context.Context) (PartitionCounts, error) {
	vals := metadata.ValueFromIncomingContext(ctx, partitionCountsHeaderName)
	if len(vals) == 0 {
		return PartitionCounts{}, nil
	}
	pc, _, err := parsePartitionCounts(vals[0])
	return pc, err
}

// ClientAvoidsDrainedPartitions returns true if the client that sent the request in ctx avoids
// polling partitions that are known to be fully drained.
func ClientAvoidsDrainedPartitions(ctx context.Context) bool {
	vals := metadata.ValueFromIncomingContext(ctx, partitionCountsHeaderName)
	if len(vals) == 0 {
		return false
	}
	var cpc taskqueuespb.ClientPartitionCounts
	if err := proto.Unmarshal([]byte(vals[0]), &cpc); err != nil {
		return false
	}
	return cpc.GetAvoidsDrained()
}

func appendEstimatedTasksAllPartitions(ctx context.Context, estimatedTasksAllPartitions int) context.Context {
	if estimatedTasksAllPartitions <= 0 {
		return ctx
	}
	return metadata.AppendToOutgoingContext(ctx, estimatedTasksAllPartitionsHeaderName, strconv.Itoa(estimatedTasksAllPartitions))
}

func ParseEstimatedTasksAllPartitions(ctx context.Context) int {
	vals := metadata.ValueFromIncomingContext(ctx, estimatedTasksAllPartitionsHeaderName)
	if len(vals) == 0 {
		return 0
	}
	estimatedTasksAllPartitions, err := strconv.Atoi(vals[0])
	if err != nil || estimatedTasksAllPartitions <= 0 {
		return 0
	}
	return estimatedTasksAllPartitions
}

func parsePartitionCountsFromTrailer(trailer metadata.MD) (PartitionCounts, *SelfBacklog, error) {
	vals := trailer.Get(partitionCountsTrailerName)
	if len(vals) == 0 {
		return PartitionCounts{}, nil, nil
	}
	return parsePartitionCounts(vals[0])
}

// invokeWithPartitionCounts wraps a partition-aware matchingservice RPC call:
// - if not load-balancing, does the call directly
// - constructs the cache key and finds the task queue's state
// - attaches the client's cached counts to the outgoing request (as header)
// - updates the cache from the server's response (trailer)
// - retries once if it receives StalePartitionCounts error
//
// forRead should be true for polls: they always need task queue state for tracking
// outstanding polls (passed to op as tqlb). For writes, tqlb is nil, and we only create state
// for task queues where the server sends partition counts.
func invokeWithPartitionCounts[Req, Res any](
	ctx context.Context,
	logger log.Logger,
	cache *partitionCache,
	p tqid.Partition,
	loadBalance bool,
	forRead bool,
	request Req,
	opts []grpc.CallOption,
	op func(
		ctx context.Context,
		p tqid.Partition,
		loadBalance bool,
		pc PartitionCounts,
		tqlb *tqLoadBalancer,
		request Req,
		opts []grpc.CallOption,
	) (Res, error),
) (Res, error) {
	if !loadBalance {
		// If we're not load balancing then we're directed to a specific partition and we can
		// just do the call directly. Note that any non-partition-aware kind will always end up
		// with loadBalance == false here.
		return op(ctx, p, loadBalance, PartitionCounts{}, nil, request, opts)
	}

	pkey := cache.makeKey(p.NamespaceId(), p.TaskQueue().Name(), p.TaskType())

	// capture trailer
	var trailer metadata.MD
	opts = append(slices.Clone(opts), grpc.Trailer(&trailer))

	// get current idea of partition counts. if missing from the cache, this will send zeros
	// for counts, which the server will always accept as not-stale.
	tqs := cache.get(pkey, forRead)
	pc := tqs.getCounts()
	var tqlb *tqLoadBalancer
	if forRead {
		tqlb = tqs.loadBalancer()
	}

	for attempt := 0; ; attempt++ {
		res, err := op(pc.appendToOutgoingContext(ctx), p, loadBalance, pc, tqlb, request, opts)

		// update cache on trailer on both success and error. if the trailer has no data,
		// this clears the counts.
		newPc, self, parseErr := parsePartitionCountsFromTrailer(trailer)
		trailer = nil
		if parseErr != nil {
			logger.Info("partition count trailer parse error", tag.Error(parseErr))
			// continue with zero value for newPc
			newPc, self = PartitionCounts{}, nil
		}
		if tqs == nil {
			tqs = cache.get(pkey, newPc.Valid())
		}
		if tqs != nil {
			pc = tqs.merge(newPc, self)
		} else {
			pc = PartitionCounts{}
		}

		if _, ok := errors.AsType[*serviceerrors.StalePartitionCounts](err); ok && attempt == 0 {
			// if we got a StalePartitionCounts on the first attempt, retry once
			continue
		}

		return res, err
	}
}
