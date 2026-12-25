---
description: "Size the replica pool and the per-replica session cap that together set an app's admission ceiling, and see what happens above it."
---

# Scaling apps

ShinyHub serves traffic through a fixed pool of **replica** processes
per app. New sessions without a sticky cookie are admitted up to a
**per-replica session cap**; beyond the cap, the proxy sheds with
`503 Service Unavailable` and a `Retry-After: 5` header so clients
back off cleanly instead of piling up in the event loop.

The two knobs are:

| Knob | Meaning | Default |
|---|---|---|
| `replicas` | Number of identical processes serving this app's traffic. | `1` |
| `max_sessions_per_replica` | Per-replica admission cap for new cookieless sessions. `0` means "use the runtime default". | `0` → runtime default `10` |

A session that's already been admitted keeps a sticky cookie
(`shinyhub_rep_<slug>`) and routes to the same replica until it
closes - the cap only gates *new* admissions.

The product of the two is the **admission ceiling**:

```
replicas × max_sessions_per_replica = concurrent new sessions served before 503
```

## Setting the knobs

**Via CLI:**

```bash
shinyhub apps set <slug> --replicas 3 --max-sessions-per-replica 10
```

Either flag may be set on its own. `--max-sessions-per-replica 0` resets the
cap to the runtime default. The CLI validates both values (replicas
`>= 1`, cap `0..1000`).

`PATCH /api/apps/<slug>` saves all requested settings, any new project and
the request to resize in one database transaction. If a settings write fails,
none of those changes persist. Applying limits to running workers and
updating retained usage records happen after the transaction commits.
An error during either step leaves the saved settings in place.

Increasing replicas starts only the additional processes and preserves existing
sessions. Decreasing replicas drains the highest-index replicas before stopping
them; surviving replicas continue serving. Sessions on a removed replica have
up to `server.drain_timeout` (default `60s`) to finish before being disconnected.
ShinyHub saves the requested count immediately and resizes the pool in the
background. An app can keep serving traffic even if the resize fails.
When the pool still differs from the saved target, app managers can open
**Review scaling** in the Apps attention list and choose **Retry resize**.
Save or discard any edits first. The retry uses the saved target and keeps
unaffected workers running.

If ShinyHub cannot save the drain request, the worker keeps serving.
After a restart, ShinyHub restores reachable workers awaiting a drain so
the queued resize or your retry can give sessions time to finish. For workers
already marked for draining outside the saved count, ShinyHub checks that
they have stopped before removing their records. If the host that owns a
worker is unreachable, retry the resize when the host is reachable again.

API clients can read `GET /api/apps/<slug>`. If `app.resize_retry_seq` is
positive, send that number as the only field `retry_resize_seq` in a
`PATCH /api/apps/<slug>` request. Set `X-Shinyhub-If-Resource-Revision` to
the same response's `resource_revision`. A conflict (HTTP 409) means the
client should reload the app and check its state. A successful response gives
the new `redeploy_seq`. Check the matching `app.last_redeploy` for the outcome.

Changing only `max_sessions_per_replica` applies live, without restarting any
process. Existing sessions remain admitted even when the cap is lowered.
Worker admission settings (`worker_max_workers`, `worker_grouped_size`, and
`worker_warm_spares`) also apply live. Lowering a ceiling preserves assigned
workers and sessions; only unused warm workers are retired. A shorter worker
lifetime applies to newly assigned workers. Increasing an existing lifetime
extends its deadline from the original assignment time, and setting the lifetime
to `0` cancels armed deadlines. Enabling a lifetime does not retroactively impose
a deadline on a worker that was assigned without one.

Placement changes preserve each replica whose global index and tier stay the
same. Added slots start first. Removed slots and slots moving to a different
tier drain before stopping; their sessions may disconnect at the deadline.
Tier order determines indices, so growing an earlier tier can move later slots.
A failed placement update preserves unaffected capacity; repeat the placement
PATCH to retry reconciliation.

