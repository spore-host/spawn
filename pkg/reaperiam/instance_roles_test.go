package reaperiam

import (
	"regexp"
	"strings"
	"testing"

	"github.com/spore-host/spawn/pkg/instancerole"
)

// iamGlobMatches is IAM's Resource matching: '*' is any run of characters,
// '?' any one character, everything else literal.
func iamGlobMatches(pattern, arn string) bool {
	var re strings.Builder
	re.WriteString("^")
	for _, r := range pattern {
		switch r {
		case '*':
			re.WriteString(".*")
		case '?':
			re.WriteString(".")
		default:
			re.WriteString(regexp.QuoteMeta(string(r)))
		}
	}
	re.WriteString("$")
	return regexp.MustCompile(re.String()).MatchString(arn)
}

// isReadOnlyIAM: the IAM read verbs. Everything else an IAM action can do
// creates, changes or deletes an identity or what it may do.
func isReadOnlyIAM(action string) bool {
	verb := strings.TrimPrefix(action, "iam:")
	return strings.HasPrefix(verb, "Get") || strings.HasPrefix(verb, "List")
}

// TestIAMMutationsAreScopedToPerTaskRoles is #1300's IAM rail, over all three
// copies of the reaper's policy, as the account-idle reap (#1657) widened it.
//
// The reaper may change exactly these IAM resources, each on its own rail:
// spawn's spawn-instance-<hash> roles and profiles and its shared
// spored-instance-role and spored-instance-profile, conditioned on the tag
// spawn:managed=true; calque's calque-* roles and profiles, conditioned on
// the tag spore-host:managed-by=calque; and spawn's
// spored-* managed policies, by name, for iam:DeletePolicy alone (the Deny
// beside it is TestReaperCannotDeleteAPolicy's). So every mutating iam:
// action it is allowed is on one of those ARNs, never '*', with that ARN's
// condition. The protected identities below must be matched by none of those
// resources, so IAM denies the reaper the change even if its code chose
// wrongly. The mutating actions are discovered, not listed: a verb added
// later inherits the rule.
func TestIAMMutationsAreScopedToPerTaskRoles(t *testing.T) {
	roleARN := "arn:aws:iam::*:role/" + instancerole.NamePrefix + "*"
	profileARN := "arn:aws:iam::*:instance-profile/" + instancerole.NamePrefix + "*"
	if InstanceRoleARN != roleARN || InstanceProfileARN != profileARN {
		t.Fatalf("InstanceRoleARN/InstanceProfileARN (%s, %s) disagree with instancerole.NamePrefix %q",
			InstanceRoleARN, InstanceProfileARN, instancerole.NamePrefix)
	}
	if SporedRoleARN != "arn:aws:iam::*:role/"+instancerole.SharedRoleName ||
		SporedProfileARN != "arn:aws:iam::*:instance-profile/"+instancerole.SharedProfileName {
		t.Fatalf("SporedRoleARN/SporedProfileARN (%s, %s) disagree with instancerole's %s and %s",
			SporedRoleARN, SporedProfileARN, instancerole.SharedRoleName, instancerole.SharedProfileName)
	}
	// A role's tag is iam:ResourceTag; an instance profile's is
	// aws:ResourceTag, the only resource-tag key the profile actions define
	// (TestConditionKeysAreValidForTheirActions).
	spawnRole := `{"StringEquals":{"iam:ResourceTag/spawn:managed":"true"}}`
	spawnProfile := `{"StringEquals":{"aws:ResourceTag/spawn:managed":"true"}}`
	calqueRole := `{"StringEquals":{"iam:ResourceTag/spore-host:managed-by":"calque"}}`
	calqueProfile := `{"StringEquals":{"aws:ResourceTag/spore-host:managed-by":"calque"}}`
	// The rail each mutable resource is on: its condition, and for a policy
	// the one action allowed.
	rails := map[string]string{
		roleARN: spawnRole, profileARN: spawnProfile,
		SporedRoleARN: spawnRole, SporedProfileARN: spawnProfile,
		CalqueRoleARN: calqueRole, CalqueProfileARN: calqueProfile,
		SporedPolicyARN: "",
	}

	// Must be denied. The reaper's own roles in both deployment modes, the
	// pool workers (pool drain owns those), a role or profile a user made,
	// a name that only looks like spawn's or calque's, and the setup
	// policies and a user's policy.
	const acct = "111122223333"
	protected := []string{
		"arn:aws:iam::" + acct + ":role/spawn-ttl-reaper-ec2",
		"arn:aws:iam::" + acct + ":role/spawn-ttl-reaper-selfscan-role",
		"arn:aws:iam::" + acct + ":role/spawn-pool-worker-0123456789abcdef",
		"arn:aws:iam::" + acct + ":role/my-research-role",
		"arn:aws:iam::" + acct + ":instance-profile/my-research-profile",
		"arn:aws:iam::" + acct + ":role/spawn-instance",
		"arn:aws:iam::" + acct + ":role/spored-instance-role-copy",
		"arn:aws:iam::" + acct + ":role/calque",
		"arn:aws:iam::" + acct + ":policy/spore-host/" + instancerole.BoundaryPolicyName,
		"arn:aws:iam::" + acct + ":policy/spore-host/spawn-user-lifecycle",
		"arn:aws:iam::" + acct + ":policy/team-policy",
	}
	// Must be allowed, or the rail is a wall and the teardown never works.
	mutable := []string{
		"arn:aws:iam::" + acct + ":role/spawn-instance-af541989",
		"arn:aws:iam::" + acct + ":instance-profile/spawn-instance-af541989",
		"arn:aws:iam::" + acct + ":role/" + instancerole.SharedRoleName,
		"arn:aws:iam::" + acct + ":instance-profile/" + instancerole.SharedProfileName,
		"arn:aws:iam::" + acct + ":role/calque-pool-worker",
		"arn:aws:iam::" + acct + ":instance-profile/calque-pool-worker",
		"arn:aws:iam::" + acct + ":role/calque-real-run-0123456789abcdef",
		"arn:aws:iam::" + acct + ":policy" + instancerole.SporedPolicyPath + "spored-baseline-policy-v2",
	}

	sources := map[string]map[grant]bool{
		"pkg/reaperiam":                 reaperIAMGrants(t),
		samTemplatePath + " (ScanSelf)": explode(t, samTemplatePath, samScanSelfStatements(t)),
		crossAccountRolePath:            explode(t, crossAccountRolePath, crossAccountRoleStatements(t)),
	}
	for where, grants := range sources {
		mutating := 0
		allowed := map[string]bool{}
		for g := range grants {
			if g.Effect != "Allow" || !strings.HasPrefix(g.Action, "iam:") || isReadOnlyIAM(g.Action) {
				continue
			}
			mutating++
			for _, res := range strings.Split(g.Resources, ",") {
				cond, ok := rails[res]
				switch {
				case !ok:
					t.Errorf("%s: %s is granted on %q; a mutating IAM action may only be granted on %v", where, g.Action, res, rails)
				case res == SporedPolicyARN && g.Action != "iam:DeletePolicy":
					t.Errorf("%s: %s is granted on %s; on spawn's policies only iam:DeletePolicy is", where, g.Action, res)
				case g.Condition != cond:
					t.Errorf("%s: %s on %s is conditioned on %q, want %q", where, g.Action, res, g.Condition, cond)
				}
				for _, p := range protected {
					if iamGlobMatches(res, p) {
						t.Errorf("%s: %s on %q matches %s, which the reaper must never change", where, g.Action, res, p)
					}
				}
				for _, a := range mutable {
					if iamGlobMatches(res, a) {
						allowed[a] = true
					}
				}
			}
		}
		if mutating == 0 {
			t.Errorf("%s grants no mutating iam: action; the role sweep could not delete anything", where)
		}
		for _, a := range mutable {
			if !allowed[a] {
				t.Errorf("%s: no mutating grant covers %s, so the teardown cannot delete it", where, a)
			}
		}
	}

	// The matcher is what the protected check rests on; prove it can say yes
	// and no, so a broken matcher cannot pass the check above vacuously.
	if !iamGlobMatches("arn:aws:iam::*:role/*", protected[0]) || iamGlobMatches(roleARN, protected[0]) {
		t.Fatal("iamGlobMatches is broken")
	}
}

