package aws

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/iam"
	"github.com/aws/aws-sdk-go-v2/service/iam/types"
	"github.com/spore-host/libs/tags/iamtags"

	"github.com/spore-host/spawn/pkg/sporetags"
)

// The spawn-instance permissions boundary.
//
// Every role spawn creates (spored-instance-role, every spawn-instance-* role
// including the nested-spawn and app roles, the worker-pool roles, and the
// cross-account sweep role) is created with, or retrofitted onto, this
// customer-managed policy as its permissions boundary. A role's effective
// permissions are the intersection of whatever is written onto it and this
// boundary, so a caller who can write a role's policies — which spawn does by
// design, with caller-chosen documents (--iam-policy-file, the task staging
// policy, --iam-managed-policies) — still cannot give the role itself IAM
// writes, a way into another account, a role assumed through STS, or a role
// to pass but spawn's own instance roles to EC2 (Residual says what remains).
//
// Shape. A boundary that allows "*" is no containment; one that enumerates
// only what spawn's own roles need breaks the user workloads that pass a broad
// --iam-policy-file (the whole point of that flag). So the ceiling is broad for
// every service but IAM — Allow NotAction "iam:*" on "*" — and for IAM it is an
// allowlist of reads and the calls spawn's own roles make:
//
//   - iam:Get* and iam:List*: read-only (iam:GetContextKeysFor* among them).
//   - iam:SimulatePrincipalPolicy and iam:SimulateCustomPolicy: read-only
//     evaluations (`spawn doctor` and `spawn launch --dry-run` ask the
//     simulator).
//   - iam:GenerateCredentialReport and iam:GenerateServiceLastAccessedDetails:
//     each starts a report that a Get* call reads; neither changes a
//     principal, a policy or a credential.
//   - iam:CreateServiceLinkedRole: an account's first FSx data-repository
//     association (spored-instance-role and the spored baseline, #622) and its
//     first Spot launch (the sweep role) create a service-linked role, whose
//     trust and permissions AWS defines.
//   - iam:PassRole, in a statement of its own (schema 4), of spawn's instance
//     roles only, and to EC2 only (iam:PassedToService ec2.amazonaws.com):
//     role/spored-instance-role, role/spawn-instance-* and role/spawnd-role, in
//     any account (a Resource takes no policy variable, below; a role passed to
//     EC2 is in the instance's own account). Those are the passes spawn makes
//     from a capped role, every one to EC2: the nested-spawn role passes
//     spored-instance-role and itself, a spawn-instance-nested-* role, to a
//     child (nested_spawn.go), and the cross-account sweep role passes
//     spored-instance-role, spawnd-role and spawn-instance-* to a member
//     (sweep_role.go). spawn-instance-* is the family spawn names its own
//     instance roles in: the per-policy roles (--iam-policy, --iam-policy-file,
//     --iam-managed-policies, --s3-read/--s3-write) and the task,
//     pipeline-stage and batch-queue roles (all spawn-instance-<hash>), the
//     pool workers (spawn-instance-pool-*), the app role
//     (spawn-instance-app) and the nested-spawn roles. spored and every other
//     capped role pass no role (internal/iamcoverage discovers each
//     principal's passes). spawnd-role is the one name spawn does not create:
//     scripts/setup-spawnd-iam-role.sh does, and a detached sweep may name it
//     (cmd orchestratorPassableProfiles), so the sweep role passes it. A role
//     spawn creates under another name is not passable from a capped role:
//     SpawnSweepCrossAccountRole, a pre-#1319 pool role (spawn-pool-worker-*),
//     and a role a caller names with --iam-role, each of which only the
//     caller's own credentials pass.
//     TestSpawnInstanceBoundaryAllowsTheIAMGrantsOfTheRolesItCaps derives the
//     passes from the capped roles' policies,
//     TestSpawnInstanceBoundaryAdmitsEveryPassACappedRoleMakes pins the ones
//     the code makes, and TestSpawnInstanceBoundaryPassesOnlySpawnRolesToEC2
//     holds the rest out.
//
// Every other IAM action is outside the ceiling, so it is implicitly denied
// however a role is granted it: every write to a user, group, role, instance
// profile, policy, credential, MFA device, identity provider, account setting
// or tag, and any IAM action AWS adds later. An enumerated Deny covers only the
// writes it names, which is why the ceiling is no longer "*" plus Denies
// (schema 2). TestSpawnInstanceBoundaryDeniesEveryOtherIAMOperation holds the
// allowlist against every operation in the IAM SDK, and
// TestSpawnInstanceBoundaryIAMAllowlistIsPinned pins its exact actions and the
// roles PassRole reaches, so an addition (an action with no SDK operation
// included) is a decision with a reason, not an edit.
//
// No role this boundary caps needs an IAM write, so the boundary admits none
// beyond CreateServiceLinkedRole (in the allowlist) and PassRole (in its own
// statement, of spawn's instance roles to EC2). spored and every feature role
// (pool worker, pipeline stage, task, batch queue, app) call no IAM API
// (internal/iamcoverage discovers their calls). The nested-spawn role writes no
// IAM by design: a child launches on an existing profile, never a new role
// (nested_spawn.go). The sweep role holds only iam:PassRole and
// iam:CreateServiceLinkedRole. Roles, their policies and this boundary are
// created and updated with the launching caller's or an administrator's own
// credentials, which this boundary does not cap.
// TestSpawnInstanceBoundaryAllowsTheIAMGrantsOfTheRolesItCaps holds that.
//
// The explicit Denies stay, as defense in depth: they hold even if a later
// edit widens an Allow, and the documented user baseline names this policy
// literally. They are:
//
//   - IAM administration (creating or mutating users, roles, groups, policies,
//     access keys, login profiles, assume-role trust, and permissions
//     boundaries), which the allowlist already excludes.
//   - organizations:* and account:*, so an instance cannot touch the
//     organization or account-level settings.
//   - sts:AssumeRole into another account (aws:ResourceAccount !=
//     aws:PrincipalAccount), so an instance cannot be used as a pivot into
//     accounts the caller is trusted into. The Deny below now covers it too;
//     it stays, whole, because schema 1 carried it.
//   - sts:AssumeRoot (schema 3), which no spawn role calls. It acts from an
//     organization's management or delegated-administrator account on a
//     member account's root user, which no role spawn creates has a reason to
//     reach.
//   - sts:AssumeRole into any role, in the account too (schema 4), with the
//     STS calls that trade a token for credentials or mint one. No capped
//     role assumes a role: every AssumeRole in spawn is made by an uncapped
//     principal (the sweep orchestrator's execution role assumes
//     SpawnSweepCrossAccountRole, the TTL reaper's function role its target
//     roles, and the CLI the sweep role with the caller's own credentials,
//     pkg/sweep), so there is no role to except, and a capped role cannot
//     assume, through STS, a same-account role whose trust delegates to the
//     account. sts:GetWebIdentityToken and sts:GetDelegatedAccessToken, which
//     no spawn role calls either, are denied with it: the first mints a web
//     identity token, which a role trusting the account's own token issuer
//     would accept, and the second trades a delegation token for credentials.
//     sts:GetFederationToken and sts:GetSessionToken are named so that, with
//     DenyAssumeRoot, every STS call that returns credentials is denied; STS
//     refuses both to a role session already, so naming them changes nothing.
//     sts:AssumeRoleWithWebIdentity and sts:AssumeRoleWithSAML are named for
//     a request a capped role signs; neither needs a signature, and an
//     unsigned call has no caller for any boundary to cap (Residual).
//
// Residual (stated in the IAM reference):
//
//   - PassRole reaches every role at those names, not only the roles spawn
//     capped. A role spawn creates carries this boundary, and the documented
//     user baseline's PermissionsBoundary condition holds a user's to it; one
//     an administrator makes under one of the names (or at an IAM path
//     beginning /spawn-instance-, which role/spawn-instance-* also matches),
//     and spawnd-role, which its script makes, are passable with whatever
//     permissions they carry. And a capped role that passes another of
//     spawn's roles acts with that role's grants, capped by this boundary but
//     not by the passer's own policy.
//   - sts:AssumeRoleWithWebIdentity and sts:AssumeRoleWithSAML, unsigned. A
//     process holding an OpenID Connect token or a SAML assertion from an
//     identity provider the account trusts can exchange it for any role whose
//     trust accepts it, whatever role it runs as: only that role's trust
//     policy is evaluated. sts:GetWebIdentityToken, STS's own way to mint
//     such a token, is denied above; others stay under the ceiling where an
//     account has set them up (cognito-identity:GetOpenIdTokenForDeveloperIdentity
//     on an identity pool, an EKS service-account token on a cluster the
//     instance can reach), and whether a role trusts their tokens is that
//     role's trust policy's to decide.
//   - Acting through another principal's credentials without STS. The ceiling
//     is every service but IAM, by design, so a capped role granted, say,
//     ssm:SendCommand to an instance with a broader role,
//     lambda:UpdateFunctionCode on a function with one, or codebuild:StartBuild
//     of a project with one runs code under that role. The boundary does not
//     reach what another role's code does; the grants that let a capped role
//     run it are the caller's choice (--iam-policy-file and the rest).
//
// And one by design: within the boundary a caller can still grant an instance
// data-plane access the caller does not hold themselves — e.g. S3 on a bucket
// their own identity cannot read, via --iam-policy-file. IAM cannot express
// "role ⊆ caller". What the boundary removes is the capped role's own IAM
// writes, account/organization/cross-account reach, role assumption through
// STS, and passing any role but spawn's instance roles to EC2: even a role
// with AdministratorAccess attached, capped by this boundary, cannot itself
// create a user, change a group's members, attach a policy, delete a
// credential, edit its own boundary, read the organization, assume a role
// through STS, or pass a role to anything but EC2, and to EC2 only spawn's own
// instance roles (the PassRole residual above). It does not stop a capped
// role running code under another role through a data-plane service (the
// last residual above).
//
// A workload that passed its own roles (to SageMaker, Lambda, ECS, or to EC2
// under another name) or assumed roles through STS, under an
// --iam-policy-file or --iam-managed-policies grant, is refused from schema 4.
//
// An account that needs a tighter ceiling launches with --instance-profile,
// naming a profile an administrator manages. Editing this policy by hand does
// not last: `spawn setup-account` treats any document other than spawn's as
// drift and writes spawn's over it.
//
// A role spawn finds rather than creates (one a caller names with --iam-role,
// or spawn's own from an older spawn) is moved onto the boundary only when it
// has none. A role with another boundary is refused, before anything is
// written to it (ForeignBoundaryError, #1780): that boundary is someone's
// ceiling for the role, which spawn cannot judge, and the user baseline's one
// boundary write (to this ARN) must not become a way to lift it. An
// administrator's own role that an administrator-run setup hands spawn with
// IAMRoleConfig.AdministratorRole is never given the boundary at all.
//
// The boundary's ARN, and the PassRole resources in its document, are in the
// caller's partition on the launch path (spawnInstanceBoundaryARN,
// spawnInstanceBoundaryDocumentIn). `spawn setup-account` and `spawn sweep
// setup` still work in the aws partition only (spore-host/spawn#1701).
//
// No policy variable appears in a Resource (PutRolePolicy/CreatePolicy reject
// them, #1069); the one variable, ${aws:PrincipalAccount}, is a Condition
// value, where it is accepted. Every Condition key belongs to its action's
// service or is a global key (iam:PassedToService on iam:PassRole;
// aws:ResourceAccount, valid on sts:AssumeRole).
//
// Versioning. The boundary's name is fixed (it is named literally in the
// documented user baseline's PermissionsBoundary condition and its Deny on
// boundary edits), so it cannot be versioned in the name as the spored
// policies are. It is versioned in place: CreatePolicyVersion with
// SetAsDefault, which the documented user baseline denies on this ARN, so only
// an admin running `spawn setup-account` changes it. IAM caps a policy at five
// versions; EnsureSpawnInstanceBoundary deletes the oldest non-default version
// before adding one.
//
// The schema is carried in the document, as the ceiling statement's Sid
// (boundarySchemaSidPrefix + "<n>" + ...), because that is the one place that
// is both rewritable and readable with what every spawn identity already
// holds: IAM fixes a policy's Description at create, and tags would need
// iam:ListPolicyTags, which the documented user baseline does not grant on
// this policy. From schema 3, EnsureSpawnInstanceBoundary will not replace a
// boundary whose document declares a newer schema than its own, as the spored
// grants refuse a newer schema (#1558): an older spawn's setup-account must
// not quietly restore an older ceiling. A deployed boundary is current when
// its default version's document is spawn's; when it is not, its declared
// schema says whether it is older (setup-account upgrades it) or newer (this
// spawn leaves it alone).
//
// History:
//
//  1. Allow "*", with an enumerated Deny of IAM administration. No schema
//     marker: a document that declares none is treated as older.
//  2. IAM is an allowlist: Allow NotAction "iam:*", plus IAM's reads and the
//     IAM calls spawn's roles make. The Denies of schema 1 are unchanged.
//     Never released: superseded by 3 in the same change.
//  3. Schema 2, plus a Deny of sts:AssumeRoot and the schema marker in the
//     ceiling's Sid. Released in v0.178.0.
//  4. Schema 3, with iam:PassRole moved out of the IAM allowlist into a
//     statement of its own, of spored-instance-role, spawn-instance-* and
//     spawnd-role to EC2 only, and a Deny of sts:AssumeRole into any role
//     (within the account too), sts:AssumeRoleWithWebIdentity,
//     sts:AssumeRoleWithSAML, sts:GetWebIdentityToken,
//     sts:GetDelegatedAccessToken, sts:GetFederationToken and
//     sts:GetSessionToken. The Denies of schema 3 are unchanged.

