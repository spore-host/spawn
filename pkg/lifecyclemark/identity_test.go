package lifecyclemark

import (
	"bytes"
	"context"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/smithy-go"
	"github.com/spore-host/libs/lifecycle"
	"github.com/spore-host/libs/lifecycle/lifecycletest"
)

// failing is a table that answers every call with code.
func failing(code string) *lifecycletest.Fake {
	f := lifecycletest.New()
	f.Err = func(string, any) error { return &smithy.GenericAPIError{Code: code, Message: code + " (fake)"} }
	return f
}

// calls is how many calls a table was asked, of the ones a mark makes.
func calls(f *lifecycletest.Fake) int {
	return f.Calls("TransactWriteItems") + f.Calls("DescribeTable") + f.Calls("CreateTable")
}

// keyOf is the access key cfg's credentials carry.
func keyOf(t *testing.T, cfg aws.Config) string {
	t.Helper()
	c, err := cfg.Credentials.Retrieve(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	return c.AccessKeyID
}

// byIdentity is an account where the identities in odd answer from their
// own tables, by region, and every other identity from fs.
func byIdentity(t *testing.T, fs fakes, odd map[string]fakes) Factory {
	return func(cfg aws.Config, region string) (lifecycle.API, error) {
		if own, ok := odd[keyOf(t, cfg)]; ok {
			if f, ok := own[region]; ok {
				return f, nil
			}
		}
		return fs.factory(cfg, region)
	}
}

// spawn#1682: a refusal is the identity's, not the process's. A process that
// marks with two identities (the CLI's credentials and a member account's,
// say) must not let the first one's refusal of a table stop the second's
// marks there; before, refused was keyed by the table's region alone. The
// refused identity is still not asked again.
func TestOneIdentitysRefusalDoesNotStopAnothersMarks(t *testing.T) {
	ctx := context.Background()
	fs := fakes{}
	denied := failing("AccessDeniedException")
	install(t, byIdentity(t, fs, map[string]fakes{"AKIADENIED": {ControlRegion: denied}}), &bytes.Buffer{})

	if err := Mark(ctx, cfgFor("AKIADENIED"), ScopeGlobal); err != nil {
		t.Fatal(err)
	}
	asked := calls(denied)
	if err := Mark(ctx, cfgFor("AKIAOTHER"), ScopeGlobal); err != nil {
		t.Fatal(err)
	}
	if it := item(t, fs[ControlRegion], ScopeGlobal); attr(it, "state") != string(lifecycle.StateActive) {
		t.Errorf("the other identity's global mark was not written after the first identity was refused: %v", it)
	}
	if err := Mark(ctx, cfgFor("AKIADENIED"), ScopeGlobal); err != nil {
		t.Fatal(err)
	}
	if n := calls(denied); n != asked {
		t.Errorf("the refused identity asked its refused table again (%d more calls)", n-asked)
	}
}

// Credentials AWS rejects outright (expired, or not signed as their key
// signs) are rejected by every table of the partition alike, so after one
// rejection no other table of it is asked with them, in the same mark or a
// later one (spawn#1682); another identity still marks. One diagnostic line
// says so, and does not send the user to a policy, which cannot help.
func TestRejectedCredentialsAreNotAskedAgainInTheirPartition(t *testing.T) {
	ctx := context.Background()
	for _, code := range []string{
		"ExpiredTokenException", "ExpiredToken", "InvalidSignatureException", "IncompleteSignature",
		"MissingAuthenticationTokenException",
	} {
		t.Run(code, func(t *testing.T) {
			fs := fakes{}
			dead := fakes{}
			for _, r := range []string{"eu-west-1", "eu-west-2", "ap-south-1", ControlRegion} {
				dead[r] = failing(code)
			}
			debug := install(t, byIdentity(t, fs, map[string]fakes{"AKIADEAD": dead}), &bytes.Buffer{})
			cfg := cfgFor("AKIADEAD")
			for _, scopes := range [][]string{{"eu-west-1", ScopeGlobal}, {"eu-west-2"}, {"ap-south-1", ScopeGlobal}} {
				if err := Mark(ctx, cfg, scopes...); err != nil {
					t.Fatalf("%v: %v, want nil", scopes, err)
				}
			}
			for r, f := range dead {
				if n := calls(f); (n > 0) != (r == "eu-west-1") {
					t.Errorf("%s was asked %d time(s); want only eu-west-1, the first table, asked", r, n)
				}
			}
			log := debug.String()
			if n := strings.Count(log, "AWS rejected these credentials"); n != 1 {
				t.Errorf("%d rejection lines, want 1:\n%s", n, log)
			}
			if !strings.Contains(log, "any table in the aws partition") || strings.Contains(log, UserPolicy) {
				t.Errorf("the line does not say what is skipped, or sends the user to a policy:\n%s", log)
			}
			if err := Mark(ctx, cfgFor("AKIALIVE"), "eu-west-2"); err != nil {
				t.Fatal(err)
			}
			if it := item(t, fs["eu-west-2"], "eu-west-2"); attr(it, "state") != string(lifecycle.StateActive) {
				t.Errorf("another identity was not marked after the first's credentials were rejected: %v", it)
			}
		})
	}
}

// spawn#1682 review: UnrecognizedClient and InvalidClientTokenId are the
// answering region's word on the credentials, not the partition's. Keys that
// work in us-east-1 get them from an opt-in region the account has not
// enabled, and a global-STS (v1) session token gets them in an enabled
// opt-in region. A launch marks every region it holds and then the global
// scope in one Mark (cmd/launch_sweep.go), so taking ap-east-1's answer for
// the partition left us-west-2 and the global scope unmarked, and a teardown
// holding us-west-2 unfenced. That table alone is not asked again.
func TestARegionThatDoesNotKnowTheCredentialsStopsOnlyItsOwnTable(t *testing.T) {
	ctx := context.Background()
	for _, code := range []string{"UnrecognizedClientException", "InvalidClientTokenId"} {
		t.Run(code, func(t *testing.T) {
			fs := fakes{"ap-east-1": failing(code)}
			debug := install(t, fs.factory, &bytes.Buffer{})
			cfg := cfgFor("AKIA1")
			if err := Mark(ctx, cfg, "ap-east-1", "us-west-2", ScopeGlobal); err != nil {
				t.Fatal(err)
			}
			for _, s := range []string{"us-west-2", ScopeGlobal} {
				if it := item(t, fs[tableRegion(s)], s); attr(it, "state") != string(lifecycle.StateActive) {
					t.Errorf("%s was not marked after ap-east-1 did not know the credentials: %v", s, it)
				}
			}
			asked := calls(fs["ap-east-1"])
			if err := Mark(ctx, cfg, "ap-east-1", "eu-west-1"); err != nil {
				t.Fatal(err)
			}
			if n := calls(fs["ap-east-1"]); n != asked {
				t.Errorf("ap-east-1 was asked again with credentials it does not know (%d more calls)", n-asked)
			}
			if it := item(t, fs["eu-west-1"], "eu-west-1"); attr(it, "state") != string(lifecycle.StateActive) {
				t.Errorf("a later mark of another region was not written: %v", it)
			}
			log := debug.String()
			if n := strings.Count(log, "could not mark spawn active in ap-east-1"); n != 1 {
				t.Errorf("%d lines about ap-east-1, want 1:\n%s", n, log)
			}
			if !strings.Contains(log, "the region does not know these credentials") ||
				!strings.Contains(log, "an opt-in region") || !strings.Contains(log, "other regions are still marked") ||
				strings.Contains(log, "any table in the") || strings.Contains(log, UserPolicy) {
				t.Errorf("the line does not say only this region rejected them, or sends the user to a policy:\n%s", log)
			}
		})
	}
}

// A table in another partition rejects even credentials that work in their
// own: us-east-1 answers GovCloud keys UnrecognizedClientException. With the
// partition unknown the global scope is tried, and the GovCloud region the
// credentials are for must still be marked (the spawn#1672 failure, which a
// whole-identity rejection would bring back). us-east-1's answer is its own
// table's; an outright rejection there (expired, badly signed) reaches the
// rest of the aws partition, and never another partition's tables.
func TestARejectionStopsOnlyItsOwnPartition(t *testing.T) {
	ctx := context.Background()
	for _, c := range []struct {
		code string
		// awsToo: another aws-partition table is not asked after it either.
		awsToo bool
	}{
		{"UnrecognizedClientException", false},
		{"ExpiredTokenException", true},
	} {
		t.Run(c.code, func(t *testing.T) {
			fs := fakes{ControlRegion: failing(c.code)}
			install(t, fs.factory, &bytes.Buffer{})
			gov := cfgFor("AKIAGOV")
			gov.Region = ""
			if err := Mark(ctx, gov, ScopeGlobal); err != nil {
				t.Fatal(err)
			}
			if calls(fs[ControlRegion]) == 0 {
				t.Fatal("the global scope was not tried, so this test proves nothing")
			}
			if err := Mark(ctx, gov, "us-gov-west-1"); err != nil {
				t.Fatal(err)
			}
			if it := item(t, fs["us-gov-west-1"], "us-gov-west-1"); attr(it, "state") != string(lifecycle.StateActive) {
				t.Errorf("the GovCloud region was not marked after us-east-1 rejected the credentials: %v", it)
			}
			before := calls(fs[ControlRegion])
			if err := Mark(ctx, gov, ScopeGlobal); err != nil {
				t.Fatal(err)
			}
			if n := calls(fs[ControlRegion]); n != before {
				t.Errorf("the rejecting table was asked again (%d more calls)", n-before)
			}
			if err := Mark(ctx, gov, "eu-west-1"); err != nil {
				t.Fatal(err)
			}
			if asked := fs["eu-west-1"] != nil && calls(fs["eu-west-1"]) > 0; asked == c.awsToo {
				t.Errorf("eu-west-1 asked: %v; want %v", asked, !c.awsToo)
			}
		})
	}
}

// Each failure is logged once per table: per identity and table region. Two
// tables refused are two lines, a second mark of either adds none, and
// another identity refused by the same region is its own line (spawn#1682).
func TestARefusalIsLoggedOncePerTable(t *testing.T) {
	ctx := context.Background()
	refuser := func(cfg aws.Config, region string) (lifecycle.API, error) {
		return failing("AccessDeniedException"), nil
	}
	debug := install(t, refuser, &bytes.Buffer{})
	for i := 0; i < 2; i++ {
		_ = Mark(ctx, cfgFor("AKIA1"), "eu-west-1", ScopeGlobal)
	}
	_ = Mark(ctx, cfgFor("AKIA2"), "eu-west-1")
	log := debug.String()
	for want, n := range map[string]int{
		"could not mark spawn active in eu-west-1 in the shared-account lifecycle lease":                    2,
		"could not mark spawn active in the global scope (us-east-1) in the shared-account lifecycle lease": 1,
	} {
		if got := strings.Count(log, want); got != n {
			t.Errorf("%d line(s) %q, want %d:\n%s", got, want, n, log)
		}
	}
}

// The partition comes from the caller's ARN first, when it is known
// (spawn#1682): a path that sets the config's region to us-east-1 to sign
// IAM calls with (cmd/sweep_role.go) says nothing of the credentials.
// sts:GetCallerIdentity is asked with the config as it is, and us-east-1's
// STS does not know GovCloud keys, so the ARN is known there only from the
// process's cache, by an earlier mark with a GovCloud region. Without it,
// the config's region rules: the global mark goes to us-east-1, which
// refuses it (UnrecognizedClient, that table's answer alone), and GovCloud
// is still marked.
func TestMarkTakesThePartitionFromTheARNBeforeTheConfigsRegion(t *testing.T) {
	ctx := context.Background()
	fs := fakes{ControlRegion: failing("UnrecognizedClientException")}
	install(t, fs.factory, &bytes.Buffer{})
	std.mu.Lock()
	std.accountOf = func(_ context.Context, cfg aws.Config) (caller, error) {
		if partitionOf(cfg.Region) != "aws-us-gov" {
			return caller{}, &smithy.GenericAPIError{Code: "InvalidClientTokenId", Message: "STS in " + cfg.Region + " (fake)"}
		}
		return caller{account: "123456789012", partition: "aws-us-gov"}, nil
	}
	std.mu.Unlock()
	t.Cleanup(func() { std.mu.Lock(); std.accountOf = defaultAccountOf; std.mu.Unlock() })
	signing := func(key string) aws.Config {
		cfg := cfgFor(key)
		cfg.Region = "us-east-1"
		return cfg
	}

	// Known: a launch in us-gov-west-1 resolved the ARN; a sweep later
	// signs with us-east-1.
	launch := cfgFor("AKIAGOVKNOWN")
	launch.Region = "us-gov-west-1"
	if err := Mark(ctx, launch, "us-gov-west-1"); err != nil {
		t.Fatal(err)
	}
	if err := Mark(ctx, signing("AKIAGOVKNOWN"), ScopeGlobal); err != nil {
		t.Fatal(err)
	}
	if n := calls(fs[ControlRegion]); n != 0 {
		t.Errorf("GovCloud credentials whose ARN was known sent the global mark to %s %d time(s)", ControlRegion, n)
	}

	// Not known: us-east-1 is tried, refuses, and only its table is
	// skipped after.
	if err := Mark(ctx, signing("AKIAGOVUNKNOWN"), ScopeGlobal, "us-gov-east-1"); err != nil {
		t.Fatal(err)
	}
	if calls(fs[ControlRegion]) == 0 {
		t.Error("with the ARN unknown and a us-east-1 config the global mark was not tried; the config's region should rule")
	}
	if it := item(t, fs["us-gov-east-1"], "us-gov-east-1"); attr(it, "state") != string(lifecycle.StateActive) {
		t.Errorf("GovCloud was not marked after us-east-1 refused the credentials: %v", it)
	}
}

func TestGlobalReachableReadsTheARNFirst(t *testing.T) {
	for _, c := range []struct {
		cfgRegion string
		scopes    []string
		arn       string
		want      bool
	}{
		{"us-east-1", nil, "aws-us-gov", false},
		{"us-gov-west-1", nil, "aws", true},
		{"us-east-1", []string{"us-gov-east-1"}, "", true},
		{"", []string{ScopeGlobal, "us-gov-east-1"}, "", false},
		{"", []string{ScopeGlobal}, "aws-cn", false},
		{"", []string{ScopeGlobal}, "", true},
	} {
		if got := globalReachable(c.cfgRegion, c.scopes, c.arn); got != c.want {
			t.Errorf("globalReachable(%q, %v, %q) = %v, want %v", c.cfgRegion, c.scopes, c.arn, got, c.want)
		}
	}
}

func TestPartitionOf(t *testing.T) {
	for region, want := range map[string]string{
		"us-east-1": "aws", "il-central-1": "aws", "us-gov-west-1": "aws-us-gov", "cn-north-1": "aws-cn",
		"us-iso-east-1": "aws-iso", "us-isob-east-1": "aws-iso-b", "eu-isoe-west-1": "aws-iso-e",
		"us-isof-south-1": "aws-iso-f", "eusc-de-east-1": "aws-eusc", "": "", "local": "",
	} {
		if got := partitionOf(region); got != want {
			t.Errorf("partitionOf(%q) = %q, want %q", region, got, want)
		}
	}
}

// A rejection is still a refusal to Probe, and CredentialsRejected tells it
// from an AccessDenied, and a region's own from an outright one, for
// doctor's wording.
func TestCredentialsRejected(t *testing.T) {
	for code, want := range map[string][2]bool{
		"ExpiredTokenException":       {true, false},
		"ExpiredToken":                {true, false},
		"InvalidSignatureException":   {true, false},
		"IncompleteSignature":         {true, false},
		"MissingAuthenticationToken":  {true, false},
		"UnrecognizedClientException": {true, true},
		"InvalidClientTokenId":        {true, true},
		"AccessDeniedException":       {false, false},
		"ThrottlingException":         {false, false},
	} {
		err := &smithy.GenericAPIError{Code: code, Message: code}
		if rejected, regionOnly := CredentialsRejected(err); rejected != want[0] || regionOnly != want[1] {
			t.Errorf("CredentialsRejected(%s) = %v, %v, want %v, %v", code, rejected, regionOnly, want[0], want[1])
		}
		if refusal := isRefusal(err); refusal != (want[0] || code == "AccessDeniedException") {
			t.Errorf("isRefusal(%s) = %v", code, refusal)
		}
	}
}

// The bounds spawn#1743 set, which spawn#1682 kept: a call gives up after
// 5 s, and an unreachable table waits 10 min before it is tried again.
func TestCallTimeoutAndUnreachableWindow(t *testing.T) {
	if callTimeout != 5*time.Second {
		t.Errorf("callTimeout = %s, want 5s", callTimeout)
	}
	if unreachableFor != 10*time.Minute {
		t.Errorf("unreachableFor = %s, want 10m", unreachableFor)
	}
}

// Unlike a refusal, an unreachable table is the host's route, not the
// identity's: keyed by the table's region alone, so another identity in the
// same process does not try it again within the window either (spawn#1743),
// and another region's table is still asked.
func TestAnUnreachableTableIsSkippedForEveryIdentity(t *testing.T) {
	withCallTimeout(t, 20*time.Millisecond)
	regional, calls, _ := noRoute(t, true)
	ctx := context.Background()
	if err := Mark(ctx, cfgFor("AKIA1"), ScopeGlobal); err != nil {
		t.Fatal(err)
	}
	if err := Mark(ctx, cfgFor("AKIA2"), "us-west-2", ScopeGlobal); err != nil {
		t.Fatal(err)
	}
	if n := calls.Load(); n != 1 {
		t.Errorf("the unreachable table was called %d times by two identities within its window, want 1", n)
	}
	item(t, regional, "us-west-2")
}

// A refusal that names no table (a client the mark could not build) stops
// that identity's marks everywhere and no other's. Mark cannot reach it
// today, since lifecycle.New fails only without a DynamoDB factory, which
// Mark always passes, so it is driven through fail directly.
func TestARefusalNamingNoTableStopsOnlyThatIdentity(t *testing.T) {
	ctx := context.Background()
	fs := fakes{}
	install(t, fs.factory, &bytes.Buffer{})
	std.fail("AKIA1", "", &smithy.GenericAPIError{Code: "AccessDeniedException", Message: "not authorized (fake)"})
	if err := Mark(ctx, cfgFor("AKIA1"), "eu-west-1", "us-gov-west-1", ScopeGlobal); err != nil {
		t.Fatal(err)
	}
	if len(fs) != 0 {
		t.Errorf("tables %v were asked with credentials refused everywhere", fs)
	}
	if err := Mark(ctx, cfgFor("AKIA2"), "eu-west-1"); err != nil {
		t.Fatal(err)
	}
	if it := item(t, fs["eu-west-1"], "eu-west-1"); attr(it, "state") != string(lifecycle.StateActive) {
		t.Errorf("another identity was not marked: %v", it)
	}
}
