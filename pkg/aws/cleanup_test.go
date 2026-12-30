package aws

import (
	"context"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/service/ec2"
	ec2types "github.com/aws/aws-sdk-go-v2/service/ec2/types"
	"github.com/aws/smithy-go"
)

// notFoundErr is a smithy APIError with the given code, so isVolumeNotFound /
// isInstanceNotFound (which use errors.As) classify it exactly as the real SDK.
type notFoundErr struct{ code string }

func (e *notFoundErr) Error() string     { return e.code + ": not found" }
func (e *notFoundErr) ErrorCode() string { return e.code }
func (e *notFoundErr) ErrorMessage() string {
	return "not found"
}
func (e *notFoundErr) ErrorFault() smithy.ErrorFault { return smithy.FaultClient }

// fakeVolumeAPI reproduces real EC2's behavior that the substrate emulator does
// NOT: a batched DescribeVolumes fails the WHOLE call with InvalidVolume.NotFound
// if any requested id is absent; a per-id call for an absent id fails likewise.
type fakeVolumeAPI struct {
	states map[string]string // id -> state; absent id == deleted
}

func (f *fakeVolumeAPI) DescribeVolumes(_ context.Context, in *ec2.DescribeVolumesInput, _ ...func(*ec2.Options)) (*ec2.DescribeVolumesOutput, error) {
	for _, id := range in.VolumeIds {
		if _, ok := f.states[id]; !ok {
			return nil, &notFoundErr{code: "InvalidVolume.NotFound"}
		}
	}
	var vols []ec2types.Volume
	for _, id := range in.VolumeIds {
		vols = append(vols, ec2types.Volume{VolumeId: &id, State: ec2types.VolumeState(f.states[id])})
	}
	return &ec2.DescribeVolumesOutput{Volumes: vols}, nil
}

// TestEnrichVolumeStatePerID_DeletedDoesNotBlankSurvivors is the #262 regression:
// one already-deleted volume must not poison the batch and blank every other
// volume's state (which then got mis-reported as an orphan). The per-id fallback
// must give live volumes their real state and mark only the gone one "deleted".
func TestEnrichVolumeStatePerID_DeletedDoesNotBlankSurvivors(t *testing.T) {
	c := &Client{}
	api := &fakeVolumeAPI{states: map[string]string{
		"vol-live1": "in-use",
		"vol-live2": "available",
		// vol-gone is absent -> deleted
	}}
	resources := []ManagedResource{
		{ResourceType: "volume", ID: "vol-live1", Tags: spawnT()},
		{ResourceType: "volume", ID: "vol-gone", Tags: spawnT()},
		{ResourceType: "volume", ID: "vol-live2", Tags: spawnT()},
	}
	idx := map[string]int{"vol-live1": 0, "vol-gone": 1, "vol-live2": 2}

	if err := c.enrichVolumeStatePerID(context.Background(), api, resources, idx); err != nil {
		t.Fatalf("enrichVolumeStatePerID: %v", err)
	}
	if resources[0].State != "in-use" {
		t.Errorf("vol-live1 state = %q, want in-use", resources[0].State)
	}
	if resources[1].State != "deleted" {
		t.Errorf("vol-gone state = %q, want deleted", resources[1].State)
	}
	if resources[2].State != "available" {
		t.Errorf("vol-live2 state = %q, want available", resources[2].State)
	}

	// End-to-end: the deleted volume must NOT be an orphan; the available one must.
	if IsLikelyOrphan(resources[1], false) {
		t.Error("deleted volume must not be reported as orphan (#262)")
	}
	if !IsLikelyOrphan(resources[2], false) {
		t.Error("genuinely available volume should still be an orphan")
	}
}

