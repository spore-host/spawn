package doctor

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
)

// mockProber lets each probe be stubbed per-test. Nil error funcs default to pass.
type mockProber struct {
	expectedAccount string
	credErr         error
	acct            string
	regionErr       error
	ec2DescribeErr  error
	ec2LaunchErr    error
	iamErr          error
	sporedErr       error
	vpcErr          error
	bpaDetail       string
	bpaErr          error
	boundaryErr     error
	lifecycleErr    error
	ssmErr          error
	reaperErr       error
	sweepRoleErr    error
	nitroErr        error
	route53Err      error
	leaseErr        error
	truffleErr      error
	awscliErr       error
	sshErr          error
}

func (m mockProber) SpawnVersion() string                           { return "1.2.3" }
func (m mockProber) TruffleAvailable() (string, error)              { return "1.0.0", m.truffleErr }
func (m mockProber) AWSCLIAvailable() (string, error)               { return "aws-cli/2.32.0", m.awscliErr }
func (m mockProber) SSHKeyPresent() (string, error)                 { return "~/.ssh/id_ed25519", m.sshErr }
func (m mockProber) Credentials(context.Context) (string, error)    { return m.acct, m.credErr }
func (m mockProber) ExpectedAccount() string                        { return m.expectedAccount }
func (m mockProber) Region(context.Context) (string, error)         { return "us-east-1", m.regionErr }
func (m mockProber) EC2Describe(context.Context) error              { return m.ec2DescribeErr }
func (m mockProber) EC2LaunchPermission(context.Context) error      { return m.ec2LaunchErr }
func (m mockProber) IAMInstanceProfileAccess(context.Context) error { return m.iamErr }
func (m mockProber) SporedRolePresent(context.Context) (string, error) {
	return "spored-instance-role", m.sporedErr
}
func (m mockProber) VPCAndSubnet(context.Context) (string, error) {
	return "vpc-abc / 3 subnets", m.vpcErr
}
func (m mockProber) PermissionsBoundary(context.Context) (string, error) {
	return "arn:aws:iam::1:policy/spore-host/spawn-instance-boundary (schema v1, current)", m.boundaryErr
}
func (m mockProber) UserLifecyclePolicy(context.Context) (string, error) {
	return "arn:aws:iam::1:policy/spore-host/spawn-user-lifecycle, attached to role r", m.lifecycleErr
}
func (m mockProber) BlockPublicAccess(context.Context) (string, error) {
	if m.bpaDetail == "" && m.bpaErr == nil {
		return "off in us-east-1", nil
	}
	return m.bpaDetail, m.bpaErr
}
func (m mockProber) SSMAvailable(context.Context) (string, error)     { return "reachable", m.ssmErr }
func (m mockProber) ReaperConfigured(context.Context) (string, error) { return "enforce", m.reaperErr }
func (m mockProber) SweepCrossAccountRole(context.Context) (string, error) {
	return "SpawnSweepCrossAccountRole, policy v1 (current)", m.sweepRoleErr
}
func (m mockProber) Route53Available(context.Context) (string, error) {
	return "12 zones", m.route53Err
}
func (m mockProber) IdleTeardownLease(context.Context) (string, error) {
	return "spore-host-lifecycle is writable in us-east-1", m.leaseErr
}
func (m mockProber) NitroCoverage(context.Context) (string, error) {
	return "163 Nitro instance types (v6:44 v5:14 v4:53 v3:19 v2:33)", m.nitroErr
}

func find(r *Report, name string) *Check {
	for i := range r.Checks {
		if r.Checks[i].Name == name {
			return &r.Checks[i]
		}
	}
	return nil
}

func TestRun_AllPass(t *testing.T) {
	r := Run(context.Background(), mockProber{acct: "123456789012"})
	if !r.OK() {
		t.Fatalf("expected OK, got not-OK; checks: %+v", r.Checks)
	}
	// account shows the resolved id
	if c := find(r, "account"); c == nil || c.Status != Pass || c.Detail != "123456789012" {
		t.Errorf("account check = %+v", c)
	}
}

func TestRun_BadCredentialsSkipsDownstream(t *testing.T) {
	r := Run(context.Background(), mockProber{credErr: errors.New("no creds")})
	if r.OK() {
		t.Fatal("expected not-OK when credentials fail")
	}
	if c := find(r, "AWS credentials"); c == nil || c.Status != Fail {
		t.Errorf("credentials should Fail, got %+v", c)
	}
	// Downstream AWS checks must be Skip, not Fail (no cascade).
	for _, name := range []string{"region", "EC2 describe permission", "VPC & subnet"} {
		if c := find(r, name); c == nil || c.Status != Skip {
			t.Errorf("%s should be Skip after cred failure, got %+v", name, c)
		}
	}
}

