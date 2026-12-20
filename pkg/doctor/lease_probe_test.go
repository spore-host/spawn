package doctor

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	ddbtypes "github.com/aws/aws-sdk-go-v2/service/dynamodb/types"
	"github.com/aws/smithy-go"
	"github.com/spore-host/libs/lifecycle"
	"github.com/spore-host/libs/lifecycle/lifecycletest"

	"github.com/spore-host/spawn/pkg/footprintspawn"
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
			tables: fakes{"eu-west-1": nil, east: marked(t)},
			// Nothing the user can do yet (spawn#1682): it says that the
			// region's first launch creates the table, and the check passes
			// then.
			contain: append([]string{notChecked, "in eu-west-1 yet", "allowed on the us-east-1 table", "Nothing to do yet",
				"the first launch in eu-west-1 creates the table there", "this check passes once it exists"}, unchecked...),
			absent: []string{policy}},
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
// read as a refusal; the check says it did not run, and probes nothing
// (spawn#1672). But spore.host's infra account is answered first, region or
// not: nothing is marked there, so it is "not used", never "not checked"
// (spawn#1682). Without a region the identity resolves only from the
// instance's metadata, so its failure then is the missing region too.
func TestIdleTeardownLeaseAnswersTheInfraAccountBeforeTheRegion(t *testing.T) {
	const other = "123456789012"
	unresolved := errors.New("failed to get caller identity (STS and IMDS both unavailable)")
	for _, c := range []struct {
		what, region, acct string
		err                error
		want               string
	}{
		{"the infra account, no region", "", footprintspawn.InfraAccountID, nil, "not used in spore.host's infra account"},
		{"the infra account, a region", "eu-west-1", footprintspawn.InfraAccountID, nil, "not used in spore.host's infra account"},
		{"another account, no region", "", other, nil, "idle teardown not checked: no region configured"},
		{"unresolved, no region", "", "", unresolved, "idle teardown not checked: no region configured"},
		{"unresolved, a region", "eu-west-1", "", unresolved, "could not resolve this identity"},
	} {
		t.Run(c.what, func(t *testing.T) {
			identity := func(context.Context) (string, string, error) {
				return c.acct, "arn:aws:sts::" + c.acct + ":assumed-role/r/s", c.err
			}
			detail, err := idleTeardownLease(context.Background(), c.region, identity, func(r string) lifecycle.API {
				t.Fatalf("probed the lease table in %s", r)
				return nil
			})
			got := detail
			if err != nil {
				got = err.Error()
			}
			if !strings.Contains(got, c.want) {
				t.Errorf("%q, want it to say %q", got, c.want)
			}
			if (err == nil) != (c.acct == footprintspawn.InfraAccountID) {
				t.Errorf("(%q, %v): want a pass only for the infra account", detail, err)
			}
		})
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

// spawn#1682: a refusal that attaching the policy cannot lift (an AWS
// Organizations policy, an explicit deny, a boundary, a session or endpoint
// policy, credentials AWS rejects, everywhere or in that region alone) says
// what refused it, by what AWS's
// message says, and does not send anyone to attach the policy. A refusal for
// want of any allowing policy, what the policy is for, still does.
func TestLeaseUnavailableSaysWhatAPolicyCannotLift(t *testing.T) {
	const acct, who = "123456789012", "arn:aws:sts::123456789012:assumed-role/launcher/s"
	denied := func(why string) error {
		return &smithy.GenericAPIError{Code: "AccessDeniedException", Message: "User: " + who +
			" is not authorized to perform: dynamodb:UpdateItem on resource: arn:aws:dynamodb:us-east-1:" + acct +
			":table/" + lifecycle.TableName + " " + why}
	}
	attach := "Attach the policy " + lifecyclemark.UserPolicy
	cannot := "Attaching the policy " + lifecyclemark.UserPolicy + " cannot lift that"
	for _, c := range []struct {
		what string
		err  error
		says string // "" for the advice to attach the policy
	}{
		{"an SCP's explicit deny", denied("with an explicit deny in a service control policy"), "AWS Organizations policy"},
		{"no SCP allows it", denied("because no service control policy allows the dynamodb:UpdateItem action"), "AWS Organizations policy"},
		{"an RCP's explicit deny", denied("with an explicit deny in a resource control policy"), "AWS Organizations policy"},
		{"an identity policy's explicit deny", denied("with an explicit deny in an identity-based policy"), "explicit deny"},
		{"a boundary's explicit deny", denied("with an explicit deny in a permissions boundary"), "explicit deny"},
		{"an endpoint policy's explicit deny", denied("with an explicit deny in a VPC endpoint policy"), "or a VPC endpoint policy), which no allow overrides"},
		{"no boundary allows it", denied("because no permissions boundary allows the dynamodb:UpdateItem action"), "permissions boundary does not allow"},
		{"no session policy allows it", denied("because no session policy allows the dynamodb:UpdateItem action"), "session policy"},
		{"no endpoint policy allows it", denied("because no VPC endpoint policy allows the dynamodb:UpdateItem action"), "VPC endpoint"},
		{"expired credentials", &smithy.GenericAPIError{Code: "ExpiredTokenException", Message: "The security token included in the request is expired"},
			"AWS rejected these credentials themselves (expired"},
		{"credentials the region does not know", &smithy.GenericAPIError{Code: "UnrecognizedClientException", Message: "The security token included in the request is invalid."},
			"this region rejected these credentials themselves: it does not know them, which no policy fixes. It may be an opt-in region"},
		{"a key the region does not know", &smithy.GenericAPIError{Code: "InvalidClientTokenId", Message: "The security token included in the request is invalid."},
			"session token from the global STS endpoint"},
		{"no identity policy allows it", denied("because no identity-based policy allows the dynamodb:UpdateItem action"), ""},
	} {
		t.Run(c.what, func(t *testing.T) {
			got := leaseUnavailable(acct, who, fmt.Errorf("in us-east-1: %w", c.err)).Error()
			if !strings.Contains(got, "launches not fenced against idle teardown") {
				t.Errorf("%q does not say launches are not fenced", got)
			}
			switch {
			case c.says == "":
				if !strings.Contains(got, attach) || strings.Contains(got, cannot) {
					t.Errorf("%q: want the advice to attach the policy", got)
				}
			case !strings.Contains(got, c.says) || !strings.Contains(got, cannot) || strings.Contains(got, attach):
				t.Errorf("%q: want it to say %q and that the policy cannot lift it, not to attach it", got, c.says)
			}
		})
	}

	// Through the probe: us-east-1, the global scope's table, refused by an
	// SCP while the launch region is writable.
	marked := lifecycletest.New()
	scp := lifecycletest.New()
	scp.Err = func(string, any) error { return denied("with an explicit deny in a service control policy") }
	_, err := probeLease(context.Background(), acct, who, "eu-west-1", func(region string) lifecycle.API {
		if region == lifecyclemark.ControlRegion {
			return scp
		}
		return marked
	})
	if err == nil || !strings.Contains(err.Error(), "in us-east-1, the global scope's table") ||
		!strings.Contains(err.Error(), "AWS Organizations policy") || strings.Contains(err.Error(), attach) {
		t.Errorf("us-east-1 refused by an SCP: %v; want it said, and no advice to attach the policy", err)
	}
}
