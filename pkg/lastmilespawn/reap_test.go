package lastmilespawn

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/aws-sdk-go-v2/service/iam"
	"github.com/aws/aws-sdk-go-v2/service/scheduler"
	"github.com/aws/smithy-go"
	"github.com/spore-host/libs/footprint"
	"github.com/spore-host/libs/lifecycle"
	"github.com/spore-host/libs/lifecycle/lifecycletest"
	"github.com/spore-host/libs/permission"
	"github.com/spore-host/libs/tags"

	fs "github.com/spore-host/spawn/pkg/footprintspawn"
	"github.com/spore-host/spawn/pkg/reaperdeploy"
	"github.com/spore-host/spawn/pkg/teardown"
)

// reapWorld is the residue as the self-removal leaves it in testAccount:
// the invoke role with its one inline policy, and each region's group,
// empty; the reaper's function and role gone.
type reapWorld struct {
	iam    *iamFake
	sched  map[string]*schedFake
	lambda *lambdaFake
}

func newReapWorld() *reapWorld {
	w := &reapWorld{
		iam: &iamFake{
			roles:  map[string]map[string]string{reaperdeploy.TeardownInvokeRoleName: managed()},
			inline: map[string][]string{reaperdeploy.TeardownInvokeRoleName: {reaperdeploy.TeardownInvokePolicyName}},
		},
		sched:  map[string]*schedFake{},
		lambda: &lambdaFake{},
	}
	for _, r := range regions {
		w.sched[r] = &schedFake{exists: true, tags: managed()}
	}
	return w
}

func (w *reapWorld) deleter(account string) *ResidueDeleter {
	c := checkerWith(w.iam, w.sched, w.lambda)
	c.Account = account
	return &ResidueDeleter{Check: c, IAM: w.iam, Scheduler: func(region string) SchedulerDeleteAPI {
		if f, ok := w.sched[region]; ok {
			return f
		}
		return &schedFake{}
	}}
}

// deleted are the real deletes made, in order: IAM's, then each region's
// group's as "DeleteScheduleGroup <region>".
func (w *reapWorld) deleted() []string {
	out := w.iam.deleted()
	for _, r := range regions {
		for range w.sched[r].deleted() {
			out = append(out, "DeleteScheduleGroup "+r)
		}
	}
	return out
}

// testLease is a teardown lease on spawn's global scope, as libs/lastmile's
// residue reap takes it (the absent item recorded IDLE, then claimed).
func testLease(t *testing.T) *lifecycle.Lease {
	t.Helper()
	ctx := context.Background()
	f := lifecycletest.New()
	c, err := lifecycle.New(lifecycle.Options{
		DynamoDB:      func(string) (lifecycle.API, error) { return f, nil },
		ControlRegion: "us-east-1",
		Owner:         "test",
	})
	if err != nil {
		t.Fatal(err)
	}
	it, err := c.SetIdleIfUnchanged(ctx, fs.Tool, lifecycle.ScopeGlobal, lifecycle.Expect{})
	if err != nil {
		t.Fatal(err)
	}
	l, err := c.ClaimIfUnchanged(ctx, fs.Tool, lifecycle.ScopeGlobal, 0, lifecycle.ExpectOf(it, true))
	if err != nil {
		t.Fatal(err)
	}
	return l
}

// reap runs Residue(account)'s plan in reap mode through d, as
// libs/lastmile's residue reap does, and returns each step's outcome.
func reap(t *testing.T, account string, d footprint.Deleter) map[string]footprint.Action {
	t.Helper()
	plan, err := footprint.NewPlan(fs.Tool, Patterns(), Residue(account, regions))
	if err != nil {
		t.Fatal(err)
	}
	res, _ := footprint.Execute(context.Background(), plan, footprint.ModeReap, d, testLease(t))
	out := map[string]footprint.Action{}
	for _, a := range res.Actions {
		out[a.ARN] = a
	}
	return out
}

