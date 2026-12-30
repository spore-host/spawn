package aws

import (
	"context"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	ec2types "github.com/aws/aws-sdk-go-v2/service/ec2/types"
	rgt "github.com/aws/aws-sdk-go-v2/service/resourcegroupstaggingapi"
	rgttypes "github.com/aws/aws-sdk-go-v2/service/resourcegroupstaggingapi/types"
	libtags "github.com/spore-host/libs/tags"

	"github.com/spore-host/spawn/internal/sdkanswer"
)

// spawn#1658: discovery finds what either of spawn's tags marks, once each,
// and says nothing about whose it is; OwnedBySpawn does, from
// spore-host:managed-by=spawn alone.
func TestDiscoveryFindsBothTagsAndOnlyManagedBySpawnIsSpawns(t *testing.T) {
	const acct = "123456789012"
	sg := func(id string) string { return "arn:aws:ec2:us-east-1:" + acct + ":security-group/" + id }
	rgtTags := func(kv ...string) []rgttypes.Tag {
		var out []rgttypes.Tag
		for i := 0; i+1 < len(kv); i += 2 {
			out = append(out, rgttypes.Tag{Key: aws.String(kv[i]), Value: aws.String(kv[i+1])})
		}
		return out
	}
	both := rgttypes.ResourceTagMapping{ResourceARN: aws.String(sg("sg-both")),
		Tags: rgtTags("spawn:managed", "true", libtags.ManagedBy, "spawn")}
	legacy := rgttypes.ResourceTagMapping{ResourceARN: aws.String(sg("sg-legacy")),
		Tags: rgtTags("spawn:managed", "true", "spawn:created-by", "spawn")}
	calque := rgttypes.ResourceTagMapping{ResourceARN: aws.String("arn:aws:ec2:us-east-1:" + acct + ":instance/i-calque"),
		Tags: rgtTags("spawn:managed", "true", libtags.ManagedBy, "calque")}
	newOnly := rgttypes.ResourceTagMapping{ResourceARN: aws.String(sg("sg-new")),
		Tags: rgtTags(libtags.ManagedBy, "spawn")}

	var queries []string
	c := NewClientFromConfig(sdkanswer.Config("us-east-1", func(service, op string, in any) (any, error) {
		switch in := in.(type) {
		case *rgt.GetResourcesInput:
			var q []string
			for _, f := range in.TagFilters {
				q = append(q, aws.ToString(f.Key)+"="+strings.Join(f.Values, ","))
			}
			queries = append(queries, strings.Join(q, "&"))
			switch strings.Join(q, "&") {
			case "spawn:managed=true":
				return &rgt.GetResourcesOutput{ResourceTagMappingList: []rgttypes.ResourceTagMapping{both, legacy, calque}}, nil
			case libtags.ManagedBy + "=spawn":
				return &rgt.GetResourcesOutput{ResourceTagMappingList: []rgttypes.ResourceTagMapping{both, newOnly}}, nil
			}
			t.Errorf("unexpected tag query %v", q)
			return nil, nil
		case *ec2.DescribeInstancesInput:
			return &ec2.DescribeInstancesOutput{Reservations: []ec2types.Reservation{{Instances: []ec2types.Instance{
				{InstanceId: aws.String("i-calque"), State: &ec2types.InstanceState{Name: ec2types.InstanceStateNameRunning}}}}}}, nil
		}
		return nil, nil
	}))
	got, _, err := c.DiscoverManagedResources(context.Background(), DiscoverOptions{Region: "us-east-1"})
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"spawn:managed=true", libtags.ManagedBy + "=spawn"}; strings.Join(queries, " ") != strings.Join(want, " ") {
		t.Errorf("tag queries %v, want %v", queries, want)
	}
	owned := map[string]bool{}
	for _, r := range got {
		if _, dup := owned[r.ID]; dup {
			t.Errorf("%s found twice", r.ID)
		}
		owned[r.ID] = OwnedBySpawn(r)
	}
	want := map[string]bool{"sg-both": true, "sg-new": true, "sg-legacy": false, "i-calque": false}
	if len(owned) != len(want) {
		t.Errorf("found %v, want %v", owned, want)
	}
	for id, w := range want {
		if o, ok := owned[id]; !ok || o != w {
			t.Errorf("%s: found %v, OwnedBySpawn %v; want found, %v", id, ok, o, w)
		}
	}
	// Found, not owned, and still in use: calque's running instance is what
	// keeps `spawn cleanup` off the shared infrastructure it may be using.
	for _, r := range got {
		if r.ID == "i-calque" && !r.IsRunningInstance() {
			t.Errorf("calque's instance state %q, want running", r.State)
		}
	}
}

// RemoveResource refuses what is not spawn's before it makes any call: a
// stopped instance another tool launched through spawn's library, and a
// security group, volume or key pair an older spawn tagged spawn:managed
// alone (spawn#1658). spawn's own is removed.
func TestRemoveResourceRefusesWhatIsNotSpawns(t *testing.T) {
	var calls []string
	c := NewClientFromConfig(sdkanswer.Config("us-east-1", func(service, op string, in any) (any, error) {
		calls = append(calls, service+"."+op)
		return nil, nil
	}))
	legacy := map[string]string{"spawn:managed": "true", "spawn:created-by": "spawn"}
	for _, tc := range []struct {
		r    ManagedResource
		want string
	}{
		{ManagedResource{Service: "ec2", ResourceType: "instance", ID: "i-calque", State: "stopped",
			Tags: map[string]string{"spawn:managed": "true", libtags.ManagedBy: "calque"}}, "so it is calque's, not spawn's"},
		{ManagedResource{Service: "ec2", ResourceType: "instance", ID: "i-old", State: "stopped", Tags: legacy}, "is not tagged " + libtags.ManagedBy + "=spawn"},
		{ManagedResource{Service: "ec2", ResourceType: "security-group", ID: "sg-old", Tags: legacy}, "is not tagged " + libtags.ManagedBy + "=spawn"},
		{ManagedResource{Service: "ec2", ResourceType: "volume", ID: "vol-old", State: "available", Tags: legacy}, "is not tagged " + libtags.ManagedBy + "=spawn"},
		{ManagedResource{Service: "ec2", ResourceType: "key-pair", ID: "key-old", Tags: legacy}, "is not tagged " + libtags.ManagedBy + "=spawn"},
		{ManagedResource{Service: "logs", ResourceType: "log-group", ID: "log-group:spawn-x", Tags: map[string]string{libtags.ManagedBy: ""}}, "is not tagged " + libtags.ManagedBy + "=spawn"},
	} {
		calls = nil
		err := c.RemoveResource(context.Background(), tc.r)
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("RemoveResource(%s %s) = %v, want a refusal containing %q", tc.r.ResourceType, tc.r.ID, err, tc.want)
		}
		if len(calls) != 0 {
			t.Errorf("RemoveResource(%s %s) made calls %v before refusing", tc.r.ResourceType, tc.r.ID, calls)
		}
	}

	calls = nil
	own := ManagedResource{Service: "ec2", ResourceType: "security-group", ID: "sg-own", Tags: spawnT()}
	if err := c.RemoveResource(context.Background(), own); err != nil {
		t.Fatalf("RemoveResource(spawn's security group) = %v", err)
	}
	if strings.Join(calls, ",") != "EC2.DeleteSecurityGroup" {
		t.Errorf("RemoveResource(spawn's security group) calls %v, want EC2.DeleteSecurityGroup", calls)
	}
}