// spawnInstanceBoundaryName is the boundary policy's name at
// sporedPolicyPath. It is referenced literally in the documented user
// baseline, so it must not change and must not match the spored-* names the
// baseline lets a user create.
const spawnInstanceBoundaryName = "spawn-instance-boundary"

// spawnInstanceBoundarySchema is the version of spawnInstanceBoundaryDocument.
// Bump it whenever the document changes, together with the number in the
// ceiling statement's Sid (TestSpawnInstanceBoundaryDeclaresItsSchema), add a
// line to the History above, and update the golden in iam_boundary_test.go.
// It is also carried in the Description of a boundary this spawn creates, but
// IAM fixes a Description at create, so a boundary upgraded in place still
// shows the schema it was created at there: what a deployed boundary is, is
// read from its document (boundaryDocumentSchema), never from its
// Description.
const spawnInstanceBoundarySchema = 4

// SpawnInstanceBoundarySchema is the schema of the boundary this spawn
// writes, for messages that compare it with a deployed one (spawn doctor).
func SpawnInstanceBoundarySchema() int { return spawnInstanceBoundarySchema }

// boundarySchemaSidPrefix starts the Sid of the statement that declares the
// boundary document's schema: "BoundarySchema4Ceiling..." is schema 4.
const boundarySchemaSidPrefix = "BoundarySchema"

