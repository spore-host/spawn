package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io"
	"strings"
	"testing"

	smithy "github.com/aws/smithy-go"
	smithyhttp "github.com/aws/smithy-go/transport/http"

	"github.com/spore-host/spawn/pkg/aws"
	"github.com/spore-host/spawn/pkg/doctor"
)

// dryRunOn runs `spawn launch --dry-run` on the EFA subnet fake with the
// given boundary and BPA answers, and returns the error and what it printed.
func dryRunOn(t *testing.T, boundary aws.BoundaryStatus, boundaryErr, bpaErr error, json bool) (string, error) {
	t.Helper()
	f := &efaSubnetAWS{}
	serveEFASubnetAWS(t, f)
	setEFALaunchFlags(t, map[string]string{"dry-run": "true", "subnet-id": "subnet-0abc"})
	if json {
		prev := spawnOutputFormat
		spawnOutputFormat = "json"
		t.Cleanup(func() { spawnOutputFormat = prev })
	}
	prevB, prevP, prevC := dryRunBoundaryFor, preflightBlockPublicAccessFor, dryRunBPAFor
	dryRunBoundaryFor = func(context.Context, *aws.Client) (aws.BoundaryStatus, error) { return boundary, boundaryErr }
	preflightBlockPublicAccessFor = func(context.Context, *aws.Client, *aws.LaunchConfig, io.Writer) (aws.BPACheck, error) {
		return aws.BPACheck{}, bpaErr
	}
	dryRunBPAFor = func(context.Context, *aws.Client, aws.LaunchConfig) (aws.BPACheck, error) {
		return aws.BPACheck{BPA: aws.BlockPublicAccess{Region: "us-east-1", Mode: aws.BPAModeOff}}, nil
	}
	t.Cleanup(func() { dryRunBoundaryFor, preflightBlockPublicAccessFor, dryRunBPAFor = prevB, prevP, prevC })
	var err error
	out := captureStdout(t, func() { err = runLaunch(launchCmd, nil) })
	if m := f.mutating(); len(m) != 0 {
		t.Errorf("a dry run made mutating calls: %v", m)
	}
	return out, err
}

var (
	yes, no = true, false
	setUp   = aws.BoundaryStatus{ARN: "arn:aws:iam::123456789012:policy/spore-host/spawn-instance-boundary", Exists: true, Matches: &yes}
	noSetUp = aws.BoundaryStatus{ARN: "arn:aws:iam::123456789012:policy/spore-host/spawn-instance-boundary"}
	// stale is a boundary an older spawn wrote; newerSetUp one a newer spawn
	// wrote, which this spawn's setup-account leaves as it is.
	stale      = aws.BoundaryStatus{ARN: setUp.ARN, Exists: true, Matches: &no}
	newerSetUp = aws.BoundaryStatus{ARN: setUp.ARN, Exists: true, Matches: &no, Schema: aws.SpawnInstanceBoundarySchema() + 1}
)

// stubCreatable answers whether these credentials may create the boundary.
func stubCreatable(t *testing.T, creatable *bool) {
	t.Helper()
	prev := dryRunCreatableFor
	dryRunCreatableFor = func(context.Context, *aws.Client) (*bool, string) {
		return creatable, "iam:SimulatePrincipalPolicy: AccessDenied"
	}
	t.Cleanup(func() { dryRunCreatableFor = prev })
}

// #1699 acceptance: on the tester's account (BPA block-ingress, no
// setup-account) the dry run says Not ready, with the first blocker, in
// doctor's form; so it does with only the boundary missing.
func TestDryRunIsNotReadyOnTheTestersAccount(t *testing.T) {
	stubCreatable(t, &no)
	bpa := fmt.Errorf("%w: the instance would land in subnet subnet-0abc", aws.ErrBlockPublicAccess)
	_, err := dryRunOn(t, noSetUp, nil, bpa, false)
	if err == nil || !strings.HasPrefix(err.Error(), "Not ready: VPC Block Public Access blocks this launch (VPC Block Public Access)") ||
		!errors.Is(err, aws.ErrBlockPublicAccess) {
		t.Errorf("BPA and no setup-account: %v", err)
	}
	_, err = dryRunOn(t, noSetUp, nil, nil, false)
	if err == nil || !strings.HasPrefix(err.Error(), "Account setup missing: run 'spawn setup-account' (administrator)\n\nthe spawn permissions boundary is missing (permissions boundary)") ||
		!strings.Contains(err.Error(), "spawn setup-account") {
		t.Errorf("no setup-account: %v", err)
	}
}

