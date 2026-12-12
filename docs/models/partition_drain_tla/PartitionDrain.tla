--------------------------- MODULE PartitionDrain ---------------------------
(***************************************************************************)
(* Two kinds of "draining" in matching, and how they interact:            *)
(*                                                                         *)
(* 1. Fairness migration (per partition). Each partition has a metadata   *)
(*    record and a task table per backlog manager ("pri" = classic,       *)
(*    "fair" = fairness). The config picks the active table at load time. *)
(*    If the active record has OtherHasTasks, a draining backlog manager  *)
(*    takes over the other record and drains its tasks, then clears       *)
(*    OtherHasTasks on the active record. The drainer always writes       *)
(*    OtherHasTasks=true to the record it drains.                         *)
(*    Source: db.go (takeOverTaskQueueLocked, SetOtherHasTasks),          *)
(*    {pri,fair}_backlog_manager.go (initState, periodicSync),            *)
(*    physical_task_queue_manager.go (SetupDraining, FinishedDraining).   *)
(*                                                                         *)
(* 2. Dynamic partitioning (root partition only). The root's scale state  *)
(*    (target, backlog bits, target version) lives in the root's metadata *)
(*    record. Read count = max(target, highest backlog bit + 1). The root *)
(*    publishes scale info (read, write, version) to child partitions,    *)
(*    which reject writes for id >= write. After DrainBufferTime since    *)
(*    the target version, partitions >= target whose bit is set and that  *)
(*    report fully drained (with matching scale info) get their bit       *)
(*    cleared, shrinking the read count.                                  *)
(*    Source: scale_manager.go, task_queue_partition_manager.go           *)
(*    (checkPartitionCounts).                                             *)
(*                                                                         *)
(* The interaction (xnmlxkvm, #13390): the scale state is stored in       *)
(* whichever table's record is active, so on a switch the root merges the *)
(* other record's scale state (union of backlog bits) when its drainer    *)
(* loads, and defers starting the scale manager until then.               *)
(*                                                                         *)
(* Model:                                                                  *)
(* - Tasks are ids in tasks[p][t]. A task is gone once dispatched (GC is  *)
(*   not modeled; ../fairness_queue_tla covers it).                        *)
(* - Each partition load is an incarnation, incs[p][k]. Any number may be *)
(*   alive at once (ownership moves, membership disagreement). A stale    *)
(*   incarnation keeps reading, dispatching and running its scale manager *)
(*   until one of its range-fenced writes fails, which kills it. Crashes  *)
(*   can happen at any time; a crashed incarnation's in-flight write can  *)
(*   still land (it is fenced by range id like any other).                *)
(* - An incarnation's readers see exactly the tasks in its table when it  *)
(*   took over the record, plus its own writes (task ids are allocated    *)
(*   from the range, so later owners' tasks are above its max read level).*)
(*   seen sets are kept as subsets of tasks (dispatch removes the id      *)
(*   everywhere), so "drained" is "seen = {}".                            *)
(* - Takeover (RenewLease with rangeID 0) is a read, then an LWT bumping  *)
(*   the range id conditional only on the range id, writing back what was *)
(*   read. AtomicTakeover fuses the two.                                  *)
(* - The root's scale manager is atomic per decision: Scale (new target)  *)
(*   and DrainClear (describe one partition, clear its bit) each persist  *)
(*   with an LWT, then publish. Publishing is atomic with the write.      *)
(* - Children learn the published info at load, and later at arbitrary   *)
(*   times (Learn), or immediately if FastPropagation.                    *)
(* - Time: a global tick. A write that passed the partition-count check  *)
(*   at time s commits or fails by s + WriteTime. A drain clear needs     *)
(*   now - targetVersionTime >= BufferTime.                               *)
(* - Scale state timestamps: tv.n orders them (mergeScaleStates compares  *)
(*   them; clock skew is not modeled), tv.t is the time for the buffer.   *)
(* - Not modeled: versioned queues, forwarding/sync match, subqueues,     *)
(*   timed-out LWTs that later apply, MaxTarget, backlog counts, shadow   *)
(*   mode and disabling managed scaling (target 0).                        *)
(***************************************************************************)
EXTENDS Integers, FiniteSets, Sequences, TLC

CONSTANTS
    NumParts,         \* partitions 0..NumParts-1; 0 is the root
    Cfgs,             \* tables the config may pick at load: {"pri"} or {"pri","fair"}
    MaxLoadsRoot,     \* incarnations of the root partition
    MaxLoadsChild,    \* incarnations of each child partition
    MaxTasks,         \* total task ids (including initial tasks)
    MaxScale,         \* scaler decisions
    MaxTime,          \* ticks
    BufferTime,       \* DrainBufferTime, in ticks
    WriteTime,        \* max duration of a write after its partition-count check
    InitTarget,       \* initial root target
    InitDraining,     \* TRUE: all backlog bits start set (partitions >= target are draining)
    InitTaskParts,    \* partitions that start with one task in the pri table
    \* Assumptions about the environment / real-code behaviors (TRUE = idealized):
    AtomicTakeover,   \* takeover read+LWT is atomic
    WriteIsTarget,    \* write count = target (FALSE: real gradual shrink, read-1)
    FastPropagation,  \* children learn published scale info immediately
    \* Mutations (TRUE = deliberately broken code):
    MutNoMerge,         \* pre-#13390: root starts the scale manager from the active record only
    MutEarlyScaleMgr,   \* scale manager starts before the drainer; merge goes to the db only
    MutMergeSmOnly,     \* merge goes to the scale manager only, not the db's in-memory state
    MutDrainNoForceOht, \* drainer does not force OtherHasTasks=true on the record it drains
    MutNoWaitDrainInit, \* writes are accepted before the drainer has loaded
    \* Candidate fixes for issues found with the real-environment switches:
    FixTakeoverCAS,     \* takeover LWT also requires the record to be unchanged since the read (#12299)
    FixDrainAboveWrite, \* only clear backlog bits for id >= write (not id >= target)
    FixInflightBlocksDrain, \* a partition with an AddTask in flight is not fully drained
    FixPersistMerge     \* root persists the merged scale state (range-fenced) before starting the scale manager

Parts == 0..(NumParts - 1)
Children == Parts \ {0}
Tables == {"pri", "fair"}
Other(t) == IF t = "pri" THEN "fair" ELSE "pri"

MaxLoads(p) == IF p = 0 THEN MaxLoadsRoot ELSE MaxLoadsChild

Max2(a, b) == IF a >= b THEN a ELSE b
MaxOf(S) == CHOOSE x \in S : \A y \in S : y <= x

NoTv == [n |-> 0, t |-> 0]
NoScale == [target |-> 0, bits |-> {}, tv |-> NoTv]
NoInfo == [read |-> 0, write |-> 0, ver |-> NoTv]
NoMeta == [ex |-> FALSE, rid |-> 0, oht |-> FALSE, scale |-> NoScale]

\* bitSet.len
BitsLen(B) == IF B = {} THEN 0 ELSE MaxOf(B) + 1
\* scaleStateToReadCount
ReadCount(s) == Max2(s.target, BitsLen(s.bits))
\* scaleStateToInfo: allowedShrink is 1 for read < 20 with default settings
WriteCount(s) == IF WriteIsTarget THEN s.target ELSE Max2(s.target, ReadCount(s) - 1)
Info(s) == [read |-> ReadCount(s), write |-> WriteCount(s), ver |-> s.tv]

\* mergeScaleStates, without assigning the new target version.
MergeS(active, other) ==
    IF other = NoScale THEN active
    ELSE LET newer == IF other.tv.n > active.tv.n THEN other ELSE active
             older == IF other.tv.n > active.tv.n THEN active ELSE other
         IN [newer EXCEPT !.bits = newer.bits \cup older.bits]

InitScale == [target |-> InitTarget,
              bits |-> IF InitDraining THEN Parts ELSE 0..(InitTarget - 1),
              tv |-> [n |-> 1, t |-> -BufferTime]]

VARIABLES
    meta,      \* meta[p][t]: persisted metadata record
    tasks,     \* tasks[p][t]: task ids in the table
    incs,      \* incs[p]: sequence of incarnations of partition p
    pub,       \* scale info most recently published by a root incarnation
    inflight,  \* writes that passed the partition-count check, not yet committed
    now,
    nextTask,
    nextTv,
    nScale,
    act        \* the last action, for readable traces (excluded from the VIEW)

View == <<meta, tasks, incs, pub, inflight, now, nextTask, nextTv, nScale>>
vars == <<meta, tasks, incs, pub, inflight, now, nextTask, nextTv, nScale, act>>

(***************************************************************************)
(* Incarnation states:                                                     *)
(*   "aread" split takeover: active record read, LWT pending              *)
(*   "dnew"  active record owned, OtherHasTasks: drainer not yet loaded    *)
(*   "dread" split takeover: other record read, drainer LWT pending        *)
(*   "mwrite" FixPersistMerge: merged, writing it to the active record     *)
(*   "ready" initialized (WaitUntilInitialized returns)                    *)
(*   "dead"  crashed, unloaded or fenced                                   *)
(* Fields: arid/drid range ids owned in the active/other record; oht and  *)
(* dbs are the active db's in-memory OtherHasTasks and scale state; scale *)
(* is the scale manager's state (root only); aseen/dseen the tasks its    *)
(* active/draining readers can still dispatch; drn whether a drainer is   *)
(* running; rd a takeover read; info the child's known scale info.        *)
(***************************************************************************)
NewInc(p, c) ==
    [p |-> p, cfg |-> c, st |-> "new", arid |-> 0, drid |-> 0, oht |-> FALSE,
     scale |-> NoScale, dbs |-> NoScale, aseen |-> {}, dseen |-> {},
     drn |-> FALSE, rd |-> NoMeta, smOn |-> FALSE,
     info |-> IF p = 0 THEN NoInfo ELSE pub]

DeadInc(r) ==
    [p |-> r.p, cfg |-> r.cfg, st |-> "dead", arid |-> 0, drid |-> 0, oht |-> FALSE,
     scale |-> NoScale, dbs |-> NoScale, aseen |-> {}, dseen |-> {},
     drn |-> FALSE, rd |-> NoMeta, smOn |-> FALSE, info |-> NoInfo]

Alive(r) == r.st # "dead"
ActiveUp(r) == r.st \in {"dnew", "dread", "mwrite", "ready"}
CanWrite(r) == r.st = "ready" \/ (MutNoWaitDrainInit /\ ActiveUp(r))

\* validatePartitionCounts on the receiving partition (the root never rejects).
Accepts(r) ==
    \/ r.p = 0
    \/ LET i == r.info
       IN \/ i.read <= 0 \/ i.write <= 0 \/ i.write > i.read   \* missing or invalid: accept
          \/ r.p < i.read /\ r.p < i.write

\* Publish scale info (setState -> SetPartitionScale) given the new incs.
PubIncs(is, info) ==
    IF FastPropagation
    THEN [p \in Parts |-> IF p = 0 THEN is[p]
                          ELSE [k \in DOMAIN is[p] |->
                                  IF Alive(is[p][k]) THEN [is[p][k] EXCEPT !.info = info]
                                  ELSE is[p][k]]]
    ELSE is

Publish(is, s) ==
    /\ pub' = Info(s)
    /\ incs' = PubIncs(is, Info(s))

Kill(p, k) == incs' = [incs EXCEPT ![p][k] = DeadInc(@)]

-----------------------------------------------------------------------------

Init ==
    /\ meta = [p \in Parts |-> [t \in Tables |->
                 IF t = "pri"
                 THEN [ex |-> TRUE, rid |-> 1, oht |-> FALSE,
                       scale |-> IF p = 0 THEN InitScale ELSE NoScale]
                 ELSE NoMeta]]
    /\ \E ids \in [InitTaskParts -> 1..Cardinality(InitTaskParts)] :
          /\ \A p, q \in InitTaskParts : p # q => ids[p] # ids[q]
          /\ tasks = [p \in Parts |-> [t \in Tables |->
                        IF t = "pri" /\ p \in InitTaskParts THEN {ids[p]} ELSE {}]]
    /\ incs = [p \in Parts |-> <<>>]
    /\ pub = Info(InitScale)
    /\ inflight = {}
    /\ now = 0
    /\ nextTask = Cardinality(InitTaskParts) + 1
    /\ nextTv = 2
    /\ nScale = 0
    /\ act = <<"Init">>

\* Set incarnation k of partition p (k may be one past the end: a new load).
SetInc(p, k, r) ==
    [incs EXCEPT ![p] = IF k > Len(@) THEN Append(@, r) ELSE [@ EXCEPT ![k] = r]]

\* Active backlog manager's takeover succeeded with record contents rec (as
\* read), then initState: maybe start the scale manager, maybe SetupDraining.
ActiveTakeover(p, k, r, rec) ==
    LET oht == ~rec.ex \/ rec.oht          \* NotFound: canMigrate
        sc  == IF rec.ex THEN rec.scale ELSE NoScale
        rid == IF rec.ex THEN rec.rid + 1 ELSE 1
        sm  == p = 0 /\ (~oht \/ MutNoMerge \/ MutEarlyScaleMgr)
        r2  == [r EXCEPT !.st = IF oht THEN "dnew" ELSE "ready", !.arid = rid,
                         !.oht = oht, !.scale = sc, !.dbs = sc,
                         !.aseen = tasks[p][r.cfg], !.smOn = sm, !.rd = NoMeta]
        is  == SetInc(p, k, r2)
    IN /\ meta' = [meta EXCEPT ![p][r.cfg] =
                     [ex |-> TRUE, rid |-> rid, oht |-> oht, scale |-> sc]]
       /\ IF sm THEN Publish(is, sc) ELSE incs' = is /\ UNCHANGED pub
       /\ UNCHANGED <<tasks, inflight, now, nextTask, nextTv, nScale>>

\* A partition is loaded (on some node) with the config's table choice, and
\* its active backlog manager takes over the active record (or, with a split
\* takeover, reads it).
Load(p, c) ==
    LET k == Len(incs[p]) + 1
        r == NewInc(p, c)
    IN /\ Len(incs[p]) < MaxLoads(p)
       /\ IF AtomicTakeover
          THEN ActiveTakeover(p, k, r, meta[p][c])
          ELSE /\ incs' = SetInc(p, k, [r EXCEPT !.st = "aread", !.rd = meta[p][c]])
               /\ UNCHANGED <<meta, tasks, pub, inflight, now, nextTask, nextTv, nScale>>

\* The LWT is conditional on the range id only (or on not existing, for create).
LwtOk(cur, rd) ==
    IF FixTakeoverCAS THEN cur = rd ELSE cur.ex = rd.ex /\ cur.rid = rd.rid

ALwt(p, k) ==
    LET r == incs[p][k]
        cur == meta[p][r.cfg]
    IN /\ r.st = "aread"
       /\ IF LwtOk(cur, r.rd)
          THEN ActiveTakeover(p, k, r, r.rd)
          ELSE /\ Kill(p, k)
               /\ UNCHANGED <<meta, tasks, pub, inflight, now, nextTask, nextTv, nScale>>

\* Draining backlog manager's takeover of the other record succeeded with
\* contents rec, then its initState: on the root, StartScaleManager with
\* fromDraining=true merges the other record's scale state.
DrainerTakeover(p, k, rec) ==
    LET r       == incs[p][k]
        oc      == Other(r.cfg)
        orid    == IF rec.ex THEN rec.rid + 1 ELSE 1
        ooht    == IF rec.ex /\ MutDrainNoForceOht THEN rec.oht ELSE TRUE
        osc     == IF rec.ex THEN rec.scale ELSE NoScale
        doMerge == p = 0 /\ ~MutNoMerge
        m       == MergeS(r.dbs, osc)
        changed == m # r.dbs
        merged  == IF changed THEN [m EXCEPT !.tv = [n |-> nextTv, t |-> now]] ELSE r.dbs
        persist == doMerge /\ FixPersistMerge
        startSm == doMerge /\ ~MutEarlyScaleMgr /\ ~persist
        newDbs  == IF doMerge /\ ~MutMergeSmOnly THEN merged ELSE r.dbs
        newSc   == IF startSm \/ persist THEN merged ELSE r.scale
        r2      == [r EXCEPT !.st = IF persist THEN "mwrite" ELSE "ready",
                             !.drid = orid, !.dseen = tasks[p][oc],
                             !.drn = TRUE, !.dbs = newDbs, !.scale = newSc,
                             !.smOn = r.smOn \/ startSm, !.rd = NoMeta]
        is      == [incs EXCEPT ![p][k] = r2]
    IN /\ meta' = [meta EXCEPT ![p][oc] =
                     [ex |-> TRUE, rid |-> orid, oht |-> ooht, scale |-> osc]]
       /\ nextTv' = IF doMerge /\ changed THEN nextTv + 1 ELSE nextTv
       /\ IF startSm THEN Publish(is, newSc) ELSE incs' = is /\ UNCHANGED pub
       /\ UNCHANGED <<tasks, inflight, now, nextTask, nScale>>

DTakeover(p, k) ==
    /\ AtomicTakeover
    /\ incs[p][k].st = "dnew"
    /\ DrainerTakeover(p, k, meta[p][Other(incs[p][k].cfg)])

DRead(p, k) ==
    /\ ~AtomicTakeover
    /\ incs[p][k].st = "dnew"
    /\ incs' = [incs EXCEPT ![p][k].st = "dread",
                            ![p][k].rd = meta[p][Other(incs[p][k].cfg)]]
    /\ UNCHANGED <<meta, tasks, pub, inflight, now, nextTask, nextTv, nScale>>

DLwt(p, k) ==
    LET r == incs[p][k]
        cur == meta[p][Other(r.cfg)]
    IN /\ r.st = "dread"
       /\ IF LwtOk(cur, r.rd)
          THEN DrainerTakeover(p, k, r.rd)
          ELSE /\ Kill(p, k)
               /\ UNCHANGED <<meta, tasks, pub, inflight, now, nextTask, nextTv, nScale>>

\* FixPersistMerge: write the merged state to the active record (an LWT on
\* its range id), and only then start the scale manager.
MergeWrite(k) ==
    LET r == incs[0][k]
        cur == meta[0][r.cfg]
    IN /\ r.st = "mwrite"
       /\ IF cur.ex /\ cur.rid = r.arid
          THEN /\ meta' = [meta EXCEPT ![0][r.cfg] = [cur EXCEPT !.oht = r.oht, !.scale = r.dbs]]
               /\ Publish([incs EXCEPT ![0][k].st = "ready", ![0][k].smOn = TRUE], r.scale)
          ELSE /\ Kill(0, k)
               /\ UNCHANGED <<meta, pub>>
       /\ UNCHANGED <<tasks, inflight, now, nextTask, nextTv, nScale>>

\* periodicSync -> hasFinishedDraining -> FinishedDraining: persist
\* OtherHasTasks=false (with the rest of the in-memory metadata, including
\* the scale state) on the active record.
DrainDone(p, k) ==
    LET r == incs[p][k]
        cur == meta[p][r.cfg]
    IN /\ r.st = "ready" /\ r.drn
       /\ r.dseen = {}
       /\ IF cur.ex /\ cur.rid = r.arid
          THEN /\ meta' = [meta EXCEPT ![p][r.cfg] = [cur EXCEPT !.oht = FALSE, !.scale = r.dbs]]
               /\ incs' = [incs EXCEPT ![p][k].drn = FALSE, ![p][k].oht = FALSE,
                                       ![p][k].drid = 0]
          ELSE /\ Kill(p, k)
               /\ UNCHANGED meta
       /\ UNCHANGED <<tasks, pub, inflight, now, nextTask, nextTv, nScale>>

\* Active db's SyncState (periodic, and on Stop): write in-memory metadata if
\* changed, else verify ownership. Either way a lost range kills it.
ASync(p, k) ==
    LET r == incs[p][k]
        cur == meta[p][r.cfg]
    IN /\ ActiveUp(r)
       /\ IF cur.ex /\ cur.rid = r.arid
          THEN /\ cur.oht # r.oht \/ cur.scale # r.dbs
               /\ meta' = [meta EXCEPT ![p][r.cfg] = [cur EXCEPT !.oht = r.oht, !.scale = r.dbs]]
               /\ UNCHANGED incs
          ELSE /\ Kill(p, k)
               /\ UNCHANGED meta
       /\ UNCHANGED <<tasks, pub, inflight, now, nextTask, nextTv, nScale>>

\* Draining db's SyncState: its contents never change, so only a lost range matters.
DSync(p, k) ==
    LET r == incs[p][k]
        cur == meta[p][Other(r.cfg)]
    IN /\ Alive(r) /\ r.drn
       /\ ~(cur.ex /\ cur.rid = r.drid)
       /\ Kill(p, k)
       /\ UNCHANGED <<meta, tasks, pub, inflight, now, nextTask, nextTv, nScale>>

RemoveTask(p, t, x) ==
    LET ps == incs[p] IN
    /\ tasks' = [tasks EXCEPT ![p][t] = @ \ {x}]
    /\ incs' = [incs EXCEPT ![p] = [k \in DOMAIN ps |->
                  [ps[k] EXCEPT !.aseen = @ \ {x}, !.dseen = @ \ {x}]]]

\* Dispatch a task (stale owners dispatch too: the worker can still run it).
Dispatch(p, k) ==
    LET r == incs[p][k] IN
    /\ ActiveUp(r)
    /\ \E x \in r.aseen : RemoveTask(p, r.cfg, x)
    /\ UNCHANGED <<meta, pub, inflight, now, nextTask, nextTv, nScale>>

DDispatch(p, k) ==
    LET r == incs[p][k] IN
    /\ Alive(r) /\ r.drn
    /\ \E x \in r.dseen : RemoveTask(p, Other(r.cfg), x)
    /\ UNCHANGED <<meta, pub, inflight, now, nextTask, nextTv, nScale>>

\* AddTask: checkPartitionCounts passes, then the write is in flight.
AddStart(p, k) ==
    LET r == incs[p][k] IN
    /\ CanWrite(r)
    /\ nextTask <= MaxTasks
    /\ Accepts(r)
    /\ inflight' = inflight \cup
         {[p |-> p, k |-> k, t |-> r.cfg, rid |-> r.arid, id |-> nextTask, start |-> now]}
    /\ nextTask' = nextTask + 1
    /\ UNCHANGED <<meta, tasks, incs, pub, now, nextTv, nScale>>

\* CreateTasks: LWT on the range id. Lands even if the writer has since crashed.
AddCommit(w) ==
    LET cur == meta[w.p][w.t]
        r == incs[w.p][w.k]
    IN /\ inflight' = inflight \ {w}
       /\ IF cur.ex /\ cur.rid = w.rid
          THEN /\ tasks' = [tasks EXCEPT ![w.p][w.t] = @ \cup {w.id}]
               /\ incs' = IF Alive(r) THEN [incs EXCEPT ![w.p][w.k].aseen = @ \cup {w.id}]
                          ELSE incs
          ELSE /\ incs' = IF Alive(r) THEN [incs EXCEPT ![w.p][w.k] = DeadInc(@)] ELSE incs
               /\ UNCHANGED tasks
       /\ UNCHANGED <<meta, pub, now, nextTask, nextTv, nScale>>

\* Scale manager writes a new target (callScaler).
Scale(k, nt) ==
    LET r == incs[0][k]
        cur == meta[0][r.cfg]
        s == r.scale
        new == [target |-> nt, bits |-> s.bits \cup 0..(nt - 1), tv |-> [n |-> nextTv, t |-> now]]
    IN /\ Alive(r) /\ r.smOn
       /\ nScale < MaxScale
       /\ nt # s.target
       /\ nScale' = nScale + 1
       /\ IF cur.ex /\ cur.rid = r.arid
          THEN /\ meta' = [meta EXCEPT ![0][r.cfg] = [cur EXCEPT !.oht = r.oht, !.scale = new]]
               /\ nextTv' = nextTv + 1
               /\ Publish([incs EXCEPT ![0][k].scale = new, ![0][k].dbs = new], new)
          ELSE /\ Kill(0, k)
               /\ UNCHANGED <<meta, pub, nextTv>>
       /\ UNCHANGED <<tasks, inflight, now, nextTask>>

\* A child incarnation that would answer DescribeTaskQueuePartition with
\* partitionIsFullyDrained = true for the root's current scale state s.
FullyDrained(q, s) ==
    \E j \in DOMAIN incs[q] :
        LET c == incs[q][j] IN
        /\ c.st = "ready"
        /\ c.info = Info(s)
        /\ c.aseen = {}
        /\ c.dseen = {}
        /\ FixInflightBlocksDrain => ~\E w \in inflight : w.p = q /\ w.k = j

\* updateBacklogAndDrainState, for one partition q.
DrainClear(k, q) ==
    LET r == incs[0][k]
        cur == meta[0][r.cfg]
        s == r.scale
        new == [s EXCEPT !.bits = @ \ {q}]
    IN /\ Alive(r) /\ r.smOn
       /\ ReadCount(s) > 0 /\ s.target > 0
       /\ now - s.tv.t >= BufferTime
       /\ q \in s.bits /\ q >= s.target
       /\ FixDrainAboveWrite => q >= WriteCount(s)
       /\ FullyDrained(q, s)
       /\ IF cur.ex /\ cur.rid = r.arid
          THEN /\ meta' = [meta EXCEPT ![0][r.cfg] = [cur EXCEPT !.oht = r.oht, !.scale = new]]
               /\ Publish([incs EXCEPT ![0][k].scale = new, ![0][k].dbs = new], new)
          ELSE /\ Kill(0, k)
               /\ UNCHANGED <<meta, pub>>
       /\ UNCHANGED <<tasks, inflight, now, nextTask, nextTv, nScale>>

\* A child picks up the latest published scale info (user data long poll).
Learn(p, k) ==
    /\ ~FastPropagation
    /\ p # 0
    /\ Alive(incs[p][k])
    /\ incs[p][k].info # pub
    /\ incs' = [incs EXCEPT ![p][k].info = pub]
    /\ UNCHANGED <<meta, tasks, pub, inflight, now, nextTask, nextTv, nScale>>

Crash(p, k) ==
    /\ Alive(incs[p][k])
    /\ Kill(p, k)
    /\ UNCHANGED <<meta, tasks, pub, inflight, now, nextTask, nextTv, nScale>>

Tick ==
    /\ now < MaxTime
    /\ \A w \in inflight : now - w.start < WriteTime
    /\ now' = now + 1
    /\ UNCHANGED <<meta, tasks, incs, pub, inflight, nextTask, nextTv, nScale>>

IncIds == UNION {{<<p, k>> : k \in DOMAIN incs[p]} : p \in Parts}
RootKs == DOMAIN incs[0]

\* act records the action, so traces name it.
Next ==
    \/ \E p \in Parts, c \in Cfgs : Load(p, c) /\ act' = <<"Load", p, c>>
    \/ \E i \in IncIds : ALwt(i[1], i[2]) /\ act' = <<"ALwt", i[1], i[2]>>
    \/ \E i \in IncIds : DTakeover(i[1], i[2]) /\ act' = <<"DTakeover", i[1], i[2]>>
    \/ \E i \in IncIds : DRead(i[1], i[2]) /\ act' = <<"DRead", i[1], i[2]>>
    \/ \E i \in IncIds : DLwt(i[1], i[2]) /\ act' = <<"DLwt", i[1], i[2]>>
    \/ \E i \in IncIds : DrainDone(i[1], i[2]) /\ act' = <<"DrainDone", i[1], i[2]>>
    \/ \E i \in IncIds : ASync(i[1], i[2]) /\ act' = <<"ASync", i[1], i[2]>>
    \/ \E i \in IncIds : DSync(i[1], i[2]) /\ act' = <<"DSync", i[1], i[2]>>
    \/ \E i \in IncIds : Dispatch(i[1], i[2]) /\ act' = <<"Dispatch", i[1], i[2]>>
    \/ \E i \in IncIds : DDispatch(i[1], i[2]) /\ act' = <<"DDispatch", i[1], i[2]>>
    \/ \E i \in IncIds : AddStart(i[1], i[2]) /\ act' = <<"AddStart", i[1], i[2]>>
    \/ \E i \in IncIds : Learn(i[1], i[2]) /\ act' = <<"Learn", i[1], i[2]>>
    \/ \E i \in IncIds : Crash(i[1], i[2]) /\ act' = <<"Crash", i[1], i[2]>>
    \/ \E k \in RootKs : MergeWrite(k) /\ act' = <<"MergeWrite", k>>
    \/ \E k \in RootKs, nt \in 1..NumParts : Scale(k, nt) /\ act' = <<"Scale", k, nt>>
    \/ \E k \in RootKs, q \in Children : DrainClear(k, q) /\ act' = <<"DrainClear", k, q>>
    \/ \E w \in inflight : AddCommit(w) /\ act' = <<"AddCommit", w.p, w.k, w.id>>
    \/ Tick /\ act' = <<"Tick">>

Spec == Init /\ [][Next]_vars

-----------------------------------------------------------------------------
(* Properties *)

\* The scale state a fresh load of the root with config c would start the
\* scale manager with.
FreshScale(c) ==
    LET a   == meta[0][c]
        o   == meta[0][Other(c)]
        aS  == IF a.ex THEN a.scale ELSE NoScale
        oS  == IF o.ex THEN o.scale ELSE NoScale
        oht == ~a.ex \/ a.oht
    IN IF oht /\ ~MutNoMerge THEN MergeS(aS, oS) ELSE aS

\* Every partition with tasks would be read by a fresh root load, whichever
\* table the config picks. (A read count of 0 means "no scale state": the
\* root falls back to dynamic config, i.e. it has lost track.)
PartitionTracked ==
    \A p \in Children, t \in Tables :
        tasks[p][t] # {} => \A c \in Cfgs : p < ReadCount(FreshScale(c))

\* Every table with tasks would be read by a fresh load of its partition,
\* whichever table the config picks.
TableTracked ==
    \A p \in Parts, t \in Tables :
        tasks[p][t] # {} =>
            \A c \in Cfgs : t = c \/ ~meta[p][c].ex \/ meta[p][c].oht

\* Every partition with tasks is in the currently published read count.
LiveTracked ==
    \A p \in Children, t \in Tables : tasks[p][t] # {} => p < pub.read

\* Structural: the two records never both claim the other side is empty.
NotBothClear ==
    \A p \in Parts :
        ~(meta[p]["pri"].ex /\ meta[p]["fair"].ex /\ ~meta[p]["pri"].oht /\ ~meta[p]["fair"].oht)

\* Coverage: each of these should be reachable (checked by asserting the
\* negation and expecting a violation).
CovFairRootScale ==   \* a fair root runs the scale manager with merged state
    \E k \in DOMAIN incs[0] :
        incs[0][k].cfg = "fair" /\ incs[0][k].smOn /\ incs[0][k].scale.target > 0
CovFairDrained ==     \* some partition finished draining pri into fair
    \E p \in Parts : meta[p]["fair"].ex /\ ~meta[p]["fair"].oht
CovBackToPri ==       \* ... and then drained fair back into pri
    \E p \in Parts : meta[p]["fair"].ex /\ ~meta[p]["pri"].oht /\ meta[p]["pri"].rid > 2
CovBitCleared ==      \* the root shrank its read count
    \E c \in Tables : meta[0][c].ex /\ meta[0][c].scale # NoScale
                      /\ ReadCount(meta[0][c].scale) < NumParts
CovChildFair ==       \* a child has tasks in the fair table
    \E p \in Children : tasks[p]["fair"] # {}
CovChildBoth ==       \* a child has tasks in both tables
    \E p \in Children : tasks[p]["pri"] # {} /\ tasks[p]["fair"] # {}

NotCovFairRootScale == ~CovFairRootScale
NotCovFairDrained == ~CovFairDrained
NotCovBackToPri == ~CovBackToPri
NotCovBitCleared == ~CovBitCleared
NotCovChildFair == ~CovChildFair
NotCovChildBoth == ~CovChildBoth

=============================================================================
