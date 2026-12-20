package lifecyclemark

import (
	"bytes"
	"context"
	"strings"
	"testing"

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

// Credentials AWS does not accept at all (expired, or not known to it) are
// rejected by every table of the partition alike, so after one rejection no
// other table of it is asked with them, in the same mark or a later one
// (spawn#1682); another identity still marks. One diagnostic line says so,
// and does not send the user to a policy, which cannot help.
func TestRejectedCredentialsAreNotAskedAgainInTheirPartition(t *testing.T) {
	ctx := context.Background()
	for _, code := range []string{
		"ExpiredTokenException", "UnrecognizedClientException", "InvalidClientTokenId",
		"InvalidSignatureException", "IncompleteSignatureException", "MissingAuthenticationTokenException",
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

// A table in another partition rejects even credentials that work in their
// own: us-east-1 answers GovCloud keys UnrecognizedClientException. With the
// partition unknown the global scope is tried, and that rejection must stop
// the aws partition's tables only, never the GovCloud region the credentials
// are for (the spawn#1672 failure, which a whole-identity rejection would
// bring back).
func TestARejectionStopsOnlyItsOwnPartition(t *testing.T) {
	ctx := context.Background()
	fs := fakes{ControlRegion: failing("UnrecognizedClientException")}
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
		t.Errorf("the rejecting partition's table was asked again (%d more calls)", n-before)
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

// The partition comes from the caller's ARN first (spawn#1682): a path that
// sets the config's region to us-east-1 to sign IAM calls with
// (cmd/sweep_role.go) says nothing of the credentials, and GovCloud
// credentials there must not have the global mark sent to us-east-1.
func TestMarkTakesThePartitionFromTheARNBeforeTheConfigsRegion(t *testing.T) {
	fs := fakes{ControlRegion: failing("UnrecognizedClientException")}
	install(t, fs.factory, &bytes.Buffer{})
	std.mu.Lock()
	std.accountOf = func(context.Context, aws.Config) (caller, error) {
		return caller{account: "123456789012", partition: "aws-us-gov"}, nil
	}
	std.mu.Unlock()
	t.Cleanup(func() { std.mu.Lock(); std.accountOf = defaultAccountOf; std.mu.Unlock() })
	cfg := cfgFor("AKIAGOVDEFAULT")
	cfg.Region = "us-east-1"
	if err := Mark(context.Background(), cfg, ScopeGlobal); err != nil {
		t.Fatal(err)
	}
	if n := calls(fs[ControlRegion]); n != 0 {
		t.Errorf("GovCloud credentials with a us-east-1 default region sent the global mark to %s %d time(s)", ControlRegion, n)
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
// from an AccessDenied, for doctor's wording.
func TestCredentialsRejected(t *testing.T) {
	for code, want := range map[string]bool{
		"ExpiredTokenException": true, "UnrecognizedClientException": true, "InvalidSignatureException": true,
		"AccessDeniedException": false, "ThrottlingException": false,
	} {
		err := &smithy.GenericAPIError{Code: code, Message: code}
		if got := CredentialsRejected(err); got != want {
			t.Errorf("CredentialsRejected(%s) = %v, want %v", code, got, want)
		}
		if refusal := isRefusal(err); refusal != (want || code == "AccessDeniedException") {
			t.Errorf("isRefusal(%s) = %v", code, refusal)
		}
	}
}
