package lifecyclemark

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb/types"
	"github.com/aws/smithy-go"
	"github.com/spore-host/libs/lifecycle"
	"github.com/spore-host/libs/lifecycle/lifecycletest"

	"github.com/spore-host/spawn/pkg/footprintspawn"
)

var testNow = time.Date(2026, 11, 16, 12, 0, 0, 0, time.UTC)

// fakes is one account: a lifecycletest.Fake per region.
type fakes map[string]*lifecycletest.Fake

func (fs fakes) factory(_ aws.Config, region string) (lifecycle.API, error) {
	f, ok := fs[region]
	if !ok {
		f = lifecycletest.New()
		fs[region] = f
	}
	return f, nil
}

// install points the process's marker at fs, its user-visible output at buf,
// and its diagnostic log at the buffer it returns, with a fixed clock and no
// real sleeps.
func install(t *testing.T, f Factory, buf *bytes.Buffer) *bytes.Buffer {
	t.Helper()
	debug := &bytes.Buffer{}
	restore := Override(f, buf, func(format string, args ...any) { fmt.Fprintf(debug, format+"\n", args...) })
	std.mu.Lock()
	std.now = func() time.Time { return testNow }
	std.sleep = func(context.Context, time.Duration) error { return nil }
	std.mu.Unlock()
	t.Cleanup(restore)
	return debug
}

func cfgFor(key string) aws.Config {
	return aws.Config{Region: "us-west-2", Credentials: credentials.NewStaticCredentialsProvider(key, "secret", "")}
}

func item(t *testing.T, f *lifecycletest.Fake, scope string) map[string]types.AttributeValue {
	t.Helper()
	if f == nil {
		t.Fatalf("no table was touched for %s", scope)
	}
	it := f.Item(lifecycle.TableName, lifecycle.ItemKey(Tool, scope))
	if it == nil {
		t.Fatalf("no spawn item for %s", scope)
	}
	return it
}

func attr(it map[string]types.AttributeValue, k string) string {
	switch v := it[k].(type) {
	case *types.AttributeValueMemberS:
		return v.Value
	case *types.AttributeValueMemberN:
		return v.Value
	}
	return ""
}

// A mark is MarkActive: spawn ACTIVE at epoch 1, the region's item in that
// region's table and the global item in ControlRegion's, nowhere else.
func TestMarkMarksActive(t *testing.T) {
	fs := fakes{}
	var buf bytes.Buffer
	install(t, fs.factory, &buf)

	Mark(context.Background(), cfgFor("AKIA1"), "eu-west-1", ScopeGlobal)

	for scope, region := range map[string]string{"eu-west-1": "eu-west-1", ScopeGlobal: ControlRegion} {
		it := item(t, fs[region], scope)
		if attr(it, "state") != string(lifecycle.StateActive) || attr(it, "epoch") != "1" {
			t.Errorf("%s in %s: state %q epoch %q, want ACTIVE at 1", scope, region, attr(it, "state"), attr(it, "epoch"))
		}
	}
	if len(fs) != 2 {
		t.Errorf("tables touched in %d regions, want 2 (eu-west-1 and %s)", len(fs), ControlRegion)
	}
	if strings.Contains(buf.String(), "warning") {
		t.Errorf("a successful mark warned: %s", buf.String())
	}
}

// The same identity and scope within the hour costs no second write; another
// identity, or another scope, does.
func TestMarkCaches(t *testing.T) {
	fs := fakes{}
	install(t, fs.factory, &bytes.Buffer{})
	ctx := context.Background()

	Mark(ctx, cfgFor("AKIA1"), "us-east-2")
	// The first mark's write is tried twice: before and after creating the table.
	base := fs["us-east-2"].Calls("TransactWriteItems")
	Mark(ctx, cfgFor("AKIA1"), "us-east-2")
	if n := fs["us-east-2"].Calls("TransactWriteItems"); n != base {
		t.Errorf("a second mark of one scope by one identity made %d more writes, want 0", n-base)
	}
	Mark(ctx, cfgFor("AKIA2"), "us-east-2")
	if n := fs["us-east-2"].Calls("TransactWriteItems"); n != base+1 {
		t.Errorf("another identity's mark made %d more writes, want 1", n-base)
	}
	std.mu.Lock()
	std.now = func() time.Time { return testNow.Add(cacheFor + time.Minute) }
	std.mu.Unlock()
	Mark(ctx, cfgFor("AKIA1"), "us-east-2")
	if n := fs["us-east-2"].Calls("TransactWriteItems"); n != base+2 {
		t.Errorf("a mark after the cache expired made %d more writes, want 2 in all", n-base)
	}
}

// A refused identity prints nothing the user sees: a user without the lease
// actions is the normal case, and each CLI invocation is a new process, so
// even a once-per-process warning would be one on every launch. It logs one
// diagnostic line naming what is missing, is not asked again, and the call
// returns normally every time, so the launch goes on.
func TestMarkDeniedIsSilentLogsOnceAndContinues(t *testing.T) {
	denied := lifecycletest.New()
	denied.Err = func(string, any) error {
		return &smithy.GenericAPIError{Code: "AccessDeniedException", Message: "not authorized to perform dynamodb:DescribeTable"}
	}
	calls := 0
	var buf bytes.Buffer
	debug := install(t, func(aws.Config, string) (lifecycle.API, error) { calls++; return denied, nil }, &buf)

	for i := 0; i < 3; i++ {
		Mark(context.Background(), cfgFor("AKIA1"), "us-east-1", ScopeGlobal)
	}
	if buf.Len() != 0 {
		t.Fatalf("a denied mark printed to the user:\n%s", buf.String())
	}
	log := debug.String()
	if n := strings.Count(log, "could not mark spawn active"); n != 1 {
		t.Fatalf("%d diagnostic lines, want exactly 1:\n%s", n, log)
	}
	// Since spawn#1743 it no longer says the account is never torn down: a
	// scope another identity marked is judged, and torn down once idle.
	for _, want := range append([]string{lifecycle.TableName, "not fenced from a teardown", "torn down once idle", "spawn doctor",
		TableARNPattern, UserPolicy, "spawn setup-account"}, RequiredActions...) {
		if !strings.Contains(log, want) {
			t.Errorf("the diagnostic line does not say %q:\n%s", want, log)
		}
	}
	if strings.Contains(log, "never tears it down") {
		t.Errorf("the diagnostic line promises the account is never torn down:\n%s", log)
	}
	if calls != 1 {
		t.Errorf("the lease client was built %d times; a refused identity must not be asked again", calls)
	}
}

