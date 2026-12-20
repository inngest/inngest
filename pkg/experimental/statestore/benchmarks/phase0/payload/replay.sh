#!/usr/bin/env bash
set -euo pipefail
cd "$(dirname "$0")/../../.."
export REPLAY_JOBS="${REPLAY_JOBS:-5120}" CGO_ENABLED="${CGO_ENABLED:-0}"
out="benchmarks/$(date +%F)/$(date +%H%M%S)_$(git rev-parse --short=9 HEAD)_phase0-replay"
mkdir -p "$(dirname "$out")"
mkdir "$out"
echo "$out"
{
 date -u
 git rev-parse HEAD
 go version
 echo "REPLAY_JOBS=$REPLAY_JOBS CGO_ENABLED=$CGO_ENABLED"
 shasum -a 256 benchmarks/phase0/payload/*.go
 go test -run '^TestReplay$' -timeout 15m -count=1 -v ./benchmarks/phase0/payload
 date -u
} 2>&1 | tee "$out/run.log"
{
 echo '=== Phase 0.2 metadata replay prototype ==='
 echo 'Local WAL, real queue codec, 256 enqueues per record. 1229-byte items with 615 pseudorandom bytes.'
 echo 'Leases contain no payload reference. An in-memory scheduling map holds enqueue LSNs. A separate reference map is accessed at inspection.'
 echo 'Claim, extend and ack or requeue in groups of 32. Verify requeued payloads after measuring cold reads.'
 echo 'Encoded mutation bytes for one peer exclude transport overhead. WAL ratios use compressed bytes.'
 echo 'This measures offline replay against a new metadata model. No cluster, scheduler, Pebble, GC or failover.'
 grep 'replay_jobs=' "$out/run.log"
} > "$out/SUMMARY.txt"
