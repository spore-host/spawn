// Command globalmark is the input to TestGlobalMarkGateCatchesItsFixture
// (spawn#1754): launches the global lease gate must find unmarked, beside
// launches it must find marked. Each launch is its own RunInstances call, so
// a finding names the function it is in. It is type-checked by the test and
// never built or run.
package main

import (
	"context"
	"os"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	ec2types "github.com/aws/aws-sdk-go-v2/service/ec2/types"

	"github.com/spore-host/spawn/pkg/lifecyclemark"
)

const region = "eu-west-1"

// sporedProfile is spawn's shared instance profile: a global teardown may
// delete it.
const sporedProfile = "spored-instance-profile"

func main() {
	ctx := context.Background()
	cfg := aws.Config{}
	c := ec2.NewFromConfig(cfg)
	cond := len(os.Args) > 1

	// Marked: the gate must not report these.
	_ = markedLaunch(ctx, cfg, c)
	_ = markedGlobal(ctx, cfg, c)
	_ = markedThroughWrapper(ctx, cfg, c)
	_ = markedBeforeHelper(ctx, cfg, c)
	_ = markedClosureViaHelper(ctx, cfg, c)
	unmarkedHelperUser()

	// Unmarked: the gate must report each.
	_ = unresolvedProfile(ctx, cfg, c)
	_ = unresolvedThroughWrapper(ctx, cfg, c)
	_ = markAfterLaunch(ctx, cfg, c)
	_ = markAfterHelper(ctx, cfg, c)
	_ = markOnOneBranch(ctx, cfg, c, cond)
}

func input(profile string) *ec2.RunInstancesInput {
	return &ec2.RunInstancesInput{
		MinCount: aws.Int32(1), MaxCount: aws.Int32(1),
		IamInstanceProfile: &ec2types.IamInstanceProfileSpecification{Name: aws.String(profile)},
	}
}

// markedLaunch marks the scopes of the profile it runs.
func markedLaunch(ctx context.Context, cfg aws.Config, c *ec2.Client) error {
	if err := lifecyclemark.Mark(ctx, cfg, lifecyclemark.LaunchScopes(region, sporedProfile)...); err != nil {
		return err
	}
	_, err := c.RunInstances(ctx, input(sporedProfile))
	return err
}

// markedGlobal marks the global scope by name.
func markedGlobal(ctx context.Context, cfg aws.Config, c *ec2.Client) error {
	if err := lifecyclemark.Mark(ctx, cfg, region, lifecyclemark.ScopeGlobal); err != nil {
		return err
	}
	_, err := c.RunInstances(ctx, input(sporedProfile))
	return err
}

// scopesFor is a wrapper of LaunchScopes: what it marks is what its caller
// passes.
func scopesFor(r, profile string) []string {
	return lifecyclemark.LaunchScopes(r, profile)
}

// markedThroughWrapper passes spawn's profile through the wrapper.
func markedThroughWrapper(ctx context.Context, cfg aws.Config, c *ec2.Client) error {
	if err := lifecyclemark.Mark(ctx, cfg, scopesFor(region, sporedProfile)...); err != nil {
		return err
	}
	_, err := c.RunInstances(ctx, input(sporedProfile))
	return err
}

// markedBeforeHelper marks, then calls a helper that launches.
func markedBeforeHelper(ctx context.Context, cfg aws.Config, c *ec2.Client) error {
	if err := lifecyclemark.Mark(ctx, cfg, lifecyclemark.ScopeGlobal); err != nil {
		return err
	}
	return markedHelper(ctx, c)
}

// markedHelper launches; only markedBeforeHelper calls it, after its mark.
func markedHelper(ctx context.Context, c *ec2.Client) error {
	_, err := c.RunInstances(ctx, input(sporedProfile))
	return err
}

// callIt is a shared helper: the call graph sends it every closure any
// caller passes.
func callIt(fn func()) { fn() }

// markedClosureViaHelper marks, then makes a closure that launches and hands
// it to the shared helper.
func markedClosureViaHelper(ctx context.Context, cfg aws.Config, c *ec2.Client) error {
	if err := lifecyclemark.Mark(ctx, cfg, lifecyclemark.ScopeGlobal); err != nil {
		return err
	}
	callIt(func() { _, _ = c.RunInstances(ctx, input(sporedProfile)) })
	return nil
}

// unmarkedHelperUser reaches the shared helper with no mark, and launches
// nothing itself.
func unmarkedHelperUser() { callIt(func() {}) }

// unresolvedProfile marks before its profile is known: LaunchScopes of ""
// is the region alone, and the launch then runs spawn's profile.
func unresolvedProfile(ctx context.Context, cfg aws.Config, c *ec2.Client) error {
	if err := lifecyclemark.Mark(ctx, cfg, lifecyclemark.LaunchScopes(region, "")...); err != nil {
		return err
	}
	_, err := c.RunInstances(ctx, input(sporedProfile))
	return err
}

// unresolvedThroughWrapper is unresolvedProfile through the wrapper.
func unresolvedThroughWrapper(ctx context.Context, cfg aws.Config, c *ec2.Client) error {
	if err := lifecyclemark.Mark(ctx, cfg, scopesFor(region, "")...); err != nil {
		return err
	}
	_, err := c.RunInstances(ctx, input(sporedProfile))
	return err
}

// markAfterLaunch marks the global scope only once the instance runs.
func markAfterLaunch(ctx context.Context, cfg aws.Config, c *ec2.Client) error {
	if _, err := c.RunInstances(ctx, input(sporedProfile)); err != nil {
		return err
	}
	return lifecyclemark.Mark(ctx, cfg, lifecyclemark.ScopeGlobal)
}

// markAfterHelper calls a helper that launches, then marks.
func markAfterHelper(ctx context.Context, cfg aws.Config, c *ec2.Client) error {
	if err := unmarkedHelper(ctx, c); err != nil {
		return err
	}
	return lifecyclemark.Mark(ctx, cfg, lifecyclemark.ScopeGlobal)
}

// unmarkedHelper launches; markAfterHelper calls it before its mark.
func unmarkedHelper(ctx context.Context, c *ec2.Client) error {
	_, err := c.RunInstances(ctx, input(sporedProfile))
	return err
}

// markOnOneBranch marks on one path only, and launches on both.
func markOnOneBranch(ctx context.Context, cfg aws.Config, c *ec2.Client, cond bool) error {
	if cond {
		if err := lifecyclemark.Mark(ctx, cfg, lifecyclemark.ScopeGlobal); err != nil {
			return err
		}
	}
	_, err := c.RunInstances(ctx, input(sporedProfile))
	return err
}
