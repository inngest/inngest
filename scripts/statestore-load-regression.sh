#!/usr/bin/env bash
# Stage 1.7 regression gate for the statestore shard runtime extraction
# (docs/plans/011-statestore-shard-runtime.md).
#
# Runs:
#   1. Stage 0 open-loop RF=3 TCP load harness (TestOpenLoopRF3LoadHarness),
#      --runs times.  the gate reads the raw LOADROW JSON lines, not the table.
#   2. Runs blocked-cold-read isolation benchmark (BenchmarkRunsBlockedColdReadIsolation)
#   3. Fast engine regression benchmarks:
#        - BenchmarkEngineSaveStep
#        - BenchmarkEngineCreate
#        - BenchmarkTieredSaveStepParallelWAL2ms
#        - BenchmarkTableLoopLifecycle
#
# Noise model.  every metric keeps all of its samples (one per load run or per
# -count benchmark run).  the gate compares the current median against
#   base_median * (1 + tol) + (base_worst - base_median) + floor
# so the spread of the baseline runs widens the band for that metric only.
#
# Modes:
#   --record <baseline.json>   Record current samples and raw benchmark output.
#   --compare <baseline.json>  Compare against a baseline from the same host
#                              and the same profile.
#   --current <run.json>       Use a recorded run as the current run.  nothing
#                              runs.
#   --smoke                    Short profile with wide tolerances.  it checks the
#                              mechanics (every row and metric present, zero
#                              rejections) and flags only gross regressions.
set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
REPO_ROOT="$(cd "${SCRIPT_DIR}/.." && pwd)"
STATESTORE_ROOT="${REPO_ROOT}/pkg/experimental/statestore"

RECORD_PATH=""
COMPARE_PATH=""
CURRENT_PATH=""
RAW_BENCH_OUT=""
SMOKE=0
SKIP_LOAD=0
SKIP_BENCH=0
NO_BENCHSTAT=0
FORCE_HOST=0
FORCE_CONFIG=0
INJECT_SLOWDOWN="1.0"

RATES=""
DURATION=""
BENCH_COUNT=""
BENCHTIME=""
TABLE_BENCHTIME=""
LOAD_RUNS=""

P50_TOL_PCT=""
P99_TOL_PCT=""
THROUGHPUT_TOL_PCT=""
BENCH_NS_TOL_PCT=""
ALLOCS_TOL_PCT=""
ALLOCS_SLACK=""
APPLY_LAG_SLACK=""
PERSIST_LAG_SLACK=""
SET_P50_TOL_PCT=""
SET_P99_TOL_PCT=""
PEBBLE_WA_TOL_PCT=""
PEBBLE_WA_SLACK=""
LATENCY_FLOOR_US=""
MAX_REJECT_PCT="0.0"
MAX_REJECT_COUNT="-1"

