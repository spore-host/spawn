// Package reaperiam holds the IAM permissions the ttl-reaper Lambda needs when it
// scans its OWN account (REAPER_SCAN_SELF), as data.
//
// It is one definition shared by whatever deploys the reaper and by the drift test
// that checks the policy against the reaper's own AWS calls. That sharing is the
// point: a policy maintained separately from the code that calls the APIs drifts, and
// every instance of that drift in this suite has been a silent failure —
// spawn#622 (a missing iam:CreateServiceLinkedRole left --fsx-import-path mounting an
// empty 1200 GiB filesystem while the CLI reported success), and lagotto #149/#151/
// #153 (three successive missing grants, each found only when a watch died).
//
// # The gap this package closes
//
// lambda/ttl-reaper/template.yaml grants its function sts:AssumeRole plus conditional
// ec2:DescribeInstances/DescribeTags/TerminateInstances — and NO fsx: actions at all.
// The reaper's fsxAPI calls DescribeFileSystems and DeleteFileSystem (the #210
// ephemeral-orphan net). In CROSS-ACCOUNT mode those run under the assumed
// spawn-ttl-reaper-ec2 role, which does grant them (verified against the live role in
// a spore-launching account). In SCAN-SELF mode they run under the Lambda's own role,
// which does not — so a reaper deployed to scan its own account could terminate
// instances but would silently fail to delete the orphaned filesystem that #613 was
// reported for. Scan-self is exactly the mode a self-hosted reaper uses.
//
// # The other two copies
//
// The SAM template's ScanSelf branch and the cross-account role
// (deployment/cloudformation/ttl-reaper-cross-account-role.yaml) are YAML and cannot
// import this package, so they are copies. template_drift_test.go parses both and
// fails unless every statement equals one here in actions, resources and conditions
// (#985, after the SAM copy was found missing the #685 grants and still granting
// ssm:SendCommand unconditioned). Change this file first, then mirror it.
package reaperiam

import (
	"encoding/json"
	"fmt"
)

// ManagedTagCondition scopes a destructive action to resources spawn owns. Every
// action that destroys something carries it: the reaper runs in an account that may
// hold resources spawn knows nothing about, and an unconditioned TerminateInstances
// there is an outage waiting for a tagging mistake.
var ManagedTagCondition = map[string]map[string]string{
	"StringEquals": {"ec2:ResourceTag/spawn:managed": "true"},
}

// SessionKeyTagCondition is ManagedTagCondition narrowed to the key pairs a
// nested-spawn head imports for one session (pkg/keypairsweep.PurposeSession),
// so the reaper can never delete a user's long-lived workstation key (#1621).
var SessionKeyTagCondition = map[string]map[string]string{
	"StringEquals": {
		"ec2:ResourceTag/spawn:managed": "true",
		"ec2:ResourceTag/spawn:purpose": "ssh-key-session",
	},
}

// ManagedSSMTagCondition is the same rail for ssm:* actions.
//
// It exists separately because a condition key belongs to the service of the
// ACTION, not of the resource. ec2:ResourceTag is an EC2 key and is simply absent
// from the request context of an ssm: call, so reusing ManagedTagCondition on
// ssm:SendCommand would produce a statement IAM accepts and never authorizes — a
// silent implicit DENY, which is the #652/#665 shape this package already
// documents twice.
var ManagedSSMTagCondition = map[string]map[string]string{
	"StringEquals": {"ssm:resourceTag/spawn:managed": "true"},
}

// ManagedIAMTagCondition is the same rail for iam: actions on a role (#1300):
// IAM's own service key, which the Service Authorization Reference lists for
// the role resource, for the same reason as ManagedSSMTagCondition.
var ManagedIAMTagCondition = map[string]map[string]string{
	"StringEquals": {"iam:ResourceTag/spawn:managed": "true"},
}

// ManagedProfileTagCondition is the rail for iam: actions on an instance
// profile (spawn#1657): the global key, the only one the Service
// Authorization Reference lists for the instance-profile resource and for
// RemoveRoleFromInstanceProfile and DeleteInstanceProfile.
var ManagedProfileTagCondition = map[string]map[string]string{
	"StringEquals": {"aws:ResourceTag/spawn:managed": "true"},
}

// InstanceRoleARN and InstanceProfileARN are the only IAM resources the reaper
// may change: spawn's per-task spawn-instance-<hash> roles and instance
// profiles (pkg/instancerole.NamePrefix). Neither matches the shared
// spored-instance-role / spored-instance-profile, the reaper's own role, or
// any role a user made. The account is '*' because a policy can only ever act
// in its own account; ${aws:PrincipalAccount} in a Resource is rejected by
// PutRolePolicy (#1069).
const (
	InstanceRoleARN    = "arn:aws:iam::*:role/spawn-instance-*"
	InstanceProfileARN = "arn:aws:iam::*:instance-profile/spawn-instance-*"
)

// PoolQueueARN is the only SQS resource the reaper may read or delete:
// spawn's run-scoped pool queues (pkg/poolqueue.NamePrefix), in any region
// of the account the policy is in (#1351).
const PoolQueueARN = "arn:aws:sqs:*:*:spawn-pool-*"

// PoolSpecsARN is the only S3 object prefix the reaper may delete in: the
// task specs `spawn pool submit` stages in the results bucket
// (pkg/poolqueue.SpecsRoot). No other object in any bucket.
const PoolSpecsARN = "arn:aws:s3:::spawn-results-*/staging/pool-specs/*"

