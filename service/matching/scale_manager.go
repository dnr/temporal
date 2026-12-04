//go:generate mockgen -package $GOPACKAGE -source $GOFILE -destination scale_manager_mock.go

package matching

import (
	"bytes"
	"context"
	"slices"
	"sync/atomic"
	"time"

	enumspb "go.temporal.io/api/enums/v1"
	taskqueuepb "go.temporal.io/api/taskqueue/v1"
	"go.temporal.io/server/api/matchingservice/v1"
	persistencespb "go.temporal.io/server/api/persistence/v1"
	taskqueuespb "go.temporal.io/server/api/taskqueue/v1"
	"go.temporal.io/server/common"
	"go.temporal.io/server/common/backoff"
	"go.temporal.io/server/common/clock"
	"go.temporal.io/server/common/dynamicconfig"
	"go.temporal.io/server/common/goro"
	"go.temporal.io/server/common/log"
	"go.temporal.io/server/common/log/tag"
	"go.temporal.io/server/common/metrics"
	"go.temporal.io/server/common/number"
	"go.temporal.io/server/common/tqid"
	"go.temporal.io/server/common/worker_versioning"
	"google.golang.org/protobuf/proto"
)

// scaleManager keeps some state and manages the interaction with partitionScaler.
// scaleManager runs on the root partition only.
//
// All scaler/state work is funneled through a single background goroutine. That
// goroutine owns scaleState/scaleDB/lastDecision and is the only caller of
// partitionScaler, so the scaler implementation can rely on serial calls and
// scaleState needs no lock. AddedTasks talks to the worker only via atomics and
// the wakeup channel, so it never blocks.
type scaleManager struct {
	partition              tqid.Partition
	logger                 log.Logger
	metricsHandler         metrics.Handler
	userDataManager        userDataManager
	matchingClient         matchingservice.MatchingServiceClient
	partitionScaler        PartitionScaler
	batchSize              int64 // fixed at creation time
	settings               dynamicconfig.TypedPropertyFn[dynamicconfig.PartitionScaleManagerSettings]
	getWritePartitions     dynamicconfig.IntPropertyFn
	shouldEmitGaugeMetrics dynamicconfig.BoolPropertyFn
	timeSource             clock.TimeSource
	background             *goro.Handle

	// owned by the worker goroutine after Start starts it
	scaleState       *persistencespb.PartitionScaleState
	scaleDB          scaleDB
	nextDecision     time.Time
	nextShadowLog    time.Time
	prevShadowTarget int32
	// encodedWrite is the write count that this root used when it last computed backlog
	// counts with the drained encoding (see encodeBacklogCount), or zero if it hasn't yet
	// computed all of them (loaded counts may have been computed by older code).
	encodedWrite int32

	// store separately from scaleState to avoid data race
	currentWrite atomic.Int32

	// batch counts estimated tasks across all partitions in between calls to the scaler
	batch  atomic.Int64
	wakeup chan struct{}
}

// scaleDB is used to write scale state to persistence. It's a sub-interface of
// physicalTaskQueueManager (for the default queue).
type scaleDB interface {
	UpdateScaleState(*persistencespb.PartitionScaleState, bool) error
}

func newScaleManager(
	baseCtx context.Context,
	partition tqid.Partition,
	logger log.Logger,
	metricsHandler metrics.Handler,
	userDataManager userDataManager,
	matchingClient matchingservice.MatchingServiceClient,
	partitionScaler PartitionScaler,
	timeSource clock.TimeSource,
	settings dynamicconfig.TypedPropertyFn[dynamicconfig.PartitionScaleManagerSettings],
	getWritePartitions dynamicconfig.IntPropertyFn,
	emitGaugeMetrics dynamicconfig.BoolPropertyFn,
) *scaleManager {
	return &scaleManager{
		partition:              partition,
		logger:                 log.With(logger, tag.ComponentPartitionScaler),
		metricsHandler:         metricsHandler,
		userDataManager:        userDataManager,
		matchingClient:         matchingClient,
		partitionScaler:        partitionScaler,
		batchSize:              int64(settings().BatchSize),
		settings:               settings,
		getWritePartitions:     getWritePartitions,
		shouldEmitGaugeMetrics: emitGaugeMetrics,
		timeSource:             timeSource,
		background:             goro.NewHandle(baseCtx),
		wakeup:                 make(chan struct{}, 1),
	}
}

