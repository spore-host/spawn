package lastmilespawn

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/iam"
	iamtypes "github.com/aws/aws-sdk-go-v2/service/iam/types"
	"github.com/aws/aws-sdk-go-v2/service/lambda"
	lambdatypes "github.com/aws/aws-sdk-go-v2/service/lambda/types"
	"github.com/aws/aws-sdk-go-v2/service/scheduler"
	schedulertypes "github.com/aws/aws-sdk-go-v2/service/scheduler/types"
	"github.com/spore-host/libs/footprint"
	"github.com/spore-host/libs/lifecycle"
	"github.com/spore-host/libs/permission"
	"github.com/spore-host/libs/tags"

	fs "github.com/spore-host/spawn/pkg/footprintspawn"
	"github.com/spore-host/spawn/pkg/reaperdeploy"
	"github.com/spore-host/spawn/pkg/teardown"
)

var regions = []string{"us-east-1", "us-west-2"}

func managed() map[string]string { return map[string]string{tags.ManagedBy: string(tags.ToolSpawn)} }

func TestResidueIsTheReapersTeardownLeftovers(t *testing.T) {
	res := Residue(testAccount, regions)
	role := reaperdeploy.TeardownInvokeRoleARN(testAccount)
	want := map[string]string{role: fs.RegionGlobal}
	for _, r := range regions {
		want[reaperdeploy.TeardownScheduleGroupARN(r, testAccount)] = r
	}
	got := map[string]string{}
	for _, r := range res {
		got[r.ARN] = r.Region
		if ok, why := footprint.Deletable(r, tags.ToolSpawn, Patterns()); !ok {
			t.Errorf("%s would be kept by spawn's own guard: %s", r.ARN, why)
		}
		if tags.IsService(r.Tags) || r.Tags[tags.Role] != "" {
			t.Errorf("%s carries %s: the residue is never the service", r.ARN, tags.Role)
		}
		if r.Name == lifecycle.TableName {
			t.Errorf("%s: the suite's table is lastmile's to report, not spawn's residue", r.ARN)
		}
		switch r.Type {
		case TypeScheduleGroup:
			if !reflect.DeepEqual(r.DependsOn, []string{role}) {
				t.Errorf("%s DependsOn %v, want the invoke role, so a group still holding a job keeps it", r.ARN, r.DependsOn)
			}
		case fs.TypeRole:
			if r.Name != "spawn-reaper-teardown-invoke" {
				t.Errorf("role %q", r.Name)
			}
		default:
			t.Errorf("unexpected residue type %s", r.Type)
		}
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("Residue = %v, want %v", got, want)
	}
	// Patterns are spawn's teardown patterns plus the residue's two names,
	// and nothing else spawn's teardown does not register.
	p := Patterns()
	if len(p) != len(fs.Patterns)+2 || !reflect.DeepEqual(p[:len(fs.Patterns)], fs.Patterns) {
		t.Errorf("Patterns = %d entries, want footprintspawn.Patterns and two", len(p))
	}
	other := footprint.Resource{Type: fs.TypeRole, Name: "spawn-reaper-teardown-invoke-2", Ownership: footprint.OwnershipTagged,
		Class: footprint.ClassResidue, Tags: managed()}
	if ok, _ := footprint.Deletable(other, tags.ToolSpawn, p); ok {
		t.Error("the residue pattern matches more than the invoke role's exact name")
	}
}

// ---- fakes -----------------------------------------------------------------

type iamFake struct {
	mu       sync.Mutex
	roles    map[string]map[string]string // name -> tags
	inline   map[string][]string          // role -> inline policy names
	attached map[string][]string          // role -> managed policy ARNs
	err      map[string]error             // GetRole's, by role name
	listErr  error                        // ListRolePolicies' and ListAttachedRolePolicies'
	// delErr are the deletes' errors, by call ("DeleteRole",
	// "DeleteRolePolicy"); probeErr, the probes' (a role name ProbeName
	// made).
	delErr   map[string]error
	probeErr error
	n        int
	calls    []string // every delete and probe, "DeleteRole <role>"
}

func noSuchEntity(what string) error {
	return &iamtypes.NoSuchEntityException{Message: aws.String("no " + what)}
}

