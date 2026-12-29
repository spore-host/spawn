package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	sdkaws "github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	ec2types "github.com/aws/aws-sdk-go-v2/service/ec2/types"
	"github.com/aws/aws-sdk-go-v2/service/iam"
	iamtypes "github.com/aws/aws-sdk-go-v2/service/iam/types"
	"github.com/aws/aws-sdk-go-v2/service/sqs"
	"github.com/spore-host/libs/footprint"
	"github.com/spore-host/libs/lifecycle"
	libtags "github.com/spore-host/libs/tags"

	"github.com/spore-host/spawn/internal/sdkanswer"
	"github.com/spore-host/spawn/pkg/aws"
	"github.com/spore-host/spawn/pkg/egressproxy/deploy"
	fs "github.com/spore-host/spawn/pkg/footprintspawn"
	"github.com/spore-host/spawn/pkg/instancerole"
	"github.com/spore-host/spawn/pkg/instancerole/instanceroletest"
	"github.com/spore-host/spawn/pkg/poolqueue"
	"github.com/spore-host/spawn/pkg/teardown"
)

// spawn#1653: `spawn teardown --plan`.

const tdAcct = "123456789012"

// recordingDeleter answers every Describe with the planned resource and
// records the deletes.
type recordingDeleter struct{ deleted []string }

func (d *recordingDeleter) Describe(_ context.Context, r footprint.Resource) (footprint.Resource, error) {
	return footprint.Resource{Tags: r.Tags}, nil
}

func (d *recordingDeleter) Delete(_ context.Context, r footprint.Resource) error {
	d.deleted = append(d.deleted, r.ARN)
	return nil
}

func tdPlan(t *testing.T) *footprint.Report {
	t.Helper()
	rep := footprint.NewReport(fs.Tool, tdAcct, time.Now())
	tags := map[string]string{libtags.ManagedBy: "spawn"}
	sg := footprint.Resource{ARN: "arn:aws:ec2:us-east-1:" + tdAcct + ":security-group/sg-1", Type: fs.TypeSecurityGroup, Region: "us-east-1", Name: "spawn-mpi-x", Tags: tags}
	inst := footprint.Resource{ARN: "arn:aws:ec2:us-east-1:" + tdAcct + ":instance/i-0123456789abcdef0", Type: fs.TypeInstance, Region: "us-east-1",
		Name: "i-0123456789abcdef0", Tags: tags, DependsOn: []string{sg.ARN}}
	for _, r := range []*footprint.Resource{&sg, &inst} {
		fs.Finish(r, fs.Facts{Account: tdAcct})
	}
	rep.Resources = []footprint.Resource{sg, inst}
	// Through the wire form, as a plan file is.
	var buf bytes.Buffer
	if err := writeFootprintJSON(&buf, rep, nil); err != nil {
		t.Fatal(err)
	}
	got, err := readTeardownPlan(&buf, "-")
	if err != nil {
		t.Fatal(err)
	}
	return got
}

func noLease(context.Context) (*lifecycle.Lease, error) {
	panic("report mode must not take a lease")
}

// Report is the default and makes no delete call.
func TestTeardownReportModeIsTheDefaultAndDeletesNothing(t *testing.T) {
	if f := teardownCmd.Flags().Lookup("mode"); f == nil || f.DefValue != string(footprint.ModeReport) {
		t.Fatalf("--mode default is not report: %+v", f)
	}
	mode, err := teardownModeOf(string(footprint.ModeReport), false, false)
	if err != nil || mode != footprint.ModeReport {
		t.Fatalf("report mode: %v %v", mode, err)
	}
	d := &recordingDeleter{}
	res, err := executeTeardown(context.Background(), tdPlan(t), tdAcct, mode, d, noLease)
	if err != nil {
		t.Fatal(err)
	}
	if len(d.deleted) != 0 {
		t.Errorf("report mode deleted %v", d.deleted)
	}
	if n := res.Count(footprint.OutcomeWouldDelete); n != 2 {
		t.Errorf("%d would-delete, want 2: %+v", n, res.Actions)
	}
	var out bytes.Buffer
	renderTeardown(&out, res)
	if !strings.Contains(out.String(), "Nothing was deleted") {
		t.Errorf("report output does not say nothing was deleted:\n%s", out.String())
	}
}

