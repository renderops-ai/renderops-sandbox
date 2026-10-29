// Ramp: how many sandbox lifecycles per second the whole stack sustains.
// Steps the arrival rate up (RATES, lifecycles started per second), holding
// each for STEP, and tags every request with its step so the summary shows
// where latency or errors start to climb. A lifecycle is create -> `echo ok`
// -> delete, through Cloudflare, the ALB, control plane, orchestrator, RDS and
// the worker. The highest step that meets the thresholds is the capacity.
//
//   k6 run -e API_KEYS=... [-e RATES=10,25,50,100,200] [-e STEP=2m] ramp.js
import exec from 'k6/execution';
import * as api from './lib/api.js';
import { cloud } from './lib/cloud.js';
import { quick } from './lib/flows.js';

const RATES = (__ENV.RATES || '10,25,50,100,200').split(',').map(Number);
const STEP = __ENV.STEP || '2m';
const RAMP = __ENV.RAMP || '30s';
const stepSeconds = parseDuration(STEP);
const rampSeconds = parseDuration(RAMP);

function parseDuration(d) {
	const m = /^(\d+)(s|m|h)$/.exec(d);
	if (!m) throw new Error(`bad duration ${d} (use e.g. 30s, 2m, 1h)`);
	return Number(m[1]) * { s: 1, m: 60, h: 3600 }[m[2]];
}

const stages = [];
for (const rate of RATES) {
	stages.push({ target: rate, duration: RAMP }, { target: rate, duration: STEP });
}

// Per-step thresholds: the summary lists each, so the pass/fail line between
// two steps is the capacity.
const thresholds = {
	// Abort when the stack is clearly past its limit, instead of piling on.
	sandbox_lifecycle_ok: [{ threshold: 'rate>0.90', abortOnFail: true, delayAbortEval: '1m' }],
	// The generator could not start lifecycles on time: results understate load.
	dropped_iterations: ['count<1'],
};
for (const rate of RATES) {
	thresholds[`http_req_duration{name:create,step:${rate}}`] = ['p(95)<3000', 'p(99)<8000'];
	thresholds[`http_req_failed{step:${rate}}`] = ['rate<0.01'];
	thresholds[`sandbox_lifecycle_ok{step:${rate}}`] = ['rate>0.99'];
}

export const options = {
	cloud: cloud('ramp'),
	scenarios: {
		ramp: {
			executor: 'ramping-arrival-rate',
			startRate: 1,
			timeUnit: '1s',
			preAllocatedVUs: Number(__ENV.VUS || 200),
			// ~2 s per lifecycle: 200/s needs ~400 VUs in flight.
			maxVUs: Number(__ENV.MAX_VUS || 600),
			stages,
		},
	},
	thresholds,
	summaryTrendStats: ['avg', 'p(50)', 'p(95)', 'p(99)', 'max'],
};

// stepFor maps elapsed seconds to the step (target rate) being held or ramped
// to, so every request carries step:<rate>.
function stepFor(elapsedS) {
	const per = rampSeconds + stepSeconds;
	const i = Math.min(Math.floor(elapsedS / per), RATES.length - 1);
	return RATES[i];
}

export default function () {
	const elapsedS = (Date.now() - exec.scenario.startTime) / 1000;
	exec.vu.metrics.tags.step = String(stepFor(elapsedS));
	quick(api.keyFor(exec.vu.idInTest), 0);
}
