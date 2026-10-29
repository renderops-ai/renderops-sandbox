#!/usr/bin/env bash
# Samples a worker host every INTERVAL seconds into a CSV while a load test
# runs, so the k6 results can be lined up with what the worker went through.
# Run on the worker as root, stop with Ctrl-C:
#   sudo bash monitor-worker.sh > worker-$(date -u +%Y%m%dT%H%M%SZ).csv
set -euo pipefail
INTERVAL="${INTERVAL:-5}"

pid=$(systemctl show -p MainPID --value renderops-worker)
cpu_sample() { awk '/^cpu / { print $2 + $3 + $4 + $6 + $7 + $8, $5 }' /proc/stat; }
read -r busy0 idle0 < <(cpu_sample)

echo "time_utc,vms,host_cpu_pct,load1,mem_avail_gb,worker_threads,worker_fds,neigh_entries,conntrack,psi_cpu_some10,psi_io_some10"
while sleep "$INTERVAL"; do
	read -r busy idle < <(cpu_sample)
	cpu=$(awk -v b=$((busy - busy0)) -v i=$((idle - idle0)) 'BEGIN { t = b + i; printf "%.1f", t ? 100 * b / t : 0 }')
	busy0=$busy idle0=$idle
	pid=$(systemctl show -p MainPID --value renderops-worker) # follows a restart
	printf '%s,%s,%s,%s,%s,%s,%s,%s,%s,%s,%s\n' \
		"$(date -u +%H:%M:%S)" \
		"$(pgrep -c -x firecracker || true)" \
		"$cpu" \
		"$(cut -d' ' -f1 /proc/loadavg)" \
		"$(awk '/MemAvailable/ { printf "%.1f", $2 / 1048576 }' /proc/meminfo)" \
		"$(ls /proc/"$pid"/task 2>/dev/null | wc -l)" \
		"$(ls /proc/"$pid"/fd 2>/dev/null | wc -l)" \
		"$(ip -4 neigh show | wc -l)" \
		"$(cat /proc/sys/net/netfilter/nf_conntrack_count 2>/dev/null || echo 0)" \
		"$(awk -F'[= ]' '/^some/ { print $3 }' /proc/pressure/cpu)" \
		"$(awk -F'[= ]' '/^some/ { print $3 }' /proc/pressure/io)"
done