Resource changes compare effective values: changing an inherited limit to the
same explicit value preserves processes. CPU updates and memory increases apply
live on existing native cgroups and Docker containers. Removing a native limit
also applies live. Docker limit removal, memory reductions, native processes
without a usable cgroup, and runtimes without live-update support drain before
replacement. Hosts without delegated native controllers report limits as
unenforced; restarting cannot enable them. A transient live-update error preserves
sessions and reports the saved target plus an application error; repeat the same
resource PATCH to retry.

Changing the effective worker isolation mode requires draining replacement.
Saving an explicit mode equal to the inherited mode preserves the pool. Drain
periods are bounded by `server.drain_timeout`: remaining sessions disconnect when
replacement is necessary and the deadline expires.

**Via API** (for tooling integrations):

```bash
curl -X PATCH https://shinyhub.example.com/api/apps/<slug> \
  -H "Authorization: Token $SHINYHUB_TOKEN" \
  -H "Content-Type: application/json" \
  -d '{"replicas": 3, "max_sessions_per_replica": 10}'
```

**Observing from the UI**: the Overview tab's **Replicas** card lists
each replica with its current session count and turns the session
badge red when the count reaches the cap. If you see red badges on
every replica during normal traffic, you're at the admission ceiling
and new users are getting shed.

## Picking values

### Default: `replicas=1`, cap=10

This is a sensible starting point for almost any app. Profiling
showed a single Shiny process stays healthy (p99 < 350 ms) up to
~10 concurrent sessions and degrades sharply beyond. The cap
prevents the 11th through Nth session from pulling p99 into the
seconds for everyone else; they get a clean 503 + `Retry-After`
instead.

### When to add replicas

Scale **horizontally** (raise `replicas`) when:

- The app is **CPU-bound** - its event loop is the bottleneck and
  extra cores actually help.
- You expect **more than ~10 concurrent users** steady state.
- Each replica's memory footprint × N still fits within your host
  budget.

Each replica is an independent process with its own Python interpreter and warm
state. Summed RSS generally scales close to linearly, but RSS double-counts
shared pages. On native Linux, `shinyhub apps metrics` and the replica inspector
also show PSS (shared pages charged proportionally), private memory (USS), and
swap PSS. Sum PSS when attributing physical memory to replicas; use RSS as the
conservative per-process working-set signal. See [Memory measurement](metrics.md#memory-measurement).

In measured terms, adding replicas at the saturation point is a
near-linear throughput win with no tail cost. One run at
30 concurrent clients produced:

| replicas | interactions / 30 s | errors | p99 ms |
|---------:|--------------------:|-------:|-------:|
| 1        | 1 679               |   16   |  296   |
| 3        | 3 543               |    0   |  349   |

### When to raise the cap instead

Raise `max_sessions_per_replica` (or set it to 0 for the runtime
default) when:

- The app is **I/O-bound** - sessions spend most of their time
  waiting on the network, the database, or a file read, not holding
  the event loop.
- Per-session CPU cost is very low (a few milliseconds per
  interaction).
- Adding replicas isn't an option (memory constraint or a stateful
  pattern that requires a single process).

Pure I/O-bound apps can often safely carry 30 to 50 sessions per
replica. Still put a ceiling on it - unbounded admission is how
event loops get into trouble under load spikes. A cap of 50 is an
order of magnitude better than no cap.

### Don't raise the cap for CPU-bound apps

If the event loop is the bottleneck, raising the cap just admits
more sessions into the same queue. Measured p99 on a CPU-bound app
climbs from ~350 ms at 10 sessions to multi-second tails by 30+
sessions on a single replica. Horizontal scaling fixes this;
vertical cap-raising makes it worse.

## Render pacing

The session cap bounds how many sessions exist at once. It says nothing
about how fast they arrive. Thirty users opening a CPU-heavy dashboard in
the same second all land inside a cap of 50, and the host then tries to
compute thirty first renders at once: every one of them is slow, including
the sessions that were already connected and idle.

