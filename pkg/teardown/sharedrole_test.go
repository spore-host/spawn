package teardown

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/iam"
	iamtypes "github.com/aws/aws-sdk-go-v2/service/iam/types"
	"github.com/spore-host/libs/footprint"
	"github.com/spore-host/libs/lifecycle"

	"github.com/spore-host/spawn/internal/sdkanswer"
	spawnaws "github.com/spore-host/spawn/pkg/aws"
	fs "github.com/spore-host/spawn/pkg/footprintspawn"
	"github.com/spore-host/spawn/pkg/instancerole"
	"github.com/spore-host/spawn/pkg/poolqueue"
)

// The shared role and profile, at the level of the IAM calls a teardown
// makes (spawn#1657): what a real account holds besides spawn's own, and
// what deleting them must leave alone.

const (
	sharedRoleARN    = "arn:aws:iam::" + acct + ":role/" + instancerole.SharedRoleName
	sharedProfileARN = "arn:aws:iam::" + acct + ":instance-profile/" + instancerole.SharedProfileName
	permanentPolicy  = "arn:aws:iam::" + acct + ":policy/spore-host/spored-policy-v4"
	idlePolicy       = "arn:aws:iam::" + acct + ":policy/spore-host/spored-policy-v3"
	ssmPolicy        = "arn:aws:iam::aws:policy/AmazonSSMManagedInstanceCore"
)

// iamAccount is IAM as the shared role sees it: roles, instance profiles
// holding roles, inline policies by role, managed policies attached by role,
// and managed policies with their tags. IAM's own refusals are modelled:
// DeleteInstanceProfile while it holds a role, DeleteRole while the role has
// a profile or a policy, DeletePolicy while it is attached.
type iamAccount struct {
	mu       sync.Mutex
	calls    []string
	roles    map[string]bool
	profiles map[string][]string
	inline   map[string][]string
	attached map[string][]string
	policies map[string]map[string]string
	// after runs, under the lock, right after the call it is keyed by
	// returns ("IAM.ListRolePolicies"), once.
	after map[string]func()
	// fail, if set for a call's key, is what that call answers.
	fail map[string]error
}

func newIAMAccount() *iamAccount {
	return &iamAccount{
		roles:    map[string]bool{instancerole.SharedRoleName: true},
		profiles: map[string][]string{instancerole.SharedProfileName: {instancerole.SharedRoleName}},
		inline: map[string][]string{instancerole.SharedRoleName: {
			"spored-policy", spawnaws.DNSInvokePolicyName("arn:aws:lambda:us-east-1:" + acct + ":function:dns"),
		}},
		attached: map[string][]string{instancerole.SharedRoleName: {permanentPolicy, idlePolicy, ssmPolicy}},
		policies: map[string]map[string]string{
			permanentPolicy: spawnTags("spore-host:permanent", "true"),
			idlePolicy:      spawnTags(),
		},
		after: map[string]func(){},
	}
}

func (a *iamAccount) attachments(arn string) int32 {
	var n int32
	for _, ps := range a.attached {
		if slices.Contains(ps, arn) {
			n++
		}
	}
	return n
}

func (a *iamAccount) profilesOf(role string) []string {
	var out []string
	for p, rs := range a.profiles {
		if slices.Contains(rs, role) {
			out = append(out, p)
		}
	}
	slices.Sort(out)
	return out
}

