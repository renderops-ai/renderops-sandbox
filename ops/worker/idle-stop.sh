#!/bin/bash
# Stops this worker (and so its EC2 instance) once no sandbox has run for
# WORKER_IDLE_STOP_MINUTES. Run every 5 minutes by renderops-idle-stop.timer;
# unset or 0 turns it off. The control plane starts the worker again when a
# sandbox needs it (control-plane/internal/wake). Paused sandboxes are safe:
# their checkpoints are in object storage.
set -euo pipefail
LIMIT=${WORKER_IDLE_STOP_MINUTES:-0}
STATE=/run/renderops-idle-since
[ "$LIMIT" -gt 0 ] 2>/dev/null || exit 0
if pgrep -x firecracker >/dev/null; then
	rm -f "$STATE"
	exit 0
fi
# A worker that just started gets time for its first sandbox.
[ "$(cut -d. -f1 /proc/uptime)" -ge 900 ] || exit 0
now=$(date +%s)
[ -f "$STATE" ] || echo "$now" >"$STATE"
idle=$(((now - $(cat "$STATE")) / 60))
if [ "$idle" -ge "$LIMIT" ]; then
	logger -t renderops-idle-stop "no sandbox running for ${idle} min (limit ${LIMIT}); stopping this worker"
	systemctl poweroff
fi
