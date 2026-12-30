package teardown

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	ec2types "github.com/aws/aws-sdk-go-v2/service/ec2/types"
	"github.com/aws/aws-sdk-go-v2/service/iam"
	iamtypes "github.com/aws/aws-sdk-go-v2/service/iam/types"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	s3types "github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/aws/aws-sdk-go-v2/service/sqs"
	"github.com/spore-host/libs/footprint"
	"github.com/spore-host/libs/lifecycle"
	"github.com/spore-host/libs/lifecycle/lifecycletest"
	libtags "github.com/spore-host/libs/tags"

	"github.com/spore-host/spawn/internal/sdkanswer"
	"github.com/spore-host/spawn/pkg/bucketsweep"
	"github.com/spore-host/spawn/pkg/egressproxy/deploy"
	fs "github.com/spore-host/spawn/pkg/footprintspawn"
	"github.com/spore-host/spawn/pkg/instancerole"
	"github.com/spore-host/spawn/pkg/poolqueue"
	"github.com/spore-host/spawn/pkg/taskproto"
)

const acct = "123456789012"

var (
	ctx  = context.Background()
	now  = time.Date(2026, 11, 16, 12, 0, 0, 0, time.UTC)
	long = now.Add(-30 * 24 * time.Hour)
)

func spawnTags(kv ...string) map[string]string {
	m := map[string]string{libtags.ManagedBy: "spawn", "spawn:managed": "true"}
	for i := 0; i+1 < len(kv); i += 2 {
		m[kv[i]] = kv[i+1]
	}
	return m
}

func iamT(m map[string]string) []iamtypes.Tag {
	var out []iamtypes.Tag
	for k, v := range m {
		out = append(out, iamtypes.Tag{Key: aws.String(k), Value: aws.String(v)})
	}
	return out
}

func ec2T(m map[string]string) []ec2types.Tag {
	var out []ec2types.Tag
	for k, v := range m {
		out = append(out, ec2types.Tag{Key: aws.String(k), Value: aws.String(v)})
	}
	return out
}

// account is a small stateful account: a per-task role and its profile and
// spored policy, a security group, a volume, and whatever extra a test adds.
// It records every call, and deletes take effect.
type account struct {
	mu      sync.Mutex
	calls   []string
	gone    map[string]bool
	tags    map[string]map[string]string // live tags by name, when a test overrides them
	eniOn   map[string]bool              // security groups a network interface carries
	extraSG map[string]string            // id -> name
	// instances are the instances there, by id: their state.
	instances map[string]string
	// proxies are the VPCs with a live egress proxy instance.
	proxies map[string]bool
	// attached are the roles each policy is attached to, by policy ARN;
	// DetachRolePolicy and DeleteRole take a role off.
	attached map[string]map[string]bool
	// lag is how many reads of a policy's attachment count (GetPolicy, and
	// the check DeletePolicy makes) still count a role after it is taken
	// off: IAM's eventual consistency. lagging are those left, by policy.
	lag     int
	lagging map[string][]int
	// proxyErr fails the egress proxy inventory (deploy.Inventory), and
	// listErr the read of a role's attached policies.
	proxyErr, listErr error
	// workers are what poolqueue.WorkersInUseByRegion finds, and
	// workersErr its error.
	workers    poolqueue.InUse
	workersErr error
	// profileCreated is every profile's creation time; zero: long ago.
	profileCreated time.Time
	// outOfProfile are the roles taken out of their same-name profile
	// (RemoveRoleFromInstanceProfile). A profile holds its role while the
	// role exists and is not here, and IAM refuses to delete a profile
	// that holds one (DeleteConflict).
	outOfProfile map[string]bool
	// before runs, under the lock, before the call it is keyed by
	// ("IAM.DeleteInstanceProfile"): what changes in the account just then.
	before map[string]func()
	// errOn is what the call it is keyed by ("IAM.GetRole") answers with,
	// once a test or a before hook sets it: a read that fails.
	errOn map[string]error
	// otherProfiles are the instance profiles, besides its same-name one,
	// ListInstanceProfilesForRole lists a role in; roleLastUsed is when IAM
	// last saw the roles used (zero: long ago).
	otherProfiles []string
	roleLastUsed  time.Time
	// slept are the deleter's waits.
	slept []time.Duration
}

func newAccount() *account {
	return &account{gone: map[string]bool{}, tags: map[string]map[string]string{}, eniOn: map[string]bool{},
		extraSG: map[string]string{"sg-idle": "spawn-mpi-x"}, instances: map[string]string{}, proxies: map[string]bool{},
		attached: map[string]map[string]bool{}, lagging: map[string][]int{}, outOfProfile: map[string]bool{}, before: map[string]func(){},
		errOn:   map[string]error{},
		workers: poolqueue.InUse{Profiles: map[string]bool{}, RunIDs: map[string]bool{}, Regions: map[string]bool{"us-east-1": true}}}
}

// inProfile reports whether role n is in its same-name profile.
func (a *account) inProfile(n string) bool { return !a.gone["role/"+n] && !a.outOfProfile[n] }

// attach attaches policy to role.
func (a *account) attach(policy, role string) {
	if a.attached[policy] == nil {
		a.attached[policy] = map[string]bool{}
	}
	a.attached[policy][role] = true
}

// detach takes role off every policy attached to it.
func (a *account) detach(role string) {
	for arn := range a.attached {
		a.detachFrom(arn, role)
	}
}

// detachFrom takes role off policy, which IAM goes on counting for a.lag
// reads.
func (a *account) detachFrom(policy, role string) {
	if !a.attached[policy][role] {
		return
	}
	delete(a.attached[policy], role)
	if a.lag > 0 {
		a.lagging[policy] = append(a.lagging[policy], a.lag)
	}
}

// count is policy's attachment count as IAM reports it now: a read.
func (a *account) count(policy string) int32 {
	n := int32(len(a.attached[policy]))
	for i, left := range a.lagging[policy] {
		if left > 0 {
			n++
			a.lagging[policy][i]--
		}
	}
	return n
}

func (a *account) liveTags(name string) map[string]string {
	if t, ok := a.tags[name]; ok {
		return t
	}
	return spawnTags()
}

