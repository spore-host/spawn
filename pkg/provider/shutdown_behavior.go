// The instance's OS-shutdown behaviour, kept in step with its lifecycle (#1695).

package provider

import (
	"context"
	"fmt"
	"sync"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	"github.com/aws/aws-sdk-go-v2/service/ec2/types"
	"github.com/spore-host/spawn/pkg/shutdownbehavior"
)

// ShutdownBehaviorSetter is the optional provider capability of keeping the
// instance's InstanceInitiatedShutdownBehavior in step with its lifecycle
// (#1695). The launch sets it from the lifecycle the instance starts with;
// `spored config set on-complete|idle-timeout|hibernate`, or an edit of the
// tags, can move the lifecycle between one that stops and one that
// terminates, and the launch may predate #1695. spored reads the attribute
// and sets it when it does not match. spored type-asserts for it, so a
// provider without one (local) has nothing to keep.
type ShutdownBehaviorSetter interface {
	// ShutdownFacts reports what decides the behaviour beyond the tags.
	ShutdownFacts(ctx context.Context) (ShutdownFacts, error)
	// ShutdownBehavior reads the instance's InstanceInitiatedShutdownBehavior
	// as EC2 has it now.
	ShutdownBehavior(ctx context.Context) (shutdownbehavior.Behavior, error)
	// SetShutdownBehavior sets the instance's InstanceInitiatedShutdownBehavior.
	SetShutdownBehavior(ctx context.Context, b shutdownbehavior.Behavior) error
}

// ShutdownFacts are the instance's own settings the shutdown behaviour
// depends on. Neither changes after launch.
type ShutdownFacts struct {
	// Hibernation: configured for hibernation (HibernationOptions), which
	// keeps EC2's stop whatever the tags say.
	Hibernation bool
	// Spot: a Spot instance. EC2 refuses to change the attribute on one
	// ("Modifying 'instanceInitiatedShutdownBehavior' is not supported for
	// spot instances"), so it keeps what the launch set.
	Spot bool
}

// Lifecycle is the lifecycle c gives spored, as far as the shutdown behaviour
// depends on it: the on-complete action and what an armed idle timeout does,
// in the order pkg/agent applies them. Hibernation configured at launch is not
// in the tags; see [ShutdownFacts].
func (c *Config) Lifecycle() shutdownbehavior.Lifecycle {
	return shutdownbehavior.Lifecycle{
		OnComplete: shutdownbehavior.ParseAction(c.OnComplete),
		Idle:       shutdownbehavior.IdleAction(c.IdleTimeout > 0, c.TerminateOnIdle, c.HibernateOnIdle),
	}
}

// shutdownAttrTimeout bounds each call, so a hung one cannot hold the sync
// (pkg/agent runs it off the monitor loop, #65).
const shutdownAttrTimeout = 15 * time.Second

// shutdownFactsCache holds the facts once read: they cannot change.
type shutdownFactsCache struct {
	mu    sync.Mutex
	facts *ShutdownFacts
}

// ShutdownFacts reads the instance's hibernation and Spot settings with one
// DescribeInstances, the first time it succeeds.
func (p *EC2Provider) ShutdownFacts(ctx context.Context) (ShutdownFacts, error) {
	p.shutdown.mu.Lock()
	defer p.shutdown.mu.Unlock()
	if p.shutdown.facts != nil {
		return *p.shutdown.facts, nil
	}
	f, err := readShutdownFacts(ctx, p.ec2Client, p.identity.InstanceID)
	if err != nil {
		return ShutdownFacts{}, err
	}
	p.shutdown.facts = &f
	return f, nil
}

// ShutdownBehavior reads this instance's InstanceInitiatedShutdownBehavior,
// with the role's ReadShutdownBehaviorOnlySelf grant (pkg/aws).
func (p *EC2Provider) ShutdownBehavior(ctx context.Context) (shutdownbehavior.Behavior, error) {
	return readShutdownBehavior(ctx, p.ec2Client, p.identity.InstanceID)
}

