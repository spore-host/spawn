package aws

import (
	"context"
	"fmt"
	"strings"
	"sync"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/aws/arn"
	"github.com/aws/aws-sdk-go-v2/service/iam"
	iamtypes "github.com/aws/aws-sdk-go-v2/service/iam/types"
	"github.com/spore-host/libs/lifecycle"

	"github.com/spore-host/spawn/pkg/lifecyclemark"
)

// What `spawn setup-account` provisions, as `spawn doctor` and `spawn launch
// --dry-run` read it (#1699): the permissions boundary every role spawn
// creates is capped with, and the user lifecycle policy that lets a launch
// mark the account's lifecycle lease. Read-only.

// BoundaryStatus is the spawn-instance permissions boundary as the account
// has it.
type BoundaryStatus struct {
	ARN    string
	Exists bool
	// Matches says whether the boundary's default version's document is this
	// spawn's (the comparison EnsureSpawnInstanceBoundary makes before it
	// writes a new version); nil when the document could not be read, and
	// Unread says why. A Description cannot say: IAM fixes it at create.
	Matches *bool
	Unread  string
	// Schema is the schema the default version's document declares
	// (boundaryDocumentSchema); 0 when it declares none (schema 1, or a
	// document no spawn wrote) or could not be read.
	Schema int
	// Partition is the caller's partition. The ARN is the launch's own
	// (spawnInstanceBoundaryARN), built in this partition as the launch builds
	// it (#1780), so the two never diverge. Outside the aws partition the
	// launch's other IAM ARNs are not yet (spore-host/spawn#1701), so
	// launches there are not supported yet, and readiness warns.
	Partition string
}

// ForeignPartitionIssue is the issue that tracks launches outside the aws
// partition: spawn builds its IAM ARNs there (#1701).
const ForeignPartitionIssue = "spore-host/spawn#1701"

// Current reports whether the deployed boundary is known to be this
// spawn's.
func (s BoundaryStatus) Current() bool { return s.Exists && s.Matches != nil && *s.Matches }

// Newer reports whether the deployed boundary is not this spawn's and
// declares a newer schema: a newer spawn wrote it, and this spawn's
// `spawn setup-account` leaves it as it is (EnsureSpawnInstanceBoundary).
func (s BoundaryStatus) Newer() bool {
	return s.Exists && s.Matches != nil && !*s.Matches && s.Schema > spawnInstanceBoundarySchema
}

// accountSetupIAM is the IAM the account-setup reads make.
type accountSetupIAM interface {
	GetPolicy(ctx context.Context, in *iam.GetPolicyInput, optFns ...func(*iam.Options)) (*iam.GetPolicyOutput, error)
	GetPolicyVersion(ctx context.Context, in *iam.GetPolicyVersionInput, optFns ...func(*iam.Options)) (*iam.GetPolicyVersionOutput, error)
	SimulatePrincipalPolicy(ctx context.Context, in *iam.SimulatePrincipalPolicyInput, optFns ...func(*iam.Options)) (*iam.SimulatePrincipalPolicyOutput, error)
	GetRole(ctx context.Context, in *iam.GetRoleInput, optFns ...func(*iam.Options)) (*iam.GetRoleOutput, error)
	ListAttachedRolePolicies(ctx context.Context, in *iam.ListAttachedRolePoliciesInput, optFns ...func(*iam.Options)) (*iam.ListAttachedRolePoliciesOutput, error)
	ListAttachedUserPolicies(ctx context.Context, in *iam.ListAttachedUserPoliciesInput, optFns ...func(*iam.Options)) (*iam.ListAttachedUserPoliciesOutput, error)
	ListGroupsForUser(ctx context.Context, in *iam.ListGroupsForUserInput, optFns ...func(*iam.Options)) (*iam.ListGroupsForUserOutput, error)
	ListAttachedGroupPolicies(ctx context.Context, in *iam.ListAttachedGroupPoliciesInput, optFns ...func(*iam.Options)) (*iam.ListAttachedGroupPoliciesOutput, error)
}

