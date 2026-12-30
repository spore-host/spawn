package footprintspawn

import (
	"strings"
	"testing"

	"github.com/spore-host/libs/footprint"
	"github.com/spore-host/libs/tags"
)

const account = "123456789012"

func spawnTags(extra ...string) map[string]string {
	m := map[string]string{tags.ManagedBy: string(tags.ToolSpawn), "spawn:managed": "true"}
	for i := 0; i+1 < len(extra); i += 2 {
		m[extra[i]] = extra[i+1]
	}
	return m
}

func finished(r footprint.Resource, f Facts) footprint.Resource {
	if f.Account == "" {
		f.Account = account
	}
	Finish(&r, f)
	return r
}

// One test per ownership value, from the issue's rules. Only
// spore-host:managed-by=spawn makes a resource spawn's (spawn#1658): a name,
// and spawn's legacy spawn:managed and spawn:created-by tags, do not, and
// nothing is legacy-name any more.
func TestOwnership(t *testing.T) {
	for _, c := range []struct {
		name string
		tags map[string]string
		want footprint.Ownership
	}{
		{"spawn-instance-abc", spawnTags(), footprint.OwnershipTagged},
		{"spawn-instance-abc", map[string]string{tags.ManagedBy: string(tags.ToolSpawn)}, footprint.OwnershipTagged},
		{"spawn-instance-abc", map[string]string{"spawn:managed": "true"}, footprint.OwnershipForeign},
		{"spawn-instance-abc", map[string]string{"spawn:managed": "true", "spawn:created-by": "spawn"}, footprint.OwnershipForeign},
		{"spawn-instance-abc", nil, footprint.OwnershipForeign},
		{"spawn-instance-abc", map[string]string{tags.ManagedBy: ""}, footprint.OwnershipForeign},
		// spore.host's own service is never spawn's, whatever else it
		// carries.
		{"spawn-ttl-reaper", map[string]string{"spawn:managed": "true", tags.Role: tags.RoleService}, footprint.OwnershipForeign},
		{"spawn-ttl-reaper", spawnTags(tags.Role, tags.RoleService), footprint.OwnershipForeign},
		{"spawn-instance-abc", map[string]string{tags.ManagedBy: "calque"}, footprint.OwnershipForeign},
		{"spawn-instance-abc", map[string]string{tags.ManagedBy: "lagotto"}, footprint.OwnershipForeign},
		{"spore-host-lifecycle", map[string]string{tags.ManagedBy: string(tags.ToolShared)}, footprint.OwnershipForeign},
		// The name wins: calque's resources are calque's whatever they carry.
		{"calque-nfs-sg", spawnTags(), footprint.OwnershipForeign},
		{"/aws/lambda/lagotto-poller", nil, footprint.OwnershipForeign},
	} {
		if got := OwnershipOf(c.name, c.tags); got != c.want {
			t.Errorf("OwnershipOf(%q, %v) = %s, want %s", c.name, c.tags, got, c.want)
		}
	}
}

// ServiceOnly is spore.host's own service with no claim of spawn's: the rows
// the footprint leaves out (spawn#1658). One that also carries spawn's tag is
// not, so it is listed, as foreign.
func TestServiceOnly(t *testing.T) {
	for _, c := range []struct {
		tags map[string]string
		want bool
	}{
		{map[string]string{tags.Role: tags.RoleService}, true},
		{map[string]string{tags.Role: tags.RoleService, "spawn:managed": "true", tags.Component: "ttl-reaper"}, true},
		{map[string]string{tags.Role: tags.RoleService, tags.ManagedBy: "lagotto"}, true},
		{spawnTags(tags.Role, tags.RoleService), false},
		{spawnTags(), false},
		{map[string]string{"spawn:managed": "true"}, false},
		{nil, false},
	} {
		if got := ServiceOnly(c.tags); got != c.want {
			t.Errorf("ServiceOnly(%v) = %v, want %v", c.tags, got, c.want)
		}
	}
}

