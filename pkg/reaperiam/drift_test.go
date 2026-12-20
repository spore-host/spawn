package reaperiam

import (
	"encoding/json"
	"fmt"
	"os"
	"regexp"
	"sort"
	"strings"
	"sync"
	"testing"

	"github.com/spore-host/spawn/internal/iamcoverage"
	"golang.org/x/tools/go/ssa"
)

// reaperSource is the reaper's module, whose code this test analyses so the gate
// cannot be satisfied by a hand-maintained list that has gone stale — the failure
// mode behind spawn#622 and lagotto #149/#151/#153.
const reaperSource = "../../lambda/ttl-reaper"

var (
	reaperCallsOnce sync.Once
	reaperCallsVal  map[string]bool
	reaperCallsErr  error
)

// selfRemovalEntry is the self-hosted reaper's removal of itself (#1655). Its
// calls run only in the reaper `spawn reaper deploy` made, on a role that
// carries pkg/reaperdeploy's SelfRemovalStatements on top of these: never in
// the operated reaper, nor through the member accounts' role. So it is cut
// from the inventory these policies are held to, and pkg/reaperdeploy's
// TestSelfRemovalCallsAreGranted holds its subtree to the self-hosted role.
const selfRemovalEntry = "(*github.com/spore-host/spawn/lambda/ttl-reaper.reaper).removeSelf"

// reaperAWSCalls returns every IAM action the reaper's code can call.
//
// This used to be a regex over the reaper's own files: methods declared on its
// `type xAPI interface` blocks, plus `xClient.Method(` calls, with a
// hand-written table mapping each interface name to a service. That table is
// how route53 was invisible to this gate (#254): an unrecognised name resolved
// to "" and was skipped. It also could not see a call in another package —
// pkg/bucketsweep, pkg/instancerole, pkg/spotrequest, pkg/elasticip and the
// portal registry all make calls on the reaper's behalf — and it read method
// declarations rather than calls, so a declared-but-unused method counted.
//
// It now uses internal/iamcoverage, the same discovery every other spore.host
// principal is held to: the reaper's whole program is type-checked, a call
// graph is built from its entry points, and every AWS SDK operation reachable
// from them is mapped to its IAM action. An operation the mapping does not know
// fails the gate rather than being skipped.
func reaperAWSCalls(t *testing.T) map[string]bool {
	t.Helper()
	reaperCallsOnce.Do(func() {
		prog, err := iamcoverage.Load(iamcoverage.LoadConfig{
			Dir: reaperSource, GOOS: "linux", GOARCH: "arm64", Patterns: []string{"."}, Root: "../..",
		})
		if err != nil {
			reaperCallsErr = err
			return
		}
		cut, err := prog.Func(selfRemovalEntry)
		if err != nil {
			reaperCallsErr = err
			return
		}
		inv := prog.Calls(prog.Mains(), []*ssa.Function{cut})
		if len(inv.Unmapped) > 0 {
			reaperCallsErr = fmt.Errorf("the reaper makes AWS calls with no IAM action mapped, which no "+
				"coverage check can see: %s", strings.Join(inv.Unmapped, "; "))
			return
		}
		reaperCallsVal = map[string]bool{}
		for a := range inv.Actions {
			reaperCallsVal[a] = true
		}
	})
	if reaperCallsErr != nil {
		t.Fatal(reaperCallsErr)
	}
	if len(reaperCallsVal) == 0 {
		t.Fatalf("discovered no AWS calls in %s — the gate would pass vacuously", reaperSource)
	}
	return reaperCallsVal
}