// A passing failure (throttling) is also silent and logged once, but does
// not stop the next mark from trying.
func TestMarkTransientFailureIsSilent(t *testing.T) {
	f := lifecycletest.New()
	fail := true
	f.Err = func(string, any) error {
		if fail {
			return &smithy.GenericAPIError{Code: "ThrottlingException", Message: "slow down"}
		}
		return nil
	}
	var buf bytes.Buffer
	debug := install(t, func(aws.Config, string) (lifecycle.API, error) { return f, nil }, &buf)
	Mark(context.Background(), cfgFor("AKIA1"), "us-east-1")
	Mark(context.Background(), cfgFor("AKIA1"), "us-east-1")
	fail = false
	Mark(context.Background(), cfgFor("AKIA1"), "us-east-1")
	if buf.Len() != 0 {
		t.Errorf("a failed mark printed to the user:\n%s", buf.String())
	}
	if n := strings.Count(debug.String(), "could not mark spawn active"); n != 1 {
		t.Errorf("%d diagnostic lines, want 1:\n%s", n, debug.String())
	}
	if it := item(t, f, "us-east-1"); attr(it, "state") != string(lifecycle.StateActive) {
		t.Errorf("after the throttling cleared, state %q, want ACTIVE", attr(it, "state"))
	}
}

// In a test binary the default factory never reaches AWS: a test gets marks
// only by installing a Factory.
func TestDefaultFactoryRefusesInTests(t *testing.T) {
	if _, err := defaultFactory(cfgFor("AKIA1"), "us-east-1"); err != errInTest {
		t.Fatalf("defaultFactory in a test binary: %v, want errInTest", err)
	}
	var buf bytes.Buffer
	restore := Override(defaultFactory, &buf, func(string, ...any) {})
	defer restore()
	Mark(context.Background(), cfgFor("AKIA1"), "us-east-1")
	if buf.Len() != 0 {
		t.Errorf("the test-binary no-op printed %q", buf.String())
	}
}

// Nothing is marked in spore.host's infra account: no idle teardown runs
// there, so a mark would only leave a lifecycle table beside the service.
func TestMarkSkipsTheInfraAccount(t *testing.T) {
	fs := fakes{}
	var buf bytes.Buffer
	install(t, fs.factory, &buf)
	std.mu.Lock()
	prev := std.accountOf
	std.accountOf = func(context.Context, aws.Config) (caller, error) {
		return caller{account: footprintspawn.InfraAccountID}, nil
	}
	std.mu.Unlock()
	t.Cleanup(func() { std.mu.Lock(); std.accountOf = prev; std.mu.Unlock() })

	Mark(context.Background(), cfgFor("AKIA1"), "us-east-1", ScopeGlobal)
	if len(fs) != 0 || buf.Len() != 0 {
		t.Errorf("marked in the infra account: tables in %d regions, output %q", len(fs), buf.String())
	}
}

// A long wait for a teardown is the one thing a user sees, and only past
// waitNotice, counted per scope. The tables being created on a first mark of
// many regions are waits too, which together pass waitNotice: they are only
// logged, and say nothing of a teardown, which there is not (spawn#1726
// review: a first `spawn pipeline launch` in a self-hosted account, its
// stages in five regions).
func TestMarkSaysWhenItWaitsLong(t *testing.T) {
	ctx := context.Background()
	t.Run("tables being created", func(t *testing.T) {
		fs := fakes{}
		var buf bytes.Buffer
		debug := install(t, func(_ aws.Config, region string) (lifecycle.API, error) {
			f, ok := fs[region]
			if !ok {
				f = lifecycletest.New()
				f.CreateDelay = 4
				fs[region] = f
			}
			return f, nil
		}, &buf)
		var slept time.Duration
		std.mu.Lock()
		std.sleep = func(_ context.Context, d time.Duration) error { slept += d; return nil }
		std.mu.Unlock()
		regions := []string{"ap-south-1", "eu-central-1", "eu-west-1", "us-east-1", "us-west-2"}
		if err := Mark(ctx, cfgFor("AKIA1"), append(regions, ScopeGlobal)...); err != nil {
			t.Fatal(err)
		}
		if slept < waitNotice {
			t.Fatalf("the tables took %s together; the test wants more than waitNotice (%s)", slept, waitNotice)
		}
		if buf.Len() != 0 {
			t.Errorf("tables being created printed to the user: %q", buf.String())
		}
		if !strings.Contains(debug.String(), "waiting on the") || strings.Contains(debug.String(), "teardown") {
			t.Errorf("the table waits were not logged as such: %q", debug.String())
		}
		for _, r := range regions {
			if got := attr(item(t, fs[r], r), "state"); got != "ACTIVE" {
				t.Errorf("%s: state %q, want ACTIVE", r, got)
			}
		}
	})
	t.Run("a teardown holding the lease", func(t *testing.T) {
		f := lifecycletest.New()
		holdLease(t, f, "us-east-1")
		var buf bytes.Buffer
		debug := install(t, func(aws.Config, string) (lifecycle.API, error) { return f, nil }, &buf)
		if err := Mark(ctx, cfgFor("AKIA1"), "us-east-1"); !errors.Is(err, ErrTeardownRunning) {
			t.Fatalf("mark: %v, want ErrTeardownRunning", err)
		}
		if n := strings.Count(buf.String(), "waiting for spawn's teardown lease in us-east-1"); n != 1 {
			t.Errorf("a long wait for a teardown said so %d times, want once: %q", n, buf.String())
		}
		if !strings.Contains(debug.String(), "waiting on a teardown in us-east-1 (it holds the lease)") {
			t.Errorf("the wait was not logged: %q", debug.String())
		}
	})
}