// SchedulesTableARN and ScheduleParamsARN are the only schedule data the
// reaper may read (#1378): the table `spawn schedule create` writes
// (pkg/scheduler.TableName, in pkg/scheduler.TableRegion) and the params
// objects under pkg/scheduler.ParamsKeyPrefix in the schedules buckets
// (spawn-schedules-<region>, or spawn-schedules-<account>-<region> when the
// shared name is taken). The same resources scheduler-handler reads
// (deployment/cloudformation/scheduler-handler-role.yaml).
const (
	SchedulesTableARN = "arn:aws:dynamodb:us-east-1:*:table/spawn-schedules"
	ScheduleParamsARN = "arn:aws:s3:::spawn-schedules-*/schedules/*"
)

// Statement is the minimal IAM statement shape emitted here.
type Statement struct {
	Effect    string      `json:"Effect"`
	Action    []string    `json:"Action"`
	Resource  string      `json:"Resource"`
	Condition interface{} `json:"Condition,omitempty"`
}

// ScanSelfStatements are the permissions the reaper needs against its own account.
//
// Keep this in step with the reaper's *API interfaces in lambda/ttl-reaper/main.go —
// TestPolicyCoversEveryReaperAPICall enforces it, so adding an AWS call without a
// grant fails the build rather than failing silently at 03:00 in someone's account.
func ScanSelfStatements() []Statement {
	return append([]Statement{
		{
			// Finding expired instances. Read-only, so unconditioned: the reaper has
			// to see every instance to decide which are spawn's.
			//
			// NOT ec2:DescribeTags, which the CFN template and the cross-account role
			// both used to grant (removed in #985): the reaper reads tags from the DescribeInstances response
			// (tagMap(inst.Tags)) and never calls DescribeTags. Harmless there, but
			// an unused grant is a leftover, and
			// TestPolicyGrantsNothingTheReaperDoesNotCall keeps this list honest in
			// both directions.
			Effect:   "Allow",
			Action:   []string{"ec2:DescribeInstances"},
			Resource: "*",
		},
		{
			// The destructive one. Conditioned on spawn:managed=true — this is the
			// rail that kept the reaper away from three unrelated 1200 GiB research
			// filesystems and a c7g.4xlarge belonging to someone else in a shared
			// account.
			Effect:    "Allow",
			Action:    []string{"ec2:TerminateInstances"},
			Resource:  "*",
			Condition: ManagedTagCondition,
		},
		{
			// Cancelled before every terminate (#922): a persistent Spot request
			// left open launches a replacement for the instance just reaped. On
			// the same rail: spawn tags a persistent request with the instance's
			// own tags, spawn:managed=true included, so the condition matches the
			// requests spawn made and nothing else. An untagged (pre-#922,
			// one-time) request is refused, which is harmless — a one-time request
			// closes with its instance.
			Effect:    "Allow",
			Action:    []string{"ec2:CancelSpotInstanceRequests"},
			Resource:  "*",
			Condition: ManagedTagCondition,
		},
		{
			// The orphaned persistent Spot request sweep (#950). Read-only, and
			// DescribeSpotInstanceRequests takes no resource-level ARN. What it
			// leads to, cancelling a request and terminating a replacement, is
			// the two tag-conditioned grants above. So an UNTAGGED replacement is
			// deliberately not terminable by the reaper. It is reported instead.
			//
			// #984 looked for a safe way to widen that and found none. The EC2
			// instance resource has no condition key naming its Spot request, and
			// aws:ResourceTag on TerminateInstances or CreateTags is the
			// instance's own tags, so neither grant can be limited to "instances
			// a spawn-tagged request launched". Dropping the tag condition would
			// let the reaper end instances spawn does not own. A person ends the
			// replacement, from the SPOT REPLACEMENT NOT TERMINATED line.
			Effect:   "Allow",
			Action:   []string{"ec2:DescribeSpotInstanceRequests"},
			Resource: "*",
		},
		{
			// Network resources (#685): the security-group / placement-group
			// sweep. Read-only; neither Describe supports resource-level
			// permissions, so Resource must be "*".
			Effect: "Allow",
			Action: []string{
				"ec2:DescribeSecurityGroups",
				"ec2:DescribePlacementGroups",
				// The orphaned launch Elastic IP sweep (#661). DescribeAddresses
				// has no resource-level permissions either.
				"ec2:DescribeAddresses",
				// The per-task IAM role sweep (#1300) checks every region
				// enabled in the account for an instance holding a role's
				// profile, not only the scanned ones. Read-only.
				"ec2:DescribeRegions",
				// The session key-pair sweep (#1621, pkg/keypairsweep).
				// DescribeKeyPairs has no resource-level permissions.
				"ec2:DescribeKeyPairs",
			},
			Resource: "*",
		},
		{
			// The session key-pair sweep's delete (#1621): only a key pair
			// tagged spawn:purpose=ssh-key-session, which a nested-spawn head
			// imports for one session. A user's workstation key
			// (spawn:purpose=ssh-key) is denied here, not merely skipped by the
			// sweep. ec2:ResourceTag on an ec2: action: the service's own key.
			Effect:    "Allow",
			Action:    []string{"ec2:DeleteKeyPair"},
			Resource:  "*",
			Condition: SessionKeyTagCondition,
		},
		{
			// The destructive half of the #685 sweep, tag-gated on the same rail
			// as TerminateInstances.
			//
			// ec2:ResourceTag is the SERVICE key and both of these are ec2:
			// actions, so it is the right key here — unlike #665, where an
			// ec2:ResourceTag condition on an ssm: action produced a silent
			// implicit deny that looked like a working policy.
			//
			// Without these two grants the sweep would hit AccessDenied on every
			// cycle. That is the #652/#665 shape: a policy IAM accepts and does
			// not authorize, which is invisible until something quietly stops
			// happening — so both are simulated in BOTH directions before
			// shipping, not merely applied.
			Effect: "Allow",
			Action: []string{
				"ec2:DeleteSecurityGroup",
				"ec2:DeletePlacementGroup",
				// Release a launch Elastic IP whose instance is gone (#661). On
				// the same tag rail: an Elastic IP the user allocated carries no
				// spawn:managed=true and is denied here, not merely skipped.
				"ec2:ReleaseAddress",
				// CreateTags, so the sweep can stamp an UNTAGGED spawn-managed
				// resource with its first-seen time and age it out on a later
				// cycle. Without this the stamp fails and the resource is skipped
				// forever — which is the hole that left 21 orphaned security
				// groups uncollectable after the reaper shipped.
				//
				// Tag-conditioned like the deletes, so the reaper can only stamp
				// something already carrying spawn:managed=true. It cannot adopt a
				// resource that is not ours by tagging it.
				"ec2:CreateTags",
			},
			Resource:  "*",
			Condition: ManagedTagCondition,
		},
		{
			// The empty-bucket sweep (#1301), one statement per bucket family.
			// The ARN prefix is the IAM rail: no other bucket in the account
			// can be listed, retagged or deleted with these. The rest of the
			// guard is the sweep's own checks (pkg/bucketsweep): it deletes
			// only an empty, spawn-tagged bucket named exactly for the account
			// and region, every call naming the account as the expected owner.
			//
			// The staging bucket gets no unconditioned list action: no role
			// spawn makes may list its task bootstrap objects (#1274), so the
			// sweep never does, and S3's refusal to delete a non-empty bucket
			// is its emptiness check. (The launch config sweep below lists
			// launch-config/ only.)
			Effect:   "Allow",
			Action:   StagingBucketSweepActions(),
			Resource: "arn:aws:s3:::spawn-staging-*",
		},
		{
			Effect:   "Allow",
			Action:   ResultsBucketSweepActions(),
			Resource: "arn:aws:s3:::spawn-results-*",
		},
		{
			// FSx: the #210 ephemeral-orphan net. DescribeFileSystems is read-only.
			//
			// DeleteFileSystem is NOT tag-conditioned here, unlike ec2:TerminateInstances
			// above, so the reaper's own in-code check (it only deletes a filesystem
			// tagged spawn:managed with no live lease, past a grace period) is the
			// only guard on this path. Worth stating plainly rather than implying an
			// IAM rail covers it.
			//
			// Two condition keys are easy to conflate here (#652). FSx exposes no
			// SERVICE key fsx:ResourceTag for this action — but the GLOBAL key
			// aws:ResourceTag/${TagKey} does work, and the cross-account role in
			// deployment/cloudformation/ttl-reaper-cross-account-role.yaml uses it.
			// Confirmed by IAM policy simulation: with the tag present and "true" the
			// call is `allowed`; absent, or present and "false", it is `implicitDeny`.
			//
			// Deliberately NOT adopted here yet. The simulation proves IAM EVALUATES
			// the key; it cannot prove FSx POPULATES it at request time, because the
			// simulator takes that context from the caller. If FSx does not supply it,
			// the condition fails closed — deletes denied, filesystems leak, which is
			// the safe direction but still a regression. Cross-account already carries
			// that dependency; adding it to scan-self would extend an unverified one
			// to the path #625 exists to make work. Resolve it with a real
			// ephemeral-FSx reap (see #613) before tightening this.
			Effect:   "Allow",
			Action:   []string{"fsx:DescribeFileSystems", "fsx:DeleteFileSystem"},
			Resource: "*",
		},
		{
			// The REAPER_GRACEFUL path asks spored to shut down cleanly over SSM
			// before an external terminate.
			//
			// Scoped to spawn-managed instances (#818). This was
			// `Resource: "*"` with no condition, which granted arbitrary shell as
			// root on ANY SSM-managed instance in the account — the reaper invokes
			// DocumentName "AWS-RunShellScript" (main.go:1029) — and so strictly
			// dominated the ec2:TerminateInstances that this same document
			// tag-gates with considerable care.
			//
			// The cross-account role in
			// deployment/cloudformation/ttl-reaper-cross-account-role.yaml:173-197
			// has had the correct shape all along; the scan-self copy never
			// received it. This is that shape, including the split below: the
			// comment that used to sit here claimed neither policy granted these
			// at all, which stopped being true when the cross-account grant landed.
			Effect:    "Allow",
			Action:    []string{"ssm:SendCommand"},
			Resource:  "arn:aws:ec2:*:*:instance/*",
			Condition: ManagedSSMTagCondition,
		},
		{
			// SendCommand authorizes against the instance AND the document, and a
			// document carries no spawn:managed tag — so conditioning this
			// statement too would deny every call. Scoped instead to the single
			// document the reaper actually names.
			Effect:   "Allow",
			Action:   []string{"ssm:SendCommand"},
			Resource: "arn:aws:ssm:*:*:document/AWS-RunShellScript",
		},
		{
			// GetCommandInvocation takes no resource-level ARN, so Resource "*" is
			// the only expressible form. It only reads the result of a command
			// this role already sent.
			Effect:   "Allow",
			Action:   []string{"ssm:GetCommandInvocation"},
			Resource: "*",
		},
		{
			// The per-task IAM role sweep (#1300, pkg/instancerole). ListRoles
			// has no resource-level ARN; it returns names only (no tags), and
			// everything the reaper does with a name is in the grants below.
			Effect:   "Allow",
			Action:   []string{"iam:ListRoles"},
			Resource: "*",
		},
		{
			// Reading one candidate role: its tags, creation date and
			// RoleLastUsed (GetRole), the profiles it is in, and its policies so
			// they can be removed first. Read-only, and unconditioned on
			// purpose: the reaper has to read an untagged role to learn that it
			// must keep it.
			Effect: "Allow",
			Action: []string{
				"iam:GetRole",
				"iam:ListInstanceProfilesForRole",
				"iam:ListRolePolicies",
				"iam:ListAttachedRolePolicies",
			},
			Resource: InstanceRoleARN,
		},
		{
			Effect:   "Allow",
			Action:   []string{"iam:GetInstanceProfile"},
			Resource: InstanceProfileARN,
		},
		{
			// The deletes, contained twice: by name to spawn-instance-* roles,
			// and by tag to ones spawn marked spawn:managed=true. So the shared
			// spored-instance-role, the reaper's own role and every role a user
			// made are denied by IAM, not merely skipped by code.
			// RemoveRoleFromInstanceProfile is the profile statement's: IAM
			// authorizes it against the instance profile only.
			Effect: "Allow",
			Action: []string{
				"iam:DeleteRolePolicy",
				"iam:DetachRolePolicy",
				"iam:DeleteRole",
			},
			Resource:  InstanceRoleARN,
			Condition: ManagedIAMTagCondition,
		},
		{
			Effect: "Allow",
			Action: []string{
				"iam:RemoveRoleFromInstanceProfile",
				"iam:DeleteInstanceProfile",
			},
			Resource:  InstanceProfileARN,
			Condition: ManagedProfileTagCondition,
		},
		{
			// The abandoned-pool sweep (#1351, pkg/poolqueue). ListQueues has
			// no resource-level ARN; it returns queue URLs only, and the sweep
			// asks it for the spawn-pool- prefix.
			Effect:   "Allow",
			Action:   []string{"sqs:ListQueues"},
			Resource: "*",
		},
		{
			// Reading a pool queue (its tags, creation time and message
			// counts) and deleting it, on spawn-pool-* names only. Not
			// tag-conditioned, as for fsx:DeleteFileSystem: that SQS
			// populates aws:ResourceTag for DeleteQueue has not been proven
			// against a live account, and an unproven condition fails closed
			// silently. The sweep's own checks are the rest of the guard: it
			// deletes only a queue tagged spawn:managed=true whose
			// spawn:pool-run-id tag matches its name, empty, a day old, with
			// no instance holding the pool's workers' profile or tag.
			//
			// sqs:GetQueueUrl is the account-idle sweep's re-check of a pool
			// queue in its plan (#1654, pkg/teardown's Describe).
			Effect:   "Allow",
			Action:   []string{"sqs:GetQueueAttributes", "sqs:ListQueueTags", "sqs:DeleteQueue", "sqs:GetQueueUrl"},
			Resource: PoolQueueARN,
		},
		{
			// The pools' staged specs (#1351): delete only, and only under
			// staging/pool-specs/ in spawn's results buckets. Listing them is
			// the results-bucket statement's s3:ListBucket. A results object
			// outside that prefix cannot be deleted by the reaper.
			Effect:   "Allow",
			Action:   []string{"s3:DeleteObject"},
			Resource: PoolSpecsARN,
		},
		{
			// The launch config object sweep (#1359, pkg/launchconfig):
			// listing the staging buckets, but only under launch-config/. The
			// condition is what keeps the task bootstrap objects beside them
			// (bootstrap/...) unlistable, as they are to every other role
			// (#1274): their keys are their secret.
			Effect:    "Allow",
			Action:    []string{"s3:ListBucket"},
			Resource:  StagingBucketARN,
			Condition: LaunchConfigListCondition,
		},
		{
			// And deleting a config object, nothing else in the bucket. The
			// sweep deletes only one no instance or Spot request in its
			// region references, written over a day ago.
			Effect:   "Allow",
			Action:   []string{"s3:DeleteObject"},
			Resource: LaunchConfigObjectARN,
		},
	}, append(AccountIdleStatements(), AccountIdleReapStatements()...)...)
}

