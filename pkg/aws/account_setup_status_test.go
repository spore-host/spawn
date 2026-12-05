package aws

import (
	"context"
	"errors"
	"strings"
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
	// documents answers GetPolicyVersion, by ARN; absent is AccessDenied.
	documents map[string]string
	// simulate answers SimulatePrincipalPolicy with this decision; simErr
	// refuses it. simSource records the PolicySourceArn asked about.
	simulate  string
	simErr    error
	simSource string
}

func (f *fakeSetupIAM) GetPolicyVersion(_ context.Context, in *iam.GetPolicyVersionInput, _ ...func(*iam.Options)) (*iam.GetPolicyVersionOutput, error) {
	doc, ok := f.documents[aws.ToString(in.PolicyArn)]
	if !ok {
		return nil, errors.New("AccessDenied")
	}
	return &iam.GetPolicyVersionOutput{PolicyVersion: &iamtypes.PolicyVersion{Document: aws.String(doc)}}, nil
}

func (f *fakeSetupIAM) SimulatePrincipalPolicy(_ context.Context, in *iam.SimulatePrincipalPolicyInput, _ ...func(*iam.Options)) (*iam.SimulatePrincipalPolicyOutput, error) {
	f.simSource = aws.ToString(in.PolicySourceArn)
	if f.simErr != nil {
		return nil, f.simErr
	}
	return &iam.SimulatePrincipalPolicyOutput{EvaluationResults: []iamtypes.EvaluationResult{{EvalDecision: iamtypes.PolicyEvaluationDecisionType(f.simulate)}}}, nil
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

// #1699 review, finding 8: the boundary is present or not, and current by
// its default version's document, the comparison EnsureSpawnInstanceBoundary
// makes: a Description cannot say, since IAM fixes it at create.
func TestBoundaryStatus(t *testing.T) {
	arn := spawnInstanceBoundaryARN("111122223333")
	missing, err := boundaryStatus(context.Background(), &fakeSetupIAM{}, "aws", "111122223333")
	if err != nil || missing.Exists || missing.Current() || missing.ARN != arn {
		t.Errorf("missing: %+v, %v", missing, err)
	}
	present := map[string]*iamtypes.Policy{arn: {DefaultVersionId: aws.String("v3"), Description: aws.String("spawn: (schema v0) stale words")}}
	current, err := boundaryStatus(context.Background(), &fakeSetupIAM{policies: present, documents: map[string]string{arn: spawnInstanceBoundaryDocument}}, "aws", "111122223333")
	if err != nil || !current.Current() {
		t.Errorf("this spawn's document behind an old Description: %+v, %v; want current", current, err)
	}
	other, _ := boundaryStatus(context.Background(), &fakeSetupIAM{policies: present, documents: map[string]string{arn: `{"Version":"2012-10-17","Statement":[]}`}}, "aws", "111122223333")
	if !other.Exists || other.Current() || other.Matches == nil || *other.Matches {
		t.Errorf("another document: %+v, want existing, not current", other)
	}
	unread, _ := boundaryStatus(context.Background(), &fakeSetupIAM{policies: present}, "aws", "111122223333")
	if !unread.Exists || unread.Matches != nil || unread.Unread == "" {
		t.Errorf("a document that cannot be read: %+v, want unknown with a reason", unread)
	}
	if _, err := boundaryStatus(context.Background(), &fakeSetupIAM{getErr: errors.New("AccessDenied")}, "aws", "111122223333"); err == nil {
		t.Error("a refused read was not an error")
	}
}

// #1699 review, finding 9: whether these credentials may create the
// boundary is simulated for the caller's role or user; a simulation spawn
// cannot run is unknown.
func TestBoundaryCreatable(t *testing.T) {
	role := "arn:aws:sts::111122223333:assumed-role/Dev/me"
	for _, c := range []struct {
		name     string
		api      *fakeSetupIAM
		caller   string
		want     *bool
		wantFrom string
	}{
		{"allowed", &fakeSetupIAM{simulate: "allowed"}, role, boolp(true), "arn:aws:iam::111122223333:role/Dev"},
		{"implicitly denied", &fakeSetupIAM{simulate: "implicitDeny"}, role, boolp(false), "arn:aws:iam::111122223333:role/Dev"},
		{"a user", &fakeSetupIAM{simulate: "explicitDeny"}, "arn:aws:iam::111122223333:user/team/dev", boolp(false), "arn:aws:iam::111122223333:user/team/dev"},
		{"the simulation refused", &fakeSetupIAM{simErr: errors.New("AccessDenied")}, role, nil, "arn:aws:iam::111122223333:role/Dev"},
		{"root", &fakeSetupIAM{simulate: "allowed"}, "arn:aws:iam::111122223333:root", nil, ""},
	} {
		got, why := boundaryCreatable(context.Background(), c.api, "111122223333", c.caller)
		if (got == nil) != (c.want == nil) || (got != nil && *got != *c.want) || c.api.simSource != c.wantFrom {
			t.Errorf("%s: %v (%s), simulated %q; want %v for %q", c.name, got, why, c.api.simSource, c.want, c.wantFrom)
		}
		if got == nil && why == "" {
			t.Errorf("%s: unknown with no reason", c.name)
		}
	}
}

// #1699: the lifecycle policy is present or not, and attached to the
// caller's role, or its user or one of the user's groups; an attachment that
// cannot be read is unknown.
func TestLifecyclePolicyStatus(t *testing.T) {
	acct := "111122223333"
	arn := userLifecyclePolicyARN("aws", acct)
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
		if s.Account != acct {
			t.Errorf("%s: status names account %q", c.name, s.Account)
		}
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

// #1699 third review, finding 18: the ARNs the reads build are in the
// caller's partition, not always arn:aws.
func TestAccountSetupReadsUseTheCallersPartition(t *testing.T) {
	const acct = "111122223333"
	gov := "arn:aws-us-gov:sts::" + acct + ":assumed-role/Dev/me"
	api := &fakeSetupIAM{simulate: "allowed"}
	if got, _ := boundaryCreatable(context.Background(), api, acct, gov); got == nil || api.simSource != "arn:aws-us-gov:iam::"+acct+":role/Dev" {
		t.Errorf("simulated %q, want the GovCloud role", api.simSource)
	}
	if got := principalSourceARN("aws-cn", acct, "arn:aws-cn:iam::"+acct+":user/dev"); got != "arn:aws-cn:iam::"+acct+":user/dev" {
		t.Errorf("user source %q", got)
	}
	s, _ := lifecyclePolicyStatus(context.Background(), &fakeSetupIAM{}, acct, gov)
	if s.ARN != "arn:aws-us-gov:iam::"+acct+":policy/spore-host/spawn-user-lifecycle" {
		t.Errorf("lifecycle policy ARN %q", s.ARN)
	}
	b, _ := boundaryStatus(context.Background(), &fakeSetupIAM{}, callerPartition(gov), acct)
	if !strings.HasPrefix(b.ARN, "arn:aws-us-gov:iam::"+acct+":policy/") {
		t.Errorf("boundary ARN %q", b.ARN)
	}
	for in, want := range map[string]string{gov: "aws-us-gov", "arn:aws:iam::1:user/x": "aws", "": "aws", "not-an-arn": "aws"} {
		if got := callerPartition(in); got != want {
			t.Errorf("callerPartition(%q) = %q, want %q", in, got, want)
		}
	}
}

// #1699 third review, finding 17: a GetPolicyVersion answer with no version
// is said in its own words, not as "<nil>".
func TestBoundaryStatusWithNoVersion(t *testing.T) {
	arn := spawnInstanceBoundaryARN("111122223333")
	api := &noVersionIAM{fakeSetupIAM{policies: map[string]*iamtypes.Policy{arn: {DefaultVersionId: aws.String("v2")}}}}
	s, err := boundaryStatus(context.Background(), api, "aws", "111122223333")
	if err != nil || s.Matches != nil || !strings.Contains(s.Unread, "returned no version v2") || strings.Contains(s.Unread, "<nil>") {
		t.Errorf("%+v, %v", s, err)
	}
}

type noVersionIAM struct{ fakeSetupIAM }

func (f *noVersionIAM) GetPolicyVersion(context.Context, *iam.GetPolicyVersionInput, ...func(*iam.Options)) (*iam.GetPolicyVersionOutput, error) {
	return &iam.GetPolicyVersionOutput{}, nil
}
