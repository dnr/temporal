package matching

import (
	"math"
	"math/rand"
	"slices"
	"sync"

	"go.temporal.io/server/common/dynamicconfig"
	"go.temporal.io/server/common/namespace"
	"go.temporal.io/server/common/number"
	"go.temporal.io/server/common/testing/testhooks"
	"go.temporal.io/server/common/tqid"
)

// Compact8 encodes backlogs below 32 as zero. Using the smallest representable Compact8 as
// the weight floor limits the first representable backlog bucket to twice the weight of an
// encoded-zero partition while preserving poll traffic to empty partitions.
// Choosing a lower floor would weight polls more aggressively away from encoded-zero partitions
// when another partition has encoded-greater-than-zero backlog. 2x feels like a good ratio.
var readPartitionWeightFloor = number.DecodeCompact8(1)

// Keep a small root sample for estimating total write rate when backlog-aware routing would
// otherwise make the root probability too small.
const writePartitionRootProbabilityFloor = 0.01

type (
	// LoadBalancer is the interface for implementers of
	// component that distributes add/poll api calls across
	// available task queue partitions when possible
	LoadBalancer interface {
		// PickWritePartition returns the task queue partition for adding an
		// activity or workflow task and the estimated number of tasks added
		// across all partitions per root task. The input is the name of the
		// original task queue (with no partition info).
		PickWritePartition(
			taskQueue *tqid.TaskQueue,
			pc PartitionCounts,
		) (*tqid.NormalPartition, int)

		// PickReadPartition returns the task queue partition to send a poller to.
		// Input is name of the original task queue as specified by caller, and the client's
		// state for tracking outstanding polls on that task queue.
		PickReadPartition(
			taskQueue *tqid.TaskQueue,
			pc PartitionCounts,
			tqlb *tqLoadBalancer,
		) *pollToken
	}

	defaultLoadBalancer struct {
		namespaceIDToName func(id namespace.ID) (namespace.Name, error)
		nReadPartitions   dynamicconfig.IntPropertyFnWithTaskQueueFilter
		nWritePartitions  dynamicconfig.IntPropertyFnWithTaskQueueFilter
		testHooks         testhooks.TestHooks
	}

	// tqLoadBalancer keeps track of outstanding polls per partition for one task queue. It's
	// part of the client's per-task queue state (see taskQueueState). The zero value is ready
	// to use.
	tqLoadBalancer struct {
		lock         sync.Mutex
		pollerCounts []int32 // keep track of poller count of each partition
	}

	pollToken struct {
		TQPartition *tqid.NormalPartition
		balancer    *tqLoadBalancer
	}
)

// NewLoadBalancer returns an instance of matching load balancer that
// can help distribute api calls across task queue partitions
func NewLoadBalancer(
	namespaceIDToName func(id namespace.ID) (namespace.Name, error),
	dc *dynamicconfig.Collection,
	testHooks testhooks.TestHooks,
) LoadBalancer {
	lb := &defaultLoadBalancer{
		namespaceIDToName: namespaceIDToName,
		nReadPartitions:   dynamicconfig.MatchingNumTaskqueueReadPartitions.Get(dc),
		nWritePartitions:  dynamicconfig.MatchingNumTaskqueueWritePartitions.Get(dc),
		testHooks:         testHooks,
	}
	return lb
}

func (lb *defaultLoadBalancer) PickWritePartition(
	taskQueue *tqid.TaskQueue,
	pc PartitionCounts,
) (*tqid.NormalPartition, int) {
	var partitionCount int
	if pc.Valid() {
		partitionCount = int(pc.Write)
	} else {
		nsName, err := lb.namespaceIDToName(namespace.ID(taskQueue.NamespaceId()))
		if err != nil {
			return taskQueue.RootPartition(), 1
		}
		partitionCount = max(1, lb.nWritePartitions(nsName.String(), taskQueue.Name(), taskQueue.TaskType()))
	}

	if n, ok := testhooks.Get(lb.testHooks, testhooks.MatchingLBForceWritePartition, namespace.ID(taskQueue.NamespaceId())); ok {
		partition := taskQueue.NormalPartition(n)
		if partition.IsRoot() {
			return partition, partitionCount
		}
		return partition, 0
	}

	partitionID, estimatedTasksAllPartitions := pickWritePartitionByGap(
		pc.BacklogCount,
		partitionCount,
		number.DecodeCompact8(pc.BacklogCap),
	)
	partition := taskQueue.NormalPartition(partitionID)
	if !partition.IsRoot() {
		estimatedTasksAllPartitions = 0
	}

	return partition, estimatedTasksAllPartitions
}