func (a *iamAccount) answer(service, op string, in any) (any, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	key := service + "." + op
	a.calls = append(a.calls, key)
	if f := a.after[key]; f != nil {
		defer func() { delete(a.after, key); f() }()
	}
	if err := a.fail[key]; err != nil {
		return nil, err
	}
	noSuch := &iamtypes.NoSuchEntityException{Message: aws.String("gone (fake)")}
	conflict := func(m string) error { return &iamtypes.DeleteConflictException{Message: aws.String(m + " (fake)")} }
	switch key {
	case "IAM.GetRole":
		n := aws.ToString(in.(*iam.GetRoleInput).RoleName)
		if !a.roles[n] {
			return nil, noSuch
		}
		return &iam.GetRoleOutput{Role: &iamtypes.Role{RoleName: aws.String(n), CreateDate: aws.Time(long), Tags: iamT(spawnTags())}}, nil
	case "IAM.GetInstanceProfile":
		n := aws.ToString(in.(*iam.GetInstanceProfileInput).InstanceProfileName)
		rs, ok := a.profiles[n]
		if !ok {
			return nil, noSuch
		}
		var roles []iamtypes.Role
		for _, r := range rs {
			roles = append(roles, iamtypes.Role{RoleName: aws.String(r)})
		}
		return &iam.GetInstanceProfileOutput{InstanceProfile: &iamtypes.InstanceProfile{InstanceProfileName: aws.String(n),
			CreateDate: aws.Time(long), Tags: iamT(spawnTags()), Roles: roles}}, nil
	case "IAM.ListInstanceProfilesForRole":
		n := aws.ToString(in.(*iam.ListInstanceProfilesForRoleInput).RoleName)
		if !a.roles[n] {
			return nil, noSuch
		}
		out := &iam.ListInstanceProfilesForRoleOutput{}
		for _, p := range a.profilesOf(n) {
			out.InstanceProfiles = append(out.InstanceProfiles, iamtypes.InstanceProfile{InstanceProfileName: aws.String(p)})
		}
		return out, nil
	case "IAM.RemoveRoleFromInstanceProfile":
		in := in.(*iam.RemoveRoleFromInstanceProfileInput)
		p := aws.ToString(in.InstanceProfileName)
		a.profiles[p] = slices.DeleteFunc(a.profiles[p], func(r string) bool { return r == aws.ToString(in.RoleName) })
	case "IAM.DeleteInstanceProfile":
		n := aws.ToString(in.(*iam.DeleteInstanceProfileInput).InstanceProfileName)
		rs, ok := a.profiles[n]
		switch {
		case !ok:
			return nil, noSuch
		case len(rs) > 0:
			return nil, conflict("must remove roles from instance profile first")
		}
		delete(a.profiles, n)
	case "IAM.ListRolePolicies":
		n := aws.ToString(in.(*iam.ListRolePoliciesInput).RoleName)
		if !a.roles[n] {
			return nil, noSuch
		}
		return &iam.ListRolePoliciesOutput{PolicyNames: slices.Clone(a.inline[n])}, nil
	case "IAM.DeleteRolePolicy":
		in := in.(*iam.DeleteRolePolicyInput)
		n := aws.ToString(in.RoleName)
		a.inline[n] = slices.DeleteFunc(a.inline[n], func(p string) bool { return p == aws.ToString(in.PolicyName) })
	case "IAM.ListAttachedRolePolicies":
		n := aws.ToString(in.(*iam.ListAttachedRolePoliciesInput).RoleName)
		if !a.roles[n] {
			return nil, noSuch
		}
		out := &iam.ListAttachedRolePoliciesOutput{}
		for _, p := range a.attached[n] {
			out.AttachedPolicies = append(out.AttachedPolicies, iamtypes.AttachedPolicy{PolicyArn: aws.String(p)})
		}
		return out, nil
	case "IAM.DetachRolePolicy":
		in := in.(*iam.DetachRolePolicyInput)
		n := aws.ToString(in.RoleName)
		a.attached[n] = slices.DeleteFunc(a.attached[n], func(p string) bool { return p == aws.ToString(in.PolicyArn) })
	case "IAM.DeleteRole":
		n := aws.ToString(in.(*iam.DeleteRoleInput).RoleName)
		switch {
		case !a.roles[n]:
			return nil, noSuch
		case len(a.profilesOf(n)) > 0:
			return nil, conflict("must remove role from instance profile first")
		case len(a.inline[n]) > 0 || len(a.attached[n]) > 0:
			return nil, conflict("must delete policies first")
		}
		delete(a.roles, n)
	case "IAM.GetPolicy":
		arn := aws.ToString(in.(*iam.GetPolicyInput).PolicyArn)
		t, ok := a.policies[arn]
		if !ok {
			return nil, noSuch
		}
		return &iam.GetPolicyOutput{Policy: &iamtypes.Policy{Arn: aws.String(arn), PolicyName: aws.String(arn[strings.LastIndex(arn, "/")+1:]),
			AttachmentCount: aws.Int32(a.attachments(arn)), Tags: iamT(t)}}, nil
	case "IAM.DeletePolicy":
		arn := aws.ToString(in.(*iam.DeletePolicyInput).PolicyArn)
		if a.attachments(arn) > 0 {
			return nil, conflict("attached")
		}
		delete(a.policies, arn)
	default:
		return nil, &iamtypes.ServiceFailureException{Message: aws.String("unmodelled " + key + " (fake)")}
	}
	return nil, nil
}

