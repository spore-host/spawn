## `spawn orphans`

Report spawn's resources that appear orphaned — present but with no
running instance using them. Only a resource tagged
spore-host:managed-by=spawn is spawn's; one found by the legacy
spawn:managed=true tag alone (made by a spawn before v0.168.0) is counted,
not judged: review it in 'spawn footprint', where 'spawn footprint --adopt'
tags it spawn's. Another tool's (its spore-host:managed-by names calque or
lagotto) is never reported, though a running instance of its keeps the
shared infrastructure in use. Orphans are:

  - EBS volumes in the 'available' state
  - security groups not attached to any instance
  - cluster placement groups with no instances left in them
  - the shared infrastructure (key pair, IAM role) when no instances remain
  - Elastic IPs that are unassociated, or attached to a stopped instance
    (an EIP keeps billing even while the instance is stopped)

This is a read-only report. 'spawn cleanup' removes orphaned EBS volumes,
security groups, placement groups, key pairs, and IAM roles. Elastic IPs are reported but
never released by spawn — spawn never allocates them. Before releasing an
EIP with 'aws ec2 release-address', verify ownership using the tags column
in the report (or 'aws ec2 describe-addresses'), as that operation is
irreversible.

```
spawn orphans [flags]
```

**Flags:**

| Flag | Short | Type | Default | Description |
|------|-------|------|---------|-------------|
| `--all-regions` |  | bool |  | Search every enabled region |
| `--all` |  | bool |  | Include resources created by other principals (default: only yours) |
| `--region` |  | string |  | AWS region (default: current region from AWS config) |