// grantedElsewhere are actions the reaper calls that these two policies
// deliberately do not cover, because they run on the reaper's own (base)
// credentials in the infra account rather than in the scanned account. Each
// needs a reason, and each reason is a scope boundary rather than a judgement
// call — which is what distinguishes this from the allowlist CLAUDE.md rule 6
// warns about, where the list is what is normal and the rule is what is wrong.
// Here the rule ("every called action must be granted") is right, and these are
// the edges of what each policy is for. TestGrantedElsewhereIsInTheSAMTemplate
// holds each claim to the template, and TestPolicyCoversEveryReaperAPICall
// fails on an entry the reaper no longer calls.
//
// sts:GetCallerIdentity used to be here. It needs no IAM permission at all
// (proven: the live role grants none and the reaper calls it every invocation),
// and internal/iamcoverage maps it to no action, so it is never a gap.
var grantedElsewhere = map[string]string{
	// Route53 runs on the reaper's BASE credentials in the infra account, not the
	// assumed member-account role (main.go: "cross-account role — so route53Client
	// uses the base credentials"). template.yaml grants it scoped to the configured
	// hosted zone, conditionally on DNS being set up. ScanSelfPolicyDocument is
	// what `spawn reaper deploy` writes and that path exposes no DNS flags, so it
	// has nothing to grant; the cross-account role is for member-account EC2 and
	// FSx, where a hosted zone does not apply.
	"route53:ChangeResourceRecordSets": "granted by template.yaml on the base credentials, scoped to DnsZoneId",
	"route53:ListResourceRecordSets":   "granted by template.yaml on the base credentials, scoped to DnsZoneId",
	// Called once per DnsExtraZoneIds entry at startup to read the zone's domain
	// (#1065); granted in the same conditional statement as the extra zones.
	"route53:GetHostedZone": "granted by template.yaml on the base credentials, scoped to DnsExtraZoneIds",
	// Assuming each member account's role is, by definition, done with the base
	// credentials (resolveAccounts).
	"sts:AssumeRole": "granted by template.yaml on the base credentials, scoped to RoleArns",
	// The portal account registry read (#466), through accountlifecycle's client
	// on the base credentials; invisible to the regex this gate used to be.
	"dynamodb:Scan": "granted by template.yaml on the base credentials, scoped to AccountsTable and (ScheduleReferenceStatements) the schedules table",
	// The schedules' params objects (#1378), read by the role sweep's
	// ScheduleSource on the base credentials, in the account the schedules
	// are in. ScheduleReferenceStatements is the source; the SAM template
	// grants it to the function (TestSAMTemplateGrantsTheScheduleRead).
	"s3:GetObject": "granted by template.yaml on the base credentials, scoped to ScheduleParamsARN",
	// The orphaned schedule params sweep (#1398, pkg/schedulesweep), on the
	// base credentials like the read above. ScheduleParamsSweepStatements is
	// the source (TestScheduleParamsSweepIsScopedToTheParams). Its
	// s3:ListBucket and s3:DeleteObject are also granted to the member role
	// for other buckets, so they are not listed here.
	"s3:ListAllMyBuckets": "granted by template.yaml on the base credentials (ListBuckets has no resource-level ARN)",
	"s3:GetObjectTagging": "granted by template.yaml on the base credentials, scoped to ScheduleParamsARN",
}

// TestPolicyCoversEveryReaperAPICall is the structural end of the drift class.
//
// Every AWS action the reaper's code calls must be granted by the scan-self policy.
// This is the gate that would have caught the gap this package was written for: the
// CFN template granted the Lambda no fsx: actions at all, while the reaper's fsxAPI
// calls DescribeFileSystems and DeleteFileSystem — so a reaper deployed to scan its
// own account could terminate instances but would silently fail to delete the
// orphaned filesystem that #613 was reported for.
func TestPolicyCoversEveryReaperAPICall(t *testing.T) {
	granted := GrantedActions()
	calls := reaperAWSCalls(t)

	var missing []string
	for call := range calls {
		if granted[call] {
			continue
		}
		if _, ok := grantedElsewhere[call]; ok {
			continue
		}
		missing = append(missing, call)
	}
	sort.Strings(missing)

	for action := range grantedElsewhere {
		if !calls[action] {
			t.Errorf("grantedElsewhere names %s, which the reaper no longer calls — delete the entry", action)
		}
	}

	if len(missing) > 0 {
		t.Errorf("the reaper calls AWS actions the scan-self policy does not grant: %s\n"+
			"Add them to ScanSelfStatements. A missing grant here does not fail loudly — it makes the\n"+
			"reaper silently skip whatever that call was for (spawn#622, lagotto#149/#151/#153).",
			strings.Join(missing, ", "))
	}

	// Report the discovered set so a reviewer can see the gate is looking at
	// something real rather than passing on an empty scan.
	var found []string
	for c := range calls {
		found = append(found, c)
	}
	sort.Strings(found)
	t.Logf("reaper AWS calls discovered from source: %s", strings.Join(found, ", "))
}