// writes are the calls that change something, in order, with no reads.
func (a *iamAccount) writes() []string {
	a.mu.Lock()
	defer a.mu.Unlock()
	var out []string
	for _, c := range a.calls {
		op := c[strings.Index(c, ".")+1:]
		if !strings.HasPrefix(op, "Get") && !strings.HasPrefix(op, "List") {
			out = append(out, c)
		}
	}
	return out
}

// sharedPlan is the shared pair and the two spored policies attached to the
// role, as `spawn footprint` plans them: the permanent one kept.
func sharedPlan() []footprint.Resource {
	perm := planned(permanentPolicy, fs.TypeManagedPolicy, fs.RegionGlobal, "spored-policy-v4", spawnTags("spore-host:permanent", "true"), fs.Facts{})
	idle := planned(idlePolicy, fs.TypeManagedPolicy, fs.RegionGlobal, "spored-policy-v3", spawnTags(), fs.Facts{})
	role := planned(sharedRoleARN, fs.TypeRole, fs.RegionGlobal, instancerole.SharedRoleName, spawnTags(), fs.Facts{})
	role.DependsOn = []string{permanentPolicy, idlePolicy}
	prof := planned(sharedProfileARN, fs.TypeInstanceProfile, fs.RegionGlobal, instancerole.SharedProfileName, spawnTags(), fs.Facts{})
	prof.DependsOn = []string{sharedRoleARN}
	return []footprint.Resource{perm, idle, role, prof}
}

// runShared runs sharedPlan against a with the Deleter newD builds; between
// a Describe of the named row and its Delete, then runs (nil: nothing).
func runShared(t *testing.T, a *iamAccount, mode footprint.Mode, newD func(aws.Config, Options) footprint.ByType,
	typ string, then func()) map[string]footprint.Action {
	t.Helper()
	plan, err := footprint.NewPlan(fs.Tool, fs.Patterns, sharedPlan())
	if err != nil {
		t.Fatal(err)
	}
	d := newD(sdkanswer.Config("us-east-1", a.answer), Options{
		Account: acct, Now: func() time.Time { return now }, RoleReferences: collected(t),
		Workers: func(context.Context) (poolqueue.InUse, error) {
			return poolqueue.InUse{Profiles: map[string]bool{}, RunIDs: map[string]bool{}, Regions: map[string]bool{"us-east-1": true}}, nil
		},
		sleep: func(context.Context, time.Duration) error { return nil },
	})
	if then != nil {
		d[typ] = describedThen{Deleter: d[typ], then: func() {
			a.mu.Lock()
			defer a.mu.Unlock()
			then()
		}}
	}
	l := testLeaseIf(t, mode)
	res, err := footprint.Execute(ctx, plan, mode, d, l)
	if err != nil {
		t.Logf("execute: %v", err)
	}
	return outcomes(res)
}

func testLeaseIf(t *testing.T, mode footprint.Mode) *lifecycle.Lease {
	if mode != footprint.ModeReap {
		return nil
	}
	return testLease(t)
}

// describedThen runs then once, after the first Describe that succeeds.
type describedThen struct {
	footprint.Deleter
	then func()
}

func (w describedThen) Describe(ctx context.Context, r footprint.Resource) (footprint.Resource, error) {
	live, err := w.Deleter.Describe(ctx, r)
	if err == nil && w.then != nil {
		w.then()
	}
	return live, err
}