// PermissionsBoundaryStatus reads the account's spawn-instance boundary
// (iam:GetPolicy, and iam:GetPolicyVersion for its document). A boundary
// that does not exist is a status, not an error:
// without it a launch that creates or updates a role is refused unless the
// caller may create IAM policies (an administrator's first launch creates
// it). The error is a read that failed.
func (c *Client) PermissionsBoundaryStatus(ctx context.Context) (BoundaryStatus, error) {
	acct, principal, err := c.GetCallerIdentityInfo(ctx)
	if err != nil {
		return BoundaryStatus{}, fmt.Errorf("resolve the account: %w", err)
	}
	return boundaryStatus(ctx, iam.NewFromConfig(c.cfg), callerPartition(principal), acct)
}

// callerPartition is the partition an STS caller ARN is in ("aws-us-gov" in
// arn:aws-us-gov:sts::…), so the ARNs these reads build are the caller's
// partition's (#1699 third review); "aws" when the ARN names none.
func callerPartition(callerARN string) string {
	if a, err := arn.Parse(callerARN); err == nil && a.Partition != "" {
		return a.Partition
	}
	return "aws"
}

// boundaryStatus reads the boundary at the ARN the launch reads and creates
// (ensureBoundaryForLaunch), through the same function and in the same
// partition, so readiness and the launch cannot read two different policies
// (#1699 final review), and compares it with the document the launch would
// create there.
func boundaryStatus(ctx context.Context, api accountSetupIAM, partition, account string) (BoundaryStatus, error) {
	partition = orAWSPartition(partition)
	s := BoundaryStatus{ARN: spawnInstanceBoundaryARN(partition, account), Partition: partition}
	out, err := api.GetPolicy(ctx, &iam.GetPolicyInput{PolicyArn: aws.String(s.ARN)})
	switch {
	case isNoSuchEntity(err):
		return s, nil
	case err != nil:
		return s, fmt.Errorf("iam:GetPolicy %s: %w", s.ARN, err)
	}
	s.Exists = true
	version := "v1"
	if out.Policy != nil && out.Policy.DefaultVersionId != nil {
		version = aws.ToString(out.Policy.DefaultVersionId)
	}
	gv, err := api.GetPolicyVersion(ctx, &iam.GetPolicyVersionInput{PolicyArn: aws.String(s.ARN), VersionId: aws.String(version)})
	switch {
	case err != nil:
		s.Unread = fmt.Sprintf("its document could not be read (iam:GetPolicyVersion: %v)", err)
		return s, nil
	case gv == nil || gv.PolicyVersion == nil:
		s.Unread = fmt.Sprintf("iam:GetPolicyVersion returned no version %s of it", version)
		return s, nil
	}
	matches := samePolicyDocument(aws.ToString(gv.PolicyVersion.Document), spawnInstanceBoundaryDocumentIn(partition))
	s.Matches = &matches
	s.Schema, _ = boundaryDocumentSchema(aws.ToString(gv.PolicyVersion.Document))
	return s, nil
}

// BoundaryCreatable reports whether these credentials may create the
// spawn-instance boundary, as a launch that finds it missing would
// (iam:SimulatePrincipalPolicy of iam:CreatePolicy on its ARN, for the
// caller's role or user): nil when spawn cannot tell (the simulation is
// refused, or the caller is neither), and why. The simulation is IAM's
// policy evaluation without SCPs, so it decides only whether a missing
// boundary blocks a launch or warns.
func (c *Client) BoundaryCreatable(ctx context.Context) (*bool, string) {
	acct, principal, err := c.GetCallerIdentityInfo(ctx)
	if err != nil {
		return nil, fmt.Sprintf("the caller could not be resolved (%v)", err)
	}
	return boundaryCreatable(ctx, iam.NewFromConfig(c.cfg), acct, principal)
}

func boundaryCreatable(ctx context.Context, api accountSetupIAM, account, principalARN string) (*bool, string) {
	if isRootCaller(principalARN) {
		// The account's root user may do anything IAM allows, and IAM's
		// simulator cannot simulate it (#1699 final review).
		allowed := true
		return &allowed, ""
	}
	// The ARN the launch creates it at (createBoundaryPolicy), in the
	// caller's partition.
	partition := callerPartition(principalARN)
	return simulateAllowed(ctx, api, partition, account, principalARN, []string{"iam:CreatePolicy"},
		spawnInstanceBoundaryARN(partition, account))
}

