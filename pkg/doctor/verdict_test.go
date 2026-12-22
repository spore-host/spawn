package doctor

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"

	ec2types "github.com/aws/aws-sdk-go-v2/service/ec2/types"
	smithy "github.com/aws/smithy-go"
	smithyhttp "github.com/aws/smithy-go/transport/http"

	"github.com/spore-host/spawn/pkg/aws"
	"github.com/spore-host/spawn/pkg/footprintspawn"
)

// #1699: the text report ends with exactly one summary line, the verdict,
// and -o json mirrors it (ready_to_launch, verdict, blockers[]).
func TestVerdict(t *testing.T) {
	boundaryMissing := fmt.Errorf("%w: arn:aws:iam::1:policy/spore-host/spawn-instance-boundary does not exist", ErrBoundaryMissing)
	bpaBlocked := fmt.Errorf("%w: block-ingress in us-east-1 blocks a launch with a public IP", ErrBlocksDefaultLaunch)
	lifecycleMissing := fmt.Errorf("%w: the user lifecycle policy does not exist", ErrSetupMissing)
	cases := []struct {
		name     string
		p        mockProber
		verdict  string
		blockers []string
	}{
		{name: "everything passes", p: mockProber{acct: "1"}, verdict: VerdictReady},
		{name: "only the boundary is missing", p: mockProber{acct: "1", boundaryErr: boundaryMissing}, verdict: VerdictSetupMissing,
			blockers: []string{"permissions boundary"}},
		{name: "the tester's account: no setup-account, BPA block-ingress",
			p:       mockProber{acct: "1", boundaryErr: boundaryMissing, bpaDetail: "block-ingress in us-east-1", bpaErr: bpaBlocked},
			verdict: "Not ready: the spawn permissions boundary is missing (permissions boundary)", blockers: []string{"permissions boundary", "VPC Block Public Access"}},
		{name: "a core permission fails", p: mockProber{acct: "1", ec2LaunchErr: denied("UnauthorizedOperation")},
			verdict: "Not ready: these credentials may not launch EC2 instances (EC2 launch permission)", blockers: []string{"EC2 launch permission"}},
		{name: "the lifecycle policy is missing: launches still work", p: mockProber{acct: "1", lifecycleErr: lifecycleMissing}, verdict: VerdictReady},
		{name: "a boundary that cannot be read", p: mockProber{acct: "1", boundaryErr: errors.New("could not read it")}, verdict: VerdictReady},
	}
	for _, c := range cases {
		r := Run(context.Background(), c.p)
		if got := r.Verdict(); got != c.verdict {
			t.Errorf("%s: verdict = %q, want %q", c.name, got, c.verdict)
		}
		var text bytes.Buffer
		RenderText(&text, r)
		lines := strings.Split(strings.TrimRight(text.String(), "\n"), "\n")
		if last := lines[len(lines)-1]; last != c.verdict {
			t.Errorf("%s: last line = %q, want the verdict", c.name, last)
		}
		n := 0
		for _, l := range lines {
			if l == VerdictReady || l == VerdictSetupMissing || strings.HasPrefix(l, "Not ready") {
				n++
			}
		}
		if n != 1 {
			t.Errorf("%s: %d summary lines, want exactly one:\n%s", c.name, n, text.String())
		}
		var js bytes.Buffer
		if err := RenderJSON(&js, r); err != nil {
			t.Fatal(err)
		}
		var out struct {
			ReadyToLaunch bool      `json:"ready_to_launch"`
			Verdict       string    `json:"verdict"`
			Blockers      []Blocker `json:"blockers"`
		}
		if err := json.Unmarshal(js.Bytes(), &out); err != nil {
			t.Fatal(err)
		}
		var names []string
		for _, b := range out.Blockers {
			names = append(names, b.Check)
		}
		if out.Verdict != c.verdict || out.ReadyToLaunch != (len(c.blockers) == 0) || strings.Join(names, ",") != strings.Join(c.blockers, ",") ||
			out.Blockers == nil {
			t.Errorf("%s: JSON verdict=%q ready=%v blockers=%v, want %q, %v, %v", c.name, out.Verdict, out.ReadyToLaunch, out.Blockers,
				c.verdict, len(c.blockers) == 0, c.blockers)
		}
	}
}

