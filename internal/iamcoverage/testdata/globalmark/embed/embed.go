// Package embed is the library half of the globalmark fixture (spawn#1754):
// exported entry points another program could call, which no command of the
// fixture's main does. It is type-checked by the test and never built or
// run.
package embed

import (
	"context"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	ec2types "github.com/aws/aws-sdk-go-v2/service/ec2/types"

	"github.com/spore-host/spawn/pkg/lifecyclemark"
)

const sporedProfile = "spored-instance-profile"

func input() *ec2.RunInstancesInput {
	return &ec2.RunInstancesInput{
		MinCount: aws.Int32(1), MaxCount: aws.Int32(1),
		IamInstanceProfile: &ec2types.IamInstanceProfileSpecification{Name: aws.String(sporedProfile)},
	}
}

// Launch runs an instance on spawn's profile and marks nothing. The gate
// must report it.
func Launch(ctx context.Context, cfg aws.Config) error {
	_, err := ec2.NewFromConfig(cfg).RunInstances(ctx, input())
	return err
}

// MarkedLaunch marks first. The gate must not report it.
func MarkedLaunch(ctx context.Context, cfg aws.Config) error {
	if err := lifecyclemark.Mark(ctx, cfg, lifecyclemark.LaunchScopes(cfg.Region, sporedProfile)...); err != nil {
		return err
	}
	_, err := ec2.NewFromConfig(cfg).RunInstances(ctx, input())
	return err
}

// Launcher is an exported type whose method is an entry point too.
type Launcher struct{ Config aws.Config }

// Run runs an instance and marks nothing. The gate must report it.
func (l *Launcher) Run(ctx context.Context) error {
	_, err := ec2.NewFromConfig(l.Config).RunInstances(ctx, input())
	return err
}