// LifecycleTableARN is the shared-account lifecycle lease table
// (libs/lifecycle.TableName) in any region of the account the policy is in.
// The only DynamoDB table the reaper may touch in a member account.
const LifecycleTableARN = "arn:aws:dynamodb:*:*:table/spore-host-lifecycle"

// CalqueRoleARN and CalqueQueueARN are calque's roles and queues, which the
// account-idle sweep reads (never changes) to judge calque active
// (pkg/calquefootprint, #1654).
const (
	CalqueRoleARN  = "arn:aws:iam::*:role/calque-*"
	CalqueQueueARN = "arn:aws:sqs:*:*:calque-*"
)

// AccountIdleStatements are what the account-idle sweep (#1654) needs in a
// member account, beyond the sweeps above, in either mode: the lifecycle
// lease, and the reads of `spawn footprint`'s scan and of calque's footprint,
// with which it plans and re-checks a teardown. What its reap deletes
// (#1657) is AccountIdleReapStatements.
//
// None of them deletes anything spawn or a user made. The writes are all on
// the lease table: GetItem, UpdateItem and the item actions of the
// TransactWriteItems that Observe sends (DynamoDB authorizes a transaction
// per item action, so ConditionCheckItem, PutItem, UpdateItem and DeleteItem
// are all listed), Observe's DeleteItem of a closing sentinel a dead closer
// left (libs v0.57.0), and creating that table, tagged, if it went missing
// between the sweep's read of it and its write. The claim is
// ClaimIfUnchanged (GetItem, UpdateItem; spawn#1705). In reap mode a scope
// whose teardown is complete is finished (Lease.Finish, a DeleteItem of the
// scope's item) and its table closed if no tool's item is left in it
// (CloseTableIfEmpty: a PutItem of the closing sentinel, a strongly
// consistent Scan of the table, a GetItem of the sentinel, and DeleteTable).
// So Scan and DeleteTable are granted, on this one table. The sweep never
// creates the table for an account no spawn creator has marked.
//
// The reads are Resource '*' where the footprint scan spans every spore.host
// name prefix (IAM metadata and tags, CloudFormation, whose listing of every
// stack is authorized as both DescribeStacks and ListStacks, Lambda, Logs,
// EventBridge, Scheduler, SNS, DynamoDB table listing and tags, the tagging
// API, the EC2 images, snapshots, volumes and network interfaces) or the API
// has no resource ARN (ListBuckets, which returns names only). Two reads are
// narrower: inline policy documents are read only on calque's roles, and
// calque's queues only for their attributes and tags. S3 bucket tags and
// emptiness stay on spawn's two bucket families (the sweep statements
// above): another bucket the footprint names is reported without its tags,
// and a staging bucket's emptiness is never listed (#1274), so the footprint
// classes it as holding user data and the plan keeps it.
func AccountIdleStatements() []Statement {
	return []Statement{
		{
			Effect: "Allow",
			Action: []string{
				"dynamodb:GetItem",
				"dynamodb:UpdateItem",
				"dynamodb:PutItem",
				"dynamodb:DeleteItem",
				"dynamodb:ConditionCheckItem",
				"dynamodb:DescribeTable",
				"dynamodb:CreateTable",
				"dynamodb:TagResource",
				// CloseTableIfEmpty, once a reap finishes (#1657).
				"dynamodb:Scan",
				"dynamodb:DeleteTable",
			},
			Resource: LifecycleTableARN,
		},
		{
			Effect: "Allow",
			Action: []string{
				// The footprint lists every stack (DescribeStacks with no
				// StackName), which CloudFormation authorizes as ListStacks
				// too; neither has a narrower resource for that call
				// (spawn#1684). Then each spore.host stack's resources
				// (spawn#1689), so what a stack made is kept with it. That
				// one could be scoped to stack ARNs, but not to the
				// footprint's stacks: it matches their names case-blind and
				// by exact name, and an ARN pattern does neither, so a stack
				// it missed would hold every plan. DescribeStacks on '*'
				// already returns more about every stack than its list of
				// resource IDs.
				"cloudformation:DescribeStacks",
				"cloudformation:ListStackResources",
				"cloudformation:ListStacks",
				"dynamodb:ListTables",
				"dynamodb:ListTagsOfResource",
				"ec2:DescribeImages",
				"ec2:DescribeNetworkInterfaces",
				"ec2:DescribeSnapshots",
				"ec2:DescribeVolumes",
				"events:ListEventBuses",
				"events:ListRules",
				"events:ListTagsForResource",
				"lambda:ListFunctions",
				"lambda:ListTags",
				"logs:DescribeLogGroups",
				"logs:ListTagsForResource",
				"scheduler:GetSchedule",
				"scheduler:ListSchedules",
				"sns:ListTopics",
				"sns:ListTagsForResource",
				"tag:GetResources",
			},
			Resource: "*",
		},
		{
			// IAM metadata: names, tags, attachments and the profile-role
			// links, never a policy document.
			Effect: "Allow",
			Action: []string{
				"iam:GetRole",
				"iam:ListRoleTags",
				"iam:ListAttachedRolePolicies",
				"iam:ListInstanceProfilesForRole",
				"iam:GetInstanceProfile",
				"iam:ListInstanceProfiles",
				"iam:ListInstanceProfileTags",
				"iam:ListPolicies",
				"iam:GetPolicy",
				"iam:ListPolicyTags",
			},
			Resource: "*",
		},
		{
			// calque's per-queue inline grants (q-<hash>) on its worker roles.
			Effect:   "Allow",
			Action:   []string{"iam:ListRolePolicies", "iam:GetRolePolicy"},
			Resource: CalqueRoleARN,
		},
		{
			// The names of spored-instance-role's inline policies, never a
			// document: its re-check, in either mode, keeps a role that
			// carries one teardown does not own (pkg/teardown, spawn#1657).
			// Its managed policies are read by the IAM metadata grant above.
			Effect:   "Allow",
			Action:   []string{"iam:ListRolePolicies"},
			Resource: SporedRoleARN,
		},
		{
			// GetQueueUrl is the reap's re-check of a queue (#1657,
			// calquefootprint's deleter); read-only like the other two.
			Effect:   "Allow",
			Action:   []string{"sqs:GetQueueAttributes", "sqs:ListQueueTags", "sqs:GetQueueUrl"},
			Resource: CalqueQueueARN,
		},
		{
			// The footprint's bucket listing. No resource ARN; names only.
			Effect:   "Allow",
			Action:   []string{"s3:ListAllMyBuckets"},
			Resource: "*",
		},
	}
}