func TestParseARN(t *testing.T) {
	tests := []struct {
		arn      string
		service  string
		resource string
		id       string
	}{
		{"arn:aws:ec2:us-east-1:123456789012:instance/i-0abc", "ec2", "instance", "i-0abc"},
		{"arn:aws:ec2:us-east-1:123456789012:security-group/sg-0abc", "ec2", "security-group", "sg-0abc"},
		{"arn:aws:ec2:us-east-1:123456789012:key-pair/key-0abc", "ec2", "key-pair", "key-0abc"},
		{"arn:aws:ec2:us-east-1:123456789012:volume/vol-0abc", "ec2", "volume", "vol-0abc"},
		{"arn:aws:iam::123456789012:role/spored-role", "iam", "role", "spored-role"},
		{"arn:aws:iam::123456789012:instance-profile/spored-profile", "iam", "instance-profile", "spored-profile"},
		{"arn:aws:dynamodb:us-east-1:123456789012:table/spore-installs", "dynamodb", "table", "spore-installs"},
		{"arn:aws:logs:us-east-1:123456789012:log-group:spawn-foo:*", "logs", "log-group", "spawn-foo:*"},
		{"arn:aws:s3:::spawn-staging-123456789012-us-east-1", "s3", "bucket", "spawn-staging-123456789012-us-east-1"},
		{"garbage", "", "", ""},
	}
	for _, tt := range tests {
		svc, rt, id := parseARN(tt.arn)
		if svc != tt.service || rt != tt.resource || id != tt.id {
			t.Errorf("parseARN(%q) = (%q,%q,%q), want (%q,%q,%q)", tt.arn, svc, rt, id, tt.service, tt.resource, tt.id)
		}
	}
}

func TestIsRunningInstance(t *testing.T) {
	cases := []struct {
		r    ManagedResource
		want bool
	}{
		{ManagedResource{ResourceType: "instance", State: "running"}, true},
		{ManagedResource{ResourceType: "instance", State: "pending"}, true},
		{ManagedResource{ResourceType: "instance", State: "stopped"}, false},
		{ManagedResource{ResourceType: "instance", State: "terminated"}, false},
		{ManagedResource{ResourceType: "security-group"}, false},
	}
	for _, c := range cases {
		if got := c.r.IsRunningInstance(); got != c.want {
			t.Errorf("IsRunningInstance(%+v) = %v, want %v", c.r, got, c.want)
		}
	}
}