// spawn#1824: reap deletes exactly the residue, with the calls `spawn reaper
// teardown` makes (each group, then the role's inline policy and the role),
// and a second run finds it all gone, which is success.
func TestResidueDeleterDeletesExactlyTheResidue(t *testing.T) {
	w := newReapWorld()
	d := w.deleter(testAccount)
	got := reap(t, testAccount, d)
	for _, r := range Residue(testAccount, regions) {
		if a := got[r.ARN]; a.Outcome != footprint.OutcomeDeleted {
			t.Errorf("%s: %s (%q, %v), want deleted", r.ARN, a.Outcome, a.Reason, a.Err)
		}
	}
	want := []string{
		"DeleteRolePolicy " + reaperdeploy.TeardownInvokeRoleName,
		"DeleteRole " + reaperdeploy.TeardownInvokeRoleName,
		"DeleteScheduleGroup us-east-1",
		"DeleteScheduleGroup us-west-2",
	}
	if g := w.deleted(); !reflect.DeepEqual(g, want) {
		t.Errorf("deletes = %v, want %v", g, want)
	}
	if _, ok := w.iam.roles[reaperdeploy.TeardownInvokeRoleName]; ok {
		t.Error("the invoke role is still there")
	}

	// Again: every step gone, nothing more deleted.
	again := reap(t, testAccount, d)
	for arn, a := range again {
		if a.Outcome != footprint.OutcomeGone {
			t.Errorf("second run, %s: %s (%q), want gone", arn, a.Outcome, a.Reason)
		}
	}
	if g := w.deleted(); !reflect.DeepEqual(g, want) {
		t.Errorf("second run deleted more: %v", g)
	}
}

// Not found at the delete is success: the role or a group gone between the
// re-check and the delete, or the role's policy already removed.
func TestResidueDeleterNotFoundIsSuccess(t *testing.T) {
	ctx := context.Background()
	w := newReapWorld()
	w.iam.inline = nil // its policy already gone
	d := w.deleter(testAccount)
	role, west := roleRes(), groupRes("us-west-2")
	for _, r := range []footprint.Resource{role, west} {
		if _, err := d.Describe(ctx, r); err != nil {
			t.Fatalf("Describe(%s) = %v", r.ARN, err)
		}
	}
	delete(w.iam.roles, reaperdeploy.TeardownInvokeRoleName)
	w.sched["us-west-2"].exists = false
	for _, r := range []footprint.Resource{role, west} {
		if err := d.Delete(ctx, r); !errors.Is(err, footprint.ErrNotFound) {
			t.Errorf("Delete(%s) of a resource gone since = %v, want ErrNotFound", r.ARN, err)
		}
	}
	// A failure that is not a not-found is one.
	w = newReapWorld()
	w.iam.delErr = map[string]error{"DeleteRolePolicy": errors.New("throttled")}
	d = w.deleter(testAccount)
	if _, err := d.Describe(ctx, role); err != nil {
		t.Fatal(err)
	}
	if err := d.Delete(ctx, role); err == nil || errors.Is(err, footprint.ErrNotFound) {
		t.Errorf("a failed policy delete = %v, want a failure", err)
	}
	if g := w.iam.deleted(); len(g) != 1 {
		t.Errorf("the role was deleted after its policy's delete failed: %v", g)
	}
	// A DELETING group is gone.
	w = newReapWorld()
	w.sched["us-west-2"].deleting = true
	if _, err := w.deleter(testAccount).Describe(ctx, west); !errors.Is(err, footprint.ErrNotFound) {
		t.Errorf("a group being deleted = %v, want ErrNotFound", err)
	}
}

