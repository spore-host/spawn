package aws

import (
	"context"
	"errors"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/iam"
	iamtypes "github.com/aws/aws-sdk-go-v2/service/iam/types"
)

// fakeSetupIAM answers the account-setup reads (#1699).
type fakeSetupIAM struct {
	policies   map[string]*iamtypes.Policy // by ARN; absent is NoSuchEntity
	getErr     error
	rolePols   map[string][]string // role -> attached policy ARNs
	userPols   map[string][]string
	userGroups map[string][]string
	groupPols  map[string][]string
	listErr    error
}

func (f *fakeSetupIAM) GetPolicy(_ context.Context, in *iam.GetPolicyInput, _ ...func(*iam.Options)) (*iam.GetPolicyOutput, error) {
	if f.getErr != nil {
		return nil, f.getErr
	}
	p, ok := f.policies[aws.ToString(in.PolicyArn)]
	if !ok {
		return nil, &iamtypes.NoSuchEntityException{Message: aws.String("not found")}
	}
	return &iam.GetPolicyOutput{Policy: p}, nil
}

func attached(arns []string) []iamtypes.AttachedPolicy {
	var out []iamtypes.AttachedPolicy
	for _, a := range arns {
		out = append(out, iamtypes.AttachedPolicy{PolicyArn: aws.String(a)})
	}
	return out
}

func (f *fakeSetupIAM) ListAttachedRolePolicies(_ context.Context, in *iam.ListAttachedRolePoliciesInput, _ ...func(*iam.Options)) (*iam.ListAttachedRolePoliciesOutput, error) {
	return &iam.ListAttachedRolePoliciesOutput{AttachedPolicies: attached(f.rolePols[aws.ToString(in.RoleName)])}, f.listErr
}

func (f *fakeSetupIAM) ListAttachedUserPolicies(_ context.Context, in *iam.ListAttachedUserPoliciesInput, _ ...func(*iam.Options)) (*iam.ListAttachedUserPoliciesOutput, error) {
	return &iam.ListAttachedUserPoliciesOutput{AttachedPolicies: attached(f.userPols[aws.ToString(in.UserName)])}, f.listErr
}

func (f *fakeSetupIAM) ListGroupsForUser(_ context.Context, in *iam.ListGroupsForUserInput, _ ...func(*iam.Options)) (*iam.ListGroupsForUserOutput, error) {
	var gs []iamtypes.Group
	for _, g := range f.userGroups[aws.ToString(in.UserName)] {
		gs = append(gs, iamtypes.Group{GroupName: aws.String(g)})
	}
	return &iam.ListGroupsForUserOutput{Groups: gs}, f.listErr
}

func (f *fakeSetupIAM) ListAttachedGroupPolicies(_ context.Context, in *iam.ListAttachedGroupPoliciesInput, _ ...func(*iam.Options)) (*iam.ListAttachedGroupPoliciesOutput, error) {
	return &iam.ListAttachedGroupPoliciesOutput{AttachedPolicies: attached(f.groupPols[aws.ToString(in.GroupName)])}, f.listErr
}

// #1699: the boundary is present or not, and current by the schema its
// Description carries (spawnInstanceBoundaryDescription).
func TestBoundaryStatus(t *testing.T) {
	arn := spawnInstanceBoundaryARN("111122223333")
	missing, err := boundaryStatus(context.Background(), &fakeSetupIAM{}, "111122223333")
	if err != nil || missing.Exists || missing.Current() || missing.ARN != arn || missing.Want != spawnInstanceBoundarySchema {
		t.Errorf("missing: %+v, %v", missing, err)
	}
	current, err := boundaryStatus(context.Background(), &fakeSetupIAM{policies: map[string]*iamtypes.Policy{
		arn: {Description: aws.String(spawnInstanceBoundaryDescription())}}}, "111122223333")
	if err != nil || !current.Current() || current.Schema != spawnInstanceBoundarySchema {
		t.Errorf("current: %+v, %v", current, err)
	}
	old, _ := boundaryStatus(context.Background(), &fakeSetupIAM{policies: map[string]*iamtypes.Policy{arn: {}}}, "111122223333")
	if !old.Exists || old.Current() || old.Schema != 0 {
		t.Errorf("a boundary naming no schema: %+v, want existing but not current", old)
	}
	if _, err := boundaryStatus(context.Background(), &fakeSetupIAM{getErr: errors.New("AccessDenied")}, "111122223333"); err == nil {
		t.Error("a refused read was not an error")
	}
}

