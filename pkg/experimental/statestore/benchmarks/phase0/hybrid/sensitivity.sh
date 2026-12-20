#!/bin/bash
set -euo pipefail
cd "$(dirname "$0")"
export CGO_ENABLED=0 GOMAXPROCS=4 GOMEMLIMIT=384MiB HYBRID_SENSITIVITY=1
export ITEMS=${ITEMS:-100000000} SAMPLES=${SAMPLES:-10000}
revision=$(git rev-parse --short=9 HEAD)
out="${OUTPUT:-../../$(date +%F)/$(date +%H%M%S)_${revision}_phase0-hybrid-sensitivity}"
mkdir -p "$(dirname "$out")"
mkdir "$out"
echo "$out"
{
 date -u
 git rev-parse HEAD
 go version
 echo "GOMAXPROCS=$GOMAXPROCS GOMEMLIMIT=$GOMEMLIMIT ITEMS=$ITEMS SAMPLES=$SAMPLES"
 shasum -a 256 *.go sensitivity.sh
 go test -count=1 -timeout=20m -v -run '^TestSensitivity$' .
 date -u
} >"$out/run.log" 2>&1
{
 echo "=== HYBRID RELOCATION AND CACHE SENSITIVITY ==="
 echo "Metadata only. Fresh files for cache bypass. Host and device caches can still affect measurements."
 echo "Relocations overwrite the reference of existing IDs. The ratio includes delta and bucket rewrites."
 grep -E '^(policy=|phase=|window_bytes=|case=|--- PASS)' "$out/run.log"
} >"$out/SUMMARY.txt"
cat "$out/SUMMARY.txt"