// spawn#1824: each guard refuses, and nothing is deleted.
func TestResidueDeleterGuardsRefuse(t *testing.T) {
	everything := func(w *reapWorld) {}
	for _, tc := range []struct {
		name    string
		account string
		setup   func(*reapWorld)
		// left: the residue resources that must not be deleted (all,
		// when nil).
		left func() []footprint.Resource
	}{
		{name: "spore.host's infra account", account: fs.InfraAccountID, setup: everything},
		{name: "no account", account: "", setup: everything},
		{name: "spore-host:role=service", setup: func(w *reapWorld) {
			w.iam.roles[reaperdeploy.TeardownInvokeRoleName][tags.Role] = tags.RoleService
			for _, s := range w.sched {
				s.tags[tags.Role] = tags.RoleService
			}
		}},
		{name: "another tool's spore-host:managed-by", setup: func(w *reapWorld) {
			w.iam.roles[reaperdeploy.TeardownInvokeRoleName][tags.ManagedBy] = string(tags.ToolLagotto)
			for _, s := range w.sched {
				s.tags[tags.ManagedBy] = string(tags.ToolLagotto)
			}
		}},
		{name: "untagged", setup: func(w *reapWorld) {
			w.iam.roles[reaperdeploy.TeardownInvokeRoleName] = nil
			for _, s := range w.sched {
				s.tags = nil
			}
		}},
		{name: "spore-host:permanent=true", setup: func(w *reapWorld) {
			w.iam.roles[reaperdeploy.TeardownInvokeRoleName][tags.Permanent] = tags.PermanentTrue
			for _, s := range w.sched {
				s.tags[tags.Permanent] = tags.PermanentTrue
			}
		}},
		{name: "the reaper's function deployed in the region", setup: func(w *reapWorld) {
			w.lambda.deployed = map[string]bool{"us-west-2": true}
		}, left: func() []footprint.Resource { return []footprint.Resource{roleRes(), groupRes("us-west-2")} }},
		{name: "the reaper's function deployed everywhere", setup: func(w *reapWorld) {
			w.lambda.deployed = map[string]bool{"us-west-2": true, "us-east-1": true}
		}},
		{name: "a group still holding a self-removal job", setup: func(w *reapWorld) {
			w.sched["us-east-1"].jobs = []string{reaperdeploy.JobLogGroup}
		}, left: func() []footprint.Resource { return []footprint.Resource{roleRes(), groupRes("us-east-1")} }},
		{name: "the reaper's own role still there", setup: func(w *reapWorld) {
			w.iam.roles[reaperdeploy.RoleName] = managed()
		}, left: func() []footprint.Resource { return []footprint.Resource{roleRes()} }},
		{name: "a policy on the role spawn did not put there", setup: func(w *reapWorld) {
			w.iam.attached = map[string][]string{reaperdeploy.TeardownInvokeRoleName: {"arn:aws:iam::aws:policy/ReadOnlyAccess"}}
		}, left: func() []footprint.Resource { return []footprint.Resource{roleRes()} }},
		{name: "another inline policy on the role", setup: func(w *reapWorld) {
			w.iam.inline[reaperdeploy.TeardownInvokeRoleName] = append(w.iam.inline[reaperdeploy.TeardownInvokeRoleName], "someone-elses")
		}, left: func() []footprint.Resource { return []footprint.Resource{roleRes()} }},
		{name: "the reaper's function unreadable", setup: func(w *reapWorld) {
			w.lambda.err = map[string]error{"us-west-2": errors.New("throttled")}
		}, left: func() []footprint.Resource { return []footprint.Resource{roleRes(), groupRes("us-west-2")} }},
		{name: "the reaper's function not readable by the caller", setup: func(w *reapWorld) {
			w.lambda.err = map[string]error{"us-east-1": accessDenied, "us-west-2": accessDenied}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			account := testAccount
			if tc.account != "" || tc.name == "no account" {
				account = tc.account
			}
			w := newReapWorld()
			tc.setup(w)
			got := reap(t, account, w.deleter(account))
			left := Residue(account, regions)
			if tc.left != nil {
				left = tc.left()
			}
			for _, r := range left {
				if a := got[r.ARN]; a.Outcome == footprint.OutcomeDeleted {
					t.Errorf("%s was deleted", r.ARN)
				}
			}
			for _, call := range w.deleted() {
				for _, r := range left {
					switch {
					case r.Type == fs.TypeRole && strings.HasSuffix(call, " "+reaperdeploy.TeardownInvokeRoleName),
						r.Type == TypeScheduleGroup && call == "DeleteScheduleGroup "+r.Region:
						t.Errorf("%s was deleted (%s)", r.ARN, call)
					}
				}
			}
			if tc.left == nil && len(w.deleted()) > 0 {
				t.Errorf("deleted %v, want nothing", w.deleted())
			}
		})
	}
}

