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

This command NEVER deletes. It is a report, and writes nothing unless
--adopt --yes is given (below). 'spawn teardown --plan' reads its JSON and,
with --mode reap, deletes what the report marks deletable.

Resources are found two ways, and each row says which:

  tag          the spawn:managed or spore-host:managed-by tag (only
               spore-host:managed-by=spawn makes a resource spawn's, and is
               what 'spawn cleanup' acts on)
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

  ownership  tagged: spore-host:managed-by=spawn, the only thing that makes
             a resource spawn's (spawn#1658). foreign: everything else
             listed, never deleted: another tool's (its spore-host:managed-by,
             or a calque-/lagotto-/truffle- name), and what only spawn's name
             or its legacy spawn:managed tag matched (an older spawn's, or
             anyone's). Those are listed because they hold a name or tag
             spawn uses, a user's AMIs, snapshots, keys and results among
             them, and because a plan keeps what they depend on; --adopt
             tags the ones that are spawn's. A resource tagged
             spore-host:role=service is spore.host's own service and never
             spawn's: it is not listed (one that also carries spawn's tag,
             or that something listed depends on, is listed as foreign).
             The legacy-name ownership is no longer reported.
  class      permanent (the two pieces of account setup: the boundary and the
             user lifecycle policy; spore-host:permanent, role=service, the
             infra account; anything a CloudFormation stack made, which the
             stack owns, unless the stack failed or could not delete it),
             user-data (results, AMIs, snapshots, a user's key or Elastic IP),
             active (in use now), residue (spawn's machinery, among it the
             self-hosted reaper's artifact bucket under its default name,
             spawn-reaper-artifacts-&lt;account&gt;-&lt;region&gt;), litter (the rest, a
             deleted stack's leftovers among it)

A listing that fails where what it lists can keep a resource (a stack and
what it made, roles, instance profiles, attachments, what instances use)
leaves a plan blind to what it would have to keep: the report lists those
failures under "Incomplete", and -o json as "gaps", and 'spawn teardown
--plan' refuses a report that has any.

Only tagged resources of a type spawn's teardown can delete, whose class is
not permanent or user-data, are deletable.

--adopt tags the rows with spawn's name but not its tag that a person has
reviewed, so that spawn can manage them from then on (spawn#1811). It is the
human-run path, and nothing automated runs it: no reaper or Lambda can.
Without --yes it is a DRY RUN that writes nothing: it lists every row it would
adopt, with the tags it would write, and every row no tool claims that it
skips, with why. Run it, review each row,
then run it again with --only naming each row to adopt, by its ARN or its
name, and --yes. --yes without --only is refused before anything is read:
the review decides each row, and there is no way to adopt every candidate at
once (a name match is no proof a row is spawn's: it can be another service's,
such as a cross-account role a live service assumes).

  candidates  ownership foreign with no spore-host:managed-by and no other
              tool's claim, a name spawn registers for the type (one
              'spawn teardown' may delete, such as spawn-instance-*,
              spored-instance-role or spawn-pool-*, or the self-hosted
              reaper's artifact bucket under its default name), class
              residue or litter
  never       user-data and permanent rows (user data stays human-only),
              active ones (run again when they are not in use), the
              boundary and the user lifecycle policy, anything tagged
              spore-host:role=service, spore-host:permanent=true or
              spore-host:managed-by, anything another tool claims
              (lagotto:managed, calque:managed=true), CloudFormation stacks
              (their tags change only by updating the stack: redeploy it
              with the tags), Scheduler schedules (they take no tags),
              instances (litter only once terminated), a name spawn does
              not register (a spore-* role, SpawnSweepCrossAccountRole),
              and types spawn registers no names for (Lambda functions,
              log groups, tables, event buses and rules, SNS topics, FSx,
              spot requests: a self-hosted reaper's are tagged by
              redeploying it)
  tags        spore-host:managed-by=spawn, spore-host:scope (the region, or
              global for IAM), spore-host:schema=1, spore-host:created (the
              resource's creation time where its listing or re-read has one,
              else now) and spore-host:adopted (now). A spore-host:* key the
              resource has keeps its value; spore-host:role is never written
  --only      repeatable, or a comma list. A value matches a row's ARN
              exactly, or its name exactly; an IAM name without regard to
              case, as IAM compares names. A name two candidates share (in
              two regions) matches neither: pass the ARN. In a dry run it
              narrows the rows listed; a value that names no candidate is
              listed as "not a candidate: &lt;value&gt; (&lt;why&gt;)" and makes the dry
              run exit non-zero, and with --yes refuses the whole run before
              any row is read or tagged

Each candidate is read again right before its write, and skipped, saying
why, if it is gone, now carries another tool's tag, role=service or
managed-by, or its tags are no longer the ones listed. An S3 bucket's tags
are merged with the ones it has (PutBucketTagging replaces the whole set);
a bucket carrying AWS system tags (aws:*) is skipped, since S3 lets no
caller write those back. --adopt refuses an incomplete footprint and
spore.host's infra account. It exits non-zero, naming each row, when a
re-read or a tag write fails, or when a row --only names is skipped at its
re-read; the other rows still run.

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

  # Review the rows with spawn's name but not its tag that adopt would
  # tag, then tag the ones you have reviewed, each by ARN or name
  spawn footprint --all-regions --adopt
  spawn footprint --all-regions --adopt --only spored-instance-role \
    --only arn:aws:ec2:us-east-1:123456789012:volume/vol-0123456789abcdef0
  spawn footprint --all-regions --adopt --yes --only spored-instance-role,spawn-pool-run1
```

**Flags:**

| Flag | Short | Type | Default | Description |
|------|-------|------|---------|-------------|
| `--adopt` |  | bool |  | Tag spore-host:managed-by=spawn on the reviewed residue and litter rows that have spawn's name and no tool's tag (a dry run without --yes) |
| `--all-regions` |  | bool |  | Scan every region enabled in this account (DescribeRegions), not just the configured one |
| `--only` |  | stringSlice |  | With --adopt: the reviewed rows to adopt, each by ARN or name (repeatable, or a comma list; IAM names match without regard to case). --yes requires it |
| `--region` |  | string |  | AWS region (default: configured region) |
| `--yes` | `-y` | bool |  | Apply --adopt to the rows named by --only, which it needs (without --yes, --adopt writes nothing) |

