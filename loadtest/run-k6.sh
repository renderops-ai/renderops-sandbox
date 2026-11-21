#!/usr/bin/env bash
# Runs one k6 test against the public API, then deletes anything it left.
#
# Usage: run-k6.sh <mode> <test> [-e NAME=value ...]
#   mode  local   plain k6 on this machine; HTML report and JSON summary in
#                 loadtest/results/ (nothing leaves this machine)
#         stream  k6 on this machine, results streamed to Grafana Cloud
#         cloud   Grafana Cloud runs the VUs (Ashburn, next to us-east-1)
#   test  smoke | ramp | spike | batches | mix | soak  (smoke: each test, tiny, in a row)
#
# The API key(s) come from $API_KEYS or a hidden prompt. stream and cloud need
# K6_CLOUD_PROJECT_ID and a Grafana token stored once with
#   k6 cloud login --token <grafana-token>
# Nothing secret is printed. Use a dedicated test account's key and delete the
# key after the round: a cloud run sends it to Grafana with the test.
set -euo pipefail
mode="${1:?usage: run-k6.sh <local|stream|cloud> <smoke|ramp|spike|mix|soak> [-e NAME=value ...]}"
test="${2:?usage: run-k6.sh <local|stream|cloud> <smoke|ramp|spike|batches|mix|soak> [-e NAME=value ...]}"
shift 2
here="$(cd "$(dirname "$0")" && pwd)"
cd "$here/k6"
command -v k6 >/dev/null || { echo "k6 is not installed: https://grafana.com/docs/k6/latest/set-up/install-k6/" >&2; exit 1; }

if [ -z "${API_KEYS:-}" ]; then
	read -rs -p "Spawn API key(s), comma-separated (hidden): " API_KEYS
	echo
fi
export API_KEYS
case "$mode" in
local) ;;
stream | cloud) : "${K6_CLOUD_PROJECT_ID:?set K6_CLOUD_PROJECT_ID (Grafana Cloud k6 project id)}" ;;
*)
	echo "mode must be local, stream or cloud" >&2
	exit 1
	;;
esac

mkdir -p "$here/results"
run() { # script [k6 args...]
	local script=$1 stamp
	shift
	stamp="$(date -u +%Y%m%dT%H%M%SZ)"
	echo "== $mode: $script $* ($(date -u +%H:%M:%S) UTC)"
	case "$mode" in
	local)
		K6_WEB_DASHBOARD=true K6_WEB_DASHBOARD_EXPORT="$here/results/${script%.js}-$stamp.html" \
			k6 run --summary-export "$here/results/${script%.js}-$stamp.json" "$@" "$script"
		;;
	stream) k6 cloud run --local-execution "$@" "$script" ;;
	# Cloud runners see only -e values, not this shell's environment.
	cloud) k6 cloud run -e API_KEYS="$API_KEYS" -e K6_CLOUD_PROJECT_ID="$K6_CLOUD_PROJECT_ID" "$@" "$script" ;;
	esac
}

status=0
if [ "$test" = smoke ]; then
	# One tiny run of each: proves the scripts, keys and API work end to end.
	run ramp.js -e RATES=1 -e STEP=10s -e RAMP=5s -e VUS=5 -e MAX_VUS=10 "$@" || status=$?
	run spike.js -e SANDBOXES=3 -e HOLD=2 "$@" || status=$?
	run mix.js -e SESSIONS_PER_S=1 -e DURATION=20s -e VUS=40 -e MAX_VUS=80 "$@" || status=$?
else
	run "$test.js" "$@" || status=$?
fi

echo "== cleanup"
k6 run --quiet cleanup.js 2>&1 | grep -E "cleanup:|level=error" || true
exit "$status"
