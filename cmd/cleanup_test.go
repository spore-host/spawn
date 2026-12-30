package cmd

import (
	"strings"
	"testing"

	"github.com/spore-host/spawn/pkg/aws"
)

// TestSplitCleanupResources_AlreadyGoneIsNotRemovable is the spawn#516
// regression test for cleanup's second compounding defect: a resource whose
// State the discovery/enrichment pipeline has already resolved to "deleted"
// (Resource Groups Tagging API tag-mapping residue for something that no
// longer exists) must land in its own bucket, not in removable. Before the
// fix, removable's switch had no case for State at all — only
// IsRunningInstance() and ResourceType == "address" were consulted, so a
// "deleted" instance or volume fell through to the default case and was
// counted as removable, contradicting its own displayed State.
func TestSplitCleanupResources_AlreadyGoneIsNotRemovable(t *testing.T) {
	found := []aws.ManagedResource{
		{ResourceType: "instance", ID: "i-live", State: "stopped", Tags: spawnOwn},
		{ResourceType: "instance", ID: "i-gone", State: "deleted", Tags: spawnOwn},
		{ResourceType: "volume", ID: "vol-gone", State: "deleted", Tags: spawnOwn},
		{ResourceType: "instance", ID: "i-running", State: "running", Tags: spawnOwn},
		{ResourceType: "address", ID: "eipalloc-x", State: "unassociated"},
	}

	running, addresses, alreadyGone, _, removable := splitCleanupResources(found)

	if len(running) != 1 || running[0].ID != "i-running" {
		t.Errorf("running = %v, want [i-running]", idsOf(running))
	}
	if len(addresses) != 1 || addresses[0].ID != "eipalloc-x" {
		t.Errorf("addresses = %v, want [eipalloc-x]", idsOf(addresses))
	}
	if len(alreadyGone) != 2 {
		t.Errorf("alreadyGone = %v, want [i-gone, vol-gone]", idsOf(alreadyGone))
	}
	for _, r := range alreadyGone {
		if r.ID != "i-gone" && r.ID != "vol-gone" {
			t.Errorf("unexpected resource in alreadyGone: %s", r.ID)
		}
	}
	if len(removable) != 1 || removable[0].ID != "i-live" {
		t.Errorf("removable = %v, want [i-live] (deleted resources must NOT be removable)", idsOf(removable))
	}
}

// TestSplitCleanupResources_NoStateIsStillRemovable confirms the fix doesn't
// over-correct: a resource with no resolved State yet (State == "", meaning
// unknown/unresolved rather than confirmed-gone) still goes to removable —
// only an explicit "deleted" is excluded.
func TestSplitCleanupResources_NoStateIsStillRemovable(t *testing.T) {
	found := []aws.ManagedResource{
		{ResourceType: "security-group", ID: "sg-x", State: "", Tags: spawnOwn},
	}
	_, _, alreadyGone, _, removable := splitCleanupResources(found)
	if len(alreadyGone) != 0 {
		t.Errorf("alreadyGone = %v, want empty for a resource with no State opinion", idsOf(alreadyGone))
	}
	if len(removable) != 1 {
		t.Errorf("removable = %v, want [sg-x]", idsOf(removable))
	}
}

// spawnOwn is the tags of a resource spawn made since v0.168.0: both of its
// tags. Only spore-host:managed-by=spawn makes it spawn's (spawn#1658).
var spawnOwn = map[string]string{"spawn:managed": "true", "spore-host:managed-by": "spawn"}

func idsOf(rs []aws.ManagedResource) []string {
	ids := make([]string, len(rs))
	for i, r := range rs {
		ids[i] = r.ID
	}
	return ids
}

