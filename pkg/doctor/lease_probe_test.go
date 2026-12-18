package doctor

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	ddbtypes "github.com/aws/aws-sdk-go-v2/service/dynamodb/types"
	"github.com/aws/smithy-go"
	"github.com/spore-host/libs/lifecycle"
	"github.com/spore-host/libs/lifecycle/lifecycletest"

	"github.com/spore-host/spawn/pkg/lifecyclemark"
)

// spawn#1672: the idle-teardown check passes only when every mark a launch
// makes would be written and the idle teardown could then judge the account.
// It never passes when a table does not exist yet (its CreateTable and
// TagResource cannot be checked without creating it), when the global
// scope's table (us-east-1, which every launch marks) is refused or
// unchecked, or outside the aws partition, where the global scope is never
// marked. A probe that proves nothing is "not checked", not a refusal.
func TestProbeLease(t *testing.T) {
	const acct, who = "123456789012", "arn:aws:sts::123456789012:assumed-role/launcher/s"
	const east = lifecyclemark.ControlRegion
	ctx := context.Background()

	marked := func(t *testing.T) *lifecycletest.Fake {
		t.Helper()
		f := lifecycletest.New()
		c, err := lifecycle.New(lifecycle.Options{DynamoDB: func(string) (lifecycle.API, error) { return f, nil },
			ControlRegion: east, Sleep: func(context.Context, time.Duration) error { return nil }})
		if err != nil {
			t.Fatal(err)
		}
		if err := c.MarkActive(ctx, lifecyclemark.Tool, lifecyclemark.ScopeGlobal); err != nil {
			t.Fatal(err)
		}
		return f
	}
	denied := func(f *lifecycletest.Fake, action string) *lifecycletest.Fake {
		f.Err = refuseLeaseAction(action)
		return f
	}
	throttled := func(f *lifecycletest.Fake) *lifecycletest.Fake {
		f.Err = func(op string, _ any) error {
			if op != "TransactWriteItems" {
				return nil
			}
			return &ddbtypes.TransactionCanceledException{Message: aws.String("Transaction cancelled"),
				CancellationReasons: []ddbtypes.CancellationReason{{Code: aws.String("ThrottlingError")}, {Code: aws.String("None")}}}
		}
		return f
	}
	unchecked := []string{"dynamodb:CreateTable", "dynamodb:TagResource", "cannot be checked without creating it"}
	policy := "arn:aws:iam::" + acct + ":policy/" + lifecyclemark.UserPolicy
	notChecked, unavailable := "idle teardown not checked", "launches not fenced against idle teardown"
	type fakes = map[string]*lifecycletest.Fake // nil entry: no table there

	cases := []struct {
		name    string
		region  string
		tables  fakes
		pass    bool
		contain []string
		absent  []string
	}{
		{name: "writable here and in us-east-1", region: "eu-west-1",
			tables: fakes{"eu-west-1": marked(t), east: marked(t)}, pass: true,
			contain: []string{"writable in eu-west-1 and in us-east-1"}},
		{name: "writable here, us-east-1 refused (an SCP allowing only eu-west-1)", region: "eu-west-1",
			tables:  fakes{"eu-west-1": marked(t), east: denied(marked(t), "dynamodb:UpdateItem")},
			contain: []string{unavailable, who, "in us-east-1, the global scope's table", "not authorized to perform: dynamodb:UpdateItem", policy}},
		{name: "writable here, no table in us-east-1", region: "eu-west-1",
			tables:  fakes{"eu-west-1": marked(t), east: nil},
			contain: append([]string{notChecked, "in us-east-1 (the global scope's) yet", "spawn setup-account"}, unchecked...), absent: []string{policy}},
		{name: "writable here, us-east-1 inconclusive", region: "eu-west-1",
			tables:  fakes{"eu-west-1": marked(t), east: throttled(marked(t))},
			contain: []string{notChecked, "ThrottlingError"}, absent: []string{policy}},
		{name: "refused here", region: "eu-west-1",
			tables:  fakes{"eu-west-1": denied(marked(t), "dynamodb:ConditionCheckItem")},
			contain: []string{unavailable, who, "in eu-west-1", "not authorized to perform: dynamodb:ConditionCheckItem", policy}},
		{name: "inconclusive here", region: "eu-west-1",
			tables:  fakes{"eu-west-1": throttled(marked(t))},
			contain: []string{notChecked, "ThrottlingError"}, absent: []string{policy, "isn't writable"}},
		{name: "no table here, us-east-1 writable", region: "eu-west-1",
			tables:  fakes{"eu-west-1": nil, east: marked(t)},
			contain: append([]string{notChecked, "in eu-west-1 yet", "allowed on the us-east-1 table"}, unchecked...),
			absent:  []string{policy}},
		{name: "no table here, us-east-1 refused", region: "eu-west-1",
			tables:  fakes{"eu-west-1": nil, east: denied(marked(t), "dynamodb:UpdateItem")},
			contain: []string{unavailable, who, "in us-east-1", policy}},
		{name: "no table here, us-east-1 inconclusive", region: "eu-west-1",
			tables:  fakes{"eu-west-1": nil, east: throttled(marked(t))},
			contain: append([]string{notChecked, "ThrottlingError"}, unchecked...), absent: []string{policy}},
		{name: "no table anywhere", region: "eu-west-1",
			tables:  fakes{"eu-west-1": nil, east: nil},
			contain: append([]string{notChecked, "in eu-west-1 yet", "in us-east-1 (the global scope's) yet", "spawn setup-account"}, unchecked...),
			absent:  []string{policy}},
		{name: "us-east-1 itself, writable", region: east,
			tables: fakes{east: marked(t)}, pass: true,
			contain: []string{"writable in us-east-1, which also holds the global scope"}},
		{name: "us-east-1 itself, no table", region: east,
			tables:  fakes{east: nil},
			contain: append([]string{notChecked, "spawn setup-account"}, unchecked...), absent: []string{policy}},
		// Outside the aws partition nothing is probed (a probe of any region
		// fails the case): the global scope is never marked there, so the
		// account can never be judged idle.
		{name: "GovCloud", region: "us-gov-west-1", tables: fakes{},
			contain: []string{"idle teardown unavailable outside the aws partition", "us-east-1"}, absent: []string{policy}},
		{name: "China", region: "cn-north-1", tables: fakes{},
			contain: []string{"idle teardown unavailable outside the aws partition"}, absent: []string{policy}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			api := func(region string) lifecycle.API {
				f, ok := tc.tables[region]
				if !ok {
					t.Fatalf("probed %s, which this case does not expect", region)
				}
				if f == nil {
					f = lifecycletest.New()
					tc.tables[region] = f
				}
				return f
			}
			before := map[string]int{}
			for r, f := range tc.tables {
				if f != nil {
					before[r] = len(f.Keys(lifecycle.TableName))
				}
			}
			detail, err := probeLease(ctx, acct, who, tc.region, api)
			got := detail
			if err != nil {
				got = err.Error()
			}
			if (err == nil) != tc.pass {
				t.Fatalf("pass = %v (%q), want %v", err == nil, got, tc.pass)
			}
			for _, want := range tc.contain {
				if !strings.Contains(got, want) {
					t.Errorf("%q does not say %q", got, want)
				}
			}
			for _, bad := range tc.absent {
				if strings.Contains(got, bad) {
					t.Errorf("%q says %q", got, bad)
				}
			}
			for r, n := range before {
				if after := len(tc.tables[r].Keys(lifecycle.TableName)); after != n {
					t.Errorf("the check wrote to the %s table (%d -> %d keys)", r, n, after)
				}
			}
		})
	}
}