func (a *account) answer(service, op string, in any) (any, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.calls = append(a.calls, service+"."+op)
	if f := a.before[service+"."+op]; f != nil {
		f()
	}
	if err := a.errOn[service+"."+op]; err != nil {
		return nil, err
	}
	noSuch := &iamtypes.NoSuchEntityException{Message: aws.String("gone (fake)")}
	switch service + "." + op {
	case "IAM.GetRole":
		n := aws.ToString(in.(*iam.GetRoleInput).RoleName)
		if a.gone["role/"+n] {
			return nil, noSuch
		}
		used := long
		if !a.roleLastUsed.IsZero() {
			used = a.roleLastUsed
		}
		return &iam.GetRoleOutput{Role: &iamtypes.Role{RoleName: aws.String(n), CreateDate: aws.Time(long),
			RoleLastUsed: &iamtypes.RoleLastUsed{LastUsedDate: aws.Time(used)}, Tags: iamT(a.liveTags(n))}}, nil
	case "IAM.GetInstanceProfile":
		n := aws.ToString(in.(*iam.GetInstanceProfileInput).InstanceProfileName)
		if a.gone["profile/"+n] {
			return nil, noSuch
		}
		created := long
		if !a.profileCreated.IsZero() {
			created = a.profileCreated
		}
		var roles []iamtypes.Role
		if a.inProfile(n) {
			roles = []iamtypes.Role{{RoleName: aws.String(n)}}
		}
		return &iam.GetInstanceProfileOutput{InstanceProfile: &iamtypes.InstanceProfile{InstanceProfileName: aws.String(n),
			CreateDate: aws.Time(created), Tags: iamT(a.liveTags(n)), Roles: roles}}, nil
	case "IAM.ListInstanceProfilesForRole":
		n := aws.ToString(in.(*iam.ListInstanceProfilesForRoleInput).RoleName)
		out := &iam.ListInstanceProfilesForRoleOutput{}
		if !a.gone["profile/"+n] {
			out.InstanceProfiles = append(out.InstanceProfiles, iamtypes.InstanceProfile{InstanceProfileName: aws.String(n)})
		}
		for _, o := range a.otherProfiles {
			out.InstanceProfiles = append(out.InstanceProfiles, iamtypes.InstanceProfile{InstanceProfileName: aws.String(o)})
		}
		return out, nil
	case "IAM.RemoveRoleFromInstanceProfile":
		a.outOfProfile[aws.ToString(in.(*iam.RemoveRoleFromInstanceProfileInput).RoleName)] = true
	case "IAM.DeleteInstanceProfile":
		n := aws.ToString(in.(*iam.DeleteInstanceProfileInput).InstanceProfileName)
		switch {
		case a.gone["profile/"+n]:
			return nil, noSuch
		case a.inProfile(n):
			return nil, &iamtypes.DeleteConflictException{Message: aws.String("must remove roles from instance profile first (fake)")}
		}
		a.gone["profile/"+n] = true
	case "IAM.ListAttachedRolePolicies":
		if a.listErr != nil {
			return nil, a.listErr
		}
		n := aws.ToString(in.(*iam.ListAttachedRolePoliciesInput).RoleName)
		out := &iam.ListAttachedRolePoliciesOutput{}
		for arn, roles := range a.attached {
			if roles[n] {
				out.AttachedPolicies = append(out.AttachedPolicies, iamtypes.AttachedPolicy{PolicyArn: aws.String(arn)})
			}
		}
		return out, nil
	case "IAM.DetachRolePolicy":
		d := in.(*iam.DetachRolePolicyInput)
		a.detachFrom(aws.ToString(d.PolicyArn), aws.ToString(d.RoleName))
	case "IAM.DeleteRole":
		// IAM refuses to delete a role an instance profile holds.
		n := aws.ToString(in.(*iam.DeleteRoleInput).RoleName)
		if a.inProfile(n) && !a.gone["profile/"+n] {
			return nil, &iamtypes.DeleteConflictException{Message: aws.String("must remove roles from instance profile first (fake)")}
		}
		a.gone["role/"+n] = true
		a.detach(n)
	case "IAM.GetPolicy":
		arn := aws.ToString(in.(*iam.GetPolicyInput).PolicyArn)
		if a.gone[arn] {
			return nil, noSuch
		}
		name := arn[strings.LastIndex(arn, "/")+1:]
		return &iam.GetPolicyOutput{Policy: &iamtypes.Policy{Arn: aws.String(arn), PolicyName: aws.String(name),
			AttachmentCount: aws.Int32(a.count(arn)), Tags: iamT(a.liveTags(name))}}, nil
	case "IAM.DeletePolicy":
		arn := aws.ToString(in.(*iam.DeletePolicyInput).PolicyArn)
		if a.count(arn) > 0 {
			return nil, &iamtypes.DeleteConflictException{Message: aws.String("attached (fake)")}
		}
		a.gone[arn] = true
	case "EC2.DescribeSecurityGroups":
		id := in.(*ec2.DescribeSecurityGroupsInput).Filters[0].Values[0]
		name, ok := a.extraSG[id]
		if !ok || a.gone[id] {
			return &ec2.DescribeSecurityGroupsOutput{}, nil
		}
		return &ec2.DescribeSecurityGroupsOutput{SecurityGroups: []ec2types.SecurityGroup{{GroupId: aws.String(id),
			GroupName: aws.String(name), VpcId: aws.String("vpc-1"), Tags: ec2T(a.liveTags(name))}}}, nil
	case "EC2.DescribeNetworkInterfaces":
		id := in.(*ec2.DescribeNetworkInterfacesInput).Filters[0].Values[0]
		if a.eniOn[id] {
			return &ec2.DescribeNetworkInterfacesOutput{NetworkInterfaces: []ec2types.NetworkInterface{{}}}, nil
		}
	case "EC2.DeleteSecurityGroup":
		a.gone[aws.ToString(in.(*ec2.DeleteSecurityGroupInput).GroupId)] = true
	case "EC2.DescribeInstances":
		out := &ec2.DescribeInstancesOutput{}
		for _, f := range in.(*ec2.DescribeInstancesInput).Filters {
			switch aws.ToString(f.Name) {
			case "instance-id":
				for _, id := range f.Values {
					if st, ok := a.instances[id]; ok {
						out.Reservations = append(out.Reservations, ec2types.Reservation{Instances: []ec2types.Instance{{InstanceId: aws.String(id),
							State: &ec2types.InstanceState{Name: ec2types.InstanceStateName(st)}, Tags: ec2T(spawnTags())}}})
					}
				}
			case "tag:" + deploy.ProxyTag:
				// The egress proxy inventory, by VPC (deploy.Inventory).
				if a.proxyErr != nil {
					return nil, a.proxyErr
				}
				for _, vpc := range f.Values {
					if a.proxies[vpc] {
						out.Reservations = append(out.Reservations, ec2types.Reservation{Instances: []ec2types.Instance{{
							InstanceId: aws.String("i-0proxy0000000000"), VpcId: aws.String(vpc),
							State: &ec2types.InstanceState{Name: ec2types.InstanceStateNameRunning},
							Tags:  ec2T(spawnTags(deploy.ProxyTag, vpc))}}})
					}
				}
			}
		}
		return out, nil
	case "EC2.TerminateInstances":
		for _, id := range in.(*ec2.TerminateInstancesInput).InstanceIds {
			a.instances[id] = "shutting-down"
		}
	case "EC2.DescribeVolumes":
		id := in.(*ec2.DescribeVolumesInput).Filters[0].Values[0]
		if a.gone[id] {
			return &ec2.DescribeVolumesOutput{}, nil
		}
		return &ec2.DescribeVolumesOutput{Volumes: []ec2types.Volume{{VolumeId: aws.String(id), State: ec2types.VolumeStateAvailable, Tags: ec2T(spawnTags())}}}, nil
	case "EC2.DeleteVolume":
		a.gone[aws.ToString(in.(*ec2.DeleteVolumeInput).VolumeId)] = true
	case "SQS.GetQueueUrl":
		n := aws.ToString(in.(*sqs.GetQueueUrlInput).QueueName)
		return &sqs.GetQueueUrlOutput{QueueUrl: aws.String("https://sqs.us-east-1.amazonaws.com/" + acct + "/" + n)}, nil
	case "SQS.ListQueueTags":
		url := aws.ToString(in.(*sqs.ListQueueTagsInput).QueueUrl)
		return &sqs.ListQueueTagsOutput{Tags: a.liveTags(url[strings.LastIndex(url, "/")+1:])}, nil
	case "SQS.GetQueueAttributes":
		return &sqs.GetQueueAttributesOutput{Attributes: map[string]string{"ApproximateNumberOfMessages": "0",
			"ApproximateNumberOfMessagesNotVisible": "0", "ApproximateNumberOfMessagesDelayed": "0", "CreatedTimestamp": "1"}}, nil
	}
	return nil, nil
}

// deletes is the delete calls made, in order.
func (a *account) deletes() []string {
	a.mu.Lock()
	defer a.mu.Unlock()
	var out []string
	for _, c := range a.calls {
		op := c[strings.Index(c, ".")+1:]
		for _, p := range []string{"Delete", "Terminate", "Release", "Remove", "Detach", "Revoke"} {
			if strings.HasPrefix(op, p) {
				out = append(out, c)
				break
			}
		}
	}
	return out
}

// noSchedules is a reference source naming no role.
type noSchedules struct{}

func (noSchedules) Describe() string { return "no schedules" }
func (noSchedules) ProfileReferences(context.Context) (map[string][]string, error) {
	return map[string][]string{}, nil
}

func collected(t *testing.T) instancerole.References {
	t.Helper()
	refs, err := instancerole.CollectReferences(ctx, noSchedules{})
	if err != nil {
		t.Fatal(err)
	}
	return refs
}

func newDeleter(t *testing.T, a *account) footprint.ByType {
	t.Helper()
	return New(sdkanswer.Config("us-east-1", a.answer), Options{
		Account: acct, Now: func() time.Time { return now }, RoleReferences: collected(t),
		Workers: func(context.Context) (poolqueue.InUse, error) { return a.workers, a.workersErr },
		sleep: func(_ context.Context, d time.Duration) error {
			a.mu.Lock()
			defer a.mu.Unlock()
			a.slept = append(a.slept, d)
			return nil
		},
	})
}

// testLease is a lease nobody contends for.
func testLease(t *testing.T) *lifecycle.Lease {
	t.Helper()
	f := lifecycletest.New()
	c, err := lifecycle.New(lifecycle.Options{DynamoDB: func(string) (lifecycle.API, error) { return f, nil }})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := c.Observe(ctx, fs.Tool, "test", false); err != nil {
		t.Fatal(err)
	}
	l, err := c.Claim(ctx, fs.Tool, "test", 0)
	if err != nil {
		t.Fatal(err)
	}
	return l
}