func (f *iamFake) GetRole(_ context.Context, in *iam.GetRoleInput, _ ...func(*iam.Options)) (*iam.GetRoleOutput, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.n++
	name := aws.ToString(in.RoleName)
	if err := f.err[name]; err != nil {
		return nil, err
	}
	t, ok := f.roles[name]
	if !ok {
		return nil, noSuchEntity("role " + name)
	}
	var ts []iamtypes.Tag
	for k, v := range t {
		ts = append(ts, iamtypes.Tag{Key: aws.String(k), Value: aws.String(v)})
	}
	return &iam.GetRoleOutput{Role: &iamtypes.Role{RoleName: aws.String(name), Tags: ts}}, nil
}

func (f *iamFake) ListRolePolicies(_ context.Context, in *iam.ListRolePoliciesInput, _ ...func(*iam.Options)) (*iam.ListRolePoliciesOutput, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.n++
	if f.listErr != nil {
		return nil, f.listErr
	}
	name := aws.ToString(in.RoleName)
	if _, ok := f.roles[name]; !ok {
		return nil, noSuchEntity("role " + name)
	}
	return &iam.ListRolePoliciesOutput{PolicyNames: append([]string(nil), f.inline[name]...)}, nil
}

func (f *iamFake) ListAttachedRolePolicies(_ context.Context, in *iam.ListAttachedRolePoliciesInput, _ ...func(*iam.Options)) (*iam.ListAttachedRolePoliciesOutput, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.n++
	if f.listErr != nil {
		return nil, f.listErr
	}
	name := aws.ToString(in.RoleName)
	if _, ok := f.roles[name]; !ok {
		return nil, noSuchEntity("role " + name)
	}
	out := &iam.ListAttachedRolePoliciesOutput{}
	for _, a := range f.attached[name] {
		out.AttachedPolicies = append(out.AttachedPolicies, iamtypes.AttachedPolicy{PolicyArn: aws.String(a)})
	}
	return out, nil
}

// write is a delete or its probe: a probe name answers probeErr or
// NoSuchEntity; a real one delErr[call], or else what do says.
func (f *iamFake) write(call, role string, do func() error) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, call+" "+role)
	if permission.IsProbeName(role) {
		if f.probeErr != nil {
			return f.probeErr
		}
		return noSuchEntity("role " + role)
	}
	if err := f.delErr[call]; err != nil {
		return err
	}
	return do()
}

func (f *iamFake) DeleteRolePolicy(_ context.Context, in *iam.DeleteRolePolicyInput, _ ...func(*iam.Options)) (*iam.DeleteRolePolicyOutput, error) {
	role, policy := aws.ToString(in.RoleName), aws.ToString(in.PolicyName)
	return &iam.DeleteRolePolicyOutput{}, f.write("DeleteRolePolicy", role, func() error {
		for i, p := range f.inline[role] {
			if p == policy {
				f.inline[role] = append(f.inline[role][:i:i], f.inline[role][i+1:]...)
				return nil
			}
		}
		return noSuchEntity("policy " + policy)
	})
}

func (f *iamFake) DeleteRole(_ context.Context, in *iam.DeleteRoleInput, _ ...func(*iam.Options)) (*iam.DeleteRoleOutput, error) {
	role := aws.ToString(in.RoleName)
	return &iam.DeleteRoleOutput{}, f.write("DeleteRole", role, func() error {
		if _, ok := f.roles[role]; !ok {
			return noSuchEntity("role " + role)
		}
		if len(f.inline[role])+len(f.attached[role]) > 0 {
			return &iamtypes.DeleteConflictException{Message: aws.String("the role has policies")}
		}
		delete(f.roles, role)
		return nil
	})
}

// deleted are the real (not probe) deletes made, in order.
func (f *iamFake) deleted() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []string
	for _, c := range f.calls {
		if !permission.IsProbeName(c[strings.LastIndexByte(c, ' ')+1:]) {
			out = append(out, c)
		}
	}
	return out
}

// lambdaFake is GetFunction in each region: deployed[region] says whether
// the reaper's function is there, err[region] fails the read.
type lambdaFake struct {
	mu       sync.Mutex
	deployed map[string]bool
	err      map[string]error
	delay    time.Duration
	asked    []string
}

func (f *lambdaFake) in(region string) LambdaAPI { return lambdaIn{f, region} }

type lambdaIn struct {
	f      *lambdaFake
	region string
}

