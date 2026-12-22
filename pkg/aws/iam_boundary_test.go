package aws

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"unicode"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/iam"
	"github.com/aws/aws-sdk-go-v2/service/iam/types"
	smithy "github.com/aws/smithy-go"
	"github.com/spore-host/spawn/pkg/instancerole"
	"github.com/spore-host/spawn/pkg/pipeline"
	"github.com/spore-host/spawn/pkg/sweep"
	"github.com/spore-host/spawn/pkg/taskiam"
	"github.com/spore-host/spawn/pkg/testutil"
)

// Through the real createOrGetInstanceProfile pipeline (against the IAM
// emulator): a launch provisions the account boundary, and re-using a role
// created before the boundary existed retrofits it. The emulator does not
// persist a boundary passed to CreateRole, so the new-role CreateRole case is
// proven live; the retrofit (PutRolePermissionsBoundary) it does model.
func TestCreateOrGetInstanceProfile_ProvisionsAndRetrofitsTheBoundary(t *testing.T) {
	env := testutil.SubstrateServer(t)
	c := NewClientFromConfig(env.AWSConfig)
	ctx := context.Background()
	cfg := IAMRoleConfig{InlinePolicyJSON: `{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Action":"s3:GetObject","Resource":"arn:aws:s3:::b/*"}]}`}

	name, err := c.CreateOrGetInstanceProfile(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	acct, err := c.GetAccountID(ctx)
	if err != nil {
		t.Fatal(err)
	}
	ic := iam.NewFromConfig(env.AWSConfig)
	if _, err := ic.GetPolicy(ctx, &iam.GetPolicyInput{PolicyArn: aws.String(spawnInstanceBoundaryARN("aws", acct))}); err != nil {
		t.Fatalf("the launch did not provision the boundary: %v", err)
	}

	// A second launch on the same role retrofits the boundary (the emulator
	// surfaces a PutRolePermissionsBoundary, unlike a CreateRole one).
	if _, err := c.CreateOrGetInstanceProfile(ctx, cfg); err != nil {
		t.Fatal(err)
	}
	r, err := ic.GetRole(ctx, &iam.GetRoleInput{RoleName: aws.String(name)})
	if err != nil {
		t.Fatal(err)
	}
	if r.Role.PermissionsBoundary == nil ||
		aws.ToString(r.Role.PermissionsBoundary.PermissionsBoundaryArn) != spawnInstanceBoundaryARN("aws", acct) {
		t.Errorf("the role was not retrofitted onto the boundary: %+v", r.Role.PermissionsBoundary)
	}
}

// boundaryFake is an IAM account's one spawn-instance boundary policy and one
// role, for the boundary provisioning and retrofit paths. It records calls and
// enforces IAM's five-version cap.
type boundaryFake struct {
	calls []string

	policyExists bool
	versions     []types.PolicyVersion // oldest first; default is marked
	docs         map[string]string     // version id -> document

	roleExists   bool
	roleBoundary string

	createPolicyErr error // returned by CreatePolicy (e.g. AccessDenied)
	getPolicyErr    error // returned by GetPolicy other than NoSuchEntity
}

func newBoundaryFake() *boundaryFake {
	return &boundaryFake{docs: map[string]string{}, roleExists: true}
}

func noSuchEntity(msg string) error {
	return &types.NoSuchEntityException{Message: aws.String(msg)}
}

// defaultVersion is the version marked default, or "" when none is: as in
// IAM, only SetAsDefault (or the create) makes a version the default, and the
// newest version is not the default by being newest.
func (f *boundaryFake) defaultVersion() string {
	for _, v := range f.versions {
		if v.IsDefaultVersion {
			return aws.ToString(v.VersionId)
		}
	}
	return ""
}

func (f *boundaryFake) GetPolicy(_ context.Context, _ *iam.GetPolicyInput, _ ...func(*iam.Options)) (*iam.GetPolicyOutput, error) {
	f.calls = append(f.calls, "GetPolicy")
	if f.getPolicyErr != nil {
		return nil, f.getPolicyErr
	}
	if !f.policyExists {
		return nil, noSuchEntity("policy not found")
	}
	pol := &types.Policy{}
	if d := f.defaultVersion(); d != "" {
		pol.DefaultVersionId = aws.String(d)
	}
	return &iam.GetPolicyOutput{Policy: pol}, nil
}

func (f *boundaryFake) GetPolicyVersion(_ context.Context, in *iam.GetPolicyVersionInput, _ ...func(*iam.Options)) (*iam.GetPolicyVersionOutput, error) {
	f.calls = append(f.calls, "GetPolicyVersion "+aws.ToString(in.VersionId))
	doc, ok := f.docs[aws.ToString(in.VersionId)]
	if !ok {
		return nil, noSuchEntity("version not found")
	}
	return &iam.GetPolicyVersionOutput{PolicyVersion: &types.PolicyVersion{Document: aws.String(doc)}}, nil
}

func (f *boundaryFake) CreatePolicy(_ context.Context, in *iam.CreatePolicyInput, _ ...func(*iam.Options)) (*iam.CreatePolicyOutput, error) {
	f.calls = append(f.calls, "CreatePolicy")
	if f.createPolicyErr != nil {
		return nil, f.createPolicyErr
	}
	if f.policyExists {
		return nil, &smithy.GenericAPIError{Code: "EntityAlreadyExists", Message: "exists"}
	}
	f.policyExists = true
	f.versions = []types.PolicyVersion{{VersionId: aws.String("v1"), IsDefaultVersion: true}}
	f.docs["v1"] = aws.ToString(in.PolicyDocument)
	return &iam.CreatePolicyOutput{Policy: &types.Policy{Arn: aws.String("arn:aws:iam::111122223333:policy" + sporedPolicyPath + spawnInstanceBoundaryName)}}, nil
}

func (f *boundaryFake) CreatePolicyVersion(_ context.Context, in *iam.CreatePolicyVersionInput, _ ...func(*iam.Options)) (*iam.CreatePolicyVersionOutput, error) {
	f.calls = append(f.calls, "CreatePolicyVersion")
	if len(f.versions) >= boundaryVersionCap {
		return nil, &smithy.GenericAPIError{Code: "LimitExceeded", Message: "five versions"}
	}
	id := "v" + itoa(policyVersionNum(f.highestVersion())+1)
	// IAM moves the default only when asked: without SetAsDefault the new
	// version is stored and the old default stays in force.
	if in.SetAsDefault {
		for i := range f.versions {
			f.versions[i].IsDefaultVersion = false
		}
	}
	f.versions = append(f.versions, types.PolicyVersion{VersionId: aws.String(id), IsDefaultVersion: in.SetAsDefault})
	f.docs[id] = aws.ToString(in.PolicyDocument)
	return &iam.CreatePolicyVersionOutput{}, nil
}

func (f *boundaryFake) highestVersion() string {
	hi := "v0"
	for _, v := range f.versions {
		if policyVersionNum(aws.ToString(v.VersionId)) > policyVersionNum(hi) {
			hi = aws.ToString(v.VersionId)
		}
	}
	return hi
}

func (f *boundaryFake) ListPolicyVersions(_ context.Context, _ *iam.ListPolicyVersionsInput, _ ...func(*iam.Options)) (*iam.ListPolicyVersionsOutput, error) {
	f.calls = append(f.calls, "ListPolicyVersions")
	return &iam.ListPolicyVersionsOutput{Versions: append([]types.PolicyVersion(nil), f.versions...)}, nil
}

func (f *boundaryFake) DeletePolicyVersion(_ context.Context, in *iam.DeletePolicyVersionInput, _ ...func(*iam.Options)) (*iam.DeletePolicyVersionOutput, error) {
	f.calls = append(f.calls, "DeletePolicyVersion "+aws.ToString(in.VersionId))
	var rest []types.PolicyVersion
	for _, v := range f.versions {
		if aws.ToString(v.VersionId) != aws.ToString(in.VersionId) {
			rest = append(rest, v)
		}
	}
	f.versions = rest
	delete(f.docs, aws.ToString(in.VersionId))
	return &iam.DeletePolicyVersionOutput{}, nil
}

func (f *boundaryFake) GetRole(_ context.Context, in *iam.GetRoleInput, _ ...func(*iam.Options)) (*iam.GetRoleOutput, error) {
	f.calls = append(f.calls, "GetRole")
	if !f.roleExists {
		return nil, noSuchEntity("role not found")
	}
	r := &types.Role{RoleName: in.RoleName}
	if f.roleBoundary != "" {
		r.PermissionsBoundary = &types.AttachedPermissionsBoundary{PermissionsBoundaryArn: aws.String(f.roleBoundary)}
	}
	return &iam.GetRoleOutput{Role: r}, nil
}

func (f *boundaryFake) PutRolePermissionsBoundary(_ context.Context, in *iam.PutRolePermissionsBoundaryInput, _ ...func(*iam.Options)) (*iam.PutRolePermissionsBoundaryOutput, error) {
	f.calls = append(f.calls, "PutRolePermissionsBoundary")
	f.roleBoundary = aws.ToString(in.PermissionsBoundary)
	return &iam.PutRolePermissionsBoundaryOutput{}, nil
}

func noWarnB(t *testing.T) func(string) {
	return func(s string) { t.Logf("warn: %s", s) }
}

// A new account: the launch path creates the boundary (admin's first launch).
func TestEnsureBoundaryForLaunch_NewAccountCreates(t *testing.T) {
	f := newBoundaryFake()
	if err := ensureBoundaryForLaunch(context.Background(), f, "aws", testAccount, noWarnB(t)); err != nil {
		t.Fatal(err)
	}
	if !f.policyExists {
		t.Error("the boundary was not created")
	}
	if got := f.docs["v1"]; got != spawnInstanceBoundaryDocument {
		t.Error("the created boundary document is not spawn's")
	}
}

// An existing boundary is used as-is, with no write.
func TestEnsureBoundaryForLaunch_ExistingIsUsed(t *testing.T) {
	f := newBoundaryFake()
	f.policyExists = true
	if err := ensureBoundaryForLaunch(context.Background(), f, "aws", testAccount, noWarnB(t)); err != nil {
		t.Fatal(err)
	}
	for _, c := range f.calls {
		if c == "CreatePolicy" {
			t.Errorf("an existing boundary was re-created; calls %v", f.calls)
		}
	}
}

// A non-admin whose create is refused gets a BoundaryMissingError naming the
// admin command, and the account id.
func TestEnsureBoundaryForLaunch_NonAdminIsTold(t *testing.T) {
	f := newBoundaryFake()
	f.createPolicyErr = accessDenied("iam:CreatePolicy")
	err := ensureBoundaryForLaunch(context.Background(), f, "aws", testAccount, noWarnB(t))
	var missing *BoundaryMissingError
	if err == nil || !asBoundaryMissing(err, &missing) {
		t.Fatalf("err = %v, want a BoundaryMissingError", err)
	}
	if !strings.Contains(err.Error(), "spawn setup-account") {
		t.Errorf("the error does not name the admin command: %v", err)
	}
	if !strings.Contains(err.Error(), testAccount) {
		t.Errorf("the error does not name the account: %v", err)
	}
}

func asBoundaryMissing(err error, target **BoundaryMissingError) bool {
	for e := err; e != nil; {
		if m, ok := e.(*BoundaryMissingError); ok {
			*target = m
			return true
		}
		type unwrapper interface{ Unwrap() error }
		u, ok := e.(unwrapper)
		if !ok {
			return false
		}
		e = u.Unwrap()
	}
	return false
}

// Retrofit: an existing role without the boundary gets it set, before any
// policy write; a role that already has it is left alone.
func TestEnsureRoleBoundary_Retrofit(t *testing.T) {
	f := newBoundaryFake()
	if err := ensureRoleBoundary(context.Background(), f, "spored-instance-role", "aws", testAccount); err != nil {
		t.Fatal(err)
	}
	if f.roleBoundary != spawnInstanceBoundaryARN("aws", testAccount) {
		t.Errorf("the boundary was not set on the role (got %q)", f.roleBoundary)
	}
	puts := 0
	for _, c := range f.calls {
		if c == "PutRolePermissionsBoundary" {
			puts++
		}
	}
	if puts != 1 {
		t.Errorf("PutRolePermissionsBoundary called %d times, want 1", puts)
	}

	// Already set: no second write.
	f.calls = nil
	if err := ensureRoleBoundary(context.Background(), f, "spored-instance-role", "aws", testAccount); err != nil {
		t.Fatal(err)
	}
	for _, c := range f.calls {
		if c == "PutRolePermissionsBoundary" {
			t.Errorf("a role already on the boundary was written again: %v", f.calls)
		}
	}
}

// The admin path: a new account creates the policy; an already-current one is
// unchanged.
func TestEnsureSpawnInstanceBoundary_CreateAndNoop(t *testing.T) {
	f := newBoundaryFake()
	out, err := EnsureSpawnInstanceBoundary(context.Background(), f, testAccount, noWarnB(t))
	if err != nil || !out.Created {
		t.Fatalf("new account: out %+v, err %v; want Created", out, err)
	}
	out, err = EnsureSpawnInstanceBoundary(context.Background(), f, testAccount, noWarnB(t))
	if err != nil || !out.Unchanged {
		t.Fatalf("already current: out %+v, err %v; want Unchanged", out, err)
	}
}

// A schema bump (the deployed document differs) writes a new default version.
func TestEnsureSpawnInstanceBoundary_SchemaBump(t *testing.T) {
	f := newBoundaryFake()
	f.policyExists = true
	f.versions = []types.PolicyVersion{{VersionId: aws.String("v1"), IsDefaultVersion: true}}
	f.docs["v1"] = `{"Version":"2012-10-17","Statement":[{"Sid":"Old","Effect":"Allow","Action":"*","Resource":"*"}]}`
	out, err := EnsureSpawnInstanceBoundary(context.Background(), f, testAccount, noWarnB(t))
	if err != nil || !out.Updated {
		t.Fatalf("drifted document: out %+v, err %v; want Updated", out, err)
	}
	if f.docs[f.defaultVersion()] != spawnInstanceBoundaryDocument {
		t.Error("the new default version is not spawn's document")
	}
}

// The five-version cap: the oldest non-default version is pruned before a new
// one is written.
func TestEnsureSpawnInstanceBoundary_FiveVersionCap(t *testing.T) {
	f := newBoundaryFake()
	f.policyExists = true
	f.versions = []types.PolicyVersion{
		{VersionId: aws.String("v1")},
		{VersionId: aws.String("v2")},
		{VersionId: aws.String("v3")},
		{VersionId: aws.String("v4")},
		{VersionId: aws.String("v5"), IsDefaultVersion: true},
	}
	for _, id := range []string{"v1", "v2", "v3", "v4", "v5"} {
		f.docs[id] = `{"Version":"2012-10-17","Statement":[{"Sid":"Old","Effect":"Allow","Action":"*","Resource":"*"}]}`
	}
	out, err := EnsureSpawnInstanceBoundary(context.Background(), f, testAccount, noWarnB(t))
	if err != nil {
		t.Fatal(err)
	}
	if !out.Updated || out.Pruned != 1 {
		t.Fatalf("out %+v; want Updated with one pruned", out)
	}
	deleted := false
	for _, c := range f.calls {
		if c == "DeletePolicyVersion v1" {
			deleted = true
		}
	}
	if !deleted {
		t.Errorf("the oldest non-default version (v1) was not pruned; calls %v", f.calls)
	}
	if len(f.versions) > boundaryVersionCap {
		t.Errorf("after the write there are %d versions, over the cap", len(f.versions))
	}
	if f.docs[f.defaultVersion()] != spawnInstanceBoundaryDocument {
		t.Error("the new default version is not spawn's document")
	}
}

// The boundary document is well-formed and safe to put with a real
// PutRolePolicy/CreatePolicy: valid JSON, no policy variable in any Resource
// (#1069), every Condition key belongs to its action's service or is global,
// and it both allows a broad ceiling and denies the escalation surface. The
// stored golden guards against silent drift (bump spawnInstanceBoundarySchema
// and the golden together).
func TestSpawnInstanceBoundaryDocument_Golden(t *testing.T) {
	golden := filepath.Join("testdata", "spawn-instance-boundary.json")
	if os.Getenv("UPDATE_GOLDEN") != "" {
		if err := os.WriteFile(golden, []byte(spawnInstanceBoundaryDocument+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	want, err := os.ReadFile(golden)
	if err != nil {
		t.Fatalf("read golden (set UPDATE_GOLDEN=1 to write it): %v", err)
	}
	if strings.TrimRight(string(want), "\n") != spawnInstanceBoundaryDocument {
		t.Errorf("the boundary document drifted from %s; bump spawnInstanceBoundarySchema and re-run with UPDATE_GOLDEN=1", golden)
	}

	var pol struct {
		Version   string
		Statement []struct {
			Sid       string
			Effect    string
			Action    interface{}
			NotAction interface{}
			Resource  interface{}
			Condition map[string]map[string]interface{}
		}
	}
	if err := json.Unmarshal([]byte(spawnInstanceBoundaryDocument), &pol); err != nil {
		t.Fatalf("the boundary is not valid JSON: %v", err)
	}
	if pol.Version != "2012-10-17" {
		t.Errorf("Version %q", pol.Version)
	}
	ceiling, iamAllowlist, passOnly, denyIAM, denyOrg, denyAccount, denyAssume, denyRoot, denyAnyAssume :=
		false, false, false, false, false, false, false, false, false
	ceilingSid := fmt.Sprintf("%s%dCeilingEveryServiceButIAM", boundarySchemaSidPrefix, spawnInstanceBoundarySchema)
	for _, st := range pol.Statement {
		for _, r := range asStrings(st.Resource) {
			if strings.Contains(r, "${") {
				t.Errorf("statement %s: a policy variable in a Resource fails PutRolePolicy (#1069): %q", st.Sid, r)
			}
		}
		switch st.Sid {
		case ceilingSid:
			// Broad for every service but IAM (schema 2): NotAction iam:*,
			// never Action "*", which would put IAM's writes back under it.
			na := asStrings(st.NotAction)
			ceiling = st.Effect == "Allow" && st.Action == nil && len(na) == 1 && na[0] == "iam:*" &&
				len(asStrings(st.Resource)) == 1 && asStrings(st.Resource)[0] == "*"
		case "AllowIAMReadsAndTheCallsSpawnRolesMake":
			iamAllowlist = st.Effect == "Allow" && st.NotAction == nil
			for _, a := range asStrings(st.Action) {
				if !strings.HasPrefix(a, "iam:") {
					t.Errorf("the IAM allowlist names %s, which is not an IAM action", a)
				}
				// On "*", PassRole would reach every role (schema 3): it has a
				// statement of its own, scoped to spawn's roles and to EC2.
				if strings.EqualFold(a, "iam:PassRole") {
					t.Error("the IAM allowlist, on \"*\", admits iam:PassRole: any role could be passed to any service")
				}
			}
		case "AllowPassingOnlySpawnInstanceRolesToEC2":
			acts := asStrings(st.Action)
			svc, _ := st.Condition["StringEquals"]["iam:PassedToService"].(string)
			passOnly = st.Effect == "Allow" && st.NotAction == nil && len(acts) == 1 && acts[0] == "iam:PassRole" &&
				len(st.Condition) == 1 && len(st.Condition["StringEquals"]) == 1 && svc == "ec2.amazonaws.com"
			for _, r := range asStrings(st.Resource) {
				if !strings.HasPrefix(r, "arn:aws:iam::*:role/") || r == "arn:aws:iam::*:role/*" {
					t.Errorf("the PassRole statement names %q, which is not one family of roles", r)
				}
			}
		case "DenyAssumingRolesAndMintingFederationTokens":
			denyAnyAssume = st.Effect == "Deny" && st.Condition == nil && len(asStrings(st.Resource)) == 1 &&
				asStrings(st.Resource)[0] == "*" && st.NotAction == nil
			// Pinned: every STS call that assumes a role or returns
			// credentials or a token for one.
			got := map[string]bool{}
			for _, a := range asStrings(st.Action) {
				got[a] = true
				if !boundaryDeniedSTS[a] {
					t.Errorf("%s denies %s, which is not pinned (boundaryDeniedSTS)", st.Sid, a)
				}
			}
			for a := range boundaryDeniedSTS {
				if !got[a] {
					t.Errorf("%s no longer denies %s", st.Sid, a)
				}
			}
		case "DenyIAMAdministration":
			denyIAM = st.Effect == "Deny"
			// PassRole and CreateServiceLinkedRole must NOT be denied: the
			// nested and sweep roles need them.
			for _, a := range asStrings(st.Action) {
				if a == "iam:PassRole" || a == "iam:CreateServiceLinkedRole" {
					t.Errorf("the boundary denies %s, which the nested/sweep roles need", a)
				}
			}
		case "DenyOrganizations":
			denyOrg = st.Effect == "Deny"
		case "DenyAccountManagement":
			denyAccount = st.Effect == "Deny"
		case "DenyAssumeRoot":
			denyRoot = st.Effect == "Deny" && len(asStrings(st.Action)) == 1 && asStrings(st.Action)[0] == "sts:AssumeRoot" &&
				st.Condition == nil
		case "DenyCrossAccountAssumeRole":
			denyAssume = st.Effect == "Deny"
			// aws:ResourceAccount is a global key, valid on sts:AssumeRole, and
			// it is in a Condition (not a Resource), so ${aws:PrincipalAccount}
			// is accepted there.
			cond := st.Condition["StringNotEquals"]
			if v, ok := cond["aws:ResourceAccount"]; !ok || v != "${aws:PrincipalAccount}" {
				t.Errorf("DenyCrossAccountAssumeRole condition is %v, want aws:ResourceAccount != ${aws:PrincipalAccount}", cond)
			}
			if asStrings(st.Action)[0] != "sts:AssumeRole" {
				t.Errorf("DenyCrossAccountAssumeRole action is %v, want sts:AssumeRole", st.Action)
			}
		}
	}
	if !ceiling {
		t.Error("the boundary has no broad Allow ceiling of every service but IAM; it would break --iam-policy-file workloads, or reopen IAM's writes")
	}
	if !iamAllowlist {
		t.Error("the boundary has no IAM allowlist statement")
	}
	if !passOnly {
		t.Error("the boundary has no iam:PassRole statement of its own, conditioned on iam:PassedToService ec2.amazonaws.com")
	}
	if !denyIAM || !denyOrg || !denyAccount || !denyAssume || !denyRoot || !denyAnyAssume {
		t.Errorf("a Deny is missing (iam %v, org %v, account %v, cross-account assume %v, assume root %v, any assume %v)",
			denyIAM, denyOrg, denyAccount, denyAssume, denyRoot, denyAnyAssume)
	}
}

// ---- the boundary under evaluation -------------------------------------
//
// The tests below ask the question the boundary exists to answer — what may a
// role it caps do? — of the document itself, with a small evaluator, rather
// than of its statements' names. A boundary is never a grant: an action
// outside it is denied whatever is written onto the role, so "allowed" here
// means "the ceiling admits it".

// boundaryVerdict is the evaluator's decision on one action.
type boundaryVerdict int

const (
	boundaryImplicitDeny boundaryVerdict = iota // no Allow admits it
	boundaryAllowed                             // an Allow admits it and no Deny refuses it
	boundaryExplicitDeny                        // a Deny refuses it
)

func (v boundaryVerdict) String() string {
	return [...]string{"implicitly denied", "allowed", "explicitly denied"}[v]
}

// boundaryActionMatches reports whether a statement's Action (or, inverted,
// NotAction) covers action, with IAM's wildcards and case-insensitivity.
func boundaryActionMatches(t *testing.T, st policyStatement, action string) bool {
	t.Helper()
	acts, hasAction := st["Action"]
	notActs, hasNot := st["NotAction"]
	if hasAction == hasNot {
		t.Fatalf("statement %v has %s; a statement has exactly one of Action and NotAction", st["Sid"],
			map[bool]string{true: "both", false: "neither"}[hasAction])
	}
	matched := false
	for _, a := range asStrings(acts) {
		matched = matched || actionMatch(a, action)
	}
	if hasNot {
		matched = true
		for _, a := range asStrings(notActs) {
			if actionMatch(a, action) {
				matched = false
			}
		}
	}
	return matched
}

// boundaryResources is a statement's Resource values, or its NotResource
// values with inverted true. A statement has exactly one of the two.
func boundaryResources(t *testing.T, st policyStatement) (values []string, inverted bool) {
	t.Helper()
	res, hasRes := st["Resource"]
	notRes, hasNot := st["NotResource"]
	if hasRes == hasNot {
		t.Fatalf("statement %v has %s; a statement has exactly one of Resource and NotResource", st["Sid"],
			map[bool]string{true: "both", false: "neither"}[hasRes])
	}
	if hasNot {
		return asStrings(notRes), true
	}
	return asStrings(res), false
}

// boundaryResourceMatches reports whether a statement's Resource (or,
// inverted, NotResource) covers resource, with IAM's wildcards, case
// sensitive (globMatch).
func boundaryResourceMatches(t *testing.T, st policyStatement, resource string) bool {
	t.Helper()
	values, inverted := boundaryResources(t, st)
	matched := false
	for _, r := range values {
		matched = matched || globMatch(r, resource)
	}
	return matched != inverted
}

// boundaryEveryResource reports whether a statement covers every resource:
// Resource "*", not a narrower Resource or any NotResource.
func boundaryEveryResource(t *testing.T, st policyStatement) bool {
	t.Helper()
	values, inverted := boundaryResources(t, st)
	return !inverted && len(values) == 1 && values[0] == "*"
}

// boundaryDecide is IAM's evaluation of action, on any resource, under the
// boundary's statements: an explicit Deny beats an Allow, and nothing allowed
// is denied. A statement that is narrower than every request for action — it
// has a Condition, or a Resource other than "*", or a NotResource — counts
// only when applies says it does; the request-free modes below decide it
// without a request context, so a document that narrows a resource or a
// condition is never judged by a model that ignores the narrowing.
// boundaryDecideRequest decides one request exactly.
func boundaryDecide(t *testing.T, stmts []policyStatement, action string, applies func(policyStatement) bool) boundaryVerdict {
	t.Helper()
	allowed := false
	for _, st := range stmts {
		if !boundaryActionMatches(t, st, action) {
			continue
		}
		_, conditional := st["Condition"]
		if (conditional || !boundaryEveryResource(t, st)) && !applies(st) {
			continue
		}
		switch st["Effect"] {
		case "Deny":
			return boundaryExplicitDeny
		case "Allow":
			allowed = true
		default:
			t.Fatalf("statement %v: Effect %v", st["Sid"], st["Effect"])
		}
	}
	if allowed {
		return boundaryAllowed
	}
	return boundaryImplicitDeny
}

// boundaryDecideRequest is IAM's evaluation of one request under the
// boundary's statements: its action, its resource and its condition keys, with
// conditionHolds (which fails the test on an operator it does not model).
func boundaryDecideRequest(t *testing.T, stmts []policyStatement, req evalRequest) boundaryVerdict {
	t.Helper()
	allowed := false
	for _, st := range stmts {
		if !boundaryActionMatches(t, st, req.action) || !boundaryResourceMatches(t, st, req.resource) {
			continue
		}
		if c, ok := st["Condition"]; ok && !conditionHolds(t, c.(map[string]interface{}), req) {
			continue
		}
		switch st["Effect"] {
		case "Deny":
			return boundaryExplicitDeny
		case "Allow":
			allowed = true
		default:
			t.Fatalf("statement %v: Effect %v", st["Sid"], st["Effect"])
		}
	}
	if allowed {
		return boundaryAllowed
	}
	return boundaryImplicitDeny
}

// mostPermissive and leastPermissive decide narrowed statements (a Condition,
// or a Resource short of "*") without a request: the first lets every narrowed
// Allow apply and no narrowed Deny, so an action it denies is denied in every
// request; the second the reverse, so an action it allows is allowed in every
// request.
func mostPermissive(st policyStatement) bool  { return st["Effect"] == "Allow" }
func leastPermissive(st policyStatement) bool { return st["Effect"] == "Deny" }

// iamOperations is every operation of the IAM API, discovered from the SDK's
// client rather than listed: each method of *iam.Client shaped
// Op(context.Context, *iam.OpInput, ...func(*iam.Options)) (*iam.OpOutput,
// error). IAM's action for an operation is "iam:" + its name. A method that
// takes a context but is not of that shape fails the test, so a change to the
// SDK's shape cannot shrink the set unnoticed, and so does a set too small to
// be IAM's (it has well over 150 operations).
func iamOperations(t *testing.T) []string {
	t.Helper()
	ctxType := reflect.TypeOf((*context.Context)(nil)).Elem()
	errType := reflect.TypeOf((*error)(nil)).Elem()
	const iamPkg = "github.com/aws/aws-sdk-go-v2/service/iam"
	client := reflect.TypeOf(&iam.Client{})
	var ops []string
	for i := 0; i < client.NumMethod(); i++ {
		m := client.Method(i)
		ft := m.Type // the receiver is In(0)
		if ft.NumIn() < 2 || ft.In(1) != ctxType {
			continue // not an API call (Options)
		}
		ok := ft.NumIn() == 4 && ft.IsVariadic() && ft.NumOut() == 2 && ft.Out(1) == errType &&
			ft.In(2).Kind() == reflect.Pointer && ft.In(2).Elem().PkgPath() == iamPkg && ft.In(2).Elem().Name() == m.Name+"Input" &&
			ft.Out(0).Kind() == reflect.Pointer && ft.Out(0).Elem().PkgPath() == iamPkg && ft.Out(0).Elem().Name() == m.Name+"Output"
		if !ok {
			t.Errorf("(*iam.Client).%s takes a context but is not shaped like an operation (%s); teach iamOperations its shape", m.Name, ft)
			continue
		}
		ops = append(ops, m.Name)
	}
	if len(ops) < 150 {
		t.Fatalf("discovered %d IAM operations; IAM has well over 150, so the discovery has broken", len(ops))
	}
	return ops
}

// boundaryAllowsIAMOperation is the intent, written from the design (the
// "Shape" comment on spawnInstanceBoundaryDocument), not read from the
// document: of IAM's operations, a role the boundary caps may make only the
// reads (Get*, List*), the two simulations, the two report generations, and
// the service-linked-role creation spawn's roles need. iam:PassRole is an
// action without an operation, so it is held separately.
func boundaryAllowsIAMOperation(op string) bool {
	switch op {
	case "SimulatePrincipalPolicy", "SimulateCustomPolicy",
		"GenerateCredentialReport", "GenerateServiceLastAccessedDetails",
		"CreateServiceLinkedRole":
		return true
	}
	return strings.HasPrefix(op, "Get") || strings.HasPrefix(op, "List")
}

// iamOperationErrors is the gate's verdict on doc: every IAM operation it
// admits that the intent does not (in some request: the most permissive
// reading of its conditions), and every one the intent admits that it does
// not (in every request).
func iamOperationErrors(t *testing.T, doc string) []string {
	t.Helper()
	stmts := parsePolicy(t, "the boundary", doc)
	var errs []string
	for _, op := range iamOperations(t) {
		action := "iam:" + op
		if boundaryAllowsIAMOperation(op) {
			if v := boundaryDecide(t, stmts, action, leastPermissive); v != boundaryAllowed {
				errs = append(errs, fmt.Sprintf("%s is %s, but spawn's roles need it (boundaryAllowsIAMOperation)", action, v))
			}
			continue
		}
		if v := boundaryDecide(t, stmts, action, mostPermissive); v == boundaryAllowed {
			errs = append(errs, fmt.Sprintf("%s is allowed: an IAM write a role capped by the boundary may make", action))
		}
	}
	return errs
}

// The boundary's IAM ceiling is an allowlist: every IAM operation in the SDK
// is denied unless it is a read or one of the few calls spawn's roles make,
// and those are allowed. Discovering the operations means one AWS adds (and
// the SDK picks up) is judged too, rather than allowed by omission, as an
// enumerated Deny allows it.
func TestSpawnInstanceBoundaryDeniesEveryOtherIAMOperation(t *testing.T) {
	for _, e := range iamOperationErrors(t, spawnInstanceBoundaryDocument) {
		t.Error(e)
	}
	stmts := parsePolicy(t, "the boundary", spawnInstanceBoundaryDocument)
	// iam:PassRole, an action with no operation, is admitted in some request
	// (the nested-spawn and sweep roles pass spawn's roles to EC2) and not in
	// every one: which roles, to which service, is
	// TestSpawnInstanceBoundaryPassesOnlySpawnRolesToEC2's.
	if v := boundaryDecide(t, stmts, "iam:PassRole", mostPermissive); v != boundaryAllowed {
		t.Errorf("iam:PassRole is %s in every request; the nested-spawn and sweep roles pass spawn's roles to EC2", v)
	}
	if v := boundaryDecide(t, stmts, "iam:PassRole", leastPermissive); v == boundaryAllowed {
		t.Error("iam:PassRole is allowed in every request: on any role, to any service")
	}
	// An IAM action that is in no SDK yet is outside the ceiling too.
	if v := boundaryDecide(t, stmts, "iam:SomeActionAWSAddsLater", mostPermissive); v == boundaryAllowed {
		t.Error("an IAM action the allowlist does not name is allowed")
	}
}

// Everything outside IAM stays under the ceiling, except what the explicit
// Denies refuse: --iam-policy-file workloads depend on the first, and the
// organization and account settings the boundary exists to keep out of reach
// on the second. STS is TestSpawnInstanceBoundaryDeniesAssumingAnyRole's.
func TestSpawnInstanceBoundaryKeepsTheOtherServicesAndTheirDenies(t *testing.T) {
	stmts := parsePolicy(t, "the boundary", spawnInstanceBoundaryDocument)
	for _, action := range []string{"s3:GetObject", "s3:PutObject", "ec2:RunInstances", "ec2:CreateTags", "sts:GetCallerIdentity", "fsx:CreateDataRepositoryAssociation"} {
		if v := boundaryDecide(t, stmts, action, leastPermissive); v != boundaryAllowed {
			t.Errorf("%s is %s; the ceiling must admit every service but IAM", action, v)
		}
	}
	for _, action := range []string{"organizations:DescribeOrganization", "organizations:LeaveOrganization", "account:PutAlternateContact", "account:GetAccountInformation"} {
		if v := boundaryDecide(t, stmts, action, mostPermissive); v != boundaryExplicitDeny {
			t.Errorf("%s is %s; organizations:* and account:* are denied", action, v)
		}
	}
}

// boundaryOwnAccount and boundaryOtherAccount are the capped role's account and
// another one, for requests decided by boundaryDecideRequest.
const boundaryOwnAccount, boundaryOtherAccount = "111122223333", "444455556666"

// roleARN is role name's ARN in account, at IAM's default path, the one spawn
// creates every role at.
func roleARN(account, name string) string { return "arn:aws:iam::" + account + ":role/" + name }

// passRequest is a capped role in boundaryOwnAccount passing role (an ARN) to
// service; "" is a request that carries no iam:PassedToService.
func passRequest(role, service string) evalRequest {
	single := map[string]string{"aws:principalaccount": boundaryOwnAccount}
	if service != "" {
		single["iam:passedtoservice"] = service
	}
	return evalRequest{action: "iam:PassRole", resource: role, single: single}
}

// boundaryPassCase is one iam:PassRole request and the verdict the design (the
// "Shape" comment on spawnInstanceBoundaryDocument) gives it.
type boundaryPassCase struct {
	role, service string // role is a name in boundaryOwnAccount, or a whole ARN
	want          boundaryVerdict
	why           string
}

// boundaryPassCases are the passes the design admits, every role spawn names
// to EC2, and those it refuses: any other role, and any role to another
// service. Written from the design, not read from the document.
func boundaryPassCases() []boundaryPassCase {
	perPolicy := PredictedInstanceRoleName(IAMRoleConfig{Policies: []string{"s3:ReadOnly"}})
	const ec2 = "ec2.amazonaws.com"
	ok := func(role, why string) boundaryPassCase { return boundaryPassCase{role, ec2, boundaryAllowed, why} }
	no := func(role, service, why string) boundaryPassCase {
		return boundaryPassCase{role, service, boundaryImplicitDeny, why}
	}
	return []boundaryPassCase{
		ok(SporedRoleName, "the shared default identity: the nested-spawn role passes it to a child, the sweep role to a member"),
		ok(NestedSpawnRoleName(), "the nested-spawn role passes itself to a nested child"),
		ok(perPolicy, "the sweep role passes the per-policy roles to members"),
		ok(instancerole.PoolWorkerRoleName("run-1"), "a pool worker role is in the spawn-instance-* family the sweep role passes"),
		ok(AppRoleName, "the app role is in the spawn-instance-* family the sweep role passes"),
		ok("spawnd-role", "a detached sweep may name spawnd-role, so the sweep role passes it"),

		no("Admin", ec2, "a role spawn does not name; passing it would act with its permissions, uncapped"),
		no("OrganizationAccountAccessRole", ec2, "a role spawn does not name"),
		no("my-team-role", ec2, "a role named with --iam-role: only the caller's own credentials pass it"),
		no(sweep.CrossAccountRoleName, ec2, "no capped role passes the sweep role"),
		no(instancerole.LegacyPoolWorkerRoleName("run-1"), ec2, "a pre-#1319 pool role: only the CLI passes it"),
		no(SporedRoleName+"-admin", ec2, "spored-instance-role is named exactly, not as a prefix"),
		no("x"+perPolicy, ec2, "spawn-instance-* is a prefix of the name"),
		no(roleARN(boundaryOwnAccount, "team/"+perPolicy), ec2, "spawn's roles are at the default path"),

		no(SporedRoleName, "lambda.amazonaws.com", "spawn passes its roles to EC2 only"),
		no(perPolicy, "sagemaker.amazonaws.com", "spawn passes its roles to EC2 only"),
		no(perPolicy, "ecs-tasks.amazonaws.com", "spawn passes its roles to EC2 only"),
		no(NestedSpawnRoleName(), "lambda.amazonaws.com", "spawn passes its roles to EC2 only"),
		no(SporedRoleName, "", "a pass that names no service is not a pass to EC2"),
	}
}

// passRoleErrors is the PassRole gate's verdict on doc: every boundaryPassCase
// it decides otherwise.
func passRoleErrors(t *testing.T, doc string) []string {
	t.Helper()
	stmts := parsePolicy(t, "the boundary", doc)
	var errs []string
	for _, c := range boundaryPassCases() {
		role := c.role
		if !strings.HasPrefix(role, "arn:") {
			role = roleARN(boundaryOwnAccount, role)
		}
		if v := boundaryDecideRequest(t, stmts, passRequest(role, c.service)); v != c.want {
			to := c.service
			if to == "" {
				to = "no service"
			}
			errs = append(errs, fmt.Sprintf("iam:PassRole of %s to %s is %s, want %s: %s", role, to, v, c.want, c.why))
		}
	}
	return errs
}

// A capped role may pass spawn's own instance roles, and only to EC2: the
// roles the nested-spawn and sweep roles pass, and the rest of the family they
// are in. Any other role, to EC2 or anywhere, and any of spawn's to another
// service, is outside the boundary, whatever the role's own policy grants.
func TestSpawnInstanceBoundaryPassesOnlySpawnRolesToEC2(t *testing.T) {
	for _, e := range passRoleErrors(t, spawnInstanceBoundaryDocument) {
		t.Error(e)
	}
}

// stsRequest is a capped role in boundaryOwnAccount making action on a role
// named name in account.
func stsRequest(action, account, name string) evalRequest {
	return evalRequest{action: action, resource: roleARN(account, name),
		single: map[string]string{"aws:principalaccount": boundaryOwnAccount, "aws:resourceaccount": account}}
}

// assumeRoleErrors is the STS gate's verdict on doc. Written from the design:
// a capped role assumes no role, in its own account or another, by any of
// STS's assume calls, and mints no federation token; its identity calls stay
// under the ceiling.
func assumeRoleErrors(t *testing.T, doc string) []string {
	t.Helper()
	stmts := parsePolicy(t, "the boundary", doc)
	own, other := boundaryOwnAccount, boundaryOtherAccount
	cases := []struct {
		action, account, role string
		want                  boundaryVerdict
		why                   string
	}{
		{"sts:AssumeRole", own, "Admin", boundaryExplicitDeny, "a same-account role whose trust delegates to the account"},
		{"sts:AssumeRole", own, "OrganizationAccountAccessRole", boundaryExplicitDeny, "a same-account role"},
		{"sts:AssumeRole", own, SporedRoleName, boundaryExplicitDeny, "no capped role assumes even spawn's own roles"},
		{"sts:AssumeRole", own, NestedSpawnRoleName(), boundaryExplicitDeny, "no capped role assumes even spawn's own roles"},
		{"sts:AssumeRole", own, sweep.CrossAccountRoleName, boundaryExplicitDeny, "the orchestrator, uncapped, assumes the sweep role"},
		{"sts:AssumeRole", other, "Admin", boundaryExplicitDeny, "a role in another account"},
		{"sts:AssumeRole", other, sweep.CrossAccountRoleName, boundaryExplicitDeny, "a role in another account"},
		{"sts:AssumeRoot", own, "root", boundaryExplicitDeny, "the root user of a member account"},
		{"sts:AssumeRoot", other, "root", boundaryExplicitDeny, "the root user of a member account"},
		{"sts:AssumeRoleWithWebIdentity", own, "Admin", boundaryExplicitDeny, "a request the capped role signs"},
		{"sts:AssumeRoleWithSAML", own, "Admin", boundaryExplicitDeny, "a request the capped role signs"},
		{"sts:GetWebIdentityToken", own, "Admin", boundaryExplicitDeny, "a token a role trusting the account's issuer would accept"},
		{"sts:GetDelegatedAccessToken", own, "Admin", boundaryExplicitDeny, "credentials traded for a delegation token"},
		{"sts:GetFederationToken", own, "Admin", boundaryExplicitDeny, "an STS call that returns credentials (a user's only)"},
		{"sts:GetSessionToken", own, "Admin", boundaryExplicitDeny, "an STS call that returns credentials (a user's only)"},
		{"sts:GetCallerIdentity", own, "Admin", boundaryAllowed, "spored and the CLI ask who they are"},
	}
	var errs []string
	for _, c := range cases {
		where := map[bool]string{true: "within the account", false: "into another account"}[c.account == own]
		if v := boundaryDecideRequest(t, stmts, stsRequest(c.action, c.account, c.role)); v != c.want {
			errs = append(errs, fmt.Sprintf("%s of role/%s %s is %s, want %s: %s", c.action, c.role, where, v, c.want, c.why))
		}
	}
	return errs
}

// A capped role assumes no role, in its own account or another: no spawn role
// does (every AssumeRole spawn makes is an uncapped principal's), so the
// boundary excepts none, and a same-account role whose trust delegates to the
// account is out of a capped role's reach. sts:AssumeRoot stays denied.
func TestSpawnInstanceBoundaryDeniesAssumingAnyRole(t *testing.T) {
	for _, e := range assumeRoleErrors(t, spawnInstanceBoundaryDocument) {
		t.Error(e)
	}
}

// The PassRole and STS gates can fail (CLAUDE.md, "Writing a gate", rule 1):
// schema 3, released in v0.178.0, allowed iam:PassRole on any role to any
// service and sts:AssumeRole within the account, and each gate reports those
// and only those.
func TestSpawnInstanceBoundaryPassAndAssumeGatesFailOnSchema3(t *testing.T) {
	v3, err := os.ReadFile(filepath.Join("testdata", "spawn-instance-boundary.v3.json"))
	if err != nil {
		t.Fatal(err)
	}
	if n, ok := boundaryDocumentSchema(string(v3)); !ok || n != 3 {
		t.Fatalf("the schema 3 fixture declares schema %d (%v); it has been edited", n, ok)
	}
	reported := func(errs []string) map[string]bool {
		out := map[string]bool{}
		for _, e := range errs {
			head, _, _ := strings.Cut(e, ", want")
			out[head] = true
		}
		return out
	}
	pass := reported(passRoleErrors(t, string(v3)))
	for _, want := range []string{
		"iam:PassRole of " + roleARN(boundaryOwnAccount, "Admin") + " to ec2.amazonaws.com is allowed",
		"iam:PassRole of " + roleARN(boundaryOwnAccount, "my-team-role") + " to ec2.amazonaws.com is allowed",
		"iam:PassRole of " + roleARN(boundaryOwnAccount, SporedRoleName) + " to lambda.amazonaws.com is allowed",
		"iam:PassRole of " + roleARN(boundaryOwnAccount, SporedRoleName) + " to no service is allowed",
	} {
		if !pass[want] {
			t.Errorf("the PassRole gate does not report %q under schema 3; it reported %v", want, pass)
		}
	}
	for head := range pass {
		if !strings.HasSuffix(head, " is allowed") {
			t.Errorf("the PassRole gate reports %q under schema 3, which allowed every pass", head)
		}
	}
	assume := reported(assumeRoleErrors(t, string(v3)))
	for _, want := range []string{
		"sts:AssumeRole of role/Admin within the account is allowed",
		"sts:AssumeRoleWithWebIdentity of role/Admin within the account is allowed",
		"sts:GetWebIdentityToken of role/Admin within the account is allowed",
		"sts:GetDelegatedAccessToken of role/Admin within the account is allowed",
		"sts:GetFederationToken of role/Admin within the account is allowed",
		"sts:GetSessionToken of role/Admin within the account is allowed",
	} {
		if !assume[want] {
			t.Errorf("the STS gate does not report %q under schema 3; it reported %v", want, assume)
		}
	}
	// And not what schema 3 already denied.
	for head := range assume {
		if strings.Contains(head, "into another account") || strings.HasPrefix(head, "sts:AssumeRoot ") {
			t.Errorf("the STS gate reports %q under schema 3, which denied it", head)
		}
	}
}

// The gate can fail (CLAUDE.md, "Writing a gate", rule 1): schema 1, which
// allowed "*" and denied an enumerated list, is reported for the IAM writes
// IAM's own policy simulator reported allowed under it.
func TestSpawnInstanceBoundaryIAMGateFailsOnSchema1(t *testing.T) {
	v1, err := os.ReadFile(filepath.Join("testdata", "spawn-instance-boundary.v1.json"))
	if err != nil {
		t.Fatal(err)
	}
	reported := map[string]bool{}
	for _, e := range iamOperationErrors(t, string(v1)) {
		action, _, _ := strings.Cut(e, " ")
		reported[action] = true
	}
	for _, a := range []string{
		"iam:AddUserToGroup", "iam:RemoveUserFromGroup",
		"iam:DeleteRole", "iam:DeleteUser", "iam:DeleteGroup",
		"iam:DeactivateMFADevice", "iam:DeleteLoginProfile", "iam:DeleteAccessKey",
		"iam:UploadSSHPublicKey", "iam:UploadSigningCertificate",
		"iam:UpdateAccountPasswordPolicy", "iam:DeleteOpenIDConnectProvider",
		"iam:TagInstanceProfile", "iam:UntagInstanceProfile",
	} {
		if !reported[a] {
			t.Errorf("the gate does not report %s under schema 1, which allowed it", a)
		}
	}
	// And not the writes schema 1 did deny.
	for _, a := range []string{"iam:CreateUser", "iam:PutRolePolicy", "iam:AttachRolePolicy"} {
		if reported[a] {
			t.Errorf("the gate reports %s under schema 1, which denied it", a)
		}
	}
}

// The explicit Denies are kept as defense in depth (the "Shape" comment):
// every Deny statement schema 1 carried is in this document, whole, so the
// allowlist replaced the ceiling without weakening a Deny.
func TestSpawnInstanceBoundaryKeepsSchema1sDenies(t *testing.T) {
	v1, err := os.ReadFile(filepath.Join("testdata", "spawn-instance-boundary.v1.json"))
	if err != nil {
		t.Fatal(err)
	}
	current := parsePolicy(t, "the boundary", spawnInstanceBoundaryDocument)
	denies := 0
	for _, old := range parsePolicy(t, "schema 1", string(v1)) {
		if old["Effect"] != "Deny" {
			continue
		}
		denies++
		kept := false
		for _, st := range current {
			kept = kept || reflect.DeepEqual(st, old)
		}
		if !kept {
			b, _ := json.Marshal(old)
			t.Errorf("schema 1's Deny %v is not in the boundary unchanged: %s", old["Sid"], b)
		}
	}
	if denies != 4 {
		t.Errorf("schema 1 has %d Deny statements; it had 4, so the fixture has been edited", denies)
	}
}

// What spawn writes onto the roles the boundary caps must not be shadowed by
// it: every IAM action an Allow in those roles' policies names is one the
// boundary admits. This is the guarantee that the allowlist breaks nothing
// spawn itself does from a capped role, and the check that makes widening it
// a decision: a new IAM grant on a capped role fails here until the boundary
// admits it. The roles are the ones the boundary's comment names, with the
// policies this package and its importable siblings render for them;
// cmd's pool-worker and batch-queue policies are held by
// cmd TestCappedFeatureRolesHoldNoIAMGrant. An iam:PassRole grant is judged
// per role it names and service it names (passGrantErrors), since the
// boundary admits PassRole only of some roles to one service.
func TestSpawnInstanceBoundaryAllowsTheIAMGrantsOfTheRolesItCaps(t *testing.T) {
	roles := cappedRolePolicies(t)
	boundary := parsePolicy(t, "the boundary", spawnInstanceBoundaryDocument)
	seen := map[string]bool{}
	passers := 0
	for role, doc := range roles {
		stmts := parsePolicy(t, role, doc)
		passes := false
		for _, st := range stmts {
			if st["Effect"] != "Allow" {
				continue
			}
			if _, ok := st["NotAction"]; ok {
				t.Errorf("%s: an Allow with NotAction; name the actions, so this check can see its IAM grants", role)
			}
			for _, a := range asStrings(st["Action"]) {
				if !strings.HasPrefix(strings.ToLower(a), "iam:") {
					continue
				}
				seen[a] = true
				if strings.ContainsAny(a, "*?") {
					t.Errorf("%s grants %s, a wildcard over IAM; name the actions", role, a)
					continue
				}
				if strings.EqualFold(a, "iam:PassRole") {
					passes = true
					for _, e := range passGrantErrors(t, boundary, role, stmts, st) {
						t.Error(e)
					}
					continue
				}
				if v := boundaryDecide(t, boundary, a, leastPermissive); v != boundaryAllowed {
					t.Errorf("%s grants %s, which the boundary capping it makes %s: either the role does not need it, "+
						"or the boundary's IAM allowlist must admit it, deliberately (spawnInstanceBoundaryDocument)", role, a, v)
				}
			}
		}
		if passes {
			passers++
		}
	}
	// The discovery found the two IAM grants spawn's capped roles hold today,
	// and the two roles that pass (nested spawn, the sweep role).
	for _, a := range []string{"iam:PassRole", "iam:CreateServiceLinkedRole"} {
		if !seen[a] {
			t.Errorf("no capped role's policy grants %s, which the nested-spawn, sweep and spored roles do: the discovery has broken", a)
		}
	}
	if passers < 2 {
		t.Errorf("%d capped roles' policies grant iam:PassRole; the nested-spawn and sweep roles both do: the discovery has broken", passers)
	}
}

// cappedRolePolicies is every policy document spawn writes onto a role the
// boundary caps, that this package can render, bound to testAccount: the
// roles the boundary's comment names. cmd's pool-worker and batch-queue
// policies are held by cmd TestCappedFeatureRolesHoldNoIAMGrant.
func cappedRolePolicies(t *testing.T) map[string]string {
	t.Helper()
	sweepDoc, err := SweepCrossAccountPolicyDocument(testAccount)
	if err != nil {
		t.Fatal(err)
	}
	app, err := appRolePolicyDoc(testAccount)
	if err != nil {
		t.Fatal(err)
	}
	roles := map[string]string{
		"spawn-instance-* (spored baseline)":        (&Client{}).sporedBaselinePolicyDoc(),
		"spored-instance-role":                      sporedDCVRolePolicy,
		"spawn-instance-nested-* (nested spawn)":    nestedSpawnPolicyDoc(),
		"spawn-instance-nested-* (nested baseline)": (&Client{}).nestedSpawnBaselinePolicyDoc(),
		"spawn-instance-app":                        app,
		"SpawnSweepCrossAccountRole":                sweepDoc,
		"task role (taskiam.TaskRunPolicyFor)":      taskiam.TaskRunPolicyFor([]string{"in"}, []string{"out"}, "results", []string{"rw"}, "staging"),
		"pipeline stage (pipeline.StageDataPolicy)": pipeline.StageDataPolicy("bucket", "prefix"),
	}
	for role, doc := range roles {
		bound, err := bindPolicyAccount(doc, testAccount)
		if err != nil {
			t.Fatalf("%s: %v", role, err)
		}
		roles[role] = bound
	}
	return roles
}

// passGrantServices is the services an iam:PassRole Allow passes to: the
// values of its StringEquals iam:PassedToService, or nil when it names none,
// which is a grant to pass to any service.
func passGrantServices(t *testing.T, role string, st policyStatement) []string {
	t.Helper()
	cond, _ := st["Condition"].(map[string]interface{})
	for op, body := range cond {
		for key, v := range body.(map[string]interface{}) {
			if !strings.EqualFold(key, "iam:PassedToService") {
				continue
			}
			if op != "StringEquals" {
				t.Fatalf("%s: iam:PassRole is conditioned on %s %s; this check models StringEquals only", role, op, key)
			}
			return asStrings(v)
		}
	}
	return nil
}

// passGrantErrors judges one iam:PassRole Allow of a capped role against the
// boundary: every role its Resource names (a wildcard stood in for by a
// sample name), passed to every service it names, that the role's own policy
// (stmts, its Denies included) allows, the boundary must allow too. A grant
// that names no service grants passes the boundary refuses, so it is reported
// as such, and so is one this check cannot sample: a NotResource, or no
// Resource at all.
func passGrantErrors(t *testing.T, boundary []policyStatement, role string, stmts []policyStatement, st policyStatement) []string {
	t.Helper()
	if _, ok := st["NotResource"]; ok {
		return []string{fmt.Sprintf("%s grants iam:PassRole with a NotResource, a pass of every role it does not name; "+
			"name the roles it passes, so the boundary can be judged against them", role)}
	}
	if len(asStrings(st["Resource"])) == 0 {
		return []string{fmt.Sprintf("%s grants iam:PassRole with no Resource; name the roles it passes", role)}
	}
	services := passGrantServices(t, role, st)
	if len(services) == 0 {
		return []string{fmt.Sprintf("%s grants iam:PassRole with no iam:PassedToService condition, a pass to any service; "+
			"the boundary admits passes to EC2 only: condition the grant on the service it passes to", role)}
	}
	var errs []string
	for _, res := range asStrings(st["Resource"]) {
		sample := strings.ReplaceAll(res, "*", "abc12345")
		for _, svc := range services {
			req := passRequest(sample, svc)
			if !policyAllows(t, stmts, req) {
				continue // the role's own policy denies this sample (the sweep role's nested Deny)
			}
			if v := boundaryDecideRequest(t, boundary, req); v != boundaryAllowed {
				errs = append(errs, fmt.Sprintf("%s may pass %s to %s, which the boundary capping it makes %s: either the role "+
					"does not pass it, or the boundary's PassRole statement must admit it, deliberately "+
					"(spawnInstanceBoundaryDocument)", role, sample, svc, v))
			}
		}
	}
	return errs
}

// The evaluator matches a Resource as IAM does, case sensitive, and an action
// without regard to case; and passGrantErrors reports a PassRole grant it
// cannot sample (a NotResource, no Resource) instead of passing it.
func TestBoundaryEvaluatorMatchingAndUnsampledPassGrants(t *testing.T) {
	if globMatch("arn:aws:iam::*:role/spawn-instance-*", "arn:aws:iam::111122223333:role/Spawn-Instance-x") {
		t.Error("a Resource pattern matched an ARN of another case; IAM matches ARNs case sensitive")
	}
	if !globMatch("arn:aws:iam::*:role/spawn-instance-*", "arn:aws:iam::111122223333:role/spawn-instance-x") {
		t.Error("a Resource pattern did not match an ARN it covers")
	}
	if !actionMatch("IAM:passrole", "iam:PassRole") || !actionMatch("sts:Assume*", "STS:ASSUMEROLE") {
		t.Error("an action pattern did not match another case; IAM matches actions without regard to case")
	}

	boundary := parsePolicy(t, "the boundary", spawnInstanceBoundaryDocument)
	ec2 := map[string]interface{}{"StringEquals": map[string]interface{}{"iam:PassedToService": "ec2.amazonaws.com"}}
	for name, st := range map[string]policyStatement{
		"NotResource": {"Effect": "Allow", "Action": "iam:PassRole", "NotResource": "arn:aws:iam::*:role/Admin", "Condition": ec2},
		"no Resource": {"Effect": "Allow", "Action": "iam:PassRole", "Condition": ec2},
	} {
		if errs := passGrantErrors(t, boundary, "a role", []policyStatement{st}, st); len(errs) != 1 {
			t.Errorf("a PassRole grant with %s: %d errors %v, want 1", name, len(errs), errs)
		}
	}
}

// The passes spawn makes from a capped role, by name, are each allowed by the
// role's own policy and by the boundary: the nested-spawn role passes
// spored-instance-role and itself to a child (cmd nestedChildProfile), and the
// sweep role passes spored-instance-role, spawnd-role and the spawn-instance-*
// family to a member (cmd orchestratorPassableProfiles), all to EC2 (the
// "Shape" comment on spawnInstanceBoundaryDocument).
// TestSpawnInstanceBoundaryAllowsTheIAMGrantsOfTheRolesItCaps derives them
// from the policies; this pins the ones the code passes.
func TestSpawnInstanceBoundaryAdmitsEveryPassACappedRoleMakes(t *testing.T) {
	roles := cappedRolePolicies(t)
	boundary := parsePolicy(t, "the boundary", spawnInstanceBoundaryDocument)
	perPolicy := PredictedInstanceRoleName(IAMRoleConfig{Policies: []string{"s3:ReadOnly"}})
	for _, c := range []struct {
		passer string
		passes []string
	}{
		{"spawn-instance-nested-* (nested spawn)", []string{SporedRoleName, NestedSpawnRoleName()}},
		{"SpawnSweepCrossAccountRole", []string{SporedRoleName, "spawnd-role", perPolicy,
			instancerole.PoolWorkerRoleName("run-1"), AppRoleName}},
	} {
		doc, ok := roles[c.passer]
		if !ok {
			t.Fatalf("no policy for %s", c.passer)
		}
		stmts := parsePolicy(t, c.passer, doc)
		for _, name := range c.passes {
			req := passRequest(roleARN(testAccount, name), "ec2.amazonaws.com")
			req.single["aws:principalaccount"] = testAccount
			if !policyAllows(t, stmts, req) {
				t.Errorf("%s's own policy does not let it pass %s to EC2, which spawn does", c.passer, name)
			}
			if v := boundaryDecideRequest(t, boundary, req); v != boundaryAllowed {
				t.Errorf("%s passes %s to EC2, which the boundary capping it makes %s", c.passer, name, v)
			}
		}
	}
}

// A boundary whose document is an older schema's (1, which declares none, or
// 3, the last released) is stale: spawn doctor and spawn launch --dry-run read
// it so (boundaryStatus), not as newer, and spawn setup-account writes this
// spawn's as a new default version, without touching the policy's name or ARN.
func TestOlderBoundaryIsStaleAndUpgraded(t *testing.T) {
	for _, c := range []struct {
		fixture string
		schema  int
	}{
		{"spawn-instance-boundary.v1.json", 0},
		{"spawn-instance-boundary.v3.json", 3},
	} {
		t.Run(c.fixture, func(t *testing.T) {
			old, err := os.ReadFile(filepath.Join("testdata", c.fixture))
			if err != nil {
				t.Fatal(err)
			}
			arn := spawnInstanceBoundaryARN("aws", testAccount)
			present := map[string]*types.Policy{arn: {DefaultVersionId: aws.String("v1")}}
			s, err := boundaryStatus(context.Background(), &fakeSetupIAM{policies: present, documents: map[string]string{arn: string(old)}}, "aws", testAccount)
			if err != nil || !s.Exists || s.Matches == nil || *s.Matches || s.Current() || s.Newer() || s.Schema != c.schema {
				t.Fatalf("a %s boundary reads as %+v, %v; want existing, not current, not newer, schema %d", c.fixture, s, err, c.schema)
			}

			f := newBoundaryFake()
			f.policyExists = true
			f.versions = []types.PolicyVersion{{VersionId: aws.String("v1"), IsDefaultVersion: true}}
			f.docs["v1"] = string(old)
			out, err := EnsureSpawnInstanceBoundary(context.Background(), f, testAccount, noWarnB(t))
			if err != nil || !out.Updated || out.Newer || out.ARN != arn || out.DeployedSchema != c.schema {
				t.Fatalf("setup-account on a %s boundary: %+v, %v; want Updated from schema %d at %s", c.fixture, out, err, c.schema, arn)
			}
			if got := f.defaultVersion(); got != "v2" || f.docs[got] != spawnInstanceBoundaryDocument {
				t.Errorf("the default version is %s; want v2 holding this spawn's document", got)
			}
			if _, ok := f.docs["v1"]; !ok {
				t.Error("the old version was deleted although it was under the five-version cap")
			}
			// Re-running is a no-op.
			if out, err := EnsureSpawnInstanceBoundary(context.Background(), f, testAccount, noWarnB(t)); err != nil || !out.Unchanged {
				t.Errorf("a second setup-account: %+v, %v; want Unchanged", out, err)
			}
		})
	}
}

// IAM limits a customer-managed policy to 6,144 characters, whitespace not
// counted: past it, CreatePolicy and CreatePolicyVersion fail and
// setup-account cannot roll the boundary out.
func TestSpawnInstanceBoundaryFitsTheManagedPolicyLimit(t *testing.T) {
	n := 0
	for _, r := range spawnInstanceBoundaryDocument {
		if !unicode.IsSpace(r) {
			n++
		}
	}
	if n > 6144 {
		t.Errorf("the boundary is %d characters without whitespace; IAM's managed-policy limit is 6,144", n)
	}
}

// boundaryIAMAllowlist is the boundary's IAM allowlist, pinned, each action
// with why a capped role may make it. It is written down here, not read from
// the document, so that adding an action — one with an SDK operation, which
// TestSpawnInstanceBoundaryDeniesEveryOtherIAMOperation would also judge, or a
// permission-only one, which no SDK enumeration can see — fails until it is
// added here with its reason. iam:PassRole is not in it: it has a statement
// of its own (boundaryPassableRoles).
var boundaryIAMAllowlist = map[string]string{
	"iam:Get*":                               "read-only (iam:GetContextKeysFor* among them)",
	"iam:List*":                              "read-only",
	"iam:SimulatePrincipalPolicy":            "a read-only evaluation (spawn doctor, spawn launch --dry-run)",
	"iam:SimulateCustomPolicy":               "a read-only evaluation",
	"iam:GenerateCredentialReport":           "starts a report a Get* call reads; changes nothing",
	"iam:GenerateServiceLastAccessedDetails": "starts a report a Get* call reads; changes nothing",
	"iam:CreateServiceLinkedRole":            "an account's first FSx data-repository association and first Spot launch",
}

// boundaryPassableRoles is the Resource of the boundary's iam:PassRole
// statement, pinned, each with why a capped role may pass it. The names are
// built from the constants spawn names its roles with, so a rename fails here
// until the boundary follows it.
var boundaryPassableRoles = map[string]string{
	"arn:aws:iam::*:role/" + SporedRoleName: "the shared default identity: the nested-spawn role passes it to a " +
		"child, the sweep role to a member",
	"arn:aws:iam::*:role/" + instancerole.NamePrefix + "*": "the family spawn names its own instance roles in: the " +
		"sweep role passes the per-policy roles, and the nested-spawn role (" + NestedSpawnRolePrefix + "*) itself",
	"arn:aws:iam::*:role/spawnd-role": "scripts/setup-spawnd-iam-role.sh's role, which a detached sweep may name, " +
		"so the sweep role passes it",
}

// boundaryDeniedSTS is the Action of the boundary's
// DenyAssumingRolesAndMintingFederationTokens, pinned: every STS call that
// assumes a role, or returns credentials or a token, none of which a spawn
// role makes. sts:GetFederationToken and sts:GetSessionToken are a user's
// only, so STS refuses them to a role already; they are named so the
// statement covers its whole kind.
var boundaryDeniedSTS = map[string]bool{
	"sts:AssumeRole":                true,
	"sts:AssumeRoleWithWebIdentity": true,
	"sts:AssumeRoleWithSAML":        true,
	"sts:GetWebIdentityToken":       true,
	"sts:GetDelegatedAccessToken":   true,
	"sts:GetFederationToken":        true,
	"sts:GetSessionToken":           true,
}

// boundaryPassCondition is the Condition of the boundary's iam:PassRole
// statement, pinned: every pass spawn makes from a capped role is to EC2.
const boundaryPassCondition = `{"StringEquals":{"iam:PassedToService":"ec2.amazonaws.com"}}`

// The boundary's Allows are exactly three: the ceiling of every service but
// IAM and the pinned IAM allowlist, both on "*" and unconditioned, and the
// iam:PassRole statement, of the pinned roles to EC2 only. Any other Allow, or
// any change to one of them, fails here.
func TestSpawnInstanceBoundaryIAMAllowlistIsPinned(t *testing.T) {
	ceilingSid := fmt.Sprintf("%s%dCeilingEveryServiceButIAM", boundarySchemaSidPrefix, spawnInstanceBoundarySchema)
	sawCeiling, sawAllowlist, sawPass := false, false, false
	for _, st := range parsePolicy(t, "the boundary", spawnInstanceBoundaryDocument) {
		if st["Effect"] != "Allow" {
			continue
		}
		sid, _ := st["Sid"].(string)
		if _, ok := st["NotResource"]; ok {
			t.Errorf("Allow %s has a NotResource", sid)
		}
		if sid == "AllowPassingOnlySpawnInstanceRolesToEC2" {
			sawPass = true
			if a := asStrings(st["Action"]); st["NotAction"] != nil || len(a) != 1 || a[0] != "iam:PassRole" {
				t.Errorf("the PassRole statement is Action %v NotAction %v, want exactly Action [\"iam:PassRole\"]", st["Action"], st["NotAction"])
			}
			got := map[string]bool{}
			for _, r := range asStrings(st["Resource"]) {
				got[r] = true
				if _, ok := boundaryPassableRoles[r]; !ok {
					t.Errorf("the PassRole statement admits %s, which is not pinned: if a capped role passes it, add it to "+
						"boundaryPassableRoles with the reason, and to the Shape comment", r)
				}
			}
			for r, why := range boundaryPassableRoles {
				if !got[r] {
					t.Errorf("the PassRole statement no longer admits %s (pinned: %s)", r, why)
				}
			}
			cond, _ := json.Marshal(st["Condition"])
			if string(cond) != boundaryPassCondition {
				t.Errorf("the PassRole statement's Condition is %s, want %s", cond, boundaryPassCondition)
			}
			continue
		}
		if _, ok := st["Condition"]; ok {
			t.Errorf("Allow %s has a Condition; the boundary's Allows but PassRole's are unconditioned", sid)
		}
		if res := asStrings(st["Resource"]); len(res) != 1 || res[0] != "*" {
			t.Errorf("Allow %s has Resource %v, want \"*\"", sid, st["Resource"])
		}
		switch sid {
		case ceilingSid:
			sawCeiling = true
			if na := asStrings(st["NotAction"]); st["Action"] != nil || len(na) != 1 || na[0] != "iam:*" {
				t.Errorf("the ceiling is Action %v NotAction %v, want exactly NotAction [\"iam:*\"]", st["Action"], st["NotAction"])
			}
		case "AllowIAMReadsAndTheCallsSpawnRolesMake":
			sawAllowlist = true
			if _, ok := st["NotAction"]; ok {
				t.Error("the IAM allowlist uses NotAction")
			}
			got := map[string]bool{}
			for _, a := range asStrings(st["Action"]) {
				got[a] = true
				if _, ok := boundaryIAMAllowlist[a]; !ok {
					t.Errorf("the IAM allowlist admits %s, which is not pinned: if a capped role needs it, add it to "+
						"boundaryIAMAllowlist with the reason, and to the Shape comment", a)
				}
			}
			for a := range boundaryIAMAllowlist {
				if !got[a] {
					t.Errorf("the IAM allowlist no longer admits %s (pinned: %s)", a, boundaryIAMAllowlist[a])
				}
			}
		default:
			t.Errorf("Allow %s is neither the ceiling, the IAM allowlist nor the PassRole statement; the boundary has exactly those three", sid)
		}
	}
	if !sawCeiling || !sawAllowlist || !sawPass {
		t.Errorf("the boundary lacks the ceiling (%v), the IAM allowlist (%v) or the PassRole statement (%v)", sawCeiling, sawAllowlist, sawPass)
	}
}

// The document declares its schema, the number spawnInstanceBoundarySchema
// says, where IAM keeps it (the ceiling's Sid); schema 1 declares none; and
// the reading works on the URL-encoded form GetPolicyVersion returns.
func TestSpawnInstanceBoundaryDeclaresItsSchema(t *testing.T) {
	if n, ok := boundaryDocumentSchema(spawnInstanceBoundaryDocument); !ok || n != spawnInstanceBoundarySchema {
		t.Errorf("the document declares schema %d (%v); spawnInstanceBoundarySchema is %d: bump both together", n, ok, spawnInstanceBoundarySchema)
	}
	if n, ok := boundaryDocumentSchema(url.QueryEscape(spawnInstanceBoundaryDocument)); !ok || n != spawnInstanceBoundarySchema {
		t.Errorf("the URL-encoded document declares %d (%v), want %d", n, ok, spawnInstanceBoundarySchema)
	}
	v1, err := os.ReadFile(filepath.Join("testdata", "spawn-instance-boundary.v1.json"))
	if err != nil {
		t.Fatal(err)
	}
	if n, ok := boundaryDocumentSchema(string(v1)); ok {
		t.Errorf("schema 1 declares schema %d; it declares none", n)
	}
	for doc, want := range map[string]int{
		`{"Statement":{"Sid":"BoundarySchema7CeilingX","Effect":"Allow","NotAction":"iam:*","Resource":"*"}}`: 7,
		`{"Statement":[{"Sid":"BoundarySchema4Ceiling"},{"Sid":"BoundarySchema12Other"}]}`:                    12,
		`{"Statement":[{"Sid":"BoundarySchema0Ceiling"},{"Sid":"BoundarySchemaXCeiling"}]}`:                   0,
		`not json`: 0,
	} {
		if n, _ := boundaryDocumentSchema(doc); n != want {
			t.Errorf("boundaryDocumentSchema(%s) = %d, want %d", doc, n, want)
		}
	}
}

// newerBoundaryDocument is this spawn's document as a newer spawn would
// write it: one schema up, and different.
func newerBoundaryDocument(t *testing.T) string {
	t.Helper()
	mine := fmt.Sprintf("%s%dCeiling", boundarySchemaSidPrefix, spawnInstanceBoundarySchema)
	newer := fmt.Sprintf("%s%dCeiling", boundarySchemaSidPrefix, spawnInstanceBoundarySchema+1)
	if !strings.Contains(spawnInstanceBoundaryDocument, mine) {
		t.Fatalf("the document has no %s Sid", mine)
	}
	return strings.Replace(spawnInstanceBoundaryDocument, mine, newer, 1)
}

// No downgrade: setup-account leaves a boundary a newer spawn wrote as it is,
// writing, pruning and deleting nothing, and says so; spawn doctor and spawn
// launch --dry-run read it as newer, not as one to replace.
func TestSpawnInstanceBoundaryRefusesToReplaceANewerSchema(t *testing.T) {
	newer := newerBoundaryDocument(t)
	f := newBoundaryFake()
	f.policyExists = true
	f.versions = []types.PolicyVersion{
		{VersionId: aws.String("v1")}, {VersionId: aws.String("v2")}, {VersionId: aws.String("v3")},
		{VersionId: aws.String("v4")}, {VersionId: aws.String("v5"), IsDefaultVersion: true},
	}
	for _, id := range []string{"v1", "v2", "v3", "v4"} {
		f.docs[id] = spawnInstanceBoundaryDocument
	}
	f.docs["v5"] = url.QueryEscape(newer) // as GetPolicyVersion returns it
	var warned []string
	out, err := EnsureSpawnInstanceBoundary(context.Background(), f, testAccount, func(s string) { warned = append(warned, s) })
	if err != nil {
		t.Fatal(err)
	}
	if !out.Newer || out.Updated || out.Unchanged || out.Pruned != 0 || out.DeployedSchema != spawnInstanceBoundarySchema+1 {
		t.Errorf("a newer boundary: %+v; want Newer at schema %d, nothing written", out, spawnInstanceBoundarySchema+1)
	}
	for _, c := range f.calls {
		if c == "CreatePolicyVersion" || strings.HasPrefix(c, "DeletePolicyVersion") {
			t.Errorf("a newer boundary was written to (%s); calls %v", c, f.calls)
		}
	}
	if f.defaultVersion() != "v5" || len(f.versions) != 5 {
		t.Errorf("the newer boundary's versions changed: default %s, %d versions", f.defaultVersion(), len(f.versions))
	}
	if len(warned) != 1 || !strings.Contains(warned[0], "newer spawn") {
		t.Errorf("warnings %q; want one saying a newer spawn wrote it", warned)
	}

	arn := spawnInstanceBoundaryARN("aws", testAccount)
	present := map[string]*types.Policy{arn: {DefaultVersionId: aws.String("v5")}}
	s, err := boundaryStatus(context.Background(), &fakeSetupIAM{policies: present, documents: map[string]string{arn: url.QueryEscape(newer)}}, "aws", testAccount)
	if err != nil || !s.Newer() || s.Current() || s.Schema != spawnInstanceBoundarySchema+1 {
		t.Errorf("a newer boundary reads as %+v (newer %v), %v; want newer, not current", s, s.Newer(), err)
	}
	// And the boundary this spawn writes is neither, nor is schema 1.
	mine, _ := boundaryStatus(context.Background(), &fakeSetupIAM{policies: present, documents: map[string]string{arn: spawnInstanceBoundaryDocument}}, "aws", testAccount)
	if mine.Newer() || !mine.Current() || mine.Schema != spawnInstanceBoundarySchema {
		t.Errorf("this spawn's boundary reads as %+v (newer %v); want current at schema %d", mine, mine.Newer(), spawnInstanceBoundarySchema)
	}
}