// A ready account: the preview ends with the readiness it checked, what a
// dry run cannot prove, and the verdict; -o json carries the same.
func TestDryRunReportsReadinessAndWhatItCannotProve(t *testing.T) {
	out, err := dryRunOn(t, setUp, nil, nil, false)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"Account readiness:", "✓ AWS credentials: account 123456789012", "✓ region: us-east-1",
		"✓ permissions boundary: current", "✓ VPC Block Public Access: off in us-east-1", "A dry run cannot prove:", "capacity"} {
		if !strings.Contains(out, want) {
			t.Errorf("preview does not say %q:\n%s", want, out)
		}
	}
	if lines := strings.Split(strings.TrimRight(out, "\n"), "\n"); lines[len(lines)-1] != "Ready to launch" {
		t.Errorf("the preview does not end with the verdict:\n%s", out)
	}
	js, err := dryRunOn(t, setUp, nil, nil, true)
	if err != nil {
		t.Fatal(err)
	}
	var plan struct {
		Readiness *launchReadiness `json:"readiness"`
	}
	if err := json.Unmarshal([]byte(js), &plan); err != nil {
		t.Fatalf("JSON: %v\n%s", err, js)
	}
	if plan.Readiness == nil || !plan.Readiness.Ready || len(plan.Readiness.Checks) != 4 || len(plan.Readiness.NotProven) == 0 {
		t.Errorf("JSON readiness = %+v", plan.Readiness)
	}
}

// A boundary that cannot be read is unknown, not a blocker: the dry run
// warns and goes on.
func TestDryRunUnreadableBoundaryWarns(t *testing.T) {
	out, err := dryRunOn(t, aws.BoundaryStatus{}, errors.New("AccessDenied"), nil, false)
	if err != nil || !strings.Contains(out, "⚠ permissions boundary: could not read it") {
		t.Errorf("an unreadable boundary: %v\n%s", err, out)
	}
}

// A boundary that is not this spawn's says which way it differs: an older
// one is setup-account's to update, a newer one is not (this spawn's
// setup-account leaves it as it is), so the dry run does not send the user
// to setup-account for it. Neither blocks the launch.
func TestDryRunTellsANewerBoundaryFromAnOlderOne(t *testing.T) {
	out, err := dryRunOn(t, stale, nil, nil, false)
	if err != nil || !strings.Contains(out, "differs from this spawn's; if an older spawn wrote it, an administrator runs `spawn setup-account`") {
		t.Errorf("an older boundary: %v\n%s", err, out)
	}
	out, err = dryRunOn(t, newerSetUp, nil, nil, false)
	if err != nil || !strings.Contains(out, "is newer than this spawn's") || !strings.Contains(out, "upgrade spawn") ||
		strings.Contains(out, "differs from this spawn's") {
		t.Errorf("a newer boundary: %v\n%s", err, out)
	}
}

// #1699 review, finding 9: a missing boundary refuses the dry run only when
// the launch would create or update a role and these credentials may not
// create the boundary; otherwise it warns. --instance-profile needs none.
func TestDryRunBoundaryBlocksOnlyWhenTheLaunchCannotCreateIt(t *testing.T) {
	cases := []struct {
		name      string
		creatable *bool
		profile   string
		refused   bool
		wantOut   string
	}{
		{name: "may not create it", creatable: &no, refused: true},
		{name: "may create it", creatable: &yes, wantOut: "⚠ permissions boundary: " + noSetUp.ARN + " does not exist; these credentials may create IAM policies, so this launch creates it"},
		{name: "cannot tell", creatable: nil, wantOut: "spawn could not tell whether these credentials may create it"},
		{name: "--instance-profile", creatable: &no, profile: "my-profile", wantOut: "✓ permissions boundary: not needed: --instance-profile"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			stubCreatable(t, c.creatable)
			if c.profile != "" {
				prev := instanceProfile
				instanceProfile = c.profile
				t.Cleanup(func() { instanceProfile = prev })
			}
			out, err := dryRunOn(t, noSetUp, nil, nil, false)
			if c.refused != (err != nil) {
				t.Fatalf("err = %v, want refused=%v", err, c.refused)
			}
			if c.refused && !strings.HasPrefix(err.Error(), "Account setup missing: run 'spawn setup-account' (administrator)\n\nthe spawn permissions boundary is missing (permissions boundary)") {
				t.Errorf("refusal: %v", err)
			}
			if c.wantOut != "" && !strings.Contains(out, c.wantOut) {
				t.Errorf("preview does not say %q:\n%s", c.wantOut, out)
			}
		})
	}
}

