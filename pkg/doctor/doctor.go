// Package doctor implements `spawn doctor`: a read-only preflight that checks
// whether the current environment is ready to launch and manage a spore instance.
// Each check reports one of three states so a user (or their cloud admin) can see
// exactly which prerequisite is missing before the first launch.
package doctor

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/spore-host/spawn/pkg/aws"
	"github.com/spore-host/spawn/pkg/awsfault"
)

// Status is the outcome of a single check.
type Status int

const (
	// Pass — the prerequisite is satisfied.
	Pass Status = iota
	// Warn — non-fatal: launch can proceed, but an optional/feature capability is
	// unavailable (e.g. no reaper backstop, no Route 53).
	Warn
	// Fail — a core prerequisite is missing; `spawn launch` would not succeed.
	Fail
	// Skip — the check couldn't run because a prerequisite check already failed
	// (e.g. can't test EC2 permissions if credentials are invalid).
	Skip
)

func (s Status) String() string {
	switch s {
	case Pass:
		return "pass"
	case Warn:
		return "warn"
	case Fail:
		return "fail"
	case Skip:
		return "skip"
	default:
		return "unknown"
	}
}

// Symbol returns the leading glyph used in human output.
func (s Status) Symbol() string {
	switch s {
	case Pass:
		return "✓"
	case Warn:
		return "⚠"
	case Fail:
		return "✗"
	case Skip:
		return "–"
	default:
		return "?"
	}
}

// Check is the result of one preflight check.
type Check struct {
	Name    string `json:"name"`
	Status  Status `json:"status"`
	Detail  string `json:"detail,omitempty"` // e.g. resolved account/region, or the value found
	Fix     string `json:"fix,omitempty"`    // actionable hint shown on Warn/Fail
	Skipped bool   `json:"-"`                // internal: convenience alias for Status==Skip
	// BlocksDefaultLaunch marks a Warn that a default `spawn launch` cannot
	// get past (VPC Block Public Access, #1691): not a Fail, since a launch
	// that avoids it can work, but the report must not say it is ready.
	BlocksDefaultLaunch bool `json:"blocks_default_launch,omitempty"`
	// SetupAccount marks a finding about what `spawn setup-account`
	// provisions (#1699): the permissions boundary, the user lifecycle
	// policy. Only an administrator can fix it.
	SetupAccount bool `json:"setup_account,omitempty"`
	// Blocker is what the verdict says about this check when it keeps the
	// report from being ready (a Fail, or BlocksDefaultLaunch): a phrase,
	// not the fix. Every check that can block sets one.
	Blocker string `json:"-"`
	// Unverified is what spawn could not verify, for a Warn that might
	// block a launch but cannot be shown to (a read that failed, a
	// simulation that could not answer): the verdict then says "Ready to
	// launch, unverified: …" (#1699 final review). "" otherwise.
	Unverified string `json:"unverified,omitempty"`
}

// UnverifiedError is a probe's error for something it could not verify: a
// Warn, with Reason for the verdict.
type UnverifiedError struct {
	Reason string
	Err    error
}

func (e *UnverifiedError) Error() string { return e.Err.Error() }
func (e *UnverifiedError) Unwrap() error { return e.Err }

// unverified wraps err as an UnverifiedError for reason.
func unverified(reason string, err error) error { return &UnverifiedError{Reason: reason, Err: err} }

// unverifiedReason is err's UnverifiedError's reason, or "".
func unverifiedReason(err error) string {
	var u *UnverifiedError
	if errors.As(err, &u) {
		return u.Reason
	}
	return ""
}

// Blocker is a check that keeps the report from being ready to launch, as
// the verdict and the JSON's blockers[] name it (#1699).
type Blocker struct {
	Check        string `json:"check"`
	Reason       string `json:"reason"`
	SetupAccount bool   `json:"setup_account,omitempty"`
}

// Blockers are the checks that keep the report from being ready, in report
// order: every Fail, and every Warn that blocks a default launch.
func (r *Report) Blockers() []Blocker {
	var out []Blocker
	for _, c := range r.Checks {
		if c.Status != Fail && !c.BlocksDefaultLaunch {
			continue
		}
		reason := c.Blocker
		if reason == "" {
			// Every check that can block names its blocker
			// (TestEveryBlockingCheckNamesItsBlocker); this is the backstop.
			reason = c.Name + " failed"
		}
		out = append(out, Blocker{Check: c.Name, Reason: reason, SetupAccount: c.SetupAccount})
	}
	return out
}

