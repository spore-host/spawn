# Account prerequisites

Most AWS accounts can run `spawn launch` as soon as your credentials have the
[IAM baseline](https://spore.host/reference/iam-permissions). This page covers
account settings outside IAM that stop a launch from working, what spawn does
about each, and what to ask the account owner for.

## Checking an account

`spawn doctor` checks everything a first launch needs. It ends with one
verdict line:

- `Ready to launch`: the Quick Start should work as written.
- `Not ready: <first blocker> (<check>)`: fix that first. The checks above
  the verdict say how.
- `Account setup missing: run 'spawn setup-account' (administrator)`: the only
  thing in the way is what an administrator provisions once per account.
- `Ready to launch, unverified: <what> (<check>)`: nothing is known to stop
  the launch, but a read failed or IAM's policy simulator couldn't answer.

Doctor says `Not ready` only when it's certain the launch would be refused:
a permission check fails only when your credentials are refused, and a
throttle, a 5xx or a timeout is a warning.

`spawn setup-account` provisions two things. The **permissions boundary**
(`spore-host/spawn-instance-boundary`) caps every role spawn creates. It
allows every AWS service except IAM. From IAM it allows only reads, the policy
simulator, creating a service-linked role, and passing spawn's own instance
roles (`spored-instance-role`, `spawn-instance-*` and `spawnd-role`) to EC2.
It denies assuming a role through STS, in the account or any other. So an
instance's role can't itself change users, groups, roles, policies or
credentials, assume a role through STS, or pass any role but spawn's own
instance roles to EC2, whatever policy it carries. Other AWS services stay
open to it, so what it can reach through them, such as code it starts
under another role, depends on the policy it carries. A newer spawn can
change the boundary. When it does, doctor
reports the account's boundary as differing from this spawn's, and an
administrator re-runs `spawn setup-account` to update it. Launches never
update it. If the account's boundary came from a spawn newer than yours,
doctor says it's newer, and `spawn setup-account` leaves it alone: upgrade
spawn instead. Don't edit the boundary by hand, because `spawn setup-account`
replaces any document that isn't spawn's. For a tighter ceiling on one
workload, or for one that must pass its own role to another service (such as
SageMaker or Lambda) or assume a role, launch it with `--instance-profile`,
naming a profile an administrator manages: spawn doesn't touch that
profile's role. A role you name with `--iam-role` that already exists is
moved onto the boundary when it has none. When it has a boundary of its own,
the launch is refused before anything is written to it, because spawn won't
replace a boundary it didn't set: launch with `--instance-profile` instead,
or have an administrator remove that boundary. Without
the boundary, a launch that creates or updates an instance role is refused, unless your
credentials may create IAM policies, in which case the launch creates it.
Doctor treats a missing boundary as a blocker only when IAM's policy
simulator denies your user, or your role with its path (`iam:GetRole`), the
right to create it, with no condition (MFA, a source IP, a tag) left
unevaluated. When a condition is, or the simulator can't answer, it warns. Doctor reads the boundary at the same ARN the launch does,
in your credentials' partition. Launches outside the aws partition aren't
supported yet (#1701), so with credentials in another partition it warns. A boundary your credentials may not read is a blocker too, because a
launch reads it first. The **user lifecycle policy**
(`spore-host/spawn-user-lifecycle`) lets launches mark the account's lifecycle
lease, which holds off an idle teardown while they launch. Launches work
without it, but they can't mark the lease, so they aren't fenced against an
idle teardown of the account: `spawn setup-account` marks the global scope, so
the account is judged, and can be torn down once idle, even when no user can
mark it. Then the only protection for what a launch starts is the teardown's
check for live instances right before each delete. Doctor warns when your
launches can't mark the lease, and names the policy to attach. It tries the
mark's own write with a condition that can never hold, so nothing is written,
and AdministratorAccess, an inline policy or a permission set counts too. The
same policy is what `spawn teardown --plan --mode reap` needs to take the
teardown lease before it deletes anything; without it, reap refuses and says
the lease could not be read.

Reap also uses the policy to remove a lifecycle table it created. When a
region it deletes in has no `spore-host-lifecycle` table yet, taking that
region's lease creates one. Once every lease is given back, reap removes the
table again, unless an item is in it: another tool's, or a spawn creator's
that marked it meanwhile. Reap never removes a table that was there before it
ran. Removing the table takes `dynamodb:Scan` and `dynamodb:DeleteTable` on
it. The policy has granted both since #1804; in an account set up by an
older spawn, an administrator runs `spawn setup-account` again, which
replaces the policy's document with this spawn's. Until then, reap prints a
note that it left the table, and its result and exit status don't change.

`spawn launch --dry-run` makes the same account checks the launch depends on:
credentials, region, the permissions boundary (unless `--instance-profile`
means no role is touched), VPC Block Public Access, and the subnet and
endpoints. When an override lets a blocker through, it reports `Not ready
(overridden): …`. It says `Not ready: …` when the launch would be refused.
For VPC Block Public Access that's only the untouched default VPC; anywhere
else, what BPA may block is a warning. It also lists what a dry run can't
prove: capacity, the launch's own IAM writes, and SCPs and network ACLs.

When an AWS call is still waiting after 15 seconds, spawn prints `still waiting
on <service> <operation> in <region>… if this hangs, run 'spawn doctor'`.
Uploads and copies aren't counted, because they take as long as their data.
Inside `spawn doctor`, the hint says what a hang means instead. An error about
credentials, permissions, the network or an endpoint ends with the same
pointer.

## VPC Block Public Access

**VPC Block Public Access (BPA)** is an account setting, per region, that blocks
traffic through internet gateways. The account owner, or an AWS Organizations
declarative policy, chooses its mode:

| Mode | What it blocks |
| --- | --- |
| `off` | Nothing. |
| `block-ingress` | All internet traffic into the region's VPCs, including the replies to connections an instance opens. NAT gateways and egress-only internet gateways still work, because they only let connections out. |
| `block-bidirectional` | All traffic to and from internet gateways and egress-only internet gateways, including a NAT gateway's. |

An **exclusion** exempts one VPC or one subnet from the mode:

- `allow-bidirectional` lets that VPC or subnet reach the internet, and be
  reached from it, as if BPA were off.
- `allow-egress` applies only under `block-bidirectional`. There it lets out
  NAT gateway and egress-only internet gateway traffic, and nothing else. Under
  `block-ingress`, AWS ignores it.

Traffic that doesn't use an internet gateway isn't affected: VPC endpoints,
transit gateways, Site-to-Site VPN.

### New Isengard and Merlon accounts default to block-ingress

New Isengard and Merlon accounts are created with BPA set to `block-ingress` and
no exclusions. Older Isengard accounts have it off. Other organizations
increasingly turn it on too.

Under `block-ingress`, a spore with a public IP in the default VPC can't reach
S3. Its bootstrap can't download spored, and the instance retires at boot. It
can't reach EC2 to terminate itself either, so it shuts down. What the shutdown
does depends on the lifecycle
([spawn#1695](https://github.com/spore-host/spawn/issues/1695)). When the
lifecycle ends in terminate (a `--ttl` alone, `--on-complete terminate`, an
idle timeout that terminates), spawn launches the instance to terminate on a
shutdown, so the shutdown ends it. When the lifecycle stops or hibernates (an
idle or on-complete stop or hibernate, including the 1h idle default of a
launch with no `--ttl`, or `--hibernate`), the shutdown stops it, and its
volumes bill until it's terminated:

```
curl: (28) Connection timed out after 10001 ms
spawn: no bootstrap body or signature at https://spawn-binaries-us-east-1.s3.us-east-1.amazonaws.com/...
FATAL: no verified bootstrap body for spawn ...
```

### What spawn does

- **Every launch checks before it creates anything.** That includes
  `spawn launch` and its `--dry-run`, job arrays, MPI clusters, parameter
  sweeps and `--batch-queue`, as well as `spawn app launch`, `burst`,
  `service`, `pool create`, `task run`, `array retry`, `image import`,
  `resume`, `egress-proxy upgrade` and the Go library's `Launch`. A detached
  sweep is checked at `--detach`, and a detached resume before it hands the
  members to the orchestrator.
- **When spawn refuses.** Only in the case where it can't be wrong: a launch
  with a public IP into the default VPC as AWS creates it. All of these hold:
  - the launch names no subnet, or names a default subnet of the default VPC;
  - your account owns the VPC (its subnets aren't shared with you through AWS
    RAM);
  - BPA is `block-ingress` or `block-bidirectional`, its settings aren't
    being updated, and there's no exclusion, in any state but
    `delete-complete`, on the VPC or a subnet in it. An exclusion that
    provably can't open the instance's way out doesn't count: where a
    declarative policy doesn't allow exclusions, one that's
    `disable-complete`; an `allow-egress` exclusion under `block-ingress`
    that's `create-complete` or `update-complete` (AWS ignores it); one on
    a subnet that no longer exists; and, when you name the default subnet
    yourself, one on another subnet. An exclusion in transition, or whose
    last change failed, counts, since its mode may be changing;
  - the subnets' route tables have only local routes and 0.0.0.0/0 to the
    internet gateway;
  - the VPC has no VPC endpoints, apart from deleted, rejected, failed or
    expired ones, which carry no traffic.

  There, nothing but the internet gateway can get the instance to S3 and EC2,
  so it would retire at boot. The refusal names the VPC and subnets, explains
  why, and gives the exact commands to ask for. `--allow-block-public-access`
  launches anyway.
- **When spawn warns.** Everywhere else. Your own VPC, a subnet you name that
  isn't a default subnet, a shared subnet, an exclusion that isn't in effect
  yet, a route table with any other route, or a VPC with endpoints can all give
  the instance a way out that spawn can't judge: a transit gateway to central
  endpoints, a private NAT gateway, a route to a firewall. So spawn warns that
  BPA may block the launch, says why it can't be sure, shows how to check
  (the subnet's route table, or the VPC's main route table, which every
  default subnet uses; the VPC's endpoints; and the exclusions), gives the
  same remedies, and launches. So does any read that fails.
- **`--no-public-ip` is never refused for BPA.** Its subnet check decides as it
  always did. When BPA may block the NAT route or egress proxy the launch
  counts on, spawn warns. When the subnet check refuses for its own reasons,
  the message also says what BPA may block. `--allow-block-public-access`
  changes nothing here.
- **`spawn pipeline launch` warns but doesn't refuse.** Its stages launch
  later, into the default VPC, so it warns about each stage region where BPA
  may block them.
- **`spawn schedule create` checks when you create the schedule.** Its runs
  come later and aren't checked again, so it warns you that the check can go
  stale.
- **`spawn doctor` checks the default VPC.** In the refusal case it warns, gives
  the same remedies, and doesn't print "Ready to launch". Anywhere else it
  warns without blocking.
- **spawn never changes BPA.** It only reads the settings. It doesn't create an
  exclusion or anything else.
- **A read that fails doesn't stop a launch.** If your credentials can't read
  the settings, a subnet's route table or the VPC's endpoints, spawn warns and
  launches. The reads need `ec2:DescribeVpcBlockPublicAccessOptions`,
  `ec2:DescribeVpcBlockPublicAccessExclusions`, `ec2:DescribeSubnets`,
  `ec2:DescribeRouteTables` and `ec2:DescribeVpcEndpoints`, and for a NAT
  gateway's own subnet `ec2:DescribeNatGateways`. The IAM baseline grants
  them. spawn re-reads the settings and the network after a minute, so a
  long-running caller notices a new exclusion or route.

To check a region yourself:

```sh
aws ec2 describe-vpc-block-public-access-options --region us-east-1
aws ec2 describe-vpc-block-public-access-exclusions --region us-east-1 --max-results 100
```

### What each kind of launch needs

| Launch | `block-ingress` | `block-bidirectional` |
| --- | --- | --- |
| A public IP (the default) | An `allow-bidirectional` exclusion on its subnet or VPC | An `allow-bidirectional` exclusion on its subnet or VPC |
| A public IP, `--subnet-id` of a subnet whose 0.0.0.0/0 goes to a NAT gateway | Works | An exclusion (`allow-egress` is enough) on the NAT gateway's subnet or the VPC |
| `--no-public-ip` behind a NAT gateway | Works | An exclusion (`allow-egress` is enough) on the NAT gateway's subnet or the VPC |
| `--no-public-ip` with VPC endpoints for s3, ec2, ssm, ssmmessages and ec2messages | Works | Works |
| `--no-public-ip --bootstrap-egress proxy` | An `allow-bidirectional` exclusion on the proxy's public subnet or the VPC | The same |

`allow-egress` isn't enough for an instance with a public IP, under either
mode.

**`--no-public-ip` with `--bootstrap-egress proxy` doesn't avoid BPA.** The
egress proxy has a public IP and reaches the internet through the internet
gateway, so BPA blocks it the same way it blocks a public-IP launch. When
only some of the VPC's public subnets are excluded, spawn places the proxy in
one of those, and won't reuse a proxy that's in another one.

An image with no `aws` CLI (stock Ubuntu, for example) downloads it from
awscli.amazonaws.com at boot. Without a NAT route, a `--no-public-ip` launch of
such an image needs the egress proxy, so it has the same problem.

### What to ask the account owner for

The account owner chose BPA on purpose. Each of these weakens that control, or
asks them to build something, so ask for the narrowest one that works.

1. **An exclusion for the VPC or the subnet you launch into.** It lets that VPC
   or subnet, and only it, reach and be reached from the internet again:

   ```sh
   aws ec2 create-vpc-block-public-access-exclusion --region us-east-1 \
     --subnet-id subnet-0123456789abcdef0 --internet-gateway-exclusion-mode allow-bidirectional
   # or the whole VPC
   aws ec2 create-vpc-block-public-access-exclusion --region us-east-1 \
     --vpc-id vpc-0123456789abcdef0 --internet-gateway-exclusion-mode allow-bidirectional
   ```

   For a subnet exclusion, launch with `--subnet-id` set to that subnet.
   `spawn app launch`, `spawn pool create` and `spawn image import`'s warm
   seed can't choose the subnet (image import's `--subnet-id` is Image
   Builder's), so for them only the VPC's exclusion works, and spawn asks
   only for that. `spawn image import --no-warm` builds no warm seed.
   `spawn burst` and `spawn service` can choose the subnet, but have no
   `--no-public-ip`, so only an exclusion works for them. The
   exclusion takes effect a few minutes after it's created, once its state is
   `create-complete`; until then spawn warns that BPA may still block the
   launch. If the settings are
   managed by a declarative policy that doesn't allow exclusions, the
   organization's administrator has to allow them first.

2. **A private subnet behind a NAT gateway.** `block-ingress` lets NAT gateway
   traffic through. Under `block-bidirectional`, the NAT gateway's subnet also
   needs an exclusion (`allow-egress` is enough). Launch with
   `--no-public-ip --subnet-id <subnet>`.

3. **A private subnet with VPC endpoints** for s3 (gateway), and ec2, ssm,
   ssmmessages and ec2messages (interface, with private DNS enabled). BPA
   doesn't block endpoint traffic. Launch with `--no-public-ip --subnet-id
   <subnet>`. spawn checks the endpoints before it launches, and an image
   without the `aws` CLI still needs a NAT route.

### Launching anyway

`--allow-block-public-access` launches even when spawn finds that BPA blocks
the instance. Every command that launches accepts it. From Go, set
`LaunchConfig.AllowBlockPublicAccess`, or `tasklaunch.Deps.AllowBlockPublicAccess`
for a task. spawn still prints what's blocked. Use it only when you know
better than the check: for example, when an exclusion is about to finish being
created. An instance that BPA does block retires at boot as described above,
and you pay for the boot, and for its volumes until it's terminated when its
lifecycle stops or hibernates.