// #1699 review, finding 10: an override that lets a blocker through is not
// ready: the check warns, and the verdict is "Not ready (overridden)", never
// "Ready to launch". The same for --no-public-ip's subnet check.
func TestDryRunOverrideIsNotReady(t *testing.T) {
	prev := dryRunBPAFor
	t.Cleanup(func() { dryRunBPAFor = prev })
	r := &launchReadiness{}
	dryRunBPAFor = func(context.Context, *aws.Client, aws.LaunchConfig) (aws.BPACheck, error) {
		return aws.BPACheck{BPA: aws.BlockPublicAccess{Region: "us-east-1", Mode: aws.BPAModeBlockIngress}, Blocked: true}, nil
	}
	finishReadiness(context.Background(), nil, &aws.LaunchConfig{Region: "us-east-1", AllowBlockPublicAccess: true}, r)
	if r.Ready || !strings.HasPrefix(r.Overridden, "Not ready (overridden): VPC Block Public Access blocks this launch; it will likely retire at boot") {
		t.Errorf("BPA overridden: %+v", r)
	}
	var out bytes.Buffer
	renderReadiness(&out, r)
	if strings.Contains(out.String(), "Ready to launch") || strings.Contains(out.String(), "✓ VPC Block Public Access") ||
		!strings.HasSuffix(strings.TrimSpace(out.String()), "(VPC Block Public Access)") {
		t.Errorf("rendered:\n%s", out.String())
	}

	// --no-public-ip: only --allow-missing-endpoints lets a blocker through;
	// BPA is a warning there (#1691 fourth review), never a blocker.
	prevP := dryRunPrivateFor
	t.Cleanup(func() { dryRunPrivateFor = prevP })
	dryRunPrivateFor = func(context.Context, *aws.Client, *aws.LaunchConfig) (aws.PrivateCheck, error) {
		return aws.PrivateCheck{Missing: []string{"s3: no gateway or interface endpoint"}}, nil
	}
	r = &launchReadiness{}
	finishReadiness(context.Background(), nil, &aws.LaunchConfig{Region: "us-east-1", NoPublicIP: true, SubnetID: "subnet-1"}, r)
	if r.Ready || !strings.HasPrefix(r.Overridden, "Not ready (overridden): ") || !strings.Contains(r.Overridden, "(subnet & endpoints)") {
		t.Errorf("--allow-missing-endpoints: %+v", r)
	}
}

// #1691 fourth review, applied to the dry run: BPA makes it "Not ready" only
// in the case a launch is refused (Blocked, the untouched default VPC).
// Where BPA may block anywhere else (Likely), and when a --no-public-ip
// launch counts on a NAT route BPA may block, the dry run warns and stays
// ready.
func TestDryRunBPANotReadyOnlyWhereALaunchIsRefused(t *testing.T) {
	prev, prevP := dryRunBPAFor, dryRunPrivateFor
	t.Cleanup(func() { dryRunBPAFor, dryRunPrivateFor = prev, prevP })
	bpa := aws.BlockPublicAccess{Region: "us-east-1", Mode: aws.BPAModeBlockIngress}
	dryRunBPAFor = func(context.Context, *aws.Client, aws.LaunchConfig) (aws.BPACheck, error) {
		return aws.BPACheck{BPA: bpa, Target: aws.BPATarget{VPCID: "vpc-1", Subnets: []string{"subnet-1"}, Pinned: true},
			Likely: true, Unknown: "subnet subnet-1 is not a default subnet of the default VPC"}, nil
	}
	r := &launchReadiness{}
	finishReadiness(context.Background(), nil, &aws.LaunchConfig{Region: "us-east-1", SubnetID: "subnet-1"}, r)
	var out bytes.Buffer
	renderReadiness(&out, r)
	// Ready, since nothing refuses the launch, but unverified (#1699 final
	// review): the verdict says what spawn could not tell.
	if !r.Ready || !strings.Contains(out.String(), "⚠ VPC Block Public Access:") || !strings.Contains(out.String(), "cannot be sure") ||
		!strings.HasSuffix(strings.TrimSpace(out.String()), "Ready to launch, unverified: spawn could not tell whether VPC Block Public Access blocks this launch (VPC Block Public Access)") {
		t.Errorf("not the untouched default VPC: ready %v\n%s", r.Ready, out.String())
	}
	dryRunPrivateFor = func(context.Context, *aws.Client, *aws.LaunchConfig) (aws.PrivateCheck, error) {
		return aws.PrivateCheck{BPARead: true, BPAWarnings: []string{"VPC Block Public Access (block-bidirectional) blocks NAT gateway traffic"}}, nil
	}
	r = &launchReadiness{}
	finishReadiness(context.Background(), nil, &aws.LaunchConfig{Region: "us-east-1", NoPublicIP: true, SubnetID: "subnet-1"}, r)
	out.Reset()
	renderReadiness(&out, r)
	if !r.Ready || !strings.Contains(out.String(), "⚠ VPC Block Public Access: VPC Block Public Access (block-bidirectional) blocks NAT gateway traffic") ||
		strings.Contains(out.String(), "VPC Block Public Access counted") {
		t.Errorf("--no-public-ip with a NAT route BPA may block: ready %v\n%s", r.Ready, out.String())
	}
}