// Probe (spawn doctor) tells a usable table from a refused one and an absent
// one, and writes nothing.
func TestProbe(t *testing.T) {
	ctx := context.Background()
	f := lifecycletest.New()
	if err := Probe(ctx, f); !errors.Is(err, ErrNoTable) {
		t.Fatalf("no table: %v, want ErrNoTable", err)
	}
	c, err := lifecycle.New(lifecycle.Options{DynamoDB: func(string) (lifecycle.API, error) { return f, nil },
		Sleep: func(context.Context, time.Duration) error { return nil }})
	if err != nil {
		t.Fatal(err)
	}
	if err := c.MarkActive(ctx, Tool, "us-east-1"); err != nil {
		t.Fatal(err)
	}
	before := len(f.Keys(lifecycle.TableName))
	if err := Probe(ctx, f); err != nil {
		t.Fatalf("a usable table: %v", err)
	}
	if after := len(f.Keys(lifecycle.TableName)); after != before {
		t.Errorf("the probe wrote an item (%d -> %d keys): it would keep the table from ever closing", before, after)
	}
	// A refusal of either item action of the mark's transaction is a refusal
	// of the probe, the way IAM refuses the mark itself (spawn#1672): an
	// identity granted UpdateItem but not ConditionCheckItem can mark nothing.
	for _, denied := range []string{"dynamodb:UpdateItem", "dynamodb:ConditionCheckItem"} {
		f.Err = denyItemAction(denied)
		err := Probe(ctx, f)
		if err == nil || errors.Is(err, ErrNoTable) || !strings.Contains(err.Error(), "not authorized to perform: "+denied) {
			t.Errorf("%s refused: %v, want that refusal", denied, err)
		}
		f.Err = nil
		marked := lifecycletest.New()
		if err := lifecycleClient(t, marked).MarkActive(ctx, Tool, "us-east-1"); err != nil {
			t.Fatal(err)
		}
		marked.Err = denyItemAction(denied)
		if err := lifecycleClient(t, marked).MarkActive(ctx, Tool, "us-east-1"); err == nil {
			t.Errorf("MarkActive with %s refused succeeded, so this model of IAM is not what the mark needs", denied)
		}
	}
	if after := len(f.Keys(lifecycle.TableName)); after != before {
		t.Errorf("a refused probe wrote an item (%d -> %d keys)", before, after)
	}
}

func lifecycleClient(t *testing.T, f *lifecycletest.Fake) *lifecycle.Client {
	t.Helper()
	c, err := lifecycle.New(lifecycle.Options{DynamoDB: func(string) (lifecycle.API, error) { return f, nil },
		Sleep: func(context.Context, time.Duration) error { return nil }})
	if err != nil {
		t.Fatal(err)
	}
	return c
}

// denyItemAction models IAM refusing one DynamoDB item action: the single
// call of that name, or any transaction holding an item of that kind, which
// DynamoDB authorizes per item action and refuses whole.
func denyItemAction(action string) func(op string, in any) error {
	refuse := &smithy.GenericAPIError{Code: "AccessDeniedException",
		Message: "User: arn:aws:sts::123456789012:assumed-role/r/s is not authorized to perform: " + action +
			" on resource: arn:aws:dynamodb:us-east-1:123456789012:table/" + lifecycle.TableName}
	return func(op string, in any) error {
		if "dynamodb:"+op == action {
			return refuse
		}
		tx, ok := in.(*dynamodb.TransactWriteItemsInput)
		if !ok {
			return nil
		}
		for _, ti := range tx.TransactItems {
			for kind, set := range map[string]bool{
				"dynamodb:ConditionCheckItem": ti.ConditionCheck != nil,
				"dynamodb:PutItem":            ti.Put != nil,
				"dynamodb:UpdateItem":         ti.Update != nil,
				"dynamodb:DeleteItem":         ti.Delete != nil,
			} {
				if set && kind == action {
					return refuse
				}
			}
		}
		return nil
	}
}

// Probe passes only on its own cancellation: every reason is its never-true
// conditions failing (ConditionalCheckFailed) or an item not reached (None).
// Any other reason (a throttle, a conflicting transaction) proves nothing,
// and is ErrInconclusive rather than a pass or a refusal.
func TestProbeAcceptsOnlyItsOwnCancellation(t *testing.T) {
	ctx := context.Background()
	f := lifecycletest.New()
	if err := lifecycleClient(t, f).MarkActive(ctx, Tool, "us-east-1"); err != nil {
		t.Fatal(err)
	}
	cancel := func(codes ...string) error {
		rs := make([]types.CancellationReason, len(codes))
		for i, c := range codes {
			rs[i] = types.CancellationReason{Code: aws.String(c)}
		}
		return &types.TransactionCanceledException{Message: aws.String("Transaction cancelled"), CancellationReasons: rs}
	}
	for _, tc := range []struct {
		codes []string
		pass  bool
	}{
		{[]string{"ConditionalCheckFailed", "ConditionalCheckFailed"}, true},
		{[]string{"ConditionalCheckFailed", "None"}, true},
		{[]string{"None", "ConditionalCheckFailed"}, true},
		{[]string{"ThrottlingError", "None"}, false},
		{[]string{"ConditionalCheckFailed", "TransactionConflict"}, false},
		{[]string{"None", "None"}, false},
		{nil, false},
	} {
		err := cancel(tc.codes...)
		f.Err = func(op string, _ any) error {
			if op == "TransactWriteItems" {
				return err
			}
			return nil
		}
		got := Probe(ctx, f)
		switch {
		case tc.pass && got != nil:
			t.Errorf("cancelled for %v: %v, want a pass", tc.codes, got)
		case !tc.pass && !errors.Is(got, ErrInconclusive):
			t.Errorf("cancelled for %v: %v, want ErrInconclusive", tc.codes, got)
		}
	}
}