func TestIsLikelyOrphan(t *testing.T) {
	cases := []struct {
		name       string
		r          ManagedResource
		hasRunning bool
		want       bool
	}{
		{"available volume", ManagedResource{ResourceType: "volume", State: "available", Tags: spawnT()}, true, true},
		{"in-use volume", ManagedResource{ResourceType: "volume", State: "in-use", Tags: spawnT()}, true, false},
		// #262: unknown/deleted volume state must NOT be treated as an orphan —
		// that false positive made 'orphans' report already-deleted volumes.
		{"blank-state volume not orphan", ManagedResource{ResourceType: "volume", State: "", Tags: spawnT()}, true, false},
		{"deleted volume not orphan", ManagedResource{ResourceType: "volume", State: "deleted", Tags: spawnT()}, true, false},
		{"SG with running instance", ManagedResource{ResourceType: "security-group", Tags: spawnT()}, true, false},
		{"SG with no instances", ManagedResource{ResourceType: "security-group", Tags: spawnT()}, false, true},
		{"key-pair no instances", ManagedResource{ResourceType: "key-pair", Tags: spawnT()}, false, true},
		{"iam role no instances", ManagedResource{Service: "iam", ResourceType: "role", Tags: spawnT()}, false, true},
		{"iam role with instances", ManagedResource{Service: "iam", ResourceType: "role", Tags: spawnT()}, true, false},
		{"instance never orphan", ManagedResource{ResourceType: "instance", State: "stopped", Tags: spawnT()}, false, false},
		{"table never orphan", ManagedResource{Service: "dynamodb", ResourceType: "table", Tags: spawnT()}, false, false},
		// spawn#1686: tagged to be kept (a `snapshot mount --keep` volume) is never an orphan.
		{"kept available volume not orphan", ManagedResource{ResourceType: "volume", State: "available",
			Tags: spawnT("spore-host:permanent", "true")}, true, false},
		{"permanent=false volume still orphan", ManagedResource{ResourceType: "volume", State: "available",
			Tags: spawnT("spore-host:permanent", "false")}, true, true},
		{"role=service SG not orphan", ManagedResource{ResourceType: "security-group",
			Tags: map[string]string{"spore-host:role": "service"}}, false, false},
		// spawn#1658: only spore-host:managed-by=spawn makes a resource
		// spawn's. Found by the legacy spawn:managed tag alone, or carrying
		// another tool's managed-by, it is no orphan of spawn's.
		{"spawn:managed-only volume not orphan", ManagedResource{ResourceType: "volume", State: "available",
			Tags: map[string]string{"spawn:managed": "true"}}, false, false},
		{"spawn:managed-only SG not orphan", ManagedResource{ResourceType: "security-group",
			Tags: map[string]string{"spawn:managed": "true", "spawn:created-by": "spawn"}}, false, false},
		{"spawn:managed-only key pair not orphan", ManagedResource{ResourceType: "key-pair",
			Tags: map[string]string{"spawn:managed": "true"}}, false, false},
		{"untagged role not orphan", ManagedResource{Service: "iam", ResourceType: "role"}, false, false},
		{"calque's volume not orphan", ManagedResource{ResourceType: "volume", State: "available",
			Tags: map[string]string{"spawn:managed": "true", "spore-host:managed-by": "calque"}}, false, false},
		{"empty managed-by SG not orphan", ManagedResource{ResourceType: "security-group",
			Tags: map[string]string{"spawn:managed": "true", "spore-host:managed-by": ""}}, false, false},
		// An Elastic IP is reported whoever's it is (#262): visibility, never a release.
		{"user's unassociated address still reported", ManagedResource{ResourceType: "address", State: "unassociated"}, false, true},
	}
	for _, c := range cases {
		if got := IsLikelyOrphan(c.r, c.hasRunning); got != c.want {
			t.Errorf("%s: IsLikelyOrphan = %v, want %v", c.name, got, c.want)
		}
	}
}

func ptr[T any](v T) *T { return &v }

// TestClassifyAddresses covers the EIP leak classifier (#262): unassociated and
// stopped-instance EIPs are surfaced; a running-instance EIP and a foreign
// (non-spawn) instance's EIP are not.
func TestClassifyAddresses(t *testing.T) {
	instState := map[string]string{
		"i-stopped": "stopped",
		"i-running": "running",
	}
	addrs := []ec2types.Address{
		{AllocationId: ptr("eipalloc-free"), PublicIp: ptr("1.1.1.1")},                                                            // unassociated
		{AllocationId: ptr("eipalloc-stop"), PublicIp: ptr("2.2.2.2"), InstanceId: ptr("i-stopped"), AssociationId: ptr("a1")},    // stopped spawn instance
		{AllocationId: ptr("eipalloc-run"), PublicIp: ptr("3.3.3.3"), InstanceId: ptr("i-running"), AssociationId: ptr("a2")},     // running spawn instance
		{AllocationId: ptr("eipalloc-foreign"), PublicIp: ptr("4.4.4.4"), InstanceId: ptr("i-notmine"), AssociationId: ptr("a3")}, // not spawn-managed
		{AllocationId: ptr("eipalloc-cfn"), PublicIp: ptr("5.5.5.5")},                                                             // unassociated, but owned by another AWS service
	}
	eipTags := []map[string]string{
		{},
		{},
		{},
		{},
		{"aws:cloudformation:stack-id": "arn:aws:cloudformation:us-east-1:123456789012:stack/foo/abc"},
	}
	got := classifyAddresses(addrs, eipTags, instState, "us-east-1")

	byID := map[string]ManagedResource{}
	for _, r := range got {
		byID[r.ID] = r
	}
	if _, ok := byID["eipalloc-free"]; !ok {
		t.Error("unassociated EIP should be surfaced")
	}
	if r, ok := byID["eipalloc-stop"]; !ok {
		t.Error("EIP on stopped instance should be surfaced")
	} else if r.State != "assoc:stopped" {
		t.Errorf("stopped EIP state = %q, want assoc:stopped", r.State)
	}
	if _, ok := byID["eipalloc-run"]; ok {
		t.Error("EIP on running instance must NOT be surfaced (legit)")
	}
	if _, ok := byID["eipalloc-foreign"]; ok {
		t.Error("EIP on a non-spawn instance must NOT be surfaced")
	}
	if _, ok := byID["eipalloc-cfn"]; ok {
		t.Error("unassociated EIP carrying an aws:-reserved tag must NOT be surfaced (#500 — owned by another AWS service)")
	}
	// Every surfaced address is an orphan worth reporting.
	for _, r := range got {
		if !IsLikelyOrphan(r, true) {
			t.Errorf("address %s should be IsLikelyOrphan", r.ID)
		}
	}
}

