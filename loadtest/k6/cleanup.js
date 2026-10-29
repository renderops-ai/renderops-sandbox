// Cleanup: deletes every sandbox named "k6" left behind on the test accounts
// (an aborted run, a timed-out delete). Run after every test; it touches
// nothing that a test did not create.
//
//   k6 run -e API_KEYS=... cleanup.js
import * as api from './lib/api.js';

export const options = { vus: 1, iterations: 1 };

const keys = (__ENV.API_KEYS || __ENV.API_KEY || '')
	.split(',')
	.map((k) => k.trim())
	.filter(Boolean);

export default function () {
	let found = 0;
	let deleted = 0;
	for (const key of keys) {
		for (const sandbox of api.list(key)) {
			if (sandbox.name !== 'k6') continue;
			found++;
			if (api.destroy(key, sandbox.id)) deleted++;
		}
	}
	console.log(`cleanup: ${found} k6 sandboxes found, ${deleted} deleted`);
}