// HasSpawnName: a name Patterns registers for the type, or the reaper's
// default-named artifact bucket in this account and its own region. Not a
// name the footprint finds only by a broader prefix, nor the type's pattern
// for another type.
func TestHasSpawnName(t *testing.T) {
	for _, c := range []struct {
		r    footprint.Resource
		want bool
	}{
		{footprint.Resource{Type: TypeRole, Name: "spawn-instance-af541989"}, true},
		{footprint.Resource{Type: TypeRole, Name: "spored-instance-role"}, true},
		{footprint.Resource{Type: TypeInstanceProfile, Name: "spored-instance-profile"}, true},
		{footprint.Resource{Type: TypeQueue, Name: "spawn-pool-run1"}, true},
		{footprint.Resource{Type: TypeBucket, Region: "us-west-2", Name: "spawn-results-" + account + "-us-west-2"}, true},
		{footprint.Resource{Type: TypeBucket, Region: "us-west-2", Name: ReaperArtifactBucketName(account, "us-west-2")}, true},
		{footprint.Resource{Type: TypeBucket, Region: "us-east-1", Name: ReaperArtifactBucketName(account, "us-west-2")}, false},
		{footprint.Resource{Type: TypeBucket, Region: "us-west-2", Name: ReaperArtifactBucketName("210987654321", "us-west-2")}, false},
		// The live review's rows (spawn#1658): not names spawn registers.
		{footprint.Resource{Type: TypeRole, Name: "SpawnSweepCrossAccountRole"}, false},
		{footprint.Resource{Type: TypeRole, Name: "spore-portal-e2e"}, false},
		{footprint.Resource{Type: TypeRole, Name: "spawn-ttl-reaper-ec2"}, false},
		{footprint.Resource{Type: TypeInstanceProfile, Name: "spored-instance-role"}, false},
		{footprint.Resource{Type: TypeFunction, Name: "spawn-ttl-reaper"}, false},
		{footprint.Resource{Type: TypeStack, Name: "spawn-bot-cross-account"}, false},
		{footprint.Resource{Type: TypeBucket, Region: "us-east-1", Name: "spawn-schedules-us-east-1"}, false},
	} {
		if got := HasSpawnName(c.r, account); got != c.want {
			t.Errorf("HasSpawnName(%s %q in %q) = %v, want %v", c.r.Type, c.r.Name, c.r.Region, got, c.want)
		}
	}
}

// One test per class, in the documented order of precedence.
func TestClassify(t *testing.T) {
	sg := footprint.Resource{ARN: "arn:aws:ec2:us-east-1:" + account + ":security-group/sg-1", Type: TypeSecurityGroup, Name: "spawn-dcv", Tags: spawnTags()}
	boundary := footprint.Resource{ARN: "arn:aws:iam::" + account + ":policy/spore-host/spawn-instance-boundary", Type: TypeManagedPolicy,
		Name: "spawn-instance-boundary", Tags: spawnTags()}
	withTag := func(r footprint.Resource, k, v string) footprint.Resource {
		r.Tags = spawnTags(k, v)
		return r
	}
	for _, c := range []struct {
		what string
		r    footprint.Resource
		f    Facts
		want footprint.Class
	}{
		{"the boundary", boundary, Facts{}, footprint.ClassPermanent},
		{"spore-host:permanent", withTag(sg, tags.Permanent, tags.PermanentTrue), Facts{}, footprint.ClassPermanent},
		{"role=service", withTag(sg, tags.Role, tags.RoleService), Facts{InUse: "x"}, footprint.ClassPermanent},
		{"the infra account", sg, Facts{Account: InfraAccountID}, footprint.ClassPermanent},
		{"user data beats in use", sg, Facts{UserData: "holds results", InUse: "x"}, footprint.ClassUserData},
		{"in use", sg, Facts{InUse: "on 1 network interface(s)", Residue: "x"}, footprint.ClassActive},
		{"residue", sg, Facts{Residue: "a deployed stack"}, footprint.ClassResidue},
		{"litter", sg, Facts{}, footprint.ClassLitter},
	} {
		if c.f.Account == "" {
			c.f.Account = account
		}
		if got, _ := Classify(c.r, c.f); got != c.want {
			t.Errorf("%s: class %s, want %s", c.what, got, c.want)
		}
	}
}

