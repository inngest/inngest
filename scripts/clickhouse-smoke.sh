#!/usr/bin/env bash
#
# Runs `go vet` and the ClickHouse tracing v3 smoke test suite (`go test -race`)
# against a real `clickhouse` binary and fails if any test fails, skips, or if
# no tests run in a package target.
#
# The unit test job runs these same packages, but integration tests skip when
# no `clickhouse` binary is available on PATH. This script guards against silent
# skips: it expects `clickhouse` on PATH (see `inngest clickhouse download`).
#
# Usage: scripts/clickhouse-smoke.sh [extra go test flags...]

set -euo pipefail

command -v clickhouse >/dev/null || {
	echo "clickhouse not found on PATH; run 'go run ./cmd clickhouse download' and add the binary's directory to PATH" >&2
	exit 1
}
command -v jq >/dev/null || {
	echo "jq is required" >&2
	exit 1
}

PACKAGES=(
	./pkg/clickhouse/...
	./pkg/db/clickhouse/...
	./cmd/clickhouse/...
)

echo "==> go vet ${PACKAGES[*]}"
go vet "${PACKAGES[@]}"

out="$(mktemp)"
trap 'rm -f "$out"' EXIT

status=0
for pkg in "${PACKAGES[@]}"; do
	echo "==> go test -race $pkg"
	if ! go test -race -json -count=1 "$@" "$pkg" >"$out"; then
		status=1
	fi

	jq -r 'select(.Test != null and (.Action == "pass" or .Action == "fail" or .Action == "skip")) | "    \(.Action)\t\(.Package)\t\(.Test)"' "$out"

	ran="$(jq -s '[.[] | select(.Test != null and (.Action == "pass" or .Action == "fail"))] | length' "$out")"
	skipped="$(jq -r 'select(.Test != null and .Action == "skip") | "\(.Package) \(.Test)"' "$out")"
	if [[ "$ran" -eq 0 ]]; then
		echo "    no tests matched in $pkg" >&2
		status=1
	fi
	if [[ -n "$skipped" ]]; then
		echo "    required smoke tests skipped in $pkg:" >&2
		jq -r 'select(.Test != null and .Action == "output" and (.Output | test("SKIP|skipping"))) | "      \(.Output)"' "$out" >&2
		status=1
	fi
	if jq -se 'any(.[]; .Action == "fail")' "$out" >/dev/null; then
		echo "    --- failing test output in $pkg ---" >&2
		jq -rs '
			([.[] | select(.Test != null and .Action == "fail") | "\(.Package)\t\(.Test)"] | unique) as $failed
			| .[]
			| select(.Action == "output" and ((.Test == null) or (("\(.Package)\t\(.Test)") as $k | ($failed | index($k)) != null)))
			| .Output
		' "$out" | tail -120 >&2
	fi
done

exit "$status"