// Reap needs --yes, and, until the shared-account lease exists, the hidden
// override.
func TestTeardownReapNeedsYesAndTheNoLeaseOverride(t *testing.T) {
	if _, err := teardownModeOf("reap", false, true); err == nil || !strings.Contains(err.Error(), "--yes") {
		t.Errorf("reap without --yes: %v", err)
	}
	if _, err := teardownModeOf("reap", true, false); err == nil || !strings.Contains(err.Error(), "lease") {
		t.Errorf("reap without the lease override: %v", err)
	}
	if m, err := teardownModeOf("reap", true, true); err != nil || m != footprint.ModeReap {
		t.Errorf("reap with both: %v %v", m, err)
	}
	if _, err := teardownModeOf("delete", true, true); err == nil {
		t.Error("an unknown mode was accepted")
	}
	f := teardownCmd.Flags().Lookup(noLeaseFlag)
	if f == nil || !f.Hidden {
		t.Errorf("--%s is not a hidden flag: %+v", noLeaseFlag, f)
	}
}

// Reap mode runs under a lease and deletes dependents first.
func TestTeardownReapRunsUnderALeaseInOrder(t *testing.T) {
	d := &recordingDeleter{}
	res, err := executeTeardown(context.Background(), tdPlan(t), tdAcct, footprint.ModeReap, d, localLease)
	if err != nil {
		t.Fatalf("reap: %v (%+v)", err, res)
	}
	if len(d.deleted) != 2 || !strings.Contains(d.deleted[0], ":instance/") || !strings.Contains(d.deleted[1], ":security-group/") {
		t.Errorf("deleted %v: want the instance, then its security group", d.deleted)
	}
}

// A plan is carried out only by its tool, in its account, and reap never in
// the infra account.
func TestTeardownRefusesTheWrongPlan(t *testing.T) {
	d := &recordingDeleter{}
	lag := tdPlan(t)
	lag.Tool = libtags.ToolLagotto
	if _, err := executeTeardown(context.Background(), lag, tdAcct, footprint.ModeReport, d, noLease); err == nil {
		t.Error("ran lagotto's footprint")
	}
	if _, err := executeTeardown(context.Background(), tdPlan(t), "999999999999", footprint.ModeReport, d, noLease); err == nil {
		t.Error("ran a plan in another account")
	}
	infra := tdPlan(t)
	infra.Account = fs.InfraAccountID
	if _, err := executeTeardown(context.Background(), infra, fs.InfraAccountID, footprint.ModeReap, d, localLease); err == nil {
		t.Error("reaped in the infra account")
	}
	if len(d.deleted) != 0 {
		t.Errorf("deleted %v", d.deleted)
	}
}

