// Realistic mix: sessions that run code, write and read files, reach the
// internet, sit idle, sometimes pause and resume, then clean up (see
// lib/flows.js realistic). SESSIONS_PER_S new sessions start every second for
// DURATION; each lives ~10-60 s, so roughly 30x that many run at once.
//
//   k6 run -e API_KEYS=... [-e SESSIONS_PER_S=5] [-e DURATION=10m] mix.js
import exec from 'k6/execution';
import * as api from './lib/api.js';
import { cloud } from './lib/cloud.js';
import { realistic } from './lib/flows.js';

export const options = {
	cloud: cloud('mix'),
	scenarios: {
		mix: {
			executor: 'constant-arrival-rate',
			rate: Number(__ENV.SESSIONS_PER_S || 5),
			timeUnit: '1s',
			duration: __ENV.DURATION || '10m',
			preAllocatedVUs: Number(__ENV.VUS || 250),
			// ~40 s per session: 5/s keeps ~200 in flight.
			maxVUs: Number(__ENV.MAX_VUS || 600),
		},
	},
	thresholds: {
		sandbox_lifecycle_ok: [{ threshold: 'rate>0.99', abortOnFail: true, delayAbortEval: '2m' }],
		'http_req_duration{name:create}': ['p(95)<3000'],
		'http_req_duration{name:exec}': ['p(95)<1000'],
		'http_req_duration{name:run}': ['p(95)<3000'],
		'http_req_duration{name:write_file}': ['p(95)<1000'],
		'http_req_duration{name:read_file}': ['p(95)<1000'],
		'http_req_duration{name:pause}': ['p(95)<5000'],
		'http_req_duration{name:resume}': ['p(95)<3000'],
		'http_req_duration{name:delete}': ['p(95)<2000'],
		http_req_failed: ['rate<0.005'],
		dropped_iterations: ['count<1'],
	},
	summaryTrendStats: ['avg', 'p(50)', 'p(95)', 'p(99)', 'max'],
};

export default function () {
	realistic(api.keyFor(exec.vu.idInTest));
}