// Delete itself refuses, whatever Execute did: anything not exactly the
// residue (the boundary, the user lifecycle policy, another role), the
// infra account, and a resource that did not just pass Describe.
func TestResidueDeleterDeleteRefusesOnItsOwn(t *testing.T) {
	ctx := context.Background()
	w := newReapWorld()
	d := w.deleter(testAccount)
	for _, r := range []footprint.Resource{
		{ARN: "arn:aws:iam::" + testAccount + ":policy/" + footprint.BoundaryPolicyName, Type: fs.TypeManagedPolicy, Name: footprint.BoundaryPolicyName,
			Ownership: footprint.OwnershipTagged, Class: footprint.ClassResidue, Tags: managed()},
		{ARN: "arn:aws:iam::" + testAccount + ":policy/spore-host/spawn-user-lifecycle", Type: fs.TypeManagedPolicy, Name: fs.UserLifecyclePolicyName,
			Ownership: footprint.OwnershipTagged, Class: footprint.ClassResidue, Tags: managed()},
		{ARN: "arn:aws:iam::" + testAccount + ":role/" + reaperdeploy.RoleName, Type: fs.TypeRole, Name: reaperdeploy.RoleName,
			Ownership: footprint.OwnershipTagged, Class: footprint.ClassResidue, Tags: managed()},
		{ARN: reaperdeploy.TeardownInvokeRoleARN("210987654321"), Type: fs.TypeRole, Name: reaperdeploy.TeardownInvokeRoleName,
			Ownership: footprint.OwnershipTagged, Class: footprint.ClassResidue, Tags: managed()},
	} {
		if err := d.Delete(ctx, r); err == nil {
			t.Errorf("Delete(%s) succeeded", r.ARN)
		}
		if err := d.CanDelete(ctx, r); err == nil {
			t.Errorf("CanDelete(%s) succeeded", r.ARN)
		}
	}
	// Not re-checked first: refused; re-checked, once only.
	if err := d.Delete(ctx, roleRes()); err == nil || !strings.Contains(err.Error(), "not re-checked") {
		t.Errorf("Delete without Describe = %v, want refused", err)
	}
	if _, err := d.Describe(ctx, groupRes("us-west-2")); err != nil {
		t.Fatal(err)
	}
	if err := d.Delete(ctx, groupRes("us-west-2")); err != nil {
		t.Fatalf("Delete after Describe = %v", err)
	}
	w.sched["us-west-2"].exists = true
	if err := d.Delete(ctx, groupRes("us-west-2")); err == nil {
		t.Error("a second Delete after one Describe succeeded")
	}
	// A Describe that reads it fine but finds it not deletable (spore.host's
	// service tag on it now) allows no Delete either.
	w.iam.roles[reaperdeploy.TeardownInvokeRoleName][tags.Role] = tags.RoleService
	if _, err := d.Describe(ctx, roleRes()); err != nil {
		t.Fatalf("Describe of a service-tagged role = %v", err)
	}
	if err := d.Delete(ctx, roleRes()); err == nil {
		t.Error("Delete after a Describe that found it not deletable succeeded")
	}
	delete(w.iam.roles[reaperdeploy.TeardownInvokeRoleName], tags.Role)
	// A Describe that finds it in use allows no Delete.
	w.sched["us-east-1"].jobs = []string{reaperdeploy.JobLogGroup}
	if _, err := d.Describe(ctx, groupRes("us-east-1")); !errors.Is(err, teardown.ErrInUse) {
		t.Fatalf("Describe of a busy group = %v", err)
	}
	if err := d.Delete(ctx, groupRes("us-east-1")); err == nil {
		t.Error("Delete after an in-use Describe succeeded")
	}
	// The infra account: refused at Describe and at Delete.
	infra := w.deleter(fs.InfraAccountID)
	r := Residue(fs.InfraAccountID, regions)[0]
	if _, err := infra.Describe(ctx, r); err == nil || !strings.Contains(err.Error(), "infra account") {
		t.Errorf("Describe in the infra account = %v", err)
	}
	if err := infra.Delete(ctx, r); err == nil || !strings.Contains(err.Error(), "infra account") {
		t.Errorf("Delete in the infra account = %v", err)
	}
	if err := infra.CanDelete(ctx, r); err == nil {
		t.Error("CanDelete in the infra account succeeded")
	}
	if g := w.deleted(); !reflect.DeepEqual(g, []string{"DeleteScheduleGroup us-west-2"}) {
		t.Errorf("deletes = %v, want only the one re-checked group", g)
	}
}

