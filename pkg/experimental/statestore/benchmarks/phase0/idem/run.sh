#!/usr/bin/env bash
set -euo pipefail
cd "$(dirname "$0")/../../.."
export CGO_ENABLED="${CGO_ENABLED:-0}" CREATES="${CREATES:-4096}" GOMAXPROCS="${GOMAXPROCS:-4}"
out="benchmarks/$(date +%F)/$(date +%H%M%S)_$(git rev-parse --short=9 HEAD)_phase0-idem"
mkdir -p "$(dirname "$out")"
mkdir "$out"
echo "$out"
{
 date -u
 git rev-parse HEAD
 go version
 echo "CREATES=$CREATES GOMAXPROCS=$GOMAXPROCS CGO_ENABLED=$CGO_ENABLED"
 shasum -a 256 benchmarks/phase0/idem/*.go benchmarks/phase0/idem/*.sh
 go test -v -run '^TestCompetingCreates$' -count=1 ./benchmarks/phase0/idem
 for k in 1 4; do
   STRIPES=$k go test -v -run '^TestCreate$' -count="${TRIALS:-3}" -timeout 10m ./benchmarks/phase0/idem
 done
 date -u
} 2>&1 | tee "$out/run.log"
{
 echo '=== Phase 0.3 local create prototype ==='
 echo 'One process, RF1. Four Run shards, 64 workers, 1024-byte events, one duplicate per four creates.'
 echo 'Live keys only. No RPCs, replication, deletes or restarts. Each run uses temporary WAL coordinators.'
 echo 'Colocated uses the Run global key in CreateRecord plus an in-memory ownership index.'
 echo 'The striped node comparison with failover and independent key retention is pending Phase 0.5.1.'
 grep -E 'wal_records=|mode=|^go version|^CREATES=' "$out/run.log"
} > "$out/SUMMARY.txt"