const (
	roleARN    = "arn:aws:iam::" + acct + ":role/spawn-instance-abc"
	profileARN = "arn:aws:iam::" + acct + ":instance-profile/spawn-instance-abc"
	policyARN  = "arn:aws:iam::" + acct + ":policy/spore-host/spored-policy-v3"
	sgARN      = "arn:aws:ec2:us-east-1:" + acct + ":security-group/sg-idle"
	volARN     = "arn:aws:ec2:us-east-1:" + acct + ":volume/vol-0123456789abcdef0"
)

// planned is a resource as `spawn footprint -o json` reports it, finished by
// the footprint's own rules.
func planned(arn, typ, region, name string, tags map[string]string, f fs.Facts) footprint.Resource {
	r := footprint.Resource{ARN: arn, Type: typ, Region: region, Name: name, Tags: tags}
	f.Account = acct
	fs.Finish(&r, f)
	return r
}

// The plan is listed policy first, so only DependsOn can put the role and the
// profile before it.
func iamPlan() []footprint.Resource {
	pol := planned(policyARN, fs.TypeManagedPolicy, fs.RegionGlobal, "spored-policy-v3", spawnTags(), fs.Facts{})
	role := planned(roleARN, fs.TypeRole, fs.RegionGlobal, "spawn-instance-abc", spawnTags(), fs.Facts{})
	role.DependsOn = []string{policyARN}
	prof := planned(profileARN, fs.TypeInstanceProfile, fs.RegionGlobal, "spawn-instance-abc", spawnTags(), fs.Facts{})
	prof.DependsOn = []string{roleARN}
	sg := planned(sgARN, fs.TypeSecurityGroup, "us-east-1", "spawn-mpi-x", spawnTags(), fs.Facts{})
	vol := planned(volARN, fs.TypeVolume, "us-east-1", "vol-0123456789abcdef0", spawnTags(), fs.Facts{})
	return []footprint.Resource{pol, role, prof, sg, vol}
}

func run(t *testing.T, a *account, mode footprint.Mode, rs []footprint.Resource) *footprint.Result {
	t.Helper()
	plan, err := footprint.NewPlan(fs.Tool, fs.Patterns, rs)
	if err != nil {
		t.Fatal(err)
	}
	var l *lifecycle.Lease
	if mode == footprint.ModeReap {
		l = testLease(t)
	}
	res, err := footprint.Execute(ctx, plan, mode, newDeleter(t, a), l)
	if err != nil {
		t.Logf("execute: %v", err)
	}
	return res
}

func outcomes(res *footprint.Result) map[string]footprint.Action {
	m := map[string]footprint.Action{}
	for _, a := range res.Actions {
		m[a.ARN] = a
	}
	return m
}

// Report mode re-reads everything and makes no delete call.
func TestReportModeDeletesNothing(t *testing.T) {
	a := newAccount()
	res := run(t, a, footprint.ModeReport, iamPlan())
	if d := a.deletes(); len(d) != 0 {
		t.Fatalf("report mode made delete calls: %v", d)
	}
	for _, act := range res.Actions {
		if act.Outcome != footprint.OutcomeWouldDelete {
			t.Errorf("%s: %s (%s %v), want would-delete", act.Name, act.Outcome, act.Reason, act.Err)
		}
	}
}

// Reap mode deletes dependents first: the profile before its role, the role
// before its policy.
func TestReapDeletesInDependencyOrder(t *testing.T) {
	a := newAccount()
	res := run(t, a, footprint.ModeReap, iamPlan())
	for _, act := range res.Actions {
		if act.Outcome != footprint.OutcomeDeleted {
			t.Errorf("%s: %s (%s %v), want deleted", act.Name, act.Outcome, act.Reason, act.Err)
		}
	}
	pos := map[string]int{}
	for i, c := range a.deletes() {
		if _, ok := pos[c]; !ok {
			pos[c] = i
		}
	}
	for _, op := range []string{"IAM.DeleteInstanceProfile", "IAM.DeleteRole", "IAM.DeletePolicy", "EC2.DeleteSecurityGroup", "EC2.DeleteVolume"} {
		if _, ok := pos[op]; !ok {
			t.Fatalf("no %s; deletes %v", op, a.deletes())
		}
	}
	if !(pos["IAM.DeleteInstanceProfile"] < pos["IAM.DeleteRole"] && pos["IAM.DeleteRole"] < pos["IAM.DeletePolicy"]) {
		t.Errorf("delete order %v: want the profile, then the role, then the policy", a.deletes())
	}
}

// Something in use is refused, left for now, and so is everything it
// depends on (skipped). To footprint.Execute the re-check's refusal (InUse, a footprint.RefusalError)
// is a refused step with no error, not a failed one, in report mode as in
// reap mode (spawn#1720: report mode said would-delete; libs#99: it was a
// failed step until Settle relabelled it), and what the step depends on is
// skipped.
func TestInUseIsKeptWithWhatItDependsOn(t *testing.T) {
	for _, mode := range []footprint.Mode{footprint.ModeReport, footprint.ModeReap} {
		t.Run(string(mode), func(t *testing.T) {
			a := newAccount()
			a.eniOn["sg-idle"] = true
			vol := planned(volARN, fs.TypeVolume, "us-east-1", "vol-0123456789abcdef0", spawnTags(), fs.Facts{})
			sg := planned(sgARN, fs.TypeSecurityGroup, "us-east-1", "spawn-mpi-x", spawnTags(), fs.Facts{})
			sg.DependsOn = []string{volARN} // contrived, to see the skip
			o := outcomes(run(t, a, mode, []footprint.Resource{vol, sg}))
			if o[sgARN].Outcome != footprint.OutcomeRefused || o[sgARN].Err != nil ||
				o[sgARN].Reason != "at the re-check: in use: on 1 network interface(s)" {
				t.Errorf("security group on an interface: %s (%q, %v), want refused, in use, with no error", o[sgARN].Outcome, o[sgARN].Reason, o[sgARN].Err)
			}
			if o[volARN].Outcome != footprint.OutcomeSkipped {
				t.Errorf("what it depends on: %s (%s), want skipped", o[volARN].Outcome, o[volARN].Reason)
			}
			noDeletes(t, a)
		})
	}
}

// The guard refuses every never-deletable kind, including plans edited to
// claim otherwise, which only the live re-check can catch. No delete call
// reaches the account for any of them.
func TestTheGuardRefusesTheNeverDeletable(t *testing.T) {
	boundaryARN := "arn:aws:iam::" + acct + ":policy/spore-host/spawn-instance-boundary"
	resultsARN := "arn:aws:s3:::spawn-results-" + acct + "-us-east-1"
	lie := func(r footprint.Resource) footprint.Resource {
		// What a hand-edited plan would say to sneak r through.
		r.Ownership, r.Class, r.Deletable, r.Reason = footprint.OwnershipTagged, footprint.ClassLitter, true, ""
		r.Tags = spawnTags()
		return r
	}
	for _, c := range []struct {
		what string
		r    footprint.Resource
		live map[string]map[string]string // live tags, by name, when the account disagrees with the plan
		want footprint.Outcome
	}{
		{"user data: a results bucket holding results",
			planned(resultsARN, fs.TypeBucket, "us-east-1", "spawn-results-"+acct+"-us-east-1", spawnTags(), fs.Facts{UserData: "holds results"}),
			nil, footprint.OutcomeKept},
		{"the boundary, planned as litter",
			lie(footprint.Resource{ARN: boundaryARN, Type: fs.TypeManagedPolicy, Region: fs.RegionGlobal, Name: "spawn-instance-boundary"}),
			nil, footprint.OutcomeKept},
		{"role=service, as planned",
			planned(sgARN, fs.TypeSecurityGroup, "us-east-1", "spawn-mpi-x", spawnTags(libtags.Role, libtags.RoleService), fs.Facts{}),
			nil, footprint.OutcomeKept},
		{"role=service, planned without the tag",
			lie(footprint.Resource{ARN: sgARN, Type: fs.TypeSecurityGroup, Region: "us-east-1", Name: "spawn-mpi-x"}),
			map[string]map[string]string{"spawn-mpi-x": spawnTags(libtags.Role, libtags.RoleService)}, footprint.OutcomeRefused},
		{"calque's queue, as planned",
			planned("arn:aws:sqs:us-east-1:"+acct+":spawn-pool-c", fs.TypeQueue, "us-east-1", "spawn-pool-c", map[string]string{libtags.ManagedBy: "calque"}, fs.Facts{}),
			nil, footprint.OutcomeKept},
		{"calque's queue, planned as spawn's",
			lie(footprint.Resource{ARN: "arn:aws:sqs:us-east-1:" + acct + ":spawn-pool-c", Type: fs.TypeQueue, Region: "us-east-1", Name: "spawn-pool-c"}),
			map[string]map[string]string{"spawn-pool-c": {libtags.ManagedBy: "calque", "spawn:managed": "true", "spawn:pool-run-id": "c"}}, footprint.OutcomeRefused},
		{"lagotto's role, planned as spawn's",
			lie(footprint.Resource{ARN: roleARN, Type: fs.TypeRole, Region: fs.RegionGlobal, Name: "spawn-instance-abc"}),
			map[string]map[string]string{"spawn-instance-abc": {libtags.ManagedBy: "lagotto", "spawn:managed": "true"}}, footprint.OutcomeRefused},
		{"spawn:managed only (foreign since spawn#1658), as planned",
			planned(volARN, fs.TypeVolume, "us-east-1", "vol-0123456789abcdef0", map[string]string{"spawn:managed": "true"}, fs.Facts{}),
			nil, footprint.OutcomeKept},
		{"spawn:managed only in the account, planned as tagged",
			lie(footprint.Resource{ARN: policyARN, Type: fs.TypeManagedPolicy, Region: fs.RegionGlobal, Name: "spored-policy-v3"}),
			map[string]map[string]string{"spored-policy-v3": {"spawn:managed": "true"}}, footprint.OutcomeRefused},
		{"another account's resource",
			lie(footprint.Resource{ARN: "arn:aws:ec2:us-east-1:999999999999:volume/vol-0123456789abcdef1", Type: fs.TypeVolume, Region: "us-east-1", Name: "vol-0123456789abcdef1"}),
			nil, footprint.OutcomeFailed},
	} {
		t.Run(c.what, func(t *testing.T) {
			a := newAccount()
			for k, v := range c.live {
				a.tags[k] = v
			}
			res := run(t, a, footprint.ModeReap, []footprint.Resource{c.r})
			if got := res.Actions[0]; got.Outcome != c.want {
				t.Errorf("outcome %s (%s %v), want %s", got.Outcome, got.Reason, got.Err, c.want)
			}
			if d := a.deletes(); len(d) != 0 {
				t.Errorf("delete calls reached the account: %v", d)
			}
		})
	}
}

