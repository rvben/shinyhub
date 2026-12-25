---
description: "Back up a ShinyHub server to one archive while it runs, and restore it offline: what the archive holds, what it leaves out, and how to schedule it."
---

# Backup and restore

`shinyhub backup` archives the control-plane database and the configured
local apps and app-data trees into one `.tar.gz`, and `shinyhub restore`
restores those three items. The archive alone does not rebuild a server; see
[What it leaves out](#what-it-leaves-out).

## Run both commands against the service's configuration

Both commands load the server configuration themselves, and they must resolve
the same database and storage paths the running service uses:

- Pass `--config` with the path the service uses. The packaged systemd unit
  starts the server with `--config /etc/shinyhub/shinyhub.yaml`; without the
  flag the commands read `SHINYHUB_CONFIG`, then `./shinyhub.yaml`, and a
  missing file falls back to defaults under `./data`.
- Both commands read `server.env_file`, and its values override the
  environment they inherit. One setting is the exception: if the file sets
  `SHINYHUB_RUNTIME_FARGATE_LAUNCH_TYPE`, pass it in the command's own
  environment too, or name `launch_type` on each tier. Settings the service gets from somewhere else,
  such as `Environment=` lines or an `EnvironmentFile` in the systemd unit,
  are not visible to them: set those variables for the command yourself.
- Run them as the service account (`shinyhub` in the packaged unit), from the
  service's working directory when its paths are relative. A restore run as
  root creates root-owned storage directories and, for SQLite, a root-owned
  database file that the service cannot open.
- Restore renames the current data aside and creates the new copy next to
  it, so the account needs write access to the parent directory of
  `storage.apps_dir`, of `storage.app_data_dir` and, for SQLite, of the
  database file. The two directories cannot be mount points themselves,
  because a mount point cannot be renamed: mount the volume one level up.
  Check that before you need a restore.

Backup rejects a missing or empty SQLite file. It cannot tell whether an
existing database belongs to the intended server. Check the configured
paths before running either command.

## What the archive holds

- A transactionally consistent copy of the database: a `VACUUM INTO` snapshot
  for SQLite, or a `pg_dump` for Postgres.
- The deployed application bundles under `storage.apps_dir`.
- Each application's persistent data under `storage.app_data_dir`.
- A manifest naming the ShinyHub version, the schema version, and the
  database backend that produced it.

Set `storage.apps_dir` and `storage.app_data_dir` to real directories.
Backup rejects a symlink at either root, including a broken link. A symlink
inside a tree is archived as a link, without copying its target. A directory
that has never been created can be absent, so check that any storage volumes
are mounted before starting the backup.

If you previously backed up a symlinked root, check the archive with
`tar -tzf backup.tar.gz` for the expected files under `apps/` and
`app-data/`. Older backups could succeed while omitting that entire tree.
Take a new backup with the real directories before relying on it.

## What it leaves out

- The server's configuration file, `auth.secret`, and the other files and
  environment settings the service depends on, including `server.env_file`
  when one is configured. Keep them outside both storage trees, because
  every regular file inside a tree goes into the archive, and back them up
  separately with the same care as the archive: application secrets are encrypted with a key derived from
  `auth.secret`, so a restored database cannot decrypt them without the
  secret that was in use when the backup was taken.
- Package caches outside the two trees. An application's environment can
  hold links into one, such as uv's store or an renv cache, and the links
  are restored as they were. On a host where that cache is missing, restore
  it at its original path or redeploy the application to rebuild its
  environment.
- Each application's [build cache](isolation.md#build-cache). The next deploy
  fills it again.
- Data outside the control-plane host: the data directory of a
  [remote worker](recipes/remote-worker.md), and any durable backend you
  configured for a cloud tier.
- Operating-system users and the root policy of
  [native app users](native-user-isolation.md). On a new host, provision
  those with the same IDs before starting applications.

## Take a backup

Create the destination directory once, writable by the service account:

```bash
sudo install -d -m 0700 -o shinyhub -g shinyhub /var/backups/shinyhub
```

```bash
sudo -u shinyhub shinyhub backup \
  --config /etc/shinyhub/shinyhub.yaml \
  --out "/var/backups/shinyhub/shinyhub-$(date -u +%Y%m%dT%H%M%SZ).tar.gz"
```

The server can keep serving during a backup. Do not delete applications
until the command has finished, or the archive can hold a database that
still lists an application whose files are gone. Choose a unique `--out`
path outside both storage trees and away from the SQLite database and its
recovery files. Backup verifies the archive before replacing an existing
regular file. It refuses to replace a symlink. A Postgres backup needs
`pg_dump` on `PATH`.

An interrupted process can leave a hidden `.shinyhub-*.partial` file in
the destination directory. Treat it as sensitive and incomplete. Remove
it only after confirming that no backup is still writing it.

The database in the archive has one consistent recovery point. Application
data does not: its files are copied one by one while applications can still
write them, so two files an application updates together can come back from
different moments. A single file that is rewritten in place during the copy, such as a
SQLite or DuckDB file, can also come back torn. Pause an application's
writers for the duration of the backup when a file must be internally
consistent or several files must agree with each other.

Applications can also create, grow, shrink and delete files during the copy
without stopping it. A file that grows is archived at the size it had when the
backup reached it. One that shrinks is filled up with zeros to that size, and
the backup logs a warning with its path. A file deleted before the backup
reaches it is left out.

To schedule backups, put the command in a wrapper script and run that script
from cron or a systemd timer. Do not paste the command into a crontab line:
cron treats `%` as the end of the command. Copy each finished archive off the
host.

## Restore

Restore is offline, and the server starts again only after the restored
state has been checked. The steps, in order:

1. **Postgres only: choose the target.** A Postgres restore works in place.
   It drops and recreates the tables named in the archive, so columns and
   indexes added to them later are lost, tables created since the backup
   stay, and a later view that depends on an archived table can block the
   restore. If the schema has changed since the backup, for example after an
   upgrade, create an empty database, run the restore with its DSN, and
   point the stopped server at that database afterwards.
2. **Stop the application workers.** With `server.shutdown_apps: adopt`,
   workers outside the service's control group can survive a server stop.
   Stop all applications through the API or the dashboard and confirm their
   workers have exited.
3. **Stop the server.** In a
   [high-availability](deployment/ha-data-plane.md) setup, stop every
   control-plane instance of the deployment, including any still configured
   for an old database, and keep them stopped until the restore has
   succeeded and each one points at the restored database; the
   running-server check sees only the host it runs on.
4. **Restore:**

    ```bash
    sudo systemctl stop shinyhub
    sudo -u shinyhub shinyhub restore \
      --config /etc/shinyhub/shinyhub.yaml \
      /var/backups/shinyhub/shinyhub-20260819T020000Z.tar.gz
    ```

5. **Check the restored state before starting**, if the restore succeeded:
    - SQLite: the database file is created with mode `0640`, less whatever
      the umask removes. Set the mode you intend, `0600` for an owner-only
      database.
    - Native app users: the storage roots and each application's directories
      come back owned by the service account with mode `0750`, less whatever
      the umask removes. Reapply the
      ownership and traversal permissions that
      [native user isolation](native-user-isolation.md) requires on
      `storage.apps_dir`, `storage.app_data_dir` and each application's
      directory under them.
    - Postgres with custom ownership or privileges: both dumps leave out
      grants and revocations, and the restore recreates tables and sequences
      under the role it connects as. Save those rules with each backup and
      reapply them, sequences included.
6. **Start the server with outside traffic blocked,** then redo what was
   changed since the backup: a restore brings back revoked API keys, deleted
   users, and access settings such as an application that was public at the
   time. Reopen traffic when those are back as you want them. Schedules come
   back too, and an overdue one can run as soon as the server starts; there
   is no offline way to disable one, so expect that before you start.

`restore` refuses to run while it detects a running server. `--force`
overrides that, only for a server you have confirmed stopped by other means.
The check does not see adopted workers, which is why step 2 comes first.

No current data is deleted, except the apps' [result caches](result-cache.md),
which the apps fill again. The current SQLite database and application
trees are moved aside with a `.pre-restore-<timestamp>` suffix; the
database's `-wal` and `-shm` files follow it and keep their ending, as in
`shinyhub.db.pre-restore-<timestamp>-wal`. For Postgres the current database
is first dumped to `pre-restore-<timestamp>.dump` beside the archive, and the
restore needs both `pg_dump` and `pg_restore` on `PATH`.

If the current state cannot be moved aside, nothing is restored, and what had
moved is put back; the error says so. If a restore fails after that, keep the
server stopped. An original path can then hold the previous data, nothing, or
partly restored data. The command reports the paths it moved; identify every
copy before recovering or retrying. Remove the copies once the restored server
is confirmed good.

Rehearse a restore before you need one, because an archive is only proven by
restoring it. Rehearse on an isolated host or VM, never beside production:

- Use a disposable database. A copied Postgres DSN still points at
  production, and the running-server check will not stop a restore into it
  from another host; use a separate, already created database.
- Recreate the original absolute storage paths. The restored database refers
  to each bundle by the path it had on the source server, so a rehearsal on
  the production host under scratch paths would start the production bundles.
- Keep production's container runtime and workers out of reach. A server
  started on the restored database removes managed containers it does not
  recognize.

## Snapshots before an upgrade are something else

By default, ShinyHub snapshots an existing on-disk SQLite database before it
applies pending migrations at startup, unless
`database.pre_migration_snapshot` is disabled. That snapshot holds the
database alone, without bundles or application data, and `shinyhub restore`
rejects it. Putting it back takes several steps, including removing the
migrated database's `-wal` and `-shm` files; follow
[Getting back to the older build](configuration.md#getting-back-to-the-older-build)
exactly.
