#!/usr/bin/env bash
set -euo pipefail
cd "$(dirname "$0")/../../.."
export CGO_ENABLED="${CGO_ENABLED:-0}" GOMAXPROCS="${GOMAXPROCS:-4}" MIXED_JOBS="${MIXED_JOBS:-65537}"
out="benchmarks/$(date +%F)/$(date +%H%M%S)_$(git rev-parse --short=9 HEAD)_phase0-mixed"
mkdir -p "$(dirname "$out")"
mkdir "$out"
echo "$out"
{
 date -u
 git rev-parse HEAD
 go version
 echo "MIXED_JOBS=$MIXED_JOBS GOMAXPROCS=$GOMAXPROCS"
 shasum -a 256 benchmarks/phase0/payload/{mixed,placement}_test.go
 go test -v -count=1 -timeout=30m -run '^TestMixed$' ./benchmarks/phase0/payload
 date -u
} > "$out/run.log" 2>&1
{
 echo '=== Phase 0.2 mixed placement with 1 in 8 jobs cancelled ==='
 echo 'Threshold -1 uses arrival order. 0 sorts each 4 MiB segment. Positive values also promote queues at batch boundaries.'
 echo '64 long queues. Skew adds 16 four-batch queues every four rounds. Each job occupies 1229 B.'
 echo 'Read amplification uses live bytes. Buffered files with application LRU. Offline packing excludes concurrent stream buffers.'
 grep 'mixed_jobs=' "$out/run.log"
} | tee "$out/SUMMARY.txt"