// A per-task role is only deleted when the schedules that may name it were
// read: otherwise it is kept, as by `spawn cleanup --instance-roles`.
func TestPerTaskRoleNeedsTheScheduleReferences(t *testing.T) {
	a := newAccount()
	d := New(sdkanswer.Config("us-east-1", a.answer), Options{Account: acct, Now: func() time.Time { return now },
		Workers: func(context.Context) (poolqueue.InUse, error) {
			return poolqueue.InUse{Profiles: map[string]bool{}}, nil
		}})
	plan, err := footprint.NewPlan(fs.Tool, fs.Patterns, iamPlan()[1:3])
	if err != nil {
		t.Fatal(err)
	}
	res, _ := footprint.Execute(ctx, plan, footprint.ModeReap, d, testLease(t))
	for _, act := range res.Actions {
		if act.Outcome == footprint.OutcomeDeleted {
			t.Errorf("%s deleted without the schedule references", act.Name)
		}
	}
	if len(a.deletes()) != 0 {
		t.Errorf("delete calls: %v", a.deletes())
	}
}

// Without the schedule references a per-task role or profile is kept as in
// use, not failed (spawn#1735's one exception): the command that could not
// collect them has said so, and the rest of the teardown still decides.
func TestUncollectedScheduleReferencesKeepPerTaskRolesInUse(t *testing.T) {
	for _, mode := range []footprint.Mode{footprint.ModeReport, footprint.ModeReap} {
		t.Run(string(mode), func(t *testing.T) {
			a := newAccount()
			d := New(sdkanswer.Config("us-east-1", a.answer), Options{Account: acct, Now: func() time.Time { return now },
				Workers: func(context.Context) (poolqueue.InUse, error) {
					return poolqueue.InUse{Profiles: map[string]bool{}}, nil
				}})
			plan, err := footprint.NewPlan(fs.Tool, fs.Patterns, iamPlan()[:3])
			if err != nil {
				t.Fatal(err)
			}
			var l *lifecycle.Lease
			if mode == footprint.ModeReap {
				l = testLease(t)
			}
			res, _ := footprint.Execute(ctx, plan, mode, d, l)
			o := outcomes(res)
			wantOutcome(t, "the profile", o[profileARN], footprint.OutcomeRefused, instancerole.ErrReferencesNotCollected.Error())
			if o[profileARN].Err != nil {
				t.Errorf("the profile's error: %v, want none (a refusal)", o[profileARN].Err)
			}
			noDeletes(t, a)
		})
	}
}

// With one region unreadable, a pool queue in another region is decided from
// what was read, and one in that region fails; a role, which a worker in
// any region may use, fails naming the region (spawn#1738 review, 2).
func TestOneUnreadableRegionFailsOnlyWhatItCouldHold(t *testing.T) {
	const (
		qEast = "arn:aws:sqs:us-east-1:" + acct + ":spawn-pool-run1"
		qAp   = "arn:aws:sqs:ap-east-1:" + acct + ":spawn-pool-run2"
	)
	denied := sdkanswer.Err("UnauthorizedOperation")
	for _, mode := range []footprint.Mode{footprint.ModeReport, footprint.ModeReap} {
		t.Run(string(mode), func(t *testing.T) {
			a := newAccount()
			a.workersErr = poolqueue.UnreadableRegions{"ap-east-1": denied}
			a.tags["spawn-pool-run1"] = spawnTags(poolqueue.RunIDTagKey, "run1")
			a.tags["spawn-pool-run2"] = spawnTags(poolqueue.RunIDTagKey, "run2")
			rs := []footprint.Resource{
				planned(qEast, fs.TypeQueue, "us-east-1", "spawn-pool-run1", spawnTags(poolqueue.RunIDTagKey, "run1"), fs.Facts{}),
				planned(qAp, fs.TypeQueue, "ap-east-1", "spawn-pool-run2", spawnTags(poolqueue.RunIDTagKey, "run2"), fs.Facts{}),
				planned(roleARN, fs.TypeRole, fs.RegionGlobal, "spawn-instance-abc", spawnTags(), fs.Facts{}),
			}
			o := executed(t, a, mode, rs)
			want := footprint.OutcomeWouldDelete
			if mode == footprint.ModeReap {
				want = footprint.OutcomeDeleted
			}
			wantOutcome(t, "the queue in a readable region", o[qEast], want, "")
			if mode == footprint.ModeReap && !slices.Contains(a.deletes(), "SQS.DeleteQueue") {
				t.Errorf("the queue in a readable region was not deleted: %v", a.deletes())
			}
			for arn, why := range map[string]string{
				qAp:     "ap-east-1 could not be read (UnauthorizedOperation); a worker there may work this queue",
				roleARN: "ap-east-1 could not be read (UnauthorizedOperation); a worker there may use this role",
			} {
				act := o[arn]
				if act.Outcome != footprint.OutcomeFailed || act.Err == nil || !strings.Contains(act.Err.Error(), why) ||
					!errors.Is(act.Err, denied) || errors.Is(act.Err, ErrInUse) {
					t.Errorf("%s: %s (%s, %v), want failed naming %q", arn, act.Outcome, act.Reason, act.Err, why)
				}
			}
			for _, d := range a.deletes() {
				if !strings.HasPrefix(d, "SQS.DeleteQueue") {
					t.Errorf("deleted after a failed read: %s", d)
				}
			}
		})
	}
}

// A pool queue in a region the workers read never covered (one it skipped,
// or a Workers that does not cover it) fails, naming the region, and is not
// deleted: no error says the region was unreadable, but nothing was read
// there either (spawn#1738 review, round 2).
func TestAQueueInARegionNotReadFails(t *testing.T) {
	const qWest = "arn:aws:sqs:us-west-1:" + acct + ":spawn-pool-run3"
	for _, mode := range []footprint.Mode{footprint.ModeReport, footprint.ModeReap} {
		t.Run(string(mode), func(t *testing.T) {
			a := newAccount() // the workers read covers us-east-1 only
			a.tags["spawn-pool-run3"] = spawnTags(poolqueue.RunIDTagKey, "run3")
			q := planned(qWest, fs.TypeQueue, "us-west-1", "spawn-pool-run3", spawnTags(poolqueue.RunIDTagKey, "run3"), fs.Facts{})
			o := executed(t, a, mode, []footprint.Resource{q})
			act := o[qWest]
			if act.Outcome != footprint.OutcomeFailed || act.Err == nil || errors.Is(act.Err, ErrInUse) ||
				!strings.Contains(act.Err.Error(), "us-west-1 was not read; a worker there may work this queue") {
				t.Errorf("the queue: %s (%s, %v), want failed naming us-west-1 as not read", act.Outcome, act.Reason, act.Err)
			}
			noDeletes(t, a)
		})
	}
}

