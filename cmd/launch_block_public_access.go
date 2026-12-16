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
// created (aws.Client.PreflightBlockPublicAccess). It refuses only a launch
// into the default VPC as AWS creates it, and warns about what BPA may block
// anywhere else. A --no-public-ip launch's NAT route and egress proxy are
// warned about by its subnet check (aws.Client.PreflightNoPublicIP), which
// has the subnet's network in hand. aws.Client.Launch checks again, from the
// client's cache.

// allowBlockPublicAccessFlag is the escape hatch every command that launches
// registers (addAllowBlockPublicAccessFlag), bound to allowBlockPublicAccess:
// aws.Client.Launch refuses a launch BPA blocks in the untouched default VPC
// on every path, so every path needs a way past it. internal/iamcoverage holds every command whose code
// reaches the BPA read to registering it.
const allowBlockPublicAccessFlag = "allow-block-public-access"

// allowBlockPublicAccessUsage is the flag's help.
const allowBlockPublicAccessUsage = "Launch even when spawn refuses because VPC Block Public Access blocks the instance's public IP: " +
	"before anything is created spawn reads the region's BPA mode and exclusions, and refuses a launch with a public IP into the " +
	"default VPC as AWS creates it when no exclusion opens it, since the instance would retire at boot (new Isengard and Merlon " +
	"accounts are created with block-ingress). Anywhere else, and for --no-public-ip, spawn only warns, and this flag changes nothing. " +
	"What BPA blocks is still printed. See " + aws.BlockPublicAccessDocURL

// addAllowBlockPublicAccessFlag registers --allow-block-public-access on c.
func addAllowBlockPublicAccessFlag(c *cobra.Command) {
	c.Flags().BoolVar(&allowBlockPublicAccess, allowBlockPublicAccessFlag, false, allowBlockPublicAccessUsage)
}

// defaultVPCOnlyRemedies are the BPA remedies of a command that launches
// into the default VPC with a public IP and has no flag to change either
// (#1702): `spawn app launch` and `spawn pool create`, whose messages then
// ask only for an exclusion on the VPC, not name a --subnet-id or
// --no-public-ip they do not have. Set on both the command's check and the
// LaunchConfig it launches, so Launch's repeat of the check prints the same
// text, which is not printed twice.
var defaultVPCOnlyRemedies = aws.BPARemedies{NoSubnetChoice: true, PublicIPOnly: true}

// publicIPOnlyRemedies are the BPA remedies of a command that can choose
// the subnet (--subnet-id) but has no --no-public-ip or egress proxy
// (#1702 review): `spawn burst` and `spawn service`.
var publicIPOnlyRemedies = aws.BPARemedies{PublicIPOnly: true}

// warmSeedRemedies are `spawn image import`'s for its warm seed, which
// launches into the default VPC with a public IP: its --subnet-id is Image
// Builder's, not the seed's. --no-warm builds no seed.
var warmSeedRemedies = aws.BPARemedies{NoSubnetChoice: true, PublicIPOnly: true,
	Also: []string{"pass --no-warm, which builds only the raw imported AMI and launches no warm seed (--subnet-id is Image Builder's subnet, not the seed's)"}}

// preflightBlockPublicAccessFor runs aws.Client.PreflightBlockPublicAccess. A
// package-level seam so tests need no AWS.
var preflightBlockPublicAccessFor = func(ctx context.Context, awsClient *aws.Client, config *aws.LaunchConfig, out io.Writer) (aws.BPACheck, error) {
	return awsClient.PreflightBlockPublicAccess(ctx, config, out)
}

// preflightBlockPublicAccess refuses a launch with a public IP that VPC Block
// Public Access blocks in the untouched default VPC, unless
// --allow-block-public-access, and warns about what it may block anywhere
// else. A failed read is warned about, not refused.
func preflightBlockPublicAccess(ctx context.Context, awsClient *aws.Client, config *aws.LaunchConfig, out io.Writer) error {
	if config.NoPublicIP {
		return nil
	}
	_, err := preflightBlockPublicAccessFor(ctx, awsClient, config, out)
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
		if _, err := preflightBlockPublicAccessFor(ctx, awsClient, cfg, out); err != nil {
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
		check, err := preflightBlockPublicAccessFor(ctx, client, cfg, out)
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
		return preflightBlockPublicAccess(ctx, client, cfg, out)
	}
}