// AccountMismatchReport is the report when the --account / SPORE_ACCOUNT
// guard refused the client: the credentials work, for account got, not the
// expected want (from source). Nothing else is probed in an account the
// user said they did not mean.
func AccountMismatchReport(got, want, source string) *Report {
	return &Report{Checks: []Check{
		{Name: "AWS credentials", Status: Pass, Detail: "identity resolved"},
		{Name: "account", Status: Fail, Detail: got, Fix: fmt.Sprintf(
			"resolved account %s does not match the expected account %s (%s); spawn refuses to act until they agree", got, want, source),
			Blocker: fmt.Sprintf("these credentials are for account %s, not the expected %s", got, want)},
	}}
}

// ClientFailedReport is the report when no AWS client could be built from
// the environment: a failed credentials check, not a Go error.
func ClientFailedReport(err error) *Report {
	return &Report{Checks: []Check{{
		Name:    "AWS credentials",
		Status:  Fail,
		Fix:     "could not initialize an AWS client — run `aws login` or set a profile: " + err.Error(),
		Blocker: "spawn could not build an AWS client from these credentials",
	}}}
}

// addBoundary adds the permissions boundary's check from its probe's result.
func (r *Report) addBoundary(detail string, err error) {
	if err == nil {
		r.Checks = append(r.Checks, Check{Name: "permissions boundary", Status: Pass, Detail: detail})
		return
	}
	c := Check{Name: "permissions boundary", Status: Warn, Detail: detail, Fix: errText(err), SetupAccount: errors.Is(err, ErrSetupMissing),
		Unverified: unverifiedReason(err)}
	switch {
	case errors.Is(err, ErrBoundaryMissing):
		c.BlocksDefaultLaunch, c.Blocker = true, "the spawn permissions boundary is missing"
	case errors.Is(err, ErrBoundaryUnreadable):
		c.BlocksDefaultLaunch, c.Blocker = true, ErrBoundaryUnreadable.Error()
	}
	r.Checks = append(r.Checks, c)
}

// BoundaryVerdict is the verdict of a report whose only check is the
// permissions boundary, judged from what PermissionsBoundaryStatus and
// BoundaryCreatable read: what `spawn launch --dry-run` must agree with
// (#1699 targeted check).
func BoundaryVerdict(s aws.BoundaryStatus, err error, creatable *bool, why string) string {
	r := &Report{}
	r.addBoundary(boundaryVerdict(s, err, creatable, why))
	return r.Verdict()
}

// The verdicts (#1699).
const (
	VerdictReady        = "Ready to launch"
	VerdictSetupMissing = "Account setup missing: run 'spawn setup-account' (administrator)"
	// VerdictUnverifiedPrefix starts the verdict when nothing is known to
	// block a launch but something could not be verified (Check.Unverified).
	VerdictUnverifiedPrefix = VerdictReady + ", unverified: "
)

// Verdict is the report's one summary line: ready, the account's setup
// missing (when every blocker is what `spawn setup-account` provisions), or
// not ready with the first blocker and its check.
func (r *Report) Verdict() string {
	b := r.Blockers()
	if len(b) == 0 {
		for _, c := range r.Checks {
			if c.Unverified != "" {
				return fmt.Sprintf("%s%s (%s)", VerdictUnverifiedPrefix, c.Unverified, c.Name)
			}
		}
		return VerdictReady
	}
	setup := true
	for _, x := range b {
		setup = setup && x.SetupAccount
	}
	if setup {
		return VerdictSetupMissing
	}
	return fmt.Sprintf("Not ready: %s (%s)", b[0].Reason, b[0].Check)
}

// Report is the full set of checks plus a derived summary.
type Report struct {
	Checks []Check `json:"checks"`
}

// OK reports whether the environment is ready to launch: no Fail checks. Warns
// are acceptable (optional features), Skips only occur downstream of a Fail so
// they don't independently block.
func (r *Report) OK() bool {
	for _, c := range r.Checks {
		if c.Status == Fail {
			return false
		}
	}
	return true
}

// DefaultLaunchBlockedBy names the checks that block a default launch
// (Check.BlocksDefaultLaunch): while there is one, the environment is not
// ready to launch as the Quick Start does, though nothing failed.
func (r *Report) DefaultLaunchBlockedBy() []string {
	var out []string
	for _, c := range r.Checks {
		if c.BlocksDefaultLaunch {
			out = append(out, c.Name)
		}
	}
	return out
}

