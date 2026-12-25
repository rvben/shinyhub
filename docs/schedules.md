---
description: "Run cron-style jobs against an app's bundle as short-lived processes in the same runtime, with the output of every run captured."
---

# Scheduled Jobs

ShinyHub can run cron-style jobs against an app's bundle. Each run is a
short-lived process spawned in the same runtime (native or Docker), with the
same env vars (incl. encrypted secrets), the same `app-data` directory, and
the same resource limits as the serving app - but **independent of whether
the app is running, hibernated, or degraded**.

Scheduled runs do **not** wake a hibernated app. The run produces output to
disk; the app reads it next time it serves traffic.

## Running a schedule locally

`shinyhub schedule run --local NAME [dir]` executes a schedule from the local
`shinyhub.toml`, using the same workspace, dependencies, environment, and data
directory as `shinyhub dev`. No server or login is needed. Replace `NAME` with
`--all-schedules` to run every enabled schedule. Use `--app` and `-f`
for fleet selection. `shinyhub dev --seed` explicitly runs enabled deploy-trigger
schedules before the initial app start. Use `--seed=missing` to reuse successful
local initialization; fleet `[dev]` defaults also apply to local jobs. See [local data producers](local-development.md#local-data-producers)
for execution, locking, and refresh behavior.

## Defining a schedule

Via the UI: **Settings ⚙ → Schedules → + Add schedule**.

Via the CLI:

```bash
shinyhub schedule add fetch \
    --name daily-fetch \
    --cron "0 6 * * *" \
    --cmd "uv run --with-requirements requirements.txt python helpers/fetch.py" \
    --timezone "Europe/Amsterdam" \
    --timeout 600 \
    --overlap skip \
    --missed run_once
```

> **Running Python on the native runtime:** the command runs inside the bundle
> dir using the app's runtime. On the native runtime a Python app's interpreter
> and dependencies are managed by `uv`, so run scripts through
> `uv run --with-requirements requirements.txt python <script>` (the same way
> the app itself is launched). A bare `python <script>` can fail with
> `executable file not found` because `python` is not on `PATH`. The Docker
> runtime runs the command inside the app image, where `python` is present.
>
> On the native runtime a `uv run` command gets its environment built before
> the command starts. ShinyHub first runs the same `uv run` options with the
> server's `true` in place of the command and `--offline`, so an environment
> uv already cached (by the deploy's build, the deploy's producer check, or an
> earlier run) needs no package index. When the bundle's own uv cache lacks it,
> ShinyHub adds the packages from the app's [build
> cache](isolation.md#build-cache) and tries again. Only when that fails too does the
> setup go through the index, and the log says so; the offline setup then runs
> again to confirm the cache now serves it. The command runs with `--offline`
> once an offline setup has succeeded. When the cache still cannot serve the
> environment offline (a uv config that disables the cache, say), the command
> runs as declared, and the log says so. An environment that cannot be built
> fails the run with uv's diagnostic before the command starts, so the run
> wrote nothing and is not treated as a possible partial data write. Code that
> itself calls uv or pip still uses the network as usual. A command uv does
> not launch, or a `uv run` the setup cannot reproduce exactly (see below),
> runs as declared. So does one that needs the network at every launch: it
> disables uv's cache (`--no-cache` or `UV_NO_CACHE`), asks uv to refresh,
> upgrade or reinstall, or reads `--with-requirements` from a URL. Only the
> command line counts for that: `upgrade = true` or `reinstall = true` in a uv
> config is not read, so such a command runs offline from the cache, and one
> that must upgrade at every run says `--upgrade` on the command. ShinyHub
> does not retry a failed setup; the next scheduled run tries again.

### Removing or renaming manifest schedules

Schedules declared in `shinyhub.toml` are owned by the bundle. A successful
full deployment retires any previously bundle-owned name that is no longer
present, including when the last schedule or the entire manifest is removed.
Renaming a schedule creates the new name and retires the old one. Retirement
happens as part of deployment configuration, before the new serving generation
is published; an omitted producer never runs against the new bundle.

Retired schedules are disabled and keep their IDs, runs, logs, and producer
history. The schedule API reports `managed_by: "bundle"` and `retired: true`;
`schedule ls` labels them `retired`. They cannot be enabled, edited, or manually
run until the same name is declared again in the manifest. Redeclaring it
revives its existing ID and history. Explicit deletion still removes history.
A retired schedule keeps its name, so `schedule add` with that name fails, also
with `--if-not-exists`: declare it again, or delete it first.
Failed deployment recovery and rollback restore the saved declaration state.

Schedules created through the API or CLI have `managed_by: "manual"` and are
preserved when omitted from a bundle. Declaring the same name in a manifest
transfers ownership to that bundle. A `sparse = true` environment overlay
preserves omitted schedule policy. During an upgrade, existing rows are adopted
only when the currently serving manifest establishes ownership; older orphaned
names with no such evidence remain manual and need explicit operator review.

`fleet plan` previews retirements, and `fleet apply` reconciles them even when
the source digest already matches. Retirement is refused while a run is active,
an activation is unsettled, or a producer write remains uncertain. Resolve that
work before retrying. The server advertises `schedule_reconciliation` for this
behavior. Older servers retain their previous behavior; CLI verification still
reports undeclared enabled schedules when ownership metadata is unavailable.

A bundle-owned schedule can still be edited on the server (dashboard, API or
`shinyhub schedule`), for example to disable it during an incident. Such an
edit lasts until the next deployment, which stores the declaration again. While
the deployed source is unchanged, `fleet plan` lists each edited schedule and
the manifest keys that differ as a warning, for example
`schedule "nightly" was edited on the server (cron, disabled)`. The warning does
not change the plan: `fleet apply` leaves the edit in place until the source
changes. To keep an edit, make it in `shinyhub.toml`. The server advertises
`schedule_edit_report` for this; against an older server the plan carries no
such warning.

Fields:

| Field | Meaning |
|---|---|
| `cron` | 5-field standard cron expression. The `timezone` field controls which timezone the expression fires in. Do not embed `TZ=` or `CRON_TZ=` prefixes directly in the expression. |
| `timezone` | Optional IANA timezone for this schedule (e.g. `Europe/Amsterdam`, `America/New_York`). When absent or empty the schedule inherits the server default (`scheduler.timezone` config, default UTC). See "Timezone resolution" below. |
| `cmd` | Command to run inside the bundle dir. Shell-quoted; use `--cmd-json` for exact control. For a Python app on the native runtime, prefix with `uv run` (see the note above). |
| `timeout` | Seconds before SIGTERM; SIGKILL after a 10-second grace. |
| `overlap` | `skip` (default) drops new ticks while one is in flight; `queue` holds at most one extra; `concurrent` allows overlap. |
| `missed` | `skip` (default) ignores ticks missed during downtime; `run_once` dispatches one catch-up at startup when a boundary has passed since the last successful run started, whether the server was down or the run at that boundary did not succeed. It is recorded with `trigger: "missed"` (see "Run provenance" below). A schedule that has never succeeded gets no catch-up. |
| `deploy_trigger` | `never` (default), `first_deploy`, or `bundle_change`. The last mode requires the authoritative last writer to match the current bundle digest and canonical command. CLI flag: `--deploy-trigger`. |
| `inputs` | Optional manifest-only list of bundle-relative file globs for `bundle_change`, e.g. `["helpers/**", "queries/**", "uv.lock"]`. Unset or empty retains whole-bundle invalidation. |
| `on_success` | `none` (default) leaves serving processes unchanged. `roll` durably and gracefully replaces this app's replicas after a successful run so module-scope data is re-imported. |
| `min_roll_interval` | Optional damper such as `1h`. Successful runs still advance job history and the target data generation, but queued activation is coalesced and cannot run before this interval after the last completed successful roll. CLI flag: `--min-roll-interval`. |
| `roll_fallback` | Behavior when the temporary surge cannot be admitted: `defer` (default) keeps serving the old generation and retries, while `restart` stops the old pool first and accepts an availability gap to activate fresh data. CLI flag: `--roll-fallback`. |
| `max_defer_age` | Optional capacity-deferral deadline such as `6h`. At expiry the activation fails visibly instead of retrying forever. `0` (default) retries indefinitely with backoff capped at 15 minutes; repeated capacity deferrals emit warning logs and never authorize downtime. CLI flag: `--max-defer-age`. |
| `on_failure` | What a failed cron or manual run of a data-publishing schedule means for the app. `quarantine` (default) stops the app until a run succeeds. `keep_serving` leaves the app serving the data of the last successful run, and lets it start while such a run is still writing. Requires `deploy_trigger != "never"` or `on_success = "roll"`. See [Keeping the app up when a refresh fails](#keeping-the-app-up-when-a-refresh-fails). CLI flag: `--on-failure`. |

> **Breaking upgrade:** `run_on_register` has been removed. Replace it with
> `deploy_trigger = "bundle_change"` for a cache producer, or
> `deploy_trigger = "first_deploy"` only for a genuine lifetime bootstrap. The
> old manifest-only flag was not persisted, so schedules already in an upgraded
> database default to `never` until their policy is explicitly reapplied.
> The v0.13 CLI requires the server capability
> `schedule_deploy_convergence` before adding a non-`never` policy or updating
> any `deploy_trigger` value; against an older server it fails before changing
> the schedule instead of sending a field that server would ignore.

> **Producer runtime:** schedules that declare producer semantics
> (`deploy_trigger != "never"` or `on_success = "roll"`) require every tier the
> app's processes run on to be a **local native tier**. A producer publishes
> behind two physical locks that only processes inheriting the server's file
> descriptors can honour: the exclusive candidate-producer fence held while the
> new data is written, and the consumer-lifetime lock every native worker holds
> for as long as it runs. Docker, remote-worker, Fargate, and ECS launches have
> a request-accepted-before-handle-persisted window that cannot be fenced after
> a control-plane failure, so those tiers are rejected at write time and
> revalidated when the server starts and when a producer runs, including apps
> whose placement inherits a changed default tier. The rejection names the
> tier and its runtime.

> Worker isolation is not part of that rule. Native `grouped` and
> `per_session` workers record their identity before they execute and inherit
> the same locks, so an elastic pool can host a deploy-triggered producer. A
> deploy that runs a producer is always stop-first, which recycles every
> worker of the pool onto the published data at once. Automatic serving-data
> activation (`on_success = "roll"`) supports multiplex and grouped workers.

> An app that ran elastic workers under a ShinyHub version without durable
> worker identities carries an orphan-risk marker, because such a worker could
> have outlived the server's knowledge of it. The server discharges the marker
> by itself once the app's consumer-lifetime lock is observed free, which
> proves that no such worker survives on the host: at startup after recovery,
> and under the app operation lock before it validates a schedule write, a
> topology change, or a deploy. Until then producer schedules are refused with
> a message naming the lock; stopping the app once, or rebooting the host, is
> enough.

> **Unclean 0.12.x upgrade:** upgrade only after scheduled runs have drained.
> If migration finds a run that was still `running`, startup fails closed because
> the old process has no durable PID and did not inherit the new publication
> flock. Stop every old server, reboot the host (or otherwise verify every
> listed legacy job descendant is gone), then run
> `shinyhub resolve-legacy-schedule-writers
> --acknowledge-processes-stopped`. The offline command lists the exact affected
> apps, schedules, and runs, then atomically records conservative producer
> uncertainty before clearing the startup fence. Do not edit the marker table
> directly. The migration also installs a database admission guard so a live
> old server cannot launch another unfenced job during a rolling handoff.

If any designated writer fails or is interrupted after it may have touched app
data, the app is compatibility-quarantined and fresh consumer starts fail
closed. `schedule ls` and fleet schedule status expose
`producer_repair_required`; `apps show` exposes both
`compatibility_quarantined` and `producer_repair_required`. Repair requires a
successful rerun of every flagged producer (including an `on_success = "roll"`
writer whose `deploy_trigger` is `never`) or a deployment that supplies and
successfully runs a replacement producer policy. Merely deploying unrelated
code or rolling back does not erase an uncertain physical write.

Every surface that reports the quarantine also says how to end it. The
dashboard lists the app under **Data refresh failed**, names the schedule and
links to its Schedules tab, where **Run now** repairs it. `apps show` prints
the `shinyhub schedule run <slug> <schedule> --follow` command for each flagged
producer, and a refused start, restart or scale-up carries the same command in
its error.

When the failed run was a cron or manual run under the default policy, those
surfaces add that `on_failure = "keep_serving"` would have kept the app
serving (see the next section), and the API names the schedules in
`producer_repair_avoidable_schedules` on the app and
`producer_repair_avoidable` on each schedule. They stay silent when a
deployment run failed at any point since the schedule last succeeded, because
that run quarantines under either policy, when the schedule no longer
publishes data, and for a quarantine recorded before the server tracked which
kind of run caused it. In that last case `producer_repair_avoidable` is
`null`, not `false`: the answer is unknown.

### Keeping the app up when a refresh fails

Quarantine is the default because ShinyHub cannot see how a job writes. A job
that edits its output in place and then fails can leave half-written data, and
serving that is worse than serving nothing. A job that builds its output in a
temporary location and renames it into place as its last step has no such
state: when it fails, the previous data is still complete.

Declare that with `on_failure = "keep_serving"`:

```toml
[[schedule]]
name = "refresh"
cron = "0 5 * * *"
cmd = "uv run python helpers/refresh.py"
deploy_trigger = "bundle_change"
on_failure = "keep_serving"
```

```bash
shinyhub schedule update reports refresh --on-failure keep_serving
```

With this policy, a cron or manual run that fails, times out, is interrupted
or is cancelled records its status and nothing else: no repair is required,
the app keeps its lifecycle status and its running consumers, and visitors
keep the data of the last successful run. The failure stays visible:

- `schedule ls` and `schedule status` show `previous` in the `DATA` column,
  and the dashboard labels the schedule **Serving previous data**. Their JSON
  carries `data_refresh` per schedule: `ok` or `failed` for the latest
  finished run that could publish data, empty when there is none.
- `apps show` prints `Data refresh failed: <schedule>` with the command that
  retries it; the JSON carries the names in `data_refresh_failed_schedules`.
- The availability endpoint reports `"data_refresh":"failed"` while still
  answering `available:true` (see [configuration](configuration.md)).
- The run itself is `failed` in the run history, with its log, and the
  schedule goes `stale` once it has missed its cron interval.

The app can also start during such a run, including a `missed` catch-up run. A
visitor who opens a hibernated app while the job is running gets the app instead
of waiting for the job to end. It loads the data that is in place at that moment:
the previous data, or the new data once the job has moved it into place. The same
holds for a crashed replica that restarts and for workers started on demand. With
`on_success = "roll"`, the roll after a successful run includes those consumers.
The app still waits for the run when:

- a deployment started the run;
- the run belongs to another bundle than the one being served;
- the schedule has not completed a successful run before, so there is no earlier
  data to start on;
- the app is waiting for a repair, or another data refresh is running that does
  hold starts back.

Deploys, restarts and adding replicas never start consumers during the run: they
wait for it or are refused until it has ended. Settings saved while the app
sleeps apply when it next starts, also when that is during a run. If a deploy
fails and a run starts before the previous version is back, that version does
return during the run, because it is the one the data belongs to.

An app that starts during a run reads its data while the job may be replacing it.
If it reads several files, let it look up the published location once, such as
the target of a `current` link, and open every file there. Otherwise it can
combine files from two publications. With `on_success = "roll"`, the roll after a
successful run replaces that worker. With `on_success = "none"`, the worker
keeps what it read until it restarts.

The policy is a statement about how the job publishes, and ShinyHub does not
verify it. Choose it only for a job that replaces its output atomically. It is
limited in three ways:

- **Deployment runs always quarantine.** A run started by a deployment
  (`deploy_trigger`) builds data for new code. If it fails, the earlier data
  belongs to the earlier bundle and proves nothing about the new one, so the
  deploy fails closed whatever the policy says.
- **It does not clear an existing repair.** If the app is already waiting for
  a repair run from this schedule, a `keep_serving` failure leaves that in
  place. Only a successful run clears it.
- **It applies to runs started after the change.** A run snapshots the policy
  when it starts; `schedule runs` shows it as `on_failure`.

A deploy, `plan` and `fleet plan` print a note for each data-publishing
schedule whose manifest entry leaves `on_failure` out, so the default is a
choice rather than a surprise on the first failed run. Declaring either value
answers it: `on_failure = "quarantine"` confirms the default.

The policy is only accepted on a schedule that publishes data
(`deploy_trigger != "never"` or `on_success = "roll"`). A later edit that
makes the schedule stop publishing resets it to `quarantine`. The CLI requires
the server capability `schedule_on_failure` before sending `--on-failure`;
against an older server it fails before changing the schedule instead of
sending a field that server would ignore.

A producer waiting for consumer startup or an earlier process to release a
publication lock can still be canceled. Operator cancellation records
`cancelled`; ownership retirement records `interrupted`, including deployment
producers waiting for old consumers to exit. Cancellation before execution does
not create write uncertainty. After the job's command has succeeded there is
nothing left to cancel: the run waits for consumers that are still starting, and
then succeeds, unless a forced server shutdown interrupts that wait. Once a producer may have written data, the
quarantine and repair rules above still apply.

Quarantine also applies while a designated producer is still writing, and after
an interrupted or failed deployment crossed its producer barrier. A later
successful corrective deploy repairs the deployment barrier; schedule write
uncertainty is tracked independently for each producer. One successful deploy
therefore does not promise to clear every cause. During a healthy producer run,
existing sessions can keep serving while new consumer starts are blocked, unless
the run [lets the app start](#keeping-the-app-up-when-a-refresh-fails). A
visitor who opens a sleeping app while starts are blocked gets a page that says
it is waiting for a data refresh. The page keeps asking for as long as
the run takes, and its first request after the run starts the app. A start that
then takes longer than 60 seconds ends on a page with a retry button. If a
failed write moves the app to `failed`, new HTTP requests and WebSocket upgrades
receive 503 and `.shinyhub/ready` reports false, even if a consumer survives
cleanup. Starting a corrective deployment retains this fence until repair
succeeds. `apps list` marks the app as
quarantined while preserving its serving status. `apps show` names producers
requiring repair, including disabled schedules, and running data producers;
`plan` warns about quarantine and names the required producer reruns.

Manifest schedule reconciliation retains schedules omitted from `shinyhub.toml`.
If a retained producer forces a stop-first deploy while a session is connected,
the refusal names it, says it
is absent from the manifest, and provides `shinyhub schedule rm APP SCHEDULE`.
Remove it explicitly when it is no longer intended to run.

For legacy-upgrade uncertainty, the original schedule may have
`deploy_trigger = "never"` and `on_success = "none"`. Run it explicitly with
`shinyhub schedule run APP SCHEDULE --follow`: while
`producer_repair_required` is set, that exact manual execution is promoted to a
fenced publisher regardless of its declaration, and only a successful exit
clears the uncertainty. This also works while the schedule is disabled.

**Timezone PATCH tri-state:** The `timezone` key in a PATCH request has three distinct meanings:

| Value | Effect |
|---|---|
| key absent | timezone is left unchanged |
| `"timezone": null` | timezone cleared; schedule inherits server default |
| `"timezone": ""` | timezone cleared; schedule inherits server default |
| `"timezone": "America/New_York"` | timezone set to that IANA zone (validated) |

## Timezone resolution

ShinyHub evaluates cron expressions in the schedule's **effective timezone**, determined by this resolution chain (first match wins):

1. The schedule's own `timezone` field (non-empty IANA name).
2. The server-level `scheduler.timezone` config key (or `SHINYHUB_SCHEDULER_TIMEZONE` env var).
3. UTC (always the final fallback - the server never reads the host's `TZ`/`time.Local`).

The effective timezone is shown in the UI and API responses as `effective_timezone`. When it comes from the server default, `timezone_inherited` is `true`.

**DST behaviour** (matches robfig/cron semantics):

- **Spring-forward gap** (e.g. Europe/Amsterdam 2:00 → 3:00): a cron expression that targets a non-existent local time (e.g. `30 2 * * *` on the clock-change Sunday) fires zero times that day - the non-existent local time is skipped. The next fire is the matching time the following day.
- **Fall-back overlap** (e.g. 3:00 → 2:00): a cron expression targeting a repeated local wall-clock time fires **twice** on the fall-back day, once per UTC instant. For example, `30 2 * * *` in Europe/Amsterdam fires at 00:30 UTC (02:30 CEST, before the clock change) and again at 01:30 UTC (02:30 CET, after the clock change).

Configure the server default in `shinyhub.yaml`:

```yaml
scheduler:
  timezone: "Europe/Amsterdam"   # default UTC when absent
```

Or via environment variable:

```bash
SHINYHUB_SCHEDULER_TIMEZONE=Europe/Amsterdam
```

An invalid IANA zone in either location is a fatal configuration error at startup.

In a `shinyhub.toml` manifest:

```toml
[[schedule]]
name = "daily-fetch"
cron = "0 6 * * *"
timezone = "Europe/Amsterdam"
cmd = "uv run --with-requirements requirements.txt python helpers/fetch.py"
timeout_seconds = 600
overlap = "skip"
missed = "run_once"
on_success = "roll"
min_roll_interval = "1h"
roll_fallback = "restart"
max_defer_age = "6h"
```

## Activating refreshed data in serving replicas

Writing a new file does not reload a process that read it at import time. Set
`on_success = "roll"` when a successful schedule run must also make that data
visible to new sessions without app-side reload code:

```toml
[[schedule]]
name = "refresh-pend-data"
cron = "*/15 * * * *"
cmd = "uv run python helpers/fetch_data.py --only pend_data"
on_success = "roll"
min_roll_interval = "1h"
roll_fallback = "restart"
max_defer_age = "6h"
```

The schedule run and serving-data activation are deliberately separate
outcomes. A successful command commits its run and activation request in one
database transaction. The activation then starts one fresh surge replica,
waits for its health check, drains and replaces canonical slots one at a time,
invalidates suspended snapshots, and removes the surge. Existing sessions are
allowed to drain; once activation succeeds, every routable or resumable replica
belongs to the run's target generation.

For grouped apps, activation starts a readiness-tested worker under a unique
serving generation of the same prepared bundle. New clients use that generation;
existing clients and WebSockets retain their old worker until it drains or
`server.drain_timeout` expires. Dependency preparation and hooks are not rerun.
`defer` keeps serving when parallel memory cannot be admitted; `restart` explicitly
accepts a stop-first availability gap. The interval and deferral limits still apply.

`shinyhub apps restart <slug> --roll --wait` requests the same durable activation
without requiring a schedule run. It replaces workers even when their data is
already current, and `--wait` follows the exact activation ID. Without `--wait`
the command reports acceptance; completion can be inspected at
`GET /api/apps/{slug}/activations/{id}`. The CLI verifies the `rolling_restart`
server capability before requesting any restart. Unsupported isolation and
unprepared bundles are refused. Environment values saved earlier are read by
the replacement workers.

Rolling restart acceptance does not wait for an existing roll or a previous
generation's drain. Repeated requests for the same target share an unstarted
manual activation; a request made after execution starts queues another
activation, so it cannot silently join workers booting older environment
values. Each app has at most one unstarted manual request. Replacement remains
serialized with app lifecycle operations, and
waiting for a drain does not consume the rollout retry budget. If the serving
bundle changes before execution, the activation reports `superseded`; stopping
the app before execution reports `not_needed` and leaves it stopped.
`--wait` follows completion including worker retirement, rather than only
candidate readiness. For long drains, set `--wait-timeout` to cover the previous
drain plus replacement and retirement; the default is five minutes. A CLI wait
timeout does not cancel the accepted activation.

Important behavior:

- Only `succeeded` runs activate. Failed, timed-out, cancelled, interrupted, or
  overlap-skipped runs leave serving processes unchanged.
- The configured replica count and `runtime.max_replicas` are steady-state
  limits. A roll admits exactly one temporary, memory- and CPU-checked surge
  (`max_surge = 1`) above that count. If safe headroom cannot be proved,
  `roll_fallback = "defer"` records `deferred_capacity` and retries without
  dropping the warm floor; `roll_fallback = "restart"` instead stops the old
  pool before starting the target generation.
- During every cold boot ShinyHub samples full process-group RSS from runtime
  start through the successful readiness boundary and persists that startup
  high-water mark on the replica. Surge admission uses a configured memory
  limit when one exists; otherwise it uses the larger of the persisted startup
  peak and current live RSS, then retains a 25% + 64 MiB safety margin. Failed
  startups do not replace the stored peak, and status-only lifecycle changes do
  not erase it. The replica API/metrics field is `startup_peak_rss_bytes`, and
  capacity errors and feasibility advisories identify the estimate source.
- CPU admission accounts for configured worker requests across all local live
  generations, keeps the configured CPU reserve, then checks current pressure.
  The per-app surge ceiling includes retained old generations. CPU saturation
  and unknown measurements defer the roll just like a memory shortage. See [capacity during live updates](deployment-plan.md#capacity-during-live-updates).
- Capacity deferrals back off at 1, 2, 4, 8, then 15-minute intervals. The
  persisted `capacity_deferrals` count is separate from rollout `attempts`.
  Starting with the second capacity deferral, warning logs include the count,
  elapsed defer age, deadline policy, retry delay, and operator guidance. With
  the default `max_defer_age = "0"`, retries continue indefinitely while old
  data keeps serving. For alerting, use
  `shinyhub_schedule_activation_capacity_deferred_age_seconds` above your freshness threshold
  (see [schedule metrics](metrics.md)).
  With `max_defer_age` set, the deadline starts at the first capacity defer,
  the next check is clamped to it, and the activation then fails with an
  explicit expiry reason. New producer successes that supersede queued rolls
  inherit the earliest capacity-deferred timestamp and largest deferral count,
  including a deferral recorded after the newer run enqueues. The newer run's
  snapshotted deadline policy applies to that existing window, so a shorter
  deadline can expire on the next capacity check. A terminal scheduled outcome
  other than supersession clears inherited windows on its queued successors;
  manual restarts do not reset schedule deadlines. Cancellation or expiry ends that request,
  and future independent requests get a fresh window. Historical rows retain
  their counts. No deadline automatically authorizes downtime.
- Activations are globally serialized in the first release, so schedules that
  complete together do not start simultaneous cold imports on one host.
- A newer queued success supersedes older queued work for the same app while
  preserving the earliest eligible time. Work already repairing after a
  destructive boundary cannot be superseded.
- The app's replica topology and lifecycle settings are fenced while an
  activation is running or repairing. Scale, restart, deploy, rollback, stop,
  and delete requests return a conflict rather than erasing recovery identity.
- Disabling `on_success` affects future runs only. The UI continues to show a
  durable activation already pending, running, or repairing, and the schedule
  cannot be deleted until that work becomes terminal.
- `shinyhub schedule cancel <app> <schedule>` clears the newest queued or
  capacity/interval-deferred activation without disabling the schedule.
  Cancellation is refused once an activation is running or repairing because
  it may already own live runtime state. A successful cancellation is retained
  as the terminal `cancelled` activation state; it is not reported as a failure.
- Schedule create/update responses, deploy results, the dashboard, and
  `shinyhub doctor --remote --slug <app>` surface a roll-feasibility advisory
  when memory or CPU headroom cannot admit a surge worker.
  This is a warning rather than a rejection because host capacity can change
  before the next run; the text names whether the configured outcome is a
  capacity defer or an in-place restart availability gap.
- A successful schedule can roll its own app onto refreshed data when the app
  uses `multiplex` or `grouped` workers on the local native runtime.
  Per-session workers, container or remote runtimes, cross-app consumers, and
  in-process `signal` hooks are outside the supported scope. For hub upgrades,
  see [session-preserving reloads](zero-downtime-upgrades.md).

Use the UI's independent **Job** and **Serving-data activation** statuses,
`shinyhub apps show <app>` for an attributable per-app summary, or
`shinyhub schedule runs <app> <schedule>` for full history. Fleet APIs also
expose activation status, phase, age, target generation, attention, and serving
freshness. Logs and audit events carry the activation id, source run, and target
generation for incident attribution.

## Triggering manually

```bash
shinyhub schedule run fetch daily-fetch --follow
```

`--follow` tails the run's log until exit.

## Monitoring data freshness

A schedule that stops firing is silent by nature: the app keeps serving, just
from data that stops advancing. The CLI, API, and Prometheus report it using the same
server-side staleness rule, so a dashboard never has to reimplement cron
arithmetic client-side.

**Across the fleet** (admin or operator):

```bash
shinyhub schedule status              # every app
shinyhub schedule status fetch        # one app
```

```
APP    SCHEDULE      LAST RUN   LAST SUCCESS          AGE  STALE  REFRESHING
fetch  daily-fetch   running    2026-08-18T06:00:12Z  30h  yes    yes
```

**Per app** (anyone with access to that app):

```bash
shinyhub schedule ls fetch
```

`schedule ls` carries the same freshness fields per schedule -
`last_run_id`, `last_run_at`, `last_run_status`, `last_success_at`,
`last_success_age_s`, `stale`, `refreshing`, and the latest durable activation.
The fleet status endpoint additionally reports `activation_status`,
`activation_phase`, `activation_age_s`, `activation_due_at`,
`activation_target_generation`, `activation_error`, `activation_attention`,
and `serving_freshness`. The latest run's id, status, and timestamp come from
one database snapshot, so a diagnostic can fetch the log for exactly the run
whose state it reports.

`stale` is cron-aware rather than a fixed threshold. It takes the last
**success** as the anchor (the schedule's creation time if it has never
succeeded), asks the schedule's own cron expression for the next fire after
that anchor in its effective timezone, and reports stale once that time is more
than 10 minutes in the past. So a schedule that runs and fails every night is
stale: a failure does not advance the data.

Two deliberate properties:

- A **disabled** schedule is never stale. It is not supposed to be firing.
- `stale` describes the age of proven data, while `refreshing` describes a live
  run that is still within its timeout. They are independent: overdue data can
  be `stale: true, refreshing: true` until the active run succeeds. A run past
  its timeout is no longer refreshing.

`last_success_at` / `last_success_age_s` are absent when a schedule has never
succeeded (`schedule status` reports them as `null`; `schedule ls` omits the
keys). Neither is ever reported as `0`, so "never succeeded" cannot be read as
"succeeded just now".

### Prometheus freshness alerts

When metrics are enabled, each scrape computes these gauges from persisted
schedule state using the same cron parser and effective timezone as the API:

| Metric | Meaning |
|---|---|
| `shinyhub_schedule_stale` | `1` for overdue data, otherwise `0`; disabled and retired schedules report `0`. |
| `shinyhub_schedule_staleness_seconds` | Seconds past the first unmet success deadline, clamped to zero; disabled schedules report `0`. |
| `shinyhub_schedule_expected_success_timestamp_seconds` | First cron fire after the last success (or creation), plus the fixed 10-minute freshness margin. |
| `shinyhub_schedule_next_run_timestamp_seconds` | Next nominal cron fire strictly after the scrape time; not a dispatch guarantee. |
| `shinyhub_schedule_freshness_known` | `1` when freshness can be evaluated, `0` for invalid timezone or cron configuration, including expressions that never fire. |

All use the existing `slug` and `schedule` labels. The two timestamp gauges are
absent for disabled or retired schedules. The next-run timestamp is also absent
for `@every` intervals: their dispatch time depends on scheduler registration,
not wall-clock cron boundaries. When freshness is unknown, `stale`,
`staleness_seconds`, and both timestamp gauges are absent rather than reporting
fresh. A database query failure
emits only `shinyhub_schedule_collector_up 0` and no per-schedule gauges.

Never-successful schedules become stale after their first cron fire following
creation plus the margin. Failed runs and ongoing refreshes do not advance that
deadline, so staleness keeps growing across missed boundaries. A success moves
the deadline forward. Timezone overrides and daylight-saving transitions follow
the scheduler's cron rules. The freshness margin is always 10 minutes; the job
timeout is deliberately separate and does not extend it. This preserves the
same meaning of `stale` in alerts, API responses, and fleet verification.

For example:

```yaml
- alert: ShinyHubScheduleStale
  expr: shinyhub_schedule_stale == 1
  for: 15m
  annotations:
    summary: "Stale data: {{ $labels.slug }}/{{ $labels.schedule }}"
- alert: ShinyHubScheduleFreshnessUnknown
  expr: shinyhub_schedule_freshness_known == 0
  for: 5m
- alert: ShinyHubScheduleCollectorFailed
  expr: shinyhub_schedule_collector_up == 0
  for: 5m
```

Use `shinyhub_schedule_staleness_seconds` in a separate alert or dashboard when
displaying the overdue duration; the value of `shinyhub_schedule_stale` is a
boolean, not a duration. Alert on scrape failures (`up == 0`) separately.

## Run provenance (`trigger`)

Every run records **why** it started in its `trigger` field, visible in
`shinyhub schedule runs <app> <name>` and in the API run history:

| `trigger` | Meaning |
|---|---|
| `schedule` | A cron boundary arrived while the server was running. The normal case. |
| `missed` | A catch-up dispatched at startup by `missed = "run_once"`, because one or more boundaries passed since the last successful run started: the server was down, or the runs at those boundaries failed, timed out or were interrupted. Corresponds to no cron boundary. |
| `deploy` | A run admitted by `deploy_trigger`, including restart recovery for an interrupted run that still applies to the current bundle. |
| `manual` | Started by an operator via the CLI, UI, or `POST /api/apps/{slug}/schedules/{id}/run`. Refused with `409` while a required `deploy` run of the same schedule is waiting or running; try again when it finishes. |
| `register` | Legacy history from the removed v0.12.x `run_on_register` first-fire. Upgraded rows retain this value; v0.13 does not create new `register` runs. |

`missed` distinguishes a backfill from an on-time fire, so "did the catch-up
policy cover last night's outage?" is answerable from run history. A `missed`
run does not by itself mean the server was down: a failed run at the last
boundary is also retried at the next startup, so check the runs before it.

> **Compatibility:** catch-up runs previously recorded `trigger: "schedule"`,
> indistinguishable from an on-time fire. Tooling that filters run history on
> `trigger == "schedule"` to mean "any automatic run" must match `missed` too.
> Runs recorded before the upgrade keep their original `schedule` value.

Run status can also be `superseded`: the server admitted the run for an older
bundle or schedule declaration, then proved before command execution that it
was no longer the current producer obligation. A superseded run does not
publish data.

## Tracing

With `tracing.enabled` on, every admitted run (any `trigger` above except a
skipped overlap) gets a `schedule.run` span tagged with the app, schedule,
run ID, and trigger, and the run command is handed a W3C `TRACEPARENT` so its
own spans nest under that run. See
[Tracing -> Scheduled jobs](tracing.md#scheduled-jobs) for the attributes,
the shared Python instrumentation bootstrap and manual context extraction.

## Deploy-triggered data convergence

A schedule command is a pointer into the deployed bundle. `deploy_trigger =
"bundle_change"` relates its output to that bundle, so changing only the
producer script still requires a new successful run.

```bash
shinyhub schedule add fetch --name daily-fetch \
    --cron "0 6 * * *" --cmd "uv run --with-requirements requirements.txt python helpers/fetch.py" \
    --deploy-trigger bundle_change
```

Or in a `shinyhub.toml` manifest:

```toml
[[schedule]]
name = "daily-fetch"
cron = "0 6 * * *"
cmd = "uv run --with-requirements requirements.txt python helpers/fetch.py"
deploy_trigger = "bundle_change"
```

Semantics:

- **Policy.** `never` disables deploy dispatch. `first_deploy` is a durable
  one-time bootstrap. `bundle_change` is satisfied only when the authoritative
  last writer matches both the current content digest and the canonical
  producer command. Historical successes are not a cache: after another
  producer writes, a rollback must produce again. This also holds when a
  `keep_serving` run of another bundle or command was stopped before its command
  ended (interrupted, cancelled, timed out or killed): it may have moved its
  output into place first, so the record no longer proves what the data is.
- **Pre-start convergence.** A deploy or rollback prepares the candidate
  environment, confirms every previous consumer has physically stopped, runs every unsatisfied producer
  synchronously against the exact candidate bundle, and only then starts the
  candidate consumers. With `bundle_change`, new code is therefore never
  started against data whose authoritative producer belongs to another bundle;
  `first_deploy` intentionally accepts its lifetime bootstrap publication. If a producer begins and
  the deploy later fails, ShinyHub leaves the app stopped instead of reviving an
  older consumer against data that may already have changed format.
- **Environment check before the producer barrier.** A producer whose command is
  `uv run` resolves its own environment when it starts, and a failure there
  would happen past the point where the app is quarantined. So after the deploy
  or rollback has built the candidate and before any producer runs, ShinyHub
  builds each such producer's environment in the candidate bundle: it runs the
  same `uv run` options with the server's `true` in place of the command, with
  the producer's env vars and runtime and no access to app data (the bundle's
  data link and shared mounts are left as they are). This includes a producer
  that only becomes due while the deploy converges, because another writer
  published in the meantime. A requirement set uv cannot resolve or install
  fails the deploy like any failed build, with uv's own diagnostic and
  `failure_kind` `build_failed` (`runtime_missing` when uv itself is absent). No
  producer runs, nothing is quarantined, and the previous version serves again.
  A deploy with producers stops the running version for its build, so it is
  restarted, as after any failed build. This matters most when the deploy's own
  build does not prepare the producer's dependencies: a bundle with an explicit
  `[app] command`, an R app with a Python producer, and
  `--with`/`--with-requirements` overlays that only the producer uses. Like a
  run, the check first tries to build the environment offline from uv's cache,
  so an unreachable package index does not fail a deploy or rollback whose
  environment is already cached. The check fills the bundle's uv cache, so the
  producer run that follows builds its environment offline from it (see "Running
  Python on the native runtime" above). A producer that does not launch uv is
  not checked. Nor is one that launches a uv of its own (a relative path or a
  file in the bundle), which the check does not start, or a `uv run` the check
  cannot reproduce exactly: `uvx`, `--script`, a script with inline dependencies
  or its own nested project or `.python-version`, an option the check does not
  know, a requirements include or `--find-links` named through a `${VAR}`
  reference, or a requirements file or script that is not an ordinary file. Nor
  is one whose environment would be built outside the bundle or from the app's
  data, which the check does not get: a `--directory`, `--project`,
  `UV_PROJECT_ENVIRONMENT` or (with `--active`) `VIRTUAL_ENV` outside the
  bundle, or, under its `data/`, a Python script target, a path option (or its
  `UV_ENV_FILE`, `UV_CACHE_DIR`, `UV_CONFIG_FILE` or `UV_FIND_LINKS` twin), a
  local `--with` path, a requirements file it includes, a `--find-links`
  directory or `UV_PROJECT_ENVIRONMENT` (`UV_WORKING_DIR` and `UV_PROJECT` count
  as the options, a `file://` URL counts as its path, and a relative
  `UV_PROJECT_ENVIRONMENT` counts from the bundle root). Server env vars a
  launch inherits (`SHINYHUB_APP_ENV_ALLOW`) count too, below the app's own.
  Such a producer is deployed with a warning in the deploy result saying it was
  not checked, as is one whose resolution outlives the bundle's
  `build_timeout_seconds`. The check runs to completion even when the deploying
  client disconnects, like the build. `deploy-preflight` and `fleet plan` do not
  run the check, since it needs the built candidate.
- **Durable desired state.** Each promoted deployment records one convergence
  obligation for every persisted enabled policy, including API-created
  schedules and schedules retained when absent from a later manifest. Pending
  admission and interrupted server work repair automatically. A producer
  command that runs and fails is left failed for inspection; retry an enabled
  producer with `shinyhub schedule retry-convergence APP SCHEDULE`. The retry
  uses the timeout and rollout settings the schedule has at that moment. A disabled
  producer must be enabled first or repaired deliberately with a manual run.
- **Exact execution provenance.** Admission snapshots `deployment_id`,
  `app_version`, and `content_digest`. Queued work executes that immutable
  bundle instead of whichever deployment happens to be newest later.
- **Fail-closed dispatch.** A required deploy run that cannot be admitted makes
  the deploy request fail visibly and remains durably pending for repair. A
  disabled schedule is never dispatched. Active obligation bundles are pinned
  against deployment cleanup until their work is terminal.
- **Opt-in wait.** `--wait-for-warm` asks the server to reconcile persisted
  policy after every fleet action, including unchanged apps, then joins the
  exact obligation run and rechecks authoritative state. Required convergence
  serializes behind ordinary work instead of accepting `overlap = "skip"` as
  proof. An older run that finishes last becomes the authoritative writer and
  automatically reopens the current obligation.
- **Startup-loaded caches.** Deploy and rollback convergence happens before
  replica boot, so startup-loaded caches see the candidate producer's output on
  their first read. `--restart-after-warm` remains useful when an unchanged-app
  reconciliation or a direct schedule-policy edit repairs convergence after
  replicas were already running; it is not needed for a producer marked
  `prestart` in the deploy response.
- **Rollback declarations.** Every promoted deployment retains an immutable
  snapshot of its complete effective schedule declaration set. Rollback
  restores that snapshot atomically, runs its producer commands against the
  matching historical bundle, and only then starts consumers. A deployment
  created before snapshot support cannot be a rollback target until that
  version is redeployed, so the server never guesses across code generations.
- **Activation fence.** If a newer bundle becomes current after a successful
  producer run but before its `on_success = "roll"` activation, that activation
  finishes as `superseded` rather than rolling newer code onto older output.
- **Visible data provenance.** `apps show` places each activated replica's
  `data_generation` beside the exact producer deployment, app version, and
  content digest; the JSON surface also carries the producer-command
  fingerprint. Schedule status exposes the same authoritative last writer, so
  code/data compatibility is directly observable rather than inferred from
  timestamps. A consumer that started during a run is listed with the publication
  before that run, even if it already loaded the new file. A following roll
  replaces it; without one it stays listed that way until it restarts.

The server treats a successful process exit as an atomic publication signal;
it cannot make arbitrary filesystem writes transactional. A producer used for
deployment convergence must therefore be idempotent, build into a temporary or
generation-specific location, and atomically rename or switch the completed
output into place immediately before exiting successfully. This also makes the
recorded completion order faithfully represent writer order.

A producer that fails after attempting a data write quarantines its app,
unless the schedule declares `on_failure = "keep_serving"` and the run was not
started by a deployment (see
[Keeping the app up when a refresh fails](#keeping-the-app-up-when-a-refresh-fails)). Its
status change is recorded as `app_status_changed` with the run ID and reason;
`apps show` exposes the diagnostic. Repair every producer listed as requiring
repair. Once all compatibility blockers clear, ShinyHub restores the lifecycle
state displaced by the failure and replaces consumers stopped by quarantine.
An operator stop or deletion takes precedence over that recovery. App visitors
receive an unavailable page with HTTP 503 while repair is required.

Failures recorded by older versions have no saved lifecycle intent. Upgrading
does not guess whether such an app should be running or deliberately stopped:
after repairing its producers, run `shinyhub apps start <slug>` once. New
producer failures retain their recovery intent across server restarts.

For a read-only fleet audit, run `shinyhub fleet verify`. It performs only two
GETs and checks serving health plus every enabled schedule against the
server-computed `stale` boolean
(one cron interval plus the server's grace policy), rejects any enabled
deploy-trigger whose authoritative producer does not match current code, and
rejects unresolved producer-write uncertainty even when that writer is now
disabled. It never dispatches work; use `--wait-for-warm` when the apply should reconcile and
wait. If a stale schedule is actively
running, the report says `stale · refreshing`; activity does not substitute for
a successful data refresh. If the stored cron or timezone cannot be evaluated,
freshness is `unknown` and strict gates fail closed; the fleet-health banner is
also `unknown`, never healthy, until the observation is complete.

`shinyhub fleet apply --verify-schedules` applies the manifest first and then
runs the same schedule postcondition. It is appropriate for convergence, not
for a read-only incident investigation.

Use `shinyhub fleet apply --refresh-stale` to explicitly recover overdue data
as part of apply. This implies `--verify-schedules`. The server rechecks each
enabled stale schedule and either starts a refresh or returns the exact active
run to join. Fresh and disabled schedules are left alone. Recovery never
automatically retries a failed producer and uses the per-app `--warm-timeout`
budget shared with deployment convergence. The timeout stops waiting; accepted
jobs continue on the server. Unknown freshness fails closed.

This option requires a server advertising `schedule_refresh_stale` and is
separate from `--wait-for-warm`, which reconciles deployment-triggered producer
requirements. If both are requested, deployment convergence must pass before
freshness recovery begins. See [fleet apply](fleet.md) for restart and health
verification behavior. Repeated missed refreshes still need investigation;
apply recovery does not change the recurring schedule.

Failed fleet gates have stable JSON `failure_kind` values such as
`warm_wait_timeout`, `warm_bundle_not_ready`, and `schedule_stale`. When the
latest atomic state identifies a failed run, `fleet apply` includes the last 25
non-empty schedule-log lines and prints the exact follow-up command:

```bash
shinyhub schedule logs <app> <schedule> --run <run-id>
```

## Sharing data between apps

Apps frequently fall into two roles: a **fetcher** that warms data, and one
or more **consumers** that render dashboards. Mount the fetcher's data dir
read-only into each consumer:

```bash
shinyhub share add report --from fetch
```

The consumer now sees `data/shared/fetch/` as a read-only directory inside
its bundle (the same path in both runtimes - Docker enforces RO; native is
RO by convention).

This takes manager rights on both apps: whoever can change `report` can read
everything in `fetch`'s data dir from then on. Managers of `fetch` see its
consumers with `shinyhub share consumers fetch` or under **Used by** on its Data
tab, and end a mount with `shinyhub share revoke fetch report`.

## Worked example: parquet warm + dashboard

`fetch` (the producer):

- `app.py` - minimal Shiny app that just shows the latest fetch time
- `helpers/fetch.py` - runs an Athena query and writes to `data/latest.parquet` atomically
- Schedule `daily-fetch` with `cron: "0 6 * * *"`, `cmd: "uv run --with-requirements requirements.txt python helpers/fetch.py"`

`report` (the consumer):

- Mount: `shinyhub share add report --from fetch`
- In `app.py`: `pd.read_parquet("data/shared/fetch/latest.parquet")`

The consumer reads stale data while the next fetch runs; on success the
fetcher atomically replaces the parquet (`os.rename`), so the consumer
either sees the old file or the new one - never a partial write.

## Limits + caveats

- **Control-plane ownership.** Only the active control-plane owner runs the scheduler. Clustered deployments use the shared PostgreSQL ownership lease; do not run independent servers against one SQLite file. Plain scheduled jobs do not require producer/activation support. Deploy-triggered producers and automatic serving-data activation retain the topology restrictions documented in [runtime capabilities](runtime-capabilities.md).
- **No per-schedule env or resource overrides.** Schedules inherit from the app.
- **Timezone.** Each schedule fires in its effective timezone (see "Timezone resolution" above). Schedules without an explicit timezone inherit the server default; the fallback is always UTC, never the host `TZ`. Server-default changes take effect on restart - running schedules are not hot-reloaded on config change.
- **`run_once` catch-up runs at startup only.** It starts one run however many boundaries passed, and a run that failed while the server was up is retried only at the next startup.
- **A boundary during a deployment waits for it.** A cron or catch-up run that is due while its app is being deployed starts when the deployment finishes, with the new bundle, and keeps its `trigger`. However many boundaries the deployment spans, one run follows it. The wait is not stored: if the server stops first, `missed` decides at the next startup.
- **Native runtime read-only enforcement.** RO is a convention for native (filesystem permits writes through the symlink). Producer semantics require native execution; use atomic replacement and appropriate filesystem permissions for the data contract.
- **Activation scope.** `on_success = "roll"` supports self-rolls for multiplex and grouped apps on the native runtime. Unsupported topology is rejected when the schedule or app placement is written; `roll_fallback` applies only to a supported roll that fails capacity admission.

## Audit log

Every schedule action is recorded in the audit log under one of:

```
schedule_create  schedule_update  schedule_delete  schedule_run_manual
schedule_run_succeeded  schedule_run_failed
schedule_run_timed_out  schedule_run_cancelled  schedule_run_interrupted
schedule_activation_roll  schedule_activation_restart
schedule_activation_cancel  schedule_activation_outcome
shared_data_grant  shared_data_revoke
```

Create and update audit details include `on_success` and
`min_roll_interval_seconds`, `roll_fallback`, and `max_defer_age_seconds`;
enable/disable is recorded as `schedule_update`.

A run outcome (`schedule_run_<status>`) is recorded exactly once per run, in
the same transaction that stores the status, with the schedule ID as its
resource ID. Its detail is JSON that names the schedule as it was when the run
finished, so the event stays attributable after a rename or deletion:

```json
{"app": "sales-report", "schedule": "nightly-refresh", "schedule_id": 12,
 "run_id": 3481, "trigger": "schedule", "exit_code": 1}
```

`exit_code` is always present and is `null` when no process exit was observed
(an interrupted run, or one that failed before its command started).
`trigger` is `schedule`, `missed`, `manual`, or `deploy`. A run that enqueued a
serving-data activation also carries `activation_id` and `target_generation`.
For a manual run, the audit event's user is the operator who started it.

Each outcome is also logged as a `schedule_run_finished` line and counted in
`shinyhub_schedule_runs_total`; see
[alerting on schedule failures](metrics.md#alerting-on-schedule-failures).

`schedule_activation_outcome` records the activation ID, source run, schedule
snapshot, target generation, terminal status, last operational phase, and error.
Admins can expand those details in **Audit Log**, or filter the API with
`GET /api/audit?action=schedule_activation_outcome`.

## Producer input scopes

For a deploy-triggered producer, declare all files that can change its output:

```toml
[[schedule]]
name = "refresh-data"
cron = "0 5 * * *"
cmd = "uv run python helpers/refresh.py"
deploy_trigger = "bundle_change"
inputs = ["helpers/**", "templated_queries/**", "pyproject.toml", "uv.lock"]
```

The identity includes the normalized glob declaration, canonical command, and
sorted matched file paths, modes and content hashes from the retained accepted
upload archive. Generated data and dependency installations do not alter it.
`**` matches zero or more path components; additions and deletions invalidate
the identity. Patterns must be relative to the uploaded bundle; parent traversal,
absolute paths and matched nonregular files are refused. A missing archive fails
closed. Unmatched patterns are allowed, so verify the bundle contains the intended
inputs. Include shared helper code and dependency declarations explicitly.

This detects code and declared file changes. Environment changes and external
database contents do not enter the digest; use an explicit or periodic refresh
for those. A UI-only bundle change with unchanged inputs skips the producer and
can hand off. A required producer still requires stop-first because it publishes
shared state; atomic rename alone does not establish compatibility with all old
readers or make failed deployment rollback safe.