func TestRun_ExpectedAccountMismatchFails(t *testing.T) {
	r := Run(context.Background(), mockProber{acct: "111111111111", expectedAccount: "999999999999"})
	c := find(r, "account")
	if c == nil || c.Status != Fail {
		t.Fatalf("account mismatch should Fail, got %+v", c)
	}
	if !strings.Contains(c.Fix, "999999999999") {
		t.Errorf("fix should mention the expected account, got %q", c.Fix)
	}
	if r.OK() {
		t.Error("report should not be OK on account mismatch")
	}
}

func TestRun_CorePermFailIsFatal_OptionalIsWarn(t *testing.T) {
	r := Run(context.Background(), mockProber{
		acct:         "123456789012",
		ec2LaunchErr: denied("UnauthorizedOperation"),
		reaperErr:    errors.New("not configured"),
		route53Err:   errors.New("no zones"),
	})
	if c := find(r, "EC2 launch permission"); c == nil || c.Status != Fail {
		t.Errorf("EC2 launch perm should Fail, got %+v", c)
	}
	if c := find(r, "TTL reaper backstop"); c == nil || c.Status != Warn {
		t.Errorf("reaper should Warn (optional), got %+v", c)
	}
	if c := find(r, "Route 53 (DNS)"); c == nil || c.Status != Warn {
		t.Errorf("route53 should Warn (optional), got %+v", c)
	}
	if r.OK() {
		t.Error("a core permission Fail must make the report not-OK")
	}
}

func TestRun_WarnsDoNotBlock(t *testing.T) {
	// Only optional/warn-level probes fail → report is still OK (launchable).
	r := Run(context.Background(), mockProber{
		acct:       "123456789012",
		truffleErr: errors.New("not found"),
		reaperErr:  errors.New("none"),
		sshErr:     errors.New("no key"),
	})
	if !r.OK() {
		t.Errorf("warnings alone should not block; checks: %+v", r.Checks)
	}
}

// TestReaperWarnDoesNotPrependAnUnprovenClaim is the doctor half of spawn#624.
//
// The reaper line used to be assembled here as
//
//	"no out-of-band reaper configured; TTL is enforced in-instance by spored only: " + errText(err)
//
// prepended to EVERY non-nil result — including the case where the probe could not
// determine coverage at all. Combined with a prober that always returned an error,
// the check printed an identical warning in every account whether a reaper covered it
// or not, which is why a real 13-day leak went unremarked. The consequence is now
// stated by the prober, which knows which case it is.
func TestReaperWarnDoesNotPrependAnUnprovenClaim(t *testing.T) {
	r := Run(context.Background(), mockProber{
		reaperErr: errors.New("could not determine coverage (iam:GetRole: AccessDenied)"),
	})

	c := find(r, "TTL reaper backstop")
	if c == nil {
		t.Fatal("no reaper check in the report")
	}
	if c.Status != Warn {
		t.Errorf("status = %v, want Warn", c.Status)
	}
	if strings.Contains(c.Fix, "no out-of-band reaper configured") {
		t.Errorf("doctor must not assert the reaper is absent when the probe only said it "+
			"could not tell; the prober's own wording should pass through:\n%s", c.Fix)
	}
	if !strings.Contains(c.Fix, "could not determine coverage") {
		t.Errorf("the prober's verdict must survive into the finding:\n%s", c.Fix)
	}
}

// TestReaperPassNamesItsEvidence: a Pass has to say HOW coverage was established, so
// an operator can tell an in-account reaper from a cross-account grant.
func TestReaperPassNamesItsEvidence(t *testing.T) {
	r := Run(context.Background(), mockProber{}) // reaperErr nil => Pass with detail "enforce"
	c := find(r, "TTL reaper backstop")
	if c == nil || c.Status != Pass {
		t.Fatalf("expected a Pass, got %+v", c)
	}
	if c.Detail == "" {
		t.Error("a passing reaper check must report the evidence it found, not just pass silently")
	}
}

// TestNitroCoverageIsAWarnNotAFail: every region has some Nitro capacity, so
// this check can never block a launch. It reports an environment constraint —
// the same category as Route 53 access or reaper coverage — and must not turn a
// ready account into a failing one.
func TestNitroCoverageIsAWarnNotAFail(t *testing.T) {
	r := Run(context.Background(), mockProber{nitroErr: errors.New("newest generation is v3")})

	c := find(r, "Nitro fleet")
	if c == nil {
		t.Fatal("no 'Nitro fleet' check in the report")
	}
	if c.Status != Warn {
		t.Errorf("status = %v, want Warn — a region's Nitro fleet is a constraint, not a "+
			"prerequisite, and cannot fail a launch", c.Status)
	}
	// And it must not drag the whole report down: doctor exits non-zero only on
	// Fail, so a warn here has to leave OK() true.
	if !r.OK() {
		t.Error("a Nitro warning made the report not-OK, so 'spawn doctor' would exit 1 " +
			"on an account that is perfectly able to launch")
	}
}

