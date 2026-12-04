package aws

import (
	"context"
	"fmt"
	"regexp"
	"strconv"
	"strings"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/iam"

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
	// Schema is the deployed boundary's schema, read from its Description;
	// 0 when it names none (written before the schema was recorded).
	Schema int
	// Want is this spawn's schema.
	Want int
}

// Current reports whether the deployed boundary is this spawn's, or newer.
func (s BoundaryStatus) Current() bool { return s.Exists && s.Schema >= s.Want }

// boundarySchemaRE reads the schema spawnInstanceBoundaryDescription writes.
var boundarySchemaRE = regexp.MustCompile(`\(schema v(\d+)\)`)

// accountSetupIAM is the IAM the account-setup reads make.
type accountSetupIAM interface {
	GetPolicy(ctx context.Context, in *iam.GetPolicyInput, optFns ...func(*iam.Options)) (*iam.GetPolicyOutput, error)
	ListAttachedRolePolicies(ctx context.Context, in *iam.ListAttachedRolePoliciesInput, optFns ...func(*iam.Options)) (*iam.ListAttachedRolePoliciesOutput, error)
	ListAttachedUserPolicies(ctx context.Context, in *iam.ListAttachedUserPoliciesInput, optFns ...func(*iam.Options)) (*iam.ListAttachedUserPoliciesOutput, error)
	ListGroupsForUser(ctx context.Context, in *iam.ListGroupsForUserInput, optFns ...func(*iam.Options)) (*iam.ListGroupsForUserOutput, error)
	ListAttachedGroupPolicies(ctx context.Context, in *iam.ListAttachedGroupPoliciesInput, optFns ...func(*iam.Options)) (*iam.ListAttachedGroupPoliciesOutput, error)
}

// PermissionsBoundaryStatus reads the account's spawn-instance boundary
// (iam:GetPolicy). A boundary that does not exist is a status, not an error:
// without it a launch that creates or updates a role is refused unless the
// caller may create IAM policies (an administrator's first launch creates
// it). The error is a read that failed.
func (c *Client) PermissionsBoundaryStatus(ctx context.Context) (BoundaryStatus, error) {
	acct, err := c.GetAccountID(ctx)
	if err != nil {
		return BoundaryStatus{Want: spawnInstanceBoundarySchema}, fmt.Errorf("resolve the account: %w", err)
	}
	return boundaryStatus(ctx, iam.NewFromConfig(c.cfg), acct)
}

func boundaryStatus(ctx context.Context, api accountSetupIAM, account string) (BoundaryStatus, error) {
	s := BoundaryStatus{ARN: spawnInstanceBoundaryARN(account), Want: spawnInstanceBoundarySchema}
	out, err := api.GetPolicy(ctx, &iam.GetPolicyInput{PolicyArn: aws.String(s.ARN)})
	switch {
	case isNoSuchEntity(err):
		return s, nil
	case err != nil:
		return s, fmt.Errorf("iam:GetPolicy %s: %w", s.ARN, err)
	}
	s.Exists = true
	if out.Policy != nil {
		if m := boundarySchemaRE.FindStringSubmatch(aws.ToString(out.Policy.Description)); m != nil {
			s.Schema, _ = strconv.Atoi(m[1])
		}
	}
	return s, nil
}

// LifecyclePolicyStatus is the user lifecycle policy as the account has it,
// and whether it reaches the caller.
type LifecyclePolicyStatus struct {
	ARN    string
	Exists bool
	// Principal is the caller's IAM role or user, as attachment is judged.
	Principal string
	// Attached says whether the policy is attached to the caller's role, or
	// to the caller's user or one of its groups; nil when spawn could not
	// tell, and Unknown says why.
	Attached *bool
	Unknown  string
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
	return lifecyclePolicyStatus(ctx, iam.NewFromConfig(c.cfg), acct, principal)
}

// userLifecyclePolicyARN is the user lifecycle policy's ARN in account.
func userLifecyclePolicyARN(account string) string {
	return "arn:aws:iam::" + account + ":policy/" + lifecyclemark.UserPolicy
}

func lifecyclePolicyStatus(ctx context.Context, api accountSetupIAM, account, principalARN string) (LifecyclePolicyStatus, error) {
	s := LifecyclePolicyStatus{ARN: userLifecyclePolicyARN(account)}
	_, err := api.GetPolicy(ctx, &iam.GetPolicyInput{PolicyArn: aws.String(s.ARN)})
	switch {
	case isNoSuchEntity(err):
		return s, nil
	case err != nil:
		return s, fmt.Errorf("iam:GetPolicy %s: %w", s.ARN, err)
	}
	s.Exists = true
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