// spawn#1689: `spawn footprint -o json` carries its gaps, and `spawn teardown
// --plan` refuses a plan that has any, in either mode, before reading the
// account, and one that does not say (an older spawn's report).
func TestTeardownRefusesAnIncompletePlan(t *testing.T) {
	rep := footprint.NewReport(fs.Tool, tdAcct, time.Date(2026, 12, 5, 0, 0, 0, 0, time.UTC))
	gap := aws.FootprintGap{Region: "us-east-1", Warning: "us-east-1: cloudformation stacks: AccessDenied"}
	var buf bytes.Buffer
	if err := writeFootprintJSON(&buf, rep, []aws.FootprintGap{gap}); err != nil {
		t.Fatal(err)
	}
	wire := buf.String()
	// libs/footprint's keys first, in its order; then the gaps.
	if !strings.HasPrefix(wire, "{\n  \"schema\": 1,") || !strings.Contains(wire, `"gaps": [`) ||
		!strings.Contains(wire, `"region": "us-east-1"`) || !strings.Contains(wire, `"warning": "us-east-1: cloudformation stacks: AccessDenied"`) {
		t.Errorf("the report's JSON:\n%s", wire)
	}
	if _, err := footprint.Decode(strings.NewReader(wire)); err != nil {
		t.Errorf("footprint.Decode no longer reads the report: %v", err)
	}
	_, err := readTeardownPlan(strings.NewReader(wire), "-")
	if err == nil || !strings.Contains(err.Error(), "incomplete, so it is held") || !strings.Contains(err.Error(), gap.Warning) ||
		!strings.Contains(err.Error(), "Nothing was re-checked or deleted") {
		t.Errorf("a plan with a gap: %v, want it refused, naming the gap", err)
	}
	// An older spawn's report has no "gaps": it cannot say it is complete.
	var old bytes.Buffer
	if err := json.NewEncoder(&old).Encode(rep); err != nil {
		t.Fatal(err)
	}
	if _, err := readTeardownPlan(&old, "-"); err == nil || !strings.Contains(err.Error(), "older than this one") {
		t.Errorf("a plan with no gaps key: %v, want it refused", err)
	}
	// None: read as before.
	buf.Reset()
	if err := writeFootprintJSON(&buf, rep, nil); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(buf.String(), `"gaps": []`) {
		t.Errorf("no gaps is not an empty array:\n%s", buf.String())
	}
	if got, err := readTeardownPlan(&buf, "-"); err != nil || got.Account != tdAcct {
		t.Errorf("a complete plan: %+v, %v", got, err)
	}
}

// --- spawn#1720: teardown keeps what is in use, and what it depends on ----

// tdAccount answers the reads spawn's deleter (pkg/teardown) makes of a
// security group, an instance profile, its role and the role's policy, and
// records every call. eni puts the group on a network interface; attached
// is the policy's attachment count; group names the group (default
// spawn-mpi-x); proxyErr fails the egress proxy inventory; fail fails the
// calls it names ("EC2.DescribeNetworkInterfaces"), and workersErr the read
// of the instances that may use a profile, role or queue. It also answers
// for a placement group, an Elastic IP and a pool queue.
type tdAccount struct {
	mu         sync.Mutex
	calls      []string
	eni        bool
	attached   int32
	group      string
	proxyErr   error
	fail       map[string]error
	workersErr error
}