// #1699 review, finding 14: the account-resolution failure says what kind it
// is, not always "credentials".
func TestDryRunAccountFailureIsClassified(t *testing.T) {
	prev := dryRunAccountFor
	t.Cleanup(func() { dryRunAccountFor = prev })
	op := func(err error) error {
		return &smithy.OperationError{ServiceID: "STS", OperationName: "GetCallerIdentity", Err: err}
	}
	for want, err := range map[string]error{
		"these AWS credentials do not work":               op(&smithy.GenericAPIError{Code: "ExpiredToken"}),
		"these credentials may not resolve their account": op(&smithy.GenericAPIError{Code: "AccessDenied"}),
		"spawn could not reach AWS":                       op(&smithyhttp.RequestSendError{Err: errors.New("dial tcp: i/o timeout")}),
		"spawn could not resolve the account":             errors.New("caller identity incomplete"),
	} {
		dryRunAccountFor = func(context.Context, *aws.Client) (string, error) { return "", err }
		if _, got := checkAccountReadiness(context.Background(), nil, &aws.LaunchConfig{Region: "us-east-1"}); got == nil ||
			!strings.HasPrefix(got.Error(), "Not ready: "+want+" (AWS credentials)") {
			t.Errorf("%v: %v, want %q", err, got, want)
		}
	}
}

// #1699 third review, finding 9: a boundary read these credentials may not
// make (a permission or credentials failure) refuses the launch's role setup
// too, so the dry run is not ready; a transient or unclassified failure
// still warns. A boundary whose document can't be read is a warning too.
func TestDryRunBoundaryReadFailureByClass(t *testing.T) {
	op := func(err error) error {
		return &smithy.OperationError{ServiceID: "IAM", OperationName: "GetPolicy", Err: err}
	}
	for name, c := range map[string]struct {
		err     error
		refused bool
	}{
		"access denied": {op(&smithy.GenericAPIError{Code: "AccessDenied"}), true},
		"expired":       {op(&smithy.GenericAPIError{Code: "ExpiredToken"}), true},
		"network":       {op(&smithyhttp.RequestSendError{Err: errors.New("dial tcp: i/o timeout")}), false},
		"unclassified":  {errors.New("something odd"), false},
	} {
		out, err := dryRunOn(t, aws.BoundaryStatus{}, c.err, nil, false)
		if c.refused {
			if err == nil || !strings.HasPrefix(err.Error(), "Not ready: these credentials may not read the spawn permissions boundary (permissions boundary)") ||
				!strings.Contains(err.Error(), "iam:GetPolicy") {
				t.Errorf("%s: err = %v, want the refusal", name, err)
			}
			continue
		}
		if err != nil || !strings.Contains(out, "⚠ permissions boundary: could not read it") {
			t.Errorf("%s: err %v, want a warning:\n%s", name, err, out)
		}
	}
	unread := aws.BoundaryStatus{ARN: setUp.ARN, Exists: true, Unread: "its document could not be read"}
	if out, err := dryRunOn(t, unread, nil, nil, false); err != nil || !strings.Contains(out, "⚠ permissions boundary: present, but spawn could not tell") {
		t.Errorf("unread document: %v\n%s", err, out)
	}
}

