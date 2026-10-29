// Soak: the realistic mix (mix.js) at a steady, moderate rate for hours, to
// surface what only shows over time: memory or slot leaks, a growing database,
// latency that creeps up, sandboxes left behind. Compare the first and last
// half hour of the run, and the worker/RDS monitors, not just the totals.
//
//   k6 run -e API_KEYS=... [-e SESSIONS_PER_S=3] [-e DURATION=3h] soak.js
import exec from 'k6/execution';
import * as api from './lib/api.js';
import { cloud } from './lib/cloud.js';
import { realistic } from './lib/flows.js';

export const options = {
	cloud: cloud('soak'),
	scenarios: {
		soak: {
			executor: 'constant-arrival-rate',
			rate: Number(__ENV.SESSIONS_PER_S || 3),
			timeUnit: '1s',
			duration: __ENV.DURATION || '3h',
			preAllocatedVUs: Number(__ENV.VUS || 150),
			// ~40 s per session: 3/s keeps ~120 in flight.
			maxVUs: Number(__ENV.MAX_VUS || 400),
		},
	},
	thresholds: {
		sandbox_lifecycle_ok: ['rate>0.995'],
		'http_req_duration{name:create}': ['p(95)<3000'],
		http_req_failed: ['rate<0.002'],
		dropped_iterations: ['count<1'],
	},
	summaryTrendStats: ['avg', 'p(50)', 'p(95)', 'p(99)', 'max'],
};

export default function () {
	realistic(api.keyFor(exec.vu.idInTest));
}