// isRootCaller reports whether an STS caller ARN is the account's root user
// (arn:<p>:iam::<acct>:root).
func isRootCaller(principalARN string) bool { return strings.HasSuffix(principalARN, ":root") }

// simulateAllowed reports whether the caller principalARN may make every one
// of actions on resource (iam:SimulatePrincipalPolicy against its
// principalSourceARN): nil when spawn cannot tell, and why. IAM's policy
// evaluation without SCPs, read by simulationVerdict. A simulator error is
// unknown.
func simulateAllowed(ctx context.Context, api accountSetupIAM, partition, account, principalARN string, actions []string, resource string) (*bool, string) {
	source, sourceErr := principalSourceARN(ctx, api, partition, account, principalARN)
	if source == "" {
		return nil, fmt.Sprintf("the caller %s is neither an IAM role nor an IAM user", principalARN)
	}
	out, err := api.SimulatePrincipalPolicy(ctx, &iam.SimulatePrincipalPolicyInput{
		PolicySourceArn: aws.String(source),
		ActionNames:     actions,
		ResourceArns:    []string{resource},
	})
	switch {
	case err != nil && sourceErr != nil:
		return nil, fmt.Sprintf("iam:SimulatePrincipalPolicy for %s: %v (its path could not be read: %v)", source, err, sourceErr)
	case err != nil:
		return nil, fmt.Sprintf("iam:SimulatePrincipalPolicy for %s: %v", source, err)
	case len(out.EvaluationResults) == 0:
		return nil, "iam:SimulatePrincipalPolicy returned no result"
	}
	return simulationVerdict(out.EvaluationResults)
}

// simulationVerdict is simulateAllowed's reading of a simulation's results,
// one per action, every one of which the caller needs (#1699 final review):
//
//   - a result with MissingContextValues is unknown, whatever its decision,
//     explicitDeny included: spawn passes no request context, so a
//     condition (MFA, a source IP, a request or principal tag) was not
//     evaluated. Checked first.
//   - explicitDeny, or implicitDeny (nothing grants it), with no missing
//     context, is a certain false;
//   - allowed is true.
//
// Any action certainly denied makes the whole false; else any unknown makes
// it unknown; else true. Pure.
func simulationVerdict(results []iamtypes.EvaluationResult) (*bool, string) {
	if len(results) == 0 {
		return nil, "iam:SimulatePrincipalPolicy returned no result"
	}
	var unknown []string
	for _, r := range results {
		action := aws.ToString(r.EvalActionName)
		switch {
		case len(r.MissingContextValues) > 0:
			unknown = append(unknown, fmt.Sprintf("%s is %s, but depends on %s, which the simulation was not given", action,
				r.EvalDecision, strings.Join(r.MissingContextValues, ", ")))
		case r.EvalDecision == iamtypes.PolicyEvaluationDecisionTypeExplicitDeny,
			r.EvalDecision == iamtypes.PolicyEvaluationDecisionTypeImplicitDeny:
			denied := false
			return &denied, ""
		case r.EvalDecision != iamtypes.PolicyEvaluationDecisionTypeAllowed:
			unknown = append(unknown, fmt.Sprintf("%s came back %q", action, r.EvalDecision))
		}
	}
	if len(unknown) > 0 {
		return nil, "IAM's policy simulator cannot say: " + strings.Join(unknown, "; ")
	}
	allowed := true
	return &allowed, ""
}

// roleARNs caches each role's ARN, path included, by partition, account and
// name, for the life of the process: a role's path cannot change.
var roleARNs sync.Map

