package fc

import (
	"context"
	"errors"
	"fmt"
	"time"

	"go.temporal.io/api/serviceerror"
	taskqueuepb "go.temporal.io/api/taskqueue/v1"
	enumsspb "go.temporal.io/server/api/enums/v1"
	taskqueuespb "go.temporal.io/server/api/taskqueue/v1"
	fcpb "go.temporal.io/server/chasm/lib/flowcontrol/gen/flowcontrolpb/v1"
	"go.temporal.io/server/common/backoff"
	"go.temporal.io/server/common/clock"
	"go.temporal.io/server/common/fcdemo"
	"go.temporal.io/server/common/headers"
	"go.temporal.io/server/common/namespace"
	serviceerrors "go.temporal.io/server/common/serviceerror"
	"go.temporal.io/server/common/util"
)

const (
	concurrencyBlockedRetention = time.Minute
	// How long to retain a concurrency limiter with tokens whose state we learned from the
	// server. Without this, such limiters would be dropped right away (since a new one would be
	// initialized optimistically), and we'd lose state learned by status checks.
	// TODO(fcidx): make configurable and bound by cache size
	concurrencyResolvedRetention = 30 * time.Second
	// How long cached state from the server is considered fresh enough to answer a status
	// query without calling the server again.
	// TODO(fcidx): make configurable
	concurrencyStatusFreshness = time.Second
	// Tokens to report for a limiter that doesn't exist on the server yet. Such limiters are
	// created with an effectively unlimited limit.
	nonexistentLimiterTokens = 1000
)

var ErrConcurrencyBlocked = serviceerror.NewFailedPrecondition("blocked by concurrency limit")

type concurrencyState struct {
	limiterStateBase

	generation int64
	lastUsed   int32
	tokens     int32
	// tokensSeq is incremented whenever tokens is overwritten from a server hint. When we take
	// a token in check, we record the sequence number, so that in cancelCheck, we can avoid
	// returning a token if tokens has been superseded since check.
	tokensSeq int64
	// invariant: {len(waiters) > 0} == {Wait goroutine is running} == {goroCancel != nil}
	// (for now, until we add suspension)
	goroCancel         context.CancelFunc
	waiterWakePriority wakePriority // wake priority in use by current call
	// The slots hint is the latest limiter state reported by the concurrency service, either
	// directly or passed on by another partition. Unlike tokens, it doesn't include Wait
	// responses, which are wake signals for this node only, or tokens taken locally since. This
	// is what we pass on to other partitions.
	// TODO(fc): generation is not enough to really exclude stale hints, it only updates when
	// slots goes to zero. we could use a server-side "hintSeq" that has more granularity than
	// generation.
	slotsHintGeneration int64
	slotsHint           int32
	hasSlotsHint        bool
	// known is true if tokens has been set from server state at least once (as opposed to the
	// optimistic initial value). knownAt is when (in elapsedSeconds).
	known   bool
	knownAt int32

	// inflight is the number of check tokens taken that haven't been resolved by a Reserve
	// response (or canceled) yet. While there are any, we don't call Wait: the concurrency
	// service hasn't seen those reserves yet, so Wait would return right away with the same
	// slots we already handed out, and we'd churn through Check and failed Reserves.
	inflight int32
}

func (r *Readiness) getConcurrencyLimiter(nsID namespace.ID, key string) *concurrencyState {
	return r.getShard(nsID).getConcurrencyLimiter(nsID, key)
}

func (rs *readinessShard) getConcurrencyLimiter(nsID namespace.ID, key string) *concurrencyState {
	rs.lock.Lock()
	defer rs.lock.Unlock()

	mapkey := nsID.String() + key
	if cs, ok := rs.concurrencyLimiters[mapkey]; ok {
		rs.pinLocked(cs)
		cs.lastUsed = rs.r.elapsedSeconds(rs.r.timeSource.Now())
		return cs
	}
	cs := &concurrencyState{
		limiterStateBase: limiterStateBase{rs: rs, pins: 1, mapKey: mapkey, namespaceLen: uint16(len(nsID)), limiterType: uint16(enumsspb.LIMITER_TYPE_CONCURRENCY)},
		// optimistically assume unknown limiter has one slot, so we call Reserve first.
		// we'll get the real number of slots as a hint.
		tokens:   1,
		lastUsed: rs.r.elapsedSeconds(rs.r.timeSource.Now()),
	}
	rs.concurrencyLimiters[mapkey] = cs
	rs.created++
	return cs
}