// The probe's account: spored-instance-role with spawn's inline policies, a
// spored policy tagged spore-host:permanent=true, an idle spored policy and
// an AWS managed policy attached. The reap deletes spawn's inline policies,
// detaches all three, deletes the role and its profile, and deletes the idle
// spored policy at its own row. The permanent one is detached, never
// deleted: its row is kept, and nothing else deletes it.
func TestTheSharedRoleGoesAndAPermanentPolicyStays(t *testing.T) {
	for _, newD := range []struct {
		name string
		f    func(aws.Config, Options) footprint.ByType
	}{{"New", New}, {"NewAccountIdle", NewAccountIdle}} {
		t.Run(newD.name, func(t *testing.T) {
			a := newIAMAccount()
			got := runShared(t, a, footprint.ModeReap, newD.f, "", nil)
			for arn, want := range map[string]footprint.Outcome{
				sharedProfileARN: footprint.OutcomeDeleted, sharedRoleARN: footprint.OutcomeDeleted,
				idlePolicy: footprint.OutcomeDeleted, permanentPolicy: footprint.OutcomeKept,
			} {
				if got[arn].Outcome != want {
					t.Errorf("%s: %s (%s %v), want %s", arn, got[arn].Outcome, got[arn].Reason, got[arn].Err, want)
				}
			}
			if _, ok := a.policies[permanentPolicy]; !ok {
				t.Error("the permanent policy was deleted")
			}
			if n := strings.Count(strings.Join(a.writes(), ","), "IAM.DeletePolicy"); n != 1 {
				t.Errorf("%d DeletePolicy calls, want 1 (the idle policy's row): %v", n, a.writes())
			}
			if a.roles[instancerole.SharedRoleName] || len(a.profiles) != 0 {
				t.Errorf("the role or its profile survived: roles %v profiles %v", a.roles, a.profiles)
			}
		})
	}
}

// A user's inline policy on the shared role (the owner account's carries
// microbiome-demo-ec2-describe and omics-demo-ec2) keeps the role and its
// profile, at the re-check, with the policy's name, and nothing is changed.
// RemoveResource deleted the user's policies with the role.
func TestASharedRoleWithAUsersInlinePolicyIsKeptWhole(t *testing.T) {
	for _, mode := range []footprint.Mode{footprint.ModeReport, footprint.ModeReap} {
		t.Run(string(mode), func(t *testing.T) {
			a := newIAMAccount()
			a.inline[instancerole.SharedRoleName] = append(a.inline[instancerole.SharedRoleName], "microbiome-demo-ec2-describe", "omics-demo-ec2")
			got := runShared(t, a, mode, NewAccountIdle, "", nil)
			prof := got[sharedProfileARN]
			want := "at the re-check: its role spored-instance-role: it carries inline policies microbiome-demo-ec2-describe and omics-demo-ec2, which teardown does not own: remove them, or delete the role by hand"
			if prof.Outcome != footprint.OutcomeRefused || prof.Reason != want || prof.Err != nil {
				t.Errorf("profile: %s %q %v, want refused %q", prof.Outcome, prof.Reason, prof.Err, want)
			}
			if r := got[sharedRoleARN]; r.Outcome != footprint.OutcomeSkipped {
				t.Errorf("role: %s (%s), want skipped behind its profile", r.Outcome, r.Reason)
			}
			if w := a.writes(); len(w) != 0 {
				t.Errorf("changes made: %v", w)
			}
		})
	}
}