// principalSourceARN is the IAM ARN, in partition, a simulation of the STS
// caller principalARN runs against: its user (whose ARN carries its path),
// or its role, with the role's path read with iam:GetRole and cached, since
// the session ARN carries only the role's name and IAM rejects a simulation
// of a role ARN without its path (every IAM Identity Center role is under
// /aws-reserved/sso.amazonaws.com/; #1699 final review). When GetRole fails,
// the role's ARN without a path, which is right for a role with none, and
// the error. "" for anything else.
func principalSourceARN(ctx context.Context, api accountSetupIAM, partition, account, principalARN string) (string, error) {
	switch kind, name := callerPrincipal(principalARN); kind {
	case "role":
		key := partition + "|" + account + "|" + name
		if v, ok := roleARNs.Load(key); ok {
			return v.(string), nil
		}
		out, err := api.GetRole(ctx, &iam.GetRoleInput{RoleName: aws.String(name)})
		if err != nil || out.Role == nil || aws.ToString(out.Role.Arn) == "" {
			if err == nil {
				err = fmt.Errorf("iam:GetRole returned no ARN for %s", name)
			}
			return "arn:" + partition + ":iam::" + account + ":role/" + name, fmt.Errorf("iam:GetRole %s: %w", name, err)
		}
		roleARN := aws.ToString(out.Role.Arn)
		roleARNs.Store(key, roleARN)
		return roleARN, nil
	case "user":
		_, res, _ := strings.Cut(principalARN, ":user/")
		return "arn:" + partition + ":iam::" + account + ":user/" + res, nil
	}
	return "", nil
}

// LifecyclePolicyStatus is the user lifecycle policy as the account has it,
// and whether it reaches the caller.
type LifecyclePolicyStatus struct {
	// Account is the caller's account.
	Account string
	ARN     string
	Exists  bool
	// Principal is the caller's IAM role or user, as attachment is judged.
	Principal string
	// Attached says whether the policy is attached to the caller's role, or
	// to the caller's user or one of its groups; nil when spawn could not
	// tell, and Unknown says why.
	Attached *bool
	Unknown  string
	// CanMark says whether the caller's policies allow every action a
	// launch's lease mark makes on the lifecycle table
	// (iam:SimulatePrincipalPolicy of lifecyclemark.RequiredActions), however
	// they are granted: this policy, AdministratorAccess, an inline policy
	// or a permission set (#1699 final review). nil when spawn could not
	// tell, and MarkUnknown says why.
	CanMark     *bool
	MarkUnknown string
	// Partition is the caller's partition. Outside aws nothing is read: the
	// policy's ARN is setup-account's, in the aws partition only
	// (ForeignPartitionIssue), and spawn does not mix partitions.
	Partition string
}

// UserLifecyclePolicyStatus reads the account's user lifecycle policy
// (spore-host/spawn-user-lifecycle, which `spawn setup-account` creates) and
// whether it is attached to the caller's role, or to the caller's user or one
// of its groups (iam:GetPolicy, iam:ListAttachedRolePolicies, or
// iam:ListAttachedUserPolicies, iam:ListGroupsForUser and
// iam:ListAttachedGroupPolicies). An attachment it cannot read is unknown.
func (c *Client) UserLifecyclePolicyStatus(ctx context.Context) (LifecyclePolicyStatus, error) {
	acct, principal, err := c.GetCallerIdentityInfo(ctx)
	if err != nil {
		return LifecyclePolicyStatus{}, fmt.Errorf("resolve the caller: %w", err)
	}
	return lifecyclePolicyStatus(ctx, iam.NewFromConfig(c.cfg), c.cfg.Region, acct, principal)
}

func lifecyclePolicyStatus(ctx context.Context, api accountSetupIAM, region, account, principalARN string) (LifecyclePolicyStatus, error) {
	partition := callerPartition(principalARN)
	// The ARN `spawn setup-account` creates it at, through the same function.
	s := LifecyclePolicyStatus{Account: account, ARN: SpawnUserLifecyclePolicyARN(account), Partition: partition}
	if partition != "aws" {
		return s, nil
	}
	_, err := api.GetPolicy(ctx, &iam.GetPolicyInput{PolicyArn: aws.String(s.ARN)})
	switch {
	case isNoSuchEntity(err):
		s.CanMark, s.MarkUnknown = canMarkLease(ctx, api, partition, region, account, principalARN)
		return s, nil
	case err != nil:
		return s, fmt.Errorf("iam:GetPolicy %s: %w", s.ARN, err)
	}
	s.Exists = true
	s.CanMark, s.MarkUnknown = canMarkLease(ctx, api, partition, region, account, principalARN)
	kind, name := callerPrincipal(principalARN)
	s.Principal = strings.TrimSpace(kind + " " + name)
	var attached bool
	switch kind {
	case "role":
		attached, err = roleHasPolicy(ctx, api, name, s.ARN)
	case "user":
		attached, err = userHasPolicy(ctx, api, name, s.ARN)
	default:
		s.Unknown = fmt.Sprintf("the caller %s is neither an IAM role nor an IAM user", principalARN)
		return s, nil
	}
	if err != nil {
		s.Unknown = fmt.Sprintf("its attachments to %s could not be read (%v)", s.Principal, err)
		return s, nil
	}
	s.Attached = &attached
	return s, nil
}