// #1699 third review, finding 13: a --no-public-ip dry run shows what the
// preflight warned about BPA as a warning, and says BPA was counted only
// when it was read.
func TestDryRunPrivateSurfacesBPAWarnings(t *testing.T) {
	prevP := dryRunPrivateFor
	t.Cleanup(func() { dryRunPrivateFor = prevP })
	cfg := &aws.LaunchConfig{Region: "us-east-1", NoPublicIP: true, SubnetID: "subnet-1"}
	for name, c := range map[string]struct {
		check   aws.PrivateCheck
		warn    string
		counted bool
	}{
		"unread":  {aws.PrivateCheck{BPAWarnings: []string{"could not check VPC Block Public Access in us-east-1 (denied)"}}, "⚠ VPC Block Public Access: could not check", false},
		"unknown": {aws.PrivateCheck{BPARead: true, BPAWarnings: []string{"spawn could not read which subnet NAT gateway nat-1 is in"}}, "⚠ VPC Block Public Access: spawn could not read", false},
		"read":    {aws.PrivateCheck{BPARead: true}, "", true},
	} {
		dryRunPrivateFor = func(context.Context, *aws.Client, *aws.LaunchConfig) (aws.PrivateCheck, error) { return c.check, nil }
		r := &launchReadiness{}
		finishReadiness(context.Background(), nil, cfg, r)
		var out bytes.Buffer
		renderReadiness(&out, r)
		if c.warn != "" && !strings.Contains(out.String(), c.warn) {
			t.Errorf("%s: no BPA warning:\n%s", name, out.String())
		}
		if got := strings.Contains(out.String(), "VPC Block Public Access counted"); got != c.counted {
			t.Errorf("%s: says counted %v, want %v:\n%s", name, got, c.counted, out.String())
		}
		if !r.Ready {
			t.Errorf("%s: a warning made it not ready", name)
		}
	}
}

// #1699 final review, finding 1: with --allow-missing-endpoints a subnet the
// preflight could not read is not a pass: nothing was checked, and the
// override let a refusal through, so the dry run is "Not ready
// (overridden)". The preflight says so (PrivateCheck.Unread).
func TestDryRunUnreadSubnetIsNeverAPass(t *testing.T) {
	prevP := dryRunPrivateFor
	t.Cleanup(func() { dryRunPrivateFor = prevP })
	dryRunPrivateFor = func(context.Context, *aws.Client, *aws.LaunchConfig) (aws.PrivateCheck, error) {
		return aws.PrivateCheck{Unread: "could not check subnet subnet-1: UnauthorizedOperation"}, nil
	}
	r := &launchReadiness{}
	finishReadiness(context.Background(), nil, &aws.LaunchConfig{Region: "us-east-1", NoPublicIP: true, SubnetID: "subnet-1", AllowMissingEndpoints: true}, r)
	var out bytes.Buffer
	renderReadiness(&out, r)
	if r.Ready || !strings.HasPrefix(r.Overridden, "Not ready (overridden): spawn could not check the subnet") ||
		strings.Contains(out.String(), "✓ subnet & endpoints") || strings.Contains(out.String(), "Ready to launch") ||
		!strings.Contains(out.String(), "UnauthorizedOperation (--allow-missing-endpoints)") {
		t.Errorf("an unread subnet: ready %v\n%s", r.Ready, out.String())
	}
}

// #1699 final review, finding 6: BPA on with no default VPC or no default
// subnet for a launch with no subnet is a warning, as the preflight's is.
func TestDryRunBPAWithNoDefaultSubnetWarns(t *testing.T) {
	prev := dryRunBPAFor
	t.Cleanup(func() { dryRunBPAFor = prev })
	bpa := aws.BlockPublicAccess{Region: "us-east-1", Mode: aws.BPAModeBlockIngress}
	for name, target := range map[string]aws.BPATarget{
		"no default VPC":    {Region: "us-east-1", NoDefaultVPC: true},
		"no default subnet": {Region: "us-east-1", VPCID: "vpc-def", NoDefaultSubnet: true, AvailabilityZone: "us-east-1f"},
	} {
		dryRunBPAFor = func(context.Context, *aws.Client, aws.LaunchConfig) (aws.BPACheck, error) {
			return aws.BPACheck{BPA: bpa, Target: target}, nil
		}
		r := &launchReadiness{}
		finishReadiness(context.Background(), nil, &aws.LaunchConfig{Region: "us-east-1"}, r)
		var out bytes.Buffer
		renderReadiness(&out, r)
		if !strings.Contains(out.String(), "⚠ VPC Block Public Access:") || strings.Contains(out.String(), "✓ VPC Block Public Access") {
			t.Errorf("%s:\n%s", name, out.String())
		}
	}
}

