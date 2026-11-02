#!/usr/bin/env bash
# Restore ONLY to the isolated, empty Azure database. No --clean, source
# changes, application restarts, migration execution or connection switching.
set -euo pipefail
umask 077
backup_dir=${1:?Backup directory required}
credentials=${2:?0600 client environment file required}
case "$backup_dir" in /opt/renderops/backups/migrations/*) ;; *) echo 'Invalid backup directory' >&2; exit 1;; esac
test -f "$backup_dir/source.dump"
test -f "$backup_dir/source.dump.sha256"
(cd "$backup_dir" && sha256sum --check source.dump.sha256)
client=(docker exec --env-file "$credentials" -e PGSSLMODE=verify-full -e PGSSLROOTCERT=/etc/ssl/certs/ca-certificates.crt renderops-postgres-1)
"${client[@]}" sh -c 'test "$PGHOST" = spawn-prod-01.postgres.database.azure.com && test "$PGDATABASE" = spawn' || {
 echo 'Refusing an unexpected restore destination' >&2; exit 1;
}
tables=$("${client[@]}" psql -X -At -v ON_ERROR_STOP=1 -c "SELECT count(*) FROM pg_tables WHERE schemaname NOT IN ('pg_catalog','information_schema')")
if [ "$tables" != 0 ]; then echo 'Target is not empty; refusing to overwrite any data' >&2; exit 1; fi
# -i passes the archive through stdin. All changes commit together or roll back.
docker exec -i --env-file "$credentials" -e PGSSLMODE=verify-full \
 -e PGSSLROOTCERT=/etc/ssl/certs/ca-certificates.crt renderops-postgres-1 \
 pg_restore --dbname=spawn --role=spawn_app --no-owner --no-acl \
 --single-transaction --exit-on-error < "$backup_dir/source.dump" \
 > "$backup_dir/restore.stdout" 2> "$backup_dir/restore.stderr"
"${client[@]}" psql -X -At -v ON_ERROR_STOP=1 -c "SELECT json_build_object('restored_tables',count(*),'database',current_database()) FROM pg_tables WHERE schemaname NOT IN ('pg_catalog','information_schema')"
