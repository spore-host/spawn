package cmd

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"testing"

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
	setUp   = aws.BoundaryStatus{ARN: "arn:aws:iam::123456789012:policy/spore-host/spawn-instance-boundary", Exists: true, Schema: 1, Want: 1}
	noSetUp = aws.BoundaryStatus{ARN: "arn:aws:iam::123456789012:policy/spore-host/spawn-instance-boundary", Want: 1}
)

// #1699 acceptance: on the tester's account (BPA block-ingress, no
// setup-account) the dry run says Not ready, with the first blocker, in
// doctor's form; so it does with only the boundary missing.
func TestDryRunIsNotReadyOnTheTestersAccount(t *testing.T) {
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
		"✓ permissions boundary: schema v1, current", "✓ VPC Block Public Access: off in us-east-1", "A dry run cannot prove:", "capacity"} {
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

// Credentials that do not work are the dry run's first blocker.
func TestDryRunCredentialsNotReady(t *testing.T) {
	prev := dryRunAccountFor
	dryRunAccountFor = func(context.Context, *aws.Client) (string, error) { return "", errors.New("ExpiredToken") }
	t.Cleanup(func() { dryRunAccountFor = prev })
	if _, err := checkAccountReadiness(context.Background(), nil, &aws.LaunchConfig{Region: "us-east-1"}); err == nil ||
		!strings.HasPrefix(err.Error(), "Not ready: these AWS credentials do not work (AWS credentials)") {
		t.Errorf("expired credentials: %v", err)
	}
}
