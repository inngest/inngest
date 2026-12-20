#!/bin/bash
set -euo pipefail
cd "$(dirname "$0")"
export CGO_ENABLED=0 GOMAXPROCS=4 GOMEMLIMIT=384MiB
items=${ITEMS:-100000000}
samples=${SAMPLES:-100000}
revision=$(git rev-parse --short=9 HEAD)
out="${OUTPUT:-../../$(date +%F)/$(date +%H%M%S)_${revision}_phase0-hybrid}"
mkdir -p "$(dirname "$out")"
mkdir "$out"
echo "$out"
tmp=$(mktemp -d "${TMPDIR:-/tmp}/coldlookup.XXXXXXXX")
trap 'rm -rf "$tmp"' EXIT
{
 date -u
 git rev-parse HEAD
 go version
 echo "GOMAXPROCS=$GOMAXPROCS GOMEMLIMIT=$GOMEMLIMIT items=$items samples=$samples"
 shasum -a 256 *.go run.sh
 go build -o "$tmp/hybrid" .
 for phase in forced build lookup update resume verify; do
  window=32768
  if [[ "$phase" == lookup ]]; then window=24576; fi
  echo "$phase $window"
  "$tmp/hybrid" -phase "$phase" -dir "$tmp" -items "$items" -samples "$samples" -window "$window" > "$out/$phase.log"
  if [[ "$phase" == forced ]]; then shasum -a 256 "$tmp/forced.bin"; fi
  date -u
 done
} >"$out/run.log" 2>&1
{
 echo "=== PHASE 0.2 HYBRID POINT INDEX ==="
 echo "Buffered local disk. 24-byte item metadata only. 256 first-byte buckets."
 echo "Fresh process per phase. OS page cache retained. 384 MiB Go soft limit, 512 MiB target RSS."
 echo "Build bytes include temporary bucket writes. No payload, network, WAL or replicas."
 echo "Interruption after 128 buckets leaves the next file unpublished. Resume replays all delta rows."
 echo "Merge CPU includes concurrent lookups. Read counts measure explicit file calls."
 for phase in forced build lookup update resume verify; do
  echo
  cat "$out/$phase.log"
 done
} >"$out/SUMMARY.txt"
cat "$out/SUMMARY.txt"
