---
description: "Propagate W3C trace context through the reverse proxy and inject the OTEL variables each app process needs to export its own spans."
---

# OpenTelemetry Tracing

ShinyHub propagates W3C trace context through its reverse proxy and injects
the OTEL\_\* environment variables every app process needs to export its own
spans to your OpenTelemetry collector. Apps export their spans directly to the
collector (ShinyHub never sees the bytes) and the Traces tab in the UI shows
a per-app ring buffer of recent slow or failed proxy spans, deep-linkable into
your backend (Tempo, Jaeger, Honeycomb, etc.).

This keeps ShinyHub a single binary with no embedded OTLP receiver: the
operator picks the backend, the apps export, and ShinyHub just propagates and
surfaces.

## How it works

```
client ──► ShinyHub proxy ──► Shiny app process
              │                     │
              │                     └──► OTLP collector (operator-owned)
              │                            │
              └────────────────────────────┘
              traceparent header        full app spans
              flows end-to-end          delivered directly
```

For every proxied request, ShinyHub:

1. Parses any incoming `traceparent` header. Missing or malformed headers
   start a new trace; valid ones continue it with a fresh span ID for the
   proxy hop.
2. Sets `traceparent` on the upstream request so the app sees ShinyHub's span
   as its parent. Shiny for Python's built-in OpenTelemetry support then
   reports a single connected trace.
3. Records the proxy-level span (method, path, status, duration, replica,
   sampled flag) into a per-app ring buffer if the request was slow, returned
   5xx, or errored.
4. Drops everything else; the buffer never grows beyond `ring_buffer_size`
   spans per app.

The sampling decision uses W3C parent-based traceidratio: child spans honor
the parent's `sampled` flag, and roots fall under `sample_ratio` of all
traces.

## Configuration

Enable tracing in `shinyhub.yaml`:

```yaml
tracing:
  enabled: true
  otlp_endpoint: http://collector.observability.svc:4318
  otlp_protocol: http/protobuf      # or "grpc"
  otlp_headers: "x-api-key=secret"  # optional, for hosted backends
  sample_ratio: 0.1                 # 10% of new traces
  slow_request_ms: 1000             # slow-threshold for buffer admission
  ring_buffer_size: 200             # spans retained per app
  trace_link_template: "https://tempo.example.com/explore?trace={trace_id}"
  auto_instrument_apps: false       # wrap supported Python apps, jobs and hooks
  asgi_events: false                # omit low-level ASGI send/receive spans
  auto_instrument_extra_packages:   # extras for the auto-instrument overlay
    - opentelemetry-instrumentation-botocore
  resource_attributes:              # tags added to every span, here and in apps
    deployment.environment.name: production
```

Every field has an env-var override (last-wins over YAML):

| YAML field | Environment variable |
|---|---|
| `enabled` | `SHINYHUB_TRACING_ENABLED` |
| `otlp_endpoint` | `SHINYHUB_TRACING_OTLP_ENDPOINT` |
| `otlp_protocol` | `SHINYHUB_TRACING_OTLP_PROTOCOL` |
| `otlp_headers` | `SHINYHUB_TRACING_OTLP_HEADERS` |
| `sample_ratio` | `SHINYHUB_TRACING_SAMPLE_RATIO` |
| `slow_request_ms` | `SHINYHUB_TRACING_SLOW_REQUEST_MS` |
| `ring_buffer_size` | `SHINYHUB_TRACING_RING_BUFFER_SIZE` |
| `trace_link_template` | `SHINYHUB_TRACING_TRACE_LINK_TEMPLATE` |
| `auto_instrument_apps` | `SHINYHUB_TRACING_AUTO_INSTRUMENT_APPS` |
| `asgi_events` | `SHINYHUB_TRACING_ASGI_EVENTS` |
| `auto_instrument_extra_packages` | `SHINYHUB_TRACING_AUTO_INSTRUMENT_EXTRA_PACKAGES` |
| `resource_attributes` | `SHINYHUB_TRACING_RESOURCE_ATTRIBUTES` |

`auto_instrument_extra_packages` requires `auto_instrument_apps`; its env form
is whitespace-separated PEP 508 requirements (name, optional `[extras]`,
optional version specifiers; no spaces inside one requirement, no URLs):
`SHINYHUB_TRACING_AUTO_INSTRUMENT_EXTRA_PACKAGES="opentelemetry-instrumentation-botocore opentelemetry-instrumentation-redis>=0.40"`.

