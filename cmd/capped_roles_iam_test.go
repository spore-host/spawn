package cmd

import (
	"encoding/json"
	"strings"
	"testing"
)

// The pool-worker and batch-queue roles are capped by the spawn-instance
// permissions boundary, whose IAM ceiling admits only reads,
// iam:CreateServiceLinkedRole, and iam:PassRole of spawn's own instance roles
// to EC2 (pkg/aws spawnInstanceBoundaryDocument). Their
// policies are rendered here, which pkg/aws cannot import, so pkg/aws
// TestSpawnInstanceBoundaryAllowsTheIAMGrantsOfTheRolesItCaps does not see
// them. Today they grant no IAM action at all; one added to either must be
// added to that test's roles too, so the boundary is judged against it rather
// than silently denying it at run time.
func TestCappedFeatureRolesHoldNoIAMGrant(t *testing.T) {
	batch, err := batchQueuePolicy("spawn-schedules-ex", "out-bucket", "runs/ex")
	if err != nil {
		t.Fatal(err)
	}
	for role, doc := range map[string]string{
		"pool worker (poolWorkerPolicy)": poolWorkerPolicy("123456789012", "us-east-1", "spawn-pool-specs-ex", "r1",
			[]string{"in-bucket"}, []string{"out-bucket"}),
		"batch queue (batchQueuePolicy)": batch,
	} {
		var pol struct{ Statement []map[string]any }
		if err := json.Unmarshal([]byte(doc), &pol); err != nil || len(pol.Statement) == 0 {
			t.Fatalf("%s: not a policy with statements (%v):\n%s", role, err, doc)
		}
		for _, st := range pol.Statement {
			if _, ok := st["NotAction"]; ok {
				t.Errorf("%s: an Allow or Deny with NotAction; name the actions", role)
			}
			var actions []string
			switch a := st["Action"].(type) {
			case string:
				actions = []string{a}
			case []any:
				for _, e := range a {
					s, _ := e.(string)
					actions = append(actions, s)
				}
			}
			for _, a := range actions {
				if strings.HasPrefix(strings.ToLower(a), "iam:") || a == "*" {
					t.Errorf("%s grants %s: add the role to pkg/aws TestSpawnInstanceBoundaryAllowsTheIAMGrantsOfTheRolesItCaps, "+
						"so the boundary capping it is checked against the grant", role, a)
				}
			}
		}
	}
}