// Counts returns how many checks landed in each status.
func (r *Report) Counts() (pass, warn, fail, skip int) {
	for _, c := range r.Checks {
		switch c.Status {
		case Pass:
			pass++
		case Warn:
			warn++
		case Fail:
			fail++
		case Skip:
			skip++
		}
	}
	return
}

// Prober performs the individual environment probes. It is an interface so the
// runner can be unit-tested with a mock and the real implementation can wrap the
// AWS client. Every method is read-only. A probe returns (detail, error): a
// non-nil error becomes a Fail (or, for optional probes, a Warn) with the error
// text as the fix hint; the detail string is shown on success.
type Prober interface {
	// Local, no-AWS checks.
	SpawnVersion() string
	TruffleAvailable() (detail string, err error)
	AWSCLIAvailable() (detail string, err error)
	SSHKeyPresent() (detail string, err error)

	// Identity / region.
	Credentials(ctx context.Context) (accountID string, err error)
	ExpectedAccount() string // "" if the user didn't pin one (SPORE_ACCOUNT/--account)
	Region(ctx context.Context) (region string, err error)

	// Permission / resource probes (read-only AWS calls).
	EC2Describe(ctx context.Context) error
	EC2LaunchPermission(ctx context.Context) error // DryRun RunInstances
	IAMInstanceProfileAccess(ctx context.Context) error
	SporedRolePresent(ctx context.Context) (detail string, err error)
	// PermissionsBoundary reports the account's spawn-instance boundary
	// (#1699): present and current. An error wrapping ErrBoundaryMissing
	// blocks a default launch; one wrapping ErrSetupMissing (out of date) is
	// account setup; any other is a read that failed.
	PermissionsBoundary(ctx context.Context) (detail string, err error)
	// UserLifecyclePolicy reports the account's user lifecycle policy
	// (#1699): present, and attached to the caller where it can tell. An
	// error wrapping ErrSetupMissing is account setup; it never blocks a
	// launch (a refused lease mark is silent, #1676).
	UserLifecyclePolicy(ctx context.Context) (detail string, err error)
	VPCAndSubnet(ctx context.Context) (detail string, err error)
	// BlockPublicAccess reports whether the region's VPC Block Public Access
	// lets a default launch (a public IP in the default VPC) reach S3 and EC2
	// (#1691). An error wrapping ErrBlocksDefaultLaunch is a Warn that keeps
	// the report from being ready; any other error is a Warn. The detail is
	// shown either way.
	BlockPublicAccess(ctx context.Context) (detail string, err error)
	SSMAvailable(ctx context.Context) (detail string, err error)

	// SweepCrossAccountRole reports SpawnSweepCrossAccountRole, which detached
	// sweeps launch through (#1537): absent (spawn creates it on the first
	// detached sweep), present and current, or older than this spawn. An error
	// wrapping ErrMustRemove is a Fail; any other is a Warn.
	SweepCrossAccountRole(ctx context.Context) (detail string, err error)

	// Optional features → Warn (not Fail) when unavailable.
	ReaperConfigured(ctx context.Context) (detail string, err error)
	Route53Available(ctx context.Context) (detail string, err error)
	// IdleTeardownLease reports whether this identity can write the
	// shared-account lifecycle lease (spore-host-lifecycle, spawn#1654).
	// Launches never depend on it: a refused mark is silent. But a launch
	// that cannot mark is not fenced by the lease: an idle teardown of a
	// scope another creator marked (`spawn setup-account` marks the global
	// one) is not held off while it launches (spawn#1743). This check is
	// where that is said, and where the user is told to attach the policy.
	IdleTeardownLease(ctx context.Context) (detail string, err error)
	// NitroCoverage reports what the resolved region's Nitro fleet looks like.
	//
	// An environment fact, not an instance-type one — which is why it belongs
	// here and not on `launch`. Coverage varies enormously: us-east-1 offers 163
	// Nitro families (44 of them v6) while us-west-1 offers 70 (9 v6), so the
	// region genuinely constrains what you can run. A Warn means the region has
	// no current-generation families at all.
	NitroCoverage(ctx context.Context) (detail string, err error)
}

// ErrNoSubnet is wrapped by a VPCAndSubnet probe that found nowhere to
// launch: no default VPC and no subnet, or a default VPC with no subnet. A
// Fail: a launch there is refused whatever (#1699 targeted check).
var ErrNoSubnet = errors.New("no usable VPC or subnet")

