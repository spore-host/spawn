# Account prerequisites

Most AWS accounts can run `spawn launch` as soon as your credentials have the
[IAM baseline](https://spore.host/reference/iam-permissions). This page covers
account settings outside IAM that stop a launch from working, what spawn does
about each, and what to ask the account owner for.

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
can't reach EC2 to terminate itself either, so it shuts down, which stops it,
and its volumes bill until it's terminated
([spawn#1695](https://github.com/spore-host/spawn/issues/1695) tracks making
it terminate instead):

```
curl: (28) Connection timed out after 10001 ms
spawn: no bootstrap body or signature at https://spawn-binaries-us-east-1.s3.us-east-1.amazonaws.com/...
FATAL: no verified bootstrap body for spawn ...
```

### What spawn does

- **Every launch checks before it creates anything.** That includes
  `spawn launch` and its `--dry-run`, job arrays, MPI clusters and parameter
  sweeps, as well as `spawn app launch`, `burst`, `service`, `pool create`,
  `task run`, `array retry`, `image import`, `resume` and the Go library's
  `Launch`. A detached sweep is checked at `--detach`, and a detached resume
  before it hands the members to the orchestrator.
- **How it decides.** spawn reads the region's mode and exclusions, works out
  where the instance will land, and refuses a launch that BPA would block. With
  `--subnet-id`, it also reads that subnet's route. A subnet that sends
  0.0.0.0/0 to a NAT gateway BPA lets through, or whose VPC endpoints serve
  everything the instance needs, works even with a public IP.
- **What the refusal says.** It names the VPC and subnet, explains why the
  instance can't reach S3 or EC2, and gives the exact commands to ask for. You
  don't pay for a boot that retires.
- **`spawn schedule create` checks when you create the schedule.** Its runs
  come later and aren't checked again, so it warns you that the check can go
  stale.
- **`spawn doctor` checks the default VPC.** While BPA blocks a default launch,
  it warns, gives the same remedies, and doesn't print "Ready to launch".
- **spawn never changes BPA.** It only reads the settings. It doesn't create an
  exclusion or anything else.
- **A read that fails doesn't stop a launch.** If your credentials can't read
  the settings, spawn warns and launches. The exception: once BPA is known to
  block a `--subnet-id` subnet's internet gateway, a subnet whose route can't
  be read is refused, because the instance can reach nothing through that
  gateway. The reads need
  `ec2:DescribeVpcBlockPublicAccessOptions` and
  `ec2:DescribeVpcBlockPublicAccessExclusions`. With `--subnet-id`, the route
  read also needs `ec2:DescribeRouteTables`, `ec2:DescribeVpcEndpoints` and
  `ec2:DescribeNatGateways`. The IAM baseline grants all five. spawn
  re-reads the settings after a minute, so a long-running caller notices a
  new exclusion.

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

   For a subnet exclusion, launch with `--subnet-id` set to that subnet. The
   exclusion takes effect a few minutes after it's created, once its state is
   `create-complete`; spawn refuses the launch until then. If the settings are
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
and you pay for the boot and its stopped volumes.
