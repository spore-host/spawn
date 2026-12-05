// What a shutdown from inside a spore does to it (#1695).

package aws

import (
	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	"github.com/aws/aws-sdk-go-v2/service/ec2/types"
	"github.com/spore-host/spawn/pkg/shutdownbehavior"
)

// launchShutdownBehavior is the InstanceInitiatedShutdownBehavior a launch
// asks RunInstances for: terminate when the spore's lifecycle ends in
// terminate, and nothing (EC2's stop) when stopping or hibernating is part of
// it. The table is in pkg/shutdownbehavior.
//
// Why it matters: a spore that cannot reach the EC2 API to end itself shuts
// down instead (spawn_fatal_retire in pkg/launcher's bootstrap, under VPC
// Block Public Access, #1691, or with no aws CLI or no self-terminate grant).
// With EC2's default that STOPPED it, and its volumes billed until someone
// terminated it. EC2 applies the attribute only to a shutdown from the OS, so
// it changes nothing spored, `spawn stop`, `spawn hibernate` or `spawn start`
// do through the API.
//
// The lifecycle is read from the instance's own tags on input, the ones spored
// reads it from. A detached sweep member's request is composed by the
// sweep-orchestrator Lambda, which never sees the member's LaunchConfig but
// puts the same tags on the request before applying its settings, so the two
// paths decide this alike by construction. Hibernation configured at launch is
// not a tag; it comes from lc, after prepareHibernation.
//
// A persistent Spot request is left at EC2's stop, whatever the tags: its
// request reopens when the instance terminates and EC2 launches a replacement
// (#922, #995). spawn makes a request persistent exactly when the lifecycle
// stops (spotIsPersistent), so the guard only holds the two together. A
// one-time Spot instance cannot be stopped at all and gets terminate like an
// on-demand one. EC2 refuses to change the attribute on any Spot instance
// after launch, so this is the only point it can be set for one.
func launchShutdownBehavior(input *ec2.RunInstancesInput, lc LaunchConfig) types.ShutdownBehavior {
	if lc.Spot && spotIsPersistent(lc) {
		return ""
	}
	l := shutdownbehavior.FromTags(instanceTags(input))
	l.Hibernate = lc.Hibernate
	if l.Behavior() == shutdownbehavior.Terminate {
		return types.ShutdownBehaviorTerminate
	}
	return ""
}

// instanceTags is the instance's tag set on a RunInstances request, as a map.
func instanceTags(input *ec2.RunInstancesInput) map[string]string {
	out := map[string]string{}
	for _, spec := range input.TagSpecifications {
		if spec.ResourceType != types.ResourceTypeInstance {
			continue
		}
		for _, t := range spec.Tags {
			out[aws.ToString(t.Key)] = aws.ToString(t.Value)
		}
	}
	return out
}