// canMarkLease is whether the caller may make every action a lease mark
// makes on region's lifecycle table: true for the root user; else IAM's
// simulator.
func canMarkLease(ctx context.Context, api accountSetupIAM, partition, region, account, principalARN string) (*bool, string) {
	if isRootCaller(principalARN) {
		allowed := true
		return &allowed, ""
	}
	if region == "" {
		region = "us-east-1"
	}
	table := "arn:" + partition + ":dynamodb:" + region + ":" + account + ":table/" + lifecycle.TableName
	return simulateAllowed(ctx, api, partition, account, principalARN, lifecyclemark.RequiredActions, table)
}

// callerPrincipal is the IAM role or user an STS caller ARN names:
// arn:<p>:sts::<acct>:assumed-role/<role>/<session> is role <role>, and
// arn:<p>:iam::<acct>:user/<path>/<name> is user <name>. Anything else
// (root, a federated user) is "".
func callerPrincipal(arn string) (kind, name string) {
	_, res, ok := strings.Cut(arn, ":assumed-role/")
	if ok {
		role, _, _ := strings.Cut(res, "/")
		return "role", role
	}
	if _, res, ok := strings.Cut(arn, ":user/"); ok {
		parts := strings.Split(res, "/")
		return "user", parts[len(parts)-1]
	}
	return "", ""
}

func roleHasPolicy(ctx context.Context, api accountSetupIAM, role, policyARN string) (bool, error) {
	p := iam.NewListAttachedRolePoliciesPaginator(api, &iam.ListAttachedRolePoliciesInput{RoleName: aws.String(role)})
	for p.HasMorePages() {
		page, err := p.NextPage(ctx)
		if err != nil {
			return false, fmt.Errorf("iam:ListAttachedRolePolicies: %w", err)
		}
		for _, ap := range page.AttachedPolicies {
			if aws.ToString(ap.PolicyArn) == policyARN {
				return true, nil
			}
		}
	}
	return false, nil
}

func userHasPolicy(ctx context.Context, api accountSetupIAM, user, policyARN string) (bool, error) {
	up := iam.NewListAttachedUserPoliciesPaginator(api, &iam.ListAttachedUserPoliciesInput{UserName: aws.String(user)})
	for up.HasMorePages() {
		page, err := up.NextPage(ctx)
		if err != nil {
			return false, fmt.Errorf("iam:ListAttachedUserPolicies: %w", err)
		}
		for _, ap := range page.AttachedPolicies {
			if aws.ToString(ap.PolicyArn) == policyARN {
				return true, nil
			}
		}
	}
	gp := iam.NewListGroupsForUserPaginator(api, &iam.ListGroupsForUserInput{UserName: aws.String(user)})
	for gp.HasMorePages() {
		page, err := gp.NextPage(ctx)
		if err != nil {
			return false, fmt.Errorf("iam:ListGroupsForUser: %w", err)
		}
		for _, g := range page.Groups {
			ap := iam.NewListAttachedGroupPoliciesPaginator(api, &iam.ListAttachedGroupPoliciesInput{GroupName: g.GroupName})
			for ap.HasMorePages() {
				gpage, err := ap.NextPage(ctx)
				if err != nil {
					return false, fmt.Errorf("iam:ListAttachedGroupPolicies: %w", err)
				}
				for _, a := range gpage.AttachedPolicies {
					if aws.ToString(a.PolicyArn) == policyARN {
						return true, nil
					}
				}
			}
		}
	}
	return false, nil
}