// The resources the account-idle reap (#1657) may delete beyond the sweeps'
// own, and the rails on them.
//
// SporedRoleARN and SporedProfileARN are spawn's shared default identity
// (pkg/aws SporedRoleName and SporedInstanceProfileName): residue, which
// pkg/footprintspawn classes deletable once the account is idle. No sweep
// deletes them; only the account-idle teardown does.
//
// SporedPolicyARN is spawn's versioned managed policies at /spore-host/
// (spored-policy-vN, spored-baseline-policy-vN,
// spored-nested-baseline-policy-vN). SetupPolicyARN is what `spawn
// setup-account` provisions beside them (spawn-instance-boundary and
// spawn-user-lifecycle), which no copy of this policy may delete: it is
// denied explicitly (spawn#1664), whatever else is granted.
//
// CalqueProfileARN is calque's instance profiles, beside CalqueRoleARN.
// SecurityGroupARN and SecurityGroupRuleARN are EC2's resource ARNs for a
// group and for one of its rules: calque revokes a rule by its ID, which EC2
// authorizes against the rule as well as the group. A rule can carry tags,
// but neither spawn nor calque tags its rules, so there is none for a
// condition to match there; the group's grant carries the rail.
//
// AnyPolicyARN is every customer managed policy, for the Denies that keep
// one tagged spore-host:permanent=true or spore-host:role=service.
const (
	SporedRoleARN        = "arn:aws:iam::*:role/spored-instance-role"
	SporedProfileARN     = "arn:aws:iam::*:instance-profile/spored-instance-profile"
	SporedPolicyARN      = "arn:aws:iam::*:policy/spore-host/spored-*"
	SetupPolicyARN       = "arn:aws:iam::*:policy/spore-host/spawn-*"
	CalqueProfileARN     = "arn:aws:iam::*:instance-profile/calque-*"
	AnyPolicyARN         = "arn:aws:iam::*:policy/*"
	SecurityGroupARN     = "arn:aws:ec2:*:*:security-group/*"
	SecurityGroupRuleARN = "arn:aws:ec2:*:*:security-group-rule/*"
)