// boundarySchemaSid matches a Sid that declares a schema, and captures it.
var boundarySchemaSid = regexp.MustCompile("^" + boundarySchemaSidPrefix + `([1-9][0-9]{0,5})[A-Z]`)

// boundaryDocumentSchema is the schema a boundary document declares (the
// highest, if more than one statement declares one), as IAM stores it
// (URL-encoded) or as written. ok is false when it declares none: schema 1,
// or a document no spawn wrote.
func boundaryDocumentSchema(doc string) (schema int, ok bool) {
	if d, err := url.QueryUnescape(doc); err == nil {
		doc = d
	}
	var parsed struct {
		Statement json.RawMessage
	}
	if json.Unmarshal([]byte(doc), &parsed) != nil {
		return 0, false
	}
	var stmts []struct{ Sid string }
	if json.Unmarshal(parsed.Statement, &stmts) != nil {
		var one struct{ Sid string }
		if json.Unmarshal(parsed.Statement, &one) != nil {
			return 0, false
		}
		stmts = append(stmts, one)
	}
	for _, st := range stmts {
		m := boundarySchemaSid.FindStringSubmatch(st.Sid)
		if m == nil {
			continue
		}
		if n, err := strconv.Atoi(m[1]); err == nil && n > schema {
			schema, ok = n, true
		}
	}
	return schema, ok
}

