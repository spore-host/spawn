package aws

import (
	"context"
	"errors"
	"slices"
	"sort"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	ec2types "github.com/aws/aws-sdk-go-v2/service/ec2/types"
	libtags "github.com/spore-host/libs/tags"
)

// fakeOrphanEC2 answers DescribeAddresses from addrs and DescribeInstances from
// states (an ID absent from states is one EC2 no longer knows), counting calls.
type fakeOrphanEC2 struct {
	addrs             []ec2types.Address
	states            map[string]ec2types.InstanceStateName
	addrErr, instErr  error
	addrCalls, dCalls int
	askedIDs          []string
	addrFilters       []ec2types.Filter
}

// DescribeAddresses answers as EC2 does: an address is returned when it
// matches every tag:<key> filter of the call.
func (f *fakeOrphanEC2) DescribeAddresses(_ context.Context, in *ec2.DescribeAddressesInput, _ ...func(*ec2.Options)) (*ec2.DescribeAddressesOutput, error) {
	f.addrCalls++
	f.addrFilters = append(f.addrFilters, in.Filters...)
	if f.addrErr != nil {
		return nil, f.addrErr
	}
	var out []ec2types.Address
	for _, a := range f.addrs {
		if addressMatches(a, in.Filters) {
			out = append(out, a)
		}
	}
	return &ec2.DescribeAddressesOutput{Addresses: out}, nil
}

func addressMatches(a ec2types.Address, filters []ec2types.Filter) bool {
	for _, f := range filters {
		key, ok := strings.CutPrefix(aws.ToString(f.Name), "tag:")
		if !ok {
			continue
		}
		hit := false
		for _, t := range a.Tags {
			if aws.ToString(t.Key) == key && slices.Contains(f.Values, aws.ToString(t.Value)) {
				hit = true
			}
		}
		if !hit {
			return false
		}
	}
	return true
}

func (f *fakeOrphanEC2) DescribeInstances(_ context.Context, in *ec2.DescribeInstancesInput, _ ...func(*ec2.Options)) (*ec2.DescribeInstancesOutput, error) {
	f.dCalls++
	if f.instErr != nil {
		return nil, f.instErr
	}
	var insts []ec2types.Instance
	for _, flt := range in.Filters {
		if aws.ToString(flt.Name) != "instance-id" {
			continue
		}
		for _, id := range flt.Values {
			f.askedIDs = append(f.askedIDs, id)
			if st, ok := f.states[id]; ok {
				insts = append(insts, ec2types.Instance{InstanceId: aws.String(id), State: &ec2types.InstanceState{Name: st}})
			}
		}
	}
	return &ec2.DescribeInstancesOutput{Reservations: []ec2types.Reservation{{Instances: insts}}}, nil
}

func launchEIP(alloc, instanceID string) ec2types.Address {
	return ec2types.Address{
		AllocationId: aws.String(alloc),
		PublicIp:     aws.String("198.51.100.1"),
		Tags: []ec2types.Tag{
			{Key: aws.String("spawn:managed"), Value: aws.String("true")},
			{Key: aws.String(libtags.ManagedBy), Value: aws.String("spawn")},
			{Key: aws.String(ElasticIPInstanceTagKey), Value: aws.String(instanceID)},
			{Key: aws.String("spawn:purpose"), Value: aws.String("efa-public-ip")},
		},
	}
}

// legacyLaunchEIP is a launch address as a spawn before v0.168.0 tagged
// it: spawn:managed=true, no spore-host:managed-by.
func legacyLaunchEIP(alloc, instanceID string) ec2types.Address {
	a := launchEIP(alloc, instanceID)
	a.Tags = slices.DeleteFunc(a.Tags, func(t ec2types.Tag) bool { return aws.ToString(t.Key) == libtags.ManagedBy })
	return a
}