func (l lambdaIn) GetFunction(ctx context.Context, in *lambda.GetFunctionInput, _ ...func(*lambda.Options)) (*lambda.GetFunctionOutput, error) {
	f := l.f
	if f.delay > 0 {
		select {
		case <-time.After(f.delay):
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.asked = append(f.asked, l.region)
	if aws.ToString(in.FunctionName) != reaperdeploy.FunctionName {
		return nil, errors.New("asked for another function")
	}
	if err := f.err[l.region]; err != nil {
		return nil, err
	}
	if f.deployed[l.region] {
		return &lambda.GetFunctionOutput{}, nil
	}
	return nil, &lambdatypes.ResourceNotFoundException{Message: aws.String("no function")}
}

type schedFake struct {
	mu       sync.Mutex
	exists   bool
	deleting bool
	tags     map[string]string
	jobs     []string
	getErr   error
	tagErr   error
	listErr  error
	delErr   error
	probeErr error
	n        int
	calls    []string // DeleteScheduleGroup's, "<group>"
}

func (f *schedFake) count() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.n++
}

func (f *schedFake) GetScheduleGroup(_ context.Context, in *scheduler.GetScheduleGroupInput, _ ...func(*scheduler.Options)) (*scheduler.GetScheduleGroupOutput, error) {
	f.count()
	if f.getErr != nil {
		return nil, f.getErr
	}
	if !f.exists || aws.ToString(in.Name) != reaperdeploy.TeardownScheduleGroup {
		return nil, &schedulertypes.ResourceNotFoundException{Message: aws.String("no group")}
	}
	out := &scheduler.GetScheduleGroupOutput{Name: in.Name, State: schedulertypes.ScheduleGroupStateActive}
	if f.deleting {
		out.State = schedulertypes.ScheduleGroupStateDeleting
	}
	return out, nil
}

func (f *schedFake) DeleteScheduleGroup(_ context.Context, in *scheduler.DeleteScheduleGroupInput, _ ...func(*scheduler.Options)) (*scheduler.DeleteScheduleGroupOutput, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	name := aws.ToString(in.Name)
	f.calls = append(f.calls, name)
	notFound := &schedulertypes.ResourceNotFoundException{Message: aws.String("no group " + name)}
	switch {
	case permission.IsProbeName(name) && f.probeErr != nil:
		return nil, f.probeErr
	case permission.IsProbeName(name):
		return nil, notFound
	case name != reaperdeploy.TeardownScheduleGroup:
		return nil, errors.New("deleted another group")
	case f.delErr != nil:
		return nil, f.delErr
	case !f.exists:
		return nil, notFound
	}
	f.exists, f.jobs = false, nil
	return &scheduler.DeleteScheduleGroupOutput{}, nil
}

// deleted are the real (not probe) group deletes made.
func (f *schedFake) deleted() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []string
	for _, c := range f.calls {
		if !permission.IsProbeName(c) {
			out = append(out, c)
		}
	}
	return out
}

func (f *schedFake) ListTagsForResource(context.Context, *scheduler.ListTagsForResourceInput, ...func(*scheduler.Options)) (*scheduler.ListTagsForResourceOutput, error) {
	f.count()
	if f.tagErr != nil {
		return nil, f.tagErr
	}
	var ts []schedulertypes.Tag
	for k, v := range f.tags {
		ts = append(ts, schedulertypes.Tag{Key: aws.String(k), Value: aws.String(v)})
	}
	return &scheduler.ListTagsForResourceOutput{Tags: ts}, nil
}