// The calque rails (calque#229): calque tags what it owns
// spore-host:managed-by=calque (libs/tags), and its teardown deletes nothing
// else (footprint.Deletable). Each is its action's service's own key, or the
// global aws: one for SQS, which has no service key for a queue's tags.
var (
	CalqueIAMTagCondition = map[string]map[string]string{
		"StringEquals": {"iam:ResourceTag/spore-host:managed-by": "calque"},
	}
	// CalqueProfileTagCondition is calque's rail on an instance profile: the
	// global key, as ManagedProfileTagCondition is spawn's.
	CalqueProfileTagCondition = map[string]map[string]string{
		"StringEquals": {"aws:ResourceTag/spore-host:managed-by": "calque"},
	}
	CalqueEC2TagCondition = map[string]map[string]string{
		"StringEquals": {"ec2:ResourceTag/spore-host:managed-by": "calque"},
	}
	CalqueSQSTagCondition = map[string]map[string]string{
		"StringEquals": {"aws:ResourceTag/spore-host:managed-by": "calque"},
	}
)

// The Denies' conditions (spawn#1657, as lagotto#333 denies role=service): a
// managed policy tagged spore-host:permanent=true, or spore-host:role=service,
// is never deleted, whatever is allowed. Two statements, as one condition
// block ANDs its keys. A managed policy's tags are the global key.
var (
	PermanentTagCondition = map[string]map[string]string{
		"StringEquals": {"aws:ResourceTag/spore-host:permanent": "true"},
	}
	ServiceTagCondition = map[string]map[string]string{
		"StringEquals": {"aws:ResourceTag/spore-host:role": "service"},
	}
)