// TestSplitCleanupResources_InUsePlacementGroupIsSkippedNotBlocking is the
// spawn#685 cleanup gate, and it guards against two opposite mistakes.
//
// EC2 refuses to delete a placement group that still has members, so offering
// one up is a wait that ends in a failure — it must not be `removable`. But it
// must also not land in `running`, because that bucket ABORTS the whole cleanup:
// a group whose only members are STOPPED instances would then block cleanup from
// terminating those very instances, and the group would never become deletable.
// Deadlock in one direction, pointless failure in the other.
func TestSplitCleanupResources_InUsePlacementGroupIsSkippedNotBlocking(t *testing.T) {
	found := []aws.ManagedResource{
		{ResourceType: "placement-group", ID: "spawn-mpi-x-us-east-1a", State: "empty", Tags: spawnOwn},
		{ResourceType: "placement-group", ID: "spawn-mpi-x-us-east-1b", State: "in-use", Tags: spawnOwn},
		{ResourceType: "instance", ID: "i-stopped", State: "stopped", Tags: spawnOwn},
	}

	running, _, _, notYet, removable := splitCleanupResources(found)

	if len(running) != 0 {
		t.Errorf("running = %v, want empty — an in-use placement group must not abort "+
			"cleanup, or a group holding only stopped instances deadlocks against the "+
			"terminate that would free it", idsOf(running))
	}
	if len(notYet) != 1 || notYet[0].ID != "spawn-mpi-x-us-east-1b" {
		t.Errorf("notYet = %v, want [spawn-mpi-x-us-east-1b]", idsOf(notYet))
	}
	// The empty group AND the stopped instance are both removable.
	if len(removable) != 2 {
		t.Errorf("removable = %v, want the empty group and the stopped instance", idsOf(removable))
	}
	for _, r := range removable {
		if r.ResourceType == "placement-group" && r.State == "in-use" {
			t.Error("an in-use placement group reached removable; the delete would wait out " +
				"its budget and then fail")
		}
	}
}

// An Elastic IP spawn allocated for a multi-interface EFA launch (#661) is
// spawn's to release once orphaned — unassociated with its instance terminated
// or gone (#1232); every other Elastic IP — including one merely tagged
// spawn:managed, and spawn's own while still attached — stays the user's to
// release (#262). Spawn's own, unassociated, with its instance still there (a
// launch between allocate and associate) or not looked up, is held back. A
// launch address an older spawn tagged spawn:managed alone, or another tool's
// launch's, is held back too (spawn#1658).
func TestSplitCleanupResources_SpawnAllocatedElasticIP(t *testing.T) {
	ours := map[string]string{"spawn:managed": "true", "spore-host:managed-by": "spawn", aws.ElasticIPInstanceTagKey: "i-gone"}
	found := []aws.ManagedResource{
		{ResourceType: "address", ID: "eipalloc-ours", State: "unassociated", Tags: ours, LaunchInstanceState: aws.LaunchInstanceGone},
		{ResourceType: "address", ID: "eipalloc-ours-terminated", State: "unassociated", Tags: ours, LaunchInstanceState: "terminated"},
		{ResourceType: "address", ID: "eipalloc-ours-live", State: "unassociated", Tags: ours, LaunchInstanceState: "running"},
		{ResourceType: "address", ID: "eipalloc-ours-unchecked", State: "unassociated", Tags: ours},
		{ResourceType: "address", ID: "eipalloc-ours-attached", State: "assoc:stopped", Tags: ours},
		{ResourceType: "address", ID: "eipalloc-user", State: "unassociated", Tags: map[string]string{"spawn:managed": "true"}},
		{ResourceType: "address", ID: "eipalloc-untagged", State: "unassociated"},
		{ResourceType: "address", ID: "eipalloc-legacy", State: "unassociated", LaunchInstanceState: aws.LaunchInstanceGone,
			Tags: map[string]string{"spawn:managed": "true", aws.ElasticIPInstanceTagKey: "i-gone"}},
		{ResourceType: "address", ID: "eipalloc-calque", State: "unassociated", LaunchInstanceState: aws.LaunchInstanceGone,
			Tags: map[string]string{"spawn:managed": "true", "spore-host:managed-by": "calque", aws.ElasticIPInstanceTagKey: "i-gone"}},
	}
	_, addresses, _, notYet, removable := splitCleanupResources(found)
	if got := strings.Join(idsOf(removable), ","); got != "eipalloc-ours,eipalloc-ours-terminated" {
		t.Errorf("removable = %v, want only the two whose instance is gone", idsOf(removable))
	}
	if got := strings.Join(idsOf(notYet), ","); got != "eipalloc-ours-live,eipalloc-ours-unchecked,eipalloc-legacy,eipalloc-calque" {
		t.Errorf("notYet = %v, want spawn's unassociated addresses whose instance is not known gone, then the two not spawn's", idsOf(notYet))
	}
	if len(addresses) != 3 {
		t.Errorf("addresses (reported, never released) = %v, want the other three", idsOf(addresses))
	}
}

