package reaperiam

import (
	"slices"
	"strings"
	"testing"

	"github.com/spore-host/libs/lifecycle"

	"github.com/spore-host/spawn/pkg/footprintspawn"
	"github.com/spore-host/spawn/pkg/instancerole"
	"github.com/spore-host/spawn/pkg/pipeline"
	"github.com/spore-host/spawn/pkg/scheduler"
	"github.com/spore-host/spawn/pkg/sweep"
)

// The account-idle sweep's IAM (#1654) names the resources the code uses:
// the lifecycle table libs/lifecycle creates, and the orchestration tables
// pkg/sweep and pkg/pipeline write, in pkg/scheduler.TableRegion.
func TestAccountIdleGrantsNameTheTablesTheCodeUses(t *testing.T) {
	if want := "arn:aws:dynamodb:*:*:table/" + lifecycle.TableName; LifecycleTableARN != want {
		t.Errorf("LifecycleTableARN = %s, but libs/lifecycle's table makes it %s", LifecycleTableARN, want)
	}
	if want := "arn:aws:dynamodb:" + scheduler.TableRegion + ":*:table/" + sweep.DefaultResourceNames().DynamoTableName; SweepsTableARN != want {
		t.Errorf("SweepsTableARN = %s, but pkg/sweep's table makes it %s", SweepsTableARN, want)
	}
	if want := "arn:aws:dynamodb:" + scheduler.TableRegion + ":*:table/" + pipeline.DefaultTableName; PipelinesTableARN != want {
		t.Errorf("PipelinesTableARN = %s, but pkg/pipeline's table makes it %s", PipelinesTableARN, want)
	}
}

// Every DynamoDB write the member role holds is on the lifecycle table: the
// account-idle sweep may write its lease and nothing else in a member
// account. The writes are discovered (any dynamodb: action that is not a
// Describe, List, Get or Scan), not listed.
func TestMemberDynamoDBWritesAreOnlyTheLease(t *testing.T) {
	sources := map[string]map[grant]bool{
		"pkg/reaperiam":                 reaperIAMGrants(t),
		samTemplatePath + " (ScanSelf)": explode(t, samTemplatePath, samScanSelfStatements(t)),
		crossAccountRolePath:            explode(t, crossAccountRolePath, crossAccountRoleStatements(t)),
	}
	writes := 0
	for where, grants := range sources {
		for g := range grants {
			verb, ok := strings.CutPrefix(g.Action, "dynamodb:")
			if !ok {
				continue
			}
			if verb == "ListTables" || verb == "ListTagsOfResource" {
				continue // the footprint's listing of tables and their tags
			}
			if g.Resources != LifecycleTableARN {
				t.Errorf("%s: %s is granted on %s; in a member account the reaper touches only %s", where, g.Action, g.Resources, LifecycleTableARN)
			}
			if verb != "GetItem" && verb != "DescribeTable" {
				writes++
			}
		}
	}
	if writes == 0 {
		t.Fatal("found no lease-table write in any copy: the lease cannot be observed, and this gate checks nothing")
	}
}

// spawn#1664: the reaper's roles can never delete the permissions boundary
// spore-host/spawn-instance-boundary, the one spore.host resource that
// outlives every teardown, nor spore-host/spawn-user-lifecycle beside it.
// The account-idle reap (#1657) deletes spawn's own spored-* managed
// policies, so iam:DeletePolicy is granted, but only on SporedPolicyARN, and
// in every copy beside an explicit Deny of DeletePolicy and
// DeletePolicyVersion on SetupPolicyARN, which covers both. No copy grants
// iam:DeletePolicyVersion, an iam:Delete* or iam:* wildcard, or '*'.
func TestReaperCannotDeleteAPolicy(t *testing.T) {
	const acct = "111122223333"
	setup := []string{
		"arn:aws:iam::" + acct + ":policy/spore-host/" + instancerole.BoundaryPolicyName,
		"arn:aws:iam::" + acct + ":policy/spore-host/" + footprintspawn.UserLifecyclePolicyName,
	}
	spored := "arn:aws:iam::" + acct + ":policy" + instancerole.SporedPolicyPath + "spored-policy-v3"
	if !iamGlobMatches(SporedPolicyARN, spored) {
		t.Fatalf("%s does not match %s: the reap could not delete spawn's policies", SporedPolicyARN, spored)
	}
	for _, p := range setup {
		if iamGlobMatches(SporedPolicyARN, p) {
			t.Errorf("%s matches %s, which the reaper must never delete", SporedPolicyARN, p)
		}
		if !iamGlobMatches(SetupPolicyARN, p) {
			t.Errorf("%s does not cover %s, so the Deny does not protect it", SetupPolicyARN, p)
		}
	}
	sources := map[string]map[grant]bool{
		"pkg/reaperiam":                 reaperIAMGrants(t),
		samTemplatePath + " (ScanSelf)": explode(t, samTemplatePath, samScanSelfStatements(t)),
		crossAccountRolePath:            explode(t, crossAccountRolePath, crossAccountRoleStatements(t)),
	}
	for where, grants := range sources {
		deletes, denied := false, map[string]bool{}
		for g := range grants {
			if g.Effect == "Deny" {
				if g.Resources == SetupPolicyARN && g.Condition == "" {
					denied[g.Action] = true
				}
				continue
			}
			switch {
			case g.Action == "iam:DeletePolicy" && g.Resources == SporedPolicyARN:
				deletes = true
			case g.Action == "iam:DeletePolicy", g.Action == "iam:DeletePolicyVersion",
				g.Action == "*", strings.HasPrefix(g.Action, "iam:*"), strings.HasPrefix(g.Action, "iam:Delete*"):
				t.Errorf("%s grants %s on %s: only iam:DeletePolicy on %s, and never the spawn-instance boundary (#1664)", where, g.Action, g.Resources, SporedPolicyARN)
			}
		}
		if deletes && (!denied["iam:DeletePolicy"] || !denied["iam:DeletePolicyVersion"]) {
			t.Errorf("%s grants iam:DeletePolicy without an unconditioned Deny of iam:DeletePolicy and iam:DeletePolicyVersion on %s (denied: %v)", where, SetupPolicyARN, denied)
		}
		if !deletes {
			t.Errorf("%s grants no iam:DeletePolicy on %s: the account-idle reap cannot delete spawn's policies", where, SporedPolicyARN)
		}
	}
}