// The setup-account checks are marked as such, and only the boundary's
// absence blocks a launch: the lifecycle policy never does (#1676).
func TestSetupAccountChecks(t *testing.T) {
	r := Run(context.Background(), mockProber{acct: "1",
		boundaryErr:  fmt.Errorf("%w: missing", ErrBoundaryMissing),
		lifecycleErr: fmt.Errorf("%w: missing", ErrSetupMissing)})
	b, l := find(r, "permissions boundary"), find(r, "user lifecycle policy")
	if b == nil || b.Status != Warn || !b.SetupAccount || !b.BlocksDefaultLaunch {
		t.Errorf("boundary check = %+v, want a setup-account Warn that blocks", b)
	}
	if l == nil || l.Status != Warn || !l.SetupAccount || l.BlocksDefaultLaunch {
		t.Errorf("lifecycle check = %+v, want a setup-account Warn that does not block", l)
	}
	if !r.OK() {
		t.Error("a setup-account Warn failed the report's exit code")
	}
	stale := Run(context.Background(), mockProber{acct: "1", boundaryErr: fmt.Errorf("%w: schema v0", ErrSetupMissing)})
	if c := find(stale, "permissions boundary"); c == nil || c.BlocksDefaultLaunch || !c.SetupAccount || stale.Verdict() != VerdictReady {
		t.Errorf("a stale boundary: %+v, verdict %q; want a setup-account Warn that does not block", c, stale.Verdict())
	}
}

// #1699 review, findings 8 and 9: a missing boundary blocks only when these
// credentials are known not to be able to create it (a launch that may,
// creates it); currency is the document's, not a Description's.
func TestBoundaryVerdict(t *testing.T) {
	arn := "arn:aws:iam::1:policy/spore-host/spawn-instance-boundary"
	yes, no := true, false
	if _, err := boundaryVerdict(aws.BoundaryStatus{ARN: arn}, nil, &no, ""); !errors.Is(err, ErrBoundaryMissing) ||
		!strings.Contains(err.Error(), "spawn setup-account") || !strings.Contains(err.Error(), arn) {
		t.Errorf("missing, may not create it: %v, want the blocker", err)
	}
	if _, err := boundaryVerdict(aws.BoundaryStatus{ARN: arn}, nil, &yes, ""); errors.Is(err, ErrBoundaryMissing) || !errors.Is(err, ErrSetupMissing) ||
		!strings.Contains(err.Error(), "first launch creates it") {
		t.Errorf("missing, may create it: %v, want a setup warning that does not block", err)
	}
	if _, err := boundaryVerdict(aws.BoundaryStatus{ARN: arn}, nil, nil, "iam:SimulatePrincipalPolicy: AccessDenied"); errors.Is(err, ErrBoundaryMissing) ||
		!errors.Is(err, ErrSetupMissing) || !strings.Contains(err.Error(), "could not tell") {
		t.Errorf("missing, creatability unknown: %v, want a setup warning that does not block", err)
	}
	if d, err := boundaryVerdict(aws.BoundaryStatus{ARN: arn, Exists: true, Matches: &no}, nil, nil, ""); !errors.Is(err, ErrSetupMissing) ||
		errors.Is(err, ErrBoundaryMissing) || d != "differs from this spawn's" {
		t.Errorf("another document: %q, %v", d, err)
	}
	if d, err := boundaryVerdict(aws.BoundaryStatus{ARN: arn, Exists: true, Matches: &yes}, nil, nil, ""); err != nil || !strings.Contains(d, "current") {
		t.Errorf("current: %q, %v", d, err)
	}
	// A boundary a newer spawn wrote is not one setup-account should replace:
	// "newer than this spawn's", a warning that is not account setup.
	newer := aws.BoundaryStatus{ARN: arn, Exists: true, Matches: &no, Schema: aws.SpawnInstanceBoundarySchema() + 1}
	if d, err := boundaryVerdict(newer, nil, nil, ""); err == nil || errors.Is(err, ErrSetupMissing) ||
		!strings.Contains(d, "newer than this spawn's") || !strings.Contains(err.Error(), "Upgrade spawn") {
		t.Errorf("a newer boundary: %q, %v; want a newer-than warning that is not account setup", d, err)
	}
	// One that declares an older schema, or none, still differs.
	for _, schema := range []int{0, aws.SpawnInstanceBoundarySchema() - 1} {
		older := aws.BoundaryStatus{ARN: arn, Exists: true, Matches: &no, Schema: schema}
		if d, err := boundaryVerdict(older, nil, nil, ""); !errors.Is(err, ErrSetupMissing) || d != "differs from this spawn's" {
			t.Errorf("an older boundary (schema %d): %q, %v", schema, d, err)
		}
	}
	// #1699 third review, finding 14: unknown is a warning, not a pass, and
	// not account setup (nothing says it is missing).
	if _, err := boundaryVerdict(aws.BoundaryStatus{ARN: arn, Exists: true, Unread: "its document could not be read"}, nil, nil, ""); err == nil ||
		errors.Is(err, ErrSetupMissing) || !strings.Contains(err.Error(), "could not be read") {
		t.Errorf("document unreadable: %v, want a warning that says so", err)
	}
	if _, err := boundaryVerdict(aws.BoundaryStatus{}, errors.New("AccessDenied"), nil, ""); err == nil || errors.Is(err, ErrSetupMissing) {
		t.Errorf("unreadable: %v, want a plain warning", err)
	}
}