// Deletable: a tagged litter resource of a registered type and name.
func TestTaggedLitterIsDeletable(t *testing.T) {
	r := finished(footprint.Resource{ARN: "arn:aws:ec2:us-east-1:" + account + ":volume/vol-0123456789abcdef0",
		Type: TypeVolume, Name: "vol-0123456789abcdef0", Tags: spawnTags()}, Facts{})
	if !r.Deletable || r.Ownership != footprint.OwnershipTagged || r.Class != footprint.ClassLitter {
		t.Fatalf("tagged, unattached volume: %+v", r)
	}
}

// The never-deletable kinds: user data, the boundary, role=service, foreign
// (calque, lagotto, and what only spawn's name or spawn:managed matched), and
// active. Each is built to look as deletable as
// possible otherwise, so only the rule under test can refuse it.
func TestNeverDeletable(t *testing.T) {
	for _, c := range []struct {
		what string
		r    footprint.Resource
		f    Facts
		why  string
	}{
		{"a results bucket holding results",
			footprint.Resource{ARN: "arn:aws:s3:::spawn-results-" + account + "-us-east-1", Type: TypeBucket, Name: "spawn-results-" + account + "-us-east-1", Tags: spawnTags()},
			Facts{UserData: "holds results"}, "class user-data"},
		{"an AMI",
			footprint.Resource{ARN: "arn:aws:ec2:us-east-1::image/ami-1", Type: TypeImage, Name: "spawn-thing", Tags: spawnTags()},
			Facts{UserData: "an image"}, "class user-data"},
		{"the boundary",
			footprint.Resource{ARN: "arn:aws:iam::" + account + ":policy/spore-host/spawn-instance-boundary", Type: TypeManagedPolicy, Name: "spawn-instance-boundary", Tags: spawnTags()},
			Facts{}, "spawn-instance-boundary"},
		{"a role=service security group",
			footprint.Resource{ARN: "arn:aws:ec2:us-east-1:" + account + ":security-group/sg-1", Type: TypeSecurityGroup, Name: "spawn-dcv", Tags: spawnTags(tags.Role, tags.RoleService)},
			Facts{}, `ownership is "foreign"`},
		{"calque's queue, by tag",
			footprint.Resource{ARN: "arn:aws:sqs:us-east-1:" + account + ":spawn-pool-x", Type: TypeQueue, Name: "spawn-pool-x", Tags: map[string]string{tags.ManagedBy: "calque"}},
			Facts{}, `ownership is "foreign"`},
		{"calque's NFS group, by name, carrying spawn's tag",
			footprint.Resource{ARN: "arn:aws:ec2:us-east-1:" + account + ":security-group/sg-2", Type: TypeSecurityGroup, Name: "calque-nfs-sg", Tags: spawnTags()},
			Facts{}, `ownership is "foreign"`},
		{"lagotto's role",
			footprint.Resource{ARN: "arn:aws:iam::" + account + ":role/spawn-instance-lag", Type: TypeRole, Name: "spawn-instance-lag", Tags: map[string]string{tags.ManagedBy: "lagotto", "spawn:managed": "true"}},
			Facts{}, `ownership is "foreign"`},
		// What spawn's library made for another tool before spawn#1800:
		// that tool's managed-by and spawn's legacy pair. teardown and the
		// account-idle sweep plan from this verdict.
		{"calque's dual-claimed real-run role",
			footprint.Resource{ARN: "arn:aws:iam::" + account + ":role/calque-real-run-0011223344556677", Type: TypeRole, Name: "calque-real-run-0011223344556677",
				Tags: map[string]string{tags.ManagedBy: "calque", "calque:managed": "true", "spawn:managed": "true", "spawn:created-by": "spawn"}},
			Facts{}, `ownership is "foreign"`},
		{"calque's dual-claimed real-run profile",
			footprint.Resource{ARN: "arn:aws:iam::" + account + ":instance-profile/calque-real-run-0011223344556677", Type: TypeInstanceProfile, Name: "calque-real-run-0011223344556677",
				Tags: map[string]string{tags.ManagedBy: "calque", "calque:managed": "true", "spawn:managed": "true", "spawn:created-by": "spawn"}},
			Facts{}, `ownership is "foreign"`},
		{"lagotto's dual-claimed profile for an authorized role",
			footprint.Resource{ARN: "arn:aws:iam::" + account + ":instance-profile/research-role", Type: TypeInstanceProfile, Name: "research-role",
				Tags: map[string]string{tags.ManagedBy: "lagotto", "lagotto:managed": "instance-profile", "spawn:managed": "true", "spawn:created-by": "spawn"}},
			Facts{}, `ownership is "foreign"`},
		// spawn:managed alone is no claim of spawn's (spawn#1658): foreign.
		{"a spawn:managed-only role",
			footprint.Resource{ARN: "arn:aws:iam::" + account + ":role/spawn-instance-old", Type: TypeRole, Name: "spawn-instance-old", Tags: map[string]string{"spawn:managed": "true"}},
			Facts{}, `ownership is "foreign"`},
		{"a name-only (untagged) volume",
			footprint.Resource{ARN: "arn:aws:ec2:us-east-1:" + account + ":volume/vol-0123456789abcdef0", Type: TypeVolume, Name: "vol-0123456789abcdef0"},
			Facts{}, `ownership is "foreign"`},
		{"a type spawn only reports",
			footprint.Resource{ARN: "arn:aws:sns:us-east-1:" + account + ":spawn-pipeline-x", Type: TypeTopic, Name: "spawn-pipeline-x", Tags: spawnTags()},
			Facts{}, "matches none"},
		// Active (spawn#1720), refused by footprint.Deletable since libs
		// v0.59.0 (libs#99). The reason must start with ReasonInUse:
		// footprint.Execute then reports the footprint's own reason, with
		// why, for the step it refuses unread.
		{"a running instance",
			footprint.Resource{ARN: "arn:aws:ec2:us-east-1:" + account + ":instance/i-0123456789abcdef0", Type: TypeInstance, Name: "i-0123456789abcdef0", Tags: spawnTags()},
			Facts{InUse: "instance is running"}, footprint.ReasonInUse + " (active: instance is running)"},
		{"a security group on a network interface",
			footprint.Resource{ARN: "arn:aws:ec2:us-east-1:" + account + ":security-group/sg-1", Type: TypeSecurityGroup, Name: "spawn-dcv", Tags: spawnTags()},
			Facts{InUse: "on 1 network interface(s)"}, footprint.ReasonInUse + " (active: on 1 network interface(s))"},
		{"an instance profile on a live instance",
			footprint.Resource{ARN: "arn:aws:iam::" + account + ":instance-profile/spored-instance-profile", Type: TypeInstanceProfile, Name: "spored-instance-profile", Tags: spawnTags()},
			Facts{InUse: "attached to a live instance", Residue: "spawn's shared spored instance profile"}, footprint.ReasonInUse + " (active: attached to a live instance)"},
		{"a pool queue with workers",
			footprint.Resource{ARN: "arn:aws:sqs:us-east-1:" + account + ":spawn-pool-x", Type: TypeQueue, Name: "spawn-pool-x", Tags: spawnTags()},
			Facts{InUse: "the pool has live workers"}, footprint.ReasonInUse + " (active: the pool has live workers)"},
		// Owned by a CloudFormation stack, by its tags alone (libs#100):
		// litter by spawn's own rules, which saw no Facts.Stack.
		{"a volume a live stack's tags name",
			footprint.Resource{ARN: "arn:aws:ec2:us-east-1:" + account + ":volume/vol-0123456789abcdef0", Type: TypeVolume, Name: "vol-0123456789abcdef0",
				Tags: spawnTags(footprint.StackIDTag, "arn:aws:cloudformation:us-east-1:"+account+":stack/spawn-live/1")},
			Facts{}, footprint.StackReason("spawn-live")},
	} {
		r := finished(c.r, c.f)
		if r.Deletable {
			t.Errorf("%s is deletable: %+v", c.what, r)
			continue
		}
		if !strings.Contains(r.Reason, c.why) {
			t.Errorf("%s: refused for %q, want a reason naming %q", c.what, r.Reason, c.why)
		}
		if r.Class == footprint.ClassActive && !strings.HasPrefix(r.Reason, footprint.ReasonInUse) {
			t.Errorf("%s: reason %q does not start with %q", c.what, r.Reason, footprint.ReasonInUse)
		}
	}
}