// CanDelete probes each delete on a name that cannot exist, never the real
// residue: allowed is nil, IAM's refusal is permission.ErrDenied, anything
// else cannot tell.
func TestResidueDeleterCanDelete(t *testing.T) {
	ctx := context.Background()
	w := newReapWorld()
	d := w.deleter(testAccount)
	for _, r := range Residue(testAccount, regions) {
		if err := d.CanDelete(ctx, r); err != nil {
			t.Errorf("CanDelete(%s) = %v, want allowed", r.ARN, err)
		}
	}
	if g := w.deleted(); len(g) != 0 {
		t.Fatalf("the probes deleted %v", g)
	}
	if len(w.iam.calls) != 2 || !strings.HasPrefix(w.iam.calls[0], "DeleteRolePolicy ") || !strings.HasPrefix(w.iam.calls[1], "DeleteRole ") {
		t.Errorf("IAM probes = %v, want DeleteRolePolicy and DeleteRole on a probe name", w.iam.calls)
	}
	for _, c := range w.iam.calls {
		name := c[strings.LastIndexByte(c, ' ')+1:]
		if !permission.IsProbeName(name) || !strings.HasPrefix(name, "spawn-reaper-teardown-") || len(name) > 64 {
			t.Errorf("probe role name %q: want a probe name in spawn's namespace, at most 64 long", name)
		}
	}
	for _, r := range regions {
		if c := w.sched[r].calls; len(c) != 1 || !permission.IsProbeName(c[0]) || !strings.HasPrefix(c[0], reaperdeploy.TeardownScheduleGroup+"-") {
			t.Errorf("%s: group probes = %v, want one DeleteScheduleGroup on a probe name", r, c)
		}
	}

	denied := &smithy.GenericAPIError{Code: "AccessDenied", Message: "User is not authorized to perform: iam:DeleteRole"}
	w = newReapWorld()
	w.iam.probeErr = denied
	if err := w.deleter(testAccount).CanDelete(ctx, roleRes()); !permission.Denied(err) {
		t.Errorf("a refused role probe = %v, want ErrDenied", err)
	}
	w.iam.probeErr = errors.New("throttled")
	if err := w.deleter(testAccount).CanDelete(ctx, roleRes()); err == nil || permission.Denied(err) {
		t.Errorf("an unreadable role probe = %v, want cannot tell", err)
	}
	w.sched["us-west-2"].probeErr = &smithy.GenericAPIError{Code: "AccessDeniedException", Message: "not authorized to perform: scheduler:DeleteScheduleGroup"}
	if err := w.deleter(testAccount).CanDelete(ctx, groupRes("us-west-2")); !permission.Denied(err) {
		t.Errorf("a refused group probe = %v, want ErrDenied", err)
	}
	if err := (&ResidueDeleter{Check: checker(nil, nil)}).CanDelete(ctx, roleRes()); err == nil {
		t.Error("CanDelete with no IAM client succeeded")
	}
}

