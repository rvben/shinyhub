---
description: "How ShinyHub compares with ShinyProxy, Posit Connect, and a hand-built Docker Compose setup, including where each of the others is the better choice."
---

# ShinyHub compared with ShinyProxy and Posit Connect

This page compares four ways to host Shiny, Dash, or Streamlit applications
yourself: ShinyHub, ShinyProxy, Posit Connect, and a Docker Compose stack
assembled by hand. It describes how they differ and says plainly where one of
the others fits better.

The facts about ShinyProxy and Posit Connect come from their own documentation
as read on 7 December 2026, for ShinyProxy 3.2.5 and Posit Connect 2026.11.1.
ShinyHub is described as of 0.26.3. Products change, so check the linked
[sources](#sources) before you decide, and
[open an issue](https://github.com/rvben/shinyhub/issues) if something here is
out of date.

## The short version

- **Choose ShinyHub** when you have a Linux host and a set of applications, and
  want deploys, logins, access control, logs, and rollback without running
  Kubernetes, a JVM, or a database server, and without paying a license fee.
- **Choose ShinyProxy** when each user needs a dedicated container for an
  application, when your platform is Kubernetes, or when you need LDAP or SAML
  built in.
- **Choose Posit Connect** when you publish more than applications (Quarto,
  R Markdown, Jupyter, scheduled email reports, pins), or when you need a
  vendor with a support contract or a managed service.
- **Stay on Docker Compose** when you have two or three applications that
  rarely change and one person who is happy to maintain the stack.

## At a glance

| | ShinyHub | ShinyProxy | Posit Connect |
| --- | --- | --- | --- |
| License | MIT | Apache-2.0 | Proprietary, three tiers |
| Price | Free | Free | Not published; contact sales |
| Commercial support | On request from the maintainer | Available from the vendor | Included |
| Managed service | None | None documented; the vendor offers assisted deployment | Posit Connect Cloud, a separate hosted product with its own plans |
| What you run | One Go binary and a SQLite file; for native apps, `uv` or R on the host | A Java 21 application and a container backend | Connect and the runtimes your content uses; Postgres for containerized and multi-server installs, plus shared storage for load balancing or Kubernetes execution |
| How an app is packaged | Source bundle | Docker image | Source bundle |
| Where apps run | Host processes or Docker for R and Python; AWS ECS (Fargate or EC2) for Python; Scaleway Serverless for Python, or R with a custom runner image | Docker, Docker Swarm, Kubernetes, AWS Fargate | Processes beside the Connect server; separate Kubernetes jobs on the Advanced tier |
| Default session model | Users share an app's workers | One container per user for each app | Users share an app's processes |
| Deploy history and rollback | Yes, to a retained deployment | Not documented | Yes, to a retained bundle |
| Built-in login | Password, GitHub, Google, OIDC, proxy headers | LDAP, OIDC, SAML, password, web service, proxy headers | SAML, OIDC, LDAP, PAM, Kerberos, password, proxy headers |
| Scheduling | Cron commands per app, not on Scaleway Serverless | Not documented | Scheduled rendering of reports and scripts, with optional email |
| Documents and notebooks | No | Quarto, R Markdown, Jupyter, and Zeppelin served as containerized apps | Quarto, R Markdown, Jupyter |
| Load-balanced servers | Yes, with shared Postgres, bundle storage every instance can read, and apps on off-host workers | Yes, with Redis | Yes, with Postgres and shared storage, Enhanced tier and up |

"Not documented" means the product's documentation describes no such feature;
it is an inference from absence, not a statement by the vendor.

## ShinyProxy

[ShinyProxy](https://shinyproxy.io/) is an open-source Java application from
Open Analytics. By default it starts a container for each user who opens an
application and proxies that user to it.

### Where ShinyProxy is the better choice

- **A container per user.** It is the default, so each user's instance of an
  application has its own process tree and filesystem. On a single node,
  ShinyHub can give each browser its own worker process (tabs in one browser
  share it), but its native runtime is not a security boundary between
  tenants who do not trust each other. See
  [Isolation](isolation.md#do-not-run-mutually-untrusting-tenants-on-the-native-runtime).
- **Kubernetes.** ShinyProxy runs applications as pods and ships an operator
  for running ShinyProxy itself. ShinyHub has no Kubernetes backend.
- **LDAP and SAML.** Both are built in. ShinyHub speaks OIDC natively and
  reaches LDAP or SAML only through an
  [OIDC bridge or an authenticating proxy](reverse-proxy/oidc-bridge.md).
- **Anything that fits in an image.** ShinyProxy hosts whatever serves HTTP
  from a container, and documents RStudio, Jupyter, and VS Code this way.
  ShinyHub launches applications from source and is built around Shiny, Dash,
  Streamlit, FastAPI, and Plumber.
- **Dashboards for operators.** ShinyProxy can record usage events in seven
  kinds of database or a CSV file and expose metrics for Prometheus, and its
  operator ships nine Grafana dashboards. ShinyHub exposes Prometheus metrics, traces, and its own usage
  analytics, and ships no Grafana dashboards.
- **Commercial support.** Open Analytics sells support and paid feature
  development as a published offering. For ShinyHub, paid support is
  arranged individually: write to [ruben@am8.nl](mailto:ruben@am8.nl).

### Where ShinyHub is the better choice

- **No image build.** `shinyhub deploy` uploads a source bundle. For a
  standard launch on the native runtime, ShinyHub installs the dependencies
  from `renv.lock` or the Python dependency files. On container runtimes,
  Python dependencies are installed from the bundle at launch or come from
  the image, and R packages come from the image or the runner. ShinyProxy
  runs each application from a Docker image, and its deployment guide
  describes building the application code into that image as the usual
  workflow.
- **Deploys are a product feature.** ShinyHub records each deploy and can roll
  back to a retained one, a [draft](drafts.md) of an existing application can
  be previewed privately before promotion (with the limits that page lists),
  and a whole set of applications can be declared in one
  [fleet file](fleet.md). In ShinyProxy an application is a configuration
  entry that points at an image tag; its documentation describes no deploy
  command, version history, or rollback.
- **Fewer moving parts.** One binary and a SQLite file, with no JVM and no
  container runtime required. Docker is optional. For native applications the
  host does need `uv` for Python, or R for R (with `renv` to restore a
  lockfile).
- **Memory per user.** By default users share an application's workers, so
  fifty users do not mean fifty R processes. ShinyProxy has been able to
  share one container between users since 3.1.0, with documented limits: it
  is opt-in, containers are not restarted automatically, and its
  documentation warns that sharing has security implications.
- **Included for each application.** Encrypted
  [secrets](environment.md), a [persistent data directory](data.md), and
  [cron-style jobs](schedules.md). Mutating actions are recorded in a
  platform-wide audit log for administrators. Away from the single host this
  narrows: data on a remote Docker worker stays on that worker and is not
  replicated between workers, persistent data on AWS ECS and Scaleway
  Serverless needs a durable backend you configure, secrets on AWS ECS need
  AWS Secrets Manager, and Scaleway Serverless runs no jobs.
  ShinyProxy's application configuration can create platform storage and
  secrets on Kubernetes, and its usage statistics can serve as an audit trail
  of application events; its documentation describes no scheduler for
  application jobs.

Both products reclaim idle capacity. By default ShinyHub hibernates an
application once its connections have closed and its idle timeout has passed,
then starts it on the next request; operators can keep replicas warm instead.
ShinyProxy by default stops a user's container about a minute after its last
heartbeat, normally after the last tab connected to it closes.

## Posit Connect

[Posit Connect](https://posit.co/products/enterprise/connect/) is Posit's
commercial publishing platform for R and Python.

### Where Posit Connect is the better choice

- **More than applications.** Connect publishes Quarto and R Markdown
  documents, Jupyter notebooks, pins, Gradio, Bokeh, and Panel applications,
  and renders documents on a schedule and emails the result. ShinyHub hosts
  applications and APIs, not documents or notebooks.
- **Publishing from the editor.** Connect supports push-button publishing from
  RStudio, Positron, and VS Code, and can also deploy from a Git repository
  it polls. ShinyHub has
  [editor integrations](editor-publishing.md) and CI publishing, and does not
  poll Git repositories.
- **Enterprise login.** SAML, LDAP and Active Directory, PAM, and Kerberos
  are built in. On the Enhanced and Advanced tiers, applications and APIs
  can run as the signed-in user's own system account.
- **A vendor behind it.** A commercial license with support, and a managed
  service (Posit Connect Cloud) if you do not want to run servers at all.
  ShinyHub has no SLA and no managed service; paid support is available on
  request from its maintainer ([ruben@am8.nl](mailto:ruben@am8.nl)), who is one person.
- **Track record.** Posit publishes customer examples of Connect in production
  at large organizations. ShinyHub is young and maintained by one person.

### Where ShinyHub is the better choice

- **Cost and licensing.** ShinyHub is MIT licensed and free, whatever the
  number of users or applications. Connect is proprietary and Posit publishes
  no price for it. Its tiers are sized by audience: Posit describes Basic as
  for up to 50 consumers and Enhanced as for up to 500.
- **Nothing is held back by tier.** In Connect, publishing APIs requires the
  Enhanced tier, anonymous access to applications and APIs is a separate
  entitlement, load-balanced production servers require Enhanced (Basic
  covers one production and one staging server), and running content as
  separate Kubernetes jobs requires Advanced. ShinyHub has one edition, with
  [APIs](apis.md), public applications,
  [high availability](deployment/ha-data-plane.md), and container and cloud
  placement included.
- **You can read and change it.** The source is open, the server is one
  binary, and the default database is one SQLite file.
- **Cloud containers without Kubernetes.** Python applications can run as
  [AWS ECS tasks](deployment/aws-ecs.md), on Fargate or on EC2 container
  instances you provide, or as
  [Scaleway Serverless Containers](deployment/scaleway-serverless.md). On
  Fargate and Scaleway, idle application compute scales to zero. R
  applications are not supported on AWS ECS, and need a runner image you
  build on Scaleway.

## Docker Compose by hand

A Compose file with one container per application and a reverse proxy in
front is the usual starting point, and for a few stable applications it is
enough. Compose starts and updates the containers, mounts the secrets you
supply, and shows their logs together. What it leaves to you is login for end
users, per-application access, deployment history and rollback, stopping idle
applications, and limits on how many sessions one container accepts. ShinyHub is the same single-host idea with those parts
built in, and it can itself run from a
[Compose file](deployment/docker-compose.md).

## What ShinyHub does not do

Stated in one place, so you do not find out later:

- No LDAP client and no SAML service provider.
- No Kubernetes backend.
- No documents or notebooks: no Quarto, R Markdown, or Jupyter rendering, and
  no scheduled email reports.
- No bundled Grafana dashboards.
- No security boundary between mutually untrusting tenants on the native
  runtime, and the reference Compose stack is for trusted workloads too. For
  tenants who do not trust each other, use separate hosts, and read
  [Security](security.md) before deciding.
- No R applications on AWS ECS (Fargate or EC2).
- No SLA and no managed service. Paid support is not a published plan; it
  is arranged on request with the maintainer ([ruben@am8.nl](mailto:ruben@am8.nl)).

## Sources

ShinyProxy:

- [Downloads and release notes](https://shinyproxy.io/downloads/)
- [Configuration](https://shinyproxy.io/documentation/configuration/)
- [Deploying apps](https://shinyproxy.io/documentation/deploying-apps/)
- [App lifecycle](https://shinyproxy.io/documentation/concepts/app-lifecycle/)
- [Usage statistics](https://shinyproxy.io/documentation/usage-statistics/)
- [User interface and app instances](https://shinyproxy.io/documentation/ui/)
- [Support](https://shinyproxy.io/support/)

Posit Connect:

- [Licensing and tiers](https://docs.posit.co/connect/user/licensing/)
- [Pricing by product](https://posit.co/pricing/individual-products/)
- [User guide](https://docs.posit.co/connect/user/)
- [Authentication](https://docs.posit.co/connect/admin/authentication/)
- [Load balancing](https://docs.posit.co/connect/admin/load-balancing/)
- [Scheduling](https://docs.posit.co/connect/user/scheduling/)
- [Posit Connect Cloud](https://posit.co/products/enterprise/connect-cloud/)
