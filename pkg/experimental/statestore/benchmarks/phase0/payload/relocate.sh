#!/usr/bin/env bash
set -euo pipefail
cd "$(dirname "$0")/../../.."
export CGO_ENABLED="${CGO_ENABLED:-0}" GOMAXPROCS="${GOMAXPROCS:-4}" GC_JOBS="${GC_JOBS:-65537}"
export GC_CRASH_JOBS="${GC_CRASH_JOBS:-$GC_JOBS}"
out="benchmarks/$(date +%F)/$(date +%H%M%S)_$(git rev-parse --short=9 HEAD)_phase0-relocation"
mkdir -p "$(dirname "$out")"
mkdir "$out"
echo "$out"
{
 date -u
 git rev-parse HEAD
 go version
 echo "GC_JOBS=$GC_JOBS GC_CRASH_JOBS=$GC_CRASH_JOBS GOMAXPROCS=$GOMAXPROCS"
 shasum -a 256 benchmarks/phase0/payload/*.go
 go test -v -count=1 -timeout=30m -run '^TestRelocation(Crash)?$' ./benchmarks/phase0/payload
 go test -v -count=1 -timeout=10m -run '^TestReenqueue(OutcomeIgnoresTombstoneGC|AfterFailoverMatchesOldPrimary)$' ./queue/engine
 date -u
} 2>&1 | tee "$out/run.log"
{
 echo '=== Phase 0.2 physical relocation with concurrent tombstones ==='
 echo 'Two random readers, three cancellation writers, queue mutation codec and WAL. One file per generation.'
 echo 'Rebuilds from the synced file and WAL before and after rename. No power failure or distributed consensus.'
 echo 'gc_wa is copy bytes per original logical byte, excluding WAL traffic. Timing includes concurrent work.'
 grep -E 'gc_jobs=|exit_at=' "$out/run.log"
 echo 'Separate current queue checks cover cancellation, ID reuse, replica replay and promotion.'
 grep '^--- PASS: TestReenqueue' "$out/run.log"
} > "$out/SUMMARY.txt"