// AccountIdleReapStatements are what the account-idle sweep's reap (#1657)
// deletes with, in a member account, beyond the sweeps' grants above, which
// it shares: spawn's teardown (pkg/teardown.NewAccountIdle:
// REAPER_ACCOUNT_IDLE=reap) and calque's (calquefootprint.NewAccountDeleter:
// REAPER_CALQUE_IDLE=reap). The member role holds them whatever the switches
// say; the code deletes only under its switch, and only what its
// footprint's guard allows.
//
// Every delete is on a rail, by tag or by name: spawn's on
// spawn:managed=true (ec2:ResourceTag on EC2, iam:ResourceTag on a role,
// aws:ResourceTag on an instance profile), or spawn's own policy names;
// calque's on spore-host:managed-by=calque and calque's names. Nothing here
// can delete the boundary, the user lifecycle policy, a managed policy tagged
// spore-host:permanent=true or spore-host:role=service, a volume, an AMI, a
// snapshot, an S3 object, a user's role, or a resource of any other tool.
//
// spawn's rail and its code's guard are two tags, and both must hold: IAM
// allows the delete only on spawn:managed=true, which every spawn creator
// writes, and footprint.Deletable deletes only what carries
// spore-host:managed-by=spawn. A resource with one and not the other is
// kept, by the guard or by AccessDenied: it fails closed.
//
// No volume is deleted (NewAccountIdle keeps them: a detached one may hold
// a user's data), and no instance is terminated by the teardown (every state
// but terminated is in use), so ec2:DeleteVolume, and the
// ec2:DisassociateAddress behind a terminate, are not granted for it. The
// instance terminate the TTL sweep holds is its own grant, above.
func AccountIdleReapStatements() []Statement {
	return []Statement{
		{
			// An egress proxy's two groups name each other, and its teardown
			// revokes those rules before deleting them (pkg/egressproxy/deploy);
			// calque's revokes a rule naming calque-nfs-sg in a spawn group.
			// Only in a group tagged spawn:managed=true.
			Effect:    "Allow",
			Action:    []string{"ec2:RevokeSecurityGroupIngress", "ec2:RevokeSecurityGroupEgress"},
			Resource:  SecurityGroupARN,
			Condition: ManagedTagCondition,
		},
		{
			// calque-nfs-sg: revoke every rule naming it, then delete it, in a
			// group calque owns. A rule in a group that is neither spawn's nor
			// calque's is denied, and calque's delete of its group fails.
			Effect:    "Allow",
			Action:    []string{"ec2:RevokeSecurityGroupIngress", "ec2:RevokeSecurityGroupEgress", "ec2:DeleteSecurityGroup"},
			Resource:  SecurityGroupARN,
			Condition: CalqueEC2TagCondition,
		},
		{
			// The rule resource of a revoke by rule ID. Neither spawn nor
			// calque tags a rule, so no tag condition could match it; alone
			// it revokes nothing, as EC2 authorizes the revoke against the
			// group too, which the grants above confine to spawn's and
			// calque's.
			Effect:   "Allow",
			Action:   []string{"ec2:RevokeSecurityGroupIngress", "ec2:RevokeSecurityGroupEgress"},
			Resource: SecurityGroupRuleARN,
		},
		{
			// Finding which rules name calque-nfs-sg. No resource-level ARN.
			Effect:   "Allow",
			Action:   []string{"ec2:DescribeSecurityGroupRules"},
			Resource: "*",
		},
		{
			// spawn's shared identity, on the per-task roles' rails
			// (pkg/teardown deleteSharedRole): spawn's own inline policies
			// deleted, its managed ones detached, never deleted, then the
			// role, once it is in no profile. Taking it out of its profile
			// is the profile's grant: IAM authorizes
			// RemoveRoleFromInstanceProfile on the profile only.
			Effect:    "Allow",
			Action:    []string{"iam:DeleteRolePolicy", "iam:DetachRolePolicy", "iam:DeleteRole"},
			Resource:  SporedRoleARN,
			Condition: ManagedIAMTagCondition,
		},
		{
			Effect:    "Allow",
			Action:    []string{"iam:RemoveRoleFromInstanceProfile", "iam:DeleteInstanceProfile"},
			Resource:  SporedProfileARN,
			Condition: ManagedProfileTagCondition,
		},
		{
			// spawn's managed policies, once no role holds them (IAM refuses
			// an attached one). By name only: the code deletes only a
			// spored-* policy at /spore-host/ (pkg/instancerole
			// IsSporedPolicyName), and the setup policies beside them are
			// denied below.
			Effect:   "Allow",
			Action:   []string{"iam:DeletePolicy"},
			Resource: SporedPolicyARN,
		},
		{
			// spawn#1664: never the boundary, nor the user lifecycle policy.
			Effect:   "Deny",
			Action:   []string{"iam:DeletePolicy", "iam:DeletePolicyVersion"},
			Resource: SetupPolicyARN,
		},
		{
			// Never a managed policy tagged spore-host:permanent=true...
			Effect:    "Deny",
			Action:    []string{"iam:DeletePolicy", "iam:DeletePolicyVersion"},
			Resource:  AnyPolicyARN,
			Condition: PermanentTagCondition,
		},
		{
			// ...nor one of spore.host's own service.
			Effect:    "Deny",
			Action:    []string{"iam:DeletePolicy", "iam:DeletePolicyVersion"},
			Resource:  AnyPolicyARN,
			Condition: ServiceTagCondition,
		},
		{
			// calque's roles: its queue grants (q-*) and other inline
			// policies deleted, managed policies detached (never deleted),
			// then deleted. Out of its profiles is the profile's grant.
			Effect:    "Allow",
			Action:    []string{"iam:DeleteRolePolicy", "iam:DetachRolePolicy", "iam:DeleteRole"},
			Resource:  CalqueRoleARN,
			Condition: CalqueIAMTagCondition,
		},
		{
			Effect:    "Allow",
			Action:    []string{"iam:RemoveRoleFromInstanceProfile", "iam:DeleteInstanceProfile"},
			Resource:  CalqueProfileARN,
			Condition: CalqueProfileTagCondition,
		},
		{
			// calque's queues (calque-pool-*, calque-fleet-*), once idle.
			Effect:    "Allow",
			Action:    []string{"sqs:DeleteQueue"},
			Resource:  CalqueQueueARN,
			Condition: CalqueSQSTagCondition,
		},
	}
}

