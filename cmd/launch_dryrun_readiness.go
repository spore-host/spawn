package cmd

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"

	"github.com/spore-host/spawn/pkg/aws"
	"github.com/spore-host/spawn/pkg/awsfault"
	"github.com/spore-host/spawn/pkg/doctor"
)

// The account readiness a real launch depends on, in a dry run (#1699). A
// tester's --dry-run passed and the launch then retired at boot (VPC Block
// Public Access, #1691). So the dry run now makes the checks the launch's
// outcome turns on: credentials, region, the permissions boundary (without
// which the launch's role setup is refused), and, through
// ensureAMIAndPreflight, VPC Block Public Access and the subnet's endpoints.
// One that fails stops the dry run with doctor's verdict form, "Not ready:
// <blocker> (<check>)". What a dry run still cannot prove is said too.

// launchReadiness is the plan's account-readiness section.
type launchReadiness struct {
	Ready  bool             `json:"ready_to_launch"`
	Checks []readinessCheck `json:"checks"`
	// Overridden is the verdict when an override let a blocker through:
	// "Not ready (overridden): …". Empty otherwise.
	Overridden string `json:"overridden,omitempty"`
	// NotProven is what a dry run cannot check without launching.
	NotProven []string `json:"not_proven"`
	// Unverified is what the dry run could not verify, each with its check:
	// nothing is known to refuse the launch, so it is ready, but the
	// verdict says "Ready to launch, unverified: …" (#1699 final review).
	Unverified []string `json:"unverified,omitempty"`
}

// unverify records a check that could not be verified: a warning, and a
// reason for the verdict.
func (r *launchReadiness) unverify(name, detail, reason string) {
	r.Checks = append(r.Checks, readinessCheck{Name: name, Status: "warn", Detail: detail})
	r.Unverified = append(r.Unverified, reason+" ("+name+")")
}

// readinessCheck is one check the dry run made, passed (or warned: a read
// that failed is unknown, not a blocker).
type readinessCheck struct {
	Name   string `json:"name"`
	Status string `json:"status"`
	Detail string `json:"detail,omitempty"`
}

// dryRunNotProven is what a dry run cannot prove.
var dryRunNotProven = []string{
	"that EC2 has capacity for the type in the AZ when it launches (or Spot capacity, for --spot)",
	"the IAM writes the launch makes (the spored role, the security group, the key pair, RunInstances itself); spawn doctor checks RunInstances with a DryRun",
	"that the instance's traffic gets through what spawn does not read: service control policies, network ACLs, security groups, DNS and proxies",
	"that the AMI boots and the bootstrap completes",
}

// The account reads the dry run makes; package-level seams so tests need no
// AWS.
var (
	dryRunAccountFor  = func(ctx context.Context, c *aws.Client) (string, error) { return c.GetAccountID(ctx) }
	dryRunBoundaryFor = func(ctx context.Context, c *aws.Client) (aws.BoundaryStatus, error) {
		return c.PermissionsBoundaryStatus(ctx)
	}
	dryRunCreatableFor = func(ctx context.Context, c *aws.Client) (*bool, string) { return c.BoundaryCreatable(ctx) }
	dryRunBPAFor       = func(ctx context.Context, c *aws.Client, cfg aws.LaunchConfig) (aws.BPACheck, error) {
		return c.CheckLaunchBlockPublicAccess(ctx, cfg)
	}
	dryRunPrivateFor = func(ctx context.Context, c *aws.Client, cfg *aws.LaunchConfig) (aws.PrivateCheck, error) {
		return preflightNoPublicIPFor(ctx, c, cfg, noPublicIPInternetNeeds(), io.Discard)
	}
)

// notReady is a dry run's refusal: doctor's verdict form, then why.
func notReady(reason, check string, err error) error {
	//lint:ignore ST1005 the verdict line, shown to the user as-is (#1699)
	return fmt.Errorf("Not ready: %s (%s)\n\n%w", reason, check, err)
}

// setupMissing is a dry run's refusal when what blocks the launch is what
// `spawn setup-account` provisions: doctor's verdict line for that, then
// the blocker and why.
func setupMissing(reason, check string, err error) error {
	return fmt.Errorf("%s\n\n%s (%s): %w", doctor.VerdictSetupMissing, reason, check, err)
}

