---
description: "A Terraform module that runs the control plane on ECS, Postgres on RDS, and each app as an isolated Fargate task behind HTTPS."
---

# AWS ECS and Fargate

The Terraform module deploys an HTTPS control plane on ECS, PostgreSQL on RDS,
and isolated application tasks on ECS/Fargate.

It creates:

- an Application Load Balancer with HTTP-to-HTTPS redirect;
- an ECS service for the ShinyHub control plane;
- encrypted PostgreSQL 16 RDS storage;
- IAM roles restricted to the Fargate runtime API surface;
- CloudWatch log groups for control-plane and app tasks; and
- security groups for ALB, control-plane, database, and application traffic.

The module intentionally requires an existing VPC, public and private subnets,
an ACM certificate, and a Secrets Manager secret for `auth.secret`.

## Apply

```bash
cd deploy/terraform/aws-ecs/examples/minimal
terraform init
terraform plan
terraform apply
```

Control-plane and runner images must be pinned by digest. Set
`trusted_proxy_cidrs` to the ALB subnet CIDRs so rate limiting and audit events
use the real client address.

Review every input, security boundary, and output in the
[Terraform module README](https://github.com/rvben/shinyhub/blob/main/deploy/terraform/aws-ecs/README.md).
The application task protocol is documented separately in the
[Fargate runner contract](../fargate-runner-contract.md).

## Run application tasks on EC2 container instances

A `fargate` tier starts its tasks with the Fargate launch type by default. Set
`launch_type: EC2` on the tier to start them on container instances
registered to the cluster instead:

```yaml
runtime:
  tiers:
    - name: burst
      runtime: fargate
    - name: reserved
      runtime: fargate
      launch_type: EC2
```

The tiers are declared in the server's configuration file and share
`runtime.fargate`. Set `cluster`, `task_definition`, `container_name`,
`subnets`, and a `control_plane_url` the tasks can reach; while a tier uses
the Fargate launch type, also a valid `task_cpu_units` and `task_memory_mb`
pair. The runner image must implement the contract, and the security groups
must permit the traffic between control plane and tasks. `SHINYHUB_RUNTIME_FARGATE_LAUNCH_TYPE`
sets the launch type for every `fargate` tier that does not name one.

What changes on an EC2 tier:

- ShinyHub sends the same `awsvpc` network configuration as for Fargate, so
  the task definition must use the `awsvpc` network mode and be compatible
  with the EC2 launch type.
- ECS does not give EC2 tasks a public address. Leave
  `runtime.fargate.assign_public_ip` and `runtime.fargate.route_via_public_ip`
  off, which also applies to any Fargate tier sharing the configuration, and
  make sure the control plane can reach the tasks' private addresses.
- `runtime.fargate.platform_version` is not sent. When every `fargate` tier
  uses EC2 the setting must be left empty, and the server refuses to start
  otherwise.
- The Fargate CPU and memory combinations are enforced only while at least
  one tier uses the Fargate launch type.
- The Terraform module provisions Fargate only and does not write this tier
  configuration. The container instances, whatever keeps enough of them
  running, and the configuration that declares the tiers are yours to
  provide.

The limits of a `fargate` tier apply to both launch types: the reference
runner image supports Python, bundles detected as R are rejected, and
persistent data needs a durable backend.