func (sm *scaleManager) Stop() {
	if sm == nil {
		return
	}
	sm.background.Cancel()
	sm.partitionScaler.Stop()
	// this is unfortunate but at least allows max() across pods to get the right value
	sm.emitGaugeMetricsIfEnabled(-1, -1, -1)
}

// Start is called when the root partitions's default queue has loaded its metadata.
// Must be called at most once.
func (sm *scaleManager) Start(scaleState *persistencespb.PartitionScaleState, scaleDB scaleDB) {
	if sm == nil {
		return
	}
	// backgroundWork can assume sm.scaleDB is set since we set it before starting it.
	sm.scaleDB = scaleDB
	sm.setState(sm.withFreshBacklogStamp(scaleState), sm.settings())
	sm.background.Go(sm.backgroundWork)
}

// AddedTasks records one root sample representing estimated queue-wide task additions.
// This is called in the task add path, so it shouldn't block.
func (sm *scaleManager) AddedTasks(estimatedTasksAllPartitions int) {
	if sm == nil {
		return
	}

	// Wake once ~batchSize tasks per write partition have accumulated. Before the first
	// scaler decision we don't know the write count, so use the per-sample estimate, which
	// scales with partitions the same way.
	threshold := int64(estimatedTasksAllPartitions) * sm.batchSize
	if currentWrite := sm.currentWrite.Load(); currentWrite > 0 {
		threshold = int64(currentWrite) * sm.batchSize
	}
	if sm.batch.Add(int64(estimatedTasksAllPartitions)) < threshold {
		return // not enough for a batch yet
	}

	// non-blocking signal
	select {
	case sm.wakeup <- struct{}{}:
	default:
	}
}

func (sm *scaleManager) backgroundWork(ctx context.Context) error {
	timerCh := func() <-chan time.Time {
		ch, _ := sm.timeSource.NewTimer(backoff.Jitter(sm.settings().BackgroundInterval, 0.05))
		return ch
	}
	ch := timerCh()
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()

		case <-sm.wakeup:
			sm.callScaler()

		case <-ch:
			ch = timerCh()
			// call scaler even if batch == 0, to allow scale down when no tasks are coming in
			sm.callScaler()
			// check child partitions periodically
			sm.updateBacklogAndDrainState(ctx)
		}
	}
}