// TestRemoveResource_RefusesAddress is the core invariant: spawn allocates no
// EIP, so cleanup must never release one — RemoveResource returns an error for an
// address (defense in depth behind the cmd-layer filter).
func TestRemoveResource_RefusesAddress(t *testing.T) {
	c := &Client{}
	err := c.RemoveResource(context.Background(), ManagedResource{
		ResourceType: "address", ID: "eipalloc-abc", PublicIP: "5.5.5.5", Region: "us-east-1",
	})
	if err == nil {
		t.Fatal("RemoveResource on an address must return an error (spawn never releases EIPs)")
	}
	if !strings.Contains(err.Error(), "release-address") {
		t.Errorf("error should point the user at release-address, got: %v", err)
	}
}

func TestDeletionOrder(t *testing.T) {
	in := []ManagedResource{
		{Service: "dynamodb", ResourceType: "table"},
		{Service: "iam", ResourceType: "role"},
		{ResourceType: "instance"},
		{ResourceType: "security-group"},
		{Service: "iam", ResourceType: "instance-profile"},
		{ResourceType: "key-pair"},
	}
	got := DeletionOrder(in)
	// Instance must come before SG before key-pair before instance-profile
	// before role before table.
	wantOrder := []string{"instance", "security-group", "key-pair", "instance-profile", "role", "table"}
	for i, w := range wantOrder {
		if got[i].ResourceType != w {
			t.Errorf("position %d = %q, want %q (order: %+v)", i, got[i].ResourceType, w, resourceTypes(got))
		}
	}
}

func resourceTypes(rs []ManagedResource) []string {
	out := make([]string, len(rs))
	for i, r := range rs {
		out[i] = r.ResourceType
	}
	return out
}

// fakeInstanceAPI reproduces the TWO distinct absence shapes real EC2's
// DescribeInstances can return, which is exactly the distinction spawn#516
// is about:
//   - a syntactically-valid-but-never-existed id: the WHOLE batch call fails
//     with InvalidInstanceID.NotFound (errorOnIDs)
//   - a real id that has since aged out of the API entirely: the call
//     SUCCEEDS with an empty (or partial) result — no error at all
//     (states simply omits the id)
//
// The substrate emulator does not reproduce the first shape (hence
// fakeVolumeAPI's real-world counterpart above), and no existing fake
// reproduced the second, which is the shape enrichInstanceState mishandled.
type fakeInstanceAPI struct {
	states    map[string]string // id -> state; absent id == aged out (empty result, no error)
	errorOnID string            // if set and present in the request, the WHOLE call 404s instead
}