// #1699 review, finding 13: setup-account does not create the user
// lifecycle policy in spore.host's infra account, on purpose: no warning.
func TestLifecyclePolicyNotUsedInTheInfraAccount(t *testing.T) {
	d, err := lifecyclePolicyVerdict(aws.LifecyclePolicyStatus{Account: footprintspawn.InfraAccountID, ARN: "arn"}, nil)
	if err != nil || d != "not used in spore.host's infra account" {
		t.Errorf("infra account: %q, %v", d, err)
	}
}

// #1699 review, finding 16: every check that can block names its blocker
// explicitly; the verdict never falls back to a fragment of a fix.
// Discovered: every probe fails, and every Fail or blocking Warn is held.
func TestEveryBlockingCheckNamesItsBlocker(t *testing.T) {
	fail := errors.New("boom")
	shapes := []mockProber{
		{credErr: fail},
		{acct: "1", expectedAccount: "2", regionErr: fail, ec2DescribeErr: denied("UnauthorizedOperation"), ec2LaunchErr: denied("UnauthorizedOperation"),
			iamErr: denied("AccessDenied"),
			vpcErr: fmt.Errorf("%w: no default VPC and no subnet found", ErrNoSubnet), sweepRoleErr: fmt.Errorf("%w: x", ErrMustRemove),
			boundaryErr: fmt.Errorf("%w: x", ErrBoundaryMissing), bpaDetail: "block-ingress in us-east-1",
			bpaErr: fmt.Errorf("%w: x", ErrBlocksDefaultLaunch)},
		{acct: "1", boundaryErr: fmt.Errorf("%w: x", ErrBoundaryUnreadable)},
	}
	// The reports cmd/doctor builds by hand, when no prober can run
	// (#1699 third review, finding 11).
	reports := []*Report{AccountMismatchReport("1", "2", "--account"), ClientFailedReport(fail)}
	for _, p := range shapes {
		reports = append(reports, Run(context.Background(), p))
	}
	found := 0
	for _, r := range reports {
		for _, c := range r.Checks {
			if c.Status != Fail && !c.BlocksDefaultLaunch {
				continue
			}
			found++
			if c.Blocker == "" {
				t.Errorf("check %q blocks with no Blocker phrase (fix %q)", c.Name, c.Fix)
			}
		}
	}
	if found < 12 {
		t.Fatalf("found %d blocking checks; the discovery has broken", found)
	}
}