// TestPolicyGrantsNothingTheReaperDoesNotCall is the other direction: an over-broad
// policy is its own problem, and an unused grant is usually a leftover.
func TestPolicyGrantsNothingTheReaperDoesNotCall(t *testing.T) {
	calls := reaperAWSCalls(t)
	for action := range GrantedActions() {
		if !calls[action] {
			t.Errorf("the policy grants %s but the reaper never calls it — remove it, or the "+
				"least-privilege claim is only approximately true", action)
		}
	}
}

// TestDestructiveActionsAreTagScoped: the reaper runs in an account that may hold
// resources spawn knows nothing about. An unconditioned TerminateInstances there is
// an outage waiting for a tagging mistake.
func TestDestructiveActionsAreTagScoped(t *testing.T) {
	for _, st := range ScanSelfStatements() {
		for _, action := range st.Action {
			if action != "ec2:TerminateInstances" {
				continue
			}
			if st.Condition == nil {
				t.Fatal("ec2:TerminateInstances must be conditioned on spawn:managed=true")
			}
			raw, err := json.Marshal(st.Condition)
			if err != nil {
				t.Fatalf("marshal condition: %v", err)
			}
			cond := string(raw)
			if !strings.Contains(cond, "spawn:managed") || !strings.Contains(cond, "true") {
				t.Errorf("TerminateInstances condition must require spawn:managed=true, got %s", cond)
			}
		}
	}
}

func TestScanSelfPolicyDocumentIsValidJSON(t *testing.T) {
	doc, err := ScanSelfPolicyDocument()
	if err != nil {
		t.Fatalf("ScanSelfPolicyDocument: %v", err)
	}

	var parsed struct {
		Version   string                   `json:"Version"`
		Statement []map[string]interface{} `json:"Statement"`
	}
	if err := json.Unmarshal([]byte(doc), &parsed); err != nil {
		t.Fatalf("policy is not valid JSON: %v\n%s", err, doc)
	}
	if parsed.Version != "2012-10-17" {
		t.Errorf("Version = %q", parsed.Version)
	}
	if len(parsed.Statement) == 0 {
		t.Fatal("policy has no statements")
	}

	// IAM rejects unknown statement elements with MalformedPolicyDocument, which
	// would break the deploy rather than degrade it (the mistake made in #628).
	allowed := map[string]bool{
		"Sid": true, "Effect": true, "Action": true, "NotAction": true,
		"Resource": true, "NotResource": true, "Condition": true,
		"Principal": true, "NotPrincipal": true,
	}
	for i, st := range parsed.Statement {
		for k := range st {
			if !allowed[k] {
				t.Errorf("statement %d has non-IAM element %q", i, k)
			}
		}
	}

	// sts:AssumeRole must NOT appear: this is the scan-self policy, and granting it
	// would reintroduce the cross-account shape the whole feature exists to avoid.
	if strings.Contains(doc, "sts:AssumeRole") {
		t.Error("the scan-self policy must not grant sts:AssumeRole — self-hosting exists " +
			"precisely because cross-account trust is unavailable in a governed account")
	}
}

// crossAccountRolePath is the CFN template deployed into every account spawn
// launches into. It grants the TARGET-ACCOUNT half of the reaper's permissions —
// the same per-account operations ScanSelfStatements covers, just assumed rather
// than native.
const crossAccountRolePath = "../../deployment/cloudformation/ttl-reaper-cross-account-role.yaml"

// crossAccountGrantedActions is the actions the cross-account reaper role
// allows, from its parsed policies (loadCFN understands the CFN shorthand).
//
// This used to be a regex over the file with a hand-written list of service
// prefixes, which saw nothing of a service the list forgot: the #1654 grants
// on cloudformation:, events:, lambda:, logs:, scheduler:, sns: and tag: were
// invisible to it (CLAUDE.md, "discover the set, don't list it"). Reading the
// one role's statements also keeps the instance-event forwarder's
// events:PutEvents out of the reaper's set, where it does not belong.
func crossAccountGrantedActions(t *testing.T) map[string]bool {
	t.Helper()
	out := map[string]bool{}
	for g := range explode(t, crossAccountRolePath, crossAccountRoleStatements(t)) {
		if g.Effect == "Allow" {
			out[g.Action] = true
		}
	}
	if len(out) == 0 {
		t.Fatalf("parsed no actions from %s — has the shape changed?", crossAccountRolePath)
	}
	return out
}