// Outside the aws partition, ScopeGlobal's table (ControlRegion, us-east-1)
// cannot be reached, so Mark does not try it. Trying was worse than useless:
// the endpoint refuses the credentials, a refusal stops every later mark in
// the process, and the regional mark after it never ran (spawn#1672).
func TestMarkSkipsTheGlobalScopeOutsideTheAWSPartition(t *testing.T) {
	fs := fakes{}
	unreachable := lifecycletest.New()
	unreachable.Err = func(string, any) error {
		return &smithy.GenericAPIError{Code: "UnrecognizedClientException", Message: "The security token included in the request is invalid."}
	}
	fs[ControlRegion] = unreachable
	debug := install(t, fs.factory, &bytes.Buffer{})
	gov := cfgFor("AKIAGOV")
	gov.Region = "us-gov-west-1"

	Mark(context.Background(), gov, ScopeGlobal, "us-gov-west-1")

	if n := unreachable.Calls("TransactWriteItems") + unreachable.Calls("DescribeTable"); n != 0 {
		t.Errorf("Mark called the %s table %d times from GovCloud credentials, want none", ControlRegion, n)
	}
	it := item(t, fs["us-gov-west-1"], "us-gov-west-1")
	if attr(it, "state") != string(lifecycle.StateActive) {
		t.Errorf("the regional scope was not marked: %v", it)
	}
	if !strings.Contains(debug.String(), "not marking the global scope") {
		t.Errorf("the skip left no diagnostic line: %q", debug.String())
	}
}

// A refusal of one table refuses that table only (spawn#1672). An SCP that
// denies us-east-1 refuses the global scope's table, which IAM creates mark
// first; every other region must still be marked, in the same mark and in
// later ones, and the refused table must not be asked again.
func TestMarkARefusedTableDoesNotStopOtherRegions(t *testing.T) {
	fs := fakes{}
	denied := lifecycletest.New()
	denied.Err = func(string, any) error {
		return &smithy.GenericAPIError{Code: "AccessDeniedException",
			Message: "with an explicit deny in a service control policy"}
	}
	fs[ControlRegion] = denied
	install(t, fs.factory, &bytes.Buffer{})
	ctx := context.Background()
	cfg := cfgFor("AKIASCP")

	Mark(ctx, cfg, ScopeGlobal, "eu-west-1")
	Mark(ctx, cfg, "eu-west-2")
	before := denied.Calls("TransactWriteItems") + denied.Calls("DescribeTable")
	Mark(ctx, cfg, ScopeGlobal, "eu-central-1")

	for _, region := range []string{"eu-west-1", "eu-west-2", "eu-central-1"} {
		if it := item(t, fs[region], region); attr(it, "state") != string(lifecycle.StateActive) {
			t.Errorf("%s was not marked after the %s table was refused: %v", region, ControlRegion, it)
		}
	}
	if after := denied.Calls("TransactWriteItems") + denied.Calls("DescribeTable"); after != before {
		t.Errorf("the refused %s table was asked again (%d more calls)", ControlRegion, after-before)
	}
}

// With no region configured, the partition comes from the mark's regional
// scopes, and else from the caller's ARN: a GovCloud user with no default
// region must not have the global mark sent to us-east-1 (spawn#1672).
func TestMarkInfersThePartitionWithoutARegion(t *testing.T) {
	ctx := context.Background()
	unreachable := func() *lifecycletest.Fake {
		f := lifecycletest.New()
		f.Err = func(string, any) error {
			return &smithy.GenericAPIError{Code: "UnrecognizedClientException", Message: "The security token included in the request is invalid."}
		}
		return f
	}
	t.Run("from the regional scopes", func(t *testing.T) {
		fs := fakes{ControlRegion: unreachable()}
		install(t, fs.factory, &bytes.Buffer{})
		cfg := cfgFor("AKIAGOV1")
		cfg.Region = ""
		Mark(ctx, cfg, ScopeGlobal, "us-gov-east-1")
		if n := fs[ControlRegion].Calls("TransactWriteItems") + fs[ControlRegion].Calls("DescribeTable"); n != 0 {
			t.Errorf("the global mark went to %s %d times", ControlRegion, n)
		}
		if it := item(t, fs["us-gov-east-1"], "us-gov-east-1"); attr(it, "state") != string(lifecycle.StateActive) {
			t.Errorf("the GovCloud region was not marked: %v", it)
		}
	})
	t.Run("from the caller's ARN", func(t *testing.T) {
		fs := fakes{ControlRegion: unreachable()}
		install(t, fs.factory, &bytes.Buffer{})
		std.mu.Lock()
		std.accountOf = func(context.Context, aws.Config) (caller, error) {
			return caller{account: "123456789012", partition: arnPartition("arn:aws-us-gov:sts::123456789012:assumed-role/r/s")}, nil
		}
		std.mu.Unlock()
		t.Cleanup(func() { std.mu.Lock(); std.accountOf = defaultAccountOf; std.mu.Unlock() })
		cfg := cfgFor("AKIAGOV2")
		cfg.Region = ""
		Mark(ctx, cfg, ScopeGlobal)
		if n := fs[ControlRegion].Calls("TransactWriteItems") + fs[ControlRegion].Calls("DescribeTable"); n != 0 {
			t.Errorf("the global mark went to %s %d times", ControlRegion, n)
		}
	})
	t.Run("unknown: tried", func(t *testing.T) {
		fs := fakes{}
		install(t, fs.factory, &bytes.Buffer{})
		cfg := cfgFor("AKIAANY")
		cfg.Region = ""
		Mark(ctx, cfg, ScopeGlobal)
		if it := item(t, fs[ControlRegion], ScopeGlobal); attr(it, "state") != string(lifecycle.StateActive) {
			t.Errorf("with nothing to say the partition, the global scope was not marked: %v", it)
		}
	})
}

func TestArnPartition(t *testing.T) {
	for in, want := range map[string]string{
		"arn:aws:sts::123456789012:assumed-role/r/s":        "aws",
		"arn:aws-us-gov:sts::123456789012:assumed-role/r/s": "aws-us-gov",
		"arn:aws-cn:iam::123456789012:user/u":               "aws-cn",
		"":                                                  "",
		"not-an-arn":                                        "",
	} {
		if got := arnPartition(in); got != want {
			t.Errorf("arnPartition(%q) = %q, want %q", in, got, want)
		}
	}
}