usage() {
  cat <<'USAGE'
Usage: scripts/statestore-load-regression.sh [OPTIONS]

Run the Stage 0 statestore open-loop load harness, the cold-read isolation
benchmark and the fast engine regression benchmarks.  Optionally record a JSON
baseline or compare against one.

Options:
  --record <path.json>        Record current samples and raw benchmark text to JSON.
  --compare <path.json>       Compare the current run against a recorded baseline.
  --current <path.json>       Use a recorded run as the current run and run nothing.
  --smoke                     Short profile (-short load harness, 3 runs, short
                              benchtimes) with wide tolerances.
  --runs <n>                  Load harness runs (default: 3).
  --rates <csv>               Offered RPS sweep (STATESTORE_LOAD_RATES, e.g. "200,500").
  --duration <dur>            Per-rate window (STATESTORE_LOAD_DURATION, e.g. "2s").
  --count <n>                 go test -count for benchmarks (default: 10; smoke: 3).
  --benchtime <spec>          -benchtime for record/engine benchmarks
                              (default: 500ms; smoke: 50ms).
  --table-benchtime <spec>    -benchtime for BenchmarkTableLoopLifecycle
                              (default: 100x; smoke: 10x).
  --p50-tol-pct <float>       p50 latency increase % (default: 3; smoke: 60).
  --p99-tol-pct <float>       p99/p999 latency increase % (default: 5; smoke: 60).
  --throughput-tol-pct <f>    achieved_rps / ops/s drop % (default: 5; smoke: 40).
  --bench-ns-tol-pct <float>  ns/op increase % (default: 5; smoke: 60).
  --allocs-tol-pct <float>    allocs/op increase % (default: 2; smoke: 25).
  --allocs-slack <float>      Additive allocs/op slack (default: 2; smoke: 8).
  --apply-lag-slack <int>     Additive apply lag C-A slack in records (default: 4; smoke: 16).
  --persist-lag-slack <int>   Additive persist lag C-P slack in records (default: 8; smoke: 16).
  --set-p50-tol-pct <float>   set-p50-us increase % (default: --p50-tol-pct).
  --set-p99-tol-pct <float>   set-p99-us increase % (default: --p99-tol-pct).
  --pebble-wa-tol-pct <float> pebble-WA increase % (default: 5).  smoke checks
                              only that pebble-WA exists.
  --pebble-wa-slack <float>   Additive pebble-WA slack (default: 0.02).
  --latency-floor-us <float>  Additive slack on every latency metric in microseconds
                              (default: 20; smoke: 250).
  --max-reject-pct <float>    Max open-loop rejection rate % (default: 0.0, which
                              requires zero raw rejections).
  --max-reject-count <int>    Max raw rejected ops per row (-1 = derived from
                              --max-reject-pct).
  --force-host                Compare even when the baseline host differs.
  --force-config              Compare even when the baseline profile differs.
  --inject-slowdown <factor>  Multiply every current latency and ns/op by factor
                              and divide throughput by it.  tests the gate itself.
  --raw-bench-out <path>      Also save raw Go benchmark output to a file.
  --skip-load                 Skip TestOpenLoopRF3LoadHarness.
  --skip-bench                Skip Go benchmarks.
  --no-benchstat              Skip benchstat even if it is installed.
  -h, --help                  Show this help text and exit.

Examples:
  # Two smoke runs on one machine
  scripts/statestore-load-regression.sh --smoke --record /tmp/a.json
  scripts/statestore-load-regression.sh --smoke --record /tmp/b.json --compare /tmp/a.json

  # Check that the gate flags a 2x slowdown, without running anything
  scripts/statestore-load-regression.sh --smoke --current /tmp/b.json \
    --compare /tmp/a.json --inject-slowdown 2

  # Full baseline and comparison on the reference machine
  scripts/statestore-load-regression.sh --record /tmp/statestore-baseline.json
  scripts/statestore-load-regression.sh --compare /tmp/statestore-baseline.json
USAGE
}

require_arg() {
  if [[ $# -lt 2 || -z "${2:-}" ]]; then
    echo "error: option $1 requires a value" >&2
    exit 2
  fi
}

while [[ $# -gt 0 ]]; do
  case "$1" in
    --record) require_arg "$@"; RECORD_PATH="$2"; shift 2 ;;
    --compare) require_arg "$@"; COMPARE_PATH="$2"; shift 2 ;;
    --current) require_arg "$@"; CURRENT_PATH="$2"; shift 2 ;;
    --smoke) SMOKE=1; shift ;;
    --runs) require_arg "$@"; LOAD_RUNS="$2"; shift 2 ;;
    --rates) require_arg "$@"; RATES="$2"; shift 2 ;;
    --duration) require_arg "$@"; DURATION="$2"; shift 2 ;;
    --count) require_arg "$@"; BENCH_COUNT="$2"; shift 2 ;;
    --benchtime) require_arg "$@"; BENCHTIME="$2"; shift 2 ;;
    --table-benchtime) require_arg "$@"; TABLE_BENCHTIME="$2"; shift 2 ;;
    --p50-tol-pct) require_arg "$@"; P50_TOL_PCT="$2"; shift 2 ;;
    --p99-tol-pct) require_arg "$@"; P99_TOL_PCT="$2"; shift 2 ;;
    --throughput-tol-pct) require_arg "$@"; THROUGHPUT_TOL_PCT="$2"; shift 2 ;;
    --bench-ns-tol-pct) require_arg "$@"; BENCH_NS_TOL_PCT="$2"; shift 2 ;;
    --allocs-tol-pct) require_arg "$@"; ALLOCS_TOL_PCT="$2"; shift 2 ;;
    --allocs-slack) require_arg "$@"; ALLOCS_SLACK="$2"; shift 2 ;;
    --apply-lag-slack) require_arg "$@"; APPLY_LAG_SLACK="$2"; shift 2 ;;
    --persist-lag-slack) require_arg "$@"; PERSIST_LAG_SLACK="$2"; shift 2 ;;
    --set-p50-tol-pct) require_arg "$@"; SET_P50_TOL_PCT="$2"; shift 2 ;;
    --set-p99-tol-pct) require_arg "$@"; SET_P99_TOL_PCT="$2"; shift 2 ;;
    --pebble-wa-tol-pct) require_arg "$@"; PEBBLE_WA_TOL_PCT="$2"; shift 2 ;;
    --pebble-wa-slack) require_arg "$@"; PEBBLE_WA_SLACK="$2"; shift 2 ;;
    --latency-floor-us) require_arg "$@"; LATENCY_FLOOR_US="$2"; shift 2 ;;
    --max-reject-pct) require_arg "$@"; MAX_REJECT_PCT="$2"; shift 2 ;;
    --max-reject-count) require_arg "$@"; MAX_REJECT_COUNT="$2"; shift 2 ;;
    --force-host) FORCE_HOST=1; shift ;;
    --force-config) FORCE_CONFIG=1; shift ;;
    --inject-slowdown) require_arg "$@"; INJECT_SLOWDOWN="$2"; shift 2 ;;
    --raw-bench-out) require_arg "$@"; RAW_BENCH_OUT="$2"; shift 2 ;;
    --skip-load) SKIP_LOAD=1; shift ;;
    --skip-bench) SKIP_BENCH=1; shift ;;
    --no-benchstat) NO_BENCHSTAT=1; shift ;;
    -h|--help) usage; exit 0 ;;
    *)
      echo "error: unknown argument: $1" >&2
      usage >&2
      exit 2
      ;;
  esac