// Every type spawn's patterns register has a deleter, and every deleter a
// pattern: a type with a pattern and no deleter would plan deletions that
// can only fail, and a deleter with no pattern is dead code.
func TestEveryPatternTypeHasADeleter(t *testing.T) {
	d := New(aws.Config{}, Options{Account: acct})
	var have []string
	for typ := range d {
		have = append(have, typ)
	}
	want := fs.DeletableTypes()
	sort.Strings(have)
	sort.Strings(want)
	if strings.Join(have, ",") != strings.Join(want, ",") {
		t.Errorf("deleters %v, pattern types %v", have, want)
	}
}

// reportOnlyDeleter is newDeleter built with NewReportOnly.
func reportOnlyDeleter(t *testing.T, a *account) footprint.ByType {
	t.Helper()
	return NewReportOnly(sdkanswer.Config("us-east-1", a.answer), Options{
		Account: acct, Now: func() time.Time { return now }, RoleReferences: collected(t),
		Workers: func(context.Context) (poolqueue.InUse, error) {
			return poolqueue.InUse{Profiles: map[string]bool{}, RunIDs: map[string]bool{}}, nil
		},
	})
}

// NewReportOnly (spawn#1654, the reaper's report-mode account-idle sweep)
// re-checks a plan exactly as New does, and cannot delete: even run in reap
// mode, every step fails with ErrReportOnly and no delete call is made.
func TestReportOnlyDeleterNeverDeletes(t *testing.T) {
	a := newAccount()
	plan, err := footprint.NewPlan(fs.Tool, fs.Patterns, iamPlan())
	if err != nil {
		t.Fatal(err)
	}
	rep, err := footprint.Execute(ctx, plan, footprint.ModeReport, reportOnlyDeleter(t, a), nil)
	if err != nil {
		t.Fatalf("report: %v", err)
	}
	for _, act := range rep.Actions {
		if act.Outcome != footprint.OutcomeWouldDelete {
			t.Errorf("report: %s: %s (%s %v), want would-delete, as New's Describe gives", act.Name, act.Outcome, act.Reason, act.Err)
		}
	}
	res, _ := footprint.Execute(ctx, plan, footprint.ModeReap, reportOnlyDeleter(t, a), testLease(t))
	if d := a.deletes(); len(d) != 0 {
		t.Fatalf("a report-only deleter made delete calls: %v", d)
	}
	for _, act := range res.Actions {
		if act.Outcome == footprint.OutcomeDeleted {
			t.Errorf("%s was reported deleted by a report-only deleter", act.Name)
		}
		if act.Outcome == footprint.OutcomeFailed && !errors.Is(act.Err, ErrReportOnly) {
			t.Errorf("%s failed with %v, want ErrReportOnly", act.Name, act.Err)
		}
	}
	if res.Count(footprint.OutcomeFailed) == 0 {
		t.Error("reap mode through a report-only deleter failed no step: its Delete is not refusing")
	}
}

// NewReportOnly covers the same types as New, so a report never says
// "no deleter" for something reap mode would handle.
func TestReportOnlyCoversEveryType(t *testing.T) {
	full, ro := New(aws.Config{}, Options{Account: acct}), NewReportOnly(aws.Config{}, Options{Account: acct})
	if len(full) != len(ro) {
		t.Fatalf("New has %d types, NewReportOnly %d", len(full), len(ro))
	}
	for typ := range full {
		if _, ok := ro[typ]; !ok {
			t.Errorf("NewReportOnly has no describer for %s", typ)
		}
	}
}

// NewAccountIdle covers the same types as New, so the reaper's plan never
// fails a row for want of a deleter.
func TestAccountIdleCoversEveryType(t *testing.T) {
	full, ai := New(aws.Config{}, Options{Account: acct}), NewAccountIdle(aws.Config{}, Options{Account: acct})
	if len(full) != len(ai) {
		t.Fatalf("New has %d types, NewAccountIdle %d", len(full), len(ai))
	}
	for typ := range full {
		if _, ok := ai[typ]; !ok {
			t.Errorf("NewAccountIdle has no deleter for %s", typ)
		}
	}
}

// NewAccountIdle (the reaper's, spawn#1657) deletes what New deletes, but
// never a volume: a detached one may hold a user's data. Its delete is
// refused, with why, and no DeleteVolume is called. The rest goes.
func TestAccountIdleNeverDeletesAVolume(t *testing.T) {
	a := newAccount()
	plan, err := footprint.NewPlan(fs.Tool, fs.Patterns, iamPlan())
	if err != nil {
		t.Fatal(err)
	}
	d := NewAccountIdle(sdkanswer.Config("us-east-1", a.answer), Options{
		Account: acct, Now: func() time.Time { return now }, RoleReferences: collected(t),
		Workers: func(context.Context) (poolqueue.InUse, error) { return a.workers, a.workersErr },
	})
	res, _ := footprint.Execute(ctx, plan, footprint.ModeReap, d, testLease(t))
	got := outcomes(res)
	if v := got[volARN]; v.Outcome != footprint.OutcomeRefused || v.Reason != "at the delete: "+KeepVolumeReason {
		t.Errorf("volume: %s %q %v, want refused %q", v.Outcome, v.Reason, v.Err, "at the delete: "+KeepVolumeReason)
	}
	for _, c := range a.deletes() {
		if c == "EC2.DeleteVolume" || c == "EC2.TerminateInstances" {
			t.Errorf("NewAccountIdle called %s", c)
		}
	}
	for _, arn := range []string{roleARN, profileARN, policyARN, sgARN} {
		if got[arn].Outcome != footprint.OutcomeDeleted {
			t.Errorf("%s: %s (%s %v), want deleted", arn, got[arn].Outcome, got[arn].Reason, got[arn].Err)
		}
	}
}

// --- spawn#1720: nothing in use is deleted, nor anything it depends on ----

const instID = "i-0123456789abcdef0"

var instARN = "arn:aws:ec2:us-east-1:" + acct + ":instance/" + instID

// executed is run's outcomes, by ARN.
func executed(t *testing.T, a *account, mode footprint.Mode, rs []footprint.Resource) map[string]footprint.Action {
	t.Helper()
	return outcomes(run(t, a, mode, rs))
}

// wantOutcome fails unless act is o, with a reason containing why.
func wantOutcome(t *testing.T, what string, act footprint.Action, o footprint.Outcome, why string) {
	t.Helper()
	if act.Outcome != o || !strings.Contains(act.Reason, why) {
		t.Errorf("%s: %s (%q, %v), want %s naming %q", what, act.Outcome, act.Reason, act.Err, o, why)
	}
}

func noDeletes(t *testing.T, a *account) {
	t.Helper()
	if d := a.deletes(); len(d) != 0 {
		t.Errorf("delete calls reached the account: %v", d)
	}
}

// running is a running instance, its security group, profile, role and the
// role's policy, as `spawn footprint` classes them (pkg/aws: the instance,
// the group on its interface, the profile on it and the profile's role are
// active; the policy is attached only to the role listed with it), in an
// account where all of that is true.
func running(a *account) []footprint.Resource {
	a.instances[instID] = "running"
	a.eniOn["sg-idle"] = true
	a.workers.Profiles["spawn-instance-abc"] = true
	a.attach(policyARN, "spawn-instance-abc")
	pol := planned(policyARN, fs.TypeManagedPolicy, fs.RegionGlobal, "spored-policy-v3", spawnTags(),
		fs.Facts{Residue: "attached only to 1 role(s) listed here, which teardown removes first"})
	role := planned(roleARN, fs.TypeRole, fs.RegionGlobal, "spawn-instance-abc", spawnTags(),
		fs.Facts{InUse: "its instance profile spawn-instance-abc is attached to a live instance"})
	role.DependsOn = []string{policyARN}
	prof := planned(profileARN, fs.TypeInstanceProfile, fs.RegionGlobal, "spawn-instance-abc", spawnTags(), fs.Facts{InUse: "attached to a live instance"})
	prof.DependsOn = []string{roleARN}
	sg := planned(sgARN, fs.TypeSecurityGroup, "us-east-1", "spawn-mpi-x", spawnTags(), fs.Facts{InUse: "on 1 network interface(s)"})
	inst := planned(instARN, fs.TypeInstance, "us-east-1", instID, spawnTags(), fs.Facts{InUse: "instance is running"})
	inst.DependsOn = []string{sgARN, profileARN}
	return []footprint.Resource{pol, role, prof, sg, inst}
}

