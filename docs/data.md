---
description: "Give each app a persistent directory that survives redeploys, for the Parquet, DuckDB, and SQLite files it reads and writes."
---

# Persistent Data Dir

Every deployed app gets its own directory at `<storage.app_data_dir>/<slug>/`.
Use it for files the app reads (Parquet, DuckDB, SQLite) and for data the app
writes (uploads, session state). For configuration and secrets, use
[environment variables](environment.md) instead. Computed results that can be
thrown away belong in the [result cache](result-cache.md), which does not count
against the quota.

## How the app sees it

The path is exposed to the app process two ways:

- `SHINYHUB_APP_DATA` env var (absolute path).
- `./data/` symlink inside the app's working directory (or, under
  `runtime.mode: docker`, a bind mount to `/app-data` plus a `<workdir>/data`
  symlink).

The data dir survives deploys, restarts, and rollbacks. It is removed only when
the app itself is deleted. Recreating an app with the same slug starts with a
fresh, empty data dir, also on a [remote worker](recipes/remote-worker.md) that
was offline when the app was deleted.

## Pushing data

Deploy bundles must not contain a `data/` entry: the server rejects any bundle
whose first path segment is a file, directory, or symlink named `data` (a 422
with the offending path). Push data in separately:

```bash
shinyhub data push <slug> ./seed.parquet
shinyhub data push <slug> ./big.csv --dest datasets/2026.csv --restart
shinyhub data ls   <slug>
shinyhub data rm   <slug> stale.csv
```

The same operations are available from the UI under **Settings -> Data**. An
empty file, such as a `_SUCCESS` marker, can be pushed like any other. In the
API, `PUT` needs a `Content-Length`, which may be `0`; a chunked upload is
refused with `411`.

## Reading data back

`data pull` saves the file in the current directory using the last part of the
remote path. Use `--dest` to choose another location.

```bash
shinyhub data pull <slug> datasets/2026.csv
shinyhub data pull <slug> seed.parquet --dest /tmp/check.parquet
shinyhub data pull <slug> seed.parquet --dest - | sha256sum
```

By default, `data pull` refuses to overwrite an existing destination, including
a dangling symlink or a file created while the download is in progress. Pass
`--force` to allow replacement. The CLI downloads to a temporary file in the
destination directory first, so an interrupted transfer leaves any existing
file intact even with `--force`. A pull requires an HTTP 200 response. An
empty file is valid, but the CLI rejects a partial response (206) or a
response with no content (204).

To verify a restore, compare the SHA-256 digest reported by `data pull` with
the digest from the original `data push`. Matching names and sizes in
`data ls` alone cannot confirm the contents.

With `--dest -` the file's bytes are the only thing on stdout and the summary
goes to stderr, so piping into a checksum stays clean. A stream can contain
partial data if the transfer fails. Check the exit status of `data pull`
before trusting the digest.

## Authorization

`PUT` and `DELETE` on `/api/apps/:slug/data/*path` require app `manager` rights
or platform `admin` / `operator`. So does `GET /api/apps/:slug/data/*path`,
the single-file download: contents sit with the same permission that can
overwrite or delete them.

`GET /api/apps/:slug/data` (the listing) is deliberately looser: it requires the
app's owner, an explicit member (any role), or a platform admin / operator.
**Public or shared visibility alone is not enough**: file listings can leak
business intent (`q4-revenue.parquet`) and are kept off the public surface even
when the app itself is public. An explicit viewer-member can therefore see that
`q4-revenue.parquet` exists and how big it is, but cannot read what is in it.

Mounting an app's data into another app requires managing both, since the code of
the second app can then read every file. Managers of the source app can list and
end those mounts; see
[sharing data between apps](schedules.md#sharing-data-between-apps).

Downloads are recorded in the audit log as `data.pull`. It is the only data
action that changes nothing and is audited anyway, because the trail is there to
answer who saw an app's data, not only who altered it.

Files are always served as `application/octet-stream` with `nosniff` and an
attachment disposition. The dashboard is served from the same origin, so an
uploaded `.html` or `.svg` rendered inline would execute as the dashboard.

## Quota

`storage.app_quota_mb` caps the combined on-disk footprint of the app's deploy
bundles (including retained versions and their runtime environments) plus its
data dir. Allow headroom for retained versions and the next deployment. The
app's [build cache](isolation.md#build-cache) counts too, but it never causes a
refusal: ShinyHub drops it when a deployment or an upload needs the room. While a
build is using the cache it stays, and is left out of the count. The
check runs on every deployment upload and data `PUT` and is
overwrite-aware: replacing a 100 MB file with a 50 MB one always succeeds. An
empty file adds nothing and is accepted even when the app is over its quota.
Set it to `0` to disable.

When publication fails, ShinyHub removes the rejected upload's archive and
extracted files once it confirms the workers have stopped. If a backup or
scheduled job still needs the files, ShinyHub retries cleanup before the next
deployment's quota check. Files retained for recovery still count toward the
quota. Deployment history stays available after cleanup.

## Concurrent writes

The persistent dir is safe for any number of concurrent **readers**. For
concurrent **writers**, use a real database (Postgres or MySQL); local SQLite
or DuckDB in read-write mode does not survive multi-process writes.