// ReapDeleter deletes the residue and nothing else: anything else is
// re-checked by Plan, never deleted, and cannot be told deletable, so
// libs/lastmile claims no teardown with anything of it left.
func TestReapDeleterDeletesOnlyTheResidue(t *testing.T) {
	ctx := context.Background()
	w := newReapWorld()
	plan := &planFake{}
	d := ReapDeleter{Residue: w.deleter(testAccount), Plan: plan}
	if _, ok := any(d).(footprint.Prober); !ok {
		t.Fatal("ReapDeleter is no footprint.Prober: libs/lastmile would claim nothing")
	}
	got := reap(t, testAccount, d)
	for _, r := range Residue(testAccount, regions) {
		if got[r.ARN].Outcome != footprint.OutcomeDeleted {
			t.Errorf("%s: %s, want deleted", r.ARN, got[r.ARN].Outcome)
		}
	}
	if len(plan.asked) != 0 {
		t.Errorf("the residue went to the plan deleter: %v", plan.asked)
	}

	other := footprint.Resource{ARN: "arn:aws:ec2:us-west-2:" + testAccount + ":volume/vol-0123456789abcdef0", Type: fs.TypeVolume,
		Name: "vol-0123456789abcdef0", Region: "us-west-2", Ownership: footprint.OwnershipTagged, Class: footprint.ClassLitter, Tags: managed()}
	if _, err := d.Describe(ctx, other); err != nil || len(plan.asked) != 1 {
		t.Errorf("a volume: %v, plan asked %v", err, plan.asked)
	}
	err := d.Delete(ctx, other)
	var re *footprint.RefusalError
	if !errors.As(err, &re) || !errors.Is(err, ErrOnlyResidue) {
		t.Errorf("Delete(volume) = %v, want a refusal wrapping ErrOnlyResidue", err)
	}
	if err := d.CanDelete(ctx, other); !errors.Is(err, ErrOnlyResidue) {
		t.Errorf("CanDelete(volume) = %v, want ErrOnlyResidue", err)
	}

	// Through footprint.Finishable, as libs/lastmile checks a resumed
	// teardown: a plan with the volume to delete cannot finish; one whose
	// every step is gone can.
	vplan, err := footprint.NewPlan(fs.Tool, Patterns(), []footprint.Resource{other})
	if err != nil {
		t.Fatal(err)
	}
	report, _ := footprint.Execute(ctx, vplan, footprint.ModeReport, d, nil)
	if err := footprint.Finishable(ctx, vplan, report, d); err == nil {
		t.Error("a plan with a volume left to delete is finishable")
	}
	gone := ReapDeleter{Residue: w.deleter(testAccount), Plan: goneFake{}}
	report, _ = footprint.Execute(ctx, vplan, footprint.ModeReport, gone, nil)
	if err := footprint.Finishable(ctx, vplan, report, gone); err != nil {
		t.Errorf("a plan with nothing left is not finishable: %v", err)
	}
	if (ReapDeleter{}).CanDelete(ctx, roleRes()) == nil {
		t.Error("CanDelete with no residue deleter succeeded")
	}
	if _, err := (ReapDeleter{}).Describe(ctx, other); err == nil {
		t.Error("described with no deleter")
	}
}

type goneFake struct{}

func (goneFake) Describe(_ context.Context, r footprint.Resource) (footprint.Resource, error) {
	return footprint.Resource{}, footprint.ErrNotFound
}
func (goneFake) Delete(context.Context, footprint.Resource) error {
	return errors.New("goneFake's Delete was called")
}

func TestNewReapDeleter(t *testing.T) {
	d := NewReapDeleter(aws.Config{Region: "us-east-1"}, testAccount, regions, time.Now)
	if d.Residue == nil || d.Residue.Check == nil || d.Residue.IAM == nil || d.Residue.Scheduler == nil || d.Plan == nil {
		t.Fatalf("NewReapDeleter = %+v", d)
	}
	if c := d.Residue.Check; c.Account != testAccount || !reflect.DeepEqual(c.Regions, regions) || c.Lambda == nil {
		t.Errorf("checker = %+v", c)
	}
	if _, ok := d.Residue.IAM.(*iam.Client); !ok {
		t.Errorf("IAM is %T", d.Residue.IAM)
	}
	if c, ok := d.Residue.Scheduler("eu-west-1").(*scheduler.Client); !ok || c.Options().Region != "eu-west-1" {
		t.Errorf("the Scheduler client is not regional: %T", d.Residue.Scheduler("eu-west-1"))
	}
	if _, ok := d.Plan.(footprint.ByType); !ok {
		t.Errorf("Plan is %T, want pkg/teardown's footprint.ByType", d.Plan)
	}
}

