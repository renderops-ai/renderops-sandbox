# Azure PostgreSQL migration — preparation only

## Verified staging copy

- Source: `renderops` on the existing control-plane Docker PostgreSQL service.
- Target: `spawn-prod-01.postgres.database.azure.com`, database `spawn`.
- Target owner: `spawn_app`, **NOLOGIN**. No application credentials were enabled.
- Snapshot captured at **2026-10-14 21:23:04.778 UTC**.
- Copy verified at **2026-10-14 22:04:37.723 UTC**.
- **24 tables, 57,674 rows**; every table's row count and content checksum matched.
- Catalog/schema fingerprint: `a084adfcf3a590b7628e6c13243830fb8db244be424aa0978781b7864f3b16e1`.
- All three sequences matched their source values (14, 789, 3390).
- Backup archive size: 2,478,438 bytes, SHA-256 checked before restore.
- Backup and verification reports are retained on the control-plane host at
  `/opt/renderops/backups/migrations/azure-stage-mv8m97k5/`.
- No source tables, rows, roles, volumes or backups were removed or altered by
  the migration. Normal application writes continue on the source.
- No service connection was switched; dashboard and API health checks passed.
- Pending agent-session/logging feature migrations were **not** executed.

This is a consistent **point-in-time copy**, not a synchronized replica. Do not
switch traffic to it while the source is still accepting writes.

## Reusable tools

- `online-backup.sh`: takes a custom-format pg_dump using the same exported,
  repeatable-read snapshot as the per-table checksum manifest. Uses only reads
  on the source and refuses to overwrite an existing backup directory.
- `manifest.mjs`: catalog + row-count/content-checksum inventory and verification.
  Output contains metadata/checksums, not customer row contents or credentials.
  `hold` keeps a snapshot open for pg_dump; `verify` compares a restored database
  against the source manifest and checks sequence lower bounds.
- `restore-copy.sh`: verifies the archive checksum, requires the exact Azure host
  and an empty `spawn` database, and restores in a single transaction with no
  `--clean`, no source writes and no application restart.
- `../control-plane/azure-db.override.yml`: **unapplied** future connection override.
  The orchestrator's independent DATABASE_URL also needs coordinated updating.

The initial target restore rolled back because Azure's public schema did not
grant CREATE to the new database owner. Only the target schema received
`GRANT USAGE,CREATE ON SCHEMA public TO spawn_app`; the subsequent restore and
read-only verification under that role succeeded. Ownership/ACLs are deliberately
not copied from the source superuser; objects belong to the scoped target owner.
Temporary admin client environment files were removed after use; no credentials
are committed here. Rotate the admin password shared in chat before production.

## Remaining gates before cutover

1. Freeze deployments during final sync so new schema changes cannot race it.
2. Check Azure access from the orchestrator host, not just the laptop/control-plane
   host. Control-plane-to-Azure certificate-verified TLS is already tested.
3. Confirm managed-server backup/PITR retention and firewall/private-network settings
   with the Azure resource owner. SQL admin access alone doesn't expose all of these.
4. Decide a final write-maintenance window. The source has `wal_level=replica`:
   logical replication would require `logical` and a database restart. Nothing was
   restarted or reconfigured. A live initial copy cannot replace final write catch-up.
5. Stop/fence **all** writers for the final consistent transfer, including GitHub
   background sync, log ingestion/retention, billing and orchestrator heartbeats.
   Keep the UI reachable in maintenance mode if possible; do not promise zero
   interruption for writes or existing WebSocket connections.
6. Prefer a fresh final target database rather than erasing the staging copy. Take
   another preserved snapshot after fencing writes; restore and re-verify counts,
   checksums, schema, sequences and application role permissions.
7. Enable a dedicated application login with a newly generated password stored in
   protected deployment secrets. Do not configure applications with sqldbadmin.
8. Coordinate dashboard, Go API, migration tooling and orchestrator connection
   changes with `sslmode=verify-full`. Do not run pending feature migrations as an
   accidental side effect. Test auth, GitHub/project reads, sandbox placement,
   existing sessions, billing and logging before reopening writes.
9. Keep the old PostgreSQL container, volume, credentials, configuration and backups.
   Do not run `docker compose down -v`, DROP DATABASE, or cleanup the source.

Rollback is straightforward only **before** accepting new writes on Azure. After
that point, blindly pointing back at the old source would lose Azure-only writes;
reverse reconciliation or a verified return transfer is required first.

## PostgreSQL references

- [pg_dump snapshots](https://www.postgresql.org/docs/18/app-pgdump.html)
- [Exported snapshots](https://www.postgresql.org/docs/18/functions-admin.html)
- [Logical replication prerequisites](https://www.postgresql.org/docs/18/logical-replication-config.html)