// A managed policy on the shared role that spawn's setup does not attach (a
// user's own, or an AWS one they chose) keeps the role and its profile, like
// a user's inline policy, with the policy's ARN, in New and NewAccountIdle,
// in report and reap: detaching it would take it from whatever else uses the
// role. Before, it was detached and the role deleted.
func TestASharedRoleWithAUsersManagedPolicyIsKeptWhole(t *testing.T) {
	for _, foreign := range []string{
		"arn:aws:iam::" + acct + ":policy/team-s3-read",
		"arn:aws:iam::aws:policy/CloudWatchAgentServerPolicy",
	} {
		for _, newD := range []struct {
			name string
			f    func(aws.Config, Options) footprint.ByType
		}{{"New", New}, {"NewAccountIdle", NewAccountIdle}} {
			for _, mode := range []footprint.Mode{footprint.ModeReport, footprint.ModeReap} {
				t.Run(foreign[strings.LastIndex(foreign, "/")+1:]+"/"+newD.name+"/"+string(mode), func(t *testing.T) {
					a := newIAMAccount()
					a.attached[instancerole.SharedRoleName] = append(a.attached[instancerole.SharedRoleName], foreign)
					got := runShared(t, a, mode, newD.f, "", nil)
					prof := got[sharedProfileARN]
					want := "at the re-check: its role spored-instance-role: it has managed policy " + foreign +
						" attached, which teardown does not own: detach it, or delete the role by hand"
					if prof.Outcome != footprint.OutcomeRefused || prof.Reason != want || prof.Err != nil {
						t.Errorf("profile: %s %q %v, want refused %q", prof.Outcome, prof.Reason, prof.Err, want)
					}
					if r := got[sharedRoleARN]; r.Outcome != footprint.OutcomeSkipped {
						t.Errorf("role: %s (%s), want skipped behind its profile", r.Outcome, r.Reason)
					}
					if w := a.writes(); len(w) != 0 {
						t.Errorf("changes made: %v", w)
					}
					if !slices.Contains(a.attached[instancerole.SharedRoleName], foreign) || !a.roles[instancerole.SharedRoleName] {
						t.Errorf("the user's policy or the role is gone: %v", a.attached[instancerole.SharedRoleName])
					}
				})
			}
		}
	}
}

// The role's own re-check refuses a user's inline policy too, with its name,
// when no profile of the plan is in front of it.
func TestTheSharedRolesRecheckNamesAUsersInlinePolicy(t *testing.T) {
	a := newIAMAccount()
	delete(a.profiles, instancerole.SharedProfileName)
	a.inline[instancerole.SharedRoleName] = append(a.inline[instancerole.SharedRoleName], "omics-demo-ec2")
	got := runShared(t, a, footprint.ModeReap, NewAccountIdle, "", nil)
	r := got[sharedRoleARN]
	want := "at the re-check: it carries inline policy omics-demo-ec2, which teardown does not own: remove it, or delete the role by hand"
	if r.Outcome != footprint.OutcomeRefused || r.Reason != want {
		t.Errorf("role: %s %q, want refused %q", r.Outcome, r.Reason, want)
	}
	for _, w := range a.writes() {
		if w != "IAM.DeleteInstanceProfile" { // the plan's profile row: gone already
			t.Errorf("a change: %s", w)
		}
	}
}

// The shared role in an instance profile the plan does not remove keeps the
// role, and the plan's profile with it: in use, nothing changed. Before,
// the role was taken out of every profile it was in, errors ignored.
func TestASharedRoleInAnUnplannedProfileIsKeptWhole(t *testing.T) {
	for _, mode := range []footprint.Mode{footprint.ModeReport, footprint.ModeReap} {
		t.Run(string(mode), func(t *testing.T) {
			a := newIAMAccount()
			a.profiles["lab-profile"] = []string{instancerole.SharedRoleName}
			got := runShared(t, a, mode, NewAccountIdle, "", nil)
			prof := got[sharedProfileARN]
			want := "at the re-check: in use: its role spored-instance-role: in instance profile lab-profile, which this teardown does not remove"
			if prof.Outcome != footprint.OutcomeRefused || prof.Reason != want {
				t.Errorf("profile: %s %q, want refused %q", prof.Outcome, prof.Reason, want)
			}
			if r := got[sharedRoleARN]; r.Outcome != footprint.OutcomeSkipped {
				t.Errorf("role: %s, want skipped", r.Outcome)
			}
			if w := a.writes(); len(w) != 0 {
				t.Errorf("changes made: %v", w)
			}
			if !slices.Equal(a.profiles["lab-profile"], []string{instancerole.SharedRoleName}) {
				t.Errorf("lab-profile now holds %v", a.profiles["lab-profile"])
			}
		})
	}
}