// A running instance is kept, in either mode, and so is everything it
// depends on: its security group and profile, the profile's role, and the
// role's policy (the issue's footprint). The instance is refused as planned,
// with the footprint's own reason (libs#99: in use, so left for now, not
// kept for good), so the rest are skipped behind it.
func TestARunningInstanceIsKeptWithEverythingItDependsOn(t *testing.T) {
	for _, mode := range []footprint.Mode{footprint.ModeReport, footprint.ModeReap} {
		t.Run(string(mode), func(t *testing.T) {
			a := newAccount()
			o := executed(t, a, mode, running(a))
			wantOutcome(t, "the running instance", o[instARN], footprint.OutcomeRefused, footprint.ReasonInUse+" (active: instance is running)")
			for _, arn := range []string{sgARN, profileARN, roleARN, policyARN} {
				wantOutcome(t, arn, o[arn], footprint.OutcomeSkipped, "depends on it")
			}
			wantOutcome(t, "the security group", o[sgARN], footprint.OutcomeSkipped, instARN+" depends on it and was refused")
			noDeletes(t, a)
		})
	}
}

// A resource the plan classes active is refused as planned, without being
// read again (footprint.Execute does not call Describe for it): even when
// the account would now say it is free, a plan that kept it keeps it. Only a
// new footprint can plan it.
func TestWhatThePlanClassesActiveIsKeptUnread(t *testing.T) {
	for _, mode := range []footprint.Mode{footprint.ModeReport, footprint.ModeReap} {
		t.Run(string(mode), func(t *testing.T) {
			a := newAccount() // the group is on no interface now
			sg := planned(sgARN, fs.TypeSecurityGroup, "us-east-1", "spawn-mpi-x", spawnTags(), fs.Facts{InUse: "on 1 network interface(s)"})
			if sg.Deletable || sg.Class != footprint.ClassActive {
				t.Fatalf("the footprint's verdict: class %s deletable %v (%s), want active and not deletable", sg.Class, sg.Deletable, sg.Reason)
			}
			o := executed(t, a, mode, []footprint.Resource{sg})
			wantOutcome(t, "an active group", o[sgARN], footprint.OutcomeRefused, footprint.ReasonInUse+" (active: on 1 network interface(s))")
			noDeletes(t, a)
			for _, c := range a.calls {
				if strings.HasPrefix(c, "EC2.") {
					t.Errorf("re-read a resource the plan keeps: %s", c)
				}
			}
		})
	}
}

// A security group on a network interface is kept, in either mode, though
// the plan was made while it was on none; and so is what depends on it.
func TestASecurityGroupOnANetworkInterfaceIsKept(t *testing.T) {
	for _, mode := range []footprint.Mode{footprint.ModeReport, footprint.ModeReap} {
		t.Run(string(mode), func(t *testing.T) {
			a := newAccount()
			a.eniOn["sg-idle"] = true
			sg := planned(sgARN, fs.TypeSecurityGroup, "us-east-1", "spawn-mpi-x", spawnTags(), fs.Facts{})
			sg.DependsOn = []string{volARN} // contrived, to see the skip
			vol := planned(volARN, fs.TypeVolume, "us-east-1", "vol-0123456789abcdef0", spawnTags(), fs.Facts{})
			o := executed(t, a, mode, []footprint.Resource{vol, sg})
			wantOutcome(t, "the group", o[sgARN], footprint.OutcomeRefused, "at the re-check: in use: on 1 network interface(s)")
			wantOutcome(t, "what it depends on", o[volARN], footprint.OutcomeSkipped, sgARN+" depends on it and was refused")
			noDeletes(t, a)
		})
	}
}

// An instance profile on a running instance is kept, in either mode, with
// its role and the role's policy, though the plan was made while no
// instance had it.
func TestAnInstanceProfileOnARunningInstanceIsKept(t *testing.T) {
	for _, mode := range []footprint.Mode{footprint.ModeReport, footprint.ModeReap} {
		t.Run(string(mode), func(t *testing.T) {
			a := newAccount()
			a.workers.Profiles["spawn-instance-abc"] = true
			o := executed(t, a, mode, iamPlan()[:3])
			wantOutcome(t, "the profile", o[profileARN], footprint.OutcomeRefused, "attached to a live instance")
			wantOutcome(t, "its role", o[roleARN], footprint.OutcomeSkipped, profileARN+" depends on it and was refused")
			wantOutcome(t, "the role's policy", o[policyARN], footprint.OutcomeSkipped, roleARN+" depends on it and was skipped")
			noDeletes(t, a)
		})
	}
}

// A pool queue with workers is kept, in either mode, whether the footprint
// saw them (active, refused as planned) or they started since (refused at
// the re-check).
func TestAPoolWithWorkersIsKept(t *testing.T) {
	const qARN = "arn:aws:sqs:us-east-1:" + acct + ":spawn-pool-run1"
	for _, c := range []struct {
		what string
		f    fs.Facts
		want footprint.Outcome
	}{
		{"seen by the footprint", fs.Facts{InUse: "the pool has live workers"}, footprint.OutcomeRefused},
		{"started since the plan", fs.Facts{}, footprint.OutcomeRefused},
	} {
		for _, mode := range []footprint.Mode{footprint.ModeReport, footprint.ModeReap} {
			t.Run(c.what+"/"+string(mode), func(t *testing.T) {
				a := newAccount()
				a.workers.RunIDs["run1"] = true
				a.tags["spawn-pool-run1"] = spawnTags(poolqueue.RunIDTagKey, "run1")
				q := planned(qARN, fs.TypeQueue, "us-east-1", "spawn-pool-run1", spawnTags(poolqueue.RunIDTagKey, "run1"), c.f)
				o := executed(t, a, mode, []footprint.Resource{q})
				wantOutcome(t, "the queue", o[qARN], c.want, "worker")
				noDeletes(t, a)
			})
		}
	}
}

// An egress proxy's groups are kept while the proxy runs, in either mode:
// the clients group need be on no interface, but the proxy's group names it
// (deleteSecurityGroup's refusal, made at the re-check).
func TestAnEgressProxysGroupsAreKeptWhileItRuns(t *testing.T) {
	const cliARN = "arn:aws:ec2:us-east-1:" + acct + ":security-group/sg-cli"
	for _, mode := range []footprint.Mode{footprint.ModeReport, footprint.ModeReap} {
		t.Run(string(mode), func(t *testing.T) {
			a := newAccount()
			a.extraSG["sg-cli"] = deploy.ClientsGroupName("vpc-1")
			a.proxies["vpc-1"] = true
			g := planned(cliARN, fs.TypeSecurityGroup, "us-east-1", deploy.ClientsGroupName("vpc-1"), spawnTags(), fs.Facts{})
			o := executed(t, a, mode, []footprint.Resource{g})
			wantOutcome(t, "the clients group", o[cliARN], footprint.OutcomeRefused, "egress proxy is still there")
			noDeletes(t, a)
		})
	}
}

// What an idle teardown is for still goes: a role and the policy attached
// only to it. Report mode says the policy would go, as reap then deletes it
// once the role is gone: the role's attachment is the one it takes with it.
func TestAnIdleRoleAndItsPolicyGoInReportAndReap(t *testing.T) {
	idle := func(a *account) []footprint.Resource {
		a.attach(policyARN, "spawn-instance-abc")
		return iamPlan()[:3]
	}
	t.Run("report", func(t *testing.T) {
		a := newAccount()
		o := executed(t, a, footprint.ModeReport, idle(a))
		for _, arn := range []string{profileARN, roleARN, policyARN} {
			wantOutcome(t, arn, o[arn], footprint.OutcomeWouldDelete, "")
		}
		noDeletes(t, a)
	})
	t.Run("reap", func(t *testing.T) {
		a := newAccount()
		o := executed(t, a, footprint.ModeReap, idle(a))
		for _, arn := range []string{profileARN, roleARN, policyARN} {
			wantOutcome(t, arn, o[arn], footprint.OutcomeDeleted, "")
		}
	})
}

// A policy attached to a role the plan does not remove first is kept, in
// either mode: report mode excuses only the attachments of the roles it
// would remove, and reap mode none, whether or not IAM still counts the role
// it removed.
func TestAPolicyAttachedElsewhereIsKept(t *testing.T) {
	for _, lag := range []int{0, 2} {
		for _, mode := range []footprint.Mode{footprint.ModeReport, footprint.ModeReap} {
			t.Run(fmt.Sprintf("lag %d/%s", lag, mode), func(t *testing.T) {
				a := newAccount()
				a.lag = lag
				a.attach(policyARN, "spawn-instance-abc")
				a.attach(policyARN, "someone-elses-role")
				o := executed(t, a, mode, iamPlan()[:3])
				wantOutcome(t, "the policy", o[policyARN], footprint.OutcomeRefused, "attached to 1 user(s), group(s) or role(s)")
				for _, d := range a.deletes() {
					if d == "IAM.DeletePolicy" {
						t.Error("deleted a policy another role has attached")
					}
				}
			})
		}
	}
}

