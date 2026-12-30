package aws

import (
	"context"
	"errors"
	"strings"
	"testing"

	libtags "github.com/spore-host/libs/tags"

	"github.com/spore-host/spawn/internal/sdkanswer"
	"github.com/spore-host/spawn/pkg/reaperdeploy"
	"github.com/spore-host/spawn/pkg/sporetags"
)

const reaperAcct, reaperRegion = "123456789012", "us-west-2"

// reaperRows are the self-hosted reaper's resources as discovery returns
// them: every ARN `spawn reaper deploy` creates (its function, both rules,
// its log group, its role, the teardown invoke role, the artifact bucket and
// the self-removal's schedule group), parsed as DiscoverManagedResources
// parses it, with the tags the deploy writes (reaperdeploy.Tags, which
// TestSporeTags_ReaperDeploy holds every created resource to).
func reaperRows() []ManagedResource {
	arns := []string{
		reaperdeploy.FunctionARN(reaperRegion, reaperAcct),
		"arn:aws:events:" + reaperRegion + ":" + reaperAcct + ":rule/" + reaperdeploy.RuleName,
		"arn:aws:events:" + reaperRegion + ":" + reaperAcct + ":rule/" + reaperdeploy.InstanceEventRuleName,
		reaperdeploy.LogGroupARN(reaperRegion, reaperAcct),
		reaperdeploy.RoleARN(reaperAcct),
		reaperdeploy.TeardownInvokeRoleARN(reaperAcct),
		"arn:aws:s3:::" + reaperdeploy.DefaultBucketName(reaperAcct, reaperRegion),
		reaperdeploy.TeardownScheduleGroupARN(reaperRegion, reaperAcct),
	}
	var out []ManagedResource
	for _, arn := range arns {
		svc, rtype, id := parseARN(arn)
		out = append(out, ManagedResource{ARN: arn, Service: svc, ResourceType: rtype, ID: id, Region: reaperRegion,
			Tags: reaperdeploy.Tags("0.188.0")})
	}
	return out
}

// recordingClient is a Client whose every AWS call is recorded and answered
// with err (nil: the operation's zero output).
func recordingClient(calls *[]string, err error) *Client {
	return NewClientFromConfig(sdkanswer.Config(reaperRegion, func(service, op string, _ any) (any, error) {
		*calls = append(*calls, service+"."+op)
		return nil, err
	}))
}

// checkRemovedByOwnCommand checks that base, and base with either of its
// two component keys deleted (the other alone), is spawn's but removed by
// command, not cleanup (spawn#1821): ComponentRemoverOf names command, it is
// never an orphan, and RemoveResource, called directly, refuses it naming
// command before any AWS call.
func checkRemovedByOwnCommand(t *testing.T, base ManagedResource, command string) {
	t.Helper()
	var calls []string
	c := recordingClient(&calls, nil)
	for _, key := range []string{"", libtags.Component, sporetags.LegacyComponentKey} {
		r := base
		r.Tags = map[string]string{}
		for k, v := range base.Tags {
			r.Tags[k] = v
		}
		if key != "" {
			delete(r.Tags, key) // the other key alone
		}
		if r.Tags[libtags.Component] == "" && r.Tags[sporetags.LegacyComponentKey] == "" {
			continue // the writer wrote only the key just deleted
		}
		name := r.Service + " " + r.ResourceType + " " + r.ID + " without " + key
		rm, ok := ComponentRemoverOf(r)
		if !OwnedBySpawn(r) || !ok || rm.Command != command {
			t.Errorf("%s: OwnedBySpawn %v, ComponentRemoverOf %+v %v; want spawn's, removed by %q", name, OwnedBySpawn(r), rm, ok, command)
		}
		if IsLikelyOrphan(r, false) || IsLikelyOrphan(r, true) {
			t.Errorf("%s: reported as an orphan", name)
		}
		calls = nil
		err := c.RemoveResource(context.Background(), r)
		if err == nil || !strings.Contains(err.Error(), "'"+command+"' removes it") {
			t.Errorf("%s: RemoveResource = %v, want a refusal naming '%s'", name, err, command)
		}
		if len(calls) != 0 {
			t.Errorf("%s: RemoveResource made calls %v before refusing", name, calls)
		}
	}
}

// The self-hosted reaper's resources are spawn's (spore-host:managed-by=spawn)
// but `spawn reaper teardown` is their remover, which removes them together
// and in order (spawn#1821). They are never orphans, even in an idle account,
// which is when the reaper runs; and RemoveResource, called directly, refuses
// each before any AWS call. The deploy writes the component under both
// spore-host:component and the legacy spawn:component, and either alone keeps
// the resource.
func TestTheSelfHostedReaperIsNeitherAnOrphanNorRemovedByCleanup(t *testing.T) {
	for _, r := range reaperRows() {
		checkRemovedByOwnCommand(t, r, "spawn reaper teardown")
	}

	// Without the component, the reaper's role is any spawn role: an orphan
	// when nothing runs, and RemoveResource deletes it. The component is
	// what keeps it.
	var calls []string
	c := recordingClient(&calls, nil)
	role := ManagedResource{Service: "iam", ResourceType: "role", ID: reaperdeploy.RoleName, Region: reaperRegion,
		Tags: map[string]string{libtags.ManagedBy: "spawn", "spawn:managed": "true"}}
	if isComponentRemoved(role) || !IsLikelyOrphan(role, false) {
		t.Errorf("a spawn role with no component: removed by its own command %v, orphan %v; want false, true",
			isComponentRemoved(role), IsLikelyOrphan(role, false))
	}
	if err := c.RemoveResource(context.Background(), role); err != nil || len(calls) == 0 {
		t.Errorf("a spawn role with no component: RemoveResource = %v with calls %v, want it deleted", err, calls)
	}
	// A component no other command removes is cleanup's, as before.
	for _, comp := range []string{"user-lifecycle", "iso-import", ""} {
		if isComponentRemoved(ManagedResource{Tags: map[string]string{libtags.Component: comp, sporetags.LegacyComponentKey: comp}}) {
			t.Errorf("component %q taken for one another command removes", comp)
		}
	}
}