// callScaler runs the scaler on the accumulated batch and persists the resulting state if it
// changed.
// Called from backgroundWork only.
func (sm *scaleManager) callScaler() {
	// don't bother calling during cooldown period
	if !sm.nextDecision.IsZero() && sm.timeSource.Now().Before(sm.nextDecision) {
		return
	}

	settings := sm.settings()
	shadowMode := !settings.Enabled

	// Entering shadow mode on top of a previously-applied managed target releases
	// control back to the dynamic-config baseline: zero the managed target once so
	// the write side follows dynamic config again (and tracks future config
	// changes), and cold-start the shadow simulation from the baseline. BacklogState
	// is preserved, so read partitions are not dropped here (reclaiming them is left
	// to the drain path). This is the only state shadow mode writes; it still never
	// applies the scaler's hypothetical decisions.
	if shadowMode && sm.scaleState.GetTarget() != 0 {
		sm.releaseManagedState(settings)
	}

	// grab current batch (may be zero)
	tasks := int(sm.batch.Swap(0))

	decision := sm.partitionScaler.OnTasks(PartitionScalerInput{
		NumTasks:      tasks,
		CurrentTarget: int(sm.scaleState.GetTarget()),
		BacklogCounts: sm.scaleState.GetBacklogCounts(),
		PrivateState:  sm.scaleState.GetPrivateScalerState(),
	})
	backlogCapC8 := number.EncodeCompact8(int64(decision.BacklogCap))
	pollExplorePercent := int32(max(0, min(100, decision.PollExplorePercent)))
	disabledStateNeedsCleanup := decision.NewTarget == 0 &&
		(len(sm.scaleState.GetBacklogState()) > 0 ||
			len(sm.scaleState.GetBacklogCounts()) > 0 ||
			sm.scaleState.GetBacklogCap() != 0 ||
			sm.scaleState.GetPollExplorePercent() != 0 ||
			sm.scaleState.GetPrivateScalerState() != nil)
	if decision.NoChange ||
		decision.NewTarget == int(sm.scaleState.GetTarget()) &&
			backlogCapC8 == number.Compact8(sm.scaleState.GetBacklogCap()) &&
			(decision.NewTarget == 0 || pollExplorePercent == sm.scaleState.GetPollExplorePercent()) &&
			!disabledStateNeedsCleanup {
		return
	}

	target := int32(decision.NewTarget)

	newState := common.CloneProto(sm.scaleState)
	if newState == nil {
		newState = &persistencespb.PartitionScaleState{}
	}
	prevTarget := newState.Target
	// The poll explore percent only affects clients, so changing only that doesn't need a new
	// target version (which would restart the drain buffer time).
	onlyExploreChanged := sm.scaleState != nil &&
		target != 0 &&
		target == sm.scaleState.GetTarget() &&
		backlogCapC8 == number.Compact8(sm.scaleState.GetBacklogCap()) &&
		!disabledStateNeedsCleanup
	newState.Target = target
	newState.MaxTarget = max(newState.MaxTarget, target)
	if !onlyExploreChanged {
		newState.TargetVersion = sm.timeSource.Now().UnixNano()
	}
	newState.BacklogCap = int32(backlogCapC8)
	newState.PollExplorePercent = pollExplorePercent
	newState.PrivateScalerState = decision.PrivateState
	var prevRead, prevWrite int32
	if target == 0 {
		// Disabling managed scaling is a clean break to dynamic config; any backlog
		// outside its read range remains unpolled until it times out.
		prevInfo := scaleStateToInfo(sm.scaleState, settings)
		prevRead, prevWrite = prevInfo.Read, prevInfo.Write
		newState.BacklogState = nil
		newState.BacklogCounts = nil
		newState.BacklogStamp = 0
		newState.BacklogCap = 0
		newState.PollExplorePercent = 0
		newState.PrivateScalerState = nil
	}

	mayHaveBacklog := target
	if prevTarget == 0 && target > 0 {
		// Turning on managed partition scaling: consider all partitions from dynamic
		// config as having backlog also.
		mayHaveBacklog = max(mayHaveBacklog, int32(sm.getWritePartitions()))
	}
	for i := range mayHaveBacklog {
		newState.BacklogState = bitSet(newState.BacklogState).set(i)
	}

	if shadowMode {
		if settings.ShadowModeLogInterval <= 0 || // no logging
			sm.timeSource.Now().Before(sm.nextShadowLog) || // too early
			sm.prevShadowTarget == target || // only log new changes
			target <= 0 { // only log if scaler is enabled
			// emit scale event metric as a heartbeat even if no shadow log
			metrics.PartitionScaleEvents.With(sm.metricsHandler.WithTags(metrics.ScalerShadowModeTag(shadowMode))).Record(1)
			return
		}
		// Untagged: read == write == 0 marks this as a shadow target rather than an applied one.
		// Emit only when the target decision changed (like in real mode).
		sm.emitGaugeMetricsIfEnabled(0, 0, float64(target))
		sm.nextShadowLog = sm.timeSource.Now().Add(settings.ShadowModeLogInterval)
		sm.prevShadowTarget = target
	} else {
		// we must successfully write to the db before making new state active
		if err := sm.scaleDB.UpdateScaleState(newState, true); err != nil {
			sm.logger.Error("failed to update state", tag.Error(err), tag.Operation("scale"))
			return
		}

		sm.setState(newState, settings) // emits partition_scale_{read,write,target}
	}

	cooldown := time.Duration(float32(time.Second) / settings.MaxRate)
	sm.nextDecision = sm.timeSource.Now().Add(cooldown)

	if target == 0 {
		sm.logger.Info("disabled managed scaling",
			tag.Int32("prev-read", prevRead),
			tag.Int32("prev-write", prevWrite),
			tag.String("reason", decision.Reason))
	} else {
		sm.logger.Info("new target",
			tag.Int32("target", target),
			tag.Int32("prev-target", prevTarget),
			tag.Int32("max-target", newState.MaxTarget),
			tag.String("reason", decision.Reason),
			tag.Bool(metrics.ScalerShadowModeTagName, shadowMode))
	}
	metrics.PartitionScaleEvents.With(sm.metricsHandler.WithTags(metrics.ScalerShadowModeTag(shadowMode))).Record(1)
}

