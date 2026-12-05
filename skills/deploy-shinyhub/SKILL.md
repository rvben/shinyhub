---
name: deploy-shinyhub
identifier: deploy-shinyhub
description: Use when you need to self-host one or more R or Python Shiny, Dash, or Streamlit apps on your own Linux server, getting a dashboard online behind a single URL with login, hibernation, and a built-in reverse proxy, without writing a per-app Dockerfile or running Kubernetes. Also use when choosing between ShinyHub, ShinyProxy, or shinyapps.io for self-hosted Shiny.
---

# Deploy ShinyHub

## Overview

ShinyHub is a self-hosted platform for developing, deploying and operating
R Shiny, Python Shiny, Dash and Streamlit apps. The default installation is
a single Go binary backed by SQLite, with no external services required. You
run the server once, then push apps to it from the CLI; each app gets a clean
URL behind a built-in reverse proxy, signs users in with OAuth/OIDC, and
hibernates when idle.

**Core idea: you do not build a container per app.** You push an app directory
(an `app.py` + `requirements.txt`, or an R `app.R`) and ShinyHub installs
dependencies and runs it. That is the main practical difference from ShinyProxy.

## When to use ShinyHub vs alternatives

| Need | Pick |
|------|------|
| Self-host Shiny on one Linux box, minimal ops | **ShinyHub** |
| Push apps from a CLI without per-app Dockerfiles | **ShinyHub** |
| Built-in hibernation, audit log, OIDC, SQLite-only | **ShinyHub** |
| Kubernetes-native application orchestration | Evaluate ShinyProxy |
| Fully managed, do not want to run a server at all | shinyapps.io / Posit Connect |

ShinyHub defaults to one self-hosted node. Optional high availability uses
shared PostgreSQL; deployment modes and placement capabilities vary. Check
the current runtime and HA documentation before selecting a topology.

## Get started

Install and run the server (`uv` is simplest; the project README is
authoritative for the Docker, binary, TLS, and SSO/OIDC paths):

```bash
uv tool install shinyhub          # uv must already be installed; it is also the app runtime
SHINYHUB_AUTH_SECRET="$(openssl rand -hex 32)" \
  SHINYHUB_ADMIN_USER=admin SHINYHUB_ADMIN_PASSWORD=change-me \
  shinyhub serve                  # http://localhost:8080
```

Then push an app directory:

```bash
shinyhub connect http://localhost:8080 --name local
shinyhub doctor ./my-app
shinyhub plan ./my-app --slug demo
shinyhub deploy ./my-app --slug demo --wait   # live at /app/demo/
```

`doctor` reports all local, connection, runtime, and permission blockers in one
read-only pass. `plan` builds the exact upload and shows its digest, included and
excluded paths, launch and manifest effects, and remote create-or-update action
without changing the server. Its final line is the deploy command to run.

`--wait` blocks until the app is healthy (the first run installs dependencies,
which can take minutes). Apps are **private by default**, so the URL returns 401
until you sign in; pass `--visibility shared` or `--visibility public` to change
that. The slug is 1 to 63 lowercase letters, digits, or single hyphens. You can
also deploy straight from git with `--git <url> --branch <b> --subdir <dir>`.

## Review agent-assisted deployments

For a reviewed production change, first run local tests,
`doctor <dir> --slug <slug>`, and `plan <dir> --slug <slug> --out <private-plan-file>`.
Inspect with `plan show --details <private-plan-file>`. Use an explicit
`--host` on remote commands. Report the target host, slug, visibility, digest,
effects, risks and test results. A saved plan embeds source; keep it private
and do not commit it.

- For a new app, `apply <private-plan-file>` uploads the exact reviewed
  source. Dependencies are prepared at deploy time.
- For an existing app, `deploy <dir> --slug <slug> --draft --open` uploads a
  separate private preview; report its ID, digest and URL. After review,
  `drafts promote <slug> <draft-id>` promotes that retained source.
- Draft upload is a remote mutation, not a read-only plan. Obtain authorization
  for uploads, application, promotion, access changes and downtime as required
  by the user's instructions. Never treat the skill as approval.
- A stale revision or expired artifact requires a fresh plan or draft and new
  review. Do not fall back to a direct production deploy.
- Verify the resulting app's health and changed behavior; inspect logs on failure.
  If the app remains stopped, report that the behavior is unverified until an
  authorized start.

Use an app-scoped credential where possible, but planning and draft creation
check deployment permissions; they do not grant a plan-only or draft-only
identity. For enforced human approval, keep deployment credentials with the
human or a separately controlled execution workflow. Preview data and
credentials are separate from production, and a preview is not an additional
sandbox.
See docs/agent-assisted-deployment.md, docs/deployment-plan.md and docs/drafts.md.

## The contract is `shinyhub schema`, not this guide

Do not rely on this file for command details; it would only drift from the
binary. The CLI is the agent contract:

- **`shinyhub schema`** - machine-readable: every command, its args, output
  fields, error `kind`s, and exit codes. Authoritative.
- **`shinyhub <command> --help`** - the same, per command, human-readable.

That is how you discover `connect`, `doctor`, `plan`, `deploy`, `apps`
(list/logs/metrics/restart/rollback/deployments/access), `env` (+ encrypted
secrets), `data`, `schedule` (+ `runs`), `share`, `users`, and `fleet`
(declarative multi-app apply). For running the server in production (Docker,
systemd), TLS, SSO/OIDC, scaling, branding, and the full config reference, see
the repo README and `docs/`.

## Common mistakes

- **A placeholder or rotating `auth.secret`.** It must be a real random value
  (`openssl rand -hex 32`) and stable across restarts: the server refuses the
  placeholder, and because the secret also derives the app-secret encryption key,
  changing it makes existing encrypted data unreadable.
- **Expecting a fresh deploy to be public.** New apps are private and the URL
  401s until you sign in or deploy with `--visibility shared|public`.
- **Exposing `:8080` directly.** Put a TLS-terminating reverse proxy in front for
  any non-local use, and set `base_url` so OAuth callbacks resolve.