// What a stack that is gone or failed left (Facts.Litter, spawn#1689) still
// carries the stack's tags, which nothing can remove. It is deletable only
// once the footprint releases it from that stack (StackReleased: its ID, or
// its name), and Finish keeps the release: releasing another stack does
// not.
func TestAReleasedStacksLeftoverIsDeletable(t *testing.T) {
	const stack = "arn:aws:cloudformation:us-east-1:" + account + ":stack/spawn-gone/6"
	vol := footprint.Resource{ARN: "arn:aws:ec2:us-east-1:" + account + ":volume/vol-0123456789abcdef0", Type: TypeVolume,
		Name: "vol-0123456789abcdef0", Tags: spawnTags(footprint.StackIDTag, stack, footprint.StackNameTag, "spawn-gone")}
	f := Facts{Litter: "its stack " + stack + " no longer exists"}
	for _, c := range []struct {
		released string
		want     bool
	}{
		{"", false},
		{stack, true},
		{"spawn-gone", true},
		{"arn:aws:cloudformation:us-east-1:" + account + ":stack/spawn-other/7", false},
	} {
		r := vol
		r.StackReleased = c.released
		r = finished(r, f)
		if r.Deletable != c.want || r.StackReleased != c.released {
			t.Errorf("released %q: deletable %v (%s), stack_released %q; want deletable %v", c.released, r.Deletable, r.Reason, r.StackReleased, c.want)
		}
		if !c.want && !strings.Contains(r.Reason, footprint.StackReason("spawn-gone")) {
			t.Errorf("released %q: reason %q, want the stack's", c.released, r.Reason)
		}
	}
}

