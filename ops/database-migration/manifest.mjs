// Run from the platform container's /app directory (postgres is installed).
// Prints metadata and checksums only; never prints credentials or row contents.
import { createRequire } from 'node:module';
import { createHash } from 'node:crypto';
import { access, readFile, writeFile } from 'node:fs/promises';
import { readFileSync } from 'node:fs';
import { setTimeout as delay } from 'node:timers/promises';

const postgres = createRequire(`${process.cwd()}/package.json`)('postgres');
const mode = process.argv[2];
if (!['hold', 'inspect', 'verify'].includes(mode)) throw new Error('Use hold, inspect or verify');
const connection = process.env.MIGRATION_CONNECTION_JSON
 ? JSON.parse(process.env.MIGRATION_CONNECTION_JSON) : process.env.DATABASE_URL;
if (!connection) throw new Error('Database connection not configured');
const db = postgres(connection, { max: 1, connect_timeout: 15, onnotice: () => {} });
const ident = (s) => '"' + s.replaceAll('"', '""') + '"';

async function inventory(sql) {
 const relations = await sql`SELECT n.nspname AS schema,c.relname AS name,c.relkind AS kind,c.relrowsecurity AS rls,c.relforcerowsecurity AS force_rls
  FROM pg_class c JOIN pg_namespace n ON n.oid=c.relnamespace
  WHERE n.nspname IN ('public','drizzle') AND c.relkind IN ('r','p','v','m','S') ORDER BY 1,2`;
 const columns = await sql`SELECT n.nspname AS schema,c.relname AS relation,a.attnum,a.attname,format_type(a.atttypid,a.atttypmod) AS type,
  a.attnotnull,a.attidentity,a.attgenerated,pg_get_expr(d.adbin,d.adrelid) AS expression
  FROM pg_attribute a JOIN pg_class c ON c.oid=a.attrelid JOIN pg_namespace n ON n.oid=c.relnamespace
  LEFT JOIN pg_attrdef d ON d.adrelid=a.attrelid AND d.adnum=a.attnum
  WHERE n.nspname IN ('public','drizzle') AND c.relkind IN ('r','p','v','m') AND a.attnum>0 AND NOT a.attisdropped ORDER BY 1,2,3`;
 const constraints = await sql`SELECT n.nspname AS schema,c.relname AS relation,k.conname,k.contype,pg_get_constraintdef(k.oid,true) AS definition
  FROM pg_constraint k JOIN pg_class c ON c.oid=k.conrelid JOIN pg_namespace n ON n.oid=c.relnamespace
  WHERE n.nspname IN ('public','drizzle') ORDER BY 1,2,3`;
 const indexes = await sql`SELECT schemaname,tablename,indexname,indexdef FROM pg_indexes WHERE schemaname IN ('public','drizzle') ORDER BY 1,2,3`;
 const extensions = await sql`SELECT extname,extversion FROM pg_extension ORDER BY extname`;
 const catalog = { relations, columns, constraints, indexes, extensions };
 const tables = [];
 for (const row of relations.filter(r => r.kind === 'r')) {
  const qualified = `${ident(row.schema)}.${ident(row.name)}`;
  const [result] = await sql.unsafe(`SELECT count(*)::text AS rows,
   coalesce(md5(string_agg(md5(row_to_json(r)::text),'' ORDER BY md5(row_to_json(r)::text) COLLATE "C")),md5('')) AS checksum FROM ${qualified} r`);
  tables.push({ schema: row.schema, name: row.name, ...result });
 }
 const sequences = [];
 for (const row of relations.filter(r => r.kind === 'S')) {
  const [state] = await sql.unsafe(`SELECT last_value::text,is_called FROM ${ident(row.schema)}.${ident(row.name)}`);
  sequences.push({ schema:row.schema,name:row.name,...state });
 }
 return { catalog, schemaChecksum: createHash('sha256').update(JSON.stringify(catalog)).digest('hex'), tables, sequences };
}

try {
 await db.begin('isolation level repeatable read read only', async sql => {
  if (mode==='verify' && process.env.MIGRATION_VERIFY_ROLE==='spawn_app') await sql`SET LOCAL ROLE spawn_app`;
  await sql`SET LOCAL timezone='UTC'`;
  await sql`SET LOCAL datestyle='ISO, MDY'`;
  await sql`SET LOCAL bytea_output='hex'`;
  await sql`SET LOCAL extra_float_digits=3`;
  await sql`SET LOCAL statement_timeout='30s'`;
  const [snapshot] = await sql`SELECT pg_export_snapshot() AS snapshot,now() AS captured_at`;
  const result = { ...snapshot, ...(await inventory(sql)) };
  if (mode === 'verify') {
   const expected = JSON.parse(process.argv[3]==='-' ? readFileSync(0,'utf8') : await readFile(process.argv[3],'utf8'));
   const mismatches = [];
   if (JSON.stringify(expected.catalog) !== JSON.stringify(result.catalog)) mismatches.push('schema/catalog');
   const expectedTables = new Map(expected.tables.map(t => [`${t.schema}.${t.name}`, t]));
   for (const table of result.tables) {
    const original = expectedTables.get(`${table.schema}.${table.name}`);
    if (!original || original.rows!==table.rows || original.checksum!==table.checksum) mismatches.push(`${table.schema}.${table.name}`);
    expectedTables.delete(`${table.schema}.${table.name}`);
   }
   mismatches.push(...expectedTables.keys());
   for (const original of expected.sequences) {
    const restored = result.sequences.find(s => s.schema===original.schema && s.name===original.name);
    if (!restored || BigInt(restored.last_value)<BigInt(original.last_value) || (original.is_called && !restored.is_called)) mismatches.push(`sequence ${original.schema}.${original.name}`);
   }
   if (mismatches.length) throw new Error(`Verification mismatch: ${mismatches.join(', ')}`);
   console.log(JSON.stringify({ verified:true, sourceSnapshot:expected.snapshot, sourceCapturedAt:expected.captured_at, verifiedAt:new Date().toISOString(), tables:result.tables.length, rows:result.tables.reduce((n,t)=>n+Number(t.rows),0), schemaChecksum:result.schemaChecksum, sequences:result.sequences }));
   if (process.argv[4]) await writeFile(process.argv[4],JSON.stringify(result,null,2),{mode:0o600,flag:'wx'});
  } else {
   console.log(JSON.stringify(result));
  }
  if (mode === 'hold') {
   const release = process.argv[3];
   if (!release?.startsWith('/tmp/spawn-db-migration-')) throw new Error('Invalid release marker path');
   const deadline=Date.now()+120000;
   while (Date.now()<deadline) {
    try { await access(release); return; } catch { await delay(100); }
   }
   throw new Error('Snapshot holder timed out; do not use an unverified dump');
  }
 });
} catch (error) {
 console.error(JSON.stringify({error:error.message,code:error.code}));
 process.exitCode=1;
} finally { await db.end({timeout:2}); }