`render_seconds` paces admission instead. It is your estimate of how long
**one page render keeps a CPU busy**, and the platform derives a sustainable
admission rate from it:

```
rate = (effective cores × render_headroom) / render_seconds   admissions per second
burst = round(effective cores)                                instantaneous allowance
```

Page loads beyond that rate are shown a "Waiting for capacity" page that
retries on its own, so a burst queues instead of stampeding. `0` (the
default) turns pacing off entirely.

The headroom fraction (`server.render_headroom_percent`, default `75`)
reserves the rest of the host for interaction: renders that established
sessions trigger while new ones are being admitted.

Each principal also has a short burst allowance. Set
`server.render_principal_burst` (default `3`) to the number of rapid session
starts one user may make before waiting for their share to refill. The
`server.principal_share_divisor` (default `20`) sets that refill rate to
`rate / divisor`; raising the burst does not raise the sustained rate. The
principal gate sends an exhausted page load to the auto-refreshing capacity
page. Public apps use the client IP as the principal; private and shared apps
use the authenticated user ID.

### Setting it

**Dashboard**: app detail → **Configuration** → **Render pacing**. Type the
render cost and press Save. The advice line under the field reports what the
value implies on this host, and updates as you type.

**CLI:**

```bash
shinyhub apps set <slug> --render-seconds 1.3   # pace at ~1.3 s of CPU per render
shinyhub apps set <slug> --render-seconds 0     # turn pacing off
```

**Bundle manifest** (`shinyhub.toml`, travels with the deploy):

```toml
[app]
render_seconds = 1.3
```

Valid values are `0` to `600`. Changes apply live through every surface: the
limiter is rebuilt in place, with no restart and no dropped sessions.

### Picking a value

Time one cold page load of the app on an otherwise idle host and use the CPU
time it burns, not the wall-clock time it takes. An app that spends 4 s
waiting on a database query and 0.2 s rendering is paced at `0.2`, not `4`:
waiting costs no CPU, and over-stating the cost throttles admission for no
reason. Over-stating is the more common mistake and the one that shows up as
users on the wait page while the host sits half idle.

### Reading the advice

Once pacing is on, `GET /api/apps/<slug>` carries a `render_pacing` block,
which the dashboard and `shinyhub apps show` both render:

```
Pacing:      1.3s/render
  paced for ~4 cores via cgroup-quota
  suggested max sess/r: 4 (currently 40, assuming one render per session every 2s)
```

`cores_source` names what determined the core count: `config` (you set
`server.render_capacity_cores`), `cgroup-quota` (a container CPU limit binds
below the host's core count), or `affinity` (the cores the process may run
on).