// What appears between the role's re-check and its delete (a profile the
// plan does not remove, a user's inline policy) is found by the delete's own
// reads, made before its first change: the role is refused, with nothing
// changed. Before, the role was gutted first and DeleteRole then refused.
func TestTheSharedRolesDeleteReadsBeforeItChangesAnything(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(a *iamAccount)
		want   string
	}{{
		name:   "a profile",
		change: func(a *iamAccount) { a.profiles["lab-profile"] = []string{instancerole.SharedRoleName} },
		want:   "at the delete: in use: in instance profile lab-profile, which this teardown does not remove",
	}, {
		name: "an inline policy",
		change: func(a *iamAccount) {
			a.inline[instancerole.SharedRoleName] = append(a.inline[instancerole.SharedRoleName], "microbiome-demo-ec2-describe")
		},
		want: "at the delete: it carries inline policy microbiome-demo-ec2-describe, which teardown does not own: remove it, or delete the role by hand",
	}, {
		name: "a managed policy",
		change: func(a *iamAccount) {
			a.attached[instancerole.SharedRoleName] = append(a.attached[instancerole.SharedRoleName], "arn:aws:iam::"+acct+":policy/team-s3-read")
		},
		want: "at the delete: it has managed policy arn:aws:iam::" + acct + ":policy/team-s3-read attached, which teardown does not own: detach it, or delete the role by hand",
	}} {
		t.Run(tc.name, func(t *testing.T) {
			a := newIAMAccount()
			got := runShared(t, a, footprint.ModeReap, NewAccountIdle, fs.TypeRole, func() { tc.change(a) })
			if r := got[sharedRoleARN]; r.Outcome != footprint.OutcomeRefused || r.Reason != tc.want {
				t.Errorf("role: %s %q, want refused %q", r.Outcome, r.Reason, tc.want)
			}
			// The profile row went first, as planned; nothing of the role's.
			for _, w := range a.writes() {
				if w != "IAM.RemoveRoleFromInstanceProfile" && w != "IAM.DeleteInstanceProfile" {
					t.Errorf("a change to the role: %s (%v)", w, a.writes())
				}
			}
			if att := a.attached[instancerole.SharedRoleName]; len(a.inline[instancerole.SharedRoleName]) < 2 ||
				!slices.Contains(att, permanentPolicy) || !slices.Contains(att, idlePolicy) || !slices.Contains(att, ssmPolicy) {
				t.Errorf("the role was taken apart: inline %v attached %v", a.inline[instancerole.SharedRoleName], a.attached[instancerole.SharedRoleName])
			}
		})
	}
}

// The profile's delete reads its role again before its first change: a
// user's inline or managed policy that appeared on the role since the
// profile's re-check keeps the profile, with the role still in it.
func TestTheSharedProfilesDeleteReadsItsRoleFirst(t *testing.T) {
	team := "arn:aws:iam::" + acct + ":policy/team-s3-read"
	for _, tc := range []struct {
		name   string
		change func(a *iamAccount)
		want   string
	}{{
		name: "an inline policy",
		change: func(a *iamAccount) {
			a.inline[instancerole.SharedRoleName] = append(a.inline[instancerole.SharedRoleName], "omics-demo-ec2")
		},
		want: "at the delete: its role spored-instance-role: it carries inline policy omics-demo-ec2, which teardown does not own: remove it, or delete the role by hand",
	}, {
		name: "a managed policy",
		change: func(a *iamAccount) {
			a.attached[instancerole.SharedRoleName] = append(a.attached[instancerole.SharedRoleName], team)
		},
		want: "at the delete: its role spored-instance-role: it has managed policy " + team + " attached, which teardown does not own: detach it, or delete the role by hand",
	}} {
		t.Run(tc.name, func(t *testing.T) {
			a := newIAMAccount()
			got := runShared(t, a, footprint.ModeReap, NewAccountIdle, fs.TypeInstanceProfile, func() { tc.change(a) })
			p := got[sharedProfileARN]
			if p.Outcome != footprint.OutcomeRefused || p.Reason != tc.want {
				t.Errorf("profile: %s %q, want refused %q", p.Outcome, p.Reason, tc.want)
			}
			if w := a.writes(); len(w) != 0 {
				t.Errorf("changes made: %v", w)
			}
		})
	}
}