// spawnInstanceBoundaryDescription is the policy's Description; it carries the
// schema the boundary was created at.
func spawnInstanceBoundaryDescription() string {
	return fmt.Sprintf("spawn: the permissions boundary (schema v%d) capping every role spawn creates. "+
		"Created and updated by `spawn setup-account`. Permanent: no cleanup or teardown deletes it (spawn#1664).",
		spawnInstanceBoundarySchema)
}

// spawnInstanceBoundaryARN is the boundary policy's ARN in account, in
// partition ("aws" when empty): the caller's, from its STS ARN
// (callerPartition), so that in aws-us-gov or aws-cn a launch reads, creates
// and sets the boundary that exists there (#1780).
func spawnInstanceBoundaryARN(partition, account string) string {
	return "arn:" + orAWSPartition(partition) + ":iam::" + account + ":policy" + sporedPolicyPath + spawnInstanceBoundaryName
}

// orAWSPartition is partition, or "aws" when it is empty.
func orAWSPartition(partition string) string {
	if partition == "" {
		return "aws"
	}
	return partition
}

// spawnInstanceBoundaryDocumentIn is the boundary's document in partition
// ("aws" when empty). In aws it is spawnInstanceBoundaryDocument, byte for
// byte. Elsewhere only the partition of the PassRole resources differs: an
// arn:aws: resource never matches a role in another partition, so a document
// naming arn:aws: there would let no capped role pass spawn's instance roles.
// The schema is the same in every partition: a partition is a binding, as an
// account is for the spored policies (bindPolicyAccount), not a change.
func spawnInstanceBoundaryDocumentIn(partition string) string {
	p := orAWSPartition(partition)
	if p == "aws" {
		return spawnInstanceBoundaryDocument
	}
	return strings.ReplaceAll(spawnInstanceBoundaryDocument, `"arn:aws:iam::`, `"arn:`+p+`:iam::`)
}

// spawnInstanceBoundaryDocument is the boundary's policy document in the aws
// partition (spawnInstanceBoundaryDocumentIn binds it to another). It takes no
// account: the Deny on cross-account assume compares aws:ResourceAccount to
// ${aws:PrincipalAccount} at evaluation time, and the roles PassRole reaches
// are named in any account, so the same document caps a role in any account.
const spawnInstanceBoundaryDocument = `{
  "Version": "2012-10-17",
  "Statement": [
    {
      "Sid": "BoundarySchema4CeilingEveryServiceButIAM",
      "Effect": "Allow",
      "NotAction": "iam:*",
      "Resource": "*"
    },
    {
      "Sid": "AllowIAMReadsAndTheCallsSpawnRolesMake",
      "Effect": "Allow",
      "Action": [
        "iam:Get*",
        "iam:List*",
        "iam:SimulatePrincipalPolicy",
        "iam:SimulateCustomPolicy",
        "iam:GenerateCredentialReport",
        "iam:GenerateServiceLastAccessedDetails",
        "iam:CreateServiceLinkedRole"
      ],
      "Resource": "*"
    },
    {
      "Sid": "AllowPassingOnlySpawnInstanceRolesToEC2",
      "Effect": "Allow",
      "Action": "iam:PassRole",
      "Resource": [
        "arn:aws:iam::*:role/spored-instance-role",
        "arn:aws:iam::*:role/spawn-instance-*",
        "arn:aws:iam::*:role/spawnd-role"
      ],
      "Condition": {
        "StringEquals": {
          "iam:PassedToService": "ec2.amazonaws.com"
        }
      }
    },
    {
      "Sid": "DenyIAMAdministration",
      "Effect": "Deny",
      "Action": [
        "iam:CreateUser",
        "iam:CreateRole",
        "iam:CreateGroup",
        "iam:CreatePolicy",
        "iam:CreatePolicyVersion",
        "iam:SetDefaultPolicyVersion",
        "iam:DeletePolicy",
        "iam:DeletePolicyVersion",
        "iam:PutUserPolicy",
        "iam:PutRolePolicy",
        "iam:PutGroupPolicy",
        "iam:DeleteUserPolicy",
        "iam:DeleteRolePolicy",
        "iam:DeleteGroupPolicy",
        "iam:AttachUserPolicy",
        "iam:AttachRolePolicy",
        "iam:AttachGroupPolicy",
        "iam:DetachUserPolicy",
        "iam:DetachRolePolicy",
        "iam:DetachGroupPolicy",
        "iam:CreateInstanceProfile",
        "iam:DeleteInstanceProfile",
        "iam:AddRoleToInstanceProfile",
        "iam:RemoveRoleFromInstanceProfile",
        "iam:UpdateRole",
        "iam:UpdateAssumeRolePolicy",
        "iam:UpdateRoleDescription",
        "iam:PutRolePermissionsBoundary",
        "iam:PutUserPermissionsBoundary",
        "iam:DeleteRolePermissionsBoundary",
        "iam:DeleteUserPermissionsBoundary",
        "iam:CreateAccessKey",
        "iam:UpdateAccessKey",
        "iam:CreateLoginProfile",
        "iam:UpdateLoginProfile",
        "iam:ChangePassword",
        "iam:CreateServiceSpecificCredential",
        "iam:CreateSAMLProvider",
        "iam:UpdateSAMLProvider",
        "iam:CreateOpenIDConnectProvider",
        "iam:UpdateOpenIDConnectProviderThumbprint",
        "iam:DeleteRolePermissionsBoundary",
        "iam:TagRole",
        "iam:UntagRole",
        "iam:TagUser",
        "iam:UntagUser",
        "iam:TagPolicy",
        "iam:UntagPolicy"
      ],
      "Resource": "*"
    },
    {
      "Sid": "DenyOrganizations",
      "Effect": "Deny",
      "Action": "organizations:*",
      "Resource": "*"
    },
    {
      "Sid": "DenyAccountManagement",
      "Effect": "Deny",
      "Action": "account:*",
      "Resource": "*"
    },
    {
      "Sid": "DenyCrossAccountAssumeRole",
      "Effect": "Deny",
      "Action": "sts:AssumeRole",
      "Resource": "*",
      "Condition": {
        "StringNotEquals": {
          "aws:ResourceAccount": "${aws:PrincipalAccount}"
        }
      }
    },
    {
      "Sid": "DenyAssumeRoot",
      "Effect": "Deny",
      "Action": "sts:AssumeRoot",
      "Resource": "*"
    },
    {
      "Sid": "DenyAssumingRolesAndMintingFederationTokens",
      "Effect": "Deny",
      "Action": [
        "sts:AssumeRole",
        "sts:AssumeRoleWithWebIdentity",
        "sts:AssumeRoleWithSAML",
        "sts:GetWebIdentityToken",
        "sts:GetDelegatedAccessToken",
        "sts:GetFederationToken",
        "sts:GetSessionToken"
      ],
      "Resource": "*"
    }
  ]
}`

