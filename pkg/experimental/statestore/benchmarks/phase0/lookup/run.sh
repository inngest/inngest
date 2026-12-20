#!/bin/bash
set -euo pipefail
cd "$(dirname "$0")"
revision=$(git rev-parse --short=9 HEAD)
out="../../$(date +%F)/$(date +%H%M%S)_${revision}_phase0-lookup"
mkdir -p "$(dirname "$out")"
mkdir "$out"
echo "$out"
export CGO_ENABLED=0 GOMAXPROCS=${GOMAXPROCS:-4}
items=${ITEMS:-5000000}
samples=${SAMPLES:-10000}
fanout=${FANOUT:-100000000}
{
    date -u
    git rev-parse HEAD
    go version
    echo "GOMAXPROCS=$GOMAXPROCS CGO_ENABLED=$CGO_ENABLED items=$items samples=$samples fanout=$fanout"
    shasum -a 256 *.go run.sh
    go test -count=1 .
    go run . -items "$items" -samples "$samples" >"$out/lookup.log"
    go run . -modes fanout -items "$fanout" -samples "$samples" >"$out/fanout.log"
    if [[ ${LOOKUP_STRESS:-0} == 1 ]]; then
        go test -v -count=1 -run '^TestLargeManifestMiss$' . >"$out/negative_exact.log"
        go test -v -count=1 -run '^TestSortedSchedule$' . >"$out/schedule_sst.log"
    fi
    date -u
} >"$out/run.log" 2>&1
{
    echo "=== PHASE 0.2 COLD INDEX MICROBENCHMARK ==="
    echo "Local metadata only. One run. Payload, WAL, replication and O_DIRECT I/O excluded."
    echo "Bloom fanout counts candidate segments. No reads after the filter probe in fanout mode."
    echo "Manifest verification uses OS-cached ReadAt. Compact uses resident sorted rows."
    echo "Each Pebble count includes completed SST flush, ingest and compaction bytes at final flush."
    echo "Schedule writes two keys per job for one queue per job at a single deadline."
    echo "Cancel uses an in-memory delta. GC copies segment ID arrays concurrently."
    echo "Results describe these prototypes only. See benchmarks/phase0/lookup/README.md."
    cat "$out/lookup.log" "$out/fanout.log"
    if [[ ${LOOKUP_STRESS:-0} == 1 ]]; then
        cat "$out/negative_exact.log" "$out/schedule_sst.log"
    fi
} >"$out/SUMMARY.txt"
cat "$out/SUMMARY.txt"