// pickWritePartitionByGap picks a partition with probability proportional to how far its backlog
// is below backlogCap. Falls back to uniform random if any of these are true:
//   - every partition is at or above the backlogCap
//   - backlogCap is 0
//   - when backlog data is not available for all write partitions
func pickWritePartitionByGap(
	counts []number.Compact8,
	partitionCount int,
	backlogCap int64,
) (partitionID int, estimatedTasksAllPartitions int) {
	if backlogCap == 0 ||
		len(counts) < partitionCount {
		return rand.Intn(partitionCount), partitionCount
	}

	var total int64
	for i := range partitionCount {
		if gap := backlogCap - number.DecodeCompact8(counts[i]); gap > 0 {
			total += gap
		}
	}
	if total <= 0 { // all partitions are at or above cap
		return rand.Intn(partitionCount), partitionCount
	}

	count0 := number.DecodeCompact8(counts[0])
	// p(root) = gap_root / (others + gap_root)
	// we want to force p(root) >= writePartitionRootProbabilityFloor
	// => gap_root >= others * floor / (1 - floor)
	others := total - max(int64(0), backlogCap-count0)
	minRootGap := math.Ceil(float64(others) * writePartitionRootProbabilityFloor / (1 - writePartitionRootProbabilityFloor))
	gap0 := max(backlogCap-count0, int64(minRootGap))
	total = others + gap0
	if partitionID := pickPartitionByGap(counts[:partitionCount], gap0, backlogCap, total); partitionID != 0 {
		return partitionID, 0
	}
	return 0, randomRound(float64(total) / float64(gap0))
}

// randomRound rounds without biasing the expected value.
func randomRound(x float64) int {
	n := math.Floor(x)
	if rand.Float64() < x-n {
		n++
	}
	return int(n)
}

func pickPartitionByGap(counts []number.Compact8, gap0, backlogCap, total int64) int {
	r := rand.Int63n(total)
	for i, count := range counts {
		var gap int64
		if i == 0 {
			gap = gap0
		} else {
			gap = max(int64(0), backlogCap-number.DecodeCompact8(count))
		}
		if r < gap { // more likely to be true the bigger this partition's gap is
			return i
		}
		r -= gap
	}
	return len(counts) - 1
}

// PickReadPartition picks a partition for poller to poll task from, and keeps load balanced between partitions.
// Caller is responsible to call pollToken.Release() after complete the poll.
func (lb *defaultLoadBalancer) PickReadPartition(
	taskQueue *tqid.TaskQueue,
	pc PartitionCounts,
	tqlb *tqLoadBalancer,
) *pollToken {
	if tqlb == nil {
		tqlb = &tqLoadBalancer{} // shouldn't happen, but don't crash
	}

	// For read path it's safer to return global default partition count instead of root partition, when we fail to
	// map namespace ID to name.
	var partitionCount = dynamicconfig.GlobalDefaultNumTaskQueuePartitions
	namespaceName, namespaceErr := lb.namespaceIDToName(namespace.ID(taskQueue.NamespaceId()))

	if pc.Valid() {
		partitionCount = int(pc.Read)
	} else if namespaceErr == nil {
		partitionCount = max(1, lb.nReadPartitions(string(namespaceName), taskQueue.Name(), taskQueue.TaskType()))
	}

	if n, ok := testhooks.Get(lb.testHooks, testhooks.MatchingLBForceReadPartition, namespace.ID(taskQueue.NamespaceId())); ok {
		return tqlb.newPollToken(taskQueue, tqlb.forceReadPartition(partitionCount, n))
	}

	// Only treat partitions as draining (no polls if their count is zero) if we know the
	// server encodes their counts that way.
	writeCount := partitionCount
	if pc.Valid() && pc.DrainedEncoding {
		writeCount = min(int(pc.Write), partitionCount)
	}
	partitionID := tqlb.pickReadPartition(partitionCount, writeCount, pc.BacklogCount, pc.BacklogCap, pc.ExplorePct)
	return tqlb.newPollToken(taskQueue, partitionID)
}

func (b *tqLoadBalancer) newPollToken(taskQueue *tqid.TaskQueue, partitionID int) *pollToken {
	return &pollToken{
		TQPartition: taskQueue.NormalPartition(partitionID),
		balancer:    b,
	}
}