done

if [[ "${SKIP_LOAD}" -eq 1 && "${SKIP_BENCH}" -eq 1 ]]; then
  echo "error: cannot specify both --skip-load and --skip-bench" >&2
  exit 2
fi
for f in "${COMPARE_PATH}" "${CURRENT_PATH}"; do
  if [[ -n "${f}" && ! -f "${f}" ]]; then
    echo "error: file not found: ${f}" >&2
    exit 2
  fi
done
if [[ -n "${CURRENT_PATH}" && -z "${COMPARE_PATH}" ]]; then
  echo "error: --current needs --compare" >&2
  exit 2
fi
if ! command -v python3 >/dev/null 2>&1; then
  echo "error: python3 not found in PATH" >&2
  exit 1
fi
if [[ -z "${CURRENT_PATH}" ]] && ! command -v go >/dev/null 2>&1; then
  echo "error: go toolchain not found in PATH" >&2
  exit 1
fi

# smoke runs are short and share the machine with other work, so its
# tolerances catch only gross regressions such as a 2x slowdown.
if [[ "${SMOKE}" -eq 1 ]]; then
  : "${BENCH_COUNT:=3}" "${BENCHTIME:=50ms}" "${TABLE_BENCHTIME:=10x}" "${LOAD_RUNS:=3}"
  : "${P50_TOL_PCT:=60}" "${P99_TOL_PCT:=60}" "${THROUGHPUT_TOL_PCT:=40}" "${BENCH_NS_TOL_PCT:=60}"
  : "${ALLOCS_TOL_PCT:=25}" "${ALLOCS_SLACK:=8}" "${APPLY_LAG_SLACK:=16}" "${PERSIST_LAG_SLACK:=16}"
  : "${PEBBLE_WA_TOL_PCT:=0}" "${PEBBLE_WA_SLACK:=0}" "${LATENCY_FLOOR_US:=250}"
  LOAD_SHORT_FLAG="-short"
else
  : "${BENCH_COUNT:=10}" "${BENCHTIME:=500ms}" "${TABLE_BENCHTIME:=100x}" "${LOAD_RUNS:=3}"
  : "${P50_TOL_PCT:=3}" "${P99_TOL_PCT:=5}" "${THROUGHPUT_TOL_PCT:=5}" "${BENCH_NS_TOL_PCT:=5}"
  : "${ALLOCS_TOL_PCT:=2}" "${ALLOCS_SLACK:=2}" "${APPLY_LAG_SLACK:=4}" "${PERSIST_LAG_SLACK:=8}"
  : "${PEBBLE_WA_TOL_PCT:=5}" "${PEBBLE_WA_SLACK:=0.02}" "${LATENCY_FLOOR_US:=20}"
  LOAD_SHORT_FLAG=""
fi
: "${SET_P50_TOL_PCT:=${P50_TOL_PCT}}"
: "${SET_P99_TOL_PCT:=${P99_TOL_PCT}}"

TMP_DIR="$(mktemp -d)"
trap 'rm -rf "${TMP_DIR}"' EXIT

LOAD_OUT="${TMP_DIR}/load.txt"
BENCH_OUT="${TMP_DIR}/bench.txt"
: > "${LOAD_OUT}"
: > "${BENCH_OUT}"