// SetShutdownBehavior sets this instance's InstanceInitiatedShutdownBehavior,
// with the role's ShutdownBehaviorOnlySelf grant (pkg/aws).
func (p *EC2Provider) SetShutdownBehavior(ctx context.Context, b shutdownbehavior.Behavior) error {
	return setShutdownBehavior(ctx, p.ec2Client, p.identity.InstanceID, b)
}

type describeInstancesAPI interface {
	DescribeInstances(ctx context.Context, in *ec2.DescribeInstancesInput, optFns ...func(*ec2.Options)) (*ec2.DescribeInstancesOutput, error)
}

type describeInstanceAttributeAPI interface {
	DescribeInstanceAttribute(ctx context.Context, in *ec2.DescribeInstanceAttributeInput, optFns ...func(*ec2.Options)) (*ec2.DescribeInstanceAttributeOutput, error)
}

type modifyInstanceAttributeAPI interface {
	ModifyInstanceAttribute(ctx context.Context, in *ec2.ModifyInstanceAttributeInput, optFns ...func(*ec2.Options)) (*ec2.ModifyInstanceAttributeOutput, error)
}

func readShutdownFacts(ctx context.Context, api describeInstancesAPI, instanceID string) (ShutdownFacts, error) {
	ctx, cancel := context.WithTimeout(ctx, shutdownAttrTimeout)
	defer cancel()
	out, err := api.DescribeInstances(ctx, &ec2.DescribeInstancesInput{InstanceIds: []string{instanceID}})
	if err != nil {
		return ShutdownFacts{}, fmt.Errorf("describe %s: %w", instanceID, err)
	}
	for _, r := range out.Reservations {
		for _, inst := range r.Instances {
			if aws.ToString(inst.InstanceId) != instanceID {
				continue
			}
			return ShutdownFacts{
				Hibernation: inst.HibernationOptions != nil && aws.ToBool(inst.HibernationOptions.Configured),
				Spot:        inst.InstanceLifecycle == types.InstanceLifecycleTypeSpot,
			}, nil
		}
	}
	return ShutdownFacts{}, fmt.Errorf("describe %s: EC2 returned no such instance", instanceID)
}

func readShutdownBehavior(ctx context.Context, api describeInstanceAttributeAPI, instanceID string) (shutdownbehavior.Behavior, error) {
	ctx, cancel := context.WithTimeout(ctx, shutdownAttrTimeout)
	defer cancel()
	out, err := api.DescribeInstanceAttribute(ctx, &ec2.DescribeInstanceAttributeInput{
		InstanceId: aws.String(instanceID),
		Attribute:  types.InstanceAttributeNameInstanceInitiatedShutdownBehavior,
	})
	if err != nil {
		return "", fmt.Errorf("read %s's InstanceInitiatedShutdownBehavior: %w", instanceID, err)
	}
	if out.InstanceInitiatedShutdownBehavior == nil {
		return "", fmt.Errorf("read %s's InstanceInitiatedShutdownBehavior: EC2 returned none", instanceID)
	}
	switch b := shutdownbehavior.Behavior(aws.ToString(out.InstanceInitiatedShutdownBehavior.Value)); b {
	case shutdownbehavior.Stop, shutdownbehavior.Terminate:
		return b, nil
	default:
		return "", fmt.Errorf("read %s's InstanceInitiatedShutdownBehavior: EC2 returned %q", instanceID, b)
	}
}

func setShutdownBehavior(ctx context.Context, api modifyInstanceAttributeAPI, instanceID string, b shutdownbehavior.Behavior) error {
	ctx, cancel := context.WithTimeout(ctx, shutdownAttrTimeout)
	defer cancel()
	_, err := api.ModifyInstanceAttribute(ctx, &ec2.ModifyInstanceAttributeInput{
		InstanceId:                        aws.String(instanceID),
		InstanceInitiatedShutdownBehavior: &types.AttributeValue{Value: aws.String(string(b))},
	})
	if err != nil {
		return fmt.Errorf("set %s's InstanceInitiatedShutdownBehavior to %s: %w", instanceID, b, err)
	}
	return nil
}