func (sm *scaleManager) emitGaugeMetricsIfEnabled(read, write, target float64) {
	if sm.shouldEmitGaugeMetrics() {
		metrics.PartitionScaleRead.With(sm.metricsHandler).Record(read)
		metrics.PartitionScaleWrite.With(sm.metricsHandler).Record(write)
		metrics.PartitionScaleTarget.With(sm.metricsHandler).Record(target)
	}
}

// releaseManagedState relinquishes a previously-applied managed scale target back
// to the dynamic-config baseline by zeroing Target and PrivateScalerState. With
// Target == 0 the write side falls back to dynamic config (PartitionScaleInfo.Write
// is 0), and the scaler simulates from a cold start on subsequent calls.
// BacklogState is preserved, so read partitions are unchanged until drained.
// Called from callScaler only, in shadow mode, once, when a managed target exists.
func (sm *scaleManager) releaseManagedState(settings dynamicconfig.PartitionScaleManagerSettings) {
	newState := common.CloneProto(sm.scaleState)
	if newState == nil {
		return
	}
	prevTarget := newState.Target
	newState.Target = 0
	newState.PrivateScalerState = nil
	newState.TargetVersion = sm.timeSource.Now().UnixNano()

	// we must successfully write to the db before making new state active
	if err := sm.scaleDB.UpdateScaleState(newState, true); err != nil {
		sm.logger.Error("failed to update state", tag.Error(err), tag.Operation("release"))
		return
	}
	sm.setState(newState, settings)

	sm.logger.Info("released managed scale state to baseline",
		tag.Int32("prev-target", prevTarget),
		tag.Bool(metrics.ScalerShadowModeTagName, true))
}

// setState updates the current scale state and syncs it to ephemeral data.
// This should only be called _after_ the state is persisted to the db.
// Called from backgroundWork or LoadedMetadata only.
func (sm *scaleManager) setState(newState *persistencespb.PartitionScaleState, settings dynamicconfig.PartitionScaleManagerSettings) {
	sm.setStateAndEncodedWrite(newState, sm.encodedWrite, settings)
}

// setStateAndEncodedWrite is like setState but also updates encodedWrite.
func (sm *scaleManager) setStateAndEncodedWrite(
	newState *persistencespb.PartitionScaleState,
	encodedWrite int32,
	settings dynamicconfig.PartitionScaleManagerSettings,
) {
	prevInfo := sm.scaleInfo(sm.scaleState, settings)

	sm.scaleState = newState
	sm.encodedWrite = encodedWrite

	newInfo := sm.scaleInfo(sm.scaleState, settings)
	sm.currentWrite.Store(newInfo.GetWrite())

	// only push ephemeral data if _info_ changed, not on any state change
	if !proto.Equal(prevInfo, newInfo) {
		sm.userDataManager.SetPartitionScale(newInfo)
	}

	sm.emitGaugeMetricsIfEnabled(float64(newInfo.Read), float64(newInfo.Write), float64(sm.scaleState.GetTarget()))
}

