package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"testing"

	smithy "github.com/aws/smithy-go"
	smithyhttp "github.com/aws/smithy-go/transport/http"

	"github.com/spore-host/spawn/pkg/aws"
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
	preflightBlockPublicAccessFor = func(context.Context, *aws.Client, *aws.LaunchConfig, []string, io.Writer) (aws.BPACheck, error) {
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
	if err == nil || !strings.HasPrefix(err.Error(), "Not ready: the spawn permissions boundary is missing (permissions boundary)") ||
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
			if c.refused && !strings.HasPrefix(err.Error(), "Not ready: the spawn permissions boundary is missing (permissions boundary)") {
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

	prevP := dryRunPrivateFor
	t.Cleanup(func() { dryRunPrivateFor = prevP })
	for name, check := range map[string]aws.PrivateCheck{
		"--allow-block-public-access": {BPAOverridden: []string{"VPC Block Public Access (block-bidirectional) blocks NAT gateway traffic"}},
		"--allow-missing-endpoints":   {Missing: []string{"s3: no gateway or interface endpoint"}},
	} {
		dryRunPrivateFor = func(context.Context, *aws.Client, *aws.LaunchConfig) (aws.PrivateCheck, error) { return check, nil }
		r := &launchReadiness{}
		finishReadiness(context.Background(), nil, &aws.LaunchConfig{Region: "us-east-1", NoPublicIP: true, SubnetID: "subnet-1"}, r)
		if r.Ready || !strings.HasPrefix(r.Overridden, "Not ready (overridden): ") || !strings.Contains(r.Overridden, "(subnet & endpoints)") {
			t.Errorf("%s: %+v", name, r)
		}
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
