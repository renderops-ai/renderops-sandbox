// Batches: BATCHES rounds of BATCH sandboxes started in the same instant, one
// round every PERIOD seconds. Each sandbox runs `echo ok`, stays up HOLD
// seconds (so the whole batch is alive together), then is deleted. Answers
// how fast a big batch comes up and goes away, round after round:
//   batch_up_ms     the round's start -> this sandbox created (includes
//                   waiting behind the rest of the batch)
//   batch_down_ms   this sandbox's delete
//   batch_late_starts  sandboxes whose round began late because the previous
//                   round overran PERIOD (raise PERIOD if it isn't 0)
// with errors by operation and code in api_errors, as in the other tests.
//
//   k6 run -e API_KEYS=... [-e BATCH=1000] [-e BATCHES=100] [-e HOLD=5] [-e PERIOD=20] batches.js
import exec from 'k6/execution';
import { sleep } from 'k6';
import { Counter, Trend } from 'k6/metrics';
import * as api from './lib/api.js';
import { cloud } from './lib/cloud.js';
import { lifecycleMs, lifecycleOK } from './lib/flows.js';

const BATCH = Number(__ENV.BATCH || 1000);
const BATCHES = Number(__ENV.BATCHES || 100);
const HOLD = Number(__ENV.HOLD || 5);
const PERIOD = Number(__ENV.PERIOD || 20);

const upMs = new Trend('batch_up_ms', true);
const downMs = new Trend('batch_down_ms', true);
const lateStarts = new Counter('batch_late_starts');

export const options = {
	cloud: cloud('batches'),
	scenarios: {
		batches: {
			// One VU per sandbox in a batch; iteration i of every VU is round i.
			executor: 'per-vu-iterations',
			vus: BATCH,
			iterations: BATCHES,
			maxDuration: __ENV.MAX_DURATION || `${Math.ceil((BATCHES * PERIOD) / 60) + 15}m`,
		},
	},
	thresholds: {
		// Stop when the stack is clearly past its limit instead of piling on.
		sandbox_lifecycle_ok: [{ threshold: 'rate>0.90', abortOnFail: true, delayAbortEval: '2m' }],
		batch_up_ms: ['p(95)<15000'],
		'http_req_failed{name:delete}': ['rate<0.01'],
	},
	summaryTrendStats: ['avg', 'p(50)', 'p(95)', 'p(99)', 'max'],
};

// Round i starts at start + i * PERIOD for every VU, so a round's creates land
// together; the first round waits for all VUs to be ready.
export function setup() {
	return { start: Date.now() + 15000 };
}

export default function (data) {
	const roundStart = data.start + exec.vu.iterationInScenario * PERIOD * 1000;
	const wait = roundStart - Date.now();
	if (wait > 0) {
		sleep(wait / 1000);
	} else if (wait < -1000) {
		lateStarts.add(1);
	}

	const key = api.keyFor(exec.vu.idInTest);
	const began = Date.now();
	const id = api.create(key);
	if (!id) {
		lifecycleOK.add(false);
		return;
	}
	upMs.add(Date.now() - roundStart);
	const out = api.exec(key, id, 'echo ok');
	let good = out != null && String(out).trim() === 'ok';
	if (HOLD > 0) sleep(HOLD);
	const deleting = Date.now();
	// A delete lost to a connection reset never reached the API; left alone,
	// its sandbox keeps running and holds a slot through every later round.
	// Deleting twice is harmless.
	let deleted = api.destroy(key, id);
	if (!deleted) {
		sleep(1);
		deleted = api.destroy(key, id);
	}
	good = deleted && good;
	downMs.add(Date.now() - deleting);
	lifecycleMs.add(Date.now() - began);
	lifecycleOK.add(good);
}