func (sm *scaleManager) versionsForDescribe() ([]string, error) {
	// Get all the versions that this task queue has ever been a part of,
	// they could have backlog even if not loaded, so we need to check them.
	// Exclude drained versions because they definitely have no backlog.
	//
	// Also exclude deleted versions, even if they are not drained; if a
	// non-drained version is deleted, the user killed all pollers and then
	// force-deleted the version, explicitly abandoning it. The backlog can't
	// be consumed by any existing pollers, so it should not prevent the partition
	// from draining.
	// If the user re-creates the version and the partition count does not scale
	// back up to reach this backlog, the tasks will time out. That is reasonable
	// given the force-delete, and better than the alternative of blocking partition
	// scale down indefinitely.
	userData, _, err := sm.userDataManager.GetUserData()
	if err != nil {
		return nil, err
	}
	perType := userData.GetData().GetPerType()[int32(sm.partition.TaskType())]
	versionsSet := make(map[string]struct{})
	//nolint:staticcheck // SA1019: old deployment data remains supported during migration
	for _, versionData := range perType.GetDeploymentData().GetVersions() {
		version := versionData.GetVersion()
		if version.GetDeploymentName() == "" || version.GetBuildId() == "" || // legacy version data may have version=nil for unversioned
			versionData.GetStatus() == enumspb.WORKER_DEPLOYMENT_VERSION_STATUS_DRAINED {
			continue
		}
		versionsSet[worker_versioning.WorkerDeploymentVersionToStringV32(version)] = struct{}{}
	}

	for deploymentName, deploymentData := range perType.GetDeploymentData().GetDeploymentsData() {
		for buildID, versionData := range deploymentData.GetVersions() {
			if versionData.GetDeleted() || versionData.GetStatus() == enumspb.WORKER_DEPLOYMENT_VERSION_STATUS_DRAINED {
				continue
			}
			versionsSet[worker_versioning.BuildIDToStringV32(deploymentName, buildID)] = struct{}{}
		}
	}
	versions := make([]string, 0, len(versionsSet))
	for version := range versionsSet {
		versions = append(versions, version)
	}
	return versions, nil
}

func (sm *scaleManager) describeRequest(id int32, versions []string) *matchingservice.DescribeTaskQueuePartitionRequest {
	return &matchingservice.DescribeTaskQueuePartitionRequest{
		NamespaceId: sm.partition.NamespaceId(),
		TaskQueuePartition: &taskqueuespb.TaskQueuePartition{
			TaskQueue:     sm.partition.TaskQueue().Name(),
			TaskQueueType: sm.partition.TaskType(),
			PartitionId:   &taskqueuespb.TaskQueuePartition_NormalPartitionId{NormalPartitionId: id},
		},
		Versions: &taskqueuepb.TaskQueueVersionSelection{
			BuildIds: versions,
			// this is the default queue, equivalent to putting "" in the BuildIds list
			Unversioned: true,
			// versions list should already contain all the loaded per-version queues, we
			// include AllActive too because it doesn't hurt and would cover recently-added
			// versions in case the user data is stale for some reason
			AllActive: true,
		},
		ReportInternalTaskQueueStatus: true,
		OnlyIfLoaded:                  true,
	}
}