func TestLifecyclePolicyVerdict(t *testing.T) {
	arn := "arn:aws:iam::1:policy/spore-host/spawn-user-lifecycle"
	yes, no := true, false
	if _, err := lifecyclePolicyVerdict(aws.LifecyclePolicyStatus{ARN: arn}, nil); !errors.Is(err, ErrSetupMissing) || !strings.Contains(err.Error(), "Launches still work") {
		t.Errorf("missing: %v", err)
	}
	if _, err := lifecyclePolicyVerdict(aws.LifecyclePolicyStatus{ARN: arn, Exists: true, Principal: "role dev", Attached: &no}, nil); !errors.Is(err, ErrSetupMissing) ||
		!strings.Contains(err.Error(), "not attached to role dev") {
		t.Errorf("unattached: %v", err)
	}
	if d, err := lifecyclePolicyVerdict(aws.LifecyclePolicyStatus{ARN: arn, Exists: true, Principal: "role dev", Attached: &yes}, nil); err != nil || !strings.Contains(d, "attached to role dev") {
		t.Errorf("attached: %q, %v", d, err)
	}
	if _, err := lifecyclePolicyVerdict(aws.LifecyclePolicyStatus{ARN: arn, Exists: true, Unknown: "AccessDenied"}, nil); err == nil ||
		errors.Is(err, ErrSetupMissing) || !strings.Contains(err.Error(), "could not tell") {
		t.Errorf("unknown attachment: %v, want a warning", err)
	}
}

// The hand-built reports' verdicts name what is wrong, not "<check> failed".
func TestHandBuiltReportsVerdicts(t *testing.T) {
	if v := AccountMismatchReport("111", "222", "SPORE_ACCOUNT").Verdict(); v != "Not ready: these credentials are for account 111, not the expected 222 (account)" {
		t.Errorf("mismatch verdict %q", v)
	}
	if v := ClientFailedReport(errors.New("no profile")).Verdict(); !strings.HasPrefix(v, "Not ready: spawn could not build an AWS client") {
		t.Errorf("client verdict %q", v)
	}
}

// #1699 third review, finding 14, through Run: an unknown boundary document
// or lifecycle attachment is a Warn, neither a Pass nor a blocker.
func TestUnknownSetupIsAWarning(t *testing.T) {
	p := mockProber{acct: "1", boundaryErr: errors.New("spawn could not tell"), lifecycleErr: errors.New("spawn could not tell")}
	r := Run(context.Background(), p)
	for _, name := range []string{"permissions boundary", "user lifecycle policy"} {
		var c Check
		for _, x := range r.Checks {
			if x.Name == name {
				c = x
			}
		}
		if c.Status != Warn || c.BlocksDefaultLaunch || c.SetupAccount {
			t.Errorf("%s: %+v, want a plain warning", name, c)
		}
	}
}