// accountUnresolved is why the account could not be resolved, by the
// error's class (awsfault), for the dry run's verdict.
func accountUnresolved(err error) string {
	switch awsfault.Classify(err) {
	case awsfault.Credentials:
		return "these AWS credentials do not work"
	case awsfault.Permissions:
		return "these credentials may not resolve their account"
	case awsfault.Network, awsfault.Endpoint:
		return "spawn could not reach AWS"
	}
	return "spawn could not resolve the account"
}

// launchTouchesIAM reports whether the launch would create or update an
// instance role, which needs the permissions boundary, and why not when it
// would not: --instance-profile names an existing profile, and a nested
// spore writes no IAM (ensureIAMProfile).
func launchTouchesIAM(ctx context.Context, c *aws.Client, cfg *aws.LaunchConfig) (bool, string) {
	switch {
	case cfg.IamInstanceProfile != "" || instanceProfile != "":
		return false, "not needed: --instance-profile names an existing profile, so the launch creates and updates no role"
	}
	if arn, err := nestedCallerARN(ctx, c); err == nil {
		if role, _ := aws.NestedSpawnRoleFromCallerARN(arn); role != "" {
			return false, "not needed: this is a nested spore, which makes no IAM changes"
		}
	}
	return true, ""
}

// checkAccountReadiness makes the checks ensureAMIAndPreflight does not:
// credentials, region and the permissions boundary.
func checkAccountReadiness(ctx context.Context, c *aws.Client, cfg *aws.LaunchConfig) (*launchReadiness, error) {
	r := &launchReadiness{NotProven: dryRunNotProven}
	acct, err := dryRunAccountFor(ctx, c)
	if err != nil {
		return r, notReady(accountUnresolved(err), "AWS credentials", err)
	}
	r.Checks = append(r.Checks, readinessCheck{Name: "AWS credentials", Status: "pass", Detail: "account " + acct})
	if cfg.Region == "" {
		return r, notReady("no region is set", "region", errors.New("pass --region, or set AWS_REGION or a profile region"))
	}
	r.Checks = append(r.Checks, readinessCheck{Name: "region", Status: "pass", Detail: cfg.Region})
	if touches, why := launchTouchesIAM(ctx, c, cfg); !touches {
		r.Checks = append(r.Checks, readinessCheck{Name: "permissions boundary", Status: "pass", Detail: why})
		return r, nil
	}
	s, err := dryRunBoundaryFor(ctx, c)
	if s.Partition != "" && s.Partition != "aws" {
		// The boundary read is the launch's own ARN, in the caller's
		// partition (#1780); most of the launch's other IAM ARNs are in the
		// aws partition only (#1701).
		r.unverify("permissions boundary", fmt.Sprintf("these credentials are in the %s partition, and spawn still builds most of its "+
			"launches' IAM ARNs in the aws partition only, so launches here are not supported yet (%s)", s.Partition, aws.ForeignPartitionIssue),
			"launches outside the aws partition are not supported yet ("+aws.ForeignPartitionIssue+")")
	}
	switch {
	case err != nil && boundaryReadRefused(err):
		// The launch reads the boundary before it creates or updates a
		// role, and a read these credentials may not make refuses it the
		// same way (#1699 third review).
		return r, notReady("these credentials may not read the spawn permissions boundary", "permissions boundary", fmt.Errorf(
			"%w. The launch reads it before it creates or updates an instance role and is refused the same way: grant "+
				"iam:GetPolicy on it (see the IAM baseline), or pass --instance-profile to use a profile that exists", err))
	case err != nil:
		// A throttle or a 5xx: not certain to refuse the launch (#1699
		// final review), so a warning, and unverified.
		r.unverify("permissions boundary", fmt.Sprintf("could not read it (%v); the launch's instance role setup needs it", err),
			"the spawn permissions boundary could not be read")
	case !s.Exists:
		creatable, why := dryRunCreatableFor(ctx, c)
		switch {
		case creatable != nil && !*creatable:
			// The only blocker the dry run has found is what setup-account
			// provisions: doctor's verdict for that (#1699 targeted check).
			return r, setupMissing("the spawn permissions boundary is missing", "permissions boundary", fmt.Errorf(
				"%s does not exist and these credentials may not create it, so the launch's instance role setup is refused. "+
					"An administrator runs `spawn setup-account` once per account; `spawn doctor` checks the rest of the account's setup", s.ARN))
		case creatable != nil:
			r.Checks = append(r.Checks, readinessCheck{Name: "permissions boundary", Status: "warn",
				Detail: s.ARN + " does not exist; these credentials may create IAM policies, so this launch creates it"})
		default:
			r.unverify("permissions boundary", fmt.Sprintf("%s does not exist, and spawn could not tell whether these credentials may "+
				"create it (%s); if they may not, the launch's instance role setup is refused (an administrator runs `spawn setup-account`)",
				s.ARN, why), "spawn could not tell whether these credentials may create the missing permissions boundary")
		}
	case s.Matches == nil:
		r.Checks = append(r.Checks, readinessCheck{Name: "permissions boundary", Status: "warn",
			Detail: "present, but spawn could not tell whether it is this spawn's: " + s.Unread})
	case s.Newer():
		r.Checks = append(r.Checks, readinessCheck{Name: "permissions boundary", Status: "warn",
			Detail: fmt.Sprintf("%s is newer than this spawn's (schema v%d; this spawn's is v%d): the launch uses it as it is, "+
				"and this spawn's `spawn setup-account` will not replace it; upgrade spawn", s.ARN, s.Schema, aws.SpawnInstanceBoundarySchema())})
	case !*s.Matches:
		r.Checks = append(r.Checks, readinessCheck{Name: "permissions boundary", Status: "warn",
			Detail: s.ARN + "'s document differs from this spawn's; if an older spawn wrote it, an administrator runs `spawn setup-account`"})
	default:
		r.Checks = append(r.Checks, readinessCheck{Name: "permissions boundary", Status: "pass", Detail: "current"})
	}
	return r, nil
}