// A policy whose only role this teardown removed goes, though IAM goes on
// counting the role's attachment for a few reads after it is deleted
// (eventual consistency): its re-check waits, a bounded while, until the
// count drops by the roles removed (spawn#1731 review, round 1, 1).
func TestAPolicyGoesWhileIAMStillCountsTheRoleTeardownRemoved(t *testing.T) {
	a := newAccount()
	a.lag = 3
	a.attach(policyARN, "spawn-instance-abc")
	o := executed(t, a, footprint.ModeReap, iamPlan()[:3])
	for _, arn := range []string{profileARN, roleARN, policyARN} {
		wantOutcome(t, arn, o[arn], footprint.OutcomeDeleted, "")
	}
	if len(a.slept) == 0 || len(a.slept) > len(policySettle) {
		t.Errorf("waited %v, want between one and %d waits", a.slept, len(policySettle))
	}
}

// When IAM's count has not dropped by the roles this teardown removed once
// the waits are up, the policy's step is failed, not refused: IAM's count
// cannot tell a lagging attachment from a new one, so the teardown says it
// does not know, and the policy is not deleted.
func TestAPolicyIAMNeverStopsCountingFailsAfterTheWaits(t *testing.T) {
	a := newAccount()
	a.lag = 100
	a.attach(policyARN, "spawn-instance-abc")
	o := executed(t, a, footprint.ModeReap, iamPlan()[:3])
	got := o[policyARN]
	wantOutcome(t, "the policy", got, footprint.OutcomeFailed, "re-check failed")
	if got.Err == nil || errors.Is(got.Err, ErrInUse) || !strings.Contains(got.Err.Error(), "IAM still counts 1 attachment(s)") {
		t.Errorf("the policy's error: %v, want IAM's count, and not an in-use refusal", got.Err)
	}
	if len(a.slept) != len(policySettle) {
		t.Errorf("waited %v, want each of %v", a.slept, policySettle)
	}
	for _, d := range a.deletes() {
		if d == "IAM.DeletePolicy" {
			t.Error("tried to delete a policy IAM still counts attached")
		}
	}
}

// Report mode excuses a policy's attachment to a role it would remove only
// when that role has it attached now, not because the plan says it did: a
// policy moved since the plan from the plan's role to another is kept in
// report mode as in reap mode (spawn#1731 review, round 1, 2).
func TestReportAndReapReadARolesPoliciesFromTheAccount(t *testing.T) {
	results := map[footprint.Mode]map[string]footprint.Action{}
	for _, mode := range []footprint.Mode{footprint.ModeReport, footprint.ModeReap} {
		t.Run(string(mode), func(t *testing.T) {
			a := newAccount()
			// The plan: the policy attached only to the role (iamPlan).
			// Now: moved to a role outside the plan.
			a.attach(policyARN, "someone-elses-role")
			o := executed(t, a, mode, iamPlan()[:3])
			wantOutcome(t, "the moved policy", o[policyARN], footprint.OutcomeRefused, "attached to 1 user(s), group(s) or role(s)")
			results[mode] = o
		})
	}
	rep, reap := results[footprint.ModeReport], results[footprint.ModeReap]
	for _, arn := range []string{profileARN, roleARN} {
		if rep[arn].Outcome != footprint.OutcomeWouldDelete || reap[arn].Outcome != footprint.OutcomeDeleted {
			t.Errorf("%s: report %s, reap %s; want would-delete and deleted", arn, rep[arn].Outcome, reap[arn].Outcome)
		}
	}
	if rep[policyARN].Outcome != reap[policyARN].Outcome || rep[policyARN].Reason != reap[policyARN].Reason {
		t.Errorf("the policy: report %s (%s), reap %s (%s); want the same", rep[policyARN].Outcome, rep[policyARN].Reason,
			reap[policyARN].Outcome, reap[policyARN].Reason)
	}
}

// A role whose attached policies cannot be read fails its re-check, in
// either mode, and its policy is skipped: which of them it would release is
// not known.
func TestARoleWhosePoliciesCannotBeReadFails(t *testing.T) {
	denied := errors.New("AccessDenied: iam:ListAttachedRolePolicies (fake)")
	for _, mode := range []footprint.Mode{footprint.ModeReport, footprint.ModeReap} {
		t.Run(string(mode), func(t *testing.T) {
			a := newAccount()
			a.attach(policyARN, "spawn-instance-abc")
			a.listErr = denied
			o := executed(t, a, mode, iamPlan()[:3])
			wantOutcome(t, "the role", o[roleARN], footprint.OutcomeFailed, "re-check failed")
			if !errors.Is(o[roleARN].Err, denied) {
				t.Errorf("the role's error: %v, want the read's", o[roleARN].Err)
			}
			wantOutcome(t, "its policy", o[policyARN], footprint.OutcomeSkipped, roleARN+" depends on it and was failed")
			for _, d := range a.deletes() {
				if d == "IAM.DeleteRole" || d == "IAM.DeletePolicy" {
					t.Errorf("deleted after a failed read: %s", d)
				}
			}
		})
	}
}

// An egress proxy that cannot be read fails its groups' re-check, in either
// mode: the groups are not deleted, and the step is failed with the read's
// error, not refused as in use (spawn#1731 review, round 1, 3).
func TestAnEgressProxyThatCannotBeReadFailsItsGroups(t *testing.T) {
	const cliARN = "arn:aws:ec2:us-east-1:" + acct + ":security-group/sg-cli"
	denied := errors.New("UnauthorizedOperation: not allowed (fake)")
	for _, mode := range []footprint.Mode{footprint.ModeReport, footprint.ModeReap} {
		t.Run(string(mode), func(t *testing.T) {
			a := newAccount()
			a.extraSG["sg-cli"] = deploy.ClientsGroupName("vpc-1")
			a.proxyErr = denied
			g := planned(cliARN, fs.TypeSecurityGroup, "us-east-1", deploy.ClientsGroupName("vpc-1"), spawnTags(), fs.Facts{})
			o := executed(t, a, mode, []footprint.Resource{g})
			got := o[cliARN]
			wantOutcome(t, "the clients group", got, footprint.OutcomeFailed, "re-check failed")
			if !errors.Is(got.Err, denied) || errors.Is(got.Err, ErrInUse) {
				t.Errorf("the group's error: %v, want the inventory's, and not an in-use refusal", got.Err)
			}
			noDeletes(t, a)
		})
	}
}

// What a deleted or failed CloudFormation stack left is still removed by an
// idle teardown (spore-host/spore-host#752), though the stack's tags stay on
// it for good and footprint.Deletable refuses what they name (libs#100): the
// footprint released it (StackReleased), and the re-check, which reads the
// tags live, honours that. Unreleased, it is kept for the stack; released
// from one stack while its live tags name another, it is refused.
func TestAGoneStacksLeftoverGoes(t *testing.T) {
	const gone = "arn:aws:cloudformation:us-east-1:" + acct + ":stack/spawn-gone/6"
	const other = "arn:aws:cloudformation:us-east-1:" + acct + ":stack/spawn-other/7"
	// CloudFormation's own tags, both of them, as it puts them on a group.
	stackTags := func(id string) map[string]string {
		name, _, _ := footprint.TaggedStack(footprint.Resource{Tags: map[string]string{footprint.StackIDTag: id}})
		return spawnTags(footprint.StackIDTag, id, footprint.StackNameTag, name)
	}
	for _, c := range []struct {
		what      string
		released  string
		live      string // the stack ID the live tags name
		want      map[footprint.Mode]footprint.Outcome
		reason    string
		deletable bool
	}{
		{"released", gone, gone, map[footprint.Mode]footprint.Outcome{footprint.ModeReport: footprint.OutcomeWouldDelete, footprint.ModeReap: footprint.OutcomeDeleted}, "", true},
		{"not released", "", gone, map[footprint.Mode]footprint.Outcome{footprint.ModeReport: footprint.OutcomeKept, footprint.ModeReap: footprint.OutcomeKept},
			footprint.StackReason("spawn-gone"), false},
		{"released, another stack's now", gone, other, map[footprint.Mode]footprint.Outcome{footprint.ModeReport: footprint.OutcomeRefused, footprint.ModeReap: footprint.OutcomeRefused},
			"changed since the plan: " + footprint.StackReason("spawn-other"), true},
	} {
		for _, mode := range []footprint.Mode{footprint.ModeReport, footprint.ModeReap} {
			t.Run(c.what+"/"+string(mode), func(t *testing.T) {
				a := newAccount()
				a.tags["spawn-mpi-x"] = stackTags(c.live)
				sg := footprint.Resource{ARN: sgARN, Type: fs.TypeSecurityGroup, Region: "us-east-1", Name: "spawn-mpi-x", Tags: stackTags(gone),
					StackReleased: c.released}
				fs.Finish(&sg, fs.Facts{Account: acct, Litter: "its stack " + gone + " no longer exists"})
				if sg.Deletable != c.deletable {
					t.Fatalf("the footprint's verdict: deletable %v (%s), want %v", sg.Deletable, sg.Reason, c.deletable)
				}
				o := executed(t, a, mode, []footprint.Resource{sg})
				wantOutcome(t, "the leftover", o[sgARN], c.want[mode], c.reason)
				if del := slices.Contains(a.deletes(), "EC2.DeleteSecurityGroup"); del != (c.want[mode] == footprint.OutcomeDeleted) {
					t.Errorf("deleted %v; delete calls %v", del, a.deletes())
				}
			})
		}
	}
}