// #1699 third review, finding 15: a failed check keeps the short pointer to
// the IAM baseline, above the verdict, which stays last; a report with no
// failure has none.
func TestFailKeepsTheIAMBaselinePointer(t *testing.T) {
	render := func(p mockProber) []string {
		var text bytes.Buffer
		RenderText(&text, Run(context.Background(), p))
		return strings.Split(strings.TrimRight(text.String(), "\n"), "\n")
	}
	lines := render(mockProber{acct: "1", ec2LaunchErr: denied("UnauthorizedOperation")})
	at := -1
	for i, l := range lines {
		if strings.Contains(l, "IAM baseline (docs: reference/iam-permissions)") {
			at = i
		}
	}
	if at < 0 || at >= len(lines)-1 || !strings.HasPrefix(lines[len(lines)-1], "Not ready: ") {
		t.Errorf("a failed check: pointer at %d of %d lines, last %q", at, len(lines), lines[len(lines)-1])
	}
	for _, l := range render(mockProber{acct: "1", bpaDetail: "block-ingress in us-east-1", bpaErr: fmt.Errorf("%w: x", ErrBlocksDefaultLaunch)}) {
		if strings.Contains(l, "IAM baseline (docs:") {
			t.Errorf("no failure, but printed %q", l)
		}
	}
}

// #1699 third review, finding 9: a boundary read refused for permissions or
// credentials blocks a default launch, which reads it first; a transient
// failure is a plain warning.
func TestBoundaryReadRefusalBlocks(t *testing.T) {
	op := func(err error) error {
		return &smithy.OperationError{ServiceID: "IAM", OperationName: "GetPolicy", Err: err}
	}
	for name, c := range map[string]struct {
		err    error
		blocks bool
	}{
		"access denied": {op(&smithy.GenericAPIError{Code: "AccessDenied"}), true},
		"expired":       {op(&smithy.GenericAPIError{Code: "ExpiredToken"}), true},
		"network":       {op(&smithyhttp.RequestSendError{Err: errors.New("i/o timeout")}), false},
		"unclassified":  {errors.New("odd"), false},
	} {
		_, err := boundaryVerdict(aws.BoundaryStatus{}, c.err, nil, "")
		if errors.Is(err, ErrBoundaryUnreadable) != c.blocks || err == nil {
			t.Errorf("%s: %v", name, err)
		}
		r := Run(context.Background(), mockProber{acct: "1", boundaryErr: err})
		var bc Check
		for _, x := range r.Checks {
			if x.Name == "permissions boundary" {
				bc = x
			}
		}
		if bc.BlocksDefaultLaunch != c.blocks || bc.Status != Warn || bc.SetupAccount {
			t.Errorf("%s: check %+v", name, bc)
		}
		if c.blocks && r.Verdict() != "Not ready: these credentials may not read the spawn permissions boundary (permissions boundary)" {
			t.Errorf("%s: verdict %q", name, r.Verdict())
		}
	}
}

// #1699 final review, finding 5: "cannot mark the lifecycle lease" is said
// only when IAM's simulator denies a lease action; an identity whose
// policies grant them some other way (AdministratorAccess, an inline policy,
// a permission set) passes; when the simulator cannot say, the wording
// names the other grants instead of asserting.
func TestLifecycleVerdictFollowsTheSimulatedLeaseActions(t *testing.T) {
	arn := "arn:aws:iam::1:policy/spore-host/spawn-user-lifecycle"
	yes, no := true, false
	base := func(exists bool, attached, canMark *bool) aws.LifecyclePolicyStatus {
		return aws.LifecyclePolicyStatus{ARN: arn, Exists: exists, Principal: "role dev", Attached: attached, CanMark: canMark, MarkUnknown: "SimulatePrincipalPolicy: denied"}
	}
	if d, err := lifecyclePolicyVerdict(base(true, &no, &yes), nil); err != nil || !strings.Contains(d, "allow every lease action") {
		t.Errorf("unattached, but the lease actions allowed: %q, %v; want a pass", d, err)
	}
	if _, err := lifecyclePolicyVerdict(base(true, &no, &no), nil); !errors.Is(err, ErrSetupMissing) ||
		!strings.Contains(err.Error(), "no other policy grants the lease actions, so this identity's launches cannot mark") {
		t.Errorf("unattached, the lease actions denied: %v", err)
	}
	if _, err := lifecyclePolicyVerdict(base(true, &no, nil), nil); !errors.Is(err, ErrSetupMissing) ||
		!strings.Contains(err.Error(), "unless another policy grants the lease actions (spawn could not tell: SimulatePrincipalPolicy: denied)") {
		t.Errorf("unattached, the simulation refused: %v, want the softened wording", err)
	}
	if _, err := lifecyclePolicyVerdict(base(true, &yes, &no), nil); err == nil || errors.Is(err, ErrSetupMissing) ||
		!strings.Contains(err.Error(), "denies it some lease actions") {
		t.Errorf("attached, but denied: %v", err)
	}
	if _, err := lifecyclePolicyVerdict(base(false, nil, &yes), nil); !errors.Is(err, ErrSetupMissing) ||
		!strings.Contains(err.Error(), "its own launches mark the account's lifecycle lease") {
		t.Errorf("missing, the lease actions allowed: %v", err)
	}
	if _, err := lifecyclePolicyVerdict(base(false, nil, nil), nil); !errors.Is(err, ErrSetupMissing) ||
		!strings.Contains(err.Error(), "unless another policy grants the lease actions") {
		t.Errorf("missing, the simulation refused: %v", err)
	}
}

