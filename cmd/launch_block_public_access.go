package cmd

import (
	"context"
	"fmt"
	"io"

	"github.com/spf13/cobra"

	"github.com/spore-host/spawn/pkg/aws"
)

// VPC Block Public Access (#1691). New Isengard and Merlon accounts are
// created with BPA set to block-ingress, which drops the replies to an
// instance's connections through the internet gateway: a spore with a public
// IP cannot reach S3, and retires at boot after the user has paid for it. So
// every launch path reads the region's BPA settings before anything is
// created and refuses a launch BPA blocks (aws.Client.PreflightBlockPublicAccess).
// A --no-public-ip launch's NAT route and egress proxy are checked by its
// subnet check (aws.Client.PreflightNoPublicIP), which has the subnet's
// network in hand. aws.Client.Launch checks again, from the client's cache.

// allowBlockPublicAccessFlag is the escape hatch every command that launches
// registers (addAllowBlockPublicAccessFlag), bound to allowBlockPublicAccess:
// aws.Client.Launch refuses a launch BPA blocks on every path, so every path
// needs a way past it. internal/iamcoverage holds every command whose code
// reaches the BPA read to registering it.
const allowBlockPublicAccessFlag = "allow-block-public-access"

// allowBlockPublicAccessUsage is the flag's help.
const allowBlockPublicAccessUsage = "Launch even when VPC Block Public Access blocks the way the instance reaches S3 and EC2: " +
	"its public IP's internet gateway (or, for spawn launch --no-public-ip, a NAT route or the egress proxy). " +
	"Before anything is created spawn reads the region's BPA mode and exclusions and refuses such a launch, which would retire at boot; " +
	"new Isengard and Merlon accounts are created with block-ingress. What BPA blocks is still printed. " +
	"See " + aws.BlockPublicAccessDocURL

// addAllowBlockPublicAccessFlag registers --allow-block-public-access on c.
func addAllowBlockPublicAccessFlag(c *cobra.Command) {
	c.Flags().BoolVar(&allowBlockPublicAccess, allowBlockPublicAccessFlag, false, allowBlockPublicAccessUsage)
}

// preflightBlockPublicAccessFor runs aws.Client.PreflightBlockPublicAccess. A
// package-level seam so tests need no AWS.
var preflightBlockPublicAccessFor = func(ctx context.Context, awsClient *aws.Client, config *aws.LaunchConfig, internet []string, out io.Writer) (aws.BPACheck, error) {
	return awsClient.PreflightBlockPublicAccess(ctx, config, internet, out)
}

// preflightBlockPublicAccess refuses a launch with a public IP that VPC Block
// Public Access would block, unless --allow-block-public-access. A failed
// read is warned about, not refused. internet are the launch's needs only a
// NAT route meets beyond what the config names (noPublicIPInternetNeeds), for
// a pinned subnet whose own route or endpoints may get it past BPA.
func preflightBlockPublicAccess(ctx context.Context, awsClient *aws.Client, config *aws.LaunchConfig, internet []string, out io.Writer) error {
	if config.NoPublicIP {
		return nil
	}
	_, err := preflightBlockPublicAccessFor(ctx, awsClient, config, internet, out)
	return err
}

// preflightSweepBlockPublicAccess is preflightBlockPublicAccess for every
// foreground sweep member with a public IP: each lands in its own region and
// subnet, so each is checked (through the client's cache, once per region and
// placement). indexes are the members' parameter-set numbers, for the error
// (nil: their positions).
func preflightSweepBlockPublicAccess(ctx context.Context, awsClient *aws.Client, cfgs []*aws.LaunchConfig, indexes []int, out io.Writer) error {
	for i, cfg := range cfgs {
		if cfg == nil || cfg.NoPublicIP {
			continue
		}
		idx := i
		if indexes != nil {
			idx = indexes[i]
		}
		if _, err := preflightBlockPublicAccessFor(ctx, awsClient, cfg, nil, out); err != nil {
			return fmt.Errorf("parameter set %d: %w", idx, err)
		}
	}
	return nil
}

// scheduleBlockPublicAccessCheck is `spawn schedule create`'s
// detachedBootstrap.publicAccessOf: each member checked now, with
// --allow-block-public-access, and, in each region where BPA is on, one
// warning that the schedule's later runs are not checked again.
func scheduleBlockPublicAccessCheck(ctx context.Context, client *aws.Client, out io.Writer) func(cfg *aws.LaunchConfig) error {
	warned := map[string]bool{}
	return func(cfg *aws.LaunchConfig) error {
		cfg.AllowBlockPublicAccess = cfg.AllowBlockPublicAccess || allowBlockPublicAccess
		check, err := preflightBlockPublicAccessFor(ctx, client, cfg, nil, out)
		if err != nil {
			return err
		}
		if check.BPA.On() && !warned[check.BPA.Region] {
			warned[check.BPA.Region] = true
			fmt.Fprintf(out, "⚠️  VPC Block Public Access is %s in %s. spawn checked it for this schedule's members now; its runs "+
				"come later and are not checked again, so if an exclusion is removed or BPA tightened before a run, that run's "+
				"members retire at boot. More: %s\n", check.BPA.Mode, check.BPA.Region, aws.BlockPublicAccessDocURL)
		}
		return nil
	}
}

// detachedBlockPublicAccessCheck is the production
// detachedBootstrap.publicAccessOf: a detached sweep member with a public IP
// is checked at --detach, with the caller's credentials, because the
// orchestrator launches it without the check.
func detachedBlockPublicAccessCheck(ctx context.Context, client *aws.Client, out io.Writer) func(cfg *aws.LaunchConfig) error {
	return func(cfg *aws.LaunchConfig) error {
		return preflightBlockPublicAccess(ctx, client, cfg, nil, out)
	}
}