// TestCrossAccountRoleCoversEveryReaperAPICall is spawn#652.
//
// #625 added the missing fsx:/ssm: grants to the Lambda's OWN execution role,
// which covers REAPER_SCAN_SELF. It did not touch the cross-account role, so the
// asymmetry simply inverted: scan-self had the SSM grants and cross-account —
// the production configuration — did not. REAPER_GRACEFUL therefore degraded to
// an immediate hard kill in the mode it is actually deployed in.
//
// It degraded quietly rather than dangerously: tryGracefulPreStop is best-effort
// and the terminate after it always runs, so #72's hard-deadline guarantee held
// throughout. But the drift gate added in #625 only ever read the scan-self
// policy, which is exactly why this gap survived it. Now both roles are checked
// against the same discovered call set.
func TestCrossAccountRoleCoversEveryReaperAPICall(t *testing.T) {
	granted := crossAccountGrantedActions(t)
	calls := reaperAWSCalls(t)

	var missing []string
	for call := range calls {
		if granted[call] {
			continue
		}
		if _, ok := grantedElsewhere[call]; ok {
			continue
		}
		missing = append(missing, call)
	}
	sort.Strings(missing)

	if len(missing) > 0 {
		t.Errorf("the reaper calls AWS actions the CROSS-ACCOUNT role does not grant: %s\n"+
			"Add them to %s. Cross-account is the PRODUCTION configuration "+
			"(ScanSelf=false), so a gap here is not hypothetical — and it will not fail "+
			"loudly: the reaper skips whatever that call was for.",
			strings.Join(missing, ", "), crossAccountRolePath)
	}
}

// TestBothReaperRolesGrantTheSameTargetAccountActions keeps the two from drifting
// in either direction. They do the same per-account work — one natively, one via
// an assumed role — so a grant added to one and not the other is the defect that
// produced #622, #652, and lagotto#149/#151/#153.
//
// This compares action names only. TestCrossAccountRolePolicyMatchesReaperIAM
// compares the full statements (resources and conditions too); this one stays as
// the coarser, clearer message for the common case of a one-sided grant.
func TestBothReaperRolesGrantTheSameTargetAccountActions(t *testing.T) {
	self := GrantedActions()
	cross := crossAccountGrantedActions(t)

	for a := range self {
		if !cross[a] {
			t.Errorf("scan-self grants %s but the cross-account role does not — the two roles "+
				"perform the same per-account operations, so a one-sided grant means the "+
				"feature works in one deployment mode and silently no-ops in the other", a)
		}
	}
	for a := range cross {
		if !self[a] {
			t.Errorf("the cross-account role grants %s but scan-self does not — same problem, "+
				"other direction (this is how #625's fsx:/ssm: gap arose)", a)
		}
	}
}