// InUse is a refusal: a *footprint.RefusalError wrapping ErrInUse, which
// footprint.Execute records refused, with why and no error, at the re-check
// and at the delete alike; a step behind it is skipped, saying so. Before
// libs#99 an in-use error was a failed step, which Settle relabelled after
// the fact.
func TestInUseIsARefusal(t *testing.T) {
	err := InUse("a job")
	var re *footprint.RefusalError
	if !errors.As(err, &re) || re.Reason != "in use: a job" || !errors.Is(err, ErrInUse) {
		t.Fatalf("InUse = %#v, want a RefusalError, \"in use: a job\", wrapping ErrInUse", err)
	}
	const volARN2 = "arn:aws:ec2:us-east-1:" + acct + ":volume/vol-0123456789abcdef1"
	for _, c := range []struct {
		at                     string
		describeErr, deleteErr error
		mode                   footprint.Mode
		want                   string
	}{
		{"the re-check", InUse("a job"), nil, footprint.ModeReport, "at the re-check: in use: a job"},
		{"the delete", nil, InUse("IAM reports it attached"), footprint.ModeReap, "at the delete: in use: IAM reports it attached"},
	} {
		t.Run(c.at, func(t *testing.T) {
			d := buildDeleter(aws.Config{Region: "us-east-1"}, Options{Account: acct})
			del := footprint.ByType{fs.TypeVolume: typed{d,
				func(_ context.Context, r footprint.Resource) (footprint.Resource, seen, error) {
					if r.ARN == volARN2 {
						return footprint.Resource{Tags: r.Tags}, seen{}, nil
					}
					return footprint.Resource{Tags: r.Tags}, seen{}, c.describeErr
				},
				func(_ context.Context, r footprint.Resource, _ seen) error {
					if r.ARN == volARN2 {
						return nil
					}
					return c.deleteErr
				}}}
			first := planned(volARN, fs.TypeVolume, "us-east-1", "vol-0123456789abcdef0", spawnTags(), fs.Facts{})
			first.DependsOn = []string{volARN2} // contrived, to see the skip
			plan, err := footprint.NewPlan(fs.Tool, fs.Patterns, []footprint.Resource{first,
				planned(volARN2, fs.TypeVolume, "us-east-1", "vol-0123456789abcdef1", spawnTags(), fs.Facts{})})
			if err != nil {
				t.Fatal(err)
			}
			var l *lifecycle.Lease
			if c.mode == footprint.ModeReap {
				l = testLease(t)
			}
			res, err := footprint.Execute(ctx, plan, c.mode, del, l)
			if err != nil {
				t.Errorf("execute: %v, want no error: a refusal is not a failure", err)
			}
			o := outcomes(res)
			if a := o[volARN]; a.Outcome != footprint.OutcomeRefused || a.Reason != c.want || a.Err != nil {
				t.Errorf("refused at %s: %s (%q, %v), want refused, %q", c.at, a.Outcome, a.Reason, a.Err, c.want)
			}
			wantOutcome(t, "what it depends on", o[volARN2], footprint.OutcomeSkipped, volARN+" depends on it and was refused")
		})
	}
}

// stagingBucket answers S3 for one empty spawn staging bucket, over a for
// everything else: its tags (a PutBucketTagging takes effect) and its
// delete. putErr fails the tag write.
type stagingBucket struct {
	a      *account
	name   string
	tags   map[string]string
	gone   bool
	putErr error
}

func (b *stagingBucket) answer(service, op string, in any) (any, error) {
	if service != "S3" {
		return b.a.answer(service, op, in)
	}
	b.a.mu.Lock()
	defer b.a.mu.Unlock()
	b.a.calls = append(b.a.calls, service+"."+op)
	if b.gone {
		return nil, sdkanswer.Err("NoSuchBucket")
	}
	switch op {
	case "GetBucketTagging":
		var ts []s3types.Tag
		for k, v := range b.tags {
			ts = append(ts, s3types.Tag{Key: aws.String(k), Value: aws.String(v)})
		}
		return &s3.GetBucketTaggingOutput{TagSet: ts}, nil
	case "PutBucketTagging":
		if b.putErr != nil {
			return nil, b.putErr
		}
		b.tags = map[string]string{}
		for _, t := range in.(*s3.PutBucketTaggingInput).Tagging.TagSet {
			b.tags[aws.ToString(t.Key)] = aws.ToString(t.Value)
		}
	case "DeleteBucket":
		b.gone = true
	}
	return nil, nil
}

// #1742: an empty bucket not yet empty for bucketsweep.Grace is refused,
// left for now, not failed: the teardown exits 0 (teardownExitError counts
// only an Action's Err, and Execute's error), and a teardown past the grace
// deletes it. A sweep that fails is still a failure.
func TestAnEmptyBucketInItsGraceIsRefused(t *testing.T) {
	name := taskproto.StagingBucket(acct, "us-east-1")
	arn := "arn:aws:s3:::" + name
	reap := func(t *testing.T, b *stagingBucket, at time.Time) (footprint.Action, error) {
		t.Helper()
		d := New(sdkanswer.Config("us-east-1", b.answer), Options{Account: acct, Now: func() time.Time { return at }, RoleReferences: collected(t),
			Workers: func(context.Context) (poolqueue.InUse, error) { return b.a.workers, nil }})
		plan, err := footprint.NewPlan(fs.Tool, fs.Patterns, []footprint.Resource{planned(arn, fs.TypeBucket, "us-east-1", name, spawnTags(), fs.Facts{})})
		if err != nil {
			t.Fatal(err)
		}
		res, err := footprint.Execute(ctx, plan, footprint.ModeReap, d, testLease(t))
		return outcomes(res)[arn], err
	}
	b := &stagingBucket{a: newAccount(), name: name, tags: spawnTags()}
	for _, step := range []struct {
		what string
		at   time.Time
		want footprint.Outcome
	}{
		{"first found empty (stamped)", now, footprint.OutcomeRefused},
		{"a day into the grace (waiting)", now.Add(24 * time.Hour), footprint.OutcomeRefused},
		{"past the grace", now.Add(bucketsweep.Grace + time.Hour), footprint.OutcomeDeleted},
	} {
		act, err := reap(t, b, step.at)
		if err != nil || act.Err != nil {
			t.Errorf("%s: execute %v, action err %v; want neither, so the teardown exits 0", step.what, err, act.Err)
		}
		if act.Outcome != step.want {
			t.Errorf("%s: %s (%s), want %s", step.what, act.Outcome, act.Reason, step.want)
		}
		if step.want == footprint.OutcomeRefused && !strings.Contains(act.Reason, "empty, but not yet for the "+bucketsweep.Grace.String()+" grace") {
			t.Errorf("%s: reason %q, want the grace it waits for", step.what, act.Reason)
		}
		if step.want == footprint.OutcomeRefused && b.gone {
			t.Errorf("%s: deleted", step.what)
		}
	}
	if !b.gone {
		t.Error("past the grace, the bucket was not deleted")
	}
	// The stamp cannot be written: the sweep failed, and so did the step.
	failing := &stagingBucket{a: newAccount(), name: name, tags: spawnTags(), putErr: sdkanswer.Err("AccessDenied")}
	act, err := reap(t, failing, now)
	if err == nil || act.Err == nil || act.Outcome != footprint.OutcomeFailed {
		t.Errorf("a sweep that could not stamp the bucket: %s (%s), execute %v, err %v; want failed", act.Outcome, act.Reason, err, act.Err)
	}
}
