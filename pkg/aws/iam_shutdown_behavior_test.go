package aws

import (
	"context"
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	"github.com/spore-host/spawn/pkg/testutil"
)

// #1695: spored reads the instance's InstanceInitiatedShutdownBehavior and
// sets it when the lifecycle calls for the other value. ModifyInstanceAttribute
// reaches every attribute of an instance, DisableApiTermination, its type, its
// user data and a volume's DeleteOnTermination among them, so the grants must
// stay on the caller itself and, for the write, on this one attribute. These
// tests pin the form and model what it authorizes. The model is not IAM: the
// live check before release is what proves which key EC2 fills (see the
// comment on sporedShutdownBehaviorStatements).

// shutdownBehaviorStatementsIn returns doc's statements whose actions include
// ec2:DescribeInstanceAttribute or ec2:ModifyInstanceAttribute, or a wildcard
// that would.
func shutdownBehaviorStatementsIn(t *testing.T, what, doc string) []map[string]interface{} {
	t.Helper()
	var parsed struct{ Statement []map[string]interface{} }
	if err := json.Unmarshal([]byte(doc), &parsed); err != nil {
		t.Fatalf("%s is not JSON: %v", what, err)
	}
	var out []map[string]interface{}
	for _, st := range parsed.Statement {
		for _, a := range statementActions(st) {
			switch a {
			case "ec2:ModifyInstanceAttribute", "ec2:DescribeInstanceAttribute", "ec2:Modify*", "ec2:Describe*", "ec2:*", "*":
				out = append(out, st)
			default:
				continue
			}
			break
		}
	}
	return out
}

func statementActions(st map[string]interface{}) []string {
	switch a := st["Action"].(type) {
	case string:
		return []string{a}
	case []interface{}:
		out := make([]string, 0, len(a))
		for _, v := range a {
			out = append(out, v.(string))
		}
		return out
	}
	return nil
}

// wantShutdownBehaviorStatements is sporedShutdownBehaviorStatements through
// JSON, as a policy document carries it.
func wantShutdownBehaviorStatements(t *testing.T) []map[string]interface{} {
	t.Helper()
	b, err := json.Marshal(sporedShutdownBehaviorStatements())
	if err != nil {
		t.Fatal(err)
	}
	var out []map[string]interface{}
	if err := json.Unmarshal(b, &out); err != nil {
		t.Fatal(err)
	}
	return out
}

// The form: one read and two writes, every one on the caller only, the
// writes on the shutdown behaviour only. A change to any key or value here is
// back in unverified territory (#1069) and goes through the live check again.
func TestShutdownBehaviorStatementsForm(t *testing.T) {
	got := wantShutdownBehaviorStatements(t)
	want := []map[string]interface{}{
		{"Sid": "ReadShutdownBehaviorOnlySelf", "Effect": "Allow", "Action": "ec2:DescribeInstanceAttribute", "Resource": "*",
			"Condition": map[string]interface{}{"StringEquals": map[string]interface{}{"aws:ARN": "${ec2:SourceInstanceARN}"}}},
		{"Sid": "ShutdownBehaviorOnlySelf", "Effect": "Allow", "Action": "ec2:ModifyInstanceAttribute", "Resource": "*",
			"Condition": map[string]interface{}{"StringEquals": map[string]interface{}{
				"aws:ARN": "${ec2:SourceInstanceARN}",
				"ec2:Attribute/InstanceInitiatedShutdownBehavior": []interface{}{"stop", "terminate"},
			}}},
		{"Sid": "ShutdownBehaviorOnlySelfByName", "Effect": "Allow", "Action": "ec2:ModifyInstanceAttribute", "Resource": "*",
			"Condition": map[string]interface{}{
				"StringEquals":           map[string]interface{}{"aws:ARN": "${ec2:SourceInstanceARN}"},
				"StringEqualsIgnoreCase": map[string]interface{}{"ec2:Attribute": "InstanceInitiatedShutdownBehavior"},
			}},
	}
	if !reflect.DeepEqual(got, want) {
		gj, _ := json.Marshal(got)
		t.Errorf("the shutdown-behaviour grants changed:\n got  %s", gj)
	}
}