func (f *fakeInstanceAPI) DescribeInstances(_ context.Context, in *ec2.DescribeInstancesInput, _ ...func(*ec2.Options)) (*ec2.DescribeInstancesOutput, error) {
	if f.errorOnID != "" {
		for _, id := range in.InstanceIds {
			if id == f.errorOnID {
				return nil, &notFoundErr{code: "InvalidInstanceID.NotFound"}
			}
		}
	}
	var reservations []ec2types.Reservation
	for _, id := range in.InstanceIds {
		state, ok := f.states[id]
		if !ok {
			continue // aged out: EC2 just omits it, no error (spawn#516)
		}
		reservations = append(reservations, ec2types.Reservation{
			Instances: []ec2types.Instance{{
				InstanceId: &id,
				State:      &ec2types.InstanceState{Name: ec2types.InstanceStateName(state)},
			}},
		})
	}
	return &ec2.DescribeInstancesOutput{Reservations: reservations}, nil
}

// TestEnrichInstanceState_AgedOutInstanceIsMarkedDeleted is the spawn#516
// regression test: DescribeInstances returning an EMPTY result for an
// aged-out instance id (no error at all — the batch call SUCCEEDS) must
// still result in State == "deleted", not "" (which cleanup's removable
// split then misreads as "not running, therefore fine to delete", when the
// real problem is the id doesn't exist to describe in the first place).
//
// Before the fix, enrichInstanceState only ever set State from a
// reservation it actually saw; an id EC2 silently dropped from the response
// never got any State at all, and the isInstanceNotFound-triggered per-id
// fallback never ran because DescribeInstances didn't return an error here.
func TestEnrichInstanceState_AgedOutInstanceIsMarkedDeleted(t *testing.T) {
	c := &Client{}
	api := &fakeInstanceAPI{states: map[string]string{
		"i-live": "running",
		// i-aged-out is absent from states -> DescribeInstances omits it,
		// with NO error (this is the real-world shape; contrast with
		// i-neverexisted below, which DOES error).
	}}
	resources := []ManagedResource{
		{ResourceType: "instance", ID: "i-live"},
		{ResourceType: "instance", ID: "i-aged-out"},
	}
	ids := []string{"i-live", "i-aged-out"}
	idx := map[string]int{"i-live": 0, "i-aged-out": 1}

	if err := c.enrichInstanceStateWith(context.Background(), api, resources, ids, idx); err != nil {
		t.Fatalf("enrichInstanceStateWith: %v", err)
	}
	if resources[0].State != "running" {
		t.Errorf("i-live state = %q, want running", resources[0].State)
	}
	if resources[1].State != "deleted" {
		t.Errorf("i-aged-out state = %q, want deleted (not empty)", resources[1].State)
	}
}

// TestEnrichInstanceState_BatchNotFoundStillFallsBack confirms the OTHER
// absence shape (a batch 404 from a syntactically-valid-but-never-existed
// id) still routes into the per-id fallback exactly as before — this fix
// must not regress the existing #500-era path.
func TestEnrichInstanceState_BatchNotFoundStillFallsBack(t *testing.T) {
	c := &Client{}
	api := &fakeInstanceAPI{
		states:    map[string]string{"i-live": "stopped"},
		errorOnID: "i-neverexisted",
	}
	resources := []ManagedResource{
		{ResourceType: "instance", ID: "i-live"},
		{ResourceType: "instance", ID: "i-neverexisted"},
	}
	ids := []string{"i-live", "i-neverexisted"}
	idx := map[string]int{"i-live": 0, "i-neverexisted": 1}

	if err := c.enrichInstanceStateWith(context.Background(), api, resources, ids, idx); err != nil {
		t.Fatalf("enrichInstanceStateWith: %v", err)
	}
	if resources[0].State != "stopped" {
		t.Errorf("i-live state = %q, want stopped", resources[0].State)
	}
	if resources[1].State != "deleted" {
		t.Errorf("i-neverexisted state = %q, want deleted", resources[1].State)
	}
}
