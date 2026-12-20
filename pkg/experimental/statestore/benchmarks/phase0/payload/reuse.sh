#!/usr/bin/env bash
set -euo pipefail
cd "$(dirname "$0")/../../.."
export CGO_ENABLED="${CGO_ENABLED:-0}" GOMAXPROCS="${GOMAXPROCS:-4}" REUSE_JOBS="${REUSE_JOBS:-500000}"
out="benchmarks/$(date +%F)/$(date +%H%M%S)_$(git rev-parse --short=9 HEAD)_phase0-reuse"
mkdir -p "$(dirname "$out")"
mkdir "$out"
echo "$out"
{
    date -u
    git rev-parse HEAD
    go version
    echo "REUSE_JOBS=$REUSE_JOBS GOMAXPROCS=$GOMAXPROCS CGO_ENABLED=$CGO_ENABLED"
    shasum -a 256 benchmarks/phase0/payload/*.go
    go test -v -count=1 -timeout=30m -run '^TestRelocationReuse$' ./benchmarks/phase0/payload
    date -u
} 2>&1 | tee "$out/run.log"
{
    echo '=== Phase 0.2 immutable payload relocation with concurrent ID reuse ==='
    echo 'Two writers contest the same canceled IDs. Retry owners must match both the caller and replay.'
    echo 'Process exits retain the OS page cache. The logged exit adds one synced enqueue before writing its delta.'
    echo 'The parent rebuilds the physical index and replays the WAL without reusing the delta file.'
    grep 'reuse_exit=' "$out/run.log"
    grep '^--- PASS: TestRelocationReuse' "$out/run.log"
} > "$out/SUMMARY.txt"