// spored-instance-role carries exactly these; the baselines carry none of
// them yet (#1706), and nothing else in any spored policy grants either
// action.
func TestSporedPoliciesGrantTheShutdownBehaviorOnlyAsPinned(t *testing.T) {
	if got := shutdownBehaviorStatementsIn(t, "sporedDCVRolePolicy", sporedDCVRolePolicy); !reflect.DeepEqual(got, wantShutdownBehaviorStatements(t)) {
		b, _ := json.Marshal(got)
		t.Errorf("spored-instance-role's Describe/ModifyInstanceAttribute grants = %s, want exactly sporedShutdownBehaviorStatements", b)
	}
	for what, doc := range map[string]string{
		"spored baseline":       (&Client{}).sporedBaselinePolicyDoc(),
		"nested-spawn baseline": (&Client{}).nestedSpawnBaselinePolicyDoc(),
	} {
		if got := shutdownBehaviorStatementsIn(t, what, doc); len(got) != 0 {
			b, _ := json.Marshal(got)
			t.Errorf("%s grants Describe/ModifyInstanceAttribute (%s): when #1706 adds them, pin them here and drop "+
				"the knownGaps entries in internal/iamcoverage", what, b)
		}
	}
}

// And as stored: what SetupSporedIAMRole sends to IAM, read back.
func TestTheShutdownBehaviorGrantReachesIAM(t *testing.T) {
	env := testutil.SubstrateServer(t)
	ctx := context.Background()
	c := NewClientFromConfig(env.AWSConfig)
	if _, err := c.SetupSporedIAMRole(ctx); err != nil {
		t.Fatalf("SetupSporedIAMRole: %v", err)
	}
	doc := storedSporedGrant(t, env.IAMClient(), SporedRoleName, sporedRolePolicyName())
	if got := shutdownBehaviorStatementsIn(t, "stored "+sporedRolePolicyName(), doc); !reflect.DeepEqual(got, wantShutdownBehaviorStatements(t)) {
		b, _ := json.Marshal(got)
		t.Errorf("stored spored-policy's Describe/ModifyInstanceAttribute grants = %s, want exactly sporedShutdownBehaviorStatements", b)
	}
}

// shutdownRequest is one request context, as far as these statements read it.
type shutdownRequest struct {
	name     string
	action   string
	resource string            // the ARN authorized against (aws:ARN)
	keys     map[string]string // condition keys EC2 fills
}

const (
	sbSelfARN  = "arn:aws:ec2:us-east-1:123456789012:instance/i-self"
	sbOtherARN = "arn:aws:ec2:us-east-1:123456789012:instance/i-other"
)

// allowedBy evaluates the Allow statements sts for r: the action, Resource "*"
// (the only form they use) and every condition, each operator's keys ANDed
// and a list of values ORed, key names case-insensitive as in IAM, the
// ${ec2:SourceInstanceARN} variable the caller, i-self. An operator it does
// not model fails the test rather than being skipped.
func allowedBy(t *testing.T, sts []map[string]interface{}, r shutdownRequest) bool {
	t.Helper()
	key := func(k string) (string, bool) {
		if strings.EqualFold(k, "aws:ARN") {
			return r.resource, true
		}
		for rk, v := range r.keys {
			if strings.EqualFold(rk, k) {
				return v, true
			}
		}
		return "", false
	}
	for _, st := range sts {
		if st["Effect"] != "Allow" || st["Resource"] != "*" {
			t.Fatalf("the model handles Allow statements on Resource \"*\" only: %v", st)
		}
		acted := false
		for _, a := range statementActions(st) {
			acted = acted || a == r.action
		}
		if !acted {
			continue
		}
		ok := true
		conds, _ := st["Condition"].(map[string]interface{})
		for op, kv := range conds {
			var eq func(a, b string) bool
			switch op {
			case "StringEquals":
				eq = func(a, b string) bool { return a == b }
			case "StringEqualsIgnoreCase":
				eq = strings.EqualFold
			default:
				t.Fatalf("the model does not evaluate %s", op)
			}
			for k, want := range kv.(map[string]interface{}) {
				got, present := key(k)
				vals := []interface{}{want}
				if list, isList := want.([]interface{}); isList {
					vals = list
				}
				match := false
				for _, v := range vals {
					s := strings.ReplaceAll(v.(string), "${ec2:SourceInstanceARN}", sbSelfARN)
					match = match || (present && eq(got, s))
				}
				ok = ok && match
			}
		}
		if ok {
			return true
		}
	}
	return false
}

