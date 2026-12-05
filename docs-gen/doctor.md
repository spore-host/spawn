## `spawn doctor`

Run a read-only preflight of everything a first launch needs: your tools,
AWS credentials, the resolved account and region, the EC2 and IAM permissions
spawn uses, the spored instance profile, what 'spawn setup-account' provisions
(the permissions boundary and the user lifecycle policy), a usable VPC/subnet,
VPC Block Public Access, an SSH key, Session Manager, and optional features
(reaper backstop, idle teardown, Route 53).

Each check reports pass (✓), warning (⚠, optional feature unavailable), or fail
(✗, a core prerequisite is missing). It launches nothing and changes nothing.

It ends with exactly one verdict line (and -o json mirrors it as
ready_to_launch, verdict and blockers[]):

  Ready to launch
  Ready to launch, unverified: &lt;what spawn could not verify&gt; (&lt;check&gt;)
  Not ready: &lt;first blocker&gt; (&lt;check&gt;)
  Account setup missing: run 'spawn setup-account' (administrator)

"Ready to launch" means the Quick Start should work as written. A warning that
blocks the default launch (VPC Block Public Access, which new Isengard and
Merlon accounts are created with, or a missing permissions boundary) keeps it
from saying so, though the exit code stays 0: a launch that avoids it can
work. On an
institution-managed AWS account, share the failing IAM checks with your cloud
administrator alongside the IAM baseline (docs: reference/iam-permissions).

Exit codes: 0 = ready (no failures), 1 = a core prerequisite failed.

Examples:
  spawn doctor
  spawn doctor --region us-west-2
  spawn doctor -o json

```
spawn doctor [flags]
```

**Flags:**

| Flag | Short | Type | Default | Description |
|------|-------|------|---------|-------------|
| `--region` |  | string |  | AWS region to check (default: your resolved region) |