func (a *tdAccount) answer(service, op string, in any) (any, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.calls = append(a.calls, service+"."+op)
	if err := a.fail[service+"."+op]; err != nil {
		return nil, err
	}
	tags := []iamtypes.Tag{{Key: sdkaws.String(libtags.ManagedBy), Value: sdkaws.String("spawn")}}
	ec2Tags := func(kv ...string) []ec2types.Tag {
		out := []ec2types.Tag{{Key: sdkaws.String(libtags.ManagedBy), Value: sdkaws.String("spawn")}, {Key: sdkaws.String("spawn:managed"), Value: sdkaws.String("true")}}
		for i := 0; i+1 < len(kv); i += 2 {
			out = append(out, ec2types.Tag{Key: sdkaws.String(kv[i]), Value: sdkaws.String(kv[i+1])})
		}
		return out
	}
	old := sdkaws.Time(time.Now().Add(-30 * 24 * time.Hour))
	switch service + "." + op {
	case "EC2.DescribePlacementGroups":
		return &ec2.DescribePlacementGroupsOutput{PlacementGroups: []ec2types.PlacementGroup{{GroupName: sdkaws.String("spawn-pg-x"), Tags: ec2Tags()}}}, nil
	case "EC2.DescribeAddresses":
		return &ec2.DescribeAddressesOutput{Addresses: []ec2types.Address{{AllocationId: sdkaws.String("eipalloc-0123456789abcdef0"),
			PublicIp: sdkaws.String("192.0.2.1"), Tags: ec2Tags(aws.ElasticIPInstanceTagKey, "i-0123456789abcdef0")}}}, nil
	case "SQS.GetQueueUrl":
		return &sqs.GetQueueUrlOutput{QueueUrl: sdkaws.String("https://sqs.us-east-1.amazonaws.com/" + tdAcct + "/spawn-pool-run1")}, nil
	case "EC2.DescribeInstances":
		for _, f := range in.(*ec2.DescribeInstancesInput).Filters {
			if sdkaws.ToString(f.Name) == "tag:"+deploy.ProxyTag && a.proxyErr != nil {
				return nil, a.proxyErr
			}
		}
	case "EC2.DescribeSecurityGroups":
		name := a.group
		if name == "" {
			name = "spawn-mpi-x"
		}
		return &ec2.DescribeSecurityGroupsOutput{SecurityGroups: []ec2types.SecurityGroup{{GroupId: sdkaws.String("sg-1"),
			GroupName: sdkaws.String(name), VpcId: sdkaws.String("vpc-1"),
			Tags: []ec2types.Tag{{Key: sdkaws.String(libtags.ManagedBy), Value: sdkaws.String("spawn")}}}}}, nil
	case "EC2.DescribeNetworkInterfaces":
		if a.eni {
			return &ec2.DescribeNetworkInterfacesOutput{NetworkInterfaces: []ec2types.NetworkInterface{{}}}, nil
		}
	case "IAM.GetInstanceProfile":
		return &iam.GetInstanceProfileOutput{InstanceProfile: &iamtypes.InstanceProfile{InstanceProfileName: sdkaws.String("spawn-instance-abc"),
			CreateDate: old, Tags: tags, Roles: []iamtypes.Role{{RoleName: sdkaws.String("spawn-instance-abc")}}}}, nil
	case "IAM.GetRole":
		return &iam.GetRoleOutput{Role: &iamtypes.Role{RoleName: sdkaws.String("spawn-instance-abc"), CreateDate: old,
			RoleLastUsed: &iamtypes.RoleLastUsed{LastUsedDate: old}, Tags: tags}}, nil
	case "IAM.GetPolicy":
		return &iam.GetPolicyOutput{Policy: &iamtypes.Policy{Arn: in.(*iam.GetPolicyInput).PolicyArn, PolicyName: sdkaws.String("spored-policy-v3"),
			AttachmentCount: sdkaws.Int32(a.attached), Tags: tags}}, nil
	}
	return nil, nil
}

// mutations are the calls that change the account.
func (a *tdAccount) mutations() []string {
	a.mu.Lock()
	defer a.mu.Unlock()
	var out []string
	for _, c := range a.calls {
		op := c[strings.Index(c, ".")+1:]
		for _, p := range []string{"Delete", "Terminate", "Release", "Remove", "Detach", "Revoke", "Disassociate", "Cancel"} {
			if strings.HasPrefix(op, p) {
				out = append(out, c)
			}
		}
	}
	return out
}

// tdDeleter is spawn's own deleter over a, with liveProfiles on live
// instances.
func tdDeleter(t *testing.T, a *tdAccount, liveProfiles ...string) footprint.Deleter {
	t.Helper()
	refs, err := instancerole.CollectReferences(context.Background(), noScheduleRefs{})
	if err != nil {
		t.Fatal(err)
	}
	u := poolqueue.InUse{Profiles: map[string]bool{}, RunIDs: map[string]bool{}, Regions: map[string]bool{"us-east-1": true}}
	for _, p := range liveProfiles {
		u.Profiles[p] = true
	}
	return teardown.New(sdkanswer.Config("us-east-1", a.answer), teardown.Options{Account: tdAcct, RoleReferences: refs,
		Workers: func(context.Context) (poolqueue.InUse, error) { return u, a.workersErr }})
}

// planFile is rs, finished by the footprint's rules from facts, written as
// `spawn footprint -o json` writes a plan and read back as `spawn teardown
// --plan` reads it.
func planFile(t *testing.T, rs []footprint.Resource, facts map[string]fs.Facts) *footprint.Report {
	t.Helper()
	rep := footprint.NewReport(fs.Tool, tdAcct, time.Now())
	for i := range rs {
		f := facts[rs[i].ARN]
		f.Account = tdAcct
		fs.Finish(&rs[i], f)
	}
	rep.Resources = rs
	var buf bytes.Buffer
	if err := writeFootprintJSON(&buf, rep, nil); err != nil {
		t.Fatal(err)
	}
	got, err := readTeardownPlan(&buf, "-")
	if err != nil {
		t.Fatal(err)
	}
	return got
}