echo "=== statestore Stage 1.7 Regression Gate ==="
echo "statestore_root: ${STATESTORE_ROOT}"
echo "profile:         $([[ "${SMOKE}" -eq 1 ]] && echo smoke || echo full)"
if [[ -n "${CURRENT_PATH}" ]]; then
  echo "current:         ${CURRENT_PATH} (nothing runs)"
else
  echo "load_runs:       ${LOAD_RUNS}"
  echo "bench_count:     ${BENCH_COUNT} (benchtime=${BENCHTIME}, table_benchtime=${TABLE_BENCHTIME})"
  if [[ -n "${RATES}" ]]; then echo "load_rates:      ${RATES}"; fi
  if [[ -n "${DURATION}" ]]; then echo "load_duration:   ${DURATION}"; fi
fi

if [[ -z "${CURRENT_PATH}" && "${SKIP_LOAD}" -eq 0 ]]; then
  echo ""
  echo "--> Running TestOpenLoopRF3LoadHarness ${LOAD_RUNS} times..."
  (
    cd "${STATESTORE_ROOT}"
    env_args=("STATESTORE_RUN_BENCH_TESTS=1")
    if [[ -n "${RATES}" ]]; then env_args+=("STATESTORE_LOAD_RATES=${RATES}"); fi
    if [[ -n "${DURATION}" ]]; then env_args+=("STATESTORE_LOAD_DURATION=${DURATION}"); fi
    test_args=(-v "-count=${LOAD_RUNS}")
    if [[ -n "${LOAD_SHORT_FLAG}" ]]; then test_args+=("${LOAD_SHORT_FLAG}"); fi
    env "${env_args[@]}" go test "${test_args[@]}" ./cluster -run '^TestOpenLoopRF3LoadHarness$'
  ) > "${LOAD_OUT}" 2>&1 || true
  grep -E '^(--- |ok|FAIL)|^\s*\| ' "${LOAD_OUT}" || true
  if ! grep -q '^ok' "${LOAD_OUT}"; then
    tail -40 "${LOAD_OUT}" >&2
    echo "error: TestOpenLoopRF3LoadHarness failed" >&2
    exit 1
  fi
fi

if [[ -z "${CURRENT_PATH}" && "${SKIP_BENCH}" -eq 0 ]]; then
  run_bench() {
    local pkg="$1" pattern="$2" benchtime="$3"
    local step_out="${TMP_DIR}/bench_step.out"
    local rc=0
    (
      cd "${STATESTORE_ROOT}"
      go test -run '^$' -bench "${pattern}" -benchmem \
        -benchtime="${benchtime}" -count="${BENCH_COUNT}" "${pkg}"
    ) > "${step_out}" 2>&1 || rc=$?
    cat "${step_out}" >> "${BENCH_OUT}"
    grep -E '^(Benchmark|ok|FAIL|PASS)' "${step_out}" || true
    if [[ "${rc}" -ne 0 ]] || ! grep -q '^PASS$' "${step_out}"; then
      tail -40 "${step_out}" >&2
      echo "error: benchmark ${pkg} (${pattern}) failed (exit ${rc})" >&2
      exit 1
    fi
  }
  echo ""
  echo "--> Running BenchmarkRunsBlockedColdReadIsolation..."
  run_bench ./record/engine '^BenchmarkRunsBlockedColdReadIsolation$' "${BENCHTIME}"
  echo ""
  echo "--> Running record/engine regression benchmarks..."
  run_bench ./record/engine '^(BenchmarkEngineSaveStep|BenchmarkEngineCreate|BenchmarkTieredSaveStepParallelWAL2ms)$' "${BENCHTIME}"
  echo ""
  echo "--> Running BenchmarkTableLoopLifecycle..."
  run_bench ./kvstore/kvbench '^BenchmarkTableLoopLifecycle$' "${TABLE_BENCHTIME}"
fi

if [[ -n "${RAW_BENCH_OUT}" ]]; then
  mkdir -p "$(dirname "${RAW_BENCH_OUT}")"
  cp "${BENCH_OUT}" "${RAW_BENCH_OUT}"
  echo ""
  echo "Saved raw benchmark output to ${RAW_BENCH_OUT}"
fi

GO_VER="$( (go version 2>/dev/null) || echo unknown)"
GIT_SHA="$(git -C "${REPO_ROOT}" rev-parse --short HEAD 2>/dev/null || echo unknown)"
CPU_MODEL="$( (sysctl -n machdep.cpu.brand_string 2>/dev/null) || (grep -m1 'model name' /proc/cpuinfo 2>/dev/null | cut -d: -f2) || echo unknown)"
MEM_BYTES="$( (sysctl -n hw.memsize 2>/dev/null) || (awk '/MemTotal/ {print $2 * 1024}' /proc/meminfo 2>/dev/null) || echo 0)"