// #1699: the lifecycle policy is present or not, and attached to the
// caller's role, or its user or one of the user's groups; an attachment that
// cannot be read is unknown.
func TestLifecyclePolicyStatus(t *testing.T) {
	acct := "111122223333"
	arn := userLifecyclePolicyARN(acct)
	if arn != "arn:aws:iam::111122223333:policy/spore-host/spawn-user-lifecycle" {
		t.Fatalf("ARN = %s", arn)
	}
	present := map[string]*iamtypes.Policy{arn: {}}
	roleARN := "arn:aws:sts::111122223333:assumed-role/Admin/session"
	userARN := "arn:aws:iam::111122223333:user/team/dev"
	cases := []struct {
		name     string
		api      *fakeSetupIAM
		caller   string
		exists   bool
		attached *bool
	}{
		{name: "missing", api: &fakeSetupIAM{}, caller: roleARN},
		{name: "role, attached", api: &fakeSetupIAM{policies: present, rolePols: map[string][]string{"Admin": {arn}}}, caller: roleARN, exists: true, attached: boolp(true)},
		{name: "role, not attached", api: &fakeSetupIAM{policies: present, rolePols: map[string][]string{"Admin": {"arn:other"}}}, caller: roleARN, exists: true, attached: boolp(false)},
		{name: "user, through a group", api: &fakeSetupIAM{policies: present, userGroups: map[string][]string{"dev": {"g"}}, groupPols: map[string][]string{"g": {arn}}},
			caller: userARN, exists: true, attached: boolp(true)},
		{name: "user, directly", api: &fakeSetupIAM{policies: present, userPols: map[string][]string{"dev": {arn}}}, caller: userARN, exists: true, attached: boolp(true)},
		{name: "role, attachments unreadable", api: &fakeSetupIAM{policies: present, listErr: errors.New("AccessDenied")}, caller: roleARN, exists: true},
		{name: "root", api: &fakeSetupIAM{policies: present}, caller: "arn:aws:iam::111122223333:root", exists: true},
	}
	for _, c := range cases {
		s, err := lifecyclePolicyStatus(context.Background(), c.api, acct, c.caller)
		if err != nil || s.Exists != c.exists || (s.Attached == nil) != (c.attached == nil) || (c.attached != nil && *s.Attached != *c.attached) {
			t.Errorf("%s: %+v, %v", c.name, s, err)
		}
		if c.exists && c.attached == nil && s.Unknown == "" {
			t.Errorf("%s: unknown attachment with no reason", c.name)
		}
	}
}

func boolp(b bool) *bool { return &b }

func TestCallerPrincipal(t *testing.T) {
	for arn, want := range map[string][2]string{
		"arn:aws:sts::1:assumed-role/AWSReservedSSO_Admin_abc/me@x": {"role", "AWSReservedSSO_Admin_abc"},
		"arn:aws:iam::1:user/path/to/dev":                           {"user", "dev"},
		"arn:aws:iam::1:user/dev":                                   {"user", "dev"},
		"arn:aws:iam::1:root":                                       {"", ""},
	} {
		if k, n := callerPrincipal(arn); k != want[0] || n != want[1] {
			t.Errorf("callerPrincipal(%s) = %s %s, want %v", arn, k, n, want)
		}
	}
}