func (f *schedFake) ListSchedules(_ context.Context, in *scheduler.ListSchedulesInput, _ ...func(*scheduler.Options)) (*scheduler.ListSchedulesOutput, error) {
	f.count()
	if f.listErr != nil {
		return nil, f.listErr
	}
	if aws.ToString(in.GroupName) != reaperdeploy.TeardownScheduleGroup {
		return nil, errors.New("listed another group")
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	out := &scheduler.ListSchedulesOutput{}
	for _, j := range f.jobs {
		out.Schedules = append(out.Schedules, schedulertypes.ScheduleSummary{Name: aws.String(j)})
	}
	return out, nil
}

// checker is a ResidueChecker over the fakes, in regions, with no reaper
// function deployed anywhere.
func checker(i *iamFake, s map[string]*schedFake) *ResidueChecker {
	return checkerWith(i, s, &lambdaFake{})
}

func checkerWith(i *iamFake, s map[string]*schedFake, l *lambdaFake) *ResidueChecker {
	c := &ResidueChecker{Account: testAccount, Regions: regions, Scheduler: func(region string) SchedulerAPI {
		if f, ok := s[region]; ok {
			return f
		}
		return &schedFake{}
	}, Lambda: l.in}
	if i != nil {
		c.IAM = i
	}
	return c
}

func roleRes() footprint.Resource { return Residue(testAccount, regions)[0] }
func groupRes(region string) footprint.Resource {
	for _, r := range Residue(testAccount, regions) {
		if r.Region == region && r.Type == TypeScheduleGroup {
			return r
		}
	}
	panic("no group in " + region)
}

func TestResidueCheckerRole(t *testing.T) {
	ctx := context.Background()

	// Gone.
	c := checker(&iamFake{}, nil)
	if _, err := c.Describe(ctx, roleRes()); !errors.Is(err, footprint.ErrNotFound) {
		t.Errorf("a missing role = %v, want ErrNotFound", err)
	}

	// There, tagged, and the reaper's own role gone: residue.
	i := &iamFake{roles: map[string]map[string]string{reaperdeploy.TeardownInvokeRoleName: managed()}}
	live, err := checker(i, nil).Describe(ctx, roleRes())
	if err != nil {
		t.Fatal(err)
	}
	if live.Class != footprint.ClassResidue || live.Ownership != footprint.OwnershipTagged || !tags.IsManagedBy(live.Tags, tags.ToolSpawn) {
		t.Errorf("live = %+v, want tagged residue", live)
	}

	// Untagged now: ownership follows the live tags.
	i = &iamFake{roles: map[string]map[string]string{reaperdeploy.TeardownInvokeRoleName: nil}}
	if live, err := checker(i, nil).Describe(ctx, roleRes()); err != nil || live.Ownership == footprint.OwnershipTagged {
		t.Errorf("an untagged role = %+v, %v; want not tagged", live, err)
	}

	// The reaper's own role still there: in use.
	i = &iamFake{roles: map[string]map[string]string{reaperdeploy.TeardownInvokeRoleName: managed(), reaperdeploy.RoleName: managed()}}
	live, err = checker(i, nil).Describe(ctx, roleRes())
	if !errors.Is(err, teardown.ErrInUse) || live.Class != footprint.ClassActive || !strings.Contains(err.Error(), reaperdeploy.RoleName) {
		t.Errorf("with the reaper's role there: %+v, %v; want in use, naming it", live, err)
	}

	// Errors are returned, and a refusal stops the asking.
	i = &iamFake{err: map[string]error{reaperdeploy.TeardownInvokeRoleName: accessDenied}}
	c = NewResidueChecker(aws.Config{Region: "us-east-1"}, testAccount, regions)
	c.IAM = i
	for k := 0; k < 3; k++ {
		if _, err := c.Describe(ctx, roleRes()); err == nil || !NotPermitted(err.Error()) {
			t.Errorf("denied role read = %v", err)
		}
	}
	if i.n != 1 {
		t.Errorf("%d IAM request(s) after a refusal, want 1", i.n)
	}
	i = &iamFake{roles: map[string]map[string]string{reaperdeploy.TeardownInvokeRoleName: managed()},
		err: map[string]error{reaperdeploy.RoleName: errors.New("throttled")}}
	if _, err := checker(i, nil).Describe(ctx, roleRes()); err == nil || errors.Is(err, teardown.ErrInUse) {
		t.Errorf("an unreadable reaper role = %v, want an error that is not in-use", err)
	}
	if _, err := (&ResidueChecker{Account: testAccount}).Describe(ctx, roleRes()); err == nil {
		t.Error("no IAM client succeeded")
	}
}

func TestResidueCheckerGroup(t *testing.T) {
	ctx := context.Background()
	west := groupRes("us-west-2")

	if _, err := checker(nil, nil).Describe(ctx, west); !errors.Is(err, footprint.ErrNotFound) {
		t.Errorf("a missing group = %v, want ErrNotFound", err)
	}
	s := &schedFake{exists: true, tags: managed()}
	live, err := checker(nil, map[string]*schedFake{"us-west-2": s}).Describe(ctx, west)
	if err != nil || live.Class != footprint.ClassResidue || live.Ownership != footprint.OwnershipTagged {
		t.Errorf("an empty tagged group = %+v, %v; want tagged residue", live, err)
	}
	s = &schedFake{exists: true, tags: managed(), jobs: []string{reaperdeploy.JobLogGroup}}
	live, err = checker(nil, map[string]*schedFake{"us-west-2": s}).Describe(ctx, west)
	if !errors.Is(err, teardown.ErrInUse) || live.Class != footprint.ClassActive || !strings.Contains(err.Error(), reaperdeploy.JobLogGroup) {
		t.Errorf("a group holding a job = %+v, %v; want in use, naming the job", live, err)
	}
	for name, f := range map[string]*schedFake{
		"get":  {getErr: errors.New("boom")},
		"tags": {exists: true, tagErr: errors.New("boom")},
		"list": {exists: true, listErr: errors.New("boom")},
	} {
		if _, err := checker(nil, map[string]*schedFake{"us-west-2": f}).Describe(ctx, west); err == nil || errors.Is(err, footprint.ErrNotFound) {
			t.Errorf("%s fails: %v, want an error", name, err)
		}
	}

	// One refusal, then no more requests in any region.
	denied := &schedFake{getErr: accessDenied}
	c := checker(nil, map[string]*schedFake{"us-west-2": denied, "us-east-1": denied})
	for _, r := range []string{"us-west-2", "us-east-1", "us-west-2"} {
		if _, err := c.Describe(ctx, groupRes(r)); err == nil || !NotPermitted(err.Error()) {
			t.Errorf("%s: %v", r, err)
		}
	}
	if denied.n != 1 {
		t.Errorf("%d Scheduler request(s) after a refusal, want 1", denied.n)
	}
	if _, err := (&ResidueChecker{Account: testAccount}).Describe(ctx, west); err == nil {
		t.Error("no Scheduler client succeeded")
	}
}

// libs#99: the residue in use is refused, with why, through
// footprint.Execute as libs/lastmile runs it (report mode, no lease): not
// failed, which lastmile reports as a warning, and with no error. A read the
// re-check cannot make still fails.
func TestResidueInUseIsRefusedNotFailed(t *testing.T) {
	ctx := context.Background()
	west := groupRes("us-west-2")
	plan, err := footprint.NewPlan(fs.Tool, Patterns(), []footprint.Resource{roleRes(), west})
	if err != nil {
		t.Fatal(err)
	}
	run := func(c *ResidueChecker) map[string]footprint.Action {
		res, _ := footprint.Execute(ctx, plan, footprint.ModeReport, ReportOnlyDeleter{Residue: c}, nil)
		o := map[string]footprint.Action{}
		for _, a := range res.Actions {
			o[a.ARN] = a
		}
		return o
	}
	busy := map[string]*schedFake{"us-west-2": {exists: true, tags: managed(), jobs: []string{reaperdeploy.JobLogGroup}}}
	o := run(checker(&iamFake{roles: map[string]map[string]string{reaperdeploy.TeardownInvokeRoleName: managed()}}, busy))
	if a := o[west.ARN]; a.Outcome != footprint.OutcomeRefused || a.Err != nil ||
		a.Reason != "at the re-check: in use: it still holds the reaper's self-removal job "+reaperdeploy.JobLogGroup {
		t.Errorf("a group holding a job: %s (%q, %v), want refused, in use", a.Outcome, a.Reason, a.Err)
	}
	if a := o[roleRes().ARN]; a.Outcome != footprint.OutcomeSkipped {
		t.Errorf("the role behind a busy group: %s (%q), want skipped", a.Outcome, a.Reason)
	}
	o = run(checker(&iamFake{roles: map[string]map[string]string{reaperdeploy.TeardownInvokeRoleName: managed(), reaperdeploy.RoleName: managed()}}, nil))
	if a := o[roleRes().ARN]; a.Outcome != footprint.OutcomeRefused || a.Err != nil ||
		!strings.HasPrefix(a.Reason, "at the re-check: in use: ") || !strings.Contains(a.Reason, reaperdeploy.RoleName) {
		t.Errorf("the role while the reaper's is there: %s (%q, %v), want refused, in use, naming it", a.Outcome, a.Reason, a.Err)
	}
	o = run(checker(&iamFake{roles: map[string]map[string]string{reaperdeploy.TeardownInvokeRoleName: managed()},
		err: map[string]error{reaperdeploy.RoleName: errors.New("throttled")}}, nil))
	if a := o[roleRes().ARN]; a.Outcome != footprint.OutcomeFailed || a.Err == nil {
		t.Errorf("the role, the reaper's unreadable: %s (%q, %v), want failed", a.Outcome, a.Reason, a.Err)
	}
}

func TestResidueCheckerOwnsOnlyTheResidue(t *testing.T) {
	c := checker(nil, nil)
	for _, r := range Residue(testAccount, regions) {
		if !c.Owns(r) {
			t.Errorf("does not own %s", r.ARN)
		}
	}
	for _, r := range []footprint.Resource{
		{ARN: reaperdeploy.TeardownInvokeRoleARN("210987654321"), Type: fs.TypeRole},
		{ARN: reaperdeploy.TeardownScheduleGroupARN("us-west-2", testAccount), Type: TypeScheduleGroup},
		{ARN: "arn:aws:iam::" + testAccount + ":role/spored-instance-role", Type: fs.TypeRole},
		{ARN: reaperdeploy.TeardownInvokeRoleARN(testAccount), Type: fs.TypeInstanceProfile},
	} {
		if c.Owns(r) {
			t.Errorf("owns %s (%s, region %q)", r.ARN, r.Type, r.Region)
		}
	}
	if _, err := c.Describe(context.Background(), footprint.Resource{ARN: "arn:x", Type: fs.TypeRole}); err == nil {
		t.Error("described a resource that is not the residue")
	}
}

type planFake struct{ asked []string }

func (p *planFake) Describe(_ context.Context, r footprint.Resource) (footprint.Resource, error) {
	p.asked = append(p.asked, r.ARN)
	return r, nil
}

func (p *planFake) Delete(context.Context, footprint.Resource) error {
	return errors.New("the plan deleter's Delete was called")
}

func TestReportOnlyDeleter(t *testing.T) {
	ctx := context.Background()
	plan := &planFake{}
	d := ReportOnlyDeleter{Residue: checker(&iamFake{}, nil), Plan: plan}
	if _, err := d.Describe(ctx, roleRes()); !errors.Is(err, footprint.ErrNotFound) {
		t.Errorf("the residue went to the plan deleter: %v", err)
	}
	other := footprint.Resource{ARN: "arn:aws:ec2:us-west-2:" + testAccount + ":instance/i-0123456789abcdef0", Type: fs.TypeInstance}
	if _, err := d.Describe(ctx, other); err != nil || len(plan.asked) != 1 || plan.asked[0] != other.ARN {
		t.Errorf("an instance: %v, plan asked %v", err, plan.asked)
	}
	for _, r := range []footprint.Resource{roleRes(), other} {
		if err := d.Delete(ctx, r); !errors.Is(err, ErrReportOnly) {
			t.Errorf("Delete(%s) = %v, want ErrReportOnly", r.ARN, err)
		}
	}
	if _, err := (ReportOnlyDeleter{}).Describe(ctx, other); err == nil {
		t.Error("described with no deleter")
	}

	// The production one: the residue through IAM/Scheduler clients, the
	// rest through pkg/teardown's report-only deleter, deleting nothing.
	prod := NewReportOnlyDeleter(aws.Config{Region: "us-east-1"}, testAccount, regions, time.Now)
	if prod.Residue == nil || prod.Residue.IAM == nil || prod.Residue.Scheduler == nil || prod.Residue.Lambda == nil || prod.Plan == nil {
		t.Fatalf("NewReportOnlyDeleter = %+v", prod)
	}
	if !reflect.DeepEqual(prod.Residue.Regions, regions) {
		t.Errorf("the checker's regions = %v, want %v", prod.Residue.Regions, regions)
	}
	if c, ok := prod.Residue.Scheduler("eu-west-1").(*scheduler.Client); !ok || c.Options().Region != "eu-west-1" {
		t.Errorf("the Scheduler client is not regional: %T", prod.Residue.Scheduler("eu-west-1"))
	}
	if c, ok := prod.Residue.Lambda("eu-west-1").(*lambda.Client); !ok || c.Options().Region != "eu-west-1" {
		t.Errorf("the Lambda client is not regional: %T", prod.Residue.Lambda("eu-west-1"))
	}
	if _, ok := prod.Plan.(footprint.ByType); !ok {
		t.Errorf("Plan is %T, want pkg/teardown's footprint.ByType", prod.Plan)
	}
	if err := prod.Delete(ctx, other); !errors.Is(err, ErrReportOnly) {
		t.Errorf("Delete = %v", err)
	}
}

// spawn#1689 review: HoldingDeleter fails the re-check of a held scope's
// resource, and of the residue (planned under global) when global is held;
// anything else is the inner Deleter's.
func TestHoldingDeleterHoldsWhatAGapHolds(t *testing.T) {
	inner := ReportOnlyDeleter{}
	residue := Residue("123456789012", []string{"us-east-1"})
	held := map[string]string{fs.RegionGlobal: "the footprint is incomplete"}
	d := HoldingDeleter{Deleter: inner, Held: func() map[string]string { return held }, Residue: residue}
	for _, r := range residue {
		if _, err := d.Describe(context.Background(), r); err == nil || !strings.Contains(err.Error(), "held: the footprint is incomplete") {
			t.Errorf("residue %s (region %s): %v, want held", r.ARN, r.Region, err)
		}
	}
	regional := footprint.Resource{ARN: "arn:aws:ec2:us-east-1:123456789012:security-group/sg-1", Region: "us-east-1"}
	if _, err := d.Describe(context.Background(), regional); err != nil && strings.Contains(err.Error(), "held:") {
		t.Errorf("a resource of a scope no gap holds was held: %v", err)
	}
	held = map[string]string{"us-east-1": "a gap"}
	if _, err := d.Describe(context.Background(), regional); err == nil || !strings.Contains(err.Error(), "held: a gap") {
		t.Errorf("a resource of a held scope: %v, want held", err)
	}
	held = nil
	if _, err := d.Describe(context.Background(), residue[0]); err != nil && strings.Contains(err.Error(), "held:") {
		t.Errorf("nothing known held, the residue was held: %v", err)
	}
}

// spawn#1824: the invoke role is kept while any region still needs it (the
// reaper's function deployed, or a self-removal job left in a group), and
// while it holds a policy spawn did not put there; a group while its own
// region's reaper is deployed. A reaper in another region keeps a group no
// longer. Each Lambda read the caller is refused stops the asking.
func TestResidueCheckerKeepsWhatAReaperNeeds(t *testing.T) {
	ctx := context.Background()
	role := func() *iamFake {
		return &iamFake{
			roles:  map[string]map[string]string{reaperdeploy.TeardownInvokeRoleName: managed()},
			inline: map[string][]string{reaperdeploy.TeardownInvokeRoleName: {reaperdeploy.TeardownInvokePolicyName}},
		}
	}
	empty := func() map[string]*schedFake {
		return map[string]*schedFake{"us-east-1": {exists: true, tags: managed()}, "us-west-2": {exists: true, tags: managed()}}
	}

	// Its own inline policy only, nothing deployed, no job: residue.
	if live, err := checker(role(), empty()).Describe(ctx, roleRes()); err != nil || live.Class != footprint.ClassResidue {
		t.Errorf("the role, nothing needing it: %+v, %v; want residue", live, err)
	}

	// The reaper's function in one region: the role in use, naming it; that
	// region's group in use; the other region's group not.
	l := &lambdaFake{deployed: map[string]bool{"us-west-2": true}}
	live, err := checkerWith(role(), empty(), l).Describe(ctx, roleRes())
	if !errors.Is(err, teardown.ErrInUse) || live.Class != footprint.ClassActive || !strings.Contains(err.Error(), "us-west-2: the self-hosted reaper's function") {
		t.Errorf("the role with a reaper deployed in us-west-2: %+v, %v; want in use, naming the region", live, err)
	}
	if _, err := checkerWith(nil, empty(), l).Describe(ctx, groupRes("us-west-2")); !errors.Is(err, teardown.ErrInUse) {
		t.Errorf("the us-west-2 group with its reaper deployed: %v, want in use", err)
	}
	if live, err := checkerWith(nil, empty(), l).Describe(ctx, groupRes("us-east-1")); err != nil || live.Class != footprint.ClassResidue {
		t.Errorf("the us-east-1 group with a reaper only in us-west-2: %+v, %v; want residue", live, err)
	}

	// A job left in a group: the role in use, read from that region, not
	// only through the plan's DependsOn (a resumed teardown of the global
	// scope plans the role with no group).
	busy := empty()
	busy["us-west-2"].jobs = []string{reaperdeploy.JobLogGroup}
	live, err = checker(role(), busy).Describe(ctx, roleRes())
	if !errors.Is(err, teardown.ErrInUse) || !strings.Contains(err.Error(), reaperdeploy.JobLogGroup) {
		t.Errorf("the role with a job left in us-west-2: %+v, %v; want in use, naming the job", live, err)
	}

	// A policy spawn did not put there: refused (kept for now), not in use.
	for name, f := range map[string]func(*iamFake){
		"another inline policy": func(i *iamFake) {
			i.inline[reaperdeploy.TeardownInvokeRoleName] = append(i.inline[reaperdeploy.TeardownInvokeRoleName], "extra")
		},
		"a managed policy": func(i *iamFake) {
			i.attached = map[string][]string{reaperdeploy.TeardownInvokeRoleName: {"arn:aws:iam::aws:policy/ReadOnlyAccess"}}
		},
	} {
		i := role()
		f(i)
		_, err := checker(i, empty()).Describe(ctx, roleRes())
		var re *footprint.RefusalError
		if !errors.As(err, &re) || errors.Is(err, teardown.ErrInUse) || !strings.Contains(err.Error(), "spawn did not put there") {
			t.Errorf("%s: %v, want a refusal naming it", name, err)
		}
	}

	// Unreadable: an error, never in use or gone.
	i := role()
	i.listErr = errors.New("throttled")
	if _, err := checker(i, empty()).Describe(ctx, roleRes()); err == nil || errors.Is(err, teardown.ErrInUse) || errors.Is(err, footprint.ErrNotFound) {
		t.Errorf("unreadable policies: %v, want an error", err)
	}
	l = &lambdaFake{err: map[string]error{"us-west-2": errors.New("throttled")}}
	if _, err := checkerWith(role(), empty(), l).Describe(ctx, roleRes()); err == nil || errors.Is(err, teardown.ErrInUse) {
		t.Errorf("an unreadable function: %v, want an error", err)
	}
	c := checker(role(), empty())
	c.Regions = nil
	if _, err := c.Describe(ctx, roleRes()); err == nil {
		t.Error("no regions to look in, and the role was judged")
	}

	// A refused Lambda read: one request, then no more in any region or
	// for any resource.
	l = &lambdaFake{err: map[string]error{"us-east-1": accessDenied, "us-west-2": accessDenied}}
	c = checkerWith(role(), empty(), l)
	for k := 0; k < 3; k++ {
		if _, err := c.Describe(ctx, roleRes()); err == nil || !NotPermitted(err.Error()) {
			t.Errorf("a denied function read = %v", err)
		}
		if _, err := c.Describe(ctx, groupRes("us-west-2")); err == nil || !NotPermitted(err.Error()) {
			t.Errorf("a denied function read (group) = %v", err)
		}
	}
	if len(l.asked) != 1 {
		t.Errorf("%d Lambda request(s) after a refusal, want 1", len(l.asked))
	}

	// Only spawn's account: never the infra account, never none.
	for _, account := range []string{fs.InfraAccountID, ""} {
		c := checker(role(), empty())
		c.Account = account
		r := Residue(account, regions)[0]
		if _, err := c.Describe(ctx, r); err == nil || !strings.Contains(err.Error(), "refusing") {
			t.Errorf("account %q: %v, want refused", account, err)
		}
	}
}

// The role check reads every region at once after the first, a few at a
// time, so many regions fit the last mile's budget.
func TestResidueCheckerReadsRegionsConcurrently(t *testing.T) {
	many := make([]string, 16)
	for k := range many {
		many[k] = "region-" + string(rune('a'+k))
	}
	l := &lambdaFake{delay: 50 * time.Millisecond}
	c := checkerWith(&iamFake{roles: map[string]map[string]string{reaperdeploy.TeardownInvokeRoleName: managed()}}, nil, l)
	c.Regions = many
	start := time.Now()
	if _, err := c.Describe(context.Background(), roleRes()); err != nil {
		t.Fatal(err)
	}
	if d := time.Since(start); d > 600*time.Millisecond {
		t.Errorf("16 regions at 50ms each took %s: not concurrent", d)
	}
	if len(l.asked) != len(many) || l.asked[0] != many[0] {
		t.Errorf("asked %v, want every region, the first first", l.asked)
	}
}