// otherToolsLaunchEIP is a launch address of another tool's launch through
// spawn's library, which copies the instance's spore-host:managed-by.
func otherToolsLaunchEIP(alloc, instanceID, tool string) ec2types.Address {
	a := legacyLaunchEIP(alloc, instanceID)
	a.Tags = append(a.Tags, ec2types.Tag{Key: aws.String(libtags.ManagedBy), Value: aws.String(tool)})
	return a
}

func allocIDs(rs []ManagedResource) []string {
	var ids []string
	for _, r := range rs {
		ids = append(ids, r.ID)
	}
	sort.Strings(ids)
	return ids
}

// #1232: an orphaned launch Elastic IP is spawn-tagged, attached to nothing,
// and its instance is terminated or gone. Every other address — attached, the
// user's, or one whose instance still exists in any non-terminated state — is
// not, because releasing it would take an address someone still holds.
func TestFindOrphanedSpawnAddresses(t *testing.T) {
	associated := launchEIP("eipalloc-associated", "i-gone2")
	associated.AssociationId = aws.String("eipassoc-1")
	associated.InstanceId = aws.String("i-gone2")
	eniOnly := launchEIP("eipalloc-eni", "i-gone3")
	eniOnly.NetworkInterfaceId = aws.String("eni-1")
	userOwned := ec2types.Address{
		AllocationId: aws.String("eipalloc-user"),
		Tags: []ec2types.Tag{{Key: aws.String("spawn:managed"), Value: aws.String("true")},
			{Key: aws.String(libtags.ManagedBy), Value: aws.String("spawn")}},
	}

	f := &fakeOrphanEC2{
		addrs: []ec2types.Address{
			launchEIP("eipalloc-gone", "i-gone"),
			launchEIP("eipalloc-terminated", "i-term"),
			launchEIP("eipalloc-running", "i-run"),
			launchEIP("eipalloc-stopped", "i-stop"),
			launchEIP("eipalloc-pending", "i-pend"),
			launchEIP("eipalloc-shutting", "i-shut"),
			associated, eniOnly, userOwned,
			// spawn#1658: neither is spawn's, whatever its instance's state.
			legacyLaunchEIP("eipalloc-legacy", "i-gone"),
			otherToolsLaunchEIP("eipalloc-calque", "i-gone", "calque"),
		},
		states: map[string]ec2types.InstanceStateName{
			"i-term": ec2types.InstanceStateNameTerminated,
			"i-run":  ec2types.InstanceStateNameRunning,
			"i-stop": ec2types.InstanceStateNameStopped,
			"i-pend": ec2types.InstanceStateNamePending,
			"i-shut": ec2types.InstanceStateNameShuttingDown,
		},
	}
	got, err := findOrphanedSpawnAddresses(context.Background(), f, "us-west-2")
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"eipalloc-gone", "eipalloc-terminated"}; !equalStrings(allocIDs(got), want) {
		t.Errorf("orphans = %v, want %v", allocIDs(got), want)
	}
	for _, r := range got {
		if r.Region != "us-west-2" || !IsOrphanedSpawnAddress(r) {
			t.Errorf("%s: region %q, IsOrphanedSpawnAddress %v", r.ID, r.Region, IsOrphanedSpawnAddress(r))
		}
	}
	// No per-address calls: one DescribeAddresses, one DescribeInstances for
	// every candidate together.
	if f.addrCalls != 1 || f.dCalls != 1 {
		t.Errorf("DescribeAddresses x%d, DescribeInstances x%d; want 1 and 1", f.addrCalls, f.dCalls)
	}
	if len(f.askedIDs) != 6 {
		t.Errorf("asked about %v; want the six unassociated launch addresses' instances only", f.askedIDs)
	}
	if vals, ok := filterValues(f.addrFilters, "tag:"+libtags.ManagedBy); !ok || len(vals) != 1 || vals[0] != "spawn" {
		t.Errorf("DescribeAddresses filters = %v; want %s=[spawn], spawn's own", f.addrFilters, libtags.ManagedBy)
	}
}