// Probe calls a failure a refusal only when it is one (AccessDenied, the
// credential errors). A throttle, a 5xx, a timeout, or a table being created
// or deleted proves nothing about the identity and is ErrInconclusive, so
// doctor does not send an administrator to attach a policy (spawn#1672).
func TestProbeCallsOnlyARefusalARefusal(t *testing.T) {
	ctx := context.Background()
	newTable := func(t *testing.T) *lifecycletest.Fake {
		t.Helper()
		f := lifecycletest.New()
		if err := lifecycleClient(t, f).MarkActive(ctx, Tool, "us-east-1"); err != nil {
			t.Fatal(err)
		}
		return f
	}
	failOn := func(f *lifecycletest.Fake, op string, err error) *lifecycletest.Fake {
		f.Err = func(o string, _ any) error {
			if o == op {
				return err
			}
			return nil
		}
		return f
	}
	api := func(code string) error { return &smithy.GenericAPIError{Code: code, Message: code} }
	creating := lifecycletest.New()
	if err := lifecycleClient(t, creating).MarkActive(ctx, Tool, "us-east-1"); err != nil {
		t.Fatal(err)
	}
	creating.SetStatus(lifecycle.TableName, types.TableStatusCreating, 100)

	for _, tc := range []struct {
		name    string
		f       *lifecycletest.Fake
		refusal bool
	}{
		{"DescribeTable refused", failOn(newTable(t), "DescribeTable", api("AccessDeniedException")), true},
		{"DescribeTable throttled", failOn(newTable(t), "DescribeTable", api("ThrottlingException")), false},
		{"DescribeTable timed out", failOn(newTable(t), "DescribeTable", context.DeadlineExceeded), false},
		{"transaction refused", failOn(newTable(t), "TransactWriteItems", api("AccessDeniedException")), true},
		{"transaction with expired credentials", failOn(newTable(t), "TransactWriteItems", api("ExpiredTokenException")), true},
		{"transaction 5xx", failOn(newTable(t), "TransactWriteItems", api("InternalServerError")), false},
		{"table gone between the calls", failOn(newTable(t), "TransactWriteItems", &types.ResourceNotFoundException{Message: aws.String("gone")}), false},
		{"table being created", creating, false},
	} {
		err := Probe(ctx, tc.f)
		switch {
		case err == nil:
			t.Errorf("%s: passed", tc.name)
		case tc.refusal && errors.Is(err, ErrInconclusive):
			t.Errorf("%s: %v, want a refusal", tc.name, err)
		case !tc.refusal && !errors.Is(err, ErrInconclusive):
			t.Errorf("%s: %v, want ErrInconclusive", tc.name, err)
		}
	}
}

// TableAbsent is true only when DescribeTable answers ResourceNotFound
// (spawn#1804): a table in any state is there, so a teardown never counts one
// it did not create as its own, and a DescribeTable that fails otherwise is
// its error, never an absence.
func TestTableAbsentOnlyWhenDescribeTableFindsNone(t *testing.T) {
	ctx := context.Background()
	table := func(t *testing.T, status types.TableStatus) *lifecycletest.Fake {
		t.Helper()
		f := lifecycletest.New()
		if err := lifecycleClient(t, f).MarkActive(ctx, Tool, "us-east-1"); err != nil {
			t.Fatal(err)
		}
		if status != "" {
			f.SetStatus(lifecycle.TableName, status, 100)
		}
		return f
	}
	denied := &smithy.GenericAPIError{Code: "AccessDeniedException", Message: "AccessDeniedException"}
	refused := lifecycletest.New()
	refused.Err = func(op string, _ any) error {
		if op == "DescribeTable" {
			return denied
		}
		return nil
	}
	for _, tc := range []struct {
		name   string
		f      *lifecycletest.Fake
		absent bool
		err    error
	}{
		{"no table", lifecycletest.New(), true, nil},
		{"ACTIVE", table(t, ""), false, nil},
		{"CREATING", table(t, types.TableStatusCreating), false, nil},
		{"UPDATING", table(t, types.TableStatusUpdating), false, nil},
		{"DELETING", table(t, types.TableStatusDeleting), false, nil},
		{"DescribeTable refused", refused, false, denied},
	} {
		absent, err := TableAbsent(ctx, tc.f)
		if absent != tc.absent || !errors.Is(err, tc.err) {
			t.Errorf("%s: absent %v, %v; want %v, %v", tc.name, absent, err, tc.absent, tc.err)
		}
	}
}

func TestGlobalReachable(t *testing.T) {
	for region, want := range map[string]bool{
		"us-east-1": true, "eu-west-2": true, "ap-southeast-4": true, "il-central-1": true, "mx-central-1": true,
		"":              true, // unknown: as Mark has always treated it
		"us-gov-west-1": false, "cn-north-1": false, "us-iso-east-1": false, "us-isob-east-1": false,
		"eu-isoe-west-1": false, "us-isof-south-1": false, "eusc-de-east-1": false,
	} {
		if got := GlobalReachable(region); got != want {
			t.Errorf("GlobalReachable(%q) = %v, want %v", region, got, want)
		}
	}
}

// UserPolicy grants what the mark needs, what the verdict read needs and what
// a teardown's close of the table it created needs, and nothing else
// (spawn#1666, spawn#1804).
func TestUserActionsAreTheMarkTheVerdictReadAndTheTableClose(t *testing.T) {
	got := UserActions()
	want := append(append(append([]string{}, RequiredActions...), VerdictReadActions...), TableCloseActions...)
	if len(got) != len(want) {
		t.Fatalf("UserActions %v, want %v", got, want)
	}
	have := map[string]bool{}
	for i, a := range got {
		have[a] = true
		if i > 0 && got[i-1] >= a {
			t.Errorf("UserActions is not sorted and unique: %v", got)
		}
	}
	for _, a := range want {
		if !have[a] {
			t.Errorf("UserActions lacks %s", a)
		}
	}
}

