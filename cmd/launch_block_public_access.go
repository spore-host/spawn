package cmd

import (
	"context"
	"fmt"
	"io"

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

// preflightBlockPublicAccessFor runs aws.Client.PreflightBlockPublicAccess. A
// package-level seam so tests need no AWS.
var preflightBlockPublicAccessFor = func(ctx context.Context, awsClient *aws.Client, config *aws.LaunchConfig, out io.Writer) (aws.BPACheck, error) {
	return awsClient.PreflightBlockPublicAccess(ctx, config, out)
}

// preflightBlockPublicAccess refuses a launch with a public IP that VPC Block
// Public Access would block, unless --allow-block-public-access. A failed
// read is warned about, not refused.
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

// detachedBlockPublicAccessCheck is the production
// detachedBootstrap.publicAccessOf: a detached sweep member with a public IP
// is checked at --detach, with the caller's credentials, because the
// orchestrator launches it without the check.
func detachedBlockPublicAccessCheck(ctx context.Context, client *aws.Client, out io.Writer) func(cfg *aws.LaunchConfig) error {
	return func(cfg *aws.LaunchConfig) error {
		return preflightBlockPublicAccess(ctx, client, cfg, out)
	}
}