const (
	tdSG      = "arn:aws:ec2:us-east-1:" + tdAcct + ":security-group/sg-1"
	tdProfile = "arn:aws:iam::" + tdAcct + ":instance-profile/spawn-instance-abc"
	tdRole    = "arn:aws:iam::" + tdAcct + ":role/spawn-instance-abc"
	tdPolicy  = "arn:aws:iam::" + tdAcct + ":policy/spore-host/spored-policy-v3"
	tdInst    = "arn:aws:ec2:us-east-1:" + tdAcct + ":instance/i-0123456789abcdef0"
	tdQueue   = "arn:aws:sqs:us-east-1:" + tdAcct + ":spawn-pool-run1"
)

func tdResources() []footprint.Resource {
	tags := func() map[string]string {
		return map[string]string{libtags.ManagedBy: "spawn", "spawn:managed": "true"}
	}
	return []footprint.Resource{
		{ARN: tdPolicy, Type: fs.TypeManagedPolicy, Region: fs.RegionGlobal, Name: "spored-policy-v3", Tags: tags()},
		{ARN: tdRole, Type: fs.TypeRole, Region: fs.RegionGlobal, Name: "spawn-instance-abc", Tags: tags(), DependsOn: []string{tdPolicy}},
		{ARN: tdProfile, Type: fs.TypeInstanceProfile, Region: fs.RegionGlobal, Name: "spawn-instance-abc", Tags: tags(), DependsOn: []string{tdRole}},
		{ARN: tdSG, Type: fs.TypeSecurityGroup, Region: "us-east-1", Name: "spawn-mpi-x", Tags: tags()},
	}
}

// A plan file written while everything in it was idle, carried out after a
// network interface took the security group and a running instance the
// profile: the re-check refuses both, in either mode, keeps the role and
// policy behind the profile, and deletes nothing. The result says so, in
// the table and in the JSON.
func TestTeardownKeepsWhatCameIntoUseSinceThePlan(t *testing.T) {
	for _, mode := range []footprint.Mode{footprint.ModeReport, footprint.ModeReap} {
		t.Run(string(mode), func(t *testing.T) {
			idle := map[string]fs.Facts{tdPolicy: {Residue: "attached only to 1 role(s) listed here, which teardown removes first"}}
			plan := planFile(t, tdResources(), idle)
			for _, r := range plan.Resources {
				if !r.Deletable {
					t.Fatalf("the idle plan: %s is not deletable (%s)", r.Name, r.Reason)
				}
			}
			a := &tdAccount{eni: true, attached: 1}
			res, err := executeTeardown(context.Background(), plan, tdAcct, mode, tdDeleter(t, a, "spawn-instance-abc"), localLease)
			if res == nil {
				t.Fatalf("execute: %v", err)
			}
			if err := teardownExitError(res, err); err != nil {
				t.Errorf("keeping what is in use is an error: %v", err)
			}
			got := map[string]footprint.Action{}
			for _, act := range res.Actions {
				got[act.ARN] = act
			}
			for arn, want := range map[string]footprint.Outcome{
				tdSG: footprint.OutcomeRefused, tdProfile: footprint.OutcomeRefused,
				tdRole: footprint.OutcomeSkipped, tdPolicy: footprint.OutcomeSkipped,
			} {
				if got[arn].Outcome != want {
					t.Errorf("%s: %s (%s), want %s", arn, got[arn].Outcome, got[arn].Reason, want)
				}
			}
			if m := a.mutations(); len(m) != 0 {
				t.Errorf("changed the account: %v", m)
			}
			var table, js bytes.Buffer
			renderTeardown(&table, res)
			if !strings.Contains(table.String(), "refused 2, skipped 2") || !strings.Contains(table.String(), "on 1 network interface(s)") {
				t.Errorf("the table:\n%s", table.String())
			}
			if err := json.NewEncoder(&js).Encode(res); err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(js.String(), `"outcome":"refused","reason":"at the re-check: in use: attached to a live instance"`) {
				t.Errorf("the JSON does not say why the profile was kept:\n%s", js.String())
			}
		})
	}
}