// pickReadPartition picks a partition in [0, partitionCount) to poll. Partitions in
// [writeCount, partitionCount) are draining with the drained encoding: they only get polls if
// they have backlog. When picking by backlog, explorePct percent of polls go to a uniformly
// random partition in [0, writeCount) instead: writable partitions can accumulate backlog that
// we don't know about yet, and these polls keep our view of them fresh.
func (b *tqLoadBalancer) pickReadPartition(
	partitionCount int,
	writeCount int,
	backlogCounts []number.Compact8,
	backlogCap number.Compact8,
	explorePct int32,
) int {
	b.lock.Lock()
	defer b.lock.Unlock()

	b.ensurePartitionCountLocked(partitionCount)

	var pickedPartitionID int
	if backlogCap > 0 && len(backlogCounts) >= partitionCount && writeCount > 0 {
		if !hasPositiveBacklog(backlogCounts[:partitionCount]) {
			// No backlog anywhere, so there's no reason to poll draining partitions.
			pickedPartitionID = b.pickReadPartitionWithFewestPolls(writeCount)
		} else if explorePct > 0 && rand.Int31n(100) < explorePct {
			pickedPartitionID = rand.Intn(writeCount)
		} else {
			pickedPartitionID = pickPartitionByWeight(partitionCount, writeCount, backlogCounts)
		}
	} else {
		pickedPartitionID = b.pickReadPartitionWithFewestPolls(partitionCount)
	}

	b.pollerCounts[pickedPartitionID]++
	return pickedPartitionID
}

func hasPositiveBacklog(backlogCounts []number.Compact8) bool {
	return slices.ContainsFunc(backlogCounts, func(c number.Compact8) bool { return c > 0 })
}

// pickPartitionByWeight randomly selects a partition in proportion to its backlog weight.
// backlogCounts must have at least partitionCount entries, and at least one of them must be
// positive, so the total weight is positive.
func pickPartitionByWeight(partitionCount, writeCount int, backlogCounts []number.Compact8) int {
	var totalWeight int64
	for partitionID := range partitionCount {
		totalWeight += readPartitionWeight(backlogCounts[partitionID], partitionID >= writeCount)
	}

	r := rand.Int63n(totalWeight)
	for partitionID := range partitionCount {
		r -= readPartitionWeight(backlogCounts[partitionID], partitionID >= writeCount)
		if r < 0 {
			return partitionID
		}
	}
	return partitionCount - 1
}

// readPartitionWeight returns the poll weight for a partition with the given backlog count.
// Draining partitions with zero backlog count are fully drained (the server ensures that
// draining partitions with any backlog report a non-zero count), so they get zero weight.
func readPartitionWeight(backlogCount number.Compact8, draining bool) int64 {
	if draining && backlogCount == 0 {
		return 0
	}
	return number.DecodeCompact8(backlogCount) + readPartitionWeightFloor
}

func (b *tqLoadBalancer) forceReadPartition(partitionCount, partitionID int) int {
	b.lock.Lock()
	defer b.lock.Unlock()

	b.ensurePartitionCountLocked(max(partitionCount, partitionID+1))

	b.pollerCounts[partitionID]++
	return partitionID
}

// caller to ensure that lock is obtained before call this function
func (b *tqLoadBalancer) pickReadPartitionWithFewestPolls(partitionCount int) int {
	// pick a random partition to start with
	startPartitionID := rand.Intn(partitionCount)
	pickedPartitionID := startPartitionID
	minPollerCount := b.pollerCounts[pickedPartitionID]
	for i := 1; i < partitionCount && minPollerCount > 0; i++ {
		currPartitionID := (startPartitionID + i) % int(partitionCount)
		if b.pollerCounts[currPartitionID] < minPollerCount {
			pickedPartitionID = currPartitionID
			minPollerCount = b.pollerCounts[currPartitionID]
		}
	}

	return pickedPartitionID
}

// caller to ensure that lock is obtained before call this function
func (b *tqLoadBalancer) ensurePartitionCountLocked(partitionCount int) {
	if len(b.pollerCounts) == partitionCount {
		return
	}

	if len(b.pollerCounts) < partitionCount {
		// add more partition entries
		for i := len(b.pollerCounts); i < partitionCount; i++ {
			b.pollerCounts = append(b.pollerCounts, 0)
		}
	} else {
		// truncate existing partition entries
		b.pollerCounts = b.pollerCounts[:partitionCount]
	}
}

func (b *tqLoadBalancer) Release(partitionID int) {
	b.lock.Lock()
	defer b.lock.Unlock()
	// partitionID could be out of range if dynamic config reduce taskQueue partition count
	if len(b.pollerCounts) > partitionID && b.pollerCounts[partitionID] > 0 {
		b.pollerCounts[partitionID]--
	}
}

func (t *pollToken) Release() {
	if t.balancer != nil {
		// t.balancer == nil is valid for example sticky task queue.
		t.balancer.Release(t.TQPartition.PartitionId())
	}
}
