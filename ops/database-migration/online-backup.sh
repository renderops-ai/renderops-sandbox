#!/usr/bin/env bash
# Backup only. Never stops services, alters source data, or deletes backups.
set -euo pipefail
umask 077
task_dir=${1:?Usage: online-backup.sh /opt/renderops/backups/migrations/<unique-run>}
case "$task_dir" in /opt/renderops/backups/migrations/*) ;; *) echo 'Invalid backup directory' >&2; exit 1;; esac
if [ -e "$task_dir" ]; then echo 'Refusing to overwrite an existing backup directory' >&2; exit 1; fi
install -d -m 0700 "$task_dir"
script_dir=$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd)
run_id=$(date -u +%Y%m%dT%H%M%SZ)-$$
helper="/tmp/spawn-db-migration-$run_id.mjs"
release="/tmp/spawn-db-migration-$run_id.release"
docker cp "$script_dir/manifest.mjs" "renderops-platform-1:$helper"
docker exec renderops-platform-1 node "$helper" hold "$release" > "$task_dir/source-manifest.json" 2> "$task_dir/manifest.stderr" &
holder=$!
release_snapshot() {
 docker exec renderops-platform-1 node -e 'require("fs").writeFileSync(process.argv[1],"released")' "$release" >/dev/null
}
trap release_snapshot EXIT
for ((i=0;i<300;i++)); do
 if [ -s "$task_dir/source-manifest.json" ]; then break; fi
 if ! kill -0 "$holder" 2>/dev/null; then echo 'Snapshot holder failed; inspect manifest.stderr' >&2; exit 1; fi
 sleep 0.1
done
snapshot=$(python3 -c 'import json,sys;print(json.load(open(sys.argv[1]))["snapshot"])' "$task_dir/source-manifest.json")
docker exec renderops-postgres-1 pg_dump --username=renderops --dbname=renderops \
 --format=custom --no-owner --no-acl --lock-wait-timeout=10s --snapshot="$snapshot" > "$task_dir/source.dump"
docker exec -i renderops-postgres-1 pg_restore --list < "$task_dir/source.dump" > "$task_dir/archive-list.txt"
sha256sum "$task_dir/source.dump" > "$task_dir/source.dump.sha256"
release_snapshot
wait "$holder"
trap - EXIT
python3 -c 'import json,sys;d=json.load(open(sys.argv[1]));print(json.dumps({"backup_created":True,"tables":len(d["tables"]),"rows":sum(int(t["rows"]) for t in d["tables"]),"schema_checksum":d["schemaChecksum"],"snapshot":d["snapshot"]}))' "$task_dir/source-manifest.json"
printf 'Backup retained at %s\n' "$task_dir"
