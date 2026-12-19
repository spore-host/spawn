package reaperiam

import (
	"fmt"
	"strings"
	"testing"

	"github.com/spore-host/spawn/pkg/poolqueue"
)

// TestSQSGrantsAreScopedToPoolQueues is #1351's IAM rail. The reaper may read
// and delete spawn's run-scoped pool queues, and calque's queues (read by the
// account-idle sweep, #1654; deleted by its reap only on calque's tag, #1657),
// and nothing else: every sqs: action it holds is on exactly the spawn-pool-*
// ARN (derived from poolqueue.NamePrefix, not typed) or calque's, except
// ListQueues, which has no resource-level ARN and returns names only. The
// sqs: actions are discovered, not listed, so a verb added later inherits
// the rule.
func TestSQSGrantsAreScopedToPoolQueues(t *testing.T) {
	wantARN := "arn:aws:sqs:*:*:" + poolqueue.NamePrefix + "*"
	if PoolQueueARN != wantARN {
		t.Fatalf("PoolQueueARN = %s, but poolqueue.NamePrefix makes it %s", PoolQueueARN, wantARN)
	}
	if !iamGlobMatches(PoolQueueARN, "arn:aws:sqs:us-east-1:111122223333:"+poolqueue.QueueName("run-1")) {
		t.Errorf("%s does not match a pool queue's ARN", PoolQueueARN)
	}
	for _, other := range []string{
		"arn:aws:sqs:us-east-1:111122223333:my-app-queue",
		"arn:aws:sqs:us-east-1:111122223333:spawn-other",
		"arn:aws:sqs:us-east-1:111122223333:spawnpool-x",
	} {
		if iamGlobMatches(PoolQueueARN, other) {
			t.Errorf("%s matches %s, a queue that is not a pool's", PoolQueueARN, other)
		}
	}
	for _, q := range []string{"calque-pool-abc", "calque-fleet-abc"} {
		if !iamGlobMatches(CalqueQueueARN, "arn:aws:sqs:us-east-1:111122223333:"+q) || iamGlobMatches(PoolQueueARN, "arn:aws:sqs:us-east-1:111122223333:"+q) {
			t.Errorf("%s: matched by %s=%t, %s=%t; want calque's only", q, CalqueQueueARN, iamGlobMatches(CalqueQueueARN, "arn:aws:sqs:us-east-1:111122223333:"+q), PoolQueueARN, iamGlobMatches(PoolQueueARN, "arn:aws:sqs:us-east-1:111122223333:"+q))
		}
	}
	seen, calqueDelete := map[string]bool{}, false
	for _, st := range ScanSelfStatements() {
		for _, a := range st.Action {
			if !strings.HasPrefix(a, "sqs:") {
				continue
			}
			seen[a] = true
			switch {
			case a == "sqs:ListQueues":
				if st.Resource != "*" || len(st.Action) != 1 {
					t.Errorf("sqs:ListQueues must be alone on '*' (it has no resource ARN), got %v on %s", st.Action, st.Resource)
				}
			case st.Resource == CalqueQueueARN && (a == "sqs:GetQueueAttributes" || a == "sqs:ListQueueTags" || a == "sqs:GetQueueUrl"):
				// calque's queues, read by the account-idle sweep's calque
				// footprint (#1654) and its reap's re-check (#1657).
				if st.Condition != nil {
					t.Errorf("%s on %s is conditioned (%v): a read of calque's queues is not", a, st.Resource, st.Condition)
				}
			case st.Resource == CalqueQueueARN && a == "sqs:DeleteQueue":
				// calque's teardown (#1657, calque#229): only on calque's tag.
				calqueDelete = true
				if fmt.Sprint(st.Condition) != fmt.Sprint(CalqueSQSTagCondition) || len(st.Action) != 1 {
					t.Errorf("sqs:DeleteQueue on %s must be alone and conditioned on %v, got %v if %v", st.Resource, CalqueSQSTagCondition, st.Action, st.Condition)
				}
			case st.Resource != PoolQueueARN:
				t.Errorf("%s is granted on %s; only %s is allowed", a, st.Resource, PoolQueueARN)
			}
		}
	}
	if !calqueDelete {
		t.Error("sqs:DeleteQueue is not granted on calque's queues: calque's teardown cannot delete them")
	}
	for _, a := range []string{"sqs:ListQueues", "sqs:GetQueueAttributes", "sqs:ListQueueTags", "sqs:DeleteQueue"} {
		if !seen[a] {
			t.Errorf("%s, which the pool sweep calls, is not granted", a)
		}
	}
}