GATE_RC=0
env \
  LOAD_PATH="${LOAD_OUT}" \
  BENCH_PATH="${BENCH_OUT}" \
  RECORD_PATH="${RECORD_PATH}" \
  COMPARE_PATH="${COMPARE_PATH}" \
  CURRENT_PATH="${CURRENT_PATH}" \
  BASE_BENCH_DUMP="${TMP_DIR}/base_bench.txt" \
  CUR_BENCH_DUMP="${TMP_DIR}/cur_bench.txt" \
  SKIP_LOAD="${SKIP_LOAD}" \
  SKIP_BENCH="${SKIP_BENCH}" \
  SMOKE="${SMOKE}" \
  LOAD_RUNS="${LOAD_RUNS}" \
  BENCH_COUNT="${BENCH_COUNT}" \
  BENCHTIME="${BENCHTIME}" \
  TABLE_BENCHTIME="${TABLE_BENCHTIME}" \
  RATES="${RATES}" \
  DURATION="${DURATION}" \
  P50_TOL="${P50_TOL_PCT}" \
  P99_TOL="${P99_TOL_PCT}" \
  THROUGHPUT_TOL="${THROUGHPUT_TOL_PCT}" \
  BENCH_NS_TOL="${BENCH_NS_TOL_PCT}" \
  ALLOCS_TOL="${ALLOCS_TOL_PCT}" \
  ALLOCS_SLACK="${ALLOCS_SLACK}" \
  APPLY_LAG_SLACK="${APPLY_LAG_SLACK}" \
  PERSIST_LAG_SLACK="${PERSIST_LAG_SLACK}" \
  SET_P50_TOL="${SET_P50_TOL_PCT}" \
  SET_P99_TOL="${SET_P99_TOL_PCT}" \
  PEBBLE_WA_TOL="${PEBBLE_WA_TOL_PCT}" \
  PEBBLE_WA_SLACK="${PEBBLE_WA_SLACK}" \
  LATENCY_FLOOR_US="${LATENCY_FLOOR_US}" \
  MAX_REJECT_PCT="${MAX_REJECT_PCT}" \
  MAX_REJECT_COUNT="${MAX_REJECT_COUNT}" \
  FORCE_HOST="${FORCE_HOST}" \
  FORCE_CONFIG="${FORCE_CONFIG}" \
  INJECT_SLOWDOWN="${INJECT_SLOWDOWN}" \
  GO_VER="${GO_VER}" \
  GIT_SHA="${GIT_SHA}" \
  CPU_MODEL="${CPU_MODEL}" \
  MEM_BYTES="${MEM_BYTES}" \
  python3 - <<'PYEOF' || GATE_RC=$?
import datetime
import json
import os
import platform
import re
import statistics
import sys

E = os.environ
smoke = E["SMOKE"] == "1"
skip_load = E["SKIP_LOAD"] == "1"
skip_bench = E["SKIP_BENCH"] == "1"
inject = float(E["INJECT_SLOWDOWN"])
failures = []

SCHEMA_VERSION = 2


def host_info():
    return {
        "os": platform.system(),
        "arch": platform.machine(),
        "cpus": os.cpu_count(),
        "cpu_model": E["CPU_MODEL"].strip(),
        "mem_bytes": int(E["MEM_BYTES"].strip() or 0),
        "go_version": E["GO_VER"].strip(),
    }


def config_info():
    return {
        "smoke": smoke,
        "load_runs": int(E["LOAD_RUNS"]),
        "bench_count": int(E["BENCH_COUNT"]),
        "benchtime": E["BENCHTIME"],
        "table_benchtime": E["TABLE_BENCHTIME"],
        "rates": E["RATES"],
        "duration": E["DURATION"],
    }


def parse_load(path):
    # one LOADROW JSON line per engine, rate and op per harness run.  the
    # values are raw, so no precision is lost to the markdown table.
    rows = {}
    with open(path, encoding="utf-8") as fh:
        for line in fh:
            _, sep, js = line.partition("LOADROW ")
            if not sep:
                continue
            r = json.loads(js)
            key = f"{r['engine']}@{round(r['offered_rps'])}/{r['op']}"
            rows.setdefault(key, []).append(r)
    if not rows:
        print("FAIL: parsed 0 LOADROW lines from TestOpenLoopRF3LoadHarness output", file=sys.stderr)
        sys.exit(1)
    return rows