// BoundaryMissingError is returned when the spawn-instance boundary does not
// exist in the account and the caller may not create it (the documented user
// baseline denies creating spore-host/* policies other than spored-*). It
// names the exact command an admin runs.
type BoundaryMissingError struct {
	Account string
	// Partition is the account's partition ("aws" when empty).
	Partition string
	Cause     error
}

func (e *BoundaryMissingError) Error() string {
	return fmt.Sprintf("the spawn permissions boundary %s does not exist in account %s and these credentials may not "+
		"create it (%v). spawn caps every role it creates with this boundary, so it must exist before a launch can "+
		"create or update an instance role. An administrator provisions it once per account with:\n\n"+
		"    spawn setup-account\n\n"+
		"run with credentials allowed to create IAM policies. Until then, launches that must create or update a role "+
		"are refused.", spawnInstanceBoundaryARN(e.Partition, e.Account), e.Account, e.Cause)
}

// ForeignBoundaryError refuses a role spawn found that already has a
// permissions boundary other than spawn's (#1780). spawn sets its boundary on
// a found role only when the role has none. It never replaces one: the
// boundary is whoever set it's ceiling for the role, spawn cannot tell
// whether it is tighter than its own, and setting spawn's boundary is the one
// boundary write the documented user baseline allows, so replacing another
// would let a user's launch lift an administrator's ceiling. The refusal comes
// before spawn writes anything to the role.
type ForeignBoundaryError struct {
	// Role is the role's name.
	Role string
	// Boundary is the ARN of the permissions boundary the role has.
	Boundary string
	// SpawnBoundary is the ARN of spawn's boundary in the role's account.
	SpawnBoundary string
}

func (e *ForeignBoundaryError) Error() string {
	return fmt.Sprintf("IAM role %s has the permissions boundary %s, not spawn's %s. spawn sets its boundary only on a "+
		"role that has none, and will not replace a permissions boundary it did not set: that boundary is the ceiling "+
		"someone chose for this role, and spawn cannot tell whether it is tighter than spawn's. Nothing was written to "+
		"the role. To launch with the role as it is, attach its instance profile with --instance-profile, which spawn "+
		"does not change. If spawn's ceiling is the one this role should have, an administrator can remove the role's "+
		"boundary (aws iam delete-role-permissions-boundary --role-name %s) or put spawn's in its place, and spawn will "+
		"then use the role", e.Role, e.Boundary, e.SpawnBoundary, e.Role)
}

// checkFoundRoleBoundary is what spawn may do about the permissions boundary
// current (its ARN, "" for none) of the role it found: put spawnBoundary on it
// when it has none (the documented retrofit), nothing when it has spawn's, and
// refuse with a ForeignBoundaryError when it has any other. Pure.
func checkFoundRoleBoundary(role, current, spawnBoundary string) (put bool, err error) {
	switch current {
	case "":
		return true, nil
	case spawnBoundary:
		return false, nil
	}
	return false, &ForeignBoundaryError{Role: role, Boundary: current, SpawnBoundary: spawnBoundary}
}

// roleBoundaryARN is the ARN of r's permissions boundary, "" when it has none.
func roleBoundaryARN(r *types.Role) string {
	if r == nil || r.PermissionsBoundary == nil {
		return ""
	}
	return aws.ToString(r.PermissionsBoundary.PermissionsBoundaryArn)
}

func (e *BoundaryMissingError) Unwrap() error { return e.Cause }

// boundaryLaunchAPI is the IAM slice the launch-time boundary check uses: read
// the boundary, create it if these are admin credentials, read a role and set
// its boundary. *iam.Client satisfies it.
type boundaryLaunchAPI interface {
	GetPolicy(ctx context.Context, in *iam.GetPolicyInput, optFns ...func(*iam.Options)) (*iam.GetPolicyOutput, error)
	CreatePolicy(ctx context.Context, in *iam.CreatePolicyInput, optFns ...func(*iam.Options)) (*iam.CreatePolicyOutput, error)
	GetRole(ctx context.Context, in *iam.GetRoleInput, optFns ...func(*iam.Options)) (*iam.GetRoleOutput, error)
	PutRolePermissionsBoundary(ctx context.Context, in *iam.PutRolePermissionsBoundaryInput, optFns ...func(*iam.Options)) (*iam.PutRolePermissionsBoundaryOutput, error)
}