// An egress proxy's group whose proxy cannot be read is not deleted, in
// either mode, and the teardown fails, saying why: not knowing whether the
// proxy runs is not the same as knowing it does (spawn#1731 review, round 1,
// 3). Before, a denied or throttled read was reported refused, in use, and
// the teardown exited 0.
func TestTeardownFailsWhenTheEgressProxyCannotBeRead(t *testing.T) {
	denied := errors.New("UnauthorizedOperation: ec2:DescribeInstances is not allowed (fake)")
	for _, mode := range []footprint.Mode{footprint.ModeReport, footprint.ModeReap} {
		t.Run(string(mode), func(t *testing.T) {
			rs := tdResources()[3:] // the security group
			rs[0].Name = deploy.ClientsGroupName("vpc-1")
			plan := planFile(t, rs, nil)
			a := &tdAccount{group: deploy.ClientsGroupName("vpc-1"), proxyErr: denied}
			res, err := executeTeardown(context.Background(), plan, tdAcct, mode, tdDeleter(t, a), localLease)
			if res == nil {
				t.Fatalf("execute: %v", err)
			}
			if act := res.Actions[0]; act.Outcome != footprint.OutcomeFailed {
				t.Errorf("the group: %s (%s), want failed", act.Outcome, act.Reason)
			}
			if err := teardownExitError(res, err); !errors.Is(err, denied) {
				t.Errorf("the exit error: %v, want the inventory's", err)
			}
			if m := a.mutations(); len(m) != 0 {
				t.Errorf("changed the account: %v", m)
			}
		})
	}
}

// A re-check that cannot read what may be using a resource keeps it, in
// either mode, and the teardown fails: the row is failed with the read's
// error, not refused as in use, and the exit is non-zero (spawn#1735). Before,
// a denied region or a throttled read kept everything and exited 0. One case
// per read: network interfaces, instances, the workers, instance profiles.
func TestTeardownFailsWhenARecheckCannotRead(t *testing.T) {
	denied := errors.New("UnauthorizedOperation: denied by a service control policy (fake)")
	const (
		pg    = "arn:aws:ec2:us-east-1:" + tdAcct + ":placement-group/spawn-pg-x"
		eip   = "arn:aws:ec2:us-east-1:" + tdAcct + ":elastic-ip/eipalloc-0123456789abcdef0"
		queue = "arn:aws:sqs:us-east-1:" + tdAcct + ":spawn-pool-run1"
	)
	tags := func() map[string]string {
		return map[string]string{libtags.ManagedBy: "spawn", "spawn:managed": "true"}
	}
	byARN := map[string]footprint.Resource{}
	for _, r := range tdResources() {
		byARN[r.ARN] = r
	}
	profile := byARN[tdProfile]
	profile.DependsOn = nil // its own row, not ahead of the role's
	for _, c := range []struct {
		read string
		fail map[string]error
		// workers fails the read of the instances that may use a resource.
		workers bool
		rs      []footprint.Resource
		// failed are the rows whose re-check fails; every other is skipped
		// behind one.
		failed []string
	}{
		{"network interfaces", map[string]error{"EC2.DescribeNetworkInterfaces": denied}, false,
			[]footprint.Resource{byARN[tdSG]}, []string{tdSG}},
		{"instances", map[string]error{"EC2.DescribeInstances": denied}, false,
			[]footprint.Resource{
				{ARN: pg, Type: fs.TypePlacementGroup, Region: "us-east-1", Name: "spawn-pg-x", Tags: tags()},
				{ARN: eip, Type: fs.TypeEIP, Region: "us-east-1", Name: "eipalloc-0123456789abcdef0",
					Tags: map[string]string{libtags.ManagedBy: "spawn", "spawn:managed": "true", aws.ElasticIPInstanceTagKey: "i-0123456789abcdef0"}},
			}, []string{pg, eip}},
		{"workers", nil, true,
			[]footprint.Resource{profile, byARN[tdRole], byARN[tdPolicy],
				{ARN: queue, Type: fs.TypeQueue, Region: "us-east-1", Name: "spawn-pool-run1", Tags: tags()}},
			[]string{tdProfile, tdRole, queue}},
		{"instance profiles", map[string]error{"IAM.ListInstanceProfilesForRole": denied}, false,
			[]footprint.Resource{profile, byARN[tdRole], byARN[tdPolicy]}, []string{tdProfile, tdRole}},
	} {
		for _, mode := range []footprint.Mode{footprint.ModeReport, footprint.ModeReap} {
			t.Run(c.read+"/"+string(mode), func(t *testing.T) {
				a := &tdAccount{fail: c.fail}
				if c.workers {
					a.workersErr = denied
				}
				plan := planFile(t, append([]footprint.Resource(nil), c.rs...), nil)
				res, err := executeTeardown(context.Background(), plan, tdAcct, mode, tdDeleter(t, a), localLease)
				if res == nil {
					t.Fatalf("execute: %v", err)
				}
				for _, act := range res.Actions {
					switch {
					case slices.Contains(c.failed, act.ARN):
						if act.Outcome != footprint.OutcomeFailed || !errors.Is(act.Err, denied) || errors.Is(act.Err, teardown.ErrInUse) {
							t.Errorf("%s: %s (%s, %v), want failed with the read's error", act.Name, act.Outcome, act.Reason, act.Err)
						}
					case act.Outcome != footprint.OutcomeSkipped:
						t.Errorf("%s: %s (%s), want skipped behind a failed re-check", act.Name, act.Outcome, act.Reason)
					}
				}
				if got := len(res.Actions); got != len(c.rs) {
					t.Errorf("%d rows, want %d", got, len(c.rs))
				}
				if err := teardownExitError(res, err); !errors.Is(err, denied) {
					t.Errorf("the exit error: %v, want the read's (a non-zero exit)", err)
				}
				if m := a.mutations(); len(m) != 0 {
					t.Errorf("changed the account: %v", m)
				}
			})
		}
	}
}

