// Thin client for the public sandbox API (API.md), shared by every k6 test.
// Each call tags its request with the operation name, so results and
// thresholds are per operation (create, exec, delete, ...), and every failure
// is counted in api_errors with the operation and the error code it got.
//
// Environment:
//   API_URL   public API base (default https://dev-api.runspawn.com)
//   API_KEYS  comma-separated API keys; VUs use them round-robin, so load is
//             spread over accounts the way real customers spread it
import http from 'k6/http';
import { check } from 'k6';
import { Counter } from 'k6/metrics';

export const API_URL = (__ENV.API_URL || 'https://dev-api.runspawn.com').replace(/\/$/, '');

const KEYS = (__ENV.API_KEYS || __ENV.API_KEY || '')
	.split(',')
	.map((k) => k.trim())
	.filter(Boolean);
if (KEYS.length === 0) {
	throw new Error('set API_KEYS (comma-separated) or API_KEY');
}

// Failed calls by operation and "<status>:<code>", e.g. create / 503:no_capacity.
export const apiErrors = new Counter('api_errors');

// keyFor gives a VU its account: VU n uses key (n-1) mod len(keys).
export function keyFor(vu) {
	return KEYS[(vu - 1) % KEYS.length];
}

function params(key, op, timeout) {
	return {
		headers: { Authorization: `Bearer ${key}`, 'Content-Type': 'application/json' },
		tags: { name: op },
		// Creates block until the guest is ready; under overload they can take
		// long, and a k6 timeout would hide how long.
		timeout: timeout || '120s',
	};
}

function errorCode(res) {
	let code = String(res.status);
	try {
		const body = res.json();
		if (body && body.code) code += `:${body.code}`;
		else if (body && body.error && body.error.code) code += `:${body.error.code}`;
	} catch (_) {
		// plain-text or empty body: the status alone
	}
	return code;
}

// ok checks the status (and, for run/exec, the envelope) and counts failures.
function ok(res, op, wantStatus, bodyOK) {
	const passed = check(res, {
		[`${op}: HTTP ${wantStatus}`]: (r) => r.status === wantStatus,
		...(bodyOK ? { [`${op}: succeeded`]: (r) => r.status === wantStatus && bodyOK(r) } : {}),
	});
	if (!passed) apiErrors.add(1, { op, code: errorCode(res) });
	return passed;
}

// create starts a sandbox (nano alpine unless overridden) and returns its id,
// or null when the create failed.
export function create(key, overrides) {
	const body = Object.assign(
		{ name: 'k6', os: 'alpine', size: 'nano', idle_timeout_s: 600, max_lifetime_s: 3600 },
		overrides || {},
	);
	const res = http.post(`${API_URL}/session`, JSON.stringify(body), params(key, 'create'));
	if (!ok(res, 'create', 201)) return null;
	return res.json('session.session_id');
}

// exec runs a shell command quietly (not copied to the sandbox's log stream)
// and returns its stdout, or null when it failed.
export function exec(key, id, command, timeoutS) {
	const res = http.post(
		`${API_URL}/session/${id}/exec`,
		JSON.stringify({ command, timeout: timeoutS || 30, quiet: true }),
		params(key, 'exec'),
	);
	if (!ok(res, 'exec', 200, (r) => r.json('status') === 'success')) return null;
	return res.json('result.stdout');
}

// run executes code with a language runtime (python, node, bash).
export function run(key, id, language, code) {
	const res = http.post(
		`${API_URL}/session/${id}/run`,
		JSON.stringify({ language, code, timeout: 30 }),
		params(key, 'run'),
	);
	if (!ok(res, 'run', 200, (r) => r.json('status') === 'success')) return null;
	return res.json('result.stdout');
}

// writeFile creates a new file under /workspace.
export function writeFile(key, id, path, content) {
	const res = http.put(
		`${API_URL}/v1/sandboxes/${id}/files/content`,
		JSON.stringify({ path, content, expected_sha256: null }),
		params(key, 'write_file'),
	);
	return ok(res, 'write_file', 200);
}

export function readFile(key, id, path) {
	const res = http.get(
		`${API_URL}/v1/sandboxes/${id}/files/content?path=${encodeURIComponent(path)}`,
		params(key, 'read_file'),
	);
	if (!ok(res, 'read_file', 200)) return null;
	return res.json('content');
}

export function pause(key, id) {
	return ok(http.post(`${API_URL}/session/${id}/pause`, null, params(key, 'pause')), 'pause', 200);
}

export function resume(key, id) {
	return ok(http.post(`${API_URL}/session/${id}/resume`, null, params(key, 'resume')), 'resume', 200);
}

export function destroy(key, id) {
	return ok(http.del(`${API_URL}/session/${id}`, null, params(key, 'delete')), 'delete', 204);
}

// list returns the account's non-destroyed sandboxes.
export function list(key) {
	const res = http.get(`${API_URL}/session`, params(key, 'list'));
	if (!ok(res, 'list', 200)) return [];
	return res.json('sandboxes') || [];
}
