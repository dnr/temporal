# Findings

## Summary

- **#13390 holds up.** With the real code and an idealized environment,
  `PartitionTracked`, `TableTracked` and `NotBothClear` hold on the main
  config (558M distinct states, depth 28, 2h23m on 8 vCPUs). That covers
  config flips pri→fair→pri, stale and crashed owners, and both features at
  once. The code before #13390 (`MutNoMerge`) loses a partition in a few
  steps. Each of the three plausible wrong ways to do the merge
  (`MutEarlyScaleMgr`, `MutMergeSmOnly`, and dropping the forced
  `OtherHasTasks`) is caught.
- **One new, transient issue from #13390** (#4 below): a root that has
  already lost its active record can publish stale scale info when its
  drainer loads. `FixPersistMerge` removes it: with it, all four properties
  hold on the main config (501M distinct states, depth 31, 2h06m).
- **Three pre-existing dynamic partitioning issues** (#1–#3). #1 is the known
  takeover race fixed by #12299. #2 and #3 are new. Each has a fix that the
  model verifies. With all three real-environment switches on and all fixes,
  the scaling-only config passes (12.7M distinct states).

TLC estimated a 1–15% chance (depending on the estimate) that a fingerprint
collision hid some states in each main-config run. Rerunning with another
`-fp` seed would make that negligible.

## 1. Takeover restores stale scale state (known; fixed by #12299)

Reproduced with `AtomicTakeover = FALSE`. The takeover reads the record, then
does an LWT conditional only on the range id. A scale-manager write by the old
owner can land in between, and the takeover then writes back the old state.

The model shows a consequence beyond losing a scale-up: the restored state
carries the old **target version**. The drain buffer is measured from that
version, so it has already elapsed. The new root can immediately clear a
partition that has a write in flight, accepted under the overwritten state.

`FixTakeoverCAS` (the LWT also requires the record to be unchanged, as #12299
does with the metadata fingerprint) removes it.

## 2. Gradual write shrink lets the drain path clear a writable partition

Reproduced with `WriteIsTarget = FALSE` (the real `scaleStateToInfo`).

`updateBacklogAndDrainState` clears the backlog bit of any partition with
`id >= target` that reports fully drained. But the published write count is
`max(target, read - allowedShrink)`, which is above the target while more than
one partition is draining. A partition in `[target, write)` still accepts
writes, yet if it is momentarily empty its bit gets cleared. Example (3
partitions, target 1, bits {0,1,2}, so read 3 and write 2):

1. Partition 1 is empty and reports fully drained (its scale info matches).
   Its bit is cleared: bits {0,2}. Read is still 3 and write still 2.
2. Partition 1 keeps accepting writes and gets a backlog.
3. Partition 2 drains and its bit is cleared: bits {0}, so read = max(1, 1)
   = 1. Partition 1's backlog is no longer polled.

The tasks stay stranded until a later scale-up sets the bit again, or until
they time out. This needs two or more partitions draining at once: a scale-down
by two or more, or two scale-downs within one drain period. The scaler
cooldown is about 3s, while a drain takes at least the 15s buffer plus the 23s
background interval, so this seems reachable in practice.

Fixing it takes two changes, and the model shows each alone is insufficient:

- `FixDrainAboveWrite`: only clear bits for `id >= write`.
- Plus protection for writes in flight when write shrinks. Clearing a bit
  can lower the write count *without* changing the target version, so the
  drain buffer doesn't apply, and a partition can be cleared right after it
  becomes draining while an AddTask is still in flight. `FixInflightBlocksDrain`
  (see #3) covers this. An alternative, not checked here, is to bump the
  target version whenever the write count changes.

## 3. The drain buffer doesn't cover slow scale-info propagation

Reproduced with `FastPropagation = FALSE`.

`DrainBufferTime` is measured from the target version, i.e. from when the
root changed the scale state. `partitionIsFullyDrained` requires the child to
report matching scale info, so it knows it's draining. But an AddTask that
passed `checkPartitionCounts` just *before* the child learned the new info can
still be in flight after the child starts reporting drained. If the child
learned late (later than `DrainBufferTime - max AddTask duration` after the
target version), the root clears the bit and the task then lands in a
partition outside the read count.

The buffer's other assumption, a bounded AddTask duration, also looks weak.
`priTaskWriter.appendTasks` calls `CreateTasks` with the task queue's lifetime
context (`tqCtx`), not the request's. A write that has passed the check is
bounded only by time queued in the writer plus the persistence client's own
timeouts, not by any timeout that `DrainBufferTime` (15s) can be tied to.

`FixInflightBlocksDrain` makes the partition report not-drained while any
AddTask that passed its partition-count check is still running. With it, the
model passes even with a buffer shorter than a write (`BufferTime <
WriteTime`). The partition's own count of in-flight adds removes this timing
assumption entirely.

## 4. Stale root publishes scale info after its drainer loads (new with #13390)

Shown by `LiveTracked` with the real code. Fast reproduction:
`PartitionDrain_small.cfg` with `InitDraining = FALSE`, 8 steps.

1. Root incarnations R1 and R2 both load with config = fair. R1 takes over
   the fair record, then R2 does (fencing R1, which doesn't know yet).
2. R2's drainer takes over pri, merges, starts the scale manager, and scales
   up to 2 partitions. A child accepts a write to partition 1.
3. R1's drainer takes over pri. Nothing fences R1 on pri, so it succeeds.
   R1 merges its stale in-memory fair state with pri's, starts its scale
   manager, and **publishes read=1**. Partition 1 now has a backlog outside the
   published read count.

Durable state stays correct: both records have `OtherHasTasks`, so a fresh load
merges them and finds partition 1. The damage is transient. R1 dies at its next
write or ownership check on the fair record, and R2 has already died because
R1's drainer fenced R2's drainer. Children keep R1's regressed info until a
new root loads.

Before #13390, the scale manager started right after the active takeover, so
a stale root could only publish what it had just read from its own record.
Now it starts after the drainer's takeover, which doesn't involve the active
record at all.

`FixPersistMerge` removes it: in `StartScaleManager(fromDraining=true)`, write
the merged state to the active record (`UpdateScaleState(merged, true)`, which
is range-fenced) before starting the scale manager, and unload if it fails.
This also simplifies the argument in the `StartScaleManager` comment: the
merged state is durable before anything acts on it, instead of "no later than
the write that clears OtherHasTasks".