bench_line_re = re.compile(r"^(Benchmark\S+)\s+(\d+)\s+(.+)$")
bench_head_re = re.compile(r"^(Benchmark\S+)\s+.*$")
bench_cont_re = re.compile(r"^\s*(\d+)\s+(.+\bns/op\b.*)$")
metric_pair_re = re.compile(r"([-+]?\d+(?:\.\d+)?(?:[eE][-+]?\d+)?)\s+(\S+)")
cpu_suffix_re = re.compile(r"-\d+$")


def parse_bench(text):
    # a slog line can split a benchmark name from its metrics line.
    samples = {}
    pending = None
    for raw_line in text.splitlines():
        line = raw_line.strip()
        m = bench_line_re.match(line)
        if m:
            raw_name, rest = m.group(1), m.group(3)
            pending = None
        elif pending and bench_cont_re.match(line):
            raw_name, rest = pending, bench_cont_re.match(line).group(2)
            pending = None
        else:
            mh = bench_head_re.match(line)
            if mh:
                pending = mh.group(1)
            continue
        per = samples.setdefault(cpu_suffix_re.sub("", raw_name), {})
        for val_s, unit in metric_pair_re.findall(rest):
            per.setdefault(unit, []).append(float(val_s))
    return samples


if E["CURRENT_PATH"]:
    with open(E["CURRENT_PATH"], encoding="utf-8") as fh:
        current = json.load(fh)
    if current.get("schema_version") != SCHEMA_VERSION:
        print(f"FAIL: {E['CURRENT_PATH']} has schema_version {current.get('schema_version')}, want {SCHEMA_VERSION}", file=sys.stderr)
        sys.exit(1)
    smoke = current["config"]["smoke"]
else:
    load_rows = {} if skip_load else parse_load(E["LOAD_PATH"])
    raw_bench = ""
    bench = {}
    if not skip_bench:
        with open(E["BENCH_PATH"], encoding="utf-8") as fh:
            raw_bench = fh.read()
        bench = parse_bench(raw_bench)
        if not bench:
            print("FAIL: parsed 0 benchmark lines from go test -bench output", file=sys.stderr)
            sys.exit(1)
    current = {
        "schema_version": SCHEMA_VERSION,
        "recorded_at": datetime.datetime.now(datetime.timezone.utc).isoformat(),
        "git_sha": E["GIT_SHA"],
        "host": host_info(),
        "config": config_info(),
        "load_rows": load_rows,
        "benchmarks": bench,
        "raw_bench": raw_bench,
    }

if E["RECORD_PATH"]:
    path = E["RECORD_PATH"]
    os.makedirs(os.path.dirname(os.path.abspath(path)), exist_ok=True)
    with open(path, "w", encoding="utf-8") as fh:
        json.dump(current, fh, indent=2, sort_keys=True)
        fh.write("\n")
    print(f"\nRecorded run to {path} ({len(current['load_rows'])} load rows, {len(current['benchmarks'])} benchmarks)")

# every row of every run must have zero rejections.
max_reject_pct = float(E["MAX_REJECT_PCT"])
max_reject_count = int(E["MAX_REJECT_COUNT"])
if max_reject_count < 0 and max_reject_pct <= 0.0:
    max_reject_count = 0
for key, rows in sorted(current["load_rows"].items()):
    for i, r in enumerate(rows):
        label = key if len(rows) == 1 else f"{key}[run {i + 1}]"
        att = r["attempted"]
        rej = r["rejected"]
        pct = 100.0 * rej / att if att else 0.0
        reasons = ",".join(f"{k}={v}" for k, v in sorted((r.get("reject_reasons") or {}).items())) or "none"
        if max_reject_count >= 0 and rej > max_reject_count:
            failures.append(f"load {label}: rejected {rej}/{att} ({pct:.4f}%) > max_reject_count {max_reject_count} ({reasons})")
        elif pct > max_reject_pct + 1e-12:
            failures.append(f"load {label}: rejected {pct:.4f}% ({rej}/{att}) > max {max_reject_pct}% ({reasons})")
        if r["succeeded"] <= 0:
            failures.append(f"load {label}: zero successful ops")


def scaled(vals, factor):
    return [v * factor for v in vals]


