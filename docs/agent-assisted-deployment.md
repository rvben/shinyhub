---
description: "Use a coding agent to build and validate a dashboard, review its exact deployment plan or private preview, and approve promotion yourself."
---

# Agent-assisted deployment

Coding agents can build, test and deploy dashboards using the same ShinyHub
CLI as developers. No model credentials or MCP server are needed for
deployment. The agent needs a locally installed CLI, access to the source,
and an appropriately scoped ShinyHub identity.

A useful division of responsibility is to let the agent prepare the work and
let a human authorize the production change. Instructions are not access
controls: give the agent only the permissions it needs, and enforce
production authorization outside its prompt.

## 1. Develop and review locally

For a concrete example, clone the repository and use
[Operations pulse](https://github.com/rvben/shinyhub/tree/main/examples/agent-shiny-demo),
a Python Shiny app with synthetic metrics and typed assistant tools.

From the repository root:

```bash
make test-agent-reference
shinyhub run examples/agent-shiny-demo
```

The example runs without a model provider. Change the reporting period,
inspect its target checks and try the read-only agent tool. The report uses
the same computations as the dashboard. See the
[agent tools recipe](recipes/agent-tools.md) to configure optional chat.

Ask your coding agent to inspect `shinyhub schema` and the relevant command
help rather than guess flags or parse formatted tables.

## 2. Prepare a reviewable change

Connect to the intended server if you have not already done so. Set
`hub` to its saved host name (here `local`) and use it for every remote command:

```bash
hub=local
plan_file="$(mktemp -d)/operations.plan"
shinyhub --host "$hub" doctor examples/agent-shiny-demo --slug operations-pulse
shinyhub --host "$hub" plan examples/agent-shiny-demo --slug operations-pulse \
  --visibility private --out "$plan_file"
shinyhub plan show --details "$plan_file"
```

Planning is read-only, but the CLI checks that the identity can manage the
existing app or create the new one. It is not a separate plan-only permission.
For hard separation of duties, have the authorized human run the remote
plan as well as apply; the agent can still develop and test locally.

Check the host, slug, visibility, included files, bundle digest, runtime,
manifest effects and availability implications. The plan contains source;
keep it private and outside version control.

For a new application, have an authorized human apply the reviewed plan:

```bash
shinyhub --host "$hub" apply "$plan_file"
```

Applying the plan uploads the embedded source bytes, not whatever is
currently in the source directory. Dependencies are prepared at deploy time;
use dependency lockfiles when reproducible builds are required. If the target
changed or the plan expired, prepare and review a new plan. See [plan and apply](deployment-plan.md).

## 3. Review an update in a private preview

For an existing application, a deployment draft offers a running preview
rather than just a source plan. After making and testing a change, upload
the source only when authorized:

```bash
shinyhub --host "$hub" deploy examples/agent-shiny-demo --slug operations-pulse --draft --open
shinyhub --host "$hub" drafts list operations-pulse
```

Give the reviewer the returned draft ID, content digest and preview URL.
Preview credentials and data are separate; use synthetic or approved sample
data. Check the ordinary UI as well as the agent tool. The preview is not an
extra security sandbox, so inspect untrusted app code before running it.

Have a human with production management permission review the preview,
then promote the same draft ID:

```bash
shinyhub --host "$hub" drafts promote operations-pulse <draft-id>
shinyhub --host "$hub" apps show operations-pulse
shinyhub --host "$hub" apps logs operations-pulse --no-follow
```

For a running app, open the actual production application and verify the
changed behavior. Promotion checks the reviewed source digest and captured
production revision; it can rebuild dependencies. Do not add downtime consent or
bypass a stale revision without a fresh decision. If the app was stopped,
normal promotion preserves that state. Report that the user-facing change
has not yet been verified; start it only with separate authorization.

Draft creation itself requires production app management permission. A
manager able to upload a draft can also deploy directly in ordinary
configurations. Reviewer grants do not allow promotion. If independent
approval is required, keep the deployment-capable credential with the human
for all remote operations, or enforce the allowed operations through a
separately controlled execution workflow. See [deployment drafts](drafts.md) for restrictions,
expiry, cleanup and rollback.

## 4. Give the agent a repeatable procedure

An example task for a coding agent:

> Make the requested change to Operations pulse, run the tests and verify
> the app locally. Inspect the ShinyHub schema. Prepare a read-only deployment
> plan targeting operations-pulse on the selected host. Report the exact
> target, digest, test results and warnings. Do not upload, apply, promote,
> change access, or accept downtime until I authorize that operation.

For deployments in CI, use [trusted publishing](trusted-publishing.md)
where supported, or an app-scoped service account. Do not copy an
administrator's credential into the agent's instructions or repository.

## Dashboard authoring benchmark

In a local benchmark, Claude Code (Opus 5.5) and Codex (GPT-6.2 Astra) each
worked independently on the same three jobs in both Python Shiny and R Shiny.
Each session received a synthetic meter dataset, an authoring brief, local
documentation, installed runtimes and a tool that submitted its workspace as
a private ShinyHub draft. Both clients used medium effort.

| Job | Independent acceptance check |
| --- | --- |
| Build a dashboard from a CSV | Switch months in a browser and verify the total and signed month-over-month change, including zero and unavailable readings. |
| Extend an existing dashboard | Check the new mean and existing total on the page and through both registered analytical tools, as an authorized viewer and a viewer without access. |
| Repair a working dashboard with a calculation defect | Verify the previous-calendar-month calculation. Restore the original fixed-month mistake and check that the authored regression test fails on the wrong value. |

All 12 jobs produced private preview handoffs and passing tests. Independent
checks on the original CSV and a second CSV with different values passed for
all 12 apps on desktop and mobile. The four change jobs also passed instance
MCP discovery, invocation and access checks for both analytical tools.
Eleven handoff drafts exactly matched the final bundle digest. The remaining
draft contained four pytest cache files removed after preview. Its application
files matched byte for byte.

Across the
four repair jobs, restoring the defect made all four regression suites fail.
On one change job the first preview revealed a missing unit label. The agent
added the label and verified the second preview without a human hint.

Median elapsed time to handoff was 101 seconds for Opus and 135 seconds for
Codex across six jobs each. Times include test and preview work. Concurrent
trials shared a workstation, and some sessions waited for the disposable
server's rate limits. The briefs specified the output IDs and metric rules.
This exercise covers scoped authoring with an installed SDK and a prepared
draft action. Production onboarding and open-ended visual design remain
unmeasured.