// The help's list of what is in use (cmd/teardown.go, spawn#1720), held to
// the behaviour: each kind it names, as the footprint classes it, is refused
// in either mode (left for now, libs#99), and what it depends on skipped;
// nothing is read for it, nothing deleted, and the exit is 0. A kind added to
// the help without a case here fails, and so does a case the help no longer
// names.
func TestTeardownHelpsInUseListIsRefused(t *testing.T) {
	long := strings.Join(strings.Fields(teardownCmd.Long), " ")
	_, rest, ok := strings.Cut(long, "Anything in use (")
	list, tail, ok2 := strings.Cut(rest, ")")
	if !ok || !ok2 || !strings.HasPrefix(tail, " is refused, and what it depends on is skipped: both are left for now") {
		t.Fatalf("the help no longer says what is in use is refused, and what it depends on skipped:\n%s", teardownCmd.Long)
	}
	type kind struct {
		r     footprint.Resource
		inUse string
	}
	all := tdResources()
	byARN := map[string]footprint.Resource{}
	for _, r := range all {
		byARN[r.ARN] = r
	}
	tags := byARN[tdSG].Tags
	kinds := map[string]kind{
		"a live instance": {footprint.Resource{ARN: tdInst, Type: fs.TypeInstance, Region: "us-east-1", Name: "i-0123456789abcdef0", Tags: tags,
			DependsOn: []string{tdSG}}, "instance is running"},
		"an instance profile on one":              {byARN[tdProfile], "attached to a live instance"},
		"a security group on a network interface": {byARN[tdSG], "on 1 network interface(s)"},
		"a pool with workers": {footprint.Resource{ARN: tdQueue, Type: fs.TypeQueue, Region: "us-east-1", Name: "spawn-pool-run1", Tags: tags},
			"the pool has live workers"},
		"a policy attached to anything teardown does not remove first": {byARN[tdPolicy],
			"attached to 1 user(s), group(s) or role(s) this footprint does not list"},
	}
	named := map[string]bool{}
	for _, item := range strings.Split(list, ", ") {
		named[item] = true
		k, ok := kinds[item]
		if !ok {
			t.Errorf("the help says %q is refused, and no case here shows it", item)
			continue
		}
		for _, mode := range []footprint.Mode{footprint.ModeReport, footprint.ModeReap} {
			rs := []footprint.Resource{k.r}
			for _, d := range k.r.DependsOn {
				rs = append(rs, byARN[d])
			}
			plan := planFile(t, rs, map[string]fs.Facts{k.r.ARN: {InUse: k.inUse}})
			a := &tdAccount{}
			res, err := executeTeardown(context.Background(), plan, tdAcct, mode, tdDeleter(t, a), localLease)
			if res == nil {
				t.Fatalf("%s: %v", item, err)
			}
			for _, act := range res.Actions {
				want := footprint.OutcomeSkipped
				if act.ARN == k.r.ARN {
					want = footprint.OutcomeRefused
					if act.Reason != footprint.ReasonInUse+" (active: "+k.inUse+")" {
						t.Errorf("%s, %s mode: refused for %q, want the footprint's reason", item, mode, act.Reason)
					}
				}
				if act.Outcome != want {
					t.Errorf("%s, %s mode: %s %s (%s), want %s", item, mode, act.Outcome, act.Name, act.Reason, want)
				}
			}
			if err := teardownExitError(res, err); err != nil {
				t.Errorf("%s, %s mode: exit error %v, want none", item, mode, err)
			}
			if len(a.calls) != 0 {
				t.Errorf("%s, %s mode: the account was read or changed for what the plan keeps: %v", item, mode, a.calls)
			}
		}
	}
	for item := range kinds {
		if !named[item] {
			t.Errorf("the help no longer names %q among what is in use", item)
		}
	}
}