// StagingBucketARN is spawn's staging buckets themselves.
const StagingBucketARN = "arn:aws:s3:::spawn-staging-*"

// LaunchConfigObjectARN is the only staging-bucket object the reaper may
// delete: a launch config object (#1359, pkg/launchconfig.Key). It reads none.
const LaunchConfigObjectARN = "arn:aws:s3:::spawn-staging-*/launch-config/config-*.json"

// LaunchConfigListCondition limits the sweep's s3:ListBucket on the staging
// buckets to keys under launch-config/ (the s3:prefix the sweep sends).
var LaunchConfigListCondition = map[string]map[string]string{
	"StringLike": {"s3:prefix": "launch-config/*"},
}

// ScheduleReferenceStatements are what the per-task role sweep needs to know
// which roles an enabled schedule will launch with (#1378, pkg/instancerole
// ScheduleSource): a Scan of the schedules table and a read of each params
// object. Read-only and on exactly those resources. They run on the reaper's
// OWN credentials, in the account the schedules are in, whatever the scan
// mode, so they are not in ScanSelfStatements (which is also the member
// accounts' role, where there are no schedules): the SAM template grants
// them to the function outside the ScanSelf branch, and
// ScanSelfPolicyDocument, the one role `spawn reaper deploy` creates, carries
// both sets.
func ScheduleReferenceStatements() []Statement {
	return []Statement{
		{
			// Scan, not Query: the table's only index is keyed on user_id
			// and next_execution_time, and a record missing either would be
			// absent from it. A schedule the reaper did not see would lose
			// its role.
			Effect:   "Allow",
			Action:   []string{"dynamodb:Scan"},
			Resource: SchedulesTableARN,
		},
		{
			Effect:   "Allow",
			Action:   []string{"s3:GetObject"},
			Resource: ScheduleParamsARN,
		},
	}
}