// The revert check for calque: a calque resource is foreign and never
// deletable, even when it carries spawn's tag and a name spawn's patterns
// match. Fails if ForeignByName's rule is dropped from OwnershipOf (the
// resource would be classified tagged and come out deletable).
func TestCalqueIsNeverTaggedOrDeletable(t *testing.T) {
	for _, r := range []footprint.Resource{
		{ARN: "arn:aws:iam::" + account + ":role/calque-worker", Type: TypeRole, Name: "calque-worker", Tags: spawnTags()},
		{ARN: "arn:aws:ec2:us-east-1:" + account + ":security-group/sg-9", Type: TypeSecurityGroup, Name: "calque-nfs-sg", Tags: spawnTags()},
		{ARN: "arn:aws:sqs:us-east-1:" + account + ":calque-jobs", Type: TypeQueue, Name: "calque-jobs", Tags: spawnTags()},
	} {
		// A pattern that matches the name, so only ownership can refuse it.
		f := finished(r, Facts{})
		if f.Ownership == footprint.OwnershipTagged {
			t.Errorf("%s classified %s", r.Name, f.Ownership)
		}
		if ok, _ := footprint.Deletable(f, Tool, append([]footprint.NamePattern{footprint.MustPattern("", `calque-.+`)}, Patterns...)); ok {
			t.Errorf("%s is deletable with a pattern that matches it", r.Name)
		}
	}
}