// dryRunKey marks a context as a dry run's.
type dryRunKey struct{}

// withDryRun marks ctx as a dry run's, so a check the launch would refuse
// for a transient read failure records it rather than stopping the dry run
// (#1699 targeted check).
func withDryRun(ctx context.Context) context.Context {
	return context.WithValue(ctx, dryRunKey{}, true)
}

// isDryRun reports whether ctx is a dry run's.
func isDryRun(ctx context.Context) bool { v, _ := ctx.Value(dryRunKey{}).(bool); return v }

// boundaryReadRefused reports whether a failed read is one these
// credentials may not make (awsfault Permissions or Credentials), which
// refuses the launch whatever happens; a transient or unclassified failure
// (a throttle, a 5xx, a timeout) is not certain to.
func boundaryReadRefused(err error) bool {
	switch awsfault.Classify(err) {
	case awsfault.Permissions, awsfault.Credentials:
		return true
	}
	return false
}

// preflightNotReady is ensureAMIAndPreflight's refusal for VPC Block Public
// Access or the subnet's endpoints in the verdict form; any other error as it
// is.
func preflightNotReady(err error) error {
	switch {
	case awsfault.Classify(err) == awsfault.Credentials:
		return notReady("these AWS credentials do not work", "AWS credentials", err)
	case errors.Is(err, aws.ErrBlockPublicAccess):
		return notReady("VPC Block Public Access blocks this launch", "VPC Block Public Access", err)
	case errors.Is(err, aws.ErrPrivateNetworkIncomplete):
		return notReady("the subnet cannot reach what a private instance needs", "subnet & endpoints", err)
	case errors.Is(err, aws.ErrPrivateNetworkUnread) && boundaryReadRefused(err):
		// These credentials may not read the subnet, so the launch is
		// refused the same way (#1699 targeted check). A transient failure
		// is recorded as unverified instead (preflightNoPublicIP).
		return notReady("these credentials may not read the subnet, and a launch is refused without that check", "subnet & endpoints", err)
	}
	return err
}

// overridden records a check an override let through: it is not ready, and
// the verdict says so (#1699 review). The first one is the verdict's.
func (r *launchReadiness) overridden(name, reason, detail string) {
	r.Checks = append(r.Checks, readinessCheck{Name: name, Status: "warn", Detail: detail})
	if r.Overridden == "" {
		r.Overridden = fmt.Sprintf("Not ready (overridden): %s (%s)", reason, name)
	}
}

