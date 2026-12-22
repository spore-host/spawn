package aws

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/iam"
	iamtypes "github.com/aws/aws-sdk-go-v2/service/iam/types"

	"github.com/spore-host/spawn/pkg/lifecyclemark"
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
	// simulateFor answers a simulation of that action instead of simulate;
	// simActions records the actions each simulation asked about.
	simulateFor map[string]string
	simActions  [][]string
	// simResources records the resources each simulation asked about.
	simResources [][]string
	// roles answers GetRole with that ARN, by role name; absent is
	// AccessDenied. getRoleCalls counts the calls.
	roles        map[string]string
	getRoleCalls int
}

func (f *fakeSetupIAM) GetRole(_ context.Context, in *iam.GetRoleInput, _ ...func(*iam.Options)) (*iam.GetRoleOutput, error) {
	f.getRoleCalls++
	a, ok := f.roles[aws.ToString(in.RoleName)]
	if !ok {
		return nil, errors.New("AccessDenied")
	}
	return &iam.GetRoleOutput{Role: &iamtypes.Role{Arn: aws.String(a), RoleName: in.RoleName}}, nil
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
	f.simActions = append(f.simActions, in.ActionNames)
	f.simResources = append(f.simResources, in.ResourceArns)
	if f.simErr != nil {
		return nil, f.simErr
	}
	var out []iamtypes.EvaluationResult
	for _, a := range in.ActionNames {
		d := f.simulate
		if v, ok := f.simulateFor[a]; ok {
			d = v
		}
		out = append(out, iamtypes.EvaluationResult{EvalActionName: aws.String(a), EvalDecision: iamtypes.PolicyEvaluationDecisionType(d)})
	}
	return &iam.SimulatePrincipalPolicyOutput{EvaluationResults: out}, nil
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
	arn := spawnInstanceBoundaryARN("aws", "111122223333")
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
		// #1699 final review: only an explicit deny is certain; an implicit
		// one may be a conditional allow without the request's context.
		{"explicitly denied", &fakeSetupIAM{simulate: "explicitDeny"}, role, boolp(false), "arn:aws:iam::111122223333:role/Dev"},
		{"implicitly denied", &fakeSetupIAM{simulate: "implicitDeny"}, role, boolp(false), "arn:aws:iam::111122223333:role/Dev"},
		{"a user", &fakeSetupIAM{simulate: "explicitDeny"}, "arn:aws:iam::111122223333:user/team/dev", boolp(false), "arn:aws:iam::111122223333:user/team/dev"},
		{"the simulation refused", &fakeSetupIAM{simErr: errors.New("AccessDenied")}, role, nil, "arn:aws:iam::111122223333:role/Dev"},
		// #1699 final review, finding 7: the root user may create it, and
		// the simulator cannot simulate root.
		{"root", &fakeSetupIAM{simulate: "implicitDeny"}, "arn:aws:iam::111122223333:root", boolp(true), ""},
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
	arn := SpawnUserLifecyclePolicyARN(acct)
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
		s, err := lifecyclePolicyStatus(context.Background(), c.api, "us-east-1", acct, c.caller)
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

// #1699 final review, finding 1: the reads use the exact ARNs the launch and
// setup-account use, through the same functions, so readiness and the
// launch read the same policies; the caller's partition is reported for the
// warning. The boundary's ARN is the launch's in the caller's partition
// (#1780); the lifecycle policy's is setup-account's, in aws only (#1701).
// Simulations run against the caller's own principal, in its partition.
func TestAccountSetupReadsUseTheLaunchsARNs(t *testing.T) {
	const acct = "111122223333"
	gov := "arn:aws-us-gov:sts::" + acct + ":assumed-role/Dev/me"
	api := &fakeSetupIAM{simulate: "allowed"}
	if got, _ := boundaryCreatable(context.Background(), api, acct, gov); got == nil || api.simSource != "arn:aws-us-gov:iam::"+acct+":role/Dev" {
		t.Errorf("simulated %q, want the GovCloud role", api.simSource)
	}
	if got, _ := principalSourceARN(context.Background(), &fakeSetupIAM{}, "aws-cn", acct, "arn:aws-cn:iam::"+acct+":user/dev"); got != "arn:aws-cn:iam::"+acct+":user/dev" {
		t.Errorf("user source %q", got)
	}
	s, _ := lifecyclePolicyStatus(context.Background(), &fakeSetupIAM{}, "us-gov-west-1", acct, gov)
	if s.ARN != SpawnUserLifecyclePolicyARN(acct) {
		t.Errorf("lifecycle policy ARN %q, want setup-account's %q", s.ARN, SpawnUserLifecyclePolicyARN(acct))
	}
	b, _ := boundaryStatus(context.Background(), &fakeSetupIAM{}, callerPartition(gov), acct)
	if b.ARN != spawnInstanceBoundaryARN("aws-us-gov", acct) || b.Partition != "aws-us-gov" {
		t.Errorf("boundary ARN %q in %q, want the launch's %q", b.ARN, b.Partition, spawnInstanceBoundaryARN("aws-us-gov", acct))
	}
	for in, want := range map[string]string{gov: "aws-us-gov", "arn:aws:iam::1:user/x": "aws", "": "aws", "not-an-arn": "aws"} {
		if got := callerPartition(in); got != want {
			t.Errorf("callerPartition(%q) = %q, want %q", in, got, want)
		}
	}
}

// The simulator verdict (#1699 targeted check): a result missing context is
// unknown whatever its decision, checked first; an explicit or implicit
// deny with nothing missing is a certain false (nothing grants it); allowed
// is true. Every action is needed, so one certain denial makes the whole
// false, else one unknown makes it unknown.
func TestSimulationVerdict(t *testing.T) {
	res := func(decision string, missing ...string) iamtypes.EvaluationResult {
		return iamtypes.EvaluationResult{EvalActionName: aws.String("iam:CreatePolicy"),
			EvalDecision: iamtypes.PolicyEvaluationDecisionType(decision), MissingContextValues: missing}
	}
	type R = []iamtypes.EvaluationResult
	for name, c := range map[string]struct {
		results R
		want    *bool
		why     string
	}{
		"allowed":                              {R{res("allowed")}, boolp(true), ""},
		"explicit deny":                        {R{res("explicitDeny")}, boolp(false), ""},
		"implicit deny":                        {R{res("implicitDeny")}, boolp(false), ""},
		"explicit deny, missing context":       {R{res("explicitDeny", "aws:SourceIp")}, nil, "explicitDeny, but depends on aws:SourceIp"},
		"implicit deny, missing MFA":           {R{res("implicitDeny", "aws:MultiFactorAuthPresent")}, nil, "depends on aws:MultiFactorAuthPresent"},
		"allowed, missing context":             {R{res("allowed", "aws:PrincipalTag/team")}, nil, "depends on aws:PrincipalTag/team"},
		"a certain deny beside an unknown":     {R{res("allowed", "aws:SourceIp"), res("implicitDeny")}, boolp(false), ""},
		"an unknown beside allowed":            {R{res("allowed"), res("explicitDeny", "aws:RequestTag/x")}, nil, "depends on aws:RequestTag/x"},
		"every action allowed":                 {R{res("allowed"), res("allowed")}, boolp(true), ""},
		"a decision the simulator never gives": {R{res("maybe")}, nil, `came back "maybe"`},
		"no result":                            {nil, nil, "returned no result"},
	} {
		got, why := simulationVerdict(c.results)
		if (got == nil) != (c.want == nil) || (got != nil && *got != *c.want) || !strings.Contains(why, c.why) {
			t.Errorf("%s: %v (%q), want %v (%q)", name, got, why, c.want, c.why)
		}
	}
	// A simulator error is unknown.
	if got, why := simulateAllowed(context.Background(), &fakeSetupIAM{simErr: errors.New("Throttling")}, "aws", "1", "arn:aws:iam::1:user/u",
		[]string{"iam:CreatePolicy"}, "arn:aws:iam::1:policy/x"); got != nil || !strings.Contains(why, "Throttling") {
		t.Errorf("a simulator error: %v (%q), want unknown", got, why)
	}
}

// #1699 third review, finding 17: a GetPolicyVersion answer with no version
// is said in its own words, not as "<nil>".
func TestBoundaryStatusWithNoVersion(t *testing.T) {
	arn := spawnInstanceBoundaryARN("aws", "111122223333")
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

// clearRoleARNs empties the per-process role ARN cache for a test.
func clearRoleARNs(t *testing.T) {
	t.Helper()
	clear := func() { roleARNs.Range(func(k, _ any) bool { roleARNs.Delete(k); return true }) }
	clear()
	t.Cleanup(clear)
}

// #1699 final review, finding 2: a role's simulation runs against its ARN
// with its path, read with iam:GetRole and cached per process: every IAM
// Identity Center role is under /aws-reserved/sso.amazonaws.com/, and IAM
// rejects a simulation of the path-less ARN, which left the missing
// boundary's blocker unable to fire. A GetRole that fails falls back to the
// path-less ARN, and says so if the simulation fails too.
func TestSimulationUsesTheRolesPath(t *testing.T) {
	clearRoleARNs(t)
	const acct = "111122223333"
	sso := "arn:aws:iam::" + acct + ":role/aws-reserved/sso.amazonaws.com/us-west-2/AWSReservedSSO_Dev_0123abcd"
	caller := "arn:aws:sts::" + acct + ":assumed-role/AWSReservedSSO_Dev_0123abcd/me@example.com"
	api := &fakeSetupIAM{simulate: "explicitDeny", roles: map[string]string{"AWSReservedSSO_Dev_0123abcd": sso}}
	got, why := boundaryCreatable(context.Background(), api, acct, caller)
	if got == nil || *got || api.simSource != sso {
		t.Fatalf("simulated %q: %v (%s), want the SSO role's ARN, with its path, and a known answer", api.simSource, got, why)
	}
	if _, _ = boundaryCreatable(context.Background(), api, acct, caller); api.getRoleCalls != 1 {
		t.Errorf("%d GetRole calls for two simulations, want 1 (cached)", api.getRoleCalls)
	}
	denied := &fakeSetupIAM{simErr: errors.New("NoSuchEntity: role path wrong")}
	if got, why := boundaryCreatable(context.Background(), denied, acct, "arn:aws:sts::"+acct+":assumed-role/Other/me"); got != nil ||
		!strings.Contains(why, "role/Other") || !strings.Contains(why, "its path could not be read") {
		t.Errorf("GetRole and the simulation refused: %v (%s)", got, why)
	}
}

// #1699 final review, finding 5: whether this identity's launches can mark
// the lease is IAM's simulator's answer on the lease actions, against the
// lifecycle table, whatever grants them; the root user can.
func TestLifecycleStatusSimulatesTheLeaseActions(t *testing.T) {
	clearRoleARNs(t)
	const acct = "111122223333"
	arn := SpawnUserLifecyclePolicyARN(acct)
	role := "arn:aws:sts::" + acct + ":assumed-role/Admin/s"
	api := &fakeSetupIAM{policies: map[string]*iamtypes.Policy{arn: {}}, simulate: "allowed", roles: map[string]string{"Admin": "arn:aws:iam::" + acct + ":role/Admin"}}
	s, err := lifecyclePolicyStatus(context.Background(), api, "us-west-2", acct, role)
	if err != nil || s.CanMark == nil || !*s.CanMark || s.Attached == nil || *s.Attached {
		t.Errorf("AdministratorAccess, policy unattached: %+v, %v; want CanMark", s, err)
	}
	if len(api.simActions) != 1 || strings.Join(api.simActions[0], ",") != strings.Join(lifecyclemark.RequiredActions, ",") {
		t.Errorf("simulated %v, want the lease actions", api.simActions)
	}
	partial := &fakeSetupIAM{simulate: "allowed", simulateFor: map[string]string{"dynamodb:CreateTable": "explicitDeny"}}
	if s, _ := lifecyclePolicyStatus(context.Background(), partial, "us-west-2", acct, role); s.Exists || s.CanMark == nil || *s.CanMark {
		t.Errorf("one lease action explicitly denied: %+v, want CanMark false", s)
	}
	implicit := &fakeSetupIAM{simulate: "allowed", simulateFor: map[string]string{"dynamodb:CreateTable": "implicitDeny"}}
	if s, _ := lifecyclePolicyStatus(context.Background(), implicit, "us-west-2", acct, role); s.CanMark == nil || *s.CanMark {
		t.Errorf("one lease action implicitly denied: %+v, want a certain false", s)
	}
	if s, _ := lifecyclePolicyStatus(context.Background(), &fakeSetupIAM{simErr: errors.New("denied")}, "us-west-2", acct, role); s.CanMark != nil || s.MarkUnknown == "" {
		t.Errorf("simulation refused: %+v, want unknown with a reason", s)
	}
	if s, _ := lifecyclePolicyStatus(context.Background(), &fakeSetupIAM{simulate: "implicitDeny"}, "us-west-2", acct, "arn:aws:iam::"+acct+":root"); s.CanMark == nil || !*s.CanMark {
		t.Errorf("root: %+v, want CanMark", s)
	}
}

// #1699 targeted check, finding 6: outside the aws partition the lifecycle
// status reads nothing (setup-account's ARN is in the aws partition only),
// and says which partition it is in.
func TestLifecycleStatusOutsideTheAWSPartition(t *testing.T) {
	api := &fakeSetupIAM{simulate: "allowed"}
	s, err := lifecyclePolicyStatus(context.Background(), api, "cn-north-1", "111122223333", "arn:aws-cn:sts::111122223333:assumed-role/Dev/me")
	if err != nil || s.Partition != "aws-cn" || s.Exists || s.CanMark != nil || len(api.simActions) != 0 || api.getRoleCalls != 0 {
		t.Errorf("%+v, %v; want nothing read", s, err)
	}
}