// ensureBoundaryForLaunch makes sure the spawn-instance boundary exists in
// account, in partition, before a launch creates or updates any role. Released
// spawn cannot change the boundary's document, so this only creates it when it
// is missing: an admin's first launch provisions it (iam:CreatePolicy
// allowed), and a non-admin whose create is refused gets a
// BoundaryMissingError naming the admin command. An existing boundary is used
// as-is, stale or not: only `spawn setup-account` may upgrade it, and `spawn
// doctor` and `spawn launch --dry-run` report one whose document is not this
// spawn's (boundaryStatus).
func ensureBoundaryForLaunch(ctx context.Context, api boundaryLaunchAPI, partition, account string, warn func(string)) error {
	arn := spawnInstanceBoundaryARN(partition, account)
	_, err := api.GetPolicy(ctx, &iam.GetPolicyInput{PolicyArn: aws.String(arn)})
	switch {
	case err == nil:
		return nil
	case !isNoSuchEntity(err):
		return fmt.Errorf("look up the spawn permissions boundary %s: %w", arn, err)
	}
	// Missing: create the first version if these credentials may. An existing
	// boundary's tags are not converged here, only by `spawn setup-account`
	// (EnsureSpawnInstanceBoundary): the user baseline may not write to it.
	cerr := createBoundaryPolicy(ctx, api, partition)
	switch {
	case cerr == nil:
		return nil
	case isEntityAlreadyExists(cerr):
		// A concurrent launch or setup created it: use it.
		return nil
	case IsAccessDenied(cerr):
		return &BoundaryMissingError{Account: account, Partition: partition, Cause: cerr}
	default:
		return fmt.Errorf("create the spawn permissions boundary %s: %w", arn, cerr)
	}
}

// ensureRoleBoundary retrofits the spawn-instance boundary onto an existing
// role that has none, before any policy is written to it, so the role is never
// left with weaker containment while a launch updates it. It is a no-op when
// the role already carries the boundary, and refuses, with a
// ForeignBoundaryError and no write, a role that carries another
// (checkFoundRoleBoundary, #1780). Setting the boundary is the one boundary
// write the documented user baseline allows (to this ARN only).
func ensureRoleBoundary(ctx context.Context, api boundaryLaunchAPI, role, partition, account string) error {
	arn := spawnInstanceBoundaryARN(partition, account)
	out, err := api.GetRole(ctx, &iam.GetRoleInput{RoleName: aws.String(role)})
	if err != nil {
		return fmt.Errorf("read IAM role %s before setting its permissions boundary: %w", role, err)
	}
	var current string
	if out != nil {
		current = roleBoundaryARN(out.Role)
	}
	if put, err := checkFoundRoleBoundary(role, current, arn); err != nil || !put {
		return err
	}
	err = retryIAMWrite(func() error {
		_, e := api.PutRolePermissionsBoundary(ctx, &iam.PutRolePermissionsBoundaryInput{
			RoleName:            aws.String(role),
			PermissionsBoundary: aws.String(arn),
		})
		return e
	})
	if err != nil {
		return fmt.Errorf("set the permissions boundary on IAM role %s: %w", role, err)
	}
	return nil
}

// BoundaryAdminAPI is the IAM slice EnsureSpawnInstanceBoundary uses. It adds
// the version-management calls to boundaryLaunchAPI. *iam.Client satisfies it.
type BoundaryAdminAPI interface {
	GetPolicy(ctx context.Context, in *iam.GetPolicyInput, optFns ...func(*iam.Options)) (*iam.GetPolicyOutput, error)
	GetPolicyVersion(ctx context.Context, in *iam.GetPolicyVersionInput, optFns ...func(*iam.Options)) (*iam.GetPolicyVersionOutput, error)
	CreatePolicy(ctx context.Context, in *iam.CreatePolicyInput, optFns ...func(*iam.Options)) (*iam.CreatePolicyOutput, error)
	CreatePolicyVersion(ctx context.Context, in *iam.CreatePolicyVersionInput, optFns ...func(*iam.Options)) (*iam.CreatePolicyVersionOutput, error)
	ListPolicyVersions(ctx context.Context, in *iam.ListPolicyVersionsInput, optFns ...func(*iam.Options)) (*iam.ListPolicyVersionsOutput, error)
	DeletePolicyVersion(ctx context.Context, in *iam.DeletePolicyVersionInput, optFns ...func(*iam.Options)) (*iam.DeletePolicyVersionOutput, error)
}

// NewBoundaryAdminIAM is the IAM client EnsureSpawnInstanceBoundary uses, from
// cfg. It lets cmd/ provision the boundary without importing the IAM SDK.
func NewBoundaryAdminIAM(cfg aws.Config) BoundaryAdminAPI { return iam.NewFromConfig(cfg) }

// BoundaryOutcome is what EnsureSpawnInstanceBoundary found and did.
type BoundaryOutcome struct {
	ARN       string
	Created   bool // the policy did not exist and was created
	Updated   bool // a new default version was written (the document had drifted)
	Pruned    int  // older versions deleted to stay under IAM's five-version cap
	Unchanged bool // the deployed document already matched this spawn's
	Tagged    bool // the existing boundary was given the spore.host tags it lacked (#1652)
	// Newer: the deployed document declares a schema newer than this spawn's
	// (DeployedSchema), so it was left as it is rather than replaced with an
	// older ceiling.
	Newer          bool
	DeployedSchema int // the schema the deployed document declares; 0 when it declares none
}

