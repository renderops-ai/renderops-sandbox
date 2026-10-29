// Spike: SANDBOXES creates fired in the same instant, each held HOLD seconds
// (so all are alive together), checked with `echo ok`, then deleted. Shows how
// the stack queues a sudden burst: create latency spread, errors by code
// (e.g. 503 no_capacity), and whether everything is cleaned up.
//
//   k6 run -e API_KEYS=... [-e SANDBOXES=1000] [-e HOLD=30] spike.js
import exec from 'k6/execution';
import * as api from './lib/api.js';
import { cloud } from './lib/cloud.js';
import { quick } from './lib/flows.js';

const SANDBOXES = Number(__ENV.SANDBOXES || 1000);
const HOLD = Number(__ENV.HOLD || 30);

export const options = {
	cloud: cloud('spike'),
	scenarios: {
		spike: {
			// Every VU is initialised before the scenario starts, then all start
			// their single iteration together.
			executor: 'per-vu-iterations',
			vus: SANDBOXES,
			iterations: 1,
			maxDuration: __ENV.MAX_DURATION || '15m',
		},
	},
	thresholds: {
		sandbox_lifecycle_ok: ['rate>0.99'],
		'http_req_duration{name:create}': ['p(95)<15000'],
		'http_req_failed{name:delete}': ['rate<0.001'],
	},
	summaryTrendStats: ['avg', 'p(50)', 'p(95)', 'p(99)', 'max'],
};

export default function () {
	quick(api.keyFor(exec.vu.idInTest), HOLD);
}