// check takes a check token if available. It returns the sequence of the token taken, to be
// passed to cancelCheck.
func (cs *concurrencyState) check(cb ReadinessCallback, pri wakePriority) (tokensSeq int64, err error) {
	err = cs.rs.update(cs, notifyAsync, func() error {
		if cs.tokens == 0 {
			cs.rs.addEdgeLocked(cs, cb, pri)
			return ErrConcurrencyBlocked
		}

		// remove in case it was present before
		cs.rs.removeEdgeLocked(cs, cb)
		// take one check token
		cs.tokens--
		cs.inflight++
		tokensSeq = cs.tokensSeq
		return nil
	})
	return
}

// checkResolved is called once for each successful check, when the reserve for it has gotten a
// response, or the check was canceled, or the tx was closed.
func (cs *concurrencyState) checkResolved() {
	_ = cs.rs.update(cs, notifyAsync, func() error {
		cs.inflight--
		return nil
	})
}

func (cs *concurrencyState) cancelCheck(tokensSeq int64) {
	_ = cs.rs.update(cs, notifyAsync, func() error {
		if tokensSeq == cs.tokensSeq {
			// this could theoretically go over the limit but it doesn't matter here
			// because this is just a hint, the actual limit is enforced on the server side.
			cs.tokens++
		}
		return nil
	})
}

func (cs *concurrencyState) reserve(
	ctx context.Context,
	slotID string,
	configUpdate *taskqueuepb.ConcurrencyLimit,
	configUpdateVersion int64,
) error {
	// TODO(fc): consider doing this from history to make invalid tasks cheaper to invalidate
	res, err := cs.rs.r.concurrencyServiceClient.Batch(ctx, &fcpb.ConcurrencyServiceBatchRequest{
		NamespaceId:         cs.namespaceID().String(),
		Key:                 cs.limiterKey(),
		ReserveSlots:        []string{slotID},
		ConfigUpdate:        configUpdate,
		ConfigUpdateVersion: configUpdateVersion,
	})
	if err != nil {
		return err
	}
	if len(res.GetReserveSuccess()) != 1 {
		return serviceerror.NewInternal("invalid concurrency batch response")
	}
	if !res.ReserveSuccess[0] {
		return serviceerrors.NewFlowControlBlocked()
	}
	return nil
}

func (cs *concurrencyState) commit(ctx context.Context, slotID string) error {
	res, err := cs.rs.r.concurrencyServiceClient.Batch(ctx, &fcpb.ConcurrencyServiceBatchRequest{
		NamespaceId: cs.namespaceID().String(),
		Key:         cs.limiterKey(),
		CommitSlots: []string{slotID},
	})
	if err != nil {
		return err
	}
	if len(res.GetCommitSuccess()) != 1 {
		return serviceerror.NewInternal("invalid concurrency batch response")
	}
	if !res.CommitSuccess[0] {
		return errCommitFailure
	}
	return nil
}

func (cs *concurrencyState) cancelReserve(ctx context.Context, slotID string) {
	// The poll context may already be canceled when rollback runs.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), cs.rs.r.config.cancelReservationTimeout())
	cs.rs.lock.Lock()
	cs.pins++
	cs.rs.lock.Unlock()
	go func() {
		defer cs.unpin()
		defer cancel()
		// best-effort, and the BatchingClient reports limiter state from the response
		_, _ = cs.rs.r.concurrencyServiceClient.Batch(ctx, &fcpb.ConcurrencyServiceBatchRequest{
			NamespaceId:            cs.namespaceID().String(),
			Key:                    cs.limiterKey(),
			CancelReservationSlots: []string{slotID},
		})
	}()
}

// reportConcurrencySlotsHint is the BatchingClient's HintHandler. Callers of Batch hold pins on
// the limiter, so we don't need to create it if it's missing.
func (r *Readiness) reportConcurrencySlotsHint(namespaceID, key string, gen int64, slots int32) {
	rs := r.getShard(namespace.ID(namespaceID))
	rs.lock.Lock()
	cs := rs.concurrencyLimiters[namespaceID+key]
	rs.lock.Unlock()
	if cs != nil {
		cs.reportSlotsHint(gen, slots, notifyAsync)
	}
}