type proberFake struct {
	footprint.Deleter
	err   error
	asked int
}

func (p *proberFake) CanDelete(context.Context, footprint.Resource) error { p.asked++; return p.err }

// HoldingDeleter is a footprint.Prober: it holds what Describe holds, and
// otherwise asks the inner Deleter (which, no Prober itself, cannot tell).
func TestHoldingDeleterCanDelete(t *testing.T) {
	ctx := context.Background()
	residue := Residue(testAccount, regions)
	var held map[string]string
	inner := &proberFake{Deleter: ReportOnlyDeleter{}}
	d := HoldingDeleter{Deleter: inner, Held: func() map[string]string { return held }, Residue: residue}
	if err := d.CanDelete(ctx, residue[0]); err != nil || inner.asked != 1 {
		t.Errorf("not held: %v (asked %d), want the inner Prober's nil", err, inner.asked)
	}
	held = map[string]string{fs.RegionGlobal: "a gap"}
	if err := d.CanDelete(ctx, residue[1]); err == nil || !strings.Contains(err.Error(), "held: a gap") || inner.asked != 1 {
		t.Errorf("held: %v (asked %d), want held, the inner not asked", err, inner.asked)
	}
	held = nil
	noProbe := HoldingDeleter{Deleter: ReportOnlyDeleter{}, Residue: residue}
	if err := noProbe.CanDelete(ctx, residue[0]); !errors.Is(err, footprint.ErrNoProbe) {
		t.Errorf("an inner Deleter that is no Prober: %v, want ErrNoProbe", err)
	}
}

// writeFake is a lifecycle table whose writes are recorded.
type writeFake struct {
	lifecycle.API
	puts int
}

func (w *writeFake) PutItem(context.Context, *dynamodb.PutItemInput, ...func(*dynamodb.Options)) (*dynamodb.PutItemOutput, error) {
	w.puts++
	return &dynamodb.PutItemOutput{}, nil
}

// Reap mode's lifecycle client passes its writes through, but never makes a
// table; its reads latch on a refusal, as report mode's do.
func TestLatchedLifecycle(t *testing.T) {
	ctx := context.Background()
	w := &writeFake{}
	l := LatchedLifecycle{API: w, Latch: &Latch{What: "read"}}
	if _, err := l.PutItem(ctx, &dynamodb.PutItemInput{}); err != nil || w.puts != 1 {
		t.Errorf("PutItem = %v, %d puts; want passed through", err, w.puts)
	}
	if _, err := l.CreateTable(ctx, &dynamodb.CreateTableInput{}); !errors.Is(err, ErrNoTableMade) {
		t.Errorf("CreateTable = %v, want ErrNoTableMade", err)
	}
	denied := &failingTable{err: accessDenied}
	l = LatchedLifecycle{API: denied, Latch: &Latch{What: "read"}}
	for k := 0; k < 3; k++ {
		if _, err := l.GetItem(ctx, &dynamodb.GetItemInput{}); err == nil {
			t.Fatal("a denied read succeeded")
		}
	}
	if n := denied.requests(); n != 1 {
		t.Errorf("%d reads after a refusal, want 1", n)
	}

	c, _, err := NewLifecycleClient(func(string) (lifecycle.API, error) { return lifecycletest.New(), nil }, time.Now, ReapOwner())
	if err != nil || c == nil {
		t.Fatalf("NewLifecycleClient = %v, %v", c, err)
	}
	if a, b := ReapOwner(), ReapOwner(); a == b || !strings.HasPrefix(a, ReapOwnerBase+"/") {
		t.Errorf("ReapOwner = %q, %q: want unique, under %q", a, b, ReapOwnerBase)
	}
}
