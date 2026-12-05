package cmd

import (
	"context"
	"testing"

	"github.com/spore-host/spawn/pkg/aws"
)

// withSetUpAccount makes a dry run's account reads see an account `spawn
// setup-account` has set up (#1699): the permissions boundary present and
// current. For tests of the rest of the dry run, whose emulated or faked
// account has no IAM policies.
func withSetUpAccount(t *testing.T) {
	t.Helper()
	prev := dryRunBoundaryFor
	dryRunBoundaryFor = func(context.Context, *aws.Client) (aws.BoundaryStatus, error) {
		matches := true
		return aws.BoundaryStatus{ARN: "arn:aws:iam::123456789012:policy/spore-host/spawn-instance-boundary", Exists: true, Matches: &matches}, nil
	}
	t.Cleanup(func() { dryRunBoundaryFor = prev })
}