// spawn#1658: cleanup removes only what is tagged spore-host:managed-by=spawn.
// What discovery found by the legacy spawn:managed tag alone, and another
// tool's, is reported with why and never removed; a running instance of any
// of them still stops the cleanup, since it may use the shared
// infrastructure.
func TestSplitCleanupResources_OnlyManagedBySpawnIsRemovable(t *testing.T) {
	legacy := map[string]string{"spawn:managed": "true", "spawn:created-by": "spawn"}
	calque := map[string]string{"spawn:managed": "true", "spore-host:managed-by": "calque"}
	found := []aws.ManagedResource{
		{ResourceType: "security-group", ID: "sg-own", Tags: spawnOwn},
		{ResourceType: "security-group", ID: "sg-legacy", Tags: legacy},
		{ResourceType: "key-pair", ID: "key-legacy", Tags: legacy},
		{ResourceType: "volume", ID: "vol-legacy", State: "available", Tags: legacy},
		{ResourceType: "instance", ID: "i-legacy", State: "stopped", Tags: legacy},
		{ResourceType: "instance", ID: "i-calque-stopped", State: "stopped", Tags: calque},
		{ResourceType: "instance", ID: "i-calque-running", State: "running", Tags: calque},
		{Service: "logs", ResourceType: "log-group", ID: "log-group:spawn-x", Tags: map[string]string{}},
	}
	running, _, _, notYet, removable := splitCleanupResources(found)
	if got := strings.Join(idsOf(removable), ","); got != "sg-own" {
		t.Errorf("removable = %v, want only spawn's [sg-own]", idsOf(removable))
	}
	if got := strings.Join(idsOf(running), ","); got != "i-calque-running" {
		t.Errorf("running = %v, want [i-calque-running]: another tool's running instance still stops cleanup", idsOf(running))
	}
	want := map[string]string{
		"sg-legacy":         "not tagged spore-host:managed-by=spawn, so not spawn's",
		"key-legacy":        "'spawn footprint --adopt' tags it",
		"vol-legacy":        "not tagged spore-host:managed-by=spawn",
		"i-legacy":          "'spawn terminate i-legacy' ends it",
		"i-calque-stopped":  "calque's (tagged spore-host:managed-by=calque), not spawn's",
		"log-group:spawn-x": "not tagged spore-host:managed-by=spawn",
	}
	if len(notYet) != len(want) {
		t.Errorf("notYet = %v, want %d", idsOf(notYet), len(want))
	}
	for _, r := range notYet {
		reason := notSpawnsNotYetReason(r)
		if isOtherTools(r) {
			reason = otherToolNotYetReason(r)
		}
		if w, ok := want[r.ID]; !ok || !strings.Contains(reason, w) {
			t.Errorf("%s: reason %q, want it to contain %q", r.ID, reason, w)
		}
	}

	// spawn orphans counts the legacy ones, and only them, as found but not judged.
	n := 0
	for _, r := range found {
		if legacyTagOnly(r) {
			n++
		}
	}
	if n != 5 {
		t.Errorf("legacyTagOnly counted %d, want 5 (sg, key pair, volume, instance, log group)", n)
	}
}