`resource_attributes` keys must start with a letter, followed by any mix of
letters, digits, `.`, `_`, or `-` (up to 128 characters); the env form
is the same `k=v,k2=v2` wire format as `OTEL_RESOURCE_ATTRIBUTES`, with values
percent-encoded (unreserved-character set per RFC 3986) so separators and
non-ASCII survive decoding: `SHINYHUB_TRACING_RESOURCE_ATTRIBUTES="deployment.environment.name=production,team=data-eng"`.
Setting the env var replaces the whole YAML map rather than merging into it.
`service.name`, `service.version`, `service.instance.id`, and any key
prefixed `shinyhub.` are reserved (ShinyHub sets them itself) and rejected at
startup; see [Multiple instances, one backend](#multiple-instances-one-backend).

Defaults applied when `enabled: true` and the field is unset:

- `otlp_protocol`: `http/protobuf`
- `sample_ratio`: `0.1`
- `slow_request_ms`: `1000`
- `ring_buffer_size`: `200`

## Environment variables injected into each app

When tracing is enabled, every app replica is launched with:

```
OTEL_SERVICE_NAME=<app-slug>
OTEL_RESOURCE_ATTRIBUTES=shinyhub.app=<slug>,shinyhub.app.slug=<slug>,shinyhub.replica=<index>[,<your resource_attributes, sorted by key>],shinyhub.deployment.id=<id>,service.version=<app version or bundle digest>
OTEL_EXPORTER_OTLP_ENDPOINT=<your collector>
OTEL_EXPORTER_OTLP_PROTOCOL=http/protobuf | grpc
OTEL_TRACES_SAMPLER=parentbased_traceidratio
OTEL_TRACES_SAMPLER_ARG=<sample_ratio>
OTEL_PYTHON_STARLETTE_EXCLUDED_URLS=/websocket/?$
OTEL_EXPORTER_OTLP_HEADERS=<headers if configured>
SHINYHUB_TRACING_ASGI_EVENTS=false | true
```

`tracing.resource_attributes` pairs are appended after the built-in
app identity attributes, sorted by key, and percent-encoded the
same way as the config env override above. `OTEL_PYTHON_STARLETTE_EXCLUDED_URLS`
keeps Shiny's session WebSocket out of the auto-instrumented Starlette spans
(see [What you get, and what you don't](#what-you-get-and-what-you-dont)
below); it is set for every app whenever tracing is enabled, whether or not
auto-instrumentation is on, since it is harmless for an app that reads no
`OTEL_*` vars.

Deployment attributes come from the process's own launch parameters, including
rollback and overlapping deployment generations. `service.version` uses the app
version, falling back to its content digest; unknown deployment/version values
are omitted. `service.instance.id` remains the SDK's unique process identity.
The existing `shinyhub.app` resource attribute remains available alongside
`shinyhub.app.slug` for compatibility.

These are **platform defaults**. Per-app env vars (set via UI or
`PUT /api/apps/<slug>/env/<KEY>`) win on duplicate keys, so any app can
override the collector endpoint, service name, sampler, or headers
independently. The `SHINYHUB_` prefix is the only reserved namespace;
`OTEL_*` is intentionally user-settable. `OTEL_RESOURCE_ATTRIBUTES` is merged
by attribute: app values override matching keys while unrelated platform
identity and fleet tags remain. Secret resource values remain in the runtime's
secret environment. An empty resource variable does not clear platform tags.

## Multiple instances, one backend

Point every ShinyHub instance that shares a fleet (a zero-downtime upgrade
pair, staging vs. production, or two unrelated fleets sharing a collector) at
the same OTLP endpoint and tell them apart in the backend with
`tracing.resource_attributes`:

```yaml
tracing:
  resource_attributes:
    deployment.environment.name: production
```

Give each instance a value that differs (environment, region, cluster) and
filter or group on it in Tempo/Grafana. The pairs land in three places: every
app replica's `OTEL_RESOURCE_ATTRIBUTES` (above), every scheduled job run's
(see [Scheduled jobs](#scheduled-jobs) below), and the resource of every span
the server process itself exports.

`service.instance.id` on the server's own spans is `server.instance_id`
(`shinyhub.yaml` only - there is no `SHINYHUB_SERVER_INSTANCE_ID` env
override), which defaults to `<hostname>-<pid>`. That default changes on
every restart, so if you want to correlate a server's spans across restarts,
or need a stable identity for a specific host rather than one process's
lifetime, set `server.instance_id` explicitly.

If apps or jobs run behind an outbound HTTP proxy (`HTTP_PROXY`/`HTTPS_PROXY`
set in their environment), add the collector's host to `NO_PROXY` on those
hosts so the OTLP exporter reaches it directly instead of through the proxy.

## Auto-instrumentation (zero-config app spans)

With one fleet-level flag, every Python app gets transport-layer spans with
no change to its `pyproject.toml`, `requirements.txt`, or run command:

```yaml
tracing:
  enabled: true
  otlp_endpoint: http://collector.observability.svc:4318
  auto_instrument_apps: true   # default: false
```

Env override: `SHINYHUB_TRACING_AUTO_INSTRUMENT_APPS`. Individual apps opt in
or out against the fleet default in their bundle's `shinyhub.toml`:

```toml
[tracing]
auto = false   # this app opts out (or `true` to opt in when the fleet default is off)
```

The override travels with the bundle: it is re-read at every boot (deploy,
crash restart, hibernation wake) and applies per deployed version, including
rollbacks.

ShinyHub injects the `OTEL_*` env vars and propagates `traceparent`.
When dependencies are resolved at launch, the instrumentation command is

```
uv run [--with-requirements requirements.txt] \
  --with opentelemetry-distro \
  --with opentelemetry-exporter-otlp \
  --with opentelemetry-instrumentation-starlette \
  --with opentelemetry-instrumentation-requests \
  --with opentelemetry-instrumentation-httpx \
  [--with <tracing.auto_instrument_extra_packages>] \
  opentelemetry-instrument python -c <ShinyHub bootstrap> app-module shiny run app.py --host ... --port ...
```

The bootstrap executes `shiny` as a module under the overlay's
interpreter; the app's own `shiny` console script would run under its own
environment's interpreter, which cannot see the overlay packages.

On native hosts that prepare the app's Python project, ShinyHub installs a
separate instrumentation environment during deployment. It uses the app's
Python and respects the versions already installed by the app. Replica
starts and compatible schedules reuse the environment offline, even with an
empty uv cache. The app's installed packages and lockfile stay intact.
Deployments without a host-prepared Python project use the launch-time overlay.

`tracing.auto_instrument_extra_packages` (a fleet-wide setting) adds
instrumentors such as `opentelemetry-instrumentation-botocore`. At startup,
ShinyHub prepares missing environments for current deployments in the
background. This covers upgrades, enabling auto-instrumentation, and changes
to the extra package list. If preparation fails or a rollback target lacks a
matching environment, the Traces tab lets app managers prepare it without a
redeploy. While the environment is unavailable, supported native starts and
schedules run without auto-instrumentation and ShinyHub logs a warning.
If the build log shows an instrumentor conflicts with an installed app
dependency, adjust the instrumentor list or the app's pins before retrying.
Preparation affects future starts and scheduled runs. Restart any already
running replica that needs to pick up the new instrumentation. Traces reports
replicas the controller started without it. For replicas adopted from an
earlier controller, check the exported traces to confirm instrumentation.

This applies identically to a pool replica's initial boot and to an elastic
worker spawned on demand: both resolve the launch command through the same
seam, honor the same fleet default and manifest override, and get the same
uninstrumented retry (below) if the instrumented launch fails.

ASGI send/receive spans are suppressed by default. The shared bootstrap applies
`exclude_spans=["receive", "send"]` before the app constructs its middleware;
Starlette's instrumentor does not expose that middleware option itself. Set
`tracing.asgi_events: true` to restore the events for debugging. This keeps
request and library spans, and does not remove Shiny's reactive/output spans.
Explicit app middleware `exclude_spans` lists remain authoritative; an empty
list restores all events for that middleware.

### What you get, and what you don't

- **Transport-layer spans for free.** Shiny for Python runs on Starlette
  (ASGI), so each request gets a server span that nests under ShinyHub's
  propagated trace context, and outbound `requests`/`httpx` calls become
  client spans. This closes the trace at the request boundary: "slow at the
  proxy" becomes "slow inside the app's HTTP hop".
- **The reactive graph, from Shiny itself.** Shiny for Python 1.6+ ships its
  own OpenTelemetry instrumentation: once the SDK is wired (by
  auto-instrumentation, or manually per below), Shiny emits `session_start`,
  `reactive_update`, `output <id>`, and `reactive.calc <name>` spans under the
  instrumentation scope `co.posit.python-package.shiny`. With the default
  WebSocket exclusion (below) the session has no request span to nest under,
  so later `reactive_update` cycles start their own traces; the initial cycle
  can be a child of `session_start`.
  Overriding the exclusion per app may add a span that lasts the whole
  session; parenting details depend on the installed Shiny version. Verbosity is
  controlled per app with
  `SHINY_OTEL_COLLECT`: `session` records lifecycle only;
  `reactive_update` adds interaction work cycles; `reactivity` adds individual
  outputs and calcs. For interaction latency, use `reactive_update` with custom
  spans around expensive work. Use `reactivity` for detailed diagnosis after
  reviewing data exposure: Shiny can log reactive values at that level.
  See [Posit's collection-level and privacy guidance](https://shiny.posit.co/py/docs/opentelemetry.html).
- **WebSocket span excluded by default.** Shiny holds one long-lived
  WebSocket per session, so an uncontrolled auto-instrumented WS span would be
  one long, low-signal span for the whole visit. ShinyHub sets
  `OTEL_PYTHON_STARLETTE_EXCLUDED_URLS=/websocket/?$` in every app's
  environment whenever tracing is enabled, so the Starlette instrumentor
  skips it. Override the pattern per app the same way as any other `OTEL_*`
  default (table below) - set it to an empty string to trace the WebSocket
  after all (which also nests Shiny's reactive spans under it, above), or to a
  different regex.
- **Logs and metrics too, unless you turn them off.** The
  `opentelemetry-distro` that auto-instrumentation launches defaults
  `OTEL_LOGS_EXPORTER` and `OTEL_METRICS_EXPORTER` to `otlp` as well as
  traces, and sends them to the same `OTEL_EXPORTER_OTLP_ENDPOINT`. A
  collector with only a traces pipeline rejects those exports (over
  `http/protobuf`, a 404 on `/v1/logs` and `/v1/metrics`), and the exporter
  reports each rejection in the app's log. The spans are unaffected. To stop
  it for an app, set `OTEL_LOGS_EXPORTER=none` and/or
  `OTEL_METRICS_EXPORTER=none` in that app's env.

### Failure semantics

Instrumentation can never take an app down. If the overlay cannot resolve,
or the wrapped process crashes at startup (for example the app pins an old
`opentelemetry-api` that breaks `opentelemetry-instrument`'s imports), or it
fails its health check, ShinyHub retries the boot **uninstrumented** and logs
a warning (`instrumented launch failed; retrying without
auto-instrumentation`) in the server log; the uv resolution error or Python
traceback is visible in the app's own log. Persistent offenders should set
`[tracing] auto = false` in their manifest. Note the failed instrumented
attempt costs up to one health-check timeout before the fallback boots.

Scope and caveats:

- **Python only.** R apps (`app.R`/`Rscript`) are never wrapped; there is no
  `opentelemetry-instrument` equivalent for R.
- **Inferred commands only.** Deploys that supply a custom command are never
  wrapped; wrap your own command if you need both.
- **Docker runtime:** the overlay resolves inside the container at start, so
  the first start (and starts after image replacement) download the OTEL
  packages; subsequent starts hit uv's cache only if you persist it. Budget a
  few extra seconds of cold start, including hibernation wakes.

## Tracing your app

Two layers of per-app control sit on top of auto-instrumentation. Both
assume `auto_instrument_apps` (or the app's `[tracing] auto = true`).

**Layer 1 - config knobs, no code.** Per-app env vars win over the injected
platform defaults, so tuning is a few settings (UI → app → Configuration, or
`PUT /api/apps/<slug>/env/<KEY>`):

| Env var | Effect |
|---|---|
| `SHINY_OTEL_COLLECT=reactive_update` | Capture each interaction work cycle; use `reactivity` temporarily for individual outputs/calcs after reviewing reactive-value log exposure |
| `OTEL_TRACES_SAMPLER_ARG=1.0` | Sample this app harder than the fleet `sample_ratio` |
| `OTEL_PYTHON_STARLETTE_EXCLUDED_URLS=<regex>` | Change which paths the Starlette instrumentor skips; the platform default excludes only the session WebSocket |
| `OTEL_PYTHON_DISABLED_INSTRUMENTATIONS=starlette` | Drop **all** Starlette/ASGI spans, including the per-request server spans, not just the WebSocket; most apps want the exclusion above instead |
| `OTEL_RESOURCE_ATTRIBUTES=team=analytics,owner=data-eng` | Ownership tags on every span. Merges with the platform resource attributes; explicit matching keys override defaults, while deployment/replica identity and fleet tags remain |
| `OTEL_SERVICE_NAME=my-name` | Override the default service name (the app slug) |
| `OTEL_EXPORTER_OTLP_ENDPOINT=...` | Send this app's spans to a different collector |
| `OTEL_LOGS_EXPORTER=none`, `OTEL_METRICS_EXPORTER=none` | Stop the distro exporting logs and metrics, for a collector that only accepts traces |

**Layer 2 - custom spans in two lines.** `opentelemetry-instrument` has
already wired the global TracerProvider, the OTLP exporter, and incoming
`traceparent` extraction, so an app adds its own spans with just:

```python
from opentelemetry import trace

tracer = trace.get_tracer(__name__)

def load_cluster_data():
    with tracer.start_as_current_span("load_cluster_data"):
        return load_data()   # nests under the active reactive-update or HTTP span
```

Call this helper from an output or calc to see its work beneath the current
reactive update. Keep span names fixed (for example, `dashboard.load_data`),
and use library instrumentors for database and HTTP calls made inside it.
Do not put input values, query parameters, SQL parameters, or result data in
span names or attributes. Custom spans record exceptions by default; use
`record_exception=False, set_status_on_exception=False` and a sanitized error
status if the operation's exception messages can contain sensitive data.

A dashboard session can contain many separate work traces. Join Shiny's own
spans using `session.id` and deployment resource attributes. The proxy's
`connection_id` and Shiny's `session.id` are separate identifiers; ShinyHub
does not currently bridge them automatically. `reactive_update` measures
server work, not browser click-to-paint time or time waiting in the network.
The proxy Traces tab retains proxy HTTP spans; inspect reactive work in your
OTLP backend.

**The one footgun:** rely on the auto-configured *global* provider - call
`trace.get_tracer(...)` and emit. Do **not** call
`trace.set_tracer_provider(...)` yourself; that double-initialises the SDK
and breaks export.

### Manual instrumentation (without auto-instrumentation)

If the fleet flag is off and the app cannot opt in, the pre-existing route
still works: add `opentelemetry-distro`, `opentelemetry-exporter-otlp`, and
the instrumentors to the bundle's own dependencies and deploy with a custom
command that wraps `shiny run` in `opentelemetry-instrument`. The injected
`OTEL_*` env vars apply either way. Posit's guide:
<https://shiny.posit.co/py/docs/opentelemetry.html>

## The Traces tab

`UI → App detail → Traces` polls `GET /api/apps/<slug>/traces` every 5
seconds and shows the most recent slow or failed proxy spans, newest first.
The buffer is in-memory and per-process, so it resets on ShinyHub restart and
holds at most `ring_buffer_size` spans per app.

Each row shows:

- **When** the request started
- **Method / Path** (the path after stripping the `/app/<slug>` prefix, with a
  Shiny session ID shown as `{id}`: it identifies one visitor's live session)
- **Status** (HTTP status from the backend)
- **Duration** (ms)
- **Replica** index that handled the request
- **Trace**: the short trace ID, with a link to your backend if
  `trace_link_template` is configured (`{trace_id}` is replaced with the full
  32-hex trace ID).

## API

`GET /api/apps/<slug>/traces` uses the same auth model as `/metrics` (any user who
can view the app):

```json
{
  "enabled": true,
  "trace_link_template": "https://tempo.example.com/explore?trace={trace_id}",
  "spans": [
    {
      "trace_id": "0af7651916cd43dd8448eb211c80319c",
      "span_id": "b7ad6b7169203331",
      "parent_id": "00f067aa0ba902b7",
      "app_slug": "my-app",
      "replica": 0,
      "method": "GET",
      "path": "/session/{id}/dataobj",
      "status": 502,
      "duration_ms": 1843,
      "started_at": "2026-05-13T10:34:01Z",
      "sampled": true,
      "error": "context canceled"
    }
  ]
}
```

When tracing is disabled the endpoint still returns `200` with `enabled:
false` and an empty `spans: []` so the UI can render an "off" state without
extra error handling.

## Server-side spans (control plane)

The propagation and ring buffer above cover the **proxy hot path** and the
**app processes**. Separately, when `tracing.enabled` is set, ShinyHub's own
server process exports spans through the OpenTelemetry SDK to the same OTLP
endpoint, so a client/edge trace links through ShinyHub to the app it
proxies, and background work (deploys, wakes, restarts) is visible even when
no client is watching.

- **One server span per control-plane API request**, named by the matched
  route pattern (not the raw path, so cardinality stays bounded), e.g.
  `POST /api/apps/{slug}/deploy`. Spans use HTTP semantic-convention
  attributes (`http.request.method`, `http.route`, `http.response.status_code`)
  and adopt an inbound `traceparent` as the parent.
- **One span per `/app/<slug>/...` proxy request**, named `GET /app/{slug}`
  (method varies, route is always the pattern). Attributes: `http.request.method`,
  `http.route`, `url.path` (the path after stripping the `/app/<slug>` prefix,
  with a Shiny session ID shown as `{id}`),
  `http.response.status_code`, `shinyhub.app.slug`, and, when known,
  `shinyhub.replica`, `shinyhub.deployment.id`, and `shinyhub.proxy.reject_reason`.
  It adopts an inbound `traceparent` as its parent and uses the same sampling
  decision (`ParentBased(TraceIDRatioBased(sample_ratio))`) as everything
  else, so the trace ID and sampled flag it hands to the app in the outbound
  `traceparent` are the exported span's own: the app's spans always find their
  parent in the backend. For an accepted WebSocket upgrade the HTTP span ends
  once the 101 headers have been flushed. The trace buffer also records only
  this handshake duration. Rejected upgrades retain normal HTTP spans.
- **A short WebSocket close span**, named `WS close /app/{slug}`, is emitted
  when a tunnel ends. It starts a new trace with a span link to the original
  handshake, so a dashboard left open for hours neither holds a span open nor
  adds a late child to the handshake trace. The close trace follows the
  linked handshake's sampling decision, keeping both ends together under
  head sampling; without a valid handshake link it uses the configured ratio.
  Collector-side sampling or retention may still remove either trace. The close
  span is an internal span with no `http.route`; its duration covers recording
  the close, not connection lifetime. `shinyhub.ws.session_duration_seconds` records lifetime as an
  attribute, alongside byte totals, close code when available, close initiator,
  transport-ending side, abnormal status, and `shinyhub.ws.end_kind`.
  Application-provided close reasons are not copied into traces. The
  `shinyhub_app_sessions` gauge shows live sessions; `shinyhub_ws_session_duration_seconds` measures completed
  connection lifetimes, and `ws_session_end` logs retain close details.
  `shinyhub.ws.end_kind` uses the following fixed values (also logged as
  `end_kind`):

  | Value | Meaning | Abnormal / span status |
  |---|---|---|
  | `normal` | Close code 1000 or 1001 | false / Unset |
  | `restart` | Close code 1012, including upstream and proxy restarts | false / Unset |
  | `keepalive_timeout` | Upstream 1011 with reason exactly `keepalive ping timeout` | false / Unset |
  | `upstream_error` | Other upstream close frames, including those without a status code | true / Error |
  | `transport_error` | Upstream transport ended without a close frame | true / Error |
  | `client_gone` | Other client close frames or client transport ends | false / Unset |
  | `proxy_stop` | Other known proxy actions, such as drain or lifetime expiry | false / Unset |
  | `unknown` | No observed close sender, transport-ending side, or proxy action | false / Unset |

  A keepalive timeout means a heartbeat was missed; it does not establish
  whether the cause was the client, the network, or server overload. Neither
  restarts nor keepalive timeouts contribute to abnormal-burst warnings.

  Long sessions are normal: diagnose slow work using Shiny's per-update and
  output spans, rather than connection lifetime.
- **Background lifecycle spans** for the watchdog's wake, restart, and
  hibernate operations (`lifecycle.wake`, `lifecycle.restart`,
  `lifecycle.hibernate`), each tagged with `shinyhub.app.slug`, so cold-start
  latency and restart storms are visible in the backend. `lifecycle.wake`
  additionally carries `shinyhub.wake.trigger`, one of:
  - `request` - a proxied request found the app hibernated. The span is a
    **child** of that request's `/app` proxy span above, and inherits its
    sampled flag: an inbound `traceparent` with the sampled bit unset
    suppresses the wake span too, along with everything nested under it.
  - `reconcile` - the watchdog's periodic reconciler found an app stuck
    `waking` (e.g. the instance that started the wake died mid-flight) and
    resumed driving it. This is a trace **root**; there is no request to
    parent on.

  There is no third trigger: warm restore at startup (re-freezing hibernated
  apps back to their pre-restart state) does not go through this wake
  machinery at all, so its replica boots below are roots, not
  `lifecycle.wake` children.
- **Deploy phase spans**, opened as internal spans nested by call structure:
  - `deploy.receive`, `deploy.extract`, `deploy.validate`, `deploy.handoff` -
    API-layer phases of a deploy/rollback/restart request, each a direct
    child of the control-plane request span (siblings of each other and of
    `deploy.run` below, not nested inside one another).
  - `deploy.run` - the root of one pool deploy (all replicas of one app
    version), tagged `shinyhub.deploy.replicas` (count) and
    `shinyhub.deploy.prepare_only`. A deploy/rollback/restart submitted
    through the API is its child (via `traceDeploy` with the request's
    context, so it inherits that request's trace and sampling). Two triggers
    run with no live request and are trace roots instead: a replica-count,
    placement, resource-limit, or worker-isolation change from
    `PATCH /api/apps/<slug>` launches its redeploy in a detached goroutine
    that carries no request context; and scheduled activation's disruptive
    capacity-fallback restart (stopping and rebooting the whole pool when a
    surge-based roll cannot find capacity) runs from the background
    activation coordinator loop, which likewise carries no span. A
    schedule's own `deploy_trigger = "bundle_change"` reconvergence never
    reaches this code path at all: it reruns the producer command as an
    ordinary job run (a `schedule.run` span, see
    [Scheduled jobs](#scheduled-jobs) below), not a deploy. Scaling and
    warm-pool operations boot replicas one at a time and never open a
    `deploy.run` at all - see the standalone case below.
    - `deploy.build` - building the bundle's environment (dependency
      install), once per deploy regardless of replica count.
    - `deploy.post_deploy_hooks` - the bundle's post-deploy hook run.
    - `deploy.replica` (one per replica, tagged `shinyhub.replica`) -
      booting one replica.
      - `deploy.replica.start` - launching the process.
      - `deploy.replica.health` - polling until healthy, tagged
        `shinyhub.deploy.health_timeout_ms`.
  - Outside a pool deploy, `deploy.replica` (and its `.start`/`.health`
    children) also appears **standalone**, with no `deploy.run` wrapper:
    - Under `lifecycle.restart` - the watchdog's crash-restart path boots
      exactly the one replica that died.
    - Under `lifecycle.wake` - waking a suspended app first tries an
      abbreviated resume (`deploy.replica` tagged
      `shinyhub.deploy.resume=true`); if that fails, it falls back to a full
      cold boot. A failed-resume-then-cold-boot wake therefore produces
      **two** `deploy.replica` spans nested under the same `lifecycle.wake`:
      the resume attempt (recorded as an error) followed by the cold boot.
    - At startup, **warm restore** re-adopts every replica that was warm
      when the server last stopped, one `deploy.replica` per replica. This
      does not go through the wake machinery at all (see above), so these
      spans are trace **roots**, not children of a `lifecycle.wake`.
    - **Scale up/down** and **warm-pool** operations (growing or shrinking a
      pool, thawing a suspended replica to keep it in the warm floor) boot or
      thaw replicas individually the same way, each producing its own
      standalone `deploy.replica` span rather than a shared `deploy.run`.
    - **Scheduled activation's normal roll** boots the same way: it surges in
      one replica of the new generation, then cuts canonical replicas over to
      it one at a time, each boot its own standalone `deploy.replica`. Only
      the disruptive capacity-fallback restart mentioned above opens a
      `deploy.run`.
  - Upload and admission checks can stop if the client disconnects.
    Once the deploy runner starts, it inherits the request's trace
    parent without inheriting its cancellation or deadline. Disconnecting
    during a replica readiness check can leave the client unaware of a
    successful deployment. Check the serving version before retrying.
- Every exported span carries a resource identifying the instance
  (`service.name`, `service.version`, `service.instance.id`, plus any
  `tracing.resource_attributes`; see [Multiple instances, one
  backend](#multiple-instances-one-backend)).

This reuses the same `tracing` config block above; there is no separate
server-tracing switch. Server spans and the access log are correlated in both
directions (the span carries the `request_id`; access logs carry `trace_id`,
`span_id`, and `trace_sampled`). WebSocket-close logs identify both the close
span and its linked handshake. See [metrics.md](metrics.md)
for correlation fields and [trace delivery health](metrics.md#trace-delivery-health)
for exporter failures, SDK queue pressure, and queue-full drops. Sampling is
not a delivery acknowledgement: a sampled span may still be lost downstream.

## Scheduled jobs

When `tracing.enabled` is set, every scheduled job run gets a root
`schedule.run` span and the same `OTEL_*` defaults an app replica gets (see
[Environment variables injected into each app](#environment-variables-injected-into-each-app)
above), so the job's own spans, once it starts one, land in the same trace.

The span is opened the moment the run's row is inserted, so it covers the
whole admitted lifetime, including time spent waiting on the schedule's own
lock or an execution fence, through to the terminal status
(`succeeded`/`failed`/etc.). A run that never starts because another run is
still in flight (`skipped_overlap`) gets no span at all - there is nothing to
trace. Attributes: `shinyhub.app.slug`, `shinyhub.schedule.name`,
`shinyhub.schedule.id`, `shinyhub.schedule.run_id`, `shinyhub.schedule.trigger`
(see [Run provenance](schedules.md#run-provenance-trigger)),
`shinyhub.deployment.id`, and, once the run ends,
`shinyhub.schedule.status`, `shinyhub.schedule.persisted`, and
`process.exit.code`. Sampling follows the fleet `sample_ratio` like any other
root span (`ParentBased(TraceIDRatioBased(sample_ratio))`).

When `auto_instrument_apps` is enabled (or `[tracing] auto = true` in the
bundle), supported Python job commands use the app's instrumentation overlay,
including `auto_instrument_extra_packages`. Examples:

```toml
[[schedule]]
name = "refresh-data"
cron = "0 * * * *"
cmd = "uv run python helpers/fetch_data.py"
```

The shared bootstrap extracts `TRACEPARENT` and `TRACESTATE`, starts an active
`process.run` child span, and runs the script or module in that context. AWS
calls instrumented by botocore therefore appear beneath
`schedule.run -> process.run`. The process span covers Python execution,
whereas `schedule.run` also includes admission/lock waits and uv startup.
The SDK flushes completed spans at normal interpreter exit, including nonzero
Python exits. Forced termination can lose buffered child spans; the platform
still records the terminal schedule status.

The same bootstrap applies to native post-deploy Python hooks, with
`deploy.post_deploy_hooks` as parent. Hooks receive the shared exporter defaults
and their deployment identity, without a serving-replica attribute. Container
hooks remain skipped under the existing runtime policy. Jobs and hooks are
never retried as an instrumentation fallback: their side effects may already
have occurred. Process error spans record the exception type and a generic
status, without exception messages or stack traces.

Supported commands explicitly invoke `python` or `python3` with a script,
`-m module`, or `-c code`, directly or through `uv run`. With auto-instrumentation
enabled on a native host with a prepared project, compatible commands use the
deployed dependencies without a uv sync. Schedules with custom uv options,
such as `--locked` without `--no-sync`, `--no-dev`, or `--with`, run as declared
without ShinyHub's overlay. The declared command may still require index
access. Basic interpreter flags are retained. Shell
wrappers, explicit/venv or version-specific interpreter paths, uv script
mode, and unsupported options are passed through unchanged. `[tracing] auto
= false` opts both apps and one-shot commands out. Disabling tracing leaves
scheduled commands unchanged.

For unsupported commands or manual instrumentation, extract the environment
context in the job yourself. `TRACEPARENT`/`TRACESTATE` identify the current run
and override static per-app values. Exporter settings remain overridable:

```python
import os
from opentelemetry import trace
from opentelemetry.propagate import extract

carrier = {"traceparent": os.environ.get("TRACEPARENT", "")}
if os.environ.get("TRACESTATE"):
    carrier["tracestate"] = os.environ["TRACESTATE"]
ctx = extract(carrier)

tracer = trace.get_tracer(__name__)
with tracer.start_as_current_span("refresh", context=ctx):
    refresh_data()
```

A job run with tracing disabled has no `TRACEPARENT` set; the snippet above
still works unmodified, since `extract` on an empty carrier returns the
current (background) context and `start_as_current_span` simply starts its
own root trace.

## What ShinyHub does not do

- **No embedded OTLP receiver.** ShinyHub exports its own spans and propagates
  trace context, but it does not receive, collect, or visualise traces for
  other services. Run a collector (Tempo, Jaeger, Grafana Alloy, Honeycomb,
  etc.) and point ShinyHub and the apps at it.
- **No app-span correlation in the ring buffer.** The Traces-tab ring buffer
  is proxy-level metadata only; for full request data, follow the trace ID
  into your backend. (Server spans and the access log are correlated
  separately, as noted above.)
- **No sidecar.** The OTEL\_\* env approach uses the OpenTelemetry SDK that
  Shiny already loads, with no separate agent and no exporter binary on the host.

## Admission rejection alerts

The existing Prometheus counter
`shinyhub_admission_rejects_total{slug,reason}` records proxy admission decisions
independently of trace sampling. For refused capacity admissions, for example:

```promql
sum by (slug, reason) (
  rate(shinyhub_admission_rejects_total{reason=~"pool-saturated|render-paced|memory-pressure|cpu-saturation"}[5m])
)
```

Keep `render-deferred` separate: a wait page can re-poll several times for a
single visit, so that counter measures deferral responses rather than distinct
refused sessions.