// spawn#1658: a launch address is spawn's to release only when it is tagged
// spore-host:managed-by=spawn. One an older spawn tagged spawn:managed alone,
// or another tool's launch's, is listed by discovery (IsLaunchAddress) and
// never released by cleanup, whatever its instance's state.
func TestLaunchAddressOwnership(t *testing.T) {
	gone := func(tags map[string]string) ManagedResource {
		return ManagedResource{ResourceType: "address", ID: "eipalloc-1", State: "unassociated",
			LaunchInstanceState: LaunchInstanceGone, Tags: tags}
	}
	for _, tc := range []struct {
		name               string
		tags               map[string]string
		launch, spawns, rm bool
	}{
		{"spawn's", map[string]string{"spawn:managed": "true", libtags.ManagedBy: "spawn", ElasticIPInstanceTagKey: "i-1"}, true, true, true},
		{"spawn's, new tag only", map[string]string{libtags.ManagedBy: "spawn", ElasticIPInstanceTagKey: "i-1"}, true, true, true},
		{"an older spawn's", map[string]string{"spawn:managed": "true", ElasticIPInstanceTagKey: "i-1"}, true, false, false},
		{"calque's launch's", map[string]string{"spawn:managed": "true", libtags.ManagedBy: "calque", ElasticIPInstanceTagKey: "i-1"}, true, false, false},
		{"no instance tag", map[string]string{"spawn:managed": "true", libtags.ManagedBy: "spawn"}, false, false, false},
		{"the user's", map[string]string{"team": "vision", ElasticIPInstanceTagKey: "i-1"}, false, false, false},
	} {
		r := gone(tc.tags)
		if got := IsLaunchAddress(r); got != tc.launch {
			t.Errorf("%s: IsLaunchAddress = %v, want %v", tc.name, got, tc.launch)
		}
		if got := IsSpawnAllocatedAddress(r); got != tc.spawns {
			t.Errorf("%s: IsSpawnAllocatedAddress = %v, want %v", tc.name, got, tc.spawns)
		}
		if got := IsOrphanedSpawnAddress(r); got != tc.rm {
			t.Errorf("%s: IsOrphanedSpawnAddress = %v, want %v", tc.name, got, tc.rm)
		}
	}
}

// With no unassociated launch address there is nothing to look up, so the
// warning costs list/status exactly one DescribeAddresses per region.
func TestFindOrphanedSpawnAddresses_NoCandidatesNoInstanceLookup(t *testing.T) {
	a := launchEIP("eipalloc-associated", "i-x")
	a.AssociationId = aws.String("eipassoc-1")
	a.InstanceId = aws.String("i-x")
	f := &fakeOrphanEC2{addrs: []ec2types.Address{a}}
	got, err := findOrphanedSpawnAddresses(context.Background(), f, "us-east-1")
	if err != nil || len(got) != 0 {
		t.Fatalf("got %v, %v; want none", allocIDs(got), err)
	}
	if f.dCalls != 0 {
		t.Errorf("DescribeInstances called %d time(s) with no candidate", f.dCalls)
	}
}

// A failed instance lookup must not turn every candidate into an orphan: the
// definition fails closed, so cleanup can never release on a guess.
func TestFindOrphanedSpawnAddresses_InstanceLookupErrorFailsClosed(t *testing.T) {
	f := &fakeOrphanEC2{addrs: []ec2types.Address{launchEIP("eipalloc-a", "i-a")}, instErr: errors.New("throttled")}
	got, err := findOrphanedSpawnAddresses(context.Background(), f, "us-east-1")
	if err == nil || len(got) != 0 {
		t.Fatalf("got %v, %v; want an error and no orphans", allocIDs(got), err)
	}
	unresolved := ManagedResource{ResourceType: "address", State: "unassociated",
		Tags: map[string]string{"spawn:managed": "true", libtags.ManagedBy: "spawn", ElasticIPInstanceTagKey: "i-a"}}
	if IsOrphanedSpawnAddress(unresolved) {
		t.Error("an address whose instance was never looked up counts as orphaned")
	}
}

func equalStrings(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}