// TestConditionKeysBelongToTheirActionsService catches the bug that #652's own
// drift gate let through.
//
// That gate checks which ACTIONS are granted. It cannot see whether a grant can
// actually authorize, and #652 shipped one that could not: `ssm:SendCommand`
// scoped by `ec2:ResourceTag/spawn:managed`. A condition key belongs to the
// service of the ACTION, not of the resource — `ec2:ResourceTag` is an EC2 key
// and is simply ABSENT from the request context of an ssm:* call, so the
// StringEquals never matches and the statement is an implicit deny.
//
// Verified by policy simulation against the live role: with the ec2: key,
// SendCommand on a spawn:managed instance evaluated `implicitDeny`; with
// `ssm:resourceTag` it evaluates `allowed`. The action was granted, the drift
// gate passed, and REAPER_GRACEFUL still could not send a command — the exact
// failure #652 set out to fix, one layer deeper.
//
// This is the same trap as fsx:ResourceTag vs aws:ResourceTag (see
// ScanSelfStatements): a service-specific key that does not exist for the action
// in question fails CLOSED and silently.
func TestConditionKeysBelongToTheirActionsService(t *testing.T) {
	b, err := os.ReadFile(crossAccountRolePath)
	if err != nil {
		t.Fatalf("read %s: %v", crossAccountRolePath, err)
	}

	// Walk statements as text blocks: each starts at "- Effect:" and runs to the
	// next one. A CFN-shorthand-aware YAML parse is not worth it for this.
	raw := string(b)
	blocks := regexp.MustCompile(`(?m)^\s+- Effect: Allow\n`).Split(raw, -1)
	if len(blocks) < 4 {
		t.Fatalf("found %d statement blocks — has the template's shape changed?", len(blocks)-1)
	}

	// service-prefixed condition keys, e.g. ec2:ResourceTag/... or ssm:resourceTag/...
	condKey := regexp.MustCompile(`(?m)^\s+([a-z0-9]+):([A-Za-z]+Tag)/`)
	actionKey := regexp.MustCompile(`(?m)^\s+- ([a-z0-9]+):[A-Za-z*]+\s*$`)

	var checked int
	for _, blk := range blocks[1:] {
		// Stop at the next top-level key so one block doesn't bleed into the next.
		if i := strings.Index(blk, "\n      Tags:"); i >= 0 {
			blk = blk[:i]
		}
		actions := actionKey.FindAllStringSubmatch(blk, -1)
		conds := condKey.FindAllStringSubmatch(blk, -1)
		if len(actions) == 0 || len(conds) == 0 {
			continue
		}
		services := map[string]bool{}
		for _, a := range actions {
			services[a[1]] = true
		}
		for _, c := range conds {
			checked++
			// aws: is the global namespace and is valid for any action.
			if c[1] == "aws" {
				continue
			}
			if !services[c[1]] {
				var names []string
				for _, a := range actions {
					names = append(names, a[0])
				}
				t.Errorf("a statement granting %s is conditioned on %s:%s/, whose service does "+
					"not match the action's.\n"+
					"A condition key belongs to the service of the ACTION, not the resource — a "+
					"key that does not exist for that action is absent from the request context, "+
					"so the condition never matches and the statement is an implicit DENY. It "+
					"fails closed and silently, which is how #652 shipped an ssm:SendCommand "+
					"grant that could not authorize.",
					strings.Join(names, " "), c[1], c[2])
			}
		}
	}
	if checked == 0 {
		t.Fatal("found no service-prefixed condition keys — the gate is asserting nothing")
	}
	t.Logf("checked %d service-prefixed condition keys against their actions", checked)
}