// The spore-portal-onboard role `spawn onboard` creates is spawn's
// (spore-host:managed-by=spawn) and only `spawn setup-account --remove
// --offboard` removes it: it is the portal's access to the account and the
// record that the account consented. It is never an orphan, though no
// instance uses it, and RemoveResource refuses it before any call
// (spawn#1821). The tagging API does not return IAM roles today, so plain
// cleanup cannot reach it; this holds if that changes.
func TestThePortalOnboardRoleIsNeitherAnOrphanNorRemovedByCleanup(t *testing.T) {
	tags := sporetags.For(sporetags.ScopeGlobal, "")
	tags[libtags.Component] = sporetags.PortalOnboardComponent
	tags["Purpose"] = "spore-portal-onboard"
	checkRemovedByOwnCommand(t, ManagedResource{Service: "iam", ResourceType: "role", ID: PortalOnboardRoleName,
		ARN: "arn:aws:iam::" + reaperAcct + ":role/" + PortalOnboardRoleName, Tags: tags},
		"spawn setup-account --remove --offboard")
}

// CanRemove is whether RemoveResource has a remover for a resource's kind,
// and the two agree (spawn#1821): for each kind it handles, RemoveResource
// reaches AWS; for any other, it refuses with "cleanup does not remove"
// before any call. The unhandled rows are kinds a dry run in a live account
// offered (spawn#1821): a spored managed policy, a Lambda function, an
// EventBridge rule, an AMI and a snapshot, and two more discovery returns.
func TestCanRemoveIsWhatRemoveResourceCanRemove(t *testing.T) {
	own := map[string]string{libtags.ManagedBy: "spawn", "spawn:managed": "true"}
	row := func(arn string) ManagedResource {
		svc, rtype, id := parseARN(arn)
		return ManagedResource{ARN: arn, Service: svc, ResourceType: rtype, ID: id, Region: reaperRegion, Tags: own}
	}
	const p = "arn:aws:ec2:us-west-2:123456789012:"
	address := ManagedResource{Service: "ec2", ResourceType: "address", ID: "eipalloc-0123456789abcdef0", Region: reaperRegion,
		State: "unassociated", LaunchInstanceState: LaunchInstanceGone,
		Tags: map[string]string{libtags.ManagedBy: "spawn", ElasticIPInstanceTagKey: "i-gone"}}
	instance := row(p + "instance/i-0123456789abcdef0")
	instance.State = "stopped"
	handled := []ManagedResource{
		instance,
		row(p + "security-group/sg-0123456789abcdef0"),
		{Service: "ec2", ResourceType: "placement-group", ID: "spawn-mpi-x-us-west-2a", Region: reaperRegion, State: "empty", Tags: own},
		row(p + "key-pair/key-0123456789abcdef0"),
		row(p + "volume/vol-0123456789abcdef0"),
		address,
		row("arn:aws:iam::123456789012:instance-profile/spawn-instance-b4848ca7"),
		row("arn:aws:iam::123456789012:role/spawn-instance-b4848ca7"),
		row("arn:aws:logs:us-west-2:123456789012:log-group:/spawn/x"),
		row("arn:aws:dynamodb:us-west-2:123456789012:table/spawn-x"),
	}
	unhandled := []ManagedResource{
		row("arn:aws:iam::123456789012:policy/spore-host/spored-policy-v4"),
		row("arn:aws:lambda:us-west-2:123456789012:function:spawn-x"),
		row("arn:aws:events:us-west-2:123456789012:rule/spawn-x"),
		row("arn:aws:ec2:us-west-2::image/ami-0123456789abcdef0"),
		row("arn:aws:ec2:us-west-2::snapshot/snap-0123456789abcdef0"),
		row("arn:aws:sns:us-west-2:123456789012:spawn-x"),
		row("arn:aws:scheduler:us-west-2:123456789012:schedule-group/spawn-x"),
	}
	var calls []string
	// Every call fails, so a remover stops at its first one: reaching AWS is
	// what is checked, not what the remover does after.
	c := recordingClient(&calls, errors.New("AccessDenied: test"))
	for _, r := range handled {
		calls = nil
		err := c.RemoveResource(context.Background(), r)
		if !CanRemove(r) || len(calls) == 0 || (err != nil && strings.Contains(err.Error(), "cleanup does not remove")) {
			t.Errorf("%s %s: CanRemove %v, RemoveResource = %v with calls %v; want a remover that reaches AWS",
				r.Service, r.ResourceType, CanRemove(r), err, calls)
		}
	}
	for _, r := range unhandled {
		calls = nil
		err := c.RemoveResource(context.Background(), r)
		want := "cleanup does not remove " + r.Service + " " + r.ResourceType
		if CanRemove(r) || err == nil || !strings.Contains(err.Error(), want) || len(calls) != 0 {
			t.Errorf("%s %s: CanRemove %v, RemoveResource = %v with calls %v; want false and %q before any call",
				r.Service, r.ResourceType, CanRemove(r), err, calls, want)
		}
	}
}