// SchedulesBucketARN is the schedules buckets themselves (#1398), for the one
// bucket-level action the params sweep needs: listing, and only under
// pkg/scheduler.ParamsKeyPrefix (ScheduleParamsListCondition).
const SchedulesBucketARN = "arn:aws:s3:::spawn-schedules-*"

// ScheduleParamsListCondition limits the params sweep's s3:ListBucket to keys
// under schedules/ (the s3:prefix the sweep sends): it can enumerate the
// params and queue configs there and nothing else in the bucket.
var ScheduleParamsListCondition = map[string]map[string]string{
	"StringLike": {"s3:prefix": "schedules/*"},
}

// ScheduleParamsSweepStatements are what the orphaned schedule params sweep
// needs (#1398, pkg/schedulesweep): find the account's spawn-schedules-*
// buckets (ListBuckets has no resource-level ARN; it returns names only),
// list them under schedules/, read an object's tags to tell a schedule's
// params from a queue config, and delete the orphans. Every object grant is on
// ScheduleParamsARN, so no other key in a schedules bucket and no other bucket
// can be read for tags or deleted. Like ScheduleReferenceStatements they run
// on the reaper's OWN credentials, in the account the schedules are in, so
// they are not in ScanSelfStatements (the member accounts' role).
func ScheduleParamsSweepStatements() []Statement {
	return []Statement{
		{
			Effect:   "Allow",
			Action:   []string{"s3:ListAllMyBuckets"},
			Resource: "*",
		},
		{
			Effect:    "Allow",
			Action:    []string{"s3:ListBucket"},
			Resource:  SchedulesBucketARN,
			Condition: ScheduleParamsListCondition,
		},
		{
			Effect:   "Allow",
			Action:   []string{"s3:GetObjectTagging", "s3:DeleteObject"},
			Resource: ScheduleParamsARN,
		},
	}
}

// SweepsTableARN and PipelinesTableARN are the orchestration tables the
// account-idle sweep reads (#1654), beside the schedules table: a sweep or a
// pipeline that is not finished there is an orchestrator working for a member
// account. In pkg/scheduler.TableRegion, like the schedules.
const (
	SweepsTableARN    = "arn:aws:dynamodb:us-east-1:*:table/spawn-sweep-orchestration"
	PipelinesTableARN = "arn:aws:dynamodb:us-east-1:*:table/spawn-pipeline-orchestration"
)

// InfraActivityStatements are the account-idle sweep's reads of the
// orchestration tables, on the reaper's OWN credentials (#1654): a Scan of
// each, read-only. The schedules table's Scan is ScheduleReferenceStatements'.
// For a self-hosted reaper the tables are normally absent from its account;
// the sweep reads a missing table as no records.
func InfraActivityStatements() []Statement {
	return []Statement{
		{Effect: "Allow", Action: []string{"dynamodb:Scan"}, Resource: SweepsTableARN},
		{Effect: "Allow", Action: []string{"dynamodb:Scan"}, Resource: PipelinesTableARN},
	}
}

// ScheduleStatements are every grant the reaper needs on its own credentials
// for the schedules: ScheduleReferenceStatements and
// ScheduleParamsSweepStatements.
func ScheduleStatements() []Statement {
	return append(ScheduleReferenceStatements(), ScheduleParamsSweepStatements()...)
}

// OwnAccountStatements are every grant the reaper needs on its own
// credentials: ScheduleStatements and InfraActivityStatements. The SAM
// template grants exactly these to the function, outside the ScanSelf branch.
func OwnAccountStatements() []Statement {
	return append(ScheduleStatements(), InfraActivityStatements()...)
}

// StagingBucketSweepActions are what the empty-bucket sweep (#1301) needs on
// spawn-staging-*: read and write the bucket's tags, and delete it. Nothing
// that lists it or reads an object in it.
func StagingBucketSweepActions() []string {
	return []string{"s3:GetBucketTagging", "s3:PutBucketTagging", "s3:DeleteBucket"}
}

// ResultsBucketSweepActions are what the sweep needs on spawn-results-*, as
// IAM names. They differ from the SDK method names in five places: HeadBucket
// is s3:ListBucket, ListObjectVersions s3:ListBucketVersions,
// ListMultipartUploads s3:ListBucketMultipartUploads,
// GetBucketLifecycleConfiguration s3:GetLifecycleConfiguration, and
// DeleteBucketTagging is authorized as s3:PutBucketTagging. No object is read.
func ResultsBucketSweepActions() []string {
	return []string{
		"s3:ListBucket",
		"s3:ListBucketVersions",
		"s3:ListBucketMultipartUploads",
		"s3:GetBucketTagging",
		"s3:PutBucketTagging",
		"s3:GetLifecycleConfiguration",
		"s3:DeleteBucket",
	}
}

// ScanSelfPolicyDocument renders [ScanSelfStatements] and
// [OwnAccountStatements] as one IAM policy document: the policy of the
// single role a scan-self reaper runs as (`spawn reaper deploy`), which is
// both its own credentials and the scanned account's.
func ScanSelfPolicyDocument() (string, error) {
	doc := map[string]interface{}{
		"Version":   "2012-10-17",
		"Statement": append(ScanSelfStatements(), OwnAccountStatements()...),
	}
	b, err := json.Marshal(doc)
	if err != nil {
		return "", fmt.Errorf("reaperiam: marshal policy: %w", err)
	}
	return string(b), nil
}

// GrantedActions is the flat set of actions [ScanSelfStatements] allows, for the
// drift test and for anything that needs to answer "can the reaper call X".
func GrantedActions() map[string]bool {
	out := map[string]bool{}
	for _, st := range ScanSelfStatements() {
		if st.Effect != "Allow" {
			continue
		}
		for _, a := range st.Action {
			out[a] = true
		}
	}
	return out
}