// TestNitroCoveragePassReportsTheSpread: the detail is the whole value of the
// check, since it cannot fail. A pass with an empty detail would be a line that
// says nothing.
func TestNitroCoveragePassReportsTheSpread(t *testing.T) {
	r := Run(context.Background(), mockProber{})

	c := find(r, "Nitro fleet")
	if c == nil {
		t.Fatal("no 'Nitro fleet' check in the report")
	}
	if c.Status != Pass {
		t.Fatalf("status = %v, want Pass", c.Status)
	}
	if c.Detail == "" {
		t.Error("passed with no detail — the generation spread is the only thing this " +
			"check contributes, so an empty detail makes it noise")
	}
	for _, want := range []string{"Nitro instance types", "v6:"} {
		if !strings.Contains(c.Detail, want) {
			t.Errorf("detail %q does not mention %q", c.Detail, want)
		}
	}
}

// #1161: when credentials fail, every AWS-dependent check must be listed as
// skipped. The expected set is discovered from a passing run — every check
// after "AWS credentials" — not written out, so a new check cannot be forgotten.
func TestSkippedListNamesEveryAWSCheck(t *testing.T) {
	pass := Run(context.Background(), mockProber{acct: "123456789012"})
	var want []string
	after := false
	for _, c := range pass.Checks {
		if after {
			want = append(want, c.Name)
		}
		if c.Name == "AWS credentials" {
			after = true
		}
	}
	if len(want) == 0 {
		t.Fatal("found no checks after AWS credentials — the discovery is broken")
	}
	failed := Run(context.Background(), mockProber{credErr: errors.New("no creds")})
	for _, name := range want {
		if c := find(failed, name); c == nil || c.Status != Skip {
			t.Errorf("check %q runs when credentials are valid but is not listed as skipped when they fail (got %+v)", name, c)
		}
	}
}

// #1161: the VPC hint names the real flag, and an account with no default VPC
// but with subnets is a Warn — launches passing --subnet-id work there.
func TestVPCHintNamesTheRealFlagAndNoDefaultVPCIsAWarn(t *testing.T) {
	r := Run(context.Background(), mockProber{acct: "123456789012", vpcErr: fmt.Errorf("%w in us-east-1", ErrNoDefaultVPC)})
	c := find(r, "VPC & subnet")
	if c == nil || c.Status != Warn {
		t.Fatalf("no default VPC with subnets present should Warn, got %+v", c)
	}
	if !r.OK() {
		t.Error("a missing default VPC alone must not block: launches can pass --subnet-id")
	}
	for _, err := range []error{fmt.Errorf("%w in us-east-1", ErrNoDefaultVPC), fmt.Errorf("%w: no default VPC and no subnet found in us-east-1", ErrNoSubnet)} {
		c := find(Run(context.Background(), mockProber{acct: "1", vpcErr: err}), "VPC & subnet")
		if !strings.Contains(c.Fix, "--subnet-id") || strings.Contains(c.Fix+" ", "--subnet ") || strings.Contains(c.Fix, "--subnet:") {
			t.Errorf("VPC hint must name --subnet-id (the launch flag), got %q", c.Fix)
		}
	}
	if c := find(Run(context.Background(), mockProber{acct: "1", vpcErr: fmt.Errorf("%w: no default VPC and no subnet found in us-east-1", ErrNoSubnet)}), "VPC & subnet"); c.Status != Fail {
		t.Errorf("a region with no subnet at all cannot launch anything; want Fail, got %v", c.Status)
	}
}

// #1161: --dns goes through the spore.host DNS updater, so missing Route 53
// access in the user's account must not be reported as breaking it.
func TestRoute53HintDoesNotClaimDNSBreaks(t *testing.T) {
	c := find(Run(context.Background(), mockProber{acct: "1", route53Err: errors.New("AccessDenied")}), "Route 53 (DNS)")
	if c == nil || c.Status != Warn {
		t.Fatalf("route53 should Warn, got %+v", c)
	}
	if strings.Contains(c.Fix, "won't work") {
		t.Errorf("hint claims --dns breaks without Route 53 access; it does not: %q", c.Fix)
	}
	if !strings.Contains(c.Fix, "DNS updater") {
		t.Errorf("hint should say --dns goes through the DNS updater: %q", c.Fix)
	}
}

// spawn#1654: a lease table this identity cannot write is reported here, as
// a Warn (informational: no launch depends on it), and never a Fail.
func TestIdleTeardownLeaseIsInformational(t *testing.T) {
	c := find(Run(context.Background(), mockProber{acct: "1", leaseErr: errors.New("idle teardown unavailable: the spore-host-lifecycle lease table isn't writable by arn:x")}), "idle teardown")
	if c == nil || c.Status != Warn || !strings.Contains(c.Fix, "isn't writable by arn:x") {
		t.Fatalf("idle teardown check %+v, want a Warn naming the principal", c)
	}
	if c := find(Run(context.Background(), mockProber{acct: "1"}), "idle teardown"); c == nil || c.Status != Pass {
		t.Errorf("a writable lease: %+v, want Pass", c)
	}
}
