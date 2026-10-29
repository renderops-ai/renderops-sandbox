# Load testing

Two layers:

- **Worker capacity** (`burst` on a worker host): how fast one machine starts
  and stops microVMs, and how many it holds. It talks to the worker API
  directly, so it says nothing about the rest of the stack.
- **Whole stack** (`k6/`): what customers see. Every request goes through the
  public API (Cloudflare, the AWS firewall and ALB, Caddy, control plane,
  orchestrator, RDS, worker), from a separate load-generator machine.

## The k6 tests

| Script | Question | Shape |
|---|---|---|
| `k6/ramp.js` | How many sandbox lifecycles per second does the stack sustain? | create -> `echo ok` -> delete at 10, 25, 50, 100, 200 /s (`RATES`), each held `STEP` (2m); per-step thresholds |
| `k6/spike.js` | What happens when a burst lands in one instant? | `SANDBOXES` (1000) creates at once, held `HOLD` s, then deleted |
| `k6/mix.js` | Does it hold up when sandboxes do real work? | sessions that run Python, write/read files, reach the internet, idle, sometimes pause/resume, then delete; `SESSIONS_PER_S` for `DURATION` |
| `k6/soak.js` | What only shows over hours (leaks, creep)? | the mix at a steady rate for `DURATION` (3h) |
| `k6/cleanup.js` | Leave nothing behind | deletes every sandbox named `k6` on the test accounts |

Every request is tagged with its operation (`create`, `exec`, `run`,
`write_file`, `read_file`, `pause`, `resume`, `delete`), so results and
thresholds are per operation; failures are counted in `api_errors` by
operation and `<status>:<code>` (for example `503:no_capacity`).
`sandbox_lifecycle_ok` is the share of lifecycles where every step worked.
`dropped_iterations` above zero means the generator could not start work on
time: the run understated the load and must be repeated with more VUs or a
bigger machine.

Pass criteria are the thresholds at the top of each script (for example create
p95 under 3 s and under 1% failed requests per ramp step). The highest ramp
step that passes is the stack's capacity.

## Running

Load generator: an EC2 instance in the same region (us-east-1), not a laptop,
so the generator's own network and CPU are never the bottleneck. 8 vCPUs
handle thousands of VUs. Install k6 (https://grafana.com/docs/k6/latest/set-up/install-k6/),
copy this directory, then:

```bash
export API_KEYS='ro_live_...,ro_live_...'   # test accounts; never commit keys
cd loadtest/k6
# A live HTML report next to the console summary:
export K6_WEB_DASHBOARD=true K6_WEB_DASHBOARD_EXPORT=report-ramp.html
k6 run --summary-export summary-ramp.json ramp.js
k6 run cleanup.js
```

Order for a full round: a 1-VU smoke run of each script, then ramp, spike,
mix, and soak last. Run `cleanup.js` after every test.

During each run, sample the worker (`sudo bash monitor-worker.sh > worker.csv`
on the worker host) and note the start and end times so RDS (CPU, database
connections) and the control plane can be read for the same window.

## Before a run

- Check nothing else is using the target stack (real users, another test).
- Test accounts need enough balance: every lifecycle is billed.
- One generator IP sends all traffic: Cloudflare and the AWS firewall may
  challenge or rate-limit it. That is a finding; allow the generator's IP for
  the test if the goal is the stack behind them.