// boundaryTags are the spawn-instance boundary's tags: the spore.host set with
// spore-host:permanent=true (#1652). The boundary is permanent account setup,
// one of the two spawn resources kept on purpose with the user lifecycle
// policy, by owner decision (spore-host/spore-host#752); teardown
// keys on that marker and leaves it. It is not spore-host:role=service, which
// marks spore.host's own live service (pkg/servicetags).
func boundaryTags() map[string]string {
	return sporetags.Permanent("")
}

// boundaryCreateAPI is the IAM call createBoundaryPolicy makes.
type boundaryCreateAPI interface {
	CreatePolicy(ctx context.Context, in *iam.CreatePolicyInput, optFns ...func(*iam.Options)) (*iam.CreatePolicyOutput, error)
}

// createBoundaryPolicy creates the first version of the spawn-instance
// boundary, with its document in partition, tagged (boundaryTags), or untagged
// when the tags alone are denied (createPolicyTagged).
func createBoundaryPolicy(ctx context.Context, api boundaryCreateAPI, partition string) error {
	return createPolicyTagged(ctx, func(in *iam.CreatePolicyInput) error {
		return retryIAMWrite(func() error {
			_, e := api.CreatePolicy(ctx, in)
			return e
		})
	}, &iam.CreatePolicyInput{
		PolicyName:     aws.String(spawnInstanceBoundaryName),
		Path:           aws.String(sporedPolicyPath),
		PolicyDocument: aws.String(spawnInstanceBoundaryDocumentIn(partition)),
		Description:    aws.String(spawnInstanceBoundaryDescription()),
		Tags:           iamtags.FromMap(boundaryTags()),
	})
}

// convergeBoundaryTags adds to the existing boundary the boundaryTags it
// lacks, and reports whether it wrote any. A failure is warned about, not
// returned.
func convergeBoundaryTags(ctx context.Context, api any, arn string, existing []types.Tag, warn func(string)) bool {
	add := sporetags.Converge(iamtags.ToMap(existing), boundaryTags())
	t, ok := api.(policyTagger)
	if len(add) == 0 || !ok {
		return false
	}
	if _, err := t.TagPolicy(ctx, &iam.TagPolicyInput{PolicyArn: aws.String(arn), Tags: iamtags.FromMap(add)}); err != nil {
		warn(fmt.Sprintf("could not tag the spawn permissions boundary %s with the spore-host:* tags (iam:TagPolicy: %v); "+
			"it caps roles as before, but leave-no-trace cleanup cannot tell it is permanent account setup to keep (#1652)", arn, err))
		return false
	}
	return true
}

// EnsureSpawnInstanceBoundary creates the spawn-instance boundary in account,
// or converges an existing one to this spawn's document. It is the admin
// provisioning path (`spawn setup-account`); it needs iam:CreatePolicy /
// iam:CreatePolicyVersion / iam:SetDefaultPolicyVersion on the boundary ARN,
// which the documented user baseline denies on purpose.
//
// A new version is written only when the deployed default document differs
// from this spawn's and does not declare a newer schema: a newer one is left
// as it is (Newer), so an older spawn's setup-account cannot replace a newer
// ceiling with its own. IAM caps a policy at five versions, so before adding
// one the oldest non-default version is deleted (SetAsDefault keeps the new one
// as the default). SetAsDefault is set on CreatePolicyVersion, so no separate
// SetDefaultPolicyVersion call is made.
//
// It works in the aws partition, as everything else `spawn setup-account`
// provisions does (the user lifecycle policy's ARN, the lease's region):
// moving setup-account to the caller's partition is spore-host/spawn#1701.
// ensureSpawnInstanceBoundary is the same in any partition.
func EnsureSpawnInstanceBoundary(ctx context.Context, api BoundaryAdminAPI, account string, warn func(string)) (BoundaryOutcome, error) {
	return ensureSpawnInstanceBoundary(ctx, api, "aws", account, warn)
}