func (sm *scaleManager) updateBacklogAndDrainState(ctx context.Context) {
	if !sm.settings().Enabled {
		// if we're not enabled, we don't have to do any of this
		return
	}

	scaleState := sm.scaleState
	read := scaleStateToReadCount(scaleState)
	if read == 0 {
		return
	}
	versions, err := sm.versionsForDescribe()
	if err != nil {
		return
	}

	prevBacklog := scaleState.GetBacklogCounts()
	newBacklog := make([]byte, read)
	// Preserve the last known backlog for partitions whose Describe call fails.
	copy(newBacklog, prevBacklog)

	// check if we should evaluate drain state
	settings := sm.settings()
	target := scaleState.GetTarget()
	checkDrain := target > 0 &&
		sm.timeSource.Since(time.Unix(0, scaleState.GetTargetVersion())) >= settings.DrainBufferTime
	info := scaleStateToInfo(scaleState, settings)
	var toClear []int32
	describeFailed := false

	for id := range read {
		callCtx, cancel := context.WithTimeout(ctx, ioTimeout)
		res, err := sm.matchingClient.DescribeTaskQueuePartition(callCtx, sm.describeRequest(id, versions))
		cancel()
		if err != nil {
			// CONSIDER(carlydf): Emit a metric when an unloaded partition in the draining range blocks scale-down.
			describeFailed = true
			continue
		}

		// update backlog count
		total, drained := backlogFromDescribeResponse(res)
		var prev number.Compact8
		if id < int32(len(prevBacklog)) {
			prev = prevBacklog[id]
		}
		newBacklog[id] = encodeBacklogCount(total, prev, id >= info.Write, drained)

		// check drain state for partitions in the draining range
		if checkDrain &&
			id >= target &&
			bitSet(scaleState.BacklogState).get(id) &&
			partitionIsFullyDrained(res, info) {
			toClear = append(toClear, id)
		}
	}

	// If we computed all counts, they all use the drained encoding with the current write
	// count. Otherwise, some may be from an earlier sweep with a higher write count (or
	// loaded), which scaleInfo accounts for.
	encodedWrite := info.Write
	if describeFailed {
		encodedWrite = 0
		if sm.encodedWrite > 0 {
			encodedWrite = max(sm.encodedWrite, info.Write)
		}
	}

	// note this also catches changes in length (when read count changes)
	backlogChanged := !bytes.Equal(newBacklog, prevBacklog)
	if !backlogChanged && len(toClear) == 0 {
		// this may still change info, if encodedWrite or settings changed
		sm.setStateAndEncodedWrite(scaleState, encodedWrite, settings)
		return
	}

	newState := common.CloneProto(scaleState)
	if newState == nil {
		newState = &persistencespb.PartitionScaleState{}
	}
	if backlogChanged {
		newState.BacklogCounts = newBacklog
		newState.BacklogStamp = sm.nextBacklogStamp(scaleState.GetBacklogStamp())
	}
	for _, i := range toClear {
		newState.BacklogState = bitSet(newState.BacklogState).clear(i)
	}

	// sync to DB only when drain bits changed (must be persisted before taking effect).
	// for backlog-count-only updates, update in-memory state only (will be persisted
	// periodically).
	needSync := len(toClear) > 0
	if err := sm.scaleDB.UpdateScaleState(newState, needSync); err != nil {
		sm.logger.Error("failed to update state", tag.Error(err), tag.Operation("drain"))
		return
	}

	if len(toClear) > 0 {
		sm.logger.Info("drain",
			tag.Any("drained-partitions", toClear),
			tag.Int32("target", info.Write),
			tag.Int32("prev-read", info.Read),
			tag.Int32("read", bitSet(newState.BacklogState).len()))
	}

	sm.setStateAndEncodedWrite(newState, encodedWrite, settings)
}

// scaleInfo returns the scale info to propagate to partitions (and clients) for scaleState.
// It's scaleStateToInfo plus the drained encoding: if we've computed backlog counts with the
// drained encoding, we tell clients so. Partitions that started draining since we computed
// their counts had them computed as writable partitions, which may be zero with a small
// backlog, so we make those non-zero until the next update.
func (sm *scaleManager) scaleInfo(
	scaleState *persistencespb.PartitionScaleState,
	settings dynamicconfig.PartitionScaleManagerSettings,
) *taskqueuespb.PartitionScaleInfo {
	info := scaleStateToInfo(scaleState, settings)
	if sm.encodedWrite == 0 || settings.DisableDrainedEncoding {
		return info
	}
	info.DrainedEncoding = true
	end := min(sm.encodedWrite, int32(len(info.BacklogCounts)))
	if info.Write < end && slices.Contains(info.BacklogCounts[info.Write:end], 0) {
		counts := slices.Clone(info.BacklogCounts)
		for i := info.Write; i < end; i++ {
			counts[i] = max(counts[i], 1)
		}
		info.BacklogCounts = counts
	}
	return info
}

// withFreshBacklogStamp returns scaleState with a new backlog stamp, if it has backlog counts.
// Clients assume that a stamp identifies one backlog counts vector, but a loaded vector might
// not be the latest one published under its stamp: backlog count changes aren't always
// persisted, and a root partition running older code may have changed the counts while
// preserving the stamp (as an unknown field). A fresh stamp makes clients take the loaded
// counts.
func (sm *scaleManager) withFreshBacklogStamp(scaleState *persistencespb.PartitionScaleState) *persistencespb.PartitionScaleState {
	if len(scaleState.GetBacklogCounts()) == 0 {
		return scaleState
	}
	newState := common.CloneProto(scaleState)
	newState.BacklogStamp = sm.nextBacklogStamp(scaleState.GetBacklogStamp())
	return newState
}