def check_upper(label, cur_vals, base_vals, tol_pct, floor):
    # the current median against the base median plus tolerance, the spread
    # of the baseline runs and an absolute floor.
    cur = statistics.median(cur_vals)
    bmed = statistics.median(base_vals)
    spread = max(base_vals) - bmed
    limit = bmed * (1.0 + tol_pct / 100.0) + spread + floor
    ok = cur <= limit + 1e-9
    delta = (cur - bmed) / bmed * 100.0 if bmed > 0 else 0.0
    print(f"  [{'PASS' if ok else 'FAIL'}] {label:<64} base={bmed:>14.4f} cur={cur:>14.4f} limit={limit:>14.4f} delta={delta:+8.2f}% n={len(base_vals)}/{len(cur_vals)}")
    if not ok:
        failures.append(f"{label}: median {cur:.4f} > limit {limit:.4f} (base median {bmed:.4f}, spread {spread:.4f}, tol +{tol_pct}%, floor {floor})")


def check_lower(label, cur_vals, base_vals, tol_pct):
    cur = statistics.median(cur_vals)
    bmed = statistics.median(base_vals)
    spread = bmed - min(base_vals)
    limit = bmed * (1.0 - tol_pct / 100.0) - spread
    ok = cur + 1e-9 >= limit
    delta = (cur - bmed) / bmed * 100.0 if bmed > 0 else 0.0
    print(f"  [{'PASS' if ok else 'FAIL'}] {label:<64} base={bmed:>14.4f} cur={cur:>14.4f} floor={limit:>14.4f} delta={delta:+8.2f}% n={len(base_vals)}/{len(cur_vals)}")
    if not ok:
        failures.append(f"{label}: median {cur:.4f} < floor {limit:.4f} (base median {bmed:.4f}, spread {spread:.4f}, tol -{tol_pct}%)")


def metric_rule(unit):
    # (direction, tol_pct, floor, timing) for a benchmark unit, or None for a
    # unit the gate does not check.  timing units take --inject-slowdown.
    lat_floor_us = float(E["LATENCY_FLOOR_US"])
    if unit == "ns/op":
        return ("upper", float(E["BENCH_NS_TOL"]), 0.0, True)
    if unit == "ops/s":
        return ("lower", float(E["THROUGHPUT_TOL"]), 0.0, True)
    if unit == "allocs/op":
        return ("upper", float(E["ALLOCS_TOL"]), float(E["ALLOCS_SLACK"]), False)
    if unit == "p50_us":
        return ("upper", float(E["P50_TOL"]), lat_floor_us, True)
    if unit in ("p99_us", "p999_us"):
        return ("upper", float(E["P99_TOL"]), lat_floor_us, True)
    if unit == "set-p50-us":
        return ("upper", float(E["SET_P50_TOL"]), lat_floor_us, True)
    if unit == "set-p99-us":
        return ("upper", float(E["SET_P99_TOL"]), lat_floor_us, True)
    if unit == "pebble-WA":
        # in 10 smoke iterations a pebble flush lands in some runs and not in
        # others, so smoke checks only that the metric exists.
        if smoke:
            return ("present", 0.0, 0.0, False)
        return ("upper", float(E["PEBBLE_WA_TOL"]), float(E["PEBBLE_WA_SLACK"]), False)
    return None


def guard(kind, base, cur, flag):
    diff = {k: (base.get(k), cur.get(k)) for k in sorted(set(base) | set(cur)) if base.get(k) != cur.get(k)}
    if not diff:
        return
    msg = "; ".join(f"{k}: base={b!r} cur={c!r}" for k, (b, c) in diff.items())
    if E[flag] != "1":
        print(f"FAIL: baseline {kind} differs ({msg}).  pass --{flag.lower().replace('_', '-')} to compare anyway.", file=sys.stderr)
        sys.exit(3)
    print(f"WARNING: comparing across {kind}s ({msg})")