func TestPatterns(t *testing.T) {
	match := func(typ, name string) bool {
		for _, p := range Patterns {
			if p.Matches(footprint.Resource{Type: typ, Name: name}) {
				return true
			}
		}
		return false
	}
	for _, c := range []struct {
		typ, name string
		want      bool
	}{
		{TypeManagedPolicy, "spored-policy-v3", true},
		{TypeManagedPolicy, "spored-baseline-policy-v12", true},
		{TypeManagedPolicy, "spored-policy-v0", false},
		{TypeManagedPolicy, "spawn-instance-boundary", false},
		{TypeBucket, "spawn-results-" + account + "-us-east-1", true},
		{TypeBucket, "spawn-staging-" + account + "-eu-west-2", true},
		{TypeBucket, "spawn-schedules-us-east-1", false},
		{TypeRole, "spawn-instance-af541989", true},
		{TypeRole, "spored-instance-role", true},
		{TypeRole, "spawn-ttl-reaper-ec2", false},
		{TypeQueue, "spawn-pool-run1", true},
		{TypeQueue, "calque-jobs", false},
		{TypeSecurityGroup, "default", false},
		{TypeStack, "spawn-bot", false},
	} {
		if got := match(c.typ, c.name); got != c.want {
			t.Errorf("%s %q: matched %v, want %v", c.typ, c.name, got, c.want)
		}
	}
}

// The user lifecycle policy is permanent account setup, like the boundary
// (owner decision, spore-host/spore-host#752; spawn#1666): classed permanent
// and never deletable, whether tagged permanent or created untagged (tagging
// refused), attached or not, and whether matched by ARN or by name. Only
// `spawn setup-account --remove` removes it.
func TestUserLifecyclePolicyIsPermanent(t *testing.T) {
	const arn = "arn:aws:iam::" + account + ":policy/spore-host/" + UserLifecyclePolicyName
	permanent := spawnTags()
	permanent[tags.Permanent] = tags.PermanentTrue
	for _, tc := range []struct {
		name string
		r    footprint.Resource
		f    Facts
	}{
		{"tagged permanent", footprint.Resource{ARN: arn, Type: TypeManagedPolicy, Name: UserLifecyclePolicyName, Tags: permanent}, Facts{}},
		{"tagged permanent, attached", footprint.Resource{ARN: arn, Type: TypeManagedPolicy, Name: UserLifecyclePolicyName, Tags: permanent},
			Facts{InUse: "attached to, or the boundary of, 2 role(s)"}},
		{"spawn-tagged without the permanent tag", footprint.Resource{ARN: arn, Type: TypeManagedPolicy, Name: UserLifecyclePolicyName, Tags: spawnTags()}, Facts{}},
		{"untagged", footprint.Resource{ARN: arn, Type: TypeManagedPolicy, Name: UserLifecyclePolicyName}, Facts{}},
		{"by name only", footprint.Resource{ARN: "x", Type: TypeManagedPolicy, Name: UserLifecyclePolicyName, Tags: spawnTags()}, Facts{}},
	} {
		r := tc.r
		tc.f.Account = account
		Finish(&r, tc.f)
		if r.Class != footprint.ClassPermanent || r.Deletable {
			t.Errorf("%s: class %s deletable %v (%s), want permanent and kept", tc.name, r.Class, r.Deletable, r.Reason)
		}
		if !IsUserLifecyclePolicy(tc.r) {
			t.Errorf("%s: not recognised as the user lifecycle policy", tc.name)
		}
	}
	// A spored policy at the same path is not it.
	if IsUserLifecyclePolicy(footprint.Resource{ARN: "arn:aws:iam::" + account + ":policy/spore-host/spored-policy-v3", Type: TypeManagedPolicy, Name: "spored-policy-v3"}) {
		t.Error("a spored policy matched as the user lifecycle policy")
	}
}

