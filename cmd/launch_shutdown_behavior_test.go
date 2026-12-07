package cmd

import (
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/service/ec2"
	"github.com/aws/aws-sdk-go-v2/service/ec2/types"
	"github.com/spore-host/spawn/pkg/aws"
)

// launchShutdownBehavior is the InstanceInitiatedShutdownBehavior RunInstances
// gets for cfg: its tags from the launch's own tag builder on the request, and
// its settings applied as Client.Launch applies them (pkg/aws composes the
// foreground and detached requests with one function; its
// TestLaunchShutdownBehaviorFollowsTheLifecycle holds the two together).
func launchShutdownBehavior(t *testing.T, cfg aws.LaunchConfig) types.ShutdownBehavior {
	t.Helper()
	tags, err := aws.BuildLaunchTags(cfg, "123456789012", "arn:aws:iam::123456789012:user/u", "")
	if err != nil {
		t.Fatalf("BuildLaunchTags: %v", err)
	}
	in := &ec2.RunInstancesInput{TagSpecifications: []types.TagSpecification{{ResourceType: types.ResourceTypeInstance, Tags: tags}}}
	if err := aws.NewLaunchSettings(cfg, "/dev/xvda", 0).Apply(in); err != nil {
		t.Fatalf("Apply: %v", err)
	}
	return in.InstanceInitiatedShutdownBehavior
}

// TestLaunchPathsShutdownBehavior (#1695): each launch path's own config
// builder, run as the command runs it, gives RunInstances terminate when the
// lifecycle ends in terminate, and nothing (EC2's stop) when it stops.
func TestLaunchPathsShutdownBehavior(t *testing.T) {
	t.Run("spawn service", func(t *testing.T) {
		prevTTL, prevIdle := serviceTTL, serviceIdleTimeout
		t.Cleanup(func() { serviceTTL, serviceIdleTimeout = prevTTL, prevIdle })
		serviceTTL, serviceIdleTimeout = "2h", "30m"
		if got := launchShutdownBehavior(t, serviceLaunchConfig("svc", "us-east-1")); got != types.ShutdownBehaviorTerminate {
			t.Errorf("a service: %q, want terminate", got)
		}
	})
	t.Run("pool worker", func(t *testing.T) {
		prevTTL, prevIdle := poolTTL, poolIdleTimeout
		t.Cleanup(func() { poolTTL, poolIdleTimeout = prevTTL, prevIdle })
		poolTTL, poolIdleTimeout = "4h", 10*time.Minute
		if got := launchShutdownBehavior(t, poolWorkerBaseConfig("us-east-1", "ami-1", "spawn-pool-worker-x", "")); got != types.ShutdownBehaviorTerminate {
			t.Errorf("a pool worker: %q, want terminate", got)
		}
	})
	t.Run("burst member", func(t *testing.T) {
		members, err := burstMemberConfigs(&LaunchParams{
			Count: 2, InstanceType: "m7i.large", AMI: "ami-1", Region: "us-east-1",
			JobArrayID: "burst-1", JobArrayName: "b", InstanceProfile: "spored-instance-profile",
			TTL: "2h", IdleTimeout: "30m",
		})
		if err != nil {
			t.Fatal(err)
		}
		for _, m := range members {
			if got := launchShutdownBehavior(t, m); got != types.ShutdownBehaviorTerminate {
				t.Errorf("burst member %d: %q, want terminate", m.JobArrayIndex, got)
			}
		}
	})

	// spawn launch, through its flags, the config builder and the zombie
	// guard's idle default, as runLaunch takes them.
	for _, c := range []struct {
		name  string
		flags map[string]string
		want  types.ShutdownBehavior
	}{
		{"--ttl", map[string]string{"ttl": "8h"}, types.ShutdownBehaviorTerminate},
		{"--ttl --on-complete terminate", map[string]string{"ttl": "4h", "on-complete": "terminate"}, types.ShutdownBehaviorTerminate},
		{"--no-timeout", map[string]string{"no-timeout": "true"}, types.ShutdownBehaviorTerminate},
		{"no bound: the 1h idle stop", nil, ""},
		{"--ttl --idle-timeout", map[string]string{"ttl": "8h", "idle-timeout": "1h"}, ""},
		{"--on-idle hibernate", map[string]string{"ttl": "8h", "idle-timeout": "1h", "on-idle": "hibernate"}, ""},
		{"--on-complete stop", map[string]string{"ttl": "8h", "on-complete": "stop"}, ""},
		{"--on-complete hibernate", map[string]string{"ttl": "8h", "on-complete": "hibernate"}, ""},
		{"--hibernate", map[string]string{"ttl": "8h", "hibernate": "true"}, ""},
	} {
		t.Run("spawn launch "+c.name, func(t *testing.T) {
			keepLaunchGlobals(t)
			prevType := instanceType
			t.Cleanup(func() { instanceType = prevType })
			instanceType = "m7i.large"
			for k, v := range c.flags {
				setLaunchFlag(t, k, v)
			}
			cfg, err := buildLaunchConfig(nil)
			if err != nil {
				t.Fatalf("buildLaunchConfig: %v", err)
			}
			applyIdleTimeoutDefault(cfg)
			cfg.Region, cfg.AMI = "us-east-1", "ami-1"
			if got := launchShutdownBehavior(t, *cfg); got != c.want {
				t.Errorf("%q, want %q (lifecycle: ttl %q, idle %q, on-complete %q, hibernate %t)",
					got, c.want, cfg.TTL, cfg.IdleTimeout, cfg.OnComplete, cfg.Hibernate)
			}
		})
	}
}