// A mark that a teardown holding the lease made give up is its own line
// (spawn#1705, after spawn-ts#145): it names the teardown and its heartbeat,
// and says the create is refused, which is not what a refusal of the
// caller's identity means.
// So is a mark the table's deletion made give up. Each kind of failure is
// logged once per table region, so a later failure of another kind is never
// silent.
func TestMarkReportsEachKindOfFailureOncePerRegion(t *testing.T) {
	ctx := context.Background()
	f := lifecycletest.New()
	// The reaper's clock starts a mark bound before testNow, so the scope's
	// MarkActive has aged out when it claims at testNow: a claim refuses a
	// MarkActive younger than the bound (libs v0.58.0).
	reaperNow := testNow.Add(-lifecycle.DefaultMarkBound)
	reaper, err := lifecycle.New(lifecycle.Options{DynamoDB: func(string) (lifecycle.API, error) { return f, nil },
		Owner: "spawn-ttl-reaper", Now: func() time.Time { return reaperNow }, Sleep: func(context.Context, time.Duration) error { return nil }})
	if err != nil {
		t.Fatal(err)
	}
	// A teardown holds spawn's us-east-1 lease, claimed at testNow.
	if err := reaper.MarkActive(ctx, Tool, "us-east-1"); err != nil {
		t.Fatal(err)
	}
	reaperNow = testNow
	it, _, err := reaper.Observe(ctx, Tool, "us-east-1", false)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := reaper.ClaimIfUnchanged(ctx, Tool, "us-east-1", 0, lifecycle.ExpectOf(it, true)); err != nil {
		t.Fatal(err)
	}

	var buf bytes.Buffer
	debug := install(t, func(aws.Config, string) (lifecycle.API, error) { return f, nil }, &buf)
	Mark(ctx, cfgFor("AKIA1"), "us-east-1")
	Mark(ctx, cfgFor("AKIA1"), "us-east-1") // the same kind, the same table: no second line
	log := debug.String()
	for _, want := range []string{
		"lifecyclemark: a teardown is running in us-east-1 right now: it holds spawn's lifecycle lease (spawn-ttl-reaper, heartbeat 2026-11-16T12:00:00Z), " +
			"and this mark gave up after waiting 10m0s.",
		"The create is refused, as that teardown may delete",
		"(DynamoDB table " + lifecycle.TableName + " in us-east-1)",
	} {
		if !strings.Contains(log, want) {
			t.Errorf("the teardown line does not say %q:\n%s", want, log)
		}
	}
	if n := strings.Count(log, "a teardown is running"); n != 1 {
		t.Errorf("%d teardown lines for two marks of one table, want 1:\n%s", n, log)
	}
	if strings.Contains(log, "could not mark spawn active") || strings.Contains(log, UserPolicy) {
		t.Errorf("a teardown holding the lease was reported as a refusal:\n%s", log)
	}

	// Another kind in the same table is logged too.
	f.Err = func(string, any) error {
		return &smithy.GenericAPIError{Code: "ThrottlingException", Message: "slow down"}
	}
	Mark(ctx, cfgFor("AKIA1"), "us-east-1")
	if n := strings.Count(debug.String(), "could not mark spawn active in us-east-1: "); n != 1 {
		t.Errorf("a throttle after the teardown: %d lines, want 1:\n%s", n, debug.String())
	}
	f.Err = nil

	// The table being deleted, in another region, is its own line.
	closing := lifecycletest.New()
	if err := lifecycleClient(t, closing).MarkActive(ctx, Tool, "eu-west-1"); err != nil {
		t.Fatal(err)
	}
	if err := closing.PutRaw(lifecycle.TableName, map[string]types.AttributeValue{
		"pk": &types.AttributeValueMemberS{Value: lifecycle.SentinelKey}, "token": &types.AttributeValueMemberS{Value: "closer"},
		"since": &types.AttributeValueMemberS{Value: testNow.Format("2006-01-02T15:04:05.000Z")},
	}); err != nil {
		t.Fatal(err)
	}
	restore := Override(func(_ aws.Config, region string) (lifecycle.API, error) {
		if region == "eu-west-1" {
			return closing, nil
		}
		return f, nil
	}, nil, nil)
	defer restore()
	std.mu.Lock()
	std.now = func() time.Time { return testNow }
	std.sleep = func(context.Context, time.Duration) error { return nil }
	std.debugf = func(format string, args ...any) { fmt.Fprintf(debug, format+"\n", args...) }
	std.mu.Unlock()
	Mark(ctx, cfgFor("AKIA1"), "eu-west-1")
	if !strings.Contains(debug.String(), "lifecyclemark: a teardown is deleting the lifecycle table for eu-west-1 right now") {
		t.Errorf("no line for the table being deleted:\n%s", debug.String())
	}
	if buf.Len() == 0 || strings.Contains(buf.String(), "lifecyclemark:") {
		t.Errorf("the user saw %q: want only the long-wait notice, never the diagnostic line", buf.String())
	}
}

// holdLease has a teardown (the reaper) claim spawn's lease in scope on f at
// testNow, as the account-idle sweep does, and returns the lease.
func holdLease(t *testing.T, f *lifecycletest.Fake, scope string) *lifecycle.Lease {
	t.Helper()
	ctx := context.Background()
	// The reaper's clock starts a mark bound before testNow, so the scope's
	// MarkActive has aged out when it claims at testNow (libs v0.58.0).
	reaperNow := testNow.Add(-lifecycle.DefaultMarkBound)
	reaper, err := lifecycle.New(lifecycle.Options{DynamoDB: func(string) (lifecycle.API, error) { return f, nil },
		ControlRegion: ControlRegion, Owner: "spawn-ttl-reaper", Now: func() time.Time { return reaperNow },
		Sleep: func(context.Context, time.Duration) error { return nil }})
	if err != nil {
		t.Fatal(err)
	}
	if err := reaper.MarkActive(ctx, Tool, scope); err != nil {
		t.Fatal(err)
	}
	reaperNow = testNow
	it, _, err := reaper.Observe(ctx, Tool, scope, false)
	if err != nil {
		t.Fatal(err)
	}
	l, err := reaper.ClaimIfUnchanged(ctx, Tool, scope, 0, lifecycle.ExpectOf(it, true))
	if err != nil {
		t.Fatal(err)
	}
	return l
}