// crossAccountRoleStatements returns the reaper role's statements from the
// cross-account template, as TestCrossAccountRolePolicyMatchesReaperIAM reads them.
func crossAccountRoleStatements(t *testing.T) []interface{} {
	t.Helper()
	tmpl := loadCFN(t, crossAccountRolePath)
	resources, _ := tmpl["Resources"].(map[string]interface{})
	res, _ := resources[crossAccountReaperRole].(map[string]interface{})
	props, _ := res["Properties"].(map[string]interface{})
	var stmts []interface{}
	for _, p := range asList(props["Policies"]) {
		pm, _ := p.(map[string]interface{})
		doc, _ := pm["PolicyDocument"].(map[string]interface{})
		stmts = append(stmts, asList(doc["Statement"])...)
	}
	if len(stmts) == 0 {
		t.Fatalf("no statements on %s in %s", crossAccountReaperRole, crossAccountRolePath)
	}
	return stmts
}

// The scan-self policy is one inline policy (`spawn reaper deploy`
// PutRolePolicy), and IAM caps a role's inline policies at 10,240 characters.
// The #1300 statements are the first IAM grants in it; keep it deployable.
func TestScanSelfPolicyFitsAnInlinePolicy(t *testing.T) {
	doc, err := ScanSelfPolicyDocument()
	if err != nil {
		t.Fatal(err)
	}
	if n := len(doc); n > 10240 {
		t.Errorf("scan-self policy is %d characters; an inline role policy is limited to 10,240", n)
	} else {
		t.Logf("scan-self policy is %d characters of 10,240", n)
	}
}