// reportSlotsHint updates cached state from available slots reported by the concurrency
// service, either directly or passed on by another partition.
func (cs *concurrencyState) reportSlotsHint(gen int64, slots int32, mode notifyMode) {
	_ = cs.rs.update(cs, mode, func() error {
		if cs.updateTokensLocked(gen, slots) {
			cs.slotsHintGeneration = gen
			cs.slotsHint = slots
			cs.hasSlotsHint = true
		}
		return nil
	})
}

// reportWaitResponse updates cached state from a Wait response. Wake tokens are a signal to
// this node only, so they don't update the slots hint that we pass on to other partitions.
func (cs *concurrencyState) reportWaitResponse(gen int64, wakeTokens int32, mode notifyMode) {
	_ = cs.rs.update(cs, mode, func() error {
		cs.updateTokensLocked(gen, wakeTokens)
		return nil
	})
}

// updateTokensLocked returns false if gen is older than our current state.
func (cs *concurrencyState) updateTokensLocked(gen int64, tokens int32) bool {
	if gen < cs.generation || tokens < 0 {
		return false
	}
	cs.generation = gen
	cs.tokens = tokens
	cs.tokensSeq++
	cs.known = true
	cs.knownAt = cs.rs.r.elapsedSeconds(cs.rs.r.timeSource.Now())
	return true
}

// CachedConcurrencyStatus returns the cached number of available tokens for a concurrency
// limiter, if we have fresh enough state for it. This does not do io.
func (r *Readiness) CachedConcurrencyStatus(nsID namespace.ID, key string) (tokens int32, ok bool) {
	rs := r.getShard(nsID)
	rs.lock.Lock()
	defer rs.lock.Unlock()

	cs := rs.concurrencyLimiters[nsID.String()+key]
	if cs == nil {
		return 0, false
	}
	if cs.goroCancel != nil {
		// A Wait call is running, so our state is as up to date as it can be.
		return cs.tokens, true
	}
	// Without a Wait running, we don't hear about releases, so zero tokens may be stale even if
	// recent: tasks complete quickly. Only trust a recent positive count.
	// TODO(fcidx): found by the demo; maybe track releases another way.
	if cs.known && cs.tokens > 0 {
		age := time.Duration(r.elapsedSeconds(r.timeSource.Now())-cs.knownAt) * time.Second
		if age < concurrencyStatusFreshness {
			return cs.tokens, true
		}
	}
	return 0, false
}

// ResolveConcurrencyStatus calls the concurrency service to get the current state of a
// limiter, updates the cache, and returns the number of available tokens.
func (r *Readiness) ResolveConcurrencyStatus(ctx context.Context, nsID namespace.ID, key string) (int32, error) {
	if r.concurrencyServiceClient == nil {
		return 0, serviceerror.NewUnavailable("no concurrency service client")
	}
	cs := r.getConcurrencyLimiter(nsID, key)
	defer cs.unpin()

	res, err := r.concurrencyServiceClient.Status(ctx, &fcpb.ConcurrencyServiceStatusRequest{
		NamespaceId: nsID.String(),
		Key:         key,
	})
	if _, ok := errors.AsType[*serviceerror.NotFound](err); ok {
		// The limiter doesn't exist yet, it will be created with no effective limit.
		return nonexistentLimiterTokens, nil
	} else if err != nil {
		return 0, err
	}
	cs.reportSlotsHint(res.GetGeneration(), res.GetAvailableSlots(), notifyAsync)

	cs.rs.lock.Lock()
	defer cs.rs.lock.Unlock()
	return cs.tokens, nil
}

// getSlotsHint returns the slots hint to pass on to other partitions, or nil if we don't have
// one.
func (cs *concurrencyState) getSlotsHint() *taskqueuespb.LimiterHint {
	cs.rs.lock.Lock()
	defer cs.rs.lock.Unlock()
	if !cs.hasSlotsHint {
		return nil
	}
	return &taskqueuespb.LimiterHint{
		LimiterType:        enumsspb.LIMITER_TYPE_CONCURRENCY,
		Key:                cs.limiterKey(),
		Generation:         cs.slotsHintGeneration,
		AvailableSlotsHint: cs.slotsHint,
	}
}