// A teardown that holds the lease all through a mark's wait fails the mark
// (spawn#1726): the caller must not create while it runs. A later mark of
// the same scope in the same process does not wait for it again: it
// fails at once with the same error while the teardown holds the lease, and
// marks as usual once the teardown has finished.
func TestMarkWaitsForATeardownOnceAndFailsAtOnceAfter(t *testing.T) {
	ctx := context.Background()
	f := lifecycletest.New()
	lease := holdLease(t, f, "us-east-1")
	var buf bytes.Buffer
	debug := install(t, func(aws.Config, string) (lifecycle.API, error) { return f, nil }, &buf)
	sleeps := 0
	std.mu.Lock()
	std.sleep = func(context.Context, time.Duration) error { sleeps++; return nil }
	std.mu.Unlock()

	err := Mark(ctx, cfgFor("AKIA1"), "us-east-1", ScopeGlobal)
	if !errors.Is(err, ErrTeardownRunning) {
		t.Fatalf("a mark a teardown held all through its wait: %v, want ErrTeardownRunning", err)
	}
	for _, want := range []string{
		"a teardown is running in us-east-1: it holds spawn's lifecycle lease (spawn-ttl-reaper, heartbeat 2026-11-16T12:00:00Z), " +
			"and spawn waited 10m0s for it.",
		"spawn will not create anything in us-east-1 while the teardown runs, as it may delete what spawn creates",
	} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q does not say %q", err, want)
		}
	}
	first := sleeps
	if first == 0 {
		t.Fatal("the first mark did not wait: the test wants it to wait out the teardown")
	}
	if f.Item(lifecycle.TableName, lifecycle.ItemKey(Tool, ScopeGlobal)) != nil {
		t.Error("the global scope was marked after the regional mark failed: the create is refused, so nothing else is marked")
	}

	again := Mark(ctx, cfgFor("AKIA1"), "us-east-1")
	if again == nil || again.Error() != err.Error() || !errors.Is(again, ErrTeardownRunning) {
		t.Errorf("the second mark of the held scope: %v, want the first's error, %v", again, err)
	}
	if sleeps != first {
		t.Errorf("the second mark of the held scope waited again (%d sleeps after %d): a process waits once per scope", sleeps, first)
	}
	if n := strings.Count(debug.String(), "a teardown is running"); n != 1 {
		t.Errorf("%d teardown lines for two marks of one scope, want 1:\n%s", n, debug.String())
	}

	// Other credentials have not waited for it: they wait for themselves.
	if err := Mark(ctx, cfgFor("AKIA2"), "us-east-1"); !errors.Is(err, ErrTeardownRunning) || sleeps == first {
		t.Errorf("other credentials: %v after %d sleeps (first %d), want their own wait and the same refusal", err, sleeps, first)
	}

	// The teardown finishes: the next mark marks, and does not wait.
	if err := lease.Release(ctx); err != nil {
		t.Fatal(err)
	}
	before := sleeps
	if err := Mark(ctx, cfgFor("AKIA1"), "us-east-1"); err != nil {
		t.Fatalf("a mark once the teardown has finished: %v", err)
	}
	if sleeps != before {
		t.Errorf("the mark after the teardown waited (%d sleeps)", sleeps-before)
	}
	if got := attr(item(t, f, "us-east-1"), "state"); got != "ACTIVE" {
		t.Errorf("state %q after the teardown finished, want ACTIVE", got)
	}
}

// A teardown deleting a region's table all through the wait fails the mark
// the same way, and a refusal of the caller's identity does not fail it.
func TestMarkFailsOnlyWhileATeardownRuns(t *testing.T) {
	ctx := context.Background()
	closing := lifecycletest.New()
	if err := lifecycleClient(t, closing).MarkActive(ctx, Tool, "eu-west-1"); err != nil {
		t.Fatal(err)
	}
	if err := closing.PutRaw(lifecycle.TableName, map[string]types.AttributeValue{
		"pk": &types.AttributeValueMemberS{Value: lifecycle.SentinelKey}, "token": &types.AttributeValueMemberS{Value: "closer"},
		"since": &types.AttributeValueMemberS{Value: testNow.Format("2006-01-02T15:04:05.000Z")},
	}); err != nil {
		t.Fatal(err)
	}
	denied := lifecycletest.New()
	denied.Err = func(string, any) error {
		return &smithy.GenericAPIError{Code: "AccessDeniedException", Message: "not authorized to perform: dynamodb:DescribeTable"}
	}
	var buf bytes.Buffer
	install(t, func(_ aws.Config, region string) (lifecycle.API, error) {
		if region == "eu-west-1" {
			return closing, nil
		}
		return denied, nil
	}, &buf)
	if err := Mark(ctx, cfgFor("AKIA1"), "us-west-2"); err != nil {
		t.Errorf("a refused mark failed the create: %v", err)
	}
	err := Mark(ctx, cfgFor("AKIA1"), "eu-west-1")
	if !errors.Is(err, ErrTeardownRunning) || !strings.Contains(err.Error(), "it is deleting spawn's lifecycle table there") {
		t.Errorf("a mark the table's deletion held all through its wait: %v, want ErrTeardownRunning saying so", err)
	}
}

// A teardown that held a scope finishes by deleting the table it emptied
// (CloseTableIfEmpty). The next mark of the scope finds no table, creates it
// and waits for it, as any first mark does, and marks: that wait is the
// table's, not a teardown's (spawn#1726 review, a). So does one whose write
// conflicts. Neither leaves the scope refused.
func TestMarkAfterATeardownWaitsForWhatIsNotATeardown(t *testing.T) {
	ctx := context.Background()
	for name, after := range map[string]func(t *testing.T, f *lifecycletest.Fake){
		"the teardown deleted the table": func(t *testing.T, f *lifecycletest.Fake) {
			if _, err := f.DeleteTable(ctx, &dynamodb.DeleteTableInput{TableName: aws.String(lifecycle.TableName)}); err != nil {
				t.Fatal(err)
			}
			f.CreateDelay = 3
		},
		"a write conflicts": func(t *testing.T, f *lifecycletest.Fake) {
			conflicts := 2
			f.Err = func(op string, _ any) error {
				if op != "TransactWriteItems" || conflicts == 0 {
					return nil
				}
				conflicts--
				return &types.TransactionCanceledException{Message: aws.String("conflict"), CancellationReasons: []types.CancellationReason{
					{Code: aws.String("None")}, {Code: aws.String("TransactionConflict")},
				}}
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := lifecycletest.New()
			lease := holdLease(t, f, "us-east-1")
			var buf bytes.Buffer
			install(t, func(aws.Config, string) (lifecycle.API, error) { return f, nil }, &buf)
			sleeps := 0
			std.mu.Lock()
			std.sleep = func(context.Context, time.Duration) error { sleeps++; return nil }
			std.mu.Unlock()
			if err := Mark(ctx, cfgFor("AKIA1"), "us-east-1"); !errors.Is(err, ErrTeardownRunning) {
				t.Fatalf("mark while the teardown runs: %v, want ErrTeardownRunning", err)
			}
			if err := lease.Release(ctx); err != nil {
				t.Fatal(err)
			}
			buf.Reset() // the first mark's wait was a teardown's, and said so
			after(t, f)
			before := sleeps
			if err := Mark(ctx, cfgFor("AKIA1"), "us-east-1"); err != nil {
				t.Fatalf("the next mark: %v, want it to wait as any mark does, and mark", err)
			}
			if sleeps == before {
				t.Error("the next mark did not wait: the test wants a wait that is not a teardown's")
			}
			if got := attr(item(t, f, "us-east-1"), "state"); got != "ACTIVE" {
				t.Errorf("state %q, want ACTIVE", got)
			}
			if f.Status(lifecycle.TableName) != types.TableStatusActive {
				t.Errorf("the table is %s, want ACTIVE", f.Status(lifecycle.TableName))
			}
			if buf.Len() != 0 {
				t.Errorf("printed %q", buf.String())
			}
		})
	}
}

