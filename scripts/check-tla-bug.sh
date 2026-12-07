#!/usr/bin/env bash
# check-tla-bug.sh runs everystate on one bug cfg and checks that it fails
# with the violation named on the cfg's "\* EXPECT: Name" line.  a bug cfg
# that fails for another reason, or passes, makes the gate fail.
#
# usage: check-tla-bug.sh EVERYSTATE WORKERS CFG SPEC [everystate flags...]
#
# a cfg without an EXPECT line passes on any violation (exit 12 or 13), with
# a warning.  QueueSemantics bug cfgs and the bug cfgs in
# pkg/statestore/cluster/spec must have an EXPECT line.
set -u

everystate="$1"
workers="$2"
cfg="$3"
spec="$4"
shift 4

expect="$(sed -n 's/^\\\* EXPECT: *\([A-Za-z0-9_]*\).*/\1/p' "$cfg" | head -n 1)"

out="$("$everystate" -workers "$workers" "$@" -config "$cfg" "$spec" 2>&1)"
code=$?

if [ -z "$expect" ]; then
	case "$cfg" in
	QueueSemantics_* | StateStoreProtocol_* | ReplicaActor_* | ReplicatorPeer_* | EnginePipeline_* | KVPipeline_*)
		echo "FAIL (no EXPECT line): $cfg"
		exit 1
		;;
	esac
	if [ "$code" -eq 12 ] || [ "$code" -eq 13 ]; then
		echo "OK (violation code=$code, WARNING: no EXPECT line): $cfg"
		exit 0
	fi
	echo "FAIL (expected exit 12 or 13, got $code): $cfg"
	exit 1
fi

if printf '%s\n' "$out" | grep -qE "^Error: (Invariant|Action property) $expect is violated"; then
	echo "OK ($expect violated, code=$code): $cfg"
	exit 0
fi

# everystate does not name the temporal property that failed.  the cfg must
# list the expected property as its only PROPERTIES entry.
if printf '%s\n' "$out" | grep -q '^Error: Temporal properties were violated'; then
	props="$(awk '/^PROPERT(Y|IES)([ \t]|$)/{p=1; sub(/^PROPERT(Y|IES)/, "")} /^[A-Z]/{p=0} p {for (i = 1; i <= NF; i++) print $i}' "$cfg")"
	if [ "$props" = "$expect" ]; then
		echo "OK ($expect violated, code=$code): $cfg"
		exit 0
	fi
	echo "FAIL (temporal violation, but PROPERTIES is not only $expect): $cfg"
	exit 1
fi

reported="$(printf '%s\n' "$out" | grep -E '^Error: ' | head -n 1)"
echo "FAIL (expected $expect, got code=$code: ${reported:-no error}): $cfg"
exit 1
