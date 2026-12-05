package aws

import (
	"encoding/json"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	"github.com/aws/aws-sdk-go-v2/service/ec2/types"
)

// shutdownLifecycles are the lifecycles each launch path gives an instance,
// with the shutdown behaviour #1695 says it must get: terminate whenever the
// lifecycle ends in terminate, EC2's stop (nothing set) where stopping is part
// of it. Each names the path whose config it is.
var shutdownLifecycles = []struct {
	name string
	lc   LaunchConfig
	want types.ShutdownBehavior
}{
	// Terminate lifecycles.
	{"spawn launch --ttl", LaunchConfig{TTL: "8h"}, types.ShutdownBehaviorTerminate},
	{"spawn launch --on-complete terminate", LaunchConfig{TTL: "4h", OnComplete: "terminate"}, types.ShutdownBehaviorTerminate},
	{"spawn launch --no-timeout", LaunchConfig{}, types.ShutdownBehaviorTerminate},
	{"a job array or sweep member with a ttl", LaunchConfig{TTL: "2h", JobArrayID: "a-1", JobArrayName: "a", JobArraySize: 4, JobArrayIndex: 1}, types.ShutdownBehaviorTerminate},
	{"an MPI cohort member", LaunchConfig{TTL: "2h", OnComplete: "terminate", EFAEnabled: true, PlacementGroup: "pg"}, types.ShutdownBehaviorTerminate},
	// cmd/service.go serviceLaunchConfig: on-complete terminate, idle terminates.
	{"spawn service", LaunchConfig{TTL: "2h", IdleTimeout: "1h", OnComplete: "terminate", TerminateOnIdle: true}, types.ShutdownBehaviorTerminate},
	// cmd/pool.go poolWorkerBaseConfig.
	{"a pool worker", LaunchConfig{TTL: "4h", IdleTimeout: "10m0s", TerminateOnIdle: true, OnComplete: "terminate", CostLimit: 5}, types.ShutdownBehaviorTerminate},
	// cmd/burst.go burstMemberConfigs.
	{"a burst member", LaunchConfig{TTL: "2h", IdleTimeout: "30m", TerminateOnIdle: true, OnComplete: "terminate"}, types.ShutdownBehaviorTerminate},
	// pkg/tasklaunch taskLaunchConfig: on-complete defaults to terminate.
	{"spawn task run", LaunchConfig{TTL: "1h", OnComplete: "terminate", Tags: map[string]string{"spawn:task-id": "t-1"}}, types.ShutdownBehaviorTerminate},
	// cmd/image.go buildWarmAMI.
	{"a warm image seed", LaunchConfig{TTL: "3h", TargetOS: "windows"}, types.ShutdownBehaviorTerminate},
	{"a one-time Spot launch", LaunchConfig{TTL: "2h", Spot: true}, types.ShutdownBehaviorTerminate},
	{"a Spot pool worker (one-time: its idle terminates)", LaunchConfig{TTL: "4h", IdleTimeout: "10m", TerminateOnIdle: true, OnComplete: "terminate", Spot: true}, types.ShutdownBehaviorTerminate},
	{"an idle timeout of 0 is no idle timeout", LaunchConfig{TTL: "2h", IdleTimeout: "0"}, types.ShutdownBehaviorTerminate},

	// Stop lifecycles: nothing set.
	{"spawn launch with no bound (the 1h idle stop)", LaunchConfig{IdleTimeout: "1h"}, ""},
	{"spawn launch --ttl --idle-timeout", LaunchConfig{TTL: "8h", IdleTimeout: "1h"}, ""},
	{"spawn launch --on-idle hibernate", LaunchConfig{TTL: "8h", IdleTimeout: "1h", HibernateOnIdle: true}, ""},
	{"spawn launch --on-complete stop", LaunchConfig{TTL: "8h", OnComplete: "stop"}, ""},
	{"spawn launch --on-complete hibernate", LaunchConfig{TTL: "8h", OnComplete: "hibernate"}, ""},
	{"spawn launch --hibernate", LaunchConfig{TTL: "8h", Hibernate: true}, ""},
	{"on-complete terminate with an idle stop", LaunchConfig{TTL: "8h", OnComplete: "terminate", IdleTimeout: "1h"}, ""},
	// cmd/app.go: on-complete stop, so the session can be restarted.
	{"spawn app launch", LaunchConfig{TTL: "4h", IdleTimeout: "30m", OnComplete: "stop", DCVSessionID: "console"}, ""},
	{"a persistent Spot launch (its idle stops)", LaunchConfig{TTL: "8h", IdleTimeout: "1h", Spot: true}, ""},
	{"an on-complete action this build does not know", LaunchConfig{TTL: "8h", OnComplete: "snapshot"}, ""},
}