// ensureSpawnInstanceBoundary is EnsureSpawnInstanceBoundary in partition: the
// ARN, and the document it creates and compares with, are partition's.
func ensureSpawnInstanceBoundary(ctx context.Context, api BoundaryAdminAPI, partition, account string, warn func(string)) (BoundaryOutcome, error) {
	arn := spawnInstanceBoundaryARN(partition, account)
	doc := spawnInstanceBoundaryDocumentIn(partition)
	out := BoundaryOutcome{ARN: arn}

	cur, err := api.GetPolicy(ctx, &iam.GetPolicyInput{PolicyArn: aws.String(arn)})
	switch {
	case err == nil:
	case isNoSuchEntity(err):
		cerr := createBoundaryPolicy(ctx, api, partition)
		if cerr != nil && !isEntityAlreadyExists(cerr) {
			return out, fmt.Errorf("create the spawn permissions boundary %s: %w", arn, cerr)
		}
		if cerr == nil {
			out.Created = true
			return out, nil
		}
		// EntityAlreadyExists: a concurrent run created it; fall through to the
		// converge path by re-reading.
		if cur, err = api.GetPolicy(ctx, &iam.GetPolicyInput{PolicyArn: aws.String(arn)}); err != nil {
			return out, fmt.Errorf("read the spawn permissions boundary %s after a create race: %w", arn, err)
		}
	default:
		return out, fmt.Errorf("look up the spawn permissions boundary %s: %w", arn, err)
	}

	// It exists. An older spawn created it untagged: add the spore.host tags
	// it lacks, keeping any it has (#1652). Best-effort, like every tag
	// converge: the boundary caps roles whether or not it is tagged.
	if cur != nil && cur.Policy != nil {
		out.Tagged = convergeBoundaryTags(ctx, api, arn, cur.Policy.Tags, warn)
	}

	// Compare the default version's document.
	defaultVersion := "v1"
	if cur != nil && cur.Policy != nil && cur.Policy.DefaultVersionId != nil {
		defaultVersion = aws.ToString(cur.Policy.DefaultVersionId)
	}
	gv, err := api.GetPolicyVersion(ctx, &iam.GetPolicyVersionInput{PolicyArn: aws.String(arn), VersionId: aws.String(defaultVersion)})
	if err != nil {
		return out, fmt.Errorf("read the current version of the spawn permissions boundary %s: %w", arn, err)
	}
	deployed := ""
	if gv.PolicyVersion != nil {
		deployed = aws.ToString(gv.PolicyVersion.Document)
	}
	out.DeployedSchema, _ = boundaryDocumentSchema(deployed)
	if samePolicyDocument(deployed, doc) {
		out.Unchanged = true
		return out, nil
	}
	if out.DeployedSchema > spawnInstanceBoundarySchema {
		out.Newer = true
		warn(fmt.Sprintf("the spawn permissions boundary %s is schema v%d, written by a newer spawn; this spawn writes v%d "+
			"and will not replace it with an older ceiling. It is left as it is: run `spawn setup-account` from the newer "+
			"spawn to manage it", arn, out.DeployedSchema, spawnInstanceBoundarySchema))
		return out, nil
	}

	// The document drifted: write a new default version, pruning to stay under
	// the five-version cap first.
	pruned, err := pruneBoundaryVersions(ctx, api, arn, warn)
	if err != nil {
		return out, err
	}
	out.Pruned = pruned
	err = retryIAMWrite(func() error {
		_, e := api.CreatePolicyVersion(ctx, &iam.CreatePolicyVersionInput{
			PolicyArn:      aws.String(arn),
			PolicyDocument: aws.String(doc),
			SetAsDefault:   true,
		})
		return e
	})
	if err != nil {
		return out, fmt.Errorf("write a new version of the spawn permissions boundary %s: %w", arn, err)
	}
	out.Updated = true
	return out, nil
}

// boundaryVersionCap is IAM's limit on versions of one managed policy.
const boundaryVersionCap = 5

// pruneBoundaryVersions deletes the oldest non-default versions of the boundary
// so that a CreatePolicyVersion will not exceed IAM's five-version cap. It
// leaves room for one new version (deletes down to boundaryVersionCap-1), and
// never deletes the default version.
func pruneBoundaryVersions(ctx context.Context, api BoundaryAdminAPI, arn string, warn func(string)) (int, error) {
	return prunePolicyVersions(ctx, api, arn, "the spawn permissions boundary", warn)
}

// policyVersionAPI is the IAM slice prunePolicyVersions uses.
type policyVersionAPI interface {
	ListPolicyVersions(ctx context.Context, in *iam.ListPolicyVersionsInput, optFns ...func(*iam.Options)) (*iam.ListPolicyVersionsOutput, error)
	DeletePolicyVersion(ctx context.Context, in *iam.DeletePolicyVersionInput, optFns ...func(*iam.Options)) (*iam.DeletePolicyVersionOutput, error)
}

// prunePolicyVersions is pruneBoundaryVersions for any managed policy at arn;
// what names it in errors and warnings.
func prunePolicyVersions(ctx context.Context, api policyVersionAPI, arn, what string, warn func(string)) (int, error) {
	lv, err := api.ListPolicyVersions(ctx, &iam.ListPolicyVersionsInput{PolicyArn: aws.String(arn)})
	if err != nil {
		return 0, fmt.Errorf("list the versions of %s %s: %w", what, arn, err)
	}
	var nonDefault []types.PolicyVersion
	for _, v := range lv.Versions {
		if !v.IsDefaultVersion {
			nonDefault = append(nonDefault, v)
		}
	}
	// Oldest first: version ids are "v<n>", ascending with age reversed, so
	// sort by the numeric suffix ascending.
	sort.Slice(nonDefault, func(i, j int) bool {
		return policyVersionNum(aws.ToString(nonDefault[i].VersionId)) < policyVersionNum(aws.ToString(nonDefault[j].VersionId))
	})
	pruned := 0
	for len(lv.Versions)-pruned >= boundaryVersionCap && pruned < len(nonDefault) {
		id := aws.ToString(nonDefault[pruned].VersionId)
		derr := retryIAMWrite(func() error {
			_, e := api.DeletePolicyVersion(ctx, &iam.DeletePolicyVersionInput{PolicyArn: aws.String(arn), VersionId: aws.String(id)})
			return e
		})
		if derr != nil {
			return pruned, fmt.Errorf("delete the superseded version %s of %s %s: %w", id, what, arn, derr)
		}
		warn(fmt.Sprintf("deleted the superseded version %s of %s to stay under IAM's %d-version limit", id, what, boundaryVersionCap))
		pruned++
	}
	return pruned, nil
}

// policyVersionNum is the numeric part of an IAM policy version id ("v7" -> 7).
func policyVersionNum(id string) int {
	n, err := strconv.Atoi(strings.TrimPrefix(id, "v"))
	if err != nil {
		return 0
	}
	return n
}