// refused reports whether err is these credentials being refused (awsfault
// Permissions or Credentials): certain, so a Fail.
func refused(err error) bool {
	switch awsfault.Classify(err) {
	case awsfault.Permissions, awsfault.Credentials:
		return true
	}
	return false
}

// ErrMustRemove is wrapped by a probe that found something spawn must never
// have created where it is: a Fail, not a Warn.
var ErrMustRemove = errors.New("must be removed")

// ErrSetupMissing is wrapped by a probe that found something `spawn
// setup-account` provisions missing or out of date (#1699).
var ErrSetupMissing = errors.New("account setup missing")

// ErrBoundaryMissing is wrapped by a PermissionsBoundary probe when the
// boundary does not exist: a launch that creates or updates a role is then
// refused, unless the caller may create IAM policies. It blocks a default
// launch, and is account setup.
var ErrBoundaryMissing = fmt.Errorf("the spawn permissions boundary is missing (%w)", ErrSetupMissing)

// ErrBoundaryUnreadable is wrapped by a PermissionsBoundary probe whose
// read these credentials may not make (a permission or credentials failure,
// awsfault): a launch that creates or updates a role reads the boundary
// first and is refused the same way, so it blocks a default launch (#1699
// third review). It is not account setup: the identity's grant is.
var ErrBoundaryUnreadable = errors.New("these credentials may not read the spawn permissions boundary")

// ErrBlocksDefaultLaunch is wrapped by a probe that found something a
// default launch cannot get past, though a launch that avoids it can work:
// VPC Block Public Access blocking the default VPC (#1691).
var ErrBlocksDefaultLaunch = errors.New("a default launch would retire at boot")

// ErrNoDefaultVPC is wrapped by a VPCAndSubnet probe when the region has no
// default VPC but does have subnets, so launches passing --subnet-id still work.
var ErrNoDefaultVPC = errors.New("no default VPC")

