## `spawn footprint`

Report everything spawn has created in an account — not just instances.

'spawn orphans' covers the DATA plane: volumes, security groups, placement
groups, Elastic IPs — the things a launch creates and that a launch's end should
reclaim. This covers the CONTROL plane as well: the Lambdas, their log groups and
execution roles, EventBridge event buses and the rules on every bus (the default
event bus and spawn's own), EventBridge Scheduler schedules (what 'spawn
schedule' creates, in every schedule group), state tables, and the buckets spawn
auto-creates. The TTL reaper is the backstop for instances; nothing is the
backstop for the reaper (#653), so the honest first step is making the footprint
visible rather than deleting anything.

This command NEVER deletes. It is a report. 'spawn teardown --plan' reads its
JSON and, with --mode reap, deletes what the report marks deletable.

Resources are found two ways, and each row says which:

  tag          the spawn:managed tag — authoritative, and what 'spawn cleanup' acts on
  name         a spawn/spore/spored/lagotto/truffle/calque name prefix — needed because
               most of the control plane predates being tagged
  target       a schedule whose target is a spore.host Lambda
  description  a schedule named like spawn's (sched-YYYYMMDD-HHMMSS) whose
               description is spawn's

Reading schedules needs scheduler:ListSchedules (and scheduler:GetSchedule for
the description check). Without them the report says so under "Could not read"
and lists everything else.

The name half has a known blind spot, stated rather than hidden: it cannot find a
resource named differently. A few known spore.host names with no prefix (such as
the 'scheduler-handler' Lambda) are matched by exact name, but any other
differently-named resource is missed. So the totals below are a floor, not a
guarantee — three separate hand-built footprint lists during #653 were each
incomplete.

-o json is the shared spore.host footprint schema (libs/footprint, schema 1):
every resource with its ARN, type, region, name, tags, ownership, class,
deletable verdict and reason, and depends_on. It also lists what the tables
above do not: the managed policies under /spore-host/, CloudFormation stacks
named like spore.host's, spawn-pipeline-* SNS topics, anything tagged
spore-host:managed-by by any tool, and calque's queues, NFS security group and
AMIs (calque's, so never spawn's to delete).

  ownership  tagged (spore-host:managed-by=spawn), legacy-name (only the name or
             spawn:managed matched; never deleted), foreign (another tool's)
  class      permanent (the two pieces of account setup: the boundary and the
             user lifecycle policy; spore-host:permanent, role=service, the
             infra account; anything a CloudFormation stack made, which the
             stack owns, unless the stack failed or could not delete it),
             user-data (results, AMIs, snapshots, a user's key or Elastic IP),
             active (in use now), residue (spawn's machinery), litter (the
             rest, a deleted stack's leftovers among it)

A listing that fails where what it lists can keep a resource (a stack and
what it made, roles, instance profiles, attachments, what instances use)
leaves a plan blind to what it would have to keep: the report lists those
failures under "Incomplete", and -o json as "gaps", and 'spawn teardown
--plan' refuses a report that has any.

Only tagged resources of a type spawn's teardown can delete, whose class is
not permanent or user-data, are deletable.

```
spawn footprint [flags]
```

**Examples:**

```sh
# This region, including the control plane
  spawn footprint

  # Every region enabled in this account
  spawn footprint --all-regions

  # Machine-readable, and a teardown plan
  spawn footprint -o json > plan.json
  spawn teardown --plan plan.json
```

**Flags:**

| Flag | Short | Type | Default | Description |
|------|-------|------|---------|-------------|
| `--all-regions` |  | bool |  | Scan every region enabled in this account (DescribeRegions), not just the configured one |
| `--region` |  | string |  | AWS region (default: configured region) |