// composeForeground builds the RunInstances request as prepareLaunch does
// for lc: hibernation prepared, tags from the launch's tag builder on the
// instance and its volumes, then applyLaunchSettings.
func composeForeground(t *testing.T, lc LaunchConfig) (*ec2.RunInstancesInput, []types.Tag) {
	t.Helper()
	prepareHibernationWith(&lc, func() (int64, bool) { return 16384, true })
	tags, err := buildTags(lc, "123456789012", "arn:aws:iam::123456789012:user/u", "")
	if err != nil {
		t.Fatalf("buildTags: %v", err)
	}
	in := &ec2.RunInstancesInput{TagSpecifications: []types.TagSpecification{
		{ResourceType: types.ResourceTypeInstance, Tags: tags},
		{ResourceType: types.ResourceTypeVolume, Tags: tags},
	}}
	applyLaunchSettings(in, lc, "/dev/xvda", 0, tags)
	return in, tags
}

// TestLaunchShutdownBehaviorFollowsTheLifecycle: every launch path's request
// carries terminate for a lifecycle that ends in terminate and nothing for one
// that stops or hibernates (#1695). A detached sweep member, composed by the
// orchestrator from the CLI's settings and the same tags, gets the same.
func TestLaunchShutdownBehaviorFollowsTheLifecycle(t *testing.T) {
	for _, c := range shutdownLifecycles {
		lc := c.lc
		lc.InstanceType, lc.Region, lc.AMI, lc.Name = "m7i.large", "us-east-1", "ami-1", "s"
		in, tags := composeForeground(t, lc)
		if got := in.InstanceInitiatedShutdownBehavior; got != c.want {
			t.Errorf("%s: InstanceInitiatedShutdownBehavior = %q, want %q", c.name, got, c.want)
		}

		// The detached member: the settings through JSON and the strict
		// decoder, applied to a request that already carries the member's tags
		// (lambda/sweep-orchestrator buildRunInstancesInput).
		s := resolveLaunchSettings(lc, func() (int64, bool) { return 16384, true }, "/dev/xvda", 0)
		data, err := json.Marshal(s)
		if err != nil {
			t.Fatal(err)
		}
		var raw map[string]interface{}
		if err := json.Unmarshal(data, &raw); err != nil {
			t.Fatal(err)
		}
		back, err := DecodeLaunchSettings(raw)
		if err != nil {
			t.Fatal(err)
		}
		member := &ec2.RunInstancesInput{TagSpecifications: []types.TagSpecification{{ResourceType: types.ResourceTypeInstance, Tags: tags}}}
		if err := back.Apply(member); err != nil {
			if lc.Spot && spotIsPersistent(lc) {
				continue // a detached sweep refuses a persistent Spot member
			}
			t.Fatalf("%s: detached settings refused: %v", c.name, err)
		}
		if got := member.InstanceInitiatedShutdownBehavior; got != c.want {
			t.Errorf("%s: a detached member's InstanceInitiatedShutdownBehavior = %q, want %q (the foreground's)", c.name, got, c.want)
		}
	}
}

// A persistent Spot request reopens when its instance terminates, so an OS
// shutdown of one must stop it, whatever the tags on the request say. Tested
// where the guard lives: a config whose lifecycle makes the request persistent,
// on a request whose tags (here, none) alone would say terminate.
func TestPersistentSpotKeepsStopWhateverTheTags(t *testing.T) {
	lc := LaunchConfig{Spot: true, IdleTimeout: "1h"}
	if !spotIsPersistent(lc) {
		t.Fatal("fixture: an idle-stop Spot launch is no longer persistent")
	}
	if got := launchShutdownBehavior(&ec2.RunInstancesInput{}, lc); got != "" {
		t.Errorf("persistent Spot: InstanceInitiatedShutdownBehavior = %q, want unset (EC2's stop)", got)
	}
	lc.Spot = false
	if got := launchShutdownBehavior(&ec2.RunInstancesInput{}, lc); got != types.ShutdownBehaviorTerminate {
		t.Errorf("the same request on demand, with no lifecycle tags: %q, want terminate", got)
	}
}

// The lifecycle is the instance's tags, not the volume's or a Spot request's:
// those carry the same set today, but only the instance's is what spored reads.
func TestLaunchShutdownBehaviorReadsOnlyTheInstanceTags(t *testing.T) {
	stop := []types.Tag{{Key: aws.String("spawn:on-complete"), Value: aws.String("stop")}}
	in := &ec2.RunInstancesInput{TagSpecifications: []types.TagSpecification{
		{ResourceType: types.ResourceTypeVolume, Tags: stop},
		{ResourceType: types.ResourceTypeSpotInstancesRequest, Tags: stop},
	}}
	if got := launchShutdownBehavior(in, LaunchConfig{}); got != types.ShutdownBehaviorTerminate {
		t.Errorf("a stop action on the volume's tags decided the instance's behaviour: %q", got)
	}
	in.TagSpecifications = append(in.TagSpecifications, types.TagSpecification{ResourceType: types.ResourceTypeInstance, Tags: stop})
	if got := launchShutdownBehavior(in, LaunchConfig{}); got != "" {
		t.Errorf("the instance's on-complete stop was not read: %q", got)
	}
}
