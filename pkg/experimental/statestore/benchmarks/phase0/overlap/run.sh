#!/bin/bash
set -euo pipefail
cd "$(dirname "$0")"
export GOMAXPROCS=4 CGO_ENABLED=0 GOMEMLIMIT=384MiB
items=${ITEMS:-100000000}
scheduled=${SCHEDULED:-5000000}
probes=${PROBES:-100000}
revision=$(git rev-parse --short=9 HEAD)
out="${OUTPUT:-../../$(date +%F)/$(date +%H%M%S)_${revision}_phase0-overlap}"
mkdir -p "$(dirname "$out")"
mkdir "$out"
echo "$out"
tmp=$(mktemp -d "${TMPDIR:-/tmp}/overlap.XXXXXXXX")
cleanup_overlap(){
    for file in "$tmp/overlap" "$tmp/forced.bin" "$tmp/pilot/forced.bin"; do
        if [[ -f "$file" ]]; then rm "$file"; fi
    done
    if [[ -d "$tmp/pilot" ]]; then rmdir "$tmp/pilot"; fi
    rmdir "$tmp"
}
trap cleanup_overlap EXIT
run_overlap_case(){
    name=$1
    shift
    echo "Running $name $*"
    date -u
    "$tmp/overlap" "$@" >"$out/$name.log" 2>&1
}
{
    date -u
    go version
    git rev-parse HEAD
    echo "GOMAXPROCS=$GOMAXPROCS CGO_ENABLED=$CGO_ENABLED GOMEMLIMIT=$GOMEMLIMIT"
    go build -o "$tmp/overlap" .
    go test -count=1 . >"$out/tests.log"
    go run ../hybrid -phase forced -items "$items" -samples "$probes" -dir "$tmp"
    shasum -a 256 "$tmp/forced.bin"
    run_overlap_case point_sst128 -n "$items" -segments 128 -probes "$probes" -forced "$tmp/forced.bin"
    for segments in 1 128 0; do
        name="schedule_sst$segments"
        if [[ $segments == 0 ]]; then name=schedule_batch512; fi
        run_overlap_case "$name" -schedule -n "$scheduled" -segments "$segments" -probes "$probes"
    done
    if [[ ${POINT_BATCH:-0} == 1 ]]; then
        run_overlap_case point_batch512 -n "$items" -segments 0 -probes "$probes" -forced "$tmp/forced.bin"
    fi
    if [[ ${PILOT:-0} == 1 ]]; then
        mkdir "$tmp/pilot"
        go run ../hybrid -phase forced -items 1000000 -samples 10000 -dir "$tmp/pilot"
        for segments in 1 128; do
            run_overlap_case "pilot_sst$segments" -n 1000000 -segments "$segments" -probes 10000 -forced "$tmp/pilot/forced.bin"
        done
    fi
    date -u
} >"$out/run.log" 2>&1
./summarize.sh "$out"
