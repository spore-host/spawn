package cmd

import (
	"bytes"
	"context"
	"strings"
	"testing"

	"github.com/spf13/cobra"

	"github.com/spore-host/spawn/pkg/aws"
	"github.com/spore-host/spawn/pkg/reaperdeploy"
)

// selfHostedReaperRows are what discovery returns for the self-hosted
// reaper `spawn reaper deploy` made: its function, both EventBridge rules,
// its log group, its role, the teardown invoke role, its artifact bucket and
// the self-removal's schedule group, each with the deploy's tags
// (spore-host:managed-by=spawn, spore-host:component=ttl-reaper,
// spawn:managed=true).
func selfHostedReaperRows() []aws.ManagedResource {
	tags := reaperdeploy.Tags("0.188.0")
	const region = "us-west-2"
	return []aws.ManagedResource{
		{Service: "lambda", ResourceType: "function", ID: reaperdeploy.FunctionName, Region: region, Tags: tags},
		{Service: "events", ResourceType: "rule", ID: reaperdeploy.RuleName, Region: region, Tags: tags},
		{Service: "events", ResourceType: "rule", ID: reaperdeploy.InstanceEventRuleName, Region: region, Tags: tags},
		{Service: "logs", ResourceType: "log-group", ID: reaperdeploy.LogGroupName(), Region: region, Tags: tags},
		{Service: "iam", ResourceType: "role", ID: reaperdeploy.RoleName, Region: region, Tags: tags},
		{Service: "iam", ResourceType: "role", ID: reaperdeploy.TeardownInvokeRoleName, Region: region, Tags: tags},
		{Service: "s3", ResourceType: "bucket", ID: reaperdeploy.DefaultBucketName("123456789012", region), Region: region, Tags: tags},
		{Service: "scheduler", ResourceType: "schedule-group", ID: reaperdeploy.TeardownScheduleGroup, Region: region, Tags: tags},
	}
}

// portalOnboardRow is the spore-portal-onboard role as discovery would
// return it, with the tags `spawn onboard` writes (portalOnboardSporeTags).
// The tagging API does not return IAM roles today; this is what cleanup must
// do if it ever does.
func portalOnboardRow() aws.ManagedResource {
	tags := portalOnboardSporeTags()
	tags["Purpose"] = "spore-portal-onboard"
	return aws.ManagedResource{Service: "iam", ResourceType: "role", ID: aws.PortalOnboardRoleName, Region: "us-east-1", Tags: tags}
}

// unremovableRows are spawn's resources of kinds RemoveResource has no
// remover for, as a dry run in a live account listed them (spawn#1821): the
// spored managed policy, a Lambda function, an EventBridge rule, an AMI and
// a snapshot.
func unremovableRows() []aws.ManagedResource {
	return []aws.ManagedResource{
		{Service: "iam", ResourceType: "policy", ID: "spore-host/spored-policy-v4", Region: "us-east-1", Tags: spawnOwn},
		{Service: "lambda", ResourceType: "function", ID: "spawn-x-function", Region: "us-east-1", Tags: spawnOwn},
		{Service: "events", ResourceType: "rule", ID: "spawn-x-rule", Region: "us-east-1", Tags: spawnOwn},
		{Service: "ec2", ResourceType: "image", ID: "ami-0123456789abcdef0", Region: "us-east-1", Tags: spawnOwn},
		{Service: "ec2", ResourceType: "snapshot", ID: "snap-0123456789abcdef0", Region: "us-east-1", Tags: spawnOwn},
	}
}

// notYetReasonOf is the line runCleanupManaged prints for the notYet row id.
func notYetReasonOf(t *testing.T, out, id string) string {
	t.Helper()
	for _, line := range strings.Split(out, "\n") {
		if strings.HasPrefix(strings.TrimSpace(line), id+" (") {
			return line
		}
	}
	t.Errorf("no reason printed for %s:\n%s", id, out)
	return ""
}

// The self-hosted reaper's resources are spawn's, and `spawn reaper
// teardown` removes them, all and in order; cleanup reports each and offers
// none (spawn#1821). Before, the role and the log group were removable (the
// log group came back untagged under the running reaper), and the function
// and rules were offered and then failed.
func TestSplitCleanupResources_TheSelfHostedReaperIsReportedNotRemovable(t *testing.T) {
	for _, r := range selfHostedReaperRows() {
		running, addresses, alreadyGone, notYet, removable := splitCleanupResources([]aws.ManagedResource{r})
		if len(notYet) != 1 || len(removable)+len(running)+len(addresses)+len(alreadyGone) != 0 {
			t.Errorf("%s %s %s: removable %v, notYet %v; want it reported, not removable",
				r.Service, r.ResourceType, r.ID, idsOf(removable), idsOf(notYet))
		}
	}
}