// With no region configured every probe would fail, and that failure would
// read as a refusal; the check says it did not run, before any AWS call (the
// prober has no client here, so a call would panic).
func TestIdleTeardownLeaseWithoutARegion(t *testing.T) {
	detail, err := (&awsProber{}).IdleTeardownLease(context.Background())
	if err == nil || !strings.Contains(err.Error(), "idle teardown not checked: no region configured") {
		t.Fatalf("(%q, %v), want a not-checked warning about the region", detail, err)
	}
}

// refuseLeaseAction models IAM refusing one DynamoDB item action, for the
// single call or any transaction holding an item of that kind.
func refuseLeaseAction(action string) func(op string, in any) error {
	refuse := &smithy.GenericAPIError{Code: "AccessDeniedException",
		Message: "not authorized to perform: " + action + " on resource: table/" + lifecycle.TableName}
	return func(op string, in any) error {
		if "dynamodb:"+op == action {
			return refuse
		}
		tx, ok := in.(*dynamodb.TransactWriteItemsInput)
		if !ok {
			return nil
		}
		for _, ti := range tx.TransactItems {
			if (action == "dynamodb:ConditionCheckItem" && ti.ConditionCheck != nil) ||
				(action == "dynamodb:UpdateItem" && ti.Update != nil) {
				return refuse
			}
		}
		return nil
	}
}

// spawn#1743: an identity that cannot write the lease is told what that
// means since every region's mark stopped holding the global teardown back:
// its launches are not fenced against an idle teardown (`spawn
// setup-account` marks the global scope, so one is judged), only the
// teardown's check for live instances before each delete protects them, and
// the policy is what to attach. Never that the account is spared.
func TestLeaseUnavailableSaysLaunchesAreNotFenced(t *testing.T) {
	got := leaseUnavailable("123456789012", "arn:aws:iam::123456789012:user/u", errors.New("in eu-west-1: AccessDenied")).Error()
	for _, want := range []string{"launches not fenced against idle teardown", "can't mark the lease",
		"live instances right before each delete", "Attach the policy " + lifecyclemark.UserPolicy,
		"arn:aws:iam::123456789012:policy/" + lifecyclemark.UserPolicy} {
		if !strings.Contains(got, want) {
			t.Errorf("%q does not say %q", got, want)
		}
	}
	for _, bad := range []string{"never", "unaffected"} {
		if strings.Contains(got, bad) {
			t.Errorf("%q says %q: the account is torn down once idle, launches or not", got, bad)
		}
	}
}