The Overview panel detects the same three sources for the scale it reports
fleet usage against, but takes its override from
`server.host_capacity_cores` ([Host capacity](configuration.md#host-capacity)).
Keep them separate: lowering the pacing budget to throttle admission should not
shrink the box the dashboard says you have.

The suggested cap is what the same host sustains for *steady* interaction:
N sessions each triggering a render every couple of seconds demand
`N × render_seconds / cadence` cores. It is advisory and deliberately
conservative, and it prints only when your current cap exceeds it, so an
app that is already tuned stays quiet. It assumes a fixed interaction
cadence (2 s), which is aggressive for most real dashboards; treat it as an
upper bound worth investigating, not a number to apply blindly.

### When it is working

Pacing is visible in the rejection rollup, on the app detail page and in
`shinyhub apps show`, and as the `reason` label on
`shinyhub_admission_rejects_total`:

Page loads first wait inline for up to `server.render_park_ttl` (2 seconds by
default). This uses the same per-app and host ceilings as WebSocket
upgrades, with independent budgets so waiting pages do not displace sessions.
It holds no worker slot and spends no render token. If capacity returns,
the same request serves the current generation. Cancellation releases its queue
place immediately; a full queue or sustained overload still uses the wait page.

- `render-deferred` - a page load exhausted its queue budget and was sent to the wait page. Expected during
  bursts. One patient browser re-polls every ~1.75 s, so this counts waiting,
  not refusal.
- `render-paced` - a session waited out the park window and was shed. This is
  the one to alert on.

Sustained `render-paced` means the host cannot render as fast as users
arrive. Adding replicas does not help: replicas do not add CPU. Add cores,
make the render cheaper (see [app performance](app-performance.md)), or
accept the queue.

See [metrics](metrics.md#data-plane-admission) for the full reason vocabulary,
and `server.render_park_ttl` / `render_park_max_per_app` /
`render_park_max_total` for how long and how many requests may park.

## Pre-warming

ShinyHub has two distinct warm floors:

- `min_warm_replicas` keeps multiplex replica processes available across app
  idle periods and is also the horizontal autoscale floor described below.
- `[app.worker].warm_spares` keeps pristine workers ready inside `grouped` or
  `per_session` elastic pools. Those workers count toward `max_workers` and can
  be frozen and memory-reclaimed until first use. See
  [Worker isolation](isolation.md#worker-isolation-session-isolation-dial).

They apply to different pool models; `warm_spares` is not an autoscaling signal
and `min_warm_replicas` does not create isolated session workers.

Under `grouped` or `per_session` isolation a positive `min_warm_replicas` is
accepted and stored (it applies again the moment the app returns to
`multiplex`) but has no effect: an elastic pool runs no standing replicas, so
there is nothing for the floor to keep alive. The server says so wherever the
combination is produced. A bundle manifest that declares the floor or the
isolation gets a `Note:` under the deploy summary (`manifest.warnings` in the
deploy response and `warnings` in `shinyhub deploy --output json`), `shinyhub
apps set` prints a `warning:` line from the `X-ShinyHub-Warning` response
header, and the Configuration tab shows the note under the Keep warm field.
Pre-boot elastic workers with `[app.worker].warm_spares` instead.

By default a hibernated app restarts on demand: the first request after an idle
period waits for Python (or R) to start, and that user sees the "Loading..."
page. `min_warm_replicas` changes this: instead of stopping every replica when
the app goes idle, the platform keeps at least N replicas running. The first
user after an idle period gets an instant response because at least one warm
process is already listening.

### What it does

- **Idle floor.** The watcher keeps `min_warm_replicas` workers accepting
  connections and parks the rest without changing the configured replica count.
  If another operation holds the app lock, the watcher tries again on a later
  tick. Under the lock it rechecks the idle timeout and minimum before choosing
  between parking workers and hibernating the whole app. Workers without a
  running process or an available route do not count toward the minimum.
  An open WebSocket keeps the app active even if no new requests arrive.
  In a cluster, a router that has seen no requests still reports available
  workers. Its heartbeats alone do not keep an app awake or restart parked
  workers. During a rolling upgrade, older routers can still report those
  heartbeats as traffic until they too are upgraded.
  Before suspending or stopping a worker, ShinyHub records the drain so other
  routers can stop sending new sessions to it. If that write fails, the worker
  stays in service. Existing sessions have until the drain deadline to finish.
- **Raising the minimum.** If the pool is already parked, the watcher restores
  just enough workers to reach the new minimum without waiting for traffic.
  For example, raising the floor from one to two on an idle three-replica app
  leaves one replica parked. Evicting a frozen snapshot keeps the slot eligible
  for a cold start. When memory is tight, another frozen worker can still
  resume. The watcher retries any remaining shortfall on later ticks.
  Manually stopped replicas and apps put to sleep stay stopped.
- **Instant first response.** A user hitting a warm idle app skips the loading
  page entirely. Burst traffic re-expands the pool to full capacity (up to
  `replicas`) through the same admission logic as a running app; a single
  rejected request triggers burst expansion within one request cycle.
- **Unified scale-down floor.** Manual scale-down (`shinyhub apps set
  --replicas`) and autoscale both treat `min_warm_replicas` as a hard floor:
  neither path reduces the pool below it. When autoscale is enabled, the
  effective floor is the larger of `autoscale_min` and `min_warm_replicas`.
- **Reset interactions.** Deploying a new bundle or manually scaling up restores
  full capacity and boots any parked replicas. Setting `min_warm_replicas = 0`
  re-enables full hibernation (the platform reverts to stopping all replicas on
  idle). If the stored replica count is below the keep-warm floor, the platform
  self-clamps the floor to the replica count; the Configuration tab shows a
  warning when this condition is detected.
- **Server restart.** After process recovery, previously running multiplex apps
  whose processes did not survive restore their warm floor in the background,
  without waiting for a visitor. With autoscale enabled, the serving floor is
  the larger of its minimum and `min_warm_replicas`, clamped to `replicas`.
  Background restoration boots at most four replicas at once. Stopped, failed,
  and operator-slept apps retain their state; elastic pools remain demand driven.
  This works independently of frozen warm-wake snapshots. Traffic uses only
  endpoints that have passed readiness; a recovering route holds requests up
  to `lifecycle.wake_hold` (default 5 seconds), then serves a browser starting
  page or a retryable 503 for upgrades and other non-document requests.

### Observability

- `shinyhub apps list` and `apps show` report configured `replicas` beside live
  `replicas_running` and `workers_running`. `status` is observational;
  `desired_status` preserves lifecycle intent. An empty healthy elastic pool is
  `idle`, while a desired-running crashed replica is `crashed` or `degraded`.
- `idle` is a healthy status. `shinyhub deploy --wait`, `fleet apply` (which
  health-waits every deployed app for up to `--health-timeout` seconds, with
  or without `--wait-for-warm`), `apps open`, and the dashboard fleet-health
  summary all accept it: an elastic pool that has booted no worker yet is
  ready to serve the first request (under `multiplex` the same gates wait for
  `running`). Elastic workers that are booting, being frozen, or resuming
  report `starting`; a frozen warm spare is ready but not running, so a pool
  holding only frozen spares is `idle` too, and a spare that has not been
  frozen (no snapshot support) is a running worker.
  The CLI enforces these gates, so upgrade it together with the server: a
  v0.11.14 CLI accepts only `running` and times out on an idle elastic pool.
- `hibernated` and `suspended` are settled, not transient. `fleet apply
  --verify-health` accepts a parked app in one poll: without a
  `min_warm_replicas` floor, `hibernated` is the declared steady state after
  the idle timeout, and nothing in the gate wakes an app, so waiting for
  `running` there could only end in the timeout. The post-deploy wait is
  unchanged: a deploy restarts the app, so it keeps requiring `running` (or
  `idle` for an elastic pool).
- `effective_hibernate_timeout_minutes` resolves an inherited per-app timeout
  against the live server default, so runtime checks do not need to parse the
  deployment configuration.
- `warm_shrink` and `warm_expand` audit events are recorded whenever the
  watcher crosses the warm floor in either direction.
- Replicas that are stopped but parked (warm-floor slots) appear in
  `shinyhub apps show <slug>` so operators can see the pool state at a glance.
- The floor is established when a deployed app is started and is restored on
  server boot. If a desired warm replica crashes, its replica row exposes the
  last exit reason/code or signal and restart count; the app status becomes
  degraded/crashed rather than hibernated.

### High-availability note

In a multi-instance deployment the owning instance manages the shrink/expand
cycle; other instances converge to the same pool size through the shared replica
registry.

### Configuration

**Via manifest (`shinyhub.toml`):**

```toml
[app]
min_warm_replicas = 1
```

**Via CLI:**

```bash
shinyhub apps set <slug> --min-warm-replicas 1
```

**Via API:**

```bash
curl -X PATCH https://shinyhub.example.com/api/apps/<slug> \
  -H "Authorization: Token $SHINYHUB_TOKEN" \
  -H "Content-Type: application/json" \
  -d '{"min_warm_replicas": 1}'
```

## Autoscaling

Autoscale adjusts an app's replica count automatically from session saturation:
it scales toward a **target** average number of active sessions per replica (a
fraction of the per-replica cap) and biases up when the pool sheds 503s.
In one scan, the controller can add several replicas or drain and remove one.
Before adding replicas, the controller restores any parked workers.
Once they are running, it can still reach the target in that scan.
Each successful change starts the app's cooldown (`runtime.autoscale.cooldown`,
three minutes by default). A later scan can act again once the cooldown from
the last successful step expires. The database records the time so a restart
or failover preserves the remaining wait.

Before each step, the controller checks the app's replica count, session cap,
target, replica bounds and warm floor. If an operator changes any of these
while a step is waiting, the controller discards the queued work. The next
eligible scan uses the new settings and current load. Any steps already
completed keep their cooldown.

When adding a worker, ShinyHub records its identity before checking readiness.
Once the worker is ready, ShinyHub saves its running state, the new replica
count and tier placement together. If startup fails or the server restarts
before that step completes, ShinyHub stops the unfinished worker and keeps
the previous pool size. If it cannot confirm the stop, it keeps the worker
record and retries cleanup before reusing the slot.

When removing a worker, ShinyHub keeps the previous pool size until the
smaller count is saved. If the server restarts during this step, a surviving
worker can accept new sessions again. For a remote Docker worker, ShinyHub
checks the owning host before starting a replacement. If the host is
temporarily unreachable, the watcher retries the check.

In the audit log, **Desired replicas** (`to`) is the goal for the scan.
**Replicas after** (`replicas_after`) is the configured count after the
autoscaler's last successful step. For example, a scan that starts with
five replicas and aims for one records four after draining one replica.
Restoring parked workers can increase serving capacity without changing
the configured count. Older events may lack `replicas_after`.

Autoscale is **opt-in at two levels**, and both must be true for it to run:

1. **Globally**, via `runtime.autoscale.enabled: true` in `shinyhub.yaml`. Off,
   and no app is autoscaled regardless of its per-app setting.
2. **Per app**, via the policy below. Off (the default), and the app keeps a
   fixed replica count.

### Declaring the policy (travels with the bundle)

Put the policy in `shinyhub.toml [app]` so it is committed with the app and
**reconciled on every deploy**. It then survives hosts rebuilt from config (CDK,
GitOps) instead of having to be re-applied by hand after each deploy:

```toml
[app]
replicas = 1                                # starting count; autoscale takes over from here
autoscale = { enabled = true, min_replicas = 1, max_replicas = 8, target = 0.8 }
```

- `enabled` turns the policy on (still gated on the global flag above).
- `min_replicas` / `max_replicas` are the bounds the controller stays within.
  When enabled they must be `>= 1` with `min <= max`, and `max_replicas` may not
  exceed the runtime steady-state `max_replicas` ceiling. The effective floor is
  the larger of `min_replicas` and `min_warm_replicas`. A
  [scheduled serving-data roll](schedules.md#activating-refreshed-data-in-serving-replicas)
  may temporarily admit one memory-checked surge replica above these
  steady-state bounds.
- `target` is the target average active sessions per replica as a fraction
  `(0,1]` of the per-replica cap. `0.8` with a cap of `10` aims for ~8 sessions
  per replica before adding one. `0` inherits the runtime-wide default target.

The block is atomic: declaring it writes the whole policy; omitting it leaves
whatever was set imperatively untouched. A failed deploy reverts it to the
pre-deploy policy.

### Setting it imperatively

The same policy can be set without a redeploy:

```bash
shinyhub apps set <slug> --autoscale \
  --autoscale-min 1 --autoscale-max 8 --autoscale-target 0.8
```

or in the Configuration tab. A policy set this way is **lost when the host is
rebuilt from config**, so prefer the declarative form for reproducible fleets.

## Interaction with other features

### Worker isolation

While horizontal scaling adds more replica processes to spread load,
**worker isolation** controls how many clients share each individual worker
process. The two dimensions are complementary: scale replicas for throughput,
and tighten the isolation dial to prevent one heavy session from stalling
others in the same process.

See [docs/isolation.md](isolation.md) for the full operator guide covering
`multiplex`, `grouped`, and `per_session` modes, the config surface, and
warm-spare behavior.

### Output caching

A cross-session output cache (see
[recipes/output-caching.md](recipes/output-caching.md)) makes more
sessions fit under the same replica count. Measured on a CPU-bound
app with a small input domain, adding `@functools.cache` to a
module-scope helper restored throughput to 93 % of the driver
ceiling at 30-session offered load (up from 77 % uncached) and
dropped p50 from ~100 ms to ~3 ms. Cheap to try, big win when it
hits.

### Resource limits (`memory_limit_mb`, `cpu_quota_percent`)

`memory_limit_mb` and `cpu_quota_percent` are enforced **per replica**
in BOTH native and docker mode. If you set `replicas: 3` and
`memory_limit_mb: 512`, each of the three processes is allowed 512 MiB,
for 1.5 GiB total on the host. Size the host accordingly.
`cpu_quota_percent` is a percent of one core (100 = 1 core, 150 = 1.5
cores); a replica that exceeds `memory_limit_mb` is OOM-killed by the
kernel and surfaces through the crash path with a reason naming the limit.

Both can be set per app in `shinyhub.toml [app]` (travels with the bundle,
reconciled on deploy), via `shinyhub apps set --memory-limit-mb N
--cpu-quota-percent M`, or in the Configuration tab. Scheduled jobs inherit
the same per-replica ceiling.

Native enforcement uses cgroup v2 (`memory.max` / `cpu.max` / `pids.max`) and is
**best-effort**: it requires the relevant controller to be delegated to the
service (systemd `Delegate=cpu memory pids`). Without delegation the limit is not
enforced (the app runs uncapped) and a warning is logged; the Configuration
tab shows whether enforcement is active. Each controller is independent: CPU
enforcement needs `Delegate=cpu`, memory works with `Delegate=memory` alone, and
the fork-bomb cap needs `Delegate=pids`.

The kernel enforces `memory.max` against cgroup memory, not PSS. ShinyHub's
elastic-worker admission floor likewise uses host `MemAvailable`, not summed
per-replica PSS. This is intentional: PSS is an attribution metric whose value
changes as sharers enter and leave; it is useful for capacity analysis but not
a stable safety boundary.

### Native mode under systemd requires `Delegate=`

When ShinyHub runs natively (`runtime.mode: native`) under a systemd unit with a
non-root `User=`, the unit **must** set `Delegate=cpu memory pids` (or
`Delegate=yes`). This is what makes systemd hand the service its own writable
cgroup v2 subtree. Three native features build on that subtree:

- **Per-app resource limits** (`memory_limit_mb` / `cpu_quota_percent`), above.
- **The per-replica `pids.max` cap** (1024 processes/threads), which stops a fork
  bomb in one app from exhausting the host PID table and taking ShinyHub and
  every co-located tenant down with it. This one is silent in the common case:
  a unit that delegates only `cpu memory` enforces both visible limits, so the
  missing cap surfaces only as a `pids.max not applied` warning in the log.
- **[Warm wake](configuration.md#warm-wake)** (freeze + memory reclaim instead of a
  cold stop), when `runtime.snapshot.enabled` is on. It also needs free swap.

Without `Delegate=`, the service's cgroup directory stays root-owned, so the
non-root service user cannot create the child cgroups ShinyHub needs. On the
first app start you will see:

```
WARN native: cgroup base unavailable; warm-wake and resource limits disabled
     err: mkdir /sys/fs/cgroup/system.slice/shinyhub.service/_supervisor: permission denied; add "Delegate=cpu memory pids" ...
```

ShinyHub then **degrades gracefully**: apps still start and serve traffic
normally (single-process, uncapped, hibernating via a cold stop instead of a
warm freeze). Only warm-wake and per-app limits are off. The shipped unit
[`deploy/systemd/shinyhub.service`](https://github.com/rvben/shinyhub/blob/main/deploy/systemd/shinyhub.service) already
includes the `Delegate=` line; if you hand-write or template your own unit, copy
it across. After editing the unit run `systemctl daemon-reload` and restart the
service.

### Hibernation

Hibernated apps restart on demand. The replica count and cap apply
once the pool is warm; during the first request burst after
hibernation, the first user waits for Python to start, and
subsequent users either share that warm-up (sticky cookie) or get
queued/shed by the same rules. Hibernation timeout interacts with
replica count: with more replicas, there's more warm-up cost on
wake, but each replica handles its share of the post-wake burst.
[Warm wake](configuration.md#warm-wake) avoids that start by freezing a sleeping
app instead of stopping it.

### Docker runtime

Replicas and cap work identically under `runtime.mode: docker`;
each replica is its own container. Container memory/CPU limits
from `memory_limit_mb` and `cpu_quota_percent` apply per container,
and are always enforced (no cgroup-delegation caveat as in native mode).

## Runtime-level defaults

Server-wide defaults in `shinyhub.yaml`:

```yaml
runtime:
  default_replicas: 1                       # applied to apps created without an override
  max_replicas: 32                          # admin-enforced steady-state replica bound
  max_concurrent_builds: 2                  # dependency builds running at once on this host
  default_max_sessions_per_replica: 10      # fallback when an app has cap=0
```

`runtime.max_replicas` limits configured and autoscaled steady-state replicas.
A [scheduled serving-data roll](schedules.md#activating-refreshed-data-in-serving-replicas)
may temporarily admit one additional, memory-checked surge replica; it never
changes the configured replica count.

`runtime.max_concurrent_builds` bounds how many dependency builds (`uv sync`,
`renv::restore`) run at once, so a `fleet apply` of many apps cannot start one
resolver per app and starve the apps already serving. Deploys past the bound
wait for a slot in arrival order and report the wait as its own `build_queue`
phase in their progress stream: `Waiting for a build slot (N of M running, K
queued)`, a heartbeat while queued, and `Build slot acquired after Xs` when
the build gets through. The build timeout starts only once the slot is held,
so queueing never fails a build. The default is half
the cores the process may use, between 1 and 2 (a container CPU quota counts
as its cores). `0` removes the cap.

Corresponding env vars: `SHINYHUB_RUNTIME_DEFAULT_REPLICAS`,
`SHINYHUB_RUNTIME_MAX_REPLICAS`, `SHINYHUB_RUNTIME_MAX_CONCURRENT_BUILDS`,
`SHINYHUB_RUNTIME_DEFAULT_MAX_SESSIONS_PER_REPLICA`.

Raising `default_max_sessions_per_replica` at the fleet level affects
every app that kept the default. Prefer per-app overrides unless
you've measured every app in your fleet and they all tolerate a
higher cap.

## What 503s look like to users

The proxy sheds with:

```
HTTP/1.1 503 Service Unavailable
Retry-After: 5
Content-Type: text/plain; charset=utf-8

Service temporarily at capacity, please retry.
```

Browsers that respect `Retry-After` (Chromium, Firefox) will back
off before reloading; users see a brief loading spinner and then
get in. A sustained red badge on every replica's Overview card is
the signal that 503s are happening in anger - either raise
`replicas` or investigate why sessions are lingering (a leaking
session, a chatty per-session WebSocket, etc.).

## Troubleshooting

**"I set replicas=3 but only one is running."** Wait for the
watcher - new replicas come up sequentially. Check the Replicas
card; each should transition `starting` → `running` within a few
seconds. If a replica sticks in `starting`, check its log via the
Logs tab for an import-time error.

**"Sessions stay on one replica even though I have 3."** Sticky
cookies route returning sessions back to their original replica.
This is correct for user session continuity. New sessions (no
cookie) round-robin across all replicas in least-loaded order. To
force redistribution, clear cookies (or restart the app, which
invalidates all stickies).

**"p99 is high but I don't see 503s."** The cap isn't saturated.
Your bottleneck is the compute inside each admitted session. Either
scale replicas (if CPU-bound) or add output caching (if work is
repeatable across sessions).