// Every destructive action the reaper holds must be contained — by a condition,
// or by a resource ARN narrower than "*".
//
// The existing coverage gates in this file assert that every API the reaper CALLS
// is GRANTED. That is the #254 direction, and it is necessarily blind to the
// opposite problem: a grant that is broader than the reaper needs. #818 was
// exactly that — ssm:SendCommand on Resource "*" with no condition, which gave
// arbitrary shell as root on any SSM-managed instance in the account and so
// strictly dominated the ec2:TerminateInstances this same document tag-gates
// carefully.
//
// Expressed as a list of ACTIONS rather than of statements, so a statement added
// later inherits the requirement instead of slipping past a per-statement check.
func TestEveryDestructiveActionIsContained(t *testing.T) {
	doc, err := ScanSelfPolicyDocument()
	if err != nil {
		t.Fatalf("ScanSelfPolicyDocument: %v", err)
	}
	var parsed struct {
		Statement []struct {
			Action    []string    `json:"Action"`
			Resource  string      `json:"Resource"`
			Condition interface{} `json:"Condition"`
		} `json:"Statement"`
	}
	if err := json.Unmarshal([]byte(doc), &parsed); err != nil {
		t.Fatalf("policy does not parse: %v", err)
	}
	if len(parsed.Statement) == 0 {
		t.Fatal("policy parsed to zero statements — the gate is checking nothing")
	}

	// Actions that can destroy, mutate or execute. Read-only actions are omitted
	// deliberately: Resource "*" on a Describe is how those APIs work.
	destructive := map[string]bool{
		"ec2:TerminateInstances":   true,
		"ec2:DeleteSecurityGroup":  true,
		"ec2:DeletePlacementGroup": true,
		"ec2:CreateTags":           true,
		"ssm:SendCommand":          true,
		"fsx:DeleteFileSystem":     true,
		"s3:DeleteBucket":          true,
		"s3:PutBucketTagging":      true,
		// The account-idle reap's (#1657). It deletes no volume and
		// terminates nothing, so ec2:DeleteVolume and
		// ec2:DisassociateAddress are granted to no one (a test below says
		// so).
		"ec2:RevokeSecurityGroupIngress": true,
		"ec2:RevokeSecurityGroupEgress":  true,
		"iam:DeletePolicy":               true,
		"sqs:DeleteQueue":                true,
		"dynamodb:DeleteTable":           true,
	}

	// fsx:DeleteFileSystem is knowingly uncontained, and the reasoning is in
	// ScanSelfStatements: FSx exposes no service condition key for it, the global
	// aws:ResourceTag key is evaluated by IAM but unproven to be POPULATED by FSx
	// at request time, and adopting it unverified would fail closed — denying
	// deletes and leaking filesystems. The reaper's in-code check (spawn:managed,
	// no live lease, past grace) is the guard instead. #613 resolves it with a
	// real ephemeral-FSx reap.
	//
	// One entry, with an issue behind it. Adding a second should require the same.
	knownUncontained := map[string]string{
		"fsx:DeleteFileSystem": "#613 — no usable FSx condition key; guarded in code, see ScanSelfStatements",
	}

	seen := map[string]bool{}
	for _, st := range parsed.Statement {
		contained := st.Condition != nil || st.Resource != "*"
		for _, a := range st.Action {
			if !destructive[a] {
				continue
			}
			seen[a] = true
			if contained {
				continue
			}
			if _, ok := knownUncontained[a]; ok {
				continue
			}
			t.Errorf("%s is granted on Resource %q with no condition.\n"+
				"A destructive action must be contained by a condition or a narrower resource, "+
				"or the tag-scoped grants beside it provide no containment. If it genuinely "+
				"cannot be contained, add it to knownUncontained with the issue that tracks it.",
				a, st.Resource)
		}
	}

	for a := range destructive {
		if !seen[a] {
			t.Errorf("%s is not granted at all; if it was removed, drop it from `destructive` — "+
				"otherwise this gate is silently checking fewer actions than it claims", a)
		}
	}
}

// ssm: actions must carry ssm: condition keys, never ec2:.
//
// A condition key belongs to the service of the ACTION. ec2:ResourceTag is absent
// from the request context of an ssm: call, so a StringEquals on it can never
// match and the statement becomes a silent implicit DENY — a policy that reads as
// working and authorizes nothing. That is #652/#665, and this package documents
// the trap twice without previously asserting it.
func TestSSMActionsUseSSMConditionKeys(t *testing.T) {
	doc, err := ScanSelfPolicyDocument()
	if err != nil {
		t.Fatalf("ScanSelfPolicyDocument: %v", err)
	}
	var parsed struct {
		Statement []struct {
			Action    []string                     `json:"Action"`
			Resource  string                       `json:"Resource"`
			Condition map[string]map[string]string `json:"Condition"`
		} `json:"Statement"`
	}
	if err := json.Unmarshal([]byte(doc), &parsed); err != nil {
		t.Fatalf("policy does not parse: %v", err)
	}

	checked := 0
	for _, st := range parsed.Statement {
		isSSM := false
		for _, a := range st.Action {
			if strings.HasPrefix(a, "ssm:") {
				isSSM = true
			}
		}
		if !isSSM || st.Condition == nil {
			continue
		}
		checked++
		for _, byKey := range st.Condition {
			for key := range byKey {
				if strings.HasPrefix(key, "ec2:") {
					t.Errorf("an ssm: statement is conditioned on %q — an ec2: key is absent from "+
						"an ssm: request context, so this can never match and the statement is a "+
						"silent implicit DENY (#665)", key)
				}
			}
		}
	}
	if checked == 0 {
		t.Fatal("no conditioned ssm: statement found — the gate is checking nothing")
	}
}
