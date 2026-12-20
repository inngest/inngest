#!/bin/bash
set -euo pipefail
cd "$(dirname "$0")"
export CGO_ENABLED=0 GOMAXPROCS=4 GOMEMLIMIT=${GOMEMLIMIT:-320MiB}
items=${ITEMS:-3412000}
samples=${SAMPLES:-20000}
revision=$(git rev-parse --short=9 HEAD)
out="${OUTPUT:-../../$(date +%F)/$(date +%H%M%S)_${revision}_phase0-point-bloom}"
mkdir -p "$(dirname "$out")"
mkdir "$out"
echo "$out"
{
    date -u
    git rev-parse HEAD
    go version
    echo "GOMAXPROCS=$GOMAXPROCS GOMEMLIMIT=$GOMEMLIMIT ITEMS=$items SAMPLES=$samples"
    shasum -a 256 *.go point/*.go ../overlap/{main,filtered}.go compare.sh
    go test -count=1 -run 'Test(SnapshotTrust|BloomInsertionReplay|RunCoverage|Reopen|PointFilterInvalidation|LookupExactFallback|InterruptedMerge)' ./... ../overlap
    echo "go run . -phase tiers -items $items -samples $samples"
    go run . -phase tiers -items "$items" -samples "$samples" > "$out/hybrid.log" 2>&1
    date -u
    echo "go run ../overlap -point-bloom -n $items -segments 128 -probes $samples"
    go run ../overlap -point-bloom -n "$items" -segments 128 -probes "$samples" > "$out/pebble.log" 2>&1
    date -u
} >"$out/run.log" 2>&1
{
    echo "=== PHASE 0.2 SHARED NEGATIVE FILTER AND RELOCATION ==="
    echo "Buffered metadata only. Same deterministic IDs, 10 bits per final key and four probes."
    echo "Reopen closes files in one process. OS cache is retained. Go memory limit is soft."
    echo "Whole segment moves preserve slot offsets. Indirection is independent of direct update totals."
    echo "Pebble bytes include completed tables and the Bloom file. See debt and cache counters."
    for mode in hybrid pebble; do
        echo "=== $mode ==="
        grep -E '^(base=|phase=|account=|generation=|query=|restart=|filter_checkpoint=|moves_written_B=|verified_rows=)' "$out/$mode.log"
    done
} >"$out/SUMMARY.txt"
cat "$out/SUMMARY.txt"
