---
description: "Browse every CLI command, configure shell completion, and understand compatibility when your workstation and ShinyHub server run different versions."
---

# CLI reference, completion, and compatibility

ShinyHub's CLI is designed to remain discoverable after the first successful
deploy and predictable when a workstation and remote server are upgraded at
different times.

## Every command

This is the complete top-level list, the same one `shinyhub --help` prints.
Each command carries its own `--help` with the flags and subcommands, and
`shinyhub schema` prints the whole tree as machine-readable JSON.

Set up a workstation or a CI job:

| Command | What it does |
|---|---|
| `connect` | Connect this CLI to a ShinyHub server, through the browser or with credentials |
| `ci` | Run a command with a short-lived deployment credential from trusted CI identity |
| `login` | Authenticate with a username, password or token you already hold |
| `logout` | Sign out of the current ShinyHub server |
| `hosts` | List saved ShinyHub servers and show which one is current |
| `use` | Switch the current ShinyHub server to a saved host |
| `whoami` | Show the current login: username, role, and server |
| `completion` | Generate or install shell completions |
| `schema` | Print a machine-readable description of this CLI (clispec v0.3) |

`connect` and `login` overlap, so: prefer `connect`. It does everything `login`
does, takes the same `--username`/`--password` and a token via `--token-file`,
and adds browser authorization, which is the only way in when a server's
sign-in is SSO. It is also safe to re-run, because a saved credential that
still authenticates is reused untouched. Reach for `login` when you already
hold a credential and want it saved without any of that.

Build and ship an application:

| Command | What it does |
|---|---|
| `dev` | Develop an app locally or on an explicit remote host |
| `run` | Run a Shiny app bundle locally in the foreground |
| `doctor` | Check whether an app and remote are ready to deploy |
| `diagnose` | Inspect local Python stacks or save a private Tachyon flame graph with `diagnose python <pid>` (Python 3.15+) |
| `manifest` | Work with the bundle manifest (`shinyhub.toml`) |
| `plan` | Preview one app deployment (read-only, no changes) |
| `apply` | Apply an exact saved plan |
| `deploy` | Deploy an application or API to ShinyHub |
| `drafts` | List, preview, promote, or delete retained deployment drafts |
| `fleet` | Declaratively reconcile a fleet of apps from a manifest |

Operate what is running:

| Command | What it does |
|---|---|
| `apps` | Manage apps; use `apps restart <slug> --roll --wait` for a durable rolling restart |
| `announcements` | Manage [server announcements](announcements.md) |
| `projects` | Manage app projects (grouping) |
| `env` | Manage app environment variables |
| `data` | Manage an app's persistent data dir |
| `cache` | Clear an app's [result cache](result-cache.md) |
| `share` | Manage shared-data mounts between apps |
| `schedule` | Manage scheduled jobs for an app |
| `top` | Live CPU, memory and session usage for every app |

Run and administer the server:

| Command | What it does |
|---|---|
| `init` | Set up ShinyHub for its first run |
| `serve` | Run the ShinyHub server; use `--supervise` with the reference systemd unit |
| `status` | Inspect the local active server PID and retired generations with `--config`; supports `--output json` |
| `local-token` | Mint a short-lived announcement capability as root on the server host; see [release notices](announcements.md#host-local-release-automation) |
| `reload` | Reload the local server and acknowledge successor readiness; `--wait` allows temporary transitions before handoff; successor readiness separately waits `server.upgrade_timeout + 1m` (2m by default); see [zero-downtime upgrades](zero-downtime-upgrades.md) |
| `validate-config` | Validate server configuration before restarting; see [configuration preflight](configuration.md#validate-before-restarting) |
| `worker` | Run ShinyHub as a remote worker that joins a control plane |
| `healthcheck` | Exit successfully when a ShinyHub server is ready |
| `users` | Manage user accounts (admin) |
| `oidc-rebind-empty` | Recover a mistaken, unused OIDC provider binding offline; see [native OIDC recovery](native-oidc.md) |
| `service-accounts` | Manage non-interactive deployment identities (admin) |
| `workers` | Manage the one-use tokens that let a [remote worker](recipes/remote-worker.md) join (admin) |
| `tokens` | Manage API tokens |
| `backup` | Write a consistent snapshot of all durable state to an archive |
| `restore` | Restore durable state from a backup archive (server must be stopped) |
| `migrate-backend` | Copy all data from the current SQLite database to a fresh Postgres database |
| `rotate-secret` | Re-encrypt all at-rest secrets under a new `auth.secret` |
| `resolve-legacy-schedule-writers` | Resolve the fail-closed fence left by schedule writers from an older server |

`backup` and `restore` are the pair to reach for before an upgrade or a host
move; see [Configuration](configuration.md) for what durable state they cover.

## Go from deployment to the app

For an interactive deployment, use the complete success-to-use flow:

```bash
shinyhub deploy . --open
```

`--open` implies `--start` and `--wait`. ShinyHub waits for the deployed version
to become healthy, smoke-tests the actual `/app/<slug>/` route when the app is
public, then opens the canonical URL in the default browser. Private and shared
apps enter the normal browser sign-in flow; the CLI credential is never sent to
an app route.

A missing browser or graphical session does not turn a healthy deployment into
a failure. The command prints a copyable URL and structured JSON reports
`"opened": false`. A failed public route check does exit non-zero, but states
clearly that the deployment itself succeeded and points to the app logs.

Open an existing app without redeploying it:

```bash
shinyhub apps open sales
shinyhub apps open sales --no-browser  # SSH, containers, and scripts
```

## Redeploy without interrupting the current version

For a supported running native app, `shinyhub deploy` starts the complete new
replica pool beside the current pool, checks readiness, and only then sends new
visits to it. Existing HTTP streams and WebSockets remain attached to the old
version until they finish or the configured drain deadline expires. Tabs still
using the old version get a version-update indicator in the app switcher and
can move deliberately with **Switch now**.

Multiplex handoffs require memory for the entire replacement pool alongside the
current one, plus the configured host memory floor. For 16 replicas, budget for
16 additional replicas; the one-replica surge used by scheduled data rolls is a
separate operation. Grouped apps use the
[grouped worker handoff](deployment-plan.md#worker-isolation-and-generation-handoff).

A handoff is refused when parallel memory cannot be proved, cleanup cannot be
confirmed, the topology is unsupported, or a deploy-time producer changes shared
state. Consecutive deployments first wait a bounded period for the previous
drain outside the app operation lock. Safe metadata, resource-limit, pool-policy
and schedule changes can hand off; their effective configuration publishes with
the ready generation. Hooks, worker-layout and access-policy changes remain
stop-first. The refusal names the fields or condition and preserves the working
version. Schedule `inputs` can avoid dispatching a producer for UI-only changes.

Handoff output states the drain limit: existing sessions stay on the old worker
for at most `server.drain_timeout` (60 seconds by default) before termination
begins. Long-lived sessions can therefore disconnect even when new admissions
continue uninterrupted.

If interruption is acceptable, opt in explicitly:

```bash
shinyhub deploy . --allow-downtime
shinyhub apply release.plan --allow-downtime
shinyhub fleet apply fleet.yaml --allow-downtime
```

The flag is consent to disconnect people. An app counts as in use while a
request or WebSocket is open, while a client holds a worker of a `grouped` or
`per_session` app, and for five seconds after its last request. An app that is
not in use has nobody to disconnect, so its stop-first deployment proceeds without the flag and
the response carries `stop_first_idle: true` beside `stop_first_reason`. The
check and the removal of the old version from the routing table are one atomic
step: a session that connects while the deployment is being admitted turns it
back into a refusal with the working version still serving. A refusal that
sessions alone cause says so and names them, for example `the app is in use
(2 open connections)` or `(a request reached it in the last 5s)`, and a retry
without the flag proceeds once the app is no longer in use. Four refusals do
not depend on sessions and hold for an idle app too: insufficient capacity
(retry instead), shared data that is not known to be safe (an open producer
barrier, a pending producer repair, or a running or unrepaired schedule writer,
which the refusal names), a previous version whose processes are not yet
confirmed stopped, and any deployment on a multi-node cluster, where another
node may hold sessions this one cannot see. A previous version that is still
draining is answered as a wait, with or without the flag: a stop-first
deployment cannot replace it until it has retired.

`--allow-downtime` permits the stop-first fallback when handoff is unavailable;
it still uses handoff when safe. The fallback disconnects active sessions. Omit
the flag in CI when connected sessions must not be interrupted: insufficient
capacity or another handoff refusal then fails the deploy with the working
version still serving. `fleet apply` defaults to this behavior too. Omitting the
flag protects sessions, not continuous availability: an app that is not in use
still deploys stop-first, so a visitor arriving during that startup sees the
loading page until the new version is ready.

After an interrupted cleanup, ShinyHub retains the old process
identity for startup recovery and defers another handoff until cleanup is
confirmed.

Running, sleeping, waking, deploying, and degraded apps follow the same launch
behavior as the dashboard. Sleeping apps wake through the route. Stopped,
crashed, and never-deployed apps are not launched; the CLI gives the exact
start, log, or deploy command that resolves their state. `--output json` always
includes `url`, `opened`, and the observed `app_status`.

## Install shell completion

The installer detects zsh, bash, fish, or PowerShell from the current shell:

```bash
shinyhub completion install
```

Or name the shell explicitly, which is useful from setup scripts or an unusual
terminal environment:

```bash
shinyhub completion install zsh
shinyhub completion install bash
shinyhub completion install fish
shinyhub completion install powershell
```

Installation is per-user and safe to rerun. Bash, zsh, and PowerShell receive
one clearly marked source block in their normal startup file. Fish uses its
native completions directory and needs no startup-file edit. Existing file
permissions and all content outside ShinyHub's marked block are preserved.

Preview the exact paths without changing anything:

```bash
shinyhub completion install --dry-run
```

Start a new shell after installation, or follow the printed one-line reload
instruction. Completion includes commands and flags plus locally saved host
aliases and URLs for `shinyhub use` and `--host`. Host suggestions are read from
the credentials file without network access, and credentials are never emitted.

Remove only the files and marked block managed by ShinyHub:

```bash
shinyhub completion uninstall
```

Package maintainers can still generate a script without installing it:

```bash
shinyhub completion zsh > _shinyhub
shinyhub completion bash > shinyhub.bash
shinyhub completion fish > shinyhub.fish
shinyhub completion powershell > shinyhub.ps1
```

## Understand client/server compatibility

Every current server advertises an integer `protocol_version` from the
unauthenticated `/api/server-info` endpoint. The protocol changes only for an
incompatible API contract. Additive features use capability flags, allowing a
newer CLI or server to keep the common command set working safely.

`shinyhub connect` checks compatibility before it authorizes or verifies a
credential. `shinyhub doctor --remote` exposes the same decision as a dedicated
`version-compatibility` check.

| Situation | Behavior |
|---|---|
| Same release line, including patch drift | Compatible; no upgrade warning |
| Older CLI, compatible newer server | Continue; suggest upgrading the CLI |
| Newer CLI, compatible older server | Continue with capability-gated features; suggest upgrading the server |
| Server protocol newer than the CLI understands | Stop before an authenticated request; upgrade the CLI |
| Legacy server without a protocol field | Continue through capability negotiation and report the uncertainty |

Before ShinyHub 1.0, the minor version defines a release line because minor
releases may contain compatibility changes. Starting at 1.0, the major version
defines it. The explicit protocol remains authoritative in either case.

The connection's JSON result includes `cli_version`, `server_version`,
`protocol_version`, and `compatibility`, so automation can record the decision
without parsing prose.

Ordinary `shinyhub connect <url>` is idempotent. It validates an existing saved
credential first and returns `status: current` without browser authorization or
key rotation when that credential is usable. Explicit command-line credentials
take precedence over `SHINYHUB_TOKEN`, which takes precedence over the saved
credential. Only a rejected saved credential falls through to authorization;
network, rate-limit, and server failures remain errors. `--refresh` is the
explicit exception and always rotates through browser approval.

On a workstation, run `shinyhub connect <url>` or
`shinyhub login --browser --host <url>`. Select **Connect CLI** in the browser to finish
sign-in. The browser sends the approval to a temporary listener on your own
computer. For SSH, another device, or a headless terminal, use
`shinyhub connect <url> --no-browser` and enter the verification code shown by the CLI on the
server's tokens page. Servers that only support device pairing also use that
code flow.

## Keep workstation credentials healthy

The server reports safe metadata about the credential used for each identity
request: its type, optional name, creation time, prior last use, and expiry. It
never returns the credential value or hash. Inspect it directly with:

```bash
shinyhub whoami
shinyhub whoami --output json
shinyhub doctor --remote
```

Doctor warns when 14 days or less remain. Rotate a saved workstation credential
through the same browser pairing flow without waiting for an outage:

```bash
shinyhub connect --refresh
# remote terminal:
shinyhub connect --refresh --no-browser
```

The new credential must authenticate before the owner-only credentials file is
atomically replaced. Other hosts and the current alias are preserved. ShinyHub
then revokes the old API key; if only that cleanup fails, the new credential is
kept and the command provides a manual revocation command. `--refresh` ignores
`SHINYHUB_TOKEN` by design so an inherited CI secret cannot be written into the
workstation store.

## Upgrade the side that is behind

For the Python-distributed CLI:

```bash
uv tool upgrade shinyhub
# or, when installed into a Python environment:
python -m pip install --upgrade shinyhub
```

For another installation method, upgrade through the same package manager or
release artifact used originally. Upgrade the server through its existing
deployment mechanism. Then verify the result without changing remote state:

```bash
shinyhub --version
shinyhub doctor --remote
```

Version warnings do not make Doctor fail when the advertised protocol is still
compatible. An unsupported protocol is a blocker because guessing across a
breaking API boundary would be less useful, and less safe, than stopping with
the exact upgrade command.

## Maintain the release contract

Before a release, run the complete long-lived CLI gate:

```bash
make test-cli-release-contract
```

It combines two independent test groups:

- `make test-cli-compatibility-e2e` downloads two exact, checksum-pinned
  releases. The `previous` lane is the immediate predecessor and runs the full
  bidirectional upgrade journey: each released/current CLI connects to and
  deploys against the other server. The deliberately older `legacy` lane runs
  the same journeys while also proving that a server without
  `protocol_version` remains safely capability-gated.
- `make test-shell-completion-e2e` installs, loads, reinstalls, and uninstalls
  completion in real Bash, zsh, fish, and PowerShell processes. Set
  `SHINYHUB_COMPLETION_SHELLS="bash zsh"` for a smaller local subset.

The immediate compatibility baseline lives in
`testdata/compatibility/previous-release.txt`; advance it and add the new
release's published checksum manifest before the next release. The stable
no-protocol baseline lives separately in `legacy-release.txt` and changes only
when the legacy contract itself is deliberately retired or replaced. Never
regenerate either binary from a tag: the gate intentionally tests the artifacts
users actually installed.

The required `/api/server-info` shape for each protocol is recorded in
`internal/protocol/testdata/server-info-vN.json`. Additive response fields do
not require a bump. Removing a required field or changing its JSON type does:
increment `protocol.CurrentVersion`, add the new fixture, and keep the previous
fixture as the historical contract. CI fails if the implementation and the
declared fixture diverge.


## See and end uses of an app's data

Mounting an app's data into another takes managing both apps, because everyone
who can change the second app can then read those files. A mount stays when the
person who made it loses access, so the managers of the source app can list the
apps that use its data and end a mount, also of an app they do not manage:

```bash
shinyhub share consumers warehouse
shinyhub share revoke warehouse forecast --restart
```

`share revoke <source> <consumer>` removes the same mount as
`share rm <consumer> <source>`, under the rules below.

## Remove shared data safely

Unmounting stops the app's existing processes before removing access to the
source files. A running app requires explicit restart consent:

```bash
shinyhub share rm forecast warehouse --restart
```

Active sessions disconnect. Stopped and hibernated apps stay dormant. Finish or
cancel active scheduled jobs before adding or removing shared mounts. If a
worker cannot confirm shutdown, the mount remains configured and the command
returns an error. If removal succeeds but restart fails, the command reports
both outcomes and leaves the app stopped; start it after resolving the error.
The source app's files are preserved.