// Gate (#1795): `spawn teardown` reads the schedules through the source
// `spawn cleanup --instance-roles` and the reaper use. A schedules table that
// does not exist leaves the references collected and naming nothing, with a
// note, so pkg/teardown's re-decision of a per-task role (instancerole.Inspect)
// may delete it. Any other failure, the words "not found" alone included,
// leaves them uncollected, and Inspect refuses every per-task role.
func TestTeardownRoleReferencesWithoutASchedulesTable(t *testing.T) {
	ctx := context.Background()
	for _, c := range []struct {
		name       string
		err        error
		wantNote   string
		wantDelete bool
		wantReason string
		wantRefuse bool
	}{
		{name: "table present", wantReason: "referenced by schedule sched-defaults"},
		{name: "no table", err: instanceroletest.NoScheduleTable(), wantNote: "the table does not exist, so no schedule names a spawn-instance-* role", wantDelete: true},
		{name: "access denied", err: errors.New("AccessDeniedException: not authorized to perform dynamodb:Scan"), wantNote: "could not be read", wantRefuse: true},
		{name: "not found, as text", err: errors.New("ResourceNotFoundException: Requested resource not found"), wantNote: "could not be read", wantRefuse: true},
	} {
		t.Run(c.name, func(t *testing.T) {
			s := instanceroletest.New()
			s.Schedules.Err = c.err
			refs, note := collectTeardownRoleReferences(ctx, s.Source())
			if (c.wantNote == "") != (note == "") || !strings.Contains(note, c.wantNote) {
				t.Errorf("note %q, want one containing %q", note, c.wantNote)
			}
			d, _, err := instancerole.Inspect(ctx, s.IAM, instanceroletest.RoleDefaults, map[string]bool{}, refs, s.Now, instancerole.Options{})
			if c.wantRefuse {
				if !errors.Is(err, instancerole.ErrReferencesNotCollected) {
					t.Errorf("Inspect err %v, want ErrReferencesNotCollected", err)
				}
				return
			}
			if err != nil || d.Delete != c.wantDelete || (c.wantReason != "" && d.Reason != c.wantReason) {
				t.Errorf("Inspect = delete %v %q, err %v; want delete %v %q", d.Delete, d.Reason, err, c.wantDelete, c.wantReason)
			}
		})
	}
}
