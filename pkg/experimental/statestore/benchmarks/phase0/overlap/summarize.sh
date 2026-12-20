#!/bin/bash
set -euo pipefail
out=$1
files=("$out"/point_*.log "$out"/schedule_*.log)
for file in "${files[@]}"; do
    grep -q '^verified_rows=.*errors=0$' "$file" || { echo "Incomplete $file" >&2; exit 1; }
done
{
    echo '=== PHASE 0.2 REPEATED OVERLAPPING PEBBLE WRITES ==='
    echo 'Local metadata only. GOMAXPROCS=4 per process. 384 MiB Go soft limit plus 128 MiB cache budget.'
    echo 'No WAL, cold payload, O_DIRECT, RF3 or network. Each reopen uses a new Pebble cache and retains OS page cache.'
    echo 'WA counts observed ingested, flushed and compacted SST bytes divided by logical mutation bytes.'
    echo 'Sampled maxima. Settled means three quiet samples or a 120s timeout. Check residual debt and active compactions.'
    echo 'The delta phase starts on a reopened DB and its byte counts exclude the initial build.'
    for file in "${files[@]}"; do
        echo
        echo "=== $(basename "$file") ==="
        grep -E '^(go=|phase=|open_ms|reopen_delta_ms|probe_|verified_rows)' "$file"
    done
} >"$out/SUMMARY.txt"
python3 "$(dirname "$0")/results.py" "${files[@]}" >"$out/results.csv"
if [[ -f "$out/pilot_sst1.log" ]]; then
    python3 "$(dirname "$0")/results.py" "$out"/pilot_*.log >"$out/pilot.csv"
fi
cat "$out/SUMMARY.txt"