// Run executes every check in dependency order and returns the report. Checks
// that depend on a failed prerequisite are marked Skip rather than run (so a bad
// credential doesn't produce a cascade of confusing permission failures).
func Run(ctx context.Context, p Prober) *Report {
	r := &Report{}
	add := func(name string, status Status, detail, fix string) {
		r.Checks = append(r.Checks, Check{Name: name, Status: status, Detail: detail, Fix: fix, Skipped: status == Skip})
	}

	// --- Local checks (never skipped) ---
	add("spawn version", Pass, p.SpawnVersion(), "")

	if detail, err := p.TruffleAvailable(); err != nil {
		add("truffle installed", Warn, "", "install truffle for capacity discovery: "+errText(err))
	} else {
		add("truffle installed", Pass, detail, "")
	}

	cliOK := true
	if detail, err := p.AWSCLIAvailable(); err != nil {
		cliOK = false
		add("AWS CLI available", Warn, "", "install AWS CLI v2.32.0+ for `aws login`: "+errText(err))
	} else {
		add("AWS CLI available", Pass, detail, "")
	}
	_ = cliOK

	if detail, err := p.SSHKeyPresent(); err != nil {
		add("SSH key", Warn, "", "no default SSH key found; spawn will generate a managed one: "+errText(err))
	} else {
		add("SSH key", Pass, detail, "")
	}

	// --- Credentials gate: everything below depends on valid credentials ---
	acct, credErr := p.Credentials(ctx)
	if credErr != nil {
		add("AWS credentials", Fail, "", "run `aws login` (or configure a profile/keys): "+errText(credErr))
		r.Checks[len(r.Checks)-1].Blocker = "these AWS credentials do not work"
		// Everything AWS-dependent is skipped. TestSkippedListNamesEveryAWSCheck
		// derives the expected set from a passing run, so a new check that is
		// missing here fails the test (Nitro fleet was, #1161).
		for _, name := range []string{
			"account", "region", "EC2 describe permission", "EC2 launch permission",
			"IAM instance-profile permission", "spored role", "permissions boundary", "user lifecycle policy",
			"VPC & subnet", "VPC Block Public Access",
			"Session Manager", "sweep cross-account role", "TTL reaper backstop", "idle teardown", "Route 53 (DNS)", "Nitro fleet",
		} {
			add(name, Skip, "", "requires valid credentials")
		}
		return r
	}
	add("AWS credentials", Pass, "identity resolved", "")

	// Account (+ optional expected-account match).
	if want := p.ExpectedAccount(); want != "" && want != acct {
		add("account", Fail, acct, fmt.Sprintf("resolved account %s does not match the expected account %s (SPORE_ACCOUNT/--account) — you may be pointed at the wrong account", acct, want))
		r.Checks[len(r.Checks)-1].Blocker = fmt.Sprintf("these credentials are for account %s, not the expected %s", acct, want)
	} else {
		detail := acct
		if want != "" {
			detail = acct + " (matches expected)"
		}
		add("account", Pass, detail, "")
	}

	// Region.
	region, regErr := p.Region(ctx)
	if regErr != nil {
		add("region", Fail, "", "set a region (--region, AWS_REGION, or profile default): "+errText(regErr))
		r.Checks[len(r.Checks)-1].Blocker = "no region is set"
	} else {
		add("region", Pass, region, "")
	}

	// Permission probes.
	// A Fail only when these credentials are refused (awsfault Permissions
	// or Credentials), which refuses the launch too; any other failure (a
	// throttle, a 5xx, a timeout, an instance-type restriction) is a
	// warning, and unverified (#1699 targeted check).
	checkErr := func(name string, err error, fix, blocker string) {
		switch {
		case err == nil:
			add(name, Pass, "", "")
		case errors.Is(err, ErrInstanceTypeRestricted):
			add(name, Warn, "", errText(err))
			r.Checks[len(r.Checks)-1].Unverified = "the instance types these credentials may launch were not checked"
		case refused(err):
			add(name, Fail, "", fix+": "+errText(err))
			r.Checks[len(r.Checks)-1].Blocker = blocker
		default:
			add(name, Warn, "", "could not check it: "+errText(err))
			r.Checks[len(r.Checks)-1].Unverified = name + " could not be checked"
		}
	}
	checkErr("EC2 describe permission", p.EC2Describe(ctx), "grant ec2:Describe* (see the IAM baseline)",
		"these credentials may not describe EC2")
	checkErr("EC2 launch permission", p.EC2LaunchPermission(ctx), "grant ec2:RunInstances (see the IAM baseline)",
		"these credentials may not launch EC2 instances")
	checkErr("IAM instance-profile permission", p.IAMInstanceProfileAccess(ctx), "grant iam:* on spored* + iam:PassRole (see the IAM baseline)",
		"these credentials may not manage spawn's instance profiles")

	if detail, err := p.SporedRolePresent(ctx); err != nil {
		add("spored role", Warn, "", "spored instance profile not found yet; spawn will create it on first launch if IAM permits: "+errText(err))
	} else {
		add("spored role", Pass, detail, "")
	}

	// What `spawn setup-account` provisions (#1699). The boundary caps every
	// role spawn creates: without it a launch that creates or updates one is
	// refused (unless the caller may create IAM policies), so a missing
	// boundary blocks a default launch. The user lifecycle policy only lets a
	// launch mark the lease, which no launch depends on.
	r.addBoundary(p.PermissionsBoundary(ctx))
	if detail, err := p.UserLifecyclePolicy(ctx); err != nil {
		r.Checks = append(r.Checks, Check{Name: "user lifecycle policy", Status: Warn, Detail: detail, Fix: errText(err),
			SetupAccount: errors.Is(err, ErrSetupMissing), Unverified: unverifiedReason(err)})
	} else {
		add("user lifecycle policy", Pass, detail, "")
	}

	// No default VPC is a Warn, not a Fail, when the region has subnets (#1161):
	// launches that pass --subnet-id work, and doctor cannot know whether every
	// launch will. With no subnet anywhere in the region nothing can launch, so
	// that stays a Fail.
	switch detail, err := p.VPCAndSubnet(ctx); {
	case err == nil:
		add("VPC & subnet", Pass, detail, "")
	case errors.Is(err, ErrNoDefaultVPC):
		add("VPC & subnet", Warn, "", errText(err)+"; pass --subnet-id on every launch (placement.subnet_id in a TaskSpec), or create a default VPC (aws ec2 create-default-vpc)")
	case errors.Is(err, ErrNoSubnet):
		add("VPC & subnet", Fail, "", "no usable VPC/subnet in this region; create a default VPC, or a subnet to pass with --subnet-id: "+errText(err))
		r.Checks[len(r.Checks)-1].Blocker = "the region has no usable VPC or subnet"
	case refused(err):
		add("VPC & subnet", Fail, "", "grant ec2:DescribeVpcs and ec2:DescribeSubnets (see the IAM baseline): "+errText(err))
		r.Checks[len(r.Checks)-1].Blocker = "these credentials may not describe the region's VPCs and subnets"
	default:
		add("VPC & subnet", Warn, "", "could not check it: "+errText(err))
		r.Checks[len(r.Checks)-1].Unverified = "the region's VPCs and subnets could not be read"
	}

	// VPC Block Public Access (#1691). New Isengard and Merlon accounts are
	// created with block-ingress, under which a default launch cannot reach S3
	// and retires at boot. A Warn, as a missing default VPC is (#1161): a
	// launch into an excluded subnet, or with --no-public-ip behind a NAT
	// gateway or VPC endpoints, still works. But while it blocks the default
	// launch the report does not say it is ready (DefaultLaunchBlockedBy).
	if detail, err := p.BlockPublicAccess(ctx); err != nil {
		blocks := errors.Is(err, ErrBlocksDefaultLaunch)
		fix := errText(err)
		if blocks {
			// The verdict says what blocks the launch; the sentinel is
			// for errors.Is.
			fix = strings.TrimPrefix(fix, ErrBlocksDefaultLaunch.Error()+": ")
		}
		c := Check{Name: "VPC Block Public Access", Status: Warn, Detail: detail, Fix: fix, BlocksDefaultLaunch: blocks,
			Unverified: unverifiedReason(err)}
		if blocks {
			c.Blocker = "VPC Block Public Access (" + detail + ") blocks a launch with a public IP in the default VPC"
		}
		r.Checks = append(r.Checks, c)
	} else {
		add("VPC Block Public Access", Pass, detail, "")
	}

	if detail, err := p.SSMAvailable(ctx); err != nil {
		add("Session Manager", Warn, "", "SSM not reachable; `spawn connect` SSM fallback won't work: "+errText(err))
	} else {
		add("Session Manager", Pass, detail, "")
	}

	// Detached sweeps' role (#1537): a Warn while it does not exist, since the
	// first detached sweep creates it; a Fail only where it must not exist.
	if detail, err := p.SweepCrossAccountRole(ctx); errors.Is(err, ErrMustRemove) {
		add("sweep cross-account role", Fail, "", errText(err))
		r.Checks[len(r.Checks)-1].Blocker = "a sweep cross-account role exists that must be removed"
	} else if err != nil {
		add("sweep cross-account role", Warn, "", errText(err))
	} else {
		add("sweep cross-account role", Pass, detail, "")
	}

	// Optional features → Warn when unavailable.
	//
	// The reaper probe now returns a real verdict (spawn#624), so the consequence is
	// stated by the prober rather than asserted here — this used to prepend "no
	// out-of-band reaper configured" to EVERY result, including the undetermined
	// case, which claimed more than the check knew.
	if detail, err := p.ReaperConfigured(ctx); err != nil {
		add("TTL reaper backstop", Warn, "", errText(err))
	} else {
		add("TTL reaper backstop", Pass, detail, "")
	}

	// Leave-no-trace's idle teardown (spawn#1654): a Warn, never a Fail,
	// since no launch depends on the lease; but one that cannot mark it is
	// not fenced against a teardown.
	if detail, err := p.IdleTeardownLease(ctx); err != nil {
		add("idle teardown", Warn, "", errText(err))
	} else {
		add("idle teardown", Pass, detail, "")
	}

	if detail, err := p.Route53Available(ctx); err != nil {
		add("Route 53 (DNS)", Warn, "", "Route 53 is not readable with these credentials. --dns does not need it: spored registers records through the spore.host DNS updater, not this account's Route 53. Only deploying your own updater (custom DNS) uses it (optional): "+errText(err))
	} else {
		add("Route 53 (DNS)", Pass, detail, "")
	}

	// Nitro fleet in this region (spawn#716 follow-on). A Warn, not a Fail: every
	// region has SOME Nitro capacity, so this cannot block a launch — but a region
	// without current-generation families limits what you can ask for, and that is
	// the kind of environment constraint doctor exists to surface.
	if detail, err := p.NitroCoverage(ctx); err != nil {
		add("Nitro fleet", Warn, "", errText(err))
	} else {
		add("Nitro fleet", Pass, detail, "")
	}

	return r
}

func errText(err error) string {
	if err == nil {
		return ""
	}
	return strings.TrimSpace(err.Error())
}
