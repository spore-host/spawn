## `spawn teardown`

Carry out a teardown plan: a report from 'spawn footprint -o json'.

Every resource is re-read from the account before anything happens to it,
and the delete guard is applied again to what the account says NOW. A resource
is deleted only if it is tagged spore-host:managed-by=spawn, its name is one
spawn's teardown registers, it is not spore.host's own service
(spore-host:role=service), not tagged spore-host:permanent=true, not one of
the two permanent account-setup policies (spawn-instance-boundary and
spawn-user-lifecycle, which only 'spawn setup-account --remove' removes), and
not user data. A resource that only spawn's
name or the old spawn:managed tag matched (ownership foreign since spawn#1658;
'spawn footprint --adopt' tags a reviewed one), and anything another tool owns
(calque, lagotto), is never deleted. Anything in use (a live
instance, an instance profile on one, a security group on a network interface,
a pool with workers, a policy attached to anything teardown does not remove
first) is refused, and what it depends on is skipped: both are left for now,
for a later teardown once nothing uses them, and neither is a failure. Kept
means left for good: not spawn's, spore.host's own service, permanent, user
data, or a CloudFormation stack's. A resource whose re-check cannot read what
may be using it is left too, but its row reads failed and teardown exits
non-zero. Dependents go first: an
instance before its security group and profile, a profile before its role, a
role before its policies.

A spawn-instance-* instance profile whose role is gone is deleted only when no
launch has used it for 24 hours, by the spawn:last-launch tag each launch that
creates or reuses it writes ('spawn schedule create' and 'resume' write it too,
on each profile their params name), and nothing else keeps it: no live instance holds
it and no schedule names it. Inside the 24 hours it is refused, left for now.
One with no spawn:last-launch tag, which an older spawn left, is refused too:
nothing shows that a launch is not reusing it. Right before the delete, its
instances, its role and the profile are read again, and the delete never takes
a role out of it, so IAM refuses it if a launch has put its role back. The
same tag keeps a spawn-instance-* role and profile that both exist: while the
profile's spawn:last-launch is within the 24 hours, both are left for now,
however old they are.

--mode report (the default) re-checks everything and deletes nothing: it says
what reap would do. --mode reap deletes, and needs --yes.

A plan whose footprint is incomplete is refused in either mode, before
anything is read: when a listing failed where what it lists can keep a
resource (a CloudFormation stack and what it made, a role, an instance
profile, an attachment, what an instance uses), the plan cannot see what it
would have to keep. 'spawn footprint' lists those failures under
"Incomplete", and -o json as "gaps". A report with no "gaps", from an older
spawn, is refused too.

This is the human-run path; the reaper's account-idle sweep is the automatic
one. Reap mode runs under the shared-account teardown lease, which keeps
spawn's creators from starting while a teardown deletes. It takes the lease on
every scope it may delete in: the global scope for IAM and other account-wide
resources (its lease is in us-east-1), and each region for what is in it.
While it holds them, a launch, setup or other create in one of those scopes
waits for it, and is refused if the teardown still holds the lease after the
wait. A creator whose identity cannot write the lease table is not held back:
what protects its instances is the re-check right before each delete.

Reap mode does not wait out the reaper's 24-hour grace: running it is the
decision. It never records a scope idle, since only the reaper sees all of
spawn's activity. It claims a scope that is IDLE or that no spawn creator has
marked. It locks one that is ACTIVE but that nothing uses now (no creator
marked it within the hour, and nothing holds it), which takes the lease and
leaves the scope ACTIVE. A lease that went stale (20 minutes without a
heartbeat) is taken over, and the takeover is reported. It refuses, and
deletes nothing, when a scope's lease is held by another teardown or a lock,
when the scope is in use, or when its lease cannot be read. Each lease is
renewed before every delete, and the run stops if one is lost: the reaper
ends a lock or a claim when it sees spawn active there. They are given back
when the run ends, however it ends: a lock is removed with the scope still
ACTIVE. Taking the lease of a scope no creator has marked creates its
region's lifecycle table (spore-host-lifecycle) when the region has none.
Once the leases are given back, reap removes each table it created, unless
an item is in it (another tool's, or a creator's that marked meanwhile). It
never removes one that was there before the run. When that removal is
refused or fails, reap says so and leaves the table; the exit status is the
same. Reap mode never runs in spore.host's infra account.

```
spawn teardown [flags]
```

**Examples:**

```sh
spawn footprint --all-regions -o json > plan.json
  # What would go, re-checked against the account
  spawn teardown --plan plan.json
  # From stdin
  spawn footprint -o json | spawn teardown --plan -
```

**Flags:**

| Flag | Short | Type | Default | Description |
|------|-------|------|---------|-------------|
| `--mode` |  | string | `report` | report (re-check, delete nothing) or reap (delete; needs --yes) |
| `--plan` |  | string |  | The 'spawn footprint -o json' report to carry out, or - for stdin (required) |
| `--yes` | `-y` | bool |  | Confirm --mode reap |

