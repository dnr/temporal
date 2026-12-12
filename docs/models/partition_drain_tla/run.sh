#!/usr/bin/env bash
# Check the PartitionDrain model: the real code under idealized assumptions
# must pass, every mutation must be caught, each real-environment switch
# reproduces its finding, and each candidate fix removes it.
set -uo pipefail
cd "$(dirname "$0")"

JAR=${JAR:-$HOME/tla2tools.jar}
WORKERS=${WORKERS:-auto}
# Large checks (LARGE=1) keep fingerprints off-heap and gzip the disk queue.
# Defaults fit a 30G machine; ~500M states need ~4G of fingerprints.
BIG_JAVA=${BIG_JAVA:--Xmx8g -XX:MaxDirectMemorySize=16g -Dtlc2.tool.fp.FPSet.impl=tlc2.tool.fp.OffHeapDiskFPSet}
JAVA_OPTS=""
TLC_OPTS=""
TLC() {
  # shellcheck disable=SC2086
  nice -n 19 ionice -c 3 java -XX:+UseParallelGC $JAVA_OPTS -cp "$JAR" tlc2.TLC \
    -workers "$WORKERS" -noGenerateSpecTE $TLC_OPTS "$@"
}

fail=0

# check <desc> <pass|fail> <base-cfg> <expected-output-regex> [sed-expr]...
check() {
  local desc=$1 expect=$2 base=$3 pattern=$4; shift 4
  local cfg=mut_tmp.cfg e
  cp "$base" "$cfg"
  for e in "$@"; do sed -i "$e" "$cfg"; done
  if [[ $# -gt 0 ]] && cmp -s "$cfg" "$base"; then
    echo "FAIL: $desc: cfg edit changed nothing (flag renamed?)"; fail=1; return
  fi
  local out status meta
  mkdir -p states; meta=$(mktemp -d -p states)
  out=$(TLC -metadir "$meta" -config "$cfg" PartitionDrain.tla 2>&1)
  status=$?
  rm -rf "$meta"
  if [[ $expect == pass && $status -ne 0 ]]; then
    echo "FAIL: $desc: expected pass, TLC found an error:"
    echo "$out" | grep -E "^Error:" | head -3
    fail=1
  elif [[ $expect == fail && $status -eq 0 ]]; then
    echo "FAIL: $desc: expected TLC to find a violation, but it passed"
    fail=1
  elif ! echo "$out" | grep -qE "$pattern"; then
    echo "FAIL: $desc: output did not match /$pattern/:"
    echo "$out" | grep -E "^Error:" | head -3
    fail=1
  else
    echo "ok: $desc"
  fi
  rm -f "$cfg"
}

on()   { echo "s/^  $1 = FALSE$/  $1 = TRUE/"; }
off()  { echo "s/^  $1 = TRUE$/  $1 = FALSE/"; }
set_() { echo "s/^  $1 = .*$/  $1 = $2/"; }
inv()  { echo "s/^  NotBothClear$/  NotBothClear\n  $1/"; }
drop() { echo "/^  $1$/d"; }

OK="No error has been found"
SMALL=PartitionDrain_small.cfg
SCALE=PartitionDrain_scaling.cfg

echo "=== real code, idealized environment (expect pass) ==="
# LiveTracked is excluded here: see finding #4 (and its fix below).
check "both features, small: durable properties" pass $SMALL "$OK" "$(drop LiveTracked)"
check "scaling only, 3 partitions" pass $SCALE "$OK"

echo "=== coverage (expect each state to be reachable) ==="
for c in FairRootScale FairDrained BackToPri BitCleared ChildFair; do
  check "reachable: $c" fail $SMALL "Invariant NotCov$c is violated" "$(inv NotCov$c)"
done

echo "=== mutations (expect violations) ==="
check "MutNoMerge (code before #13390): fresh root load loses partitions" \
  fail $SMALL "Invariant PartitionTracked is violated" "$(on MutNoMerge)"
check "MutEarlyScaleMgr: scale manager runs with unmerged state" \
  fail $SMALL "Invariant (LiveTracked|PartitionTracked) is violated" "$(on MutEarlyScaleMgr)"
check "MutMergeSmOnly: merged state never persisted" \
  fail $SMALL "Invariant PartitionTracked is violated" "$(on MutMergeSmOnly)"
check "MutDrainNoForceOht: both records claim the other is empty" \
  fail $SMALL "Invariant (NotBothClear|TableTracked) is violated" "$(on MutDrainNoForceOht)"
check "MutNoWaitDrainInit: writes before the drainer fences the old owner" \
  fail $SMALL "Invariant TableTracked is violated" "$(on MutNoWaitDrainInit)"

echo "=== real environment: findings (expect violations on the real code) ==="
check "finding #1 (known, #12299): split takeover restores stale scale state" \
  fail $SMALL "Invariant PartitionTracked is violated" "$(off AtomicTakeover)"
check "finding #2: gradual write shrink clears a writable partition" \
  fail $SCALE "Invariant PartitionTracked is violated" "$(off WriteIsTarget)"
check "finding #3: slow scale info propagation defeats the drain buffer" \
  fail $SCALE "Invariant PartitionTracked is violated" "$(off FastPropagation)" \
  "$(set_ NumParts 2)" "$(set_ MaxScale 2)" "$(set_ MaxTime 3)"
check "drain buffer shorter than a write" \
  fail $SCALE "Invariant PartitionTracked is violated" \
  "$(set_ BufferTime 1)" "$(set_ WriteTime 2)" "$(set_ NumParts 2)" "$(set_ MaxScale 2)" "$(set_ MaxTime 3)"

check "finding #4: stale root publishes scale info after its drainer loads" \
  fail $SMALL "Invariant LiveTracked is violated" "$(set_ InitDraining FALSE)"

echo "=== fixes (expect pass) ==="
check "fix #1: FixTakeoverCAS (#12299, metadata fingerprint condition)" \
  pass $SMALL "$OK" "$(off AtomicTakeover)" "$(on FixTakeoverCAS)"
check "fix #2 needs both: FixDrainAboveWrite alone is not enough" \
  fail $SCALE "Invariant PartitionTracked is violated" "$(off WriteIsTarget)" "$(on FixDrainAboveWrite)"
check "fix #2 needs both: FixInflightBlocksDrain alone is not enough" \
  fail $SCALE "Invariant PartitionTracked is violated" "$(off WriteIsTarget)" "$(on FixInflightBlocksDrain)"
check "fix #2: FixDrainAboveWrite + FixInflightBlocksDrain" \
  pass $SCALE "$OK" "$(off WriteIsTarget)" "$(on FixDrainAboveWrite)" "$(on FixInflightBlocksDrain)"
check "fix #3: FixInflightBlocksDrain" \
  pass $SCALE "$OK" "$(off FastPropagation)" "$(on FixInflightBlocksDrain)" \
  "$(set_ NumParts 2)" "$(set_ MaxScale 2)" "$(set_ MaxTime 3)"
check "fix #3 makes the buffer unnecessary" \
  pass $SCALE "$OK" "$(on FixInflightBlocksDrain)" \
  "$(set_ BufferTime 1)" "$(set_ WriteTime 2)" "$(set_ NumParts 2)" "$(set_ MaxScale 2)" "$(set_ MaxTime 3)"

check "fix #4: FixPersistMerge (small)" \
  pass $SMALL "$OK" "$(set_ InitDraining FALSE)" "$(on FixPersistMerge)"

echo "=== real environment, all fixes (expect pass) ==="
check "scaling only, all three switches real, all fixes" \
  pass $SCALE "$OK" "$(off WriteIsTarget)" "$(off AtomicTakeover)" "$(off FastPropagation)" \
  "$(set_ MaxLoadsRoot 2)" "$(set_ MaxScale 2)" "$(set_ MaxTime 3)" \
  "$(on FixDrainAboveWrite)" "$(on FixInflightBlocksDrain)" "$(on FixTakeoverCAS)"

if [[ ${LARGE:-0} == 1 ]]; then
  echo "=== large: main config (~2h each on 8 vCPUs) ==="
  JAVA_OPTS=$BIG_JAVA TLC_OPTS="-gzip -fpmem 0.95"
  check "both features, main: durable properties" pass PartitionDrain.cfg "$OK" "$(drop LiveTracked)"
  check "fix #4: FixPersistMerge (main)" pass PartitionDrain.cfg "$OK" "$(on FixPersistMerge)"
  JAVA_OPTS="" TLC_OPTS=""
else
  echo "(skipping the large main-config checks; LARGE=1 runs them)"
fi

if [[ $fail -ne 0 ]]; then echo "=== FAILURES ==="; exit 1; fi
echo "=== all checks passed ==="
