#!/usr/bin/env bash
set -euo pipefail
cd "$(dirname "$0")/../../.."
export CGO_ENABLED="${CGO_ENABLED:-0}" JOBS="${JOBS:-65536}" POINTERS="${POINTERS:-64}" HOT_JOBS="${HOT_JOBS:-10000}"
parent="benchmarks/$(date +%F)"
out="$parent/$(date +%H%M%S)_$(git rev-parse --short=9 HEAD)_phase0-payload"
mkdir -p "$parent"
mkdir "$out"
echo "$out"
{
 date -u
 git rev-parse HEAD
 go version
 echo "JOBS=$JOBS POINTERS=$POINTERS HOT_JOBS=$HOT_JOBS CGO_ENABLED=$CGO_ENABLED"
 shasum -a 256 benchmarks/phase0/payload/placement_test.go
 go test -v -run '^Test(Placement|Hot)$' -count=1 -timeout=20m ./benchmarks/phase0/payload
 go test -run '^$' -bench '^BenchmarkFollowerWheelStorm$' -benchtime=1x -count=1 ./queue/engine
} 2>&1 | tee "$out/run.log"
{
 echo '=== Phase 0.2 local payload placement ==='
 echo 'OS files, one writer and one reader in separate phases. No physical WAL or networking.'
 echo 'Cron passes up to 4096 items. FIFO passes 32 items with a 16K read IOPS model for elephant.'
 echo 'The immutable prototype stores payloads and offsets only. Current includes full cold records.'
 echo 'The hot workload uses the real queue engine with LocalLog. FollowerWheelStorm uses SimFS and 5120 x 4096 B.'
 grep -E 'work=|hot_jobs=|MiB-read/storm|^go version|^JOBS=' "$out/run.log"
} > "$out/SUMMARY.txt"