// #1699 final review, finding 3: a boundary read that fails for a reason
// that does not refuse the launch (a throttle, a 5xx) is a warning, and the
// verdict is "Ready to launch, unverified: …", not a plain "Ready to
// launch". -o json keeps ready_to_launch true and lists what is unverified.
func TestDryRunUnreadBoundaryIsReadyButUnverified(t *testing.T) {
	throttled := &smithy.OperationError{ServiceID: "IAM", OperationName: "GetPolicy", Err: &smithy.GenericAPIError{Code: "Throttling", Message: "slow down"}}
	out, err := dryRunOn(t, aws.BoundaryStatus{}, throttled, nil, false)
	if err != nil {
		t.Fatalf("a throttled boundary read refused the dry run: %v", err)
	}
	lines := strings.Split(strings.TrimSpace(out), "\n")
	if last := lines[len(lines)-1]; last != "Ready to launch, unverified: the spawn permissions boundary could not be read (permissions boundary)" {
		t.Errorf("verdict %q\n%s", last, out)
	}
	if !strings.Contains(out, "⚠ permissions boundary: could not read it") {
		t.Errorf("no warning:\n%s", out)
	}
	js, err := dryRunOn(t, aws.BoundaryStatus{}, throttled, nil, true)
	if err != nil || !strings.Contains(js, `"ready_to_launch": true`) || !strings.Contains(js, `"unverified": [`) {
		t.Errorf("json: %v\n%s", err, js)
	}
}

// #1699 final review, finding 1: the boundary read is the launch's own ARN,
// in the caller's partition (#1780), but most of the launch's other IAM ARNs
// are in the aws partition only (#1701); credentials in another partition get
// a warning naming the issue, and the verdict is unverified.
func TestDryRunWarnsOutsideTheAWSPartition(t *testing.T) {
	gov := setUp
	gov.Partition = "aws-us-gov"
	out, err := dryRunOn(t, gov, nil, nil, false)
	if err != nil || !strings.Contains(out, "⚠ permissions boundary: these credentials are in the aws-us-gov partition") ||
		!strings.Contains(out, aws.ForeignPartitionIssue) || !strings.Contains(out, "Ready to launch, unverified: launches outside the aws partition") {
		t.Errorf("GovCloud credentials: %v\n%s", err, out)
	}
	if out, _ := dryRunOn(t, setUp, nil, nil, false); strings.Contains(out, "partition,") || strings.Contains(out, "aws partition") {
		t.Errorf("aws credentials warned about the partition:\n%s", out)
	}
}