// The spore-portal-onboard role is spawn's, and only `spawn setup-account
// --remove --offboard` removes it: it is the portal's access to the account.
// Cleanup reports it and never offers it (spawn#1821); as a spawn IAM role it
// would otherwise be removable.
func TestSplitCleanupResources_ThePortalOnboardRoleIsReportedNotRemovable(t *testing.T) {
	r := portalOnboardRow()
	if !aws.OwnedBySpawn(r) {
		t.Fatalf("the onboard role's tags %v are not spawn's; the test is not testing cleanup's rule", r.Tags)
	}
	running, addresses, alreadyGone, notYet, removable := splitCleanupResources([]aws.ManagedResource{r})
	if len(notYet) != 1 || len(removable)+len(running)+len(addresses)+len(alreadyGone) != 0 {
		t.Errorf("removable %v, notYet %v; want the onboard role reported, not removable", idsOf(removable), idsOf(notYet))
	}
}

// A resource of a kind RemoveResource cannot remove is reported with why,
// never counted as removable (spawn#1821): offering it was a promise ending
// in "don't know how to remove".
func TestSplitCleanupResources_WhatCleanupCannotRemoveIsReported(t *testing.T) {
	for _, r := range unremovableRows() {
		_, _, _, notYet, removable := splitCleanupResources([]aws.ManagedResource{r})
		if len(notYet) != 1 || len(removable) != 0 {
			t.Errorf("%s %s %s: removable %v, notYet %v; want it reported, not removable",
				r.Service, r.ResourceType, r.ID, idsOf(removable), idsOf(notYet))
		}
	}
}

// fakeCleanupAPI is cleanupManagedAPI over a fixed discovery, recording what
// cleanup asks it to remove.
type fakeCleanupAPI struct {
	found   []aws.ManagedResource
	removed []string
}

func (f *fakeCleanupAPI) DiscoverManagedResources(context.Context, aws.DiscoverOptions) ([]aws.ManagedResource, int, error) {
	return f.found, 0, nil
}

func (f *fakeCleanupAPI) RemoveResource(_ context.Context, r aws.ManagedResource) error {
	f.removed = append(f.removed, r.ID)
	return nil
}

func runManagedCleanup(t *testing.T, api cleanupManagedAPI, dryRun bool) string {
	t.Helper()
	// The cleanup log goes under $HOME/.spawn; keep it out of the real one.
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv("USERPROFILE", dir)
	savedDry, savedYes := cleanupDryRun, cleanupYes
	t.Cleanup(func() { cleanupDryRun, cleanupYes = savedDry, savedYes })
	cleanupDryRun, cleanupYes = dryRun, true
	var out bytes.Buffer
	c := &cobra.Command{}
	c.SetOut(&out)
	c.SetErr(&out)
	if err := runCleanupManaged(context.Background(), c, api, []string{"us-west-2"}, true); err != nil {
		t.Fatalf("runCleanupManaged: %v\n%s", err, out.String())
	}
	return out.String()
}

// The dry run's count, and what a confirmed cleanup removes, are only what
// cleanup can and may remove: of the reaper's resources, the onboard role,
// the kinds cleanup has no remover for and one security group, only the
// group (spawn#1821). Each of the others is reported with why: the reaper's
// naming `spawn reaper teardown`, the onboard role's `spawn setup-account
// --remove --offboard`, the rest the kind cleanup does not remove.
func TestCleanupCountsAndRemovesOnlyWhatItCanRemove(t *testing.T) {
	sg := aws.ManagedResource{Service: "ec2", ResourceType: "security-group", ID: "sg-own", Region: "us-west-2", Tags: spawnOwn}
	found := append(append([]aws.ManagedResource{sg, portalOnboardRow()}, selfHostedReaperRows()...), unremovableRows()...)

	out := runManagedCleanup(t, &fakeCleanupAPI{found: found}, true)
	if !strings.Contains(out, "Dry run: 1 resource(s) would be removed") {
		t.Errorf("dry run did not count only the security group:\n%s", out)
	}
	for _, r := range selfHostedReaperRows() {
		if reason := notYetReasonOf(t, out, r.ID); !strings.Contains(reason, "'spawn reaper teardown' removes it") {
			t.Errorf("%s %s: reason %q, want it to name 'spawn reaper teardown'", r.Service, r.ID, reason)
		}
	}
	if reason := notYetReasonOf(t, out, aws.PortalOnboardRoleName); !strings.Contains(reason, "'spawn setup-account --remove --offboard' removes it") {
		t.Errorf("onboard role: reason %q, want it to name 'spawn setup-account --remove --offboard'", reason)
	}
	for _, r := range unremovableRows() {
		want := "cleanup does not remove " + r.Service + " " + r.ResourceType
		if reason := notYetReasonOf(t, out, r.ID); !strings.Contains(reason, want) {
			t.Errorf("%s %s: reason %q, want %q", r.Service, r.ID, reason, want)
		}
	}

	api := &fakeCleanupAPI{found: found}
	out = runManagedCleanup(t, api, false)
	if strings.Join(api.removed, ",") != "sg-own" || !strings.Contains(out, "Removed 1 resource(s)") {
		t.Errorf("removed %v, want only [sg-own]:\n%s", api.removed, out)
	}
}