// #1699 final review, finding 3: a check spawn could not verify (a boundary
// read that failed for a reason that does not refuse a launch, a BPA read
// that failed) leaves the report ready, since nothing is certain to refuse
// the launch, but the verdict says what is unverified.
func TestUnverifiedVerdict(t *testing.T) {
	throttled := &smithy.OperationError{ServiceID: "IAM", OperationName: "GetPolicy", Err: &smithy.GenericAPIError{Code: "Throttling"}}
	_, boundaryErr := boundaryVerdict(aws.BoundaryStatus{}, throttled, nil, "")
	r := Run(context.Background(), mockProber{acct: "1", boundaryErr: boundaryErr})
	if v := r.Verdict(); v != "Ready to launch, unverified: the spawn permissions boundary could not be read (permissions boundary)" {
		t.Errorf("verdict %q", v)
	}
	var js bytes.Buffer
	if err := RenderJSON(&js, r); err != nil || !strings.Contains(js.String(), `"ready_to_launch": true`) ||
		!strings.Contains(js.String(), `"unverified": "the spawn permissions boundary could not be read"`) {
		t.Errorf("json: %v\n%s", err, js.String())
	}
	_, bpaErr := bpaVerdict(aws.BPACheck{}, errors.New("denied"))
	if v := Run(context.Background(), mockProber{acct: "1", bpaErr: bpaErr}).Verdict(); !strings.HasPrefix(v, VerdictUnverifiedPrefix+"VPC Block Public Access could not be read") {
		t.Errorf("BPA unread: %q", v)
	}
	// Creatability that cannot be told is unverified too, not a blocker.
	_, unknown := boundaryVerdict(aws.BoundaryStatus{ARN: "arn:aws:iam::1:policy/b"}, nil, nil, "implicitDeny")
	r = Run(context.Background(), mockProber{acct: "1", boundaryErr: unknown})
	if v := r.Verdict(); !strings.HasPrefix(v, VerdictUnverifiedPrefix+"spawn could not tell whether these credentials may create") {
		t.Errorf("creatability unknown: %q", v)
	}
	// A blocker still wins.
	if v := Run(context.Background(), mockProber{acct: "1", boundaryErr: unknown, ec2LaunchErr: denied("UnauthorizedOperation")}).Verdict(); !strings.HasPrefix(v, "Not ready: ") {
		t.Errorf("a blocker and an unverified check: %q", v)
	}
}

