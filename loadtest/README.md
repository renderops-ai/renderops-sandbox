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
| `k6/batches.js` | How fast do big batches come up and go away, round after round? | `BATCHES` rounds of `BATCH` (1000) sandboxes at once, every `PERIOD` (20 s): create -> `echo ok` -> hold `HOLD` (5 s) -> delete; `batch_up_ms`, `batch_down_ms` |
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

## How much load

k6 VUs are requests in flight at once, so each test's VU need follows from its
shape (defaults; every one is an `-e` override):

| Test | Target | VUs |
|---|---|---|
| ramp | up to 200 lifecycles/s (~2 s each) | ~400 (`MAX_VUS` 600) |
| spike | 1,000 creates at once, then 2,000 | = `SANDBOXES` |
| mix | 5 sessions/s (~40 s each) | ~200 (`MAX_VUS` 600) |
| soak | 3 sessions/s for 3 h | ~120 (`MAX_VUS` 400) |

## Running

`run-k6.sh <mode> <test>` runs one test (or `smoke`: each test, tiny) and then
`cleanup.js`. The same scripts run three ways, chosen per run, so no test
depends on one provider's limits:

| Mode | Load comes from | Results |
|---|---|---|
| `local` | this machine (k6 CLI) | HTML report + JSON summary in `loadtest/results/` |
| `stream` | this machine | streamed to Grafana Cloud k6 (counted at 75% of cloud VUh) |
| `cloud` | Grafana Cloud k6, Ashburn (`LOAD_ZONE`) | Grafana Cloud k6 |

Grafana Cloud's free plan has 500 VU-hours a month and per-test VU caps shown
under Performance > Settings > Stack limits; runs above them (big spikes, the
soak) go `local` from a machine in us-east-1, so the generator's own network
and CPU are never the bottleneck (8 vCPUs handle thousands of VUs).

```bash
# once: install k6, and for stream/cloud store the Grafana token
k6 cloud login --token <grafana-token>
export K6_CLOUD_PROJECT_ID=<project id>      # stream/cloud only

loadtest/run-k6.sh local smoke                # asks for the API key (hidden)
loadtest/run-k6.sh cloud ramp
loadtest/run-k6.sh local spike -e SANDBOXES=2000
```

Order for a full round: smoke, then ramp, spike, mix, and soak last.

During each run, sample the worker (`sudo bash monitor-worker.sh > worker.csv`
on the worker host) and note the start and end times so RDS (CPU, database
connections) and the control plane can be read for the same window.

## Before a run

- Check nothing else is using the target stack (real users, another test).
- Test accounts need enough balance: every lifecycle is billed.
- One generator IP sends all traffic: Cloudflare and the AWS firewall may
  challenge or rate-limit it. That is a finding; allow the generator's IP for
  the test if the goal is the stack behind them.
