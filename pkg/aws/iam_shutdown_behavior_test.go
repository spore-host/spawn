package aws

import (
	"context"
	"encoding/json"
	"reflect"
	"testing"

	"github.com/spore-host/spawn/pkg/testutil"
)

// #1695: spored keeps the instance's InstanceInitiatedShutdownBehavior in step
// with a lifecycle changed after launch. ModifyInstanceAttribute reaches every
// attribute of an instance, DisableApiTermination and a volume's
// DeleteOnTermination among them, so the grant must stay on the caller itself
// and on this one attribute. This pins that form: a wider one would let an
// instance refuse the reaper or leave its volumes behind.
var wantShutdownBehaviorGrant = map[string]interface{}{
	"Sid":      "ShutdownBehaviorOnlySelf",
	"Effect":   "Allow",
	"Action":   "ec2:ModifyInstanceAttribute",
	"Resource": "*",
	"Condition": map[string]interface{}{
		"StringEquals": map[string]interface{}{
			"aws:ARN":       "${ec2:SourceInstanceARN}",
			"ec2:Attribute": "InstanceInitiatedShutdownBehavior",
		},
	},
}

// shutdownBehaviorGrants returns doc's statements that grant
// ec2:ModifyInstanceAttribute, whatever their Sid.
func shutdownBehaviorGrants(t *testing.T, what, doc string) []map[string]interface{} {
	t.Helper()
	var parsed struct{ Statement []map[string]interface{} }
	if err := json.Unmarshal([]byte(doc), &parsed); err != nil {
		t.Fatalf("%s is not JSON: %v", what, err)
	}
	var out []map[string]interface{}
	for _, st := range parsed.Statement {
		actions := []interface{}{st["Action"]}
		if list, ok := st["Action"].([]interface{}); ok {
			actions = list
		}
		for _, a := range actions {
			if a == "ec2:ModifyInstanceAttribute" || a == "ec2:Modify*" || a == "ec2:*" || a == "*" {
				out = append(out, st)
				break
			}
		}
	}
	return out
}

func TestSporedRoleMayChangeOnlyItsOwnShutdownBehavior(t *testing.T) {
	got := shutdownBehaviorGrants(t, "sporedDCVRolePolicy", sporedDCVRolePolicy)
	if len(got) != 1 || !reflect.DeepEqual(got[0], wantShutdownBehaviorGrant) {
		b, _ := json.Marshal(got)
		t.Errorf("spored-instance-role's ModifyInstanceAttribute grants = %s, want exactly ShutdownBehaviorOnlySelf", b)
	}
	// The baselines have no room for it yet (#1706). When one gains it, it
	// must be this statement, and the knownGaps entry in internal/iamcoverage
	// comes out.
	for what, doc := range map[string]string{
		"spored baseline":       (&Client{}).sporedBaselinePolicyDoc(),
		"nested-spawn baseline": (&Client{}).nestedSpawnBaselinePolicyDoc(),
	} {
		for _, st := range shutdownBehaviorGrants(t, what, doc) {
			if !reflect.DeepEqual(st, wantShutdownBehaviorGrant) {
				b, _ := json.Marshal(st)
				t.Errorf("%s grants ModifyInstanceAttribute other than ShutdownBehaviorOnlySelf: %s", what, b)
			}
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
	if got := shutdownBehaviorGrants(t, "stored "+sporedRolePolicyName(), doc); len(got) != 1 || !reflect.DeepEqual(got[0], wantShutdownBehaviorGrant) {
		b, _ := json.Marshal(got)
		t.Errorf("stored spored-policy's ModifyInstanceAttribute grants = %s, want exactly ShutdownBehaviorOnlySelf", b)
	}
}
