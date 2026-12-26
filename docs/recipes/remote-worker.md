---
description: "Add a second host as a remote Docker worker over Tailscale, with mTLS end to end, so a deployment tier runs its containers there."
---

# Join a remote Docker worker over Tailscale

This walks through adding a second host as a ShinyHub remote Docker worker so a
deployment tier runs its containers there. The data plane is mTLS end to end:
the control plane signs the worker a short-lived, node-bound client certificate
at join, and the app container's port stays bound to `127.0.0.1` on the worker
(only the agent's mTLS tunnel is exposed off-host).

## How the pieces connect

A control plane with the worker API enabled exposes three listeners:

- the user/API server (`server.port`), where you and the dashboard talk to it,
- the worker-facing mTLS API (`worker.listen_addr`), where workers register,
  heartbeat, and fetch their certificates,
- each worker's data-plane tunnel (`--advertise-addr`), which the control plane
  dials to route user traffic into the worker's containers.

A worker connects out to `worker.listen_addr`, so that is the URL you pass as
`--server`, not the user-facing `server.port`. The control plane dials back to
the worker on `--advertise-addr`, so that address must be reachable from the
control plane. Tailscale gives both hosts stable, routable IPs that satisfy
both directions.

## Prerequisites

- Tailscale up on both hosts (`tailscale status` lists each other).
- Docker installed and running on the worker host.
- The control plane's worker API reachable from the worker over Tailscale.

## 1. Enable a remote tier and the worker API on the control plane

In the control plane's `shinyhub.yaml`:

```yaml
runtime:
  mode: native
  tiers:
    - name: local
      runtime: native
    - name: remote
      runtime: remote_docker
worker:
  enabled: true
  join_token_file: /etc/shinyhub/join-token
  ca_dir: /var/lib/shinyhub/ca
  listen_addr: 0.0.0.0:8443
  advertise_hosts:
    - <control-plane-tailscale-ip>
```

Write a join token, then restart the control plane:

```bash
head -c 32 /dev/urandom | base64 > /etc/shinyhub/join-token
```

On first start with `worker.enabled`, the control plane generates its internal
CA under `ca_dir`. The worker must trust that CA at join (step 2). Copy
`<ca_dir>/ca-cert.pem` to the worker host, or read it from `ca_dir` if both
roles share a filesystem.

## 2. Start the worker on the second host

Point `--server` at the control plane's worker API listener, advertise the
worker's own Tailscale IP, and pin the control plane's CA with `--ca-file`:

```bash
shinyhub worker \
  --server https://<control-plane-tailscale-ip>:8443 \
  --token "$(cat /path/to/join-token)" \
  --advertise-addr <worker-tailscale-ip>:9443 \
  --tier remote \
  --ca-file /path/to/ca-cert.pem \
  --data-dir /var/lib/shinyhub/worker
```

`--ca-file` is required for the internal self-signed CA; omit it only when the
worker API is fronted by a publicly trusted certificate. The worker
self-registers, receives a node id and a node-bound certificate, and begins
heartbeating. The worker log prints `worker joined control plane` once it is up.

## 3. Deploy onto the remote tier

Create the app, place replicas on the remote tier, then deploy the bundle. With
`SHINYHUB_HOST` and `SHINYHUB_TOKEN` (or `SHINYHUB_DEPLOY_TOKEN` on the control
plane) set:

```bash
# Place two replicas on the remote tier.
curl -fsS -X PATCH "$SHINYHUB_HOST/api/apps/myapp" \
  -H "Authorization: Token $SHINYHUB_TOKEN" -H "Content-Type: application/json" \
  -d '{"placement":{"remote":2}}'

# Deploy; --wait blocks until the replicas are healthy. First-run dependency
# installs inside the container can take minutes.
shinyhub deploy ./myapp --slug myapp --wait --wait-timeout 300
```

Verify:

- The worker logs a single `bundle: pulled` line. The bundle cache dedups the
  second replica's start, so only one pull happens regardless of replica count.
- `https://<control-plane>/app/myapp/` serves the app, with traffic routed
  through the worker's mTLS tunnel into the `127.0.0.1`-bound container.

## 4. Verify failure behavior

- **Control-plane restart:** restart the control plane. It re-adopts the running
  replicas from the worker's container inventory (`recovery: re-adopted remote
  replica` in the control-plane log) and routing survives the restart.
- **Worker loss:** stop the worker process. Once its heartbeat goes stale
  (90s timeout, swept every 30s) the control plane marks the worker down and its
  replicas `lost` (`worker monitor: replica lost`), and removes them from
  routing. With no live replicas the app's URL serves the loading page instead
  of the app until a redeploy re-places it on a live worker.

## Revoke a worker

Revoking a worker (`POST /api/workers/<node-id>/revoke`, or **Workers** in the
dashboard) ends its traffic and refuses its certificate. Another hub instance, or
a hub process that is draining after a reload, follows within a few seconds. The
exception is a process that keeps sessions alive with `reload_sessions: preserve`:
sessions it already had on that worker last until they close or reach
`max_retired_lifetime`; restart the hub to end them at once. Revoking does not take back
the join token. A machine that still has a valid token can enroll again as a new
worker, once its certificate has expired (within the hour) or as soon as its
data directory is removed.

To keep a machine out:

1. Replace the token in `join_token_file` (one token per line, every line is
   accepted) and restart the hub. The hub reads the file at startup, so a removed
   token stays valid until that restart.
2. Revoke the worker.
3. Give the new token to the workers that stay. They keep working on the
   certificate they have, but need a valid token to enroll again after being
   offline for longer than that certificate lasts.

## Notes

- Worker data under `--data-dir` is node-local and is not replicated.
  Cross-node shared mounts are rejected at deploy time, so an app's data always
  lives on the same node as the app.
- A data directory on a worker belongs to one app. Deleting an app has every
  worker that is up delete the app's files. A worker that is offline at that
  moment, or does not answer in time, keeps them until an app with the same slug
  starts on it; that app gets an empty directory and the old files are removed.
  To free the space sooner, delete `<data-dir>/app-data/<slug>` on the worker
  yourself.
- A worker can download only the bundles of apps the control plane told it to
  run, within ten minutes of the start or job that needs them.
- App bundles are cached in `<data-dir>/bundles`. The worker checks the cache at
  startup and every hour, and removes a bundle that no container uses and that
  was last used more than seven days ago. An app that starts again after that
  gets its bundle from the control plane as on its first start, and installs its
  dependencies again. If the worker cannot ask Docker what its containers mount,
  it removes nothing and logs why.
- The worker's certificate is short-lived and renewed on heartbeat, so a worker
  that is offline past its certificate lifetime re-establishes trust on rejoin.
- `make test-remote-e2e` tests deployment, bundle deduplication, tunnel routing,
  restart recovery and worker loss on a single host. Use a local Docker Unix
  socket and keep other ShinyHub workloads off that daemon for the entire run.
  The worker can adopt existing replicas at startup, so the test refuses to
  start if it finds any ShinyHub-managed containers, including stopped ones.
  Diagnostics and cleanup select only managed containers with the test's
  unique app slug.

## Troubleshooting

In **Workers**, open **Connection details** to compare the node ID and address
with the worker's startup log. Search accepts names, node IDs, addresses, tiers,
and versions. A tier is the deployment target used to place app replicas.

- **Offline:** check that the worker process is running, then inspect its log for
  heartbeat, connection, or certificate errors. Verify that the worker can reach
  the hub's `worker.listen_addr` and trusts its CA. Heartbeats travel from the
  worker to that listener; the advertised address is the reverse route for app
  traffic, so check both directions if apps remain unreachable.
- **Joining:** registration succeeded, but the hub has not received a heartbeat.
  Check the worker log and its connection to the worker API listener.
- **Revoked:** the hub refuses this worker's certificate. That alone does not
  keep the machine out; see [Revoke a worker](#revoke-a-worker).
- **Clock ahead:** check time synchronization on both hosts before comparing
  heartbeat ages or investigating certificate validity.

The dashboard displays the last loaded inventory during a connection failure.
Its heartbeat ages continue advancing, but statuses cannot be confirmed until a
refresh succeeds. Exact heartbeat times include the browser's local time zone.