// TestShutdownBehaviorGrantAuthorizesNoOtherAttribute: in either form EC2 may
// fill, the grants allow setting the caller's own shutdown behaviour and
// nothing else. In particular never DisableApiTermination, with which an
// instance could refuse the TTL reaper, nor its type, user data, stop
// protection, groups or a volume's DeleteOnTermination; and never another
// instance's.
func TestShutdownBehaviorGrantAuthorizesNoOtherAttribute(t *testing.T) {
	sts := wantShutdownBehaviorStatements(t)
	modify := func(name, resource string, keys map[string]string) shutdownRequest {
		return shutdownRequest{name: name, action: "ec2:ModifyInstanceAttribute", resource: resource, keys: keys}
	}
	allowed := []shutdownRequest{
		modify("terminate, the AttributeValue member", sbSelfARN, map[string]string{"ec2:Attribute/InstanceInitiatedShutdownBehavior": "terminate"}),
		modify("stop, the AttributeValue member", sbSelfARN, map[string]string{"ec2:Attribute/InstanceInitiatedShutdownBehavior": "stop"}),
		modify("by name, as a decoded context showed it", sbSelfARN, map[string]string{"ec2:Attribute": "InstanceInitiatedShutdownBehavior"}),
		modify("by name, as the enum spells it", sbSelfARN, map[string]string{"ec2:Attribute": "instanceInitiatedShutdownBehavior"}),
		modify("both keys", sbSelfARN, map[string]string{"ec2:Attribute": "InstanceInitiatedShutdownBehavior", "ec2:Attribute/InstanceInitiatedShutdownBehavior": "terminate"}),
		{name: "read its own", action: "ec2:DescribeInstanceAttribute", resource: sbSelfARN},
	}
	refused := []shutdownRequest{
		modify("another instance's, by member", sbOtherARN, map[string]string{"ec2:Attribute/InstanceInitiatedShutdownBehavior": "terminate"}),
		modify("another instance's, by name", sbOtherARN, map[string]string{"ec2:Attribute": "InstanceInitiatedShutdownBehavior"}),
		modify("a value that is neither", sbSelfARN, map[string]string{"ec2:Attribute/InstanceInitiatedShutdownBehavior": "hibernate"}),
		modify("no attribute key at all", sbSelfARN, nil),
		{name: "read another instance's", action: "ec2:DescribeInstanceAttribute", resource: sbOtherARN},
		{name: "terminate itself (not this grant's)", action: "ec2:TerminateInstances", resource: sbSelfARN,
			keys: map[string]string{"ec2:Attribute": "InstanceInitiatedShutdownBehavior"}},
	}
	for _, attr := range []struct{ member, enum, value string }{
		{"DisableApiTermination", "disableApiTermination", "true"},
		{"DisableApiStop", "disableApiStop", "true"},
		{"InstanceType", "instanceType", "p5.48xlarge"},
		{"UserData", "userData", "IyEvYmluL3No"},
		{"SourceDestCheck", "sourceDestCheck", "false"},
		{"EbsOptimized", "ebsOptimized", "true"},
	} {
		refused = append(refused,
			modify(attr.member+", the AttributeValue member", sbSelfARN, map[string]string{"ec2:Attribute/" + attr.member: attr.value}),
			modify(attr.member+", by name", sbSelfARN, map[string]string{"ec2:Attribute": attr.member}),
			modify(attr.member+", by the enum's name", sbSelfARN, map[string]string{"ec2:Attribute": attr.enum}),
			modify(attr.member+", both keys", sbSelfARN, map[string]string{"ec2:Attribute": attr.member, "ec2:Attribute/" + attr.member: attr.value}))
	}
	// Groups and a volume's DeleteOnTermination are authorized against the
	// security group and volume too, whose ARNs are not the caller's.
	refused = append(refused,
		modify("groups, on the security group", "arn:aws:ec2:us-east-1:123456789012:security-group/sg-1", map[string]string{"ec2:Attribute": "groupSet"}),
		modify("DeleteOnTermination, on the volume", "arn:aws:ec2:us-east-1:123456789012:volume/vol-1", map[string]string{"ec2:Attribute": "blockDeviceMapping"}))

	for _, r := range allowed {
		if !allowedBy(t, sts, r) {
			t.Errorf("%s: not allowed, and spored needs it", r.name)
		}
	}
	for _, r := range refused {
		if allowedBy(t, sts, r) {
			t.Errorf("%s: allowed (%s on %s with %v)", r.name, r.action, r.resource, r.keys)
		}
	}
}