def compare(baseline):
    if baseline.get("schema_version") != SCHEMA_VERSION:
        failures.append(f"baseline schema_version {baseline.get('schema_version')}, want {SCHEMA_VERSION}; record a new baseline")
        return
    guard("host", baseline.get("host", {}), current["host"], "FORCE_HOST")
    guard("config", baseline.get("config", {}), current["config"], "FORCE_CONFIG")
    if inject != 1.0:
        print(f"NOTE: current latencies and ns/op are multiplied by {inject} and throughput is divided by it")

    lat_floor_ns = float(E["LATENCY_FLOOR_US"]) * 1000.0
    if not skip_load:
        base_load = baseline.get("load_rows", {})
        if not base_load:
            failures.append("baseline contains no load harness rows")
        print("\n-- Open-loop RF=3 load harness (median of runs) --")
        for key, brows in sorted(base_load.items()):
            crows = current["load_rows"].get(key)
            if not crows:
                failures.append(f"load {key}: missing from current run")
                print(f"  [FAIL] load {key}: missing from current run")
                continue
            check_lower(f"{key} achieved_rps",
                        scaled([r["achieved_rps"] for r in crows], 1.0 / inject),
                        [r["achieved_rps"] for r in brows], float(E["THROUGHPUT_TOL"]))
            for field, tol in (("p50_ns", float(E["P50_TOL"])), ("p99_ns", float(E["P99_TOL"])), ("p999_ns", float(E["P99_TOL"]))):
                bvals = [r[field] for r in brows if r.get(field) is not None]
                cvals = [r[field] for r in crows if r.get(field) is not None]
                if not bvals:
                    continue
                if not cvals:
                    # a percentile is null when its run dropped below the
                    # sample threshold; fail when the baseline had valid data.
                    failures.append(f"{key} {field}: too few samples in current run (baseline had {len(bvals)} sample(s))")
                    print(f"  [FAIL] {key} {field}: too few samples in current run (baseline had valid percentile)")
                    continue
                check_upper(f"{key} {field}", scaled(cvals, inject), bvals, tol, lat_floor_ns)
            for field, slack in (("apply_lag_p99", int(E["APPLY_LAG_SLACK"])), ("apply_lag_max", int(E["APPLY_LAG_SLACK"])),
                                 ("persist_lag_p99", int(E["PERSIST_LAG_SLACK"])), ("persist_lag_max", int(E["PERSIST_LAG_SLACK"]))):
                check_upper(f"{key} {field}", [r[field] for r in crows], [r[field] for r in brows], 0.0, slack)

    if not skip_bench:
        base_b = baseline.get("benchmarks", {})
        if not base_b:
            failures.append("baseline contains no benchmark results")
        print("\n-- Benchmarks (median of -count runs) --")
        for name, bmetrics in sorted(base_b.items()):
            cmetrics = current["benchmarks"].get(name)
            if cmetrics is None:
                failures.append(f"bench {name}: missing from current run")
                print(f"  [FAIL] bench {name}: missing from current run")
                continue
            for unit, bvals in sorted(bmetrics.items()):
                rule = metric_rule(unit)
                if rule is None:
                    continue
                cvals = cmetrics.get(unit)
                if not cvals:
                    failures.append(f"bench {name}: baseline metric {unit} missing from current run")
                    print(f"  [FAIL] bench {name} {unit}: missing from current run")
                    continue
                direction, tol, floor, timing = rule
                if direction == "present":
                    print(f"  [PASS] {name} {unit}: present (smoke checks presence only)")
                elif direction == "upper":
                    check_upper(f"{name} {unit}", scaled(cvals, inject if timing else 1.0), bvals, tol, floor)
                else:
                    check_lower(f"{name} {unit}", scaled(cvals, 1.0 / inject if timing else 1.0), bvals, tol)


if E["COMPARE_PATH"]:
    with open(E["COMPARE_PATH"], encoding="utf-8") as fh:
        baseline = json.load(fh)
    print(f"\n=== Regression gate vs {E['COMPARE_PATH']} ({'smoke' if smoke else 'full'} tolerances) ===")
    compare(baseline)
    if baseline.get("raw_bench"):
        with open(E["BASE_BENCH_DUMP"], "w", encoding="utf-8") as fh:
            fh.write(baseline["raw_bench"])
    if current.get("raw_bench"):
        with open(E["CUR_BENCH_DUMP"], "w", encoding="utf-8") as fh:
            fh.write(current["raw_bench"])

if failures:
    print(f"\nREGRESSION GATE FAILED ({len(failures)} violation(s)):", file=sys.stderr)
    for f in failures:
        print(f"  - {f}", file=sys.stderr)
    sys.exit(1)

print("\nREGRESSION GATE PASSED")
PYEOF

if [[ -n "${COMPARE_PATH}" && -z "${CURRENT_PATH}" && "${SKIP_BENCH}" -eq 0 && "${NO_BENCHSTAT}" -eq 0 ]]; then
  if command -v benchstat >/dev/null 2>&1; then
    if [[ -s "${TMP_DIR}/base_bench.txt" && -s "${TMP_DIR}/cur_bench.txt" ]]; then
      echo ""
      echo "=== benchstat (baseline vs current) ==="
      benchstat "${TMP_DIR}/base_bench.txt" "${TMP_DIR}/cur_bench.txt" || true
    fi
  fi
fi

exit "${GATE_RC}"