// #1699 final review, finding 1: the boundary read is the launch's own ARN,
// in the caller's partition (#1780); outside the aws partition doctor warns,
// naming #1701, which the launch's other IAM ARNs wait on.
func TestBoundaryVerdictOutsideTheAWSPartition(t *testing.T) {
	yes := true
	_, err := boundaryVerdict(aws.BoundaryStatus{ARN: "arn:aws:iam::1:policy/b", Exists: true, Matches: &yes, Partition: "aws-us-gov"}, nil, nil, "")
	if err == nil || !strings.Contains(err.Error(), "aws-us-gov partition") || !strings.Contains(err.Error(), aws.ForeignPartitionIssue) ||
		errors.Is(err, ErrBoundaryMissing) {
		t.Errorf("GovCloud: %v, want a warning naming the issue", err)
	}
	if _, err := boundaryVerdict(aws.BoundaryStatus{ARN: "arn:aws:iam::1:policy/b", Exists: true, Matches: &yes, Partition: "aws"}, nil, nil, ""); err != nil {
		t.Errorf("aws: %v", err)
	}
}

// denied is an SDK call refused for permissions, as the probes return it.
func denied(code string) error {
	return &smithy.OperationError{ServiceID: "EC2", OperationName: "RunInstances", Err: &smithy.GenericAPIError{Code: code, Message: "no"}}
}

// #1699 targeted check, finding 4: doctor's permission probes, and the VPC
// probe, Fail only when these credentials are refused, which refuses the
// launch too; a throttle, a 5xx or a timeout is a warning and unverified.
func TestProbesFailOnlyWhenRefused(t *testing.T) {
	throttled := &smithy.OperationError{ServiceID: "EC2", OperationName: "DescribeInstances", Err: &smithy.GenericAPIError{Code: "RequestLimitExceeded"}}
	for _, name := range []string{"EC2 describe permission", "EC2 launch permission", "IAM instance-profile permission", "VPC & subnet"} {
		set := func(p *mockProber, err error) {
			switch name {
			case "EC2 describe permission":
				p.ec2DescribeErr = err
			case "EC2 launch permission":
				p.ec2LaunchErr = err
			case "IAM instance-profile permission":
				p.iamErr = err
			default:
				p.vpcErr = err
			}
		}
		p := mockProber{acct: "1"}
		set(&p, denied("AccessDenied"))
		r := Run(context.Background(), p)
		if c := findCheckNamed(r, name); c.Status != Fail || c.Blocker == "" || r.OK() {
			t.Errorf("%s refused: %+v, want a Fail with a blocker", name, c)
		}
		p = mockProber{acct: "1"}
		set(&p, throttled)
		r = Run(context.Background(), p)
		if c := findCheckNamed(r, name); c.Status != Warn || c.Unverified == "" || !r.OK() ||
			!strings.HasPrefix(r.Verdict(), VerdictUnverifiedPrefix) {
			t.Errorf("%s throttled: %+v, verdict %q; want a warning, unverified", name, c, r.Verdict())
		}
	}
	// An instance-type restriction is a warning naming the type.
	restricted := fmt.Errorf("%w: refused for t3.micro", ErrInstanceTypeRestricted)
	r := Run(context.Background(), mockProber{acct: "1", ec2LaunchErr: restricted})
	if c := findCheckNamed(r, "EC2 launch permission"); c.Status != Warn || !strings.Contains(c.Fix, "t3.micro") || !r.OK() {
		t.Errorf("an instance-type restriction: %+v", c)
	}
}