// spawn#1657: every copy denies iam:DeletePolicy and DeletePolicyVersion on
// any managed policy tagged spore-host:permanent=true, and on any tagged
// spore-host:role=service, as lagotto#333 denies role=service: whatever a
// teardown's code decides, IAM keeps them. One Deny per tag: a condition
// block ANDs its keys, so one statement with both would deny only a policy
// that carries both.
func TestReaperCannotDeleteAPermanentOrServicePolicy(t *testing.T) {
	want := map[string]bool{}
	for _, c := range []map[string]map[string]string{PermanentTagCondition, ServiceTagCondition} {
		for _, a := range []string{"iam:DeletePolicy", "iam:DeletePolicyVersion"} {
			want[grant{Effect: "Deny", Action: a, Resources: AnyPolicyARN, Condition: canonicalJSON(t, c)}.String()] = true
		}
	}
	if got := PermanentTagCondition["StringEquals"]["aws:ResourceTag/spore-host:permanent"]; got != "true" {
		t.Errorf("PermanentTagCondition matches %q, want true", got)
	}
	if got := ServiceTagCondition["StringEquals"]["aws:ResourceTag/spore-host:role"]; got != "service" {
		t.Errorf("ServiceTagCondition matches %q, want service", got)
	}
	for where, grants := range map[string]map[grant]bool{
		"pkg/reaperiam":                 reaperIAMGrants(t),
		samTemplatePath + " (ScanSelf)": explode(t, samTemplatePath, samScanSelfStatements(t)),
		crossAccountRolePath:            explode(t, crossAccountRolePath, crossAccountRoleStatements(t)),
	} {
		have := map[string]bool{}
		for g := range grants {
			have[g.String()] = true
		}
		for w := range want {
			if !have[w] {
				t.Errorf("%s lacks %s", where, w)
			}
		}
	}
}

// spawn#1657: the account-idle reap deletes no volume (a detached one may
// hold a user's data; pkg/teardown.NewAccountIdle keeps them) and terminates
// nothing, so no copy grants ec2:DeleteVolume, or ec2:DisassociateAddress,
// which only a terminate's Elastic IP release made. And IAM authorizes
// RemoveRoleFromInstanceProfile on the instance profile alone: the reap's
// grants of it are on profiles, never on a role.
func TestTheReapDeletesNoVolume(t *testing.T) {
	for where, grants := range map[string]map[grant]bool{
		"pkg/reaperiam":                 reaperIAMGrants(t),
		samTemplatePath + " (ScanSelf)": explode(t, samTemplatePath, samScanSelfStatements(t)),
		crossAccountRolePath:            explode(t, crossAccountRolePath, crossAccountRoleStatements(t)),
	} {
		for g := range grants {
			if g.Effect == "Allow" && (g.Action == "ec2:DeleteVolume" || g.Action == "ec2:DisassociateAddress") {
				t.Errorf("%s: %s", where, g)
			}
		}
	}
	for _, st := range AccountIdleReapStatements() {
		if slices.Contains(st.Action, "iam:RemoveRoleFromInstanceProfile") && !strings.Contains(st.Resource, ":instance-profile/") {
			t.Errorf("RemoveRoleFromInstanceProfile on %s: IAM authorizes it on the profile only, so a grant on a role is dead", st.Resource)
		}
	}
}