// A shared role with a user's inline policy and a user's managed policy is
// refused naming both (spawn#1837), and still refused, naming the inline one,
// when the attached policies cannot be read: it is refused whatever they are.
func TestASharedRoleNamesEveryForeignPolicy(t *testing.T) {
	const team = "arn:aws:iam::" + acct + ":policy/team-s3-read"
	for _, c := range []struct {
		name string
		fail error
		want string
	}{
		{"both read", nil, "at the re-check: its role spored-instance-role: it carries inline policy omics-demo-ec2 and has managed policy " + team +
			" attached, which teardown does not own: remove and detach them, or delete the role by hand"},
		{"attached unreadable", errors.New("AccessDenied: iam:ListAttachedRolePolicies"),
			"at the re-check: its role spored-instance-role: it carries inline policy omics-demo-ec2, which teardown does not own: remove it, or delete the role by hand"},
	} {
		t.Run(c.name, func(t *testing.T) {
			a := newIAMAccount()
			a.inline[instancerole.SharedRoleName] = append(a.inline[instancerole.SharedRoleName], "omics-demo-ec2")
			a.attached[instancerole.SharedRoleName] = append(a.attached[instancerole.SharedRoleName], team)
			a.policies[team] = map[string]string{"owner": "team"}
			if c.fail != nil {
				a.fail = map[string]error{"IAM.ListAttachedRolePolicies": c.fail}
			}
			got := runShared(t, a, footprint.ModeReport, NewAccountIdle, "", nil)
			if prof := got[sharedProfileARN]; prof.Outcome != footprint.OutcomeRefused || prof.Reason != c.want {
				t.Errorf("profile: %s %q %v\n want refused %q", prof.Outcome, prof.Reason, prof.Err, c.want)
			}
		})
	}
}

// A refused shared role names every foreign policy (spawn#1837): one per
// kind as before, every one of several, both kinds at once, and past
// maxNamedPolicies a count of the rest.
func TestForeignPoliciesRefusalNamesEveryPolicy(t *testing.T) {
	many := make([]string, maxNamedPolicies+3)
	for i := range many {
		many[i] = fmt.Sprintf("demo-%02d", i)
	}
	for _, c := range []struct {
		name            string
		inline, managed []string
		want            string
	}{
		{"one inline", []string{"a"}, nil,
			"it carries inline policy a, which teardown does not own: remove it, or delete the role by hand"},
		{"one managed", nil, []string{"arn:p"},
			"it has managed policy arn:p attached, which teardown does not own: detach it, or delete the role by hand"},
		{"three inline", []string{"a", "b", "c"}, nil,
			"it carries inline policies a, b and c, which teardown does not own: remove them, or delete the role by hand"},
		{"two managed", nil, []string{"arn:p", "arn:q"},
			"it has managed policies arn:p and arn:q attached, which teardown does not own: detach them, or delete the role by hand"},
		{"both", []string{"a"}, []string{"arn:p"},
			"it carries inline policy a and has managed policy arn:p attached, which teardown does not own: remove and detach them, or delete the role by hand"},
		{"capped", many, nil,
			"it carries inline policies " + strings.Join(many[:maxNamedPolicies], ", ") + " and 3 more, which teardown does not own: remove them, or delete the role by hand"},
	} {
		err := foreignPoliciesRefusal(c.inline, c.managed)
		var re *footprint.RefusalError
		if !errors.As(err, &re) || re.Reason != c.want {
			t.Errorf("%s: %v (a refusal: %v)\n want %s", c.name, err, errors.As(err, &re), c.want)
		}
	}
}