func (cs *concurrencyState) syncLocked(rsu *readinessSyncUpdate) {
	// wake as many as we can. note that we do not take the tokens here, the waiter will do
	// that after it wakes up and calls check.
	rsu.wake(int(cs.tokens))

	// Don't Wait while reserves for check tokens we handed out are in flight (see inflight).
	// When they resolve, we'll get here again.
	haveWaiters := len(rsu.waiters) > 0 && cs.inflight == 0

	// if we have an outstanding call but wake priority decreased, cancel it and start a new one
	if cs.goroCancel != nil && haveWaiters && betterWakePriority(rsu.waiters[0].pri, cs.waiterWakePriority) {
		cs.goroCancel()
		cs.goroCancel = nil
	}

	if (cs.goroCancel != nil) == haveWaiters {
		return
	}

	if !haveWaiters {
		cs.goroCancel()
		cs.goroCancel = nil
		return
	}

	ctx := headers.SetCallerInfo(context.Background(), headers.NewCallerInfo(
		cs.namespaceID().String(), // TODO(fc): use namespace name instead of id
		headers.CallerTypeBackgroundHigh,
		"",
	))
	ctx, cs.goroCancel = context.WithCancel(ctx)
	cs.waiterWakePriority = rsu.waiters[0].pri // set here so we have a not-stale value before callWait runs
	// Wait result will be reported back through reportWaitResponse
	cs.pins++
	go cs.callWait(ctx)
}

func (cs *concurrencyState) makeWaitRequest() *fcpb.ConcurrencyServiceWaitRequest {
	cs.rs.lock.Lock()
	defer cs.rs.lock.Unlock()

	waiters := cs.rs.fwd[cs]
	if len(waiters) == 0 {
		return nil
	}

	cs.waiterWakePriority = waiters[0].pri
	return &fcpb.ConcurrencyServiceWaitRequest{
		NamespaceId:         cs.namespaceID().String(),
		Key:                 cs.limiterKey(),
		Generation:          cs.generation,
		WakePriority:        int64(cs.waiterWakePriority),
		RequestedWakeTokens: int32(len(waiters)),
	}
}

func (cs *concurrencyState) callWait(ctx context.Context) {
	defer cs.unpin()

	policy := backoff.NewExponentialRetryPolicy(time.Second).
		WithExpirationInterval(backoff.NoInterval).
		WithMaximumInterval(time.Minute)
	retrier := backoff.NewRetrier(policy, clock.NewRealTimeSource())

	for ctx.Err() == nil {
		req := cs.makeWaitRequest()
		if req == nil {
			// maybe race with canceling context
			_ = util.InterruptibleSleep(ctx, retrier.NextBackOff(nil))
			continue
		}
		fcdemo.Emit("fc_wait_start", "key", req.Key, "gen", req.Generation, "want", req.RequestedWakeTokens, "pri", req.WakePriority)
		res, err := cs.rs.r.concurrencyServiceClient.Wait(ctx, req)
		fcdemo.Emit("fc_wait", "key", req.Key, "gen", res.GetGeneration(), "tokens", res.GetWakeTokens(), "err", fmt.Sprint(err))
		if _, ok := errors.AsType[*serviceerror.NotFound](err); ok {
			// If the limiter doesn't exist yet, we'll get NotFound. Treat that as if we got
			// one token, so we'll allow a task through Check to Reserve, which will create it.
			res, err = &fcpb.ConcurrencyServiceWaitResponse{
				Generation: req.Generation,
				WakeTokens: 1,
			}, nil
		}
		if err != nil {
			_ = util.InterruptibleSleep(ctx, retrier.NextBackOff(err))
			continue
		}
		retrier.Reset()

		cs.reportWaitResponse(res.Generation, res.WakeTokens, notifySync)
		// note: If we have satisfied all our waiters, then ctx
		// will be canceled before we continue this loop.
	}
}

func (cs *concurrencyState) droppableLocked(params gcParameters) bool {
	// Subtract in int32 so recent ages remain valid across the seconds counter wrapping.
	age := time.Duration(cs.rs.r.elapsedSeconds(params.now)-cs.lastUsed) * time.Second
	if cs.tokens > 0 {
		// A limiter with tokens would be re-initialized in an equivalent state, except that
		// we'd lose state learned from the server.
		knownAge := time.Duration(cs.rs.r.elapsedSeconds(params.now)-cs.knownAt) * time.Second
		return !cs.known || knownAge >= concurrencyResolvedRetention
	}
	return age >= params.concurrencyRetention
}

func (cs *concurrencyState) unpin() {
	cs.rs.unpin(cs)
}