// Once a teardown has held a scope, a later mark of it that fails for
// another reason is that failure: logged, nil, and the command goes on, as
// any mark's (spawn#1726 review, b). Only a teardown still in the way
// repeats the refusal.
func TestMarkAfterATeardownFailsOpenOnAnythingElse(t *testing.T) {
	ctx := context.Background()
	for name, fault := range map[string]error{
		"throttled":     &smithy.GenericAPIError{Code: "ThrottlingException", Message: "Rate exceeded"},
		"a server 5xx":  &smithy.GenericAPIError{Code: "InternalServerError", Message: "Internal server error", Fault: smithy.FaultServer},
		"access denied": &smithy.GenericAPIError{Code: "AccessDeniedException", Message: "not authorized to perform: dynamodb:TransactWriteItems"},
		"the network":   errors.New("dial tcp: lookup dynamodb.us-east-1.amazonaws.com: no such host"),
	} {
		t.Run(name, func(t *testing.T) {
			f := lifecycletest.New()
			lease := holdLease(t, f, "us-east-1")
			var buf bytes.Buffer
			debug := install(t, func(aws.Config, string) (lifecycle.API, error) { return f, nil }, &buf)
			first := Mark(ctx, cfgFor("AKIA1"), "us-east-1")
			if !errors.Is(first, ErrTeardownRunning) {
				t.Fatalf("mark while the teardown runs: %v, want ErrTeardownRunning", first)
			}
			if err := lease.Release(ctx); err != nil {
				t.Fatal(err)
			}
			buf.Reset() // the first mark's wait was a teardown's, and said so
			f.Err = func(string, any) error { return fault }
			if err := Mark(ctx, cfgFor("AKIA1"), "us-east-1"); err != nil {
				t.Errorf("a mark that failed for another reason: %v, want nil (logged, the command goes on)", err)
			}
			if buf.Len() != 0 {
				t.Errorf("printed %q", buf.String())
			}
			if strings.Count(debug.String(), "lifecyclemark:") < 2 {
				t.Errorf("the second failure was not logged: %q", debug.String())
			}
		})
	}
}

// spawn#1743: a launch marks the global scope whenever its instance runs on
// IAM spawn's teardown may delete, created or reused, and only then. The
// rule is the teardown's own (footprintspawn.Patterns), so every profile
// name a plan could delete is held to the global lease, and none other.
func TestLaunchScopes(t *testing.T) {
	for _, c := range []struct {
		profile string
		global  bool
	}{
		{"spored-instance-profile", true},                 // the shared default, reused by every plain launch
		{"spawn-instance-0123abcd", true},                 // a per-task role's profile
		{"spawn-instance-pool-0123abcd", true},            // a pool's workers
		{"spawn-instance-nested-0123abcd", true},          // a nested head, or a nested child naming its parent's
		{"", false},                                       // no profile: the instance runs with no IAM
		{"my-team-profile", false},                        // --instance-profile naming the user's own
		{"spored-instance-profile-copy", false},           // whole-name match only
		{"x-spawn-instance-abc", false},                   // likewise
		{"spawn-instance-", false},                        // the prefix alone is no spawn profile
		{"spored-instance-role", false},                   // a role's name, not a profile's
		{"SPORED-INSTANCE-PROFILE", true},                 // IAM names are unique regardless of case: this can only be spawn's
		{"lagotto-spawn-instance-abc", false},             // another tool's
		{"spawn-ttl-reaper-selfscan-role-profile", false}, // the reaper's own, which its stack or self-removal deletes
	} {
		got := LaunchScopes("eu-west-1", c.profile)
		want := []string{"eu-west-1"}
		if c.global {
			want = append(want, ScopeGlobal)
		}
		if strings.Join(got, ",") != strings.Join(want, ",") {
			t.Errorf("LaunchScopes(eu-west-1, %q) = %v, want %v", c.profile, got, want)
		}
		if UsesSpawnIAM(c.profile) != c.global {
			t.Errorf("UsesSpawnIAM(%q) = %t, want %t", c.profile, !c.global, c.global)
		}
	}
	// Every instance-profile pattern the teardown plans with is one a launch
	// marks the global scope for: a name each pattern matches is marked.
	n := 0
	for _, p := range footprintspawn.Patterns {
		if p.Type != footprintspawn.TypeInstanceProfile {
			continue
		}
		n++
		for _, name := range []string{"spored-instance-profile", "spawn-instance-x"} {
			if p.Pattern.MatchString(name) && !UsesSpawnIAM(name) {
				t.Errorf("the teardown may delete %q (%s), and a launch with it does not mark the global scope", name, p.Pattern)
			}
		}
	}
	if n == 0 {
		t.Fatal("footprintspawn.Patterns has no instance-profile pattern: the teardown deletes none, or the type was renamed")
	}
}
