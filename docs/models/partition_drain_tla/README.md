# TLA+ model of task queue draining: dynamic partitioning × fairness migration

A TLA+ model of two features that both "drain" task queues, and of how they
interact (xnmlxkvm / #13390, "Dynamic partitioning: merge scale state when
switching backlog managers"):

- **Fairness migration (per partition).** Each partition has a metadata record
  and a task table per backlog manager (`pri` = classic, `fair` = fairness).
  The config picks the active table when the partition loads. If the active
  record has `OtherHasTasks`, a draining backlog manager takes over the other
  record, drains it, then clears `OtherHasTasks` on the active record.
- **Dynamic partitioning (root partition).** The root's scale state (target,
  backlog bits, target version) decides the read and write partition counts
  it publishes to children. Partitions `>= target` whose bit is set get the bit
  cleared once they report fully drained, which shrinks the read count.

The scale state is stored in the active table's metadata record. When the
config switches tables, the root merges the other record's scale state as its
draining backlog manager loads, and only then starts the scale manager.

See `findings.md` for what the model found.

## Files

- `PartitionDrain.tla`: the model (plain TLA+). The header comment lists what is
  modeled and what is abstracted.
- `PartitionDrain.cfg`: main check of #13390: both features, 2 partitions,
  root loaded 3 times (so the config can flip pri→fair→pri), children loaded
  twice, idealized environment. Large: about 500M distinct states, 2h on
  8 vCPUs. `run.sh` runs it only with `LARGE=1`.
- `PartitionDrain_small.cfg`: smaller version, used for coverage, mutations
  and finding #1.
- `PartitionDrain_scaling.cfg`: dynamic partitioning only, 3 partitions, used
  for findings #2 and #3.
- `run.sh`: the full suite. It runs the real code (must pass), checks coverage,
  checks that every mutation is caught, reproduces each finding, and verifies
  each candidate fix. Without `LARGE=1` it takes about 10 minutes on 8 vCPUs,
  most of it the all-fixes real-environment check.

## Running

```sh
./run.sh                                   # suite without the main config
LARGE=1 ./run.sh                           # plus the main config (~4h)
nice -n 19 ionice -c 3 java -XX:+UseParallelGC -cp ~/tla2tools.jar \
  tlc2.TLC -workers auto -config PartitionDrain_small.cfg PartitionDrain.tla
```

`JAR=/path/to/tla2tools.jar ./run.sh` if the jar isn't at `~/tla2tools.jar`.

The large checks keep fingerprints off-heap and gzip TLC's on-disk BFS queue
(`BIG_JAVA` overrides the JVM flags; the default fits a 30G machine). Without
`-gzip` the queue takes about 300 bytes per queued state, over 20G
for the main config; with it, about 54. TLC's working files go under
`states/`, not `/tmp`, which is often RAM-backed.
Traces name each step through the `act` variable. It is excluded from the
state fingerprint through `VIEW View`.

## Properties

- `PartitionTracked`: for every partition with tasks in either table, a fresh
  root load with *either* config value would include that partition in its
  read count. This is the claim in the `StartScaleManager` comment ("whenever
  the active record has OtherHasTasks=false, its scale state supersedes the
  other"), stated as what it is for.
- `TableTracked`: for every table with tasks, a fresh load of that partition
  with either config value would read it. Either the table is active, or the
  active record has (or would be created with) `OtherHasTasks`.
- `LiveTracked`: every partition with tasks is inside the most recently
  published read count.
- `NotBothClear`: the two records of a partition never both have
  `OtherHasTasks=false`. This is the structural reason `TableTracked` holds.

## Switches

The real code is checked under three idealized environment assumptions. Each
has a switch that turns on the real behavior, and each switch reproduces a
finding:

| Constant | TRUE (idealized) | FALSE (real) |
|---|---|---|
| `AtomicTakeover` | takeover read + LWT are one step | read, then LWT conditional on range id only |
| `WriteIsTarget` | write count = target | write = max(target, read-1) (default ShrinkRatio/ShrinkDelta) |
| `FastPropagation` | children learn new scale info immediately | children learn it at arbitrary later times |

`Mut*` constants reintroduce bugs, including the code before #13390
(`MutNoMerge`). `Fix*` constants are fixes for the findings.
`FixTakeoverCAS` models #12299, which makes the takeover LWT also conditional
on a fingerprint of the metadata it read. The others are candidates.

## Abstractions and limits

- A task is gone once dispatched. GC is not modeled; `../fairness_queue_tla`
  covers the fair-queue GC race.
- A reader sees exactly the tasks in its table at takeover plus its own
  writes. Task ids come from the range, so a later owner's tasks are above an
  earlier owner's max read level. `fifo_queue_tla` and `fairness_queue_tla`
  check that the readers live up to this.
- Not modeled: versioned queues, forwarding and sync match, subqueues, LWTs
  that time out and apply later, clock skew between target versions, shadow
  mode, and disabling managed scaling.
- Bounded: a handful of loads, tasks, scaler decisions and ticks. Results are
  exhaustive within those bounds only.
