package cmd

import (
	"context"
	"errors"
	"fmt"
	"io"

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
	// NotProven is what a dry run cannot check without launching.
	NotProven []string `json:"not_proven"`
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
	dryRunBPAFor = func(ctx context.Context, c *aws.Client, cfg aws.LaunchConfig) (aws.BPACheck, error) {
		return c.CheckLaunchBlockPublicAccess(ctx, cfg, noPublicIPInternetNeeds())
	}
)

// notReady is a dry run's refusal: doctor's verdict form, then why.
func notReady(reason, check string, err error) error {
	//lint:ignore ST1005 the verdict line, shown to the user as-is (#1699)
	return fmt.Errorf("Not ready: %s (%s)\n\n%w", reason, check, err)
}

// checkAccountReadiness makes the checks ensureAMIAndPreflight does not:
// credentials, region and the permissions boundary.
func checkAccountReadiness(ctx context.Context, c *aws.Client, cfg *aws.LaunchConfig) (*launchReadiness, error) {
	r := &launchReadiness{NotProven: dryRunNotProven}
	acct, err := dryRunAccountFor(ctx, c)
	if err != nil {
		return r, notReady("these AWS credentials do not work", "AWS credentials", err)
	}
	r.Checks = append(r.Checks, readinessCheck{Name: "AWS credentials", Status: "pass", Detail: "account " + acct})
	if cfg.Region == "" {
		return r, notReady("no region is set", "region", errors.New("pass --region, or set AWS_REGION or a profile region"))
	}
	r.Checks = append(r.Checks, readinessCheck{Name: "region", Status: "pass", Detail: cfg.Region})
	s, err := dryRunBoundaryFor(ctx, c)
	switch {
	case err != nil:
		r.Checks = append(r.Checks, readinessCheck{Name: "permissions boundary", Status: "warn",
			Detail: fmt.Sprintf("could not read it (%v); a launch that creates or updates an instance role needs it", err)})
	case !s.Exists:
		return r, notReady("the spawn permissions boundary is missing", "permissions boundary", fmt.Errorf(
			"%s does not exist, so the launch's instance role setup is refused unless these credentials may create IAM policies "+
				"(an administrator's first launch creates it). An administrator runs `spawn setup-account` once per account; "+
				"`spawn doctor` checks the rest of the account's setup", s.ARN))
	case !s.Current():
		r.Checks = append(r.Checks, readinessCheck{Name: "permissions boundary", Status: "warn",
			Detail: fmt.Sprintf("%s is schema v%d, older than this spawn's v%d; an administrator runs `spawn setup-account` to update it", s.ARN, s.Schema, s.Want)})
	default:
		r.Checks = append(r.Checks, readinessCheck{Name: "permissions boundary", Status: "pass", Detail: fmt.Sprintf("schema v%d, current", s.Schema)})
	}
	return r, nil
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
	}
	return err
}

// finishReadiness adds what ensureAMIAndPreflight checked: VPC Block Public
// Access for a public-IP launch (from the client's cache) and the subnet for
// a --no-public-ip one.
func finishReadiness(ctx context.Context, c *aws.Client, cfg *aws.LaunchConfig, r *launchReadiness) {
	if cfg.NoPublicIP {
		r.Checks = append(r.Checks, readinessCheck{Name: "subnet & endpoints", Status: "pass",
			Detail: "subnet " + cfg.SubnetID + " reaches what a private instance needs, VPC Block Public Access counted"})
	} else if check, err := dryRunBPAFor(ctx, c, *cfg); err != nil {
		r.Checks = append(r.Checks, readinessCheck{Name: "VPC Block Public Access", Status: "warn", Detail: "could not read it: " + err.Error()})
	} else {
		status := "pass"
		if check.Unknown != "" {
			status = "warn"
		}
		r.Checks = append(r.Checks, readinessCheck{Name: "VPC Block Public Access", Status: status, Detail: check.Summary()})
	}
	r.Ready = true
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
	fmt.Fprintln(out, doctor.VerdictReady)
}