// ClassReason reads back the class's why that Finish recorded, for a
// deletable row and a refused one alike, and nothing for a row whose class
// has no why (spawn#1811, which prints it).
func TestClassReason(t *testing.T) {
	sg := footprint.Resource{ARN: "arn:aws:ec2:us-east-1:" + account + ":security-group/sg-1", Type: TypeSecurityGroup, Name: "spawn-dcv"}
	tagged := sg
	tagged.Tags = spawnTags()
	legacy := sg
	legacy.Tags = map[string]string{"spawn:managed": "true"}
	for _, c := range []struct {
		what string
		r    footprint.Resource
		f    Facts
		want string
	}{
		{"deletable, with a why", tagged, Facts{Litter: "its stack x no longer exists"}, "its stack x no longer exists"},
		{"refused, with a why", legacy, Facts{InUse: "on 1 network interface(s)"}, "on 1 network interface(s)"},
		{"refused, a why with parentheses", legacy, Facts{Residue: "a deployed spore.host stack (UPDATE_COMPLETE)"}, "a deployed spore.host stack (UPDATE_COMPLETE)"},
		{"refused, no why", legacy, Facts{}, ""},
		{"deletable, no why", tagged, Facts{}, ""},
	} {
		r := finished(c.r, c.f)
		if got := ClassReason(r); got != c.want {
			t.Errorf("%s: ClassReason(%q) = %q, want %q", c.what, r.Reason, got, c.want)
		}
	}
}

// The self-hosted reaper's artifact bucket is residue, not user data, but
// only under `spawn reaper deploy`'s default name for its own account and
// region (spawn#1811): one named with --bucket, or with another account's
// or region's default, keeps the user-data class the scan gives any bucket.
func TestReaperArtifactBucketIsResidueOnlyByItsDefaultName(t *testing.T) {
	bucket := func(name, region string) footprint.Resource {
		return footprint.Resource{ARN: "arn:aws:s3:::" + name, Type: TypeBucket, Region: region, Name: name,
			Tags: map[string]string{"spawn:managed": "true"}}
	}
	mayHold := Facts{UserData: "may hold the user's data"}
	for _, c := range []struct {
		what string
		r    footprint.Resource
		want footprint.Class
	}{
		{"the default name", bucket("spawn-reaper-artifacts-"+account+"-us-west-2", "us-west-2"), footprint.ClassResidue},
		{"a --bucket name", bucket("my-reaper-code", "us-west-2"), footprint.ClassUserData},
		{"the default name with a suffix", bucket("spawn-reaper-artifacts-"+account+"-us-west-2-old", "us-west-2"), footprint.ClassUserData},
		{"another region's default name", bucket("spawn-reaper-artifacts-"+account+"-us-east-1", "us-west-2"), footprint.ClassUserData},
		{"another account's default name", bucket("spawn-reaper-artifacts-210987654321-us-west-2", "us-west-2"), footprint.ClassUserData},
		{"its region unknown", bucket("spawn-reaper-artifacts-"+account+"-us-west-2", RegionGlobal), footprint.ClassUserData},
	} {
		r := finished(c.r, mayHold)
		if r.Class != c.want {
			t.Errorf("%s: class %s (%s), want %s", c.what, r.Class, r.Reason, c.want)
		}
		if r.Deletable {
			t.Errorf("%s: deletable; no pattern names the reaper's bucket", c.what)
		}
	}
	if got, want := ReaperArtifactBucketName(account, "eu-west-1"), "spawn-reaper-artifacts-"+account+"-eu-west-1"; got != want {
		t.Errorf("ReaperArtifactBucketName = %q, want %q", got, want)
	}
	// Permanent still wins: a service-tagged or infra-account default bucket.
	svc := bucket("spawn-reaper-artifacts-"+account+"-us-west-2", "us-west-2")
	svc.Tags[tags.Role] = tags.RoleService
	if r := finished(svc, mayHold); r.Class != footprint.ClassPermanent {
		t.Errorf("a service-tagged default bucket: %s, want permanent", r.Class)
	}
	infra := bucket("spawn-reaper-artifacts-"+InfraAccountID+"-us-west-2", "us-west-2")
	if r := finished(infra, Facts{Account: InfraAccountID, UserData: "x"}); r.Class != footprint.ClassPermanent {
		t.Errorf("the infra account's default bucket: %s, want permanent", r.Class)
	}
}