// finishReadiness adds what ensureAMIAndPreflight checked: VPC Block Public
// Access for a public-IP launch (from the client's cache) and the subnet for
// a --no-public-ip one. What an override (--allow-block-public-access,
// --allow-missing-endpoints) let through is a warning, and the verdict is
// "Not ready (overridden)", never "Ready to launch". For BPA that is only
// the case a launch is refused in, the untouched default VPC (#1691 fourth
// review); what BPA may block anywhere else, and on a --no-public-ip
// launch, is a warning that leaves the dry run ready.
func finishReadiness(ctx context.Context, c *aws.Client, cfg *aws.LaunchConfig, r *launchReadiness) {
	if cfg.NoPublicIP {
		check, err := dryRunPrivateFor(ctx, c, cfg)
		// What the preflight warned about BPA, which it printed nowhere
		// here (#1699 third review): a warning, not a pass.
		for i, w := range check.BPAWarnings {
			if i == 0 {
				r.unverify("VPC Block Public Access", w, "spawn could not tell whether VPC Block Public Access blocks the subnet's way out")
				continue
			}
			r.Checks = append(r.Checks, readinessCheck{Name: "VPC Block Public Access", Status: "warn", Detail: w})
		}
		counted := ", VPC Block Public Access counted"
		if !check.BPARead || len(check.BPAWarnings) > 0 {
			counted = ""
		}
		switch {
		case err != nil:
			r.unverify("subnet & endpoints", "could not check it: "+err.Error(), "the subnet could not be checked")
		case check.Unread != "":
			// The read failed, which refuses a launch, and the override let
			// it through unchecked (#1699 final review): never a pass.
			r.overridden("subnet & endpoints", "spawn could not check the subnet, and the launch goes ahead unchecked",
				check.Unread+" (--allow-missing-endpoints)")
		case !check.OK():
			r.overridden("subnet & endpoints", "the subnet cannot reach what a private instance needs; the instance will likely retire at boot",
				"subnet "+cfg.SubnetID+" cannot reach: "+strings.Join(check.Missing, "; ")+" (--allow-missing-endpoints)")
		default:
			r.Checks = append(r.Checks, readinessCheck{Name: "subnet & endpoints", Status: "pass",
				Detail: "subnet " + cfg.SubnetID + " reaches what a private instance needs" + counted})
		}
	} else if check, err := dryRunBPAFor(ctx, c, *cfg); err != nil {
		r.unverify("VPC Block Public Access", "could not read it: "+err.Error(), "VPC Block Public Access could not be read")
	} else {
		switch {
		case check.Blocked:
			r.overridden("VPC Block Public Access", "VPC Block Public Access blocks this launch; it will likely retire at boot",
				check.Summary()+" (--allow-block-public-access)")
		case check.Unknown != "":
			r.unverify("VPC Block Public Access", check.Summary(), "spawn could not tell whether VPC Block Public Access blocks this launch")
		case check.BPA.On() && (check.Target.NoDefaultVPC || check.Target.NoDefaultSubnet):
			// As the preflight warns: a launch with no subnet has nowhere to
			// land, and BPA is on wherever it goes (#1699 final review).
			r.Checks = append(r.Checks, readinessCheck{Name: "VPC Block Public Access", Status: "warn", Detail: check.Summary()})
		default:
			r.Checks = append(r.Checks, readinessCheck{Name: "VPC Block Public Access", Status: "pass", Detail: check.Summary()})
		}
	}
	r.Ready = r.Overridden == ""
}

// renderReadiness writes the readiness section and the verdict, last.
func renderReadiness(out io.Writer, r *launchReadiness) {
	if r == nil {
		return
	}
	fmt.Fprintln(out)
	fmt.Fprintln(out, "Account readiness:")
	for _, c := range r.Checks {
		sym := "✓"
		if c.Status == "warn" {
			sym = "⚠"
		}
		fmt.Fprintf(out, "  %s %s: %s\n", sym, c.Name, c.Detail)
	}
	fmt.Fprintln(out, "A dry run cannot prove:")
	for _, n := range r.NotProven {
		fmt.Fprintf(out, "  - %s\n", n)
	}
	fmt.Fprintln(out)
	if r.Overridden != "" {
		fmt.Fprintln(out, r.Overridden)
		return
	}
	if len(r.Unverified) > 0 {
		fmt.Fprintln(out, doctor.VerdictUnverifiedPrefix+r.Unverified[0])
		return
	}
	fmt.Fprintln(out, doctor.VerdictReady)
}
