// The sandbox lifecycles the tests drive. Each returns nothing and records its
// results through lib/api.js (per-operation tags and api_errors).
import { sleep } from 'k6';
import { Rate, Trend } from 'k6/metrics';
import * as api from './api.js';

// Whole create -> use -> delete time, and whether every step of it worked.
export const lifecycleMs = new Trend('sandbox_lifecycle_ms', true);
export const lifecycleOK = new Rate('sandbox_lifecycle_ok');

// Command output arrives with trailing newlines ("ok\n\n" for `echo ok`);
// checks compare it trimmed.
const out = (s) => (s == null ? null : String(s).trim());

// quick: create, one command, delete. The unit of the ramp and spike tests.
export function quick(key, holdS) {
	const started = Date.now();
	const id = api.create(key);
	if (!id) {
		lifecycleOK.add(false);
		return;
	}
	let good = out(api.exec(key, id, 'echo ok')) === 'ok';
	if (holdS > 0) sleep(holdS);
	good = api.destroy(key, id) && good;
	lifecycleMs.add(Date.now() - started);
	lifecycleOK.add(good);
}

function between(min, max) {
	return min + Math.random() * (max - min);
}

// realistic: what a customer's agent or notebook does with a sandbox: code,
// files, the internet, idle time, a pause and resume, then cleanup.
export function realistic(key) {
	const started = Date.now();
	// Mostly nano, like real traffic; a few small.
	const id = api.create(key, { size: Math.random() < 0.8 ? 'nano' : 'small' });
	if (!id) {
		lifecycleOK.add(false);
		return;
	}
	let good = true;
	const check = (passed) => {
		good = good && Boolean(passed);
	};

	check(out(api.run(key, id, 'python', 'print(sum(range(1000)))')) === '499500');
	const marker = `k6-${__VU}-${__ITER}-${Date.now()}`;
	check(api.writeFile(key, id, `/workspace/${marker}.txt`, marker));
	check(api.readFile(key, id, `/workspace/${marker}.txt`) === marker);
	// The internet through the slot's NAT, DNS included.
	check(
		out(
			api.run(
				key,
				id,
				'python',
				'import urllib.request\nprint(urllib.request.urlopen("https://example.com", timeout=15).status)',
			),
		) === '200',
	);
	sleep(between(5, 20)); // a user or agent thinking

	check(api.exec(key, id, 'ls /workspace | wc -l'));
	if (Math.random() < 0.3) {
		// Pause and resume keep the disk: the file must still be there.
		check(api.pause(key, id));
		sleep(between(1, 5));
		check(api.resume(key, id));
		check(api.readFile(key, id, `/workspace/${marker}.txt`) === marker);
	}
	sleep(between(2, 10));
	check(api.destroy(key, id));

	lifecycleMs.add(Date.now() - started);
	lifecycleOK.add(good);
}
