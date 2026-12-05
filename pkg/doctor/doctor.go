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
	// Launches never depend on it: a refused mark is silent, and only makes
	// the account "lease unavailable", never idle-torn-down. This check is
	// where that is said.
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

// ErrMustRemove is wrapped by a probe that found something spawn must never
// have created where it is: a Fail, not a Warn.
var ErrMustRemove = errors.New("must be removed")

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
		// Everything AWS-dependent is skipped. TestSkippedListNamesEveryAWSCheck
		// derives the expected set from a passing run, so a new check that is
		// missing here fails the test (Nitro fleet was, #1161).
		for _, name := range []string{
			"account", "region", "EC2 describe permission", "EC2 launch permission",
			"IAM instance-profile permission", "spored role", "VPC & subnet", "VPC Block Public Access",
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
	} else {
		add("region", Pass, region, "")
	}

	// Permission probes.
	checkErr := func(name string, err error, fix string) {
		if err != nil {
			add(name, Fail, "", fix+": "+errText(err))
		} else {
			add(name, Pass, "", "")
		}
	}
	checkErr("EC2 describe permission", p.EC2Describe(ctx), "grant ec2:Describe* (see the IAM baseline)")
	checkErr("EC2 launch permission", p.EC2LaunchPermission(ctx), "grant ec2:RunInstances (see the IAM baseline)")
	checkErr("IAM instance-profile permission", p.IAMInstanceProfileAccess(ctx), "grant iam:* on spored* + iam:PassRole (see the IAM baseline)")

	if detail, err := p.SporedRolePresent(ctx); err != nil {
		add("spored role", Warn, "", "spored instance profile not found yet; spawn will create it on first launch if IAM permits: "+errText(err))
	} else {
		add("spored role", Pass, detail, "")
	}

	// No default VPC is a Warn, not a Fail, when the region has subnets (#1161):
	// launches that pass --subnet-id work, and doctor cannot know whether every
	// launch will. With no subnet anywhere in the region nothing can launch, so
	// that stays a Fail.
	if detail, err := p.VPCAndSubnet(ctx); errors.Is(err, ErrNoDefaultVPC) {
		add("VPC & subnet", Warn, "", errText(err)+"; pass --subnet-id on every launch (placement.subnet_id in a TaskSpec), or create a default VPC (aws ec2 create-default-vpc)")
	} else if err != nil {
		add("VPC & subnet", Fail, "", "no usable VPC/subnet in this region; create a default VPC, or a subnet to pass with --subnet-id: "+errText(err))
	} else {
		add("VPC & subnet", Pass, detail, "")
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
		r.Checks = append(r.Checks, Check{Name: "VPC Block Public Access", Status: Warn, Detail: detail, Fix: fix, BlocksDefaultLaunch: blocks})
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

	// Leave-no-trace's idle teardown (spawn#1654): informational, never a
	// Fail, since no launch depends on the lease.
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