// The RunInstances probe tells an instance-type restriction from a refusal
// of RunInstances itself by retrying with another type.
func TestLaunchPermissionVerdict(t *testing.T) {
	refusedErr := denied("UnauthorizedOperation")
	answers := func(byType map[ec2types.InstanceType]error) func(ec2types.InstanceType) error {
		return func(it ec2types.InstanceType) error { return byType[it] }
	}
	if err := launchPermissionVerdict(answers(nil)); err != nil {
		t.Errorf("authorized: %v", err)
	}
	err := launchPermissionVerdict(answers(map[ec2types.InstanceType]error{probeInstanceType: refusedErr}))
	if !errors.Is(err, ErrInstanceTypeRestricted) || !strings.Contains(err.Error(), "t3.micro") || !strings.Contains(err.Error(), "m5.large") {
		t.Errorf("refused for the probe's type only: %v", err)
	}
	if err := launchPermissionVerdict(answers(map[ec2types.InstanceType]error{probeInstanceType: refusedErr, probeAltInstanceType: refusedErr})); errors.Is(err, ErrInstanceTypeRestricted) || !refused(err) {
		t.Errorf("refused for both: %v, want the refusal", err)
	}
	throttled := &smithy.OperationError{ServiceID: "EC2", OperationName: "RunInstances", Err: &smithy.GenericAPIError{Code: "RequestLimitExceeded"}}
	if err := launchPermissionVerdict(answers(map[ec2types.InstanceType]error{probeInstanceType: throttled})); !errors.Is(err, throttled) {
		t.Errorf("throttled: %v, want it as is, without a retry", err)
	}
}

func findCheckNamed(r *Report, name string) Check {
	for _, c := range r.Checks {
		if c.Name == name {
			return c
		}
	}
	return Check{}
}

// #1699 targeted check, finding 2: outside the aws partition a certain
// blocker still wins over the partition's warning; anything else is
// unverified, naming #1701.
func TestBoundaryPartitionDoesNotHideABlocker(t *testing.T) {
	no := false
	_, err := boundaryVerdict(aws.BoundaryStatus{ARN: "arn:aws:iam::1:policy/b", Partition: "aws-us-gov"}, nil, &no, "")
	if !errors.Is(err, ErrBoundaryMissing) || unverifiedReason(err) != "" {
		t.Errorf("GovCloud, missing, may not create it: %v (unverified %q), want the blocker alone", err, unverifiedReason(err))
	}
	_, err = boundaryVerdict(aws.BoundaryStatus{ARN: "arn:aws:iam::1:policy/b", Partition: "aws-us-gov"}, nil, nil, "denied")
	if unverifiedReason(err) != foreignPartitionReason || !errors.Is(err, ErrSetupMissing) || !strings.Contains(err.Error(), aws.ForeignPartitionIssue) {
		t.Errorf("GovCloud, missing, cannot tell: %v (%q)", err, unverifiedReason(err))
	}
}

// #1699 targeted check, finding 6: outside the aws partition the lifecycle
// policy is not read, and doctor says it is unverified, as for the
// boundary, rather than reading another partition's ARN.
func TestLifecycleOutsideTheAWSPartition(t *testing.T) {
	_, err := lifecyclePolicyVerdict(aws.LifecyclePolicyStatus{ARN: "arn:aws:iam::1:policy/spore-host/spawn-user-lifecycle", Partition: "aws-cn"}, nil)
	if unverifiedReason(err) != foreignPartitionReason || !strings.Contains(err.Error(), "aws-cn partition") {
		t.Errorf("China: %v", err)
	}
	r := Run(context.Background(), mockProber{acct: "1", lifecycleErr: err})
	if v := r.Verdict(); !strings.HasPrefix(v, VerdictUnverifiedPrefix+foreignPartitionReason) {
		t.Errorf("verdict %q", v)
	}
}

// The RunInstances DryRun's refusal keeps the SDK error in its chain, so
// doctor classes it as a refusal (a Fail) and not an unknown (#1699
// targeted check).
func TestAuthorizedOrDryRunOK(t *testing.T) {
	err := authorizedOrDryRunOK(denied("UnauthorizedOperation"))
	if err == nil || !refused(err) || !strings.HasPrefix(err.Error(), "UnauthorizedOperation") {
		t.Errorf("unauthorized: %v (refused %v)", err, refused(err))
	}
	if err := authorizedOrDryRunOK(denied("DryRunOperation")); err != nil {
		t.Errorf("authorized: %v", err)
	}
}