// #1699 targeted check, finding 1: a --no-public-ip subnet the dry run could
// not read is "Not ready" only when these credentials may not read it
// (Permissions or Credentials), which refuses the launch whatever happens.
// A throttle, a 5xx or a timeout does not stop the dry run: it goes on, and
// the subnet is recorded as unverified.
func TestDryRunUnreadSubnetIsNotReady(t *testing.T) {
	unread := func(code string) error {
		sdk := &smithy.OperationError{ServiceID: "EC2", OperationName: "DescribeRouteTables", Err: &smithy.GenericAPIError{Code: code}}
		return fmt.Errorf("--no-public-ip: could not check that subnet subnet-1: %w (%w)", sdk, aws.ErrPrivateNetworkUnread)
	}
	got := preflightNotReady(unread("UnauthorizedOperation"))
	if got == nil || !strings.HasPrefix(got.Error(), "Not ready: these credentials may not read the subnet, and a launch is refused without that check (subnet & endpoints)") ||
		!errors.Is(got, aws.ErrPrivateNetworkUnread) {
		t.Errorf("denied: %v", got)
	}

	prev := preflightNoPublicIPFor
	t.Cleanup(func() { preflightNoPublicIPFor = prev })
	cfg := &aws.LaunchConfig{Region: "us-east-1", NoPublicIP: true, SubnetID: "subnet-1"}
	for code, wantStop := range map[string]bool{"Throttling": false, "InternalError": false, "UnauthorizedOperation": true} {
		err := unread(code)
		preflightNoPublicIPFor = func(context.Context, *aws.Client, *aws.LaunchConfig, []string, io.Writer) (aws.PrivateCheck, error) {
			return aws.PrivateCheck{}, err
		}
		if got := preflightNoPublicIP(withDryRun(context.Background()), nil, cfg, io.Discard); (got != nil) != wantStop {
			t.Errorf("%s in a dry run: %v, want stopped=%v", code, got, wantStop)
		}
		if got := preflightNoPublicIP(context.Background(), nil, cfg, io.Discard); got == nil {
			t.Errorf("%s in a real launch: not refused", code)
		}
	}
	// The readiness section then records the transient failure as unverified.
	throttled := unread("Throttling")
	prevP := dryRunPrivateFor
	t.Cleanup(func() { dryRunPrivateFor = prevP })
	dryRunPrivateFor = func(context.Context, *aws.Client, *aws.LaunchConfig) (aws.PrivateCheck, error) {
		return aws.PrivateCheck{}, throttled
	}
	r := &launchReadiness{}
	finishReadiness(context.Background(), nil, cfg, r)
	var out bytes.Buffer
	renderReadiness(&out, r)
	if !r.Ready || !strings.HasSuffix(strings.TrimSpace(out.String()), "Ready to launch, unverified: the subnet could not be checked (subnet & endpoints)") {
		t.Errorf("throttled subnet: ready %v\n%s", r.Ready, out.String())
	}
}

// #1699 targeted check, finding 2: doctor and the dry run read the same
// boundary and agree on its verdict, outside the aws partition too, where a
// certain blocker still wins over the partition's warning.
func TestDryRunAndDoctorAgreeOnTheBoundary(t *testing.T) {
	gov := func(s aws.BoundaryStatus) aws.BoundaryStatus { s.Partition = "aws-us-gov"; return s }
	for name, c := range map[string]struct {
		status    aws.BoundaryStatus
		creatable *bool
	}{
		"aws, current":                         {setUp, nil},
		"aws, older":                           {stale, nil},
		"aws, newer":                           {newerSetUp, nil},
		"aws, missing, may not create it":      {noSetUp, &no},
		"aws, missing, cannot tell":            {noSetUp, nil},
		"GovCloud, current":                    {gov(setUp), nil},
		"GovCloud, missing, may not create it": {gov(noSetUp), &no},
		"GovCloud, missing, cannot tell":       {gov(noSetUp), nil},
	} {
		t.Run(name, func(t *testing.T) {
			stubCreatable(t, c.creatable)
			out, err := dryRunOn(t, c.status, nil, nil, false)
			var dry string
			if err != nil {
				dry = strings.SplitN(err.Error(), "\n", 2)[0]
			} else {
				lines := strings.Split(strings.TrimSpace(out), "\n")
				dry = lines[len(lines)-1]
			}
			doc := doctor.BoundaryVerdict(c.status, nil, c.creatable, "iam:SimulatePrincipalPolicy: AccessDenied")
			if dry != doc {
				t.Errorf("the dry run says %q, doctor %q", dry, doc)
			}
		})
	}
}

// The dry run marks its context as a dry run's for ensureAMIAndPreflight,
// so a transient subnet read records rather than stops it (#1699 targeted
// check): the first argument of runLaunchDryRun's call is withDryRun(ctx).
func TestDryRunMarksItsPreflight(t *testing.T) {
	f, err := parser.ParseFile(token.NewFileSet(), "launch_dryrun.go", nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	marked := false
	for _, d := range f.Decls {
		fd, ok := d.(*ast.FuncDecl)
		if !ok || fd.Name.Name != "runLaunchDryRun" {
			continue
		}
		ast.Inspect(fd.Body, func(n ast.Node) bool {
			call, ok := n.(*ast.CallExpr)
			if !ok {
				return true
			}
			if id, ok := call.Fun.(*ast.Ident); ok && id.Name == "ensureAMIAndPreflight" && len(call.Args) > 0 {
				if inner, ok := call.Args[0].(*ast.CallExpr); ok {
					if f, ok := inner.Fun.(*ast.Ident); ok && f.Name == "withDryRun" {
						marked = true
					}
				}
			}
			return true
		})
	}
	if !marked {
		t.Error("runLaunchDryRun does not call ensureAMIAndPreflight(withDryRun(ctx), …)")
	}
}