// nextBacklogStamp returns a new stamp for backlog counts. Stamps are wall-clock based so that
// they keep increasing across root partition reloads, even if the latest stamp wasn't persisted.
func (sm *scaleManager) nextBacklogStamp(prev int64) int64 {
	return max(prev+1, sm.timeSource.Now().UnixNano())
}

func partitionIsFullyDrained(
	res *matchingservice.DescribeTaskQueuePartitionResponse,
	info *taskqueuespb.PartitionScaleInfo,
) bool {
	// Require that the partition agrees with the current scale state, i.e. it knows that
	// it's draining, i.e. it knows it can't accept any new tasks. We include the version
	// as well as just the read+write counts to avoid an ABA problem.
	resInfo := res.GetScaleInfo()
	if resInfo == nil ||
		resInfo.Version != info.Version ||
		resInfo.Read != info.Read ||
		resInfo.Write != info.Write {
		return false
	}

	for _, v := range res.GetVersionsInfoInternal() {
		for _, q := range v.GetPhysicalTaskQueueInfo().GetInternalTaskQueueStatus() {
			if !q.GetBacklogDrained() {
				return false
			}
		}
	}
	return true
}

// backlogFromDescribeResponse returns the total approximate backlog count of a partition,
// and whether all of its backlogs are fully drained.
func backlogFromDescribeResponse(res *matchingservice.DescribeTaskQueuePartitionResponse) (total int64, drained bool) {
	var statuses []*taskqueuespb.InternalTaskQueueStatus
	for _, v := range res.GetVersionsInfoInternal() {
		statuses = append(statuses, v.GetPhysicalTaskQueueInfo().GetInternalTaskQueueStatus()...)
	}
	return summarizeBacklog(statuses)
}

// summarizeBacklog returns the total approximate backlog count over the given statuses, and
// whether they're all fully drained. An empty list is not considered drained, since that
// may mean the queue isn't initialized yet.
func summarizeBacklog(statuses []*taskqueuespb.InternalTaskQueueStatus) (total int64, drained bool) {
	drained = len(statuses) > 0
	for _, q := range statuses {
		total += q.GetApproximateBacklogCount()
		drained = drained && q.GetBacklogDrained()
	}
	return total, drained
}

// encodeBacklogCount encodes a partition's backlog count for load balancing, using hysteresis
// relative to the previous value.
//
// Clients don't send polls to draining partitions (id >= write) whose backlog count is zero,
// so for those, the encoded value must be zero only if the partition is fully drained. This
// covers small backlogs that would otherwise encode to zero, and approximate counts that are
// zero (or wrong) when there are still tasks.
func encodeBacklogCount(total int64, prev number.Compact8, draining, drained bool) number.Compact8 {
	if !draining {
		return number.UpdateCompact8(total, prev)
	} else if drained {
		return 0
	}
	return max(number.UpdateCompact8(total, prev), 1)
}

func scaleStateToReadCount(scaleState *persistencespb.PartitionScaleState) int32 {
	return max(scaleState.GetTarget(), bitSet(scaleState.GetBacklogState()).len())
}

func scaleStateToInfo(
	scaleState *persistencespb.PartitionScaleState,
	settings dynamicconfig.PartitionScaleManagerSettings,
) *taskqueuespb.PartitionScaleInfo {
	// note if scaleState == nil, read and write will both be 0
	read := scaleStateToReadCount(scaleState)
	allowedShrink := max(
		1,
		min(
			int32(float32(read)*settings.ShrinkRatio),
			settings.ShrinkDelta,
		),
	)
	write := max(
		scaleState.GetTarget(),
		read-allowedShrink,
	)
	return &taskqueuespb.PartitionScaleInfo{
		Read:               read,
		Write:              write,
		BacklogCounts:      scaleState.GetBacklogCounts(),
		BacklogCap:         scaleState.GetBacklogCap(),
		BacklogStamp:       scaleState.GetBacklogStamp(),
		PollExplorePercent: scaleState.GetPollExplorePercent(),
		Version:            scaleState.GetTargetVersion(),
	}
}
