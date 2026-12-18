package aws

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	ec2types "github.com/aws/aws-sdk-go-v2/service/ec2/types"
	"github.com/aws/aws-sdk-go-v2/service/iam"

	"github.com/spore-host/spawn/internal/sdkanswer"
	fs "github.com/spore-host/spawn/pkg/footprintspawn"
	"github.com/spore-host/spawn/pkg/instancerole"
)

// spawn#1739: `spawn footprint` says, on the row of a per-task profile whose
// role is gone, what teardown's orphan rule makes of its tags: past the
// grace, left for now, or kept because an older spawn left no stamp. A
// profile that holds its role, or whose role is listed, is not called
// orphaned; nor is any while an account-wide listing failed, since the role
// may be one it missed.
func TestFootprintSaysWhatTheOrphanRuleMakesOfAProfile(t *testing.T) {
	now := time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)
	stamp := func(d time.Duration) map[string]string {
		return spawnT(instancerole.LastLaunchTagKey, instancerole.FormatLastLaunch(now.Add(-d)))
	}
	tags := map[string]map[string]string{
		"spawn-instance-old":   stamp(48 * time.Hour),
		"spawn-instance-young": stamp(time.Hour),
		"spawn-instance-bare":  spawnT(),
		"spawn-instance-held":  stamp(48 * time.Hour),
		"spawn-instance-empty": stamp(48 * time.Hour),
	}
	answer := func(service, op string, in any) (any, error) {
		switch service + "." + op {
		case "IAM.ListInstanceProfileTags":
			return &iam.ListInstanceProfileTagsOutput{Tags: iamT(tags[aws.ToString(in.(*iam.ListInstanceProfileTagsInput).InstanceProfileName)])}, nil
		case "IAM.ListRoleTags":
			return &iam.ListRoleTagsOutput{Tags: iamT(spawnT())}, nil
		case "EC2.DescribeRegions":
			return &ec2.DescribeRegionsOutput{Regions: []ec2types.Region{{RegionName: aws.String("us-east-1")}}}, nil
		}
		return nil, nil
	}
	profile := func(name string, roles ...string) ControlPlaneResource {
		r := ControlPlaneResource{Service: "iam", Kind: "instance-profile", Name: name, ARN: "arn:aws:iam::" + fpAcct + ":instance-profile/" + name}
		for _, n := range roles {
			r.profileRoleARNs = append(r.profileRoleARNs, "arn:aws:iam::"+fpAcct+":role/"+n)
		}
		return r
	}
	role := func(name string) ControlPlaneResource {
		return ControlPlaneResource{Service: "iam", Kind: "role", Name: name, ARN: "arn:aws:iam::" + fpAcct + ":role/" + name}
	}
	input := func() FootprintInput {
		return FootprintInput{Account: fpAcct, Regions: []string{"us-east-1"}, Now: now, Global: []ControlPlaneResource{
			profile("spawn-instance-old"), profile("spawn-instance-young"), profile("spawn-instance-bare"),
			profile("spawn-instance-held", "spawn-instance-held"), role("spawn-instance-held"),
			// Empty, but its role is there: the launch-time repair's case
			// (#1318), not an orphan.
			profile("spawn-instance-empty"), role("spawn-instance-empty"),
		}}
	}
	reasons := func(in FootprintInput) map[string]string {
		rep := NewClientFromConfig(sdkanswer.Config("us-east-1", answer)).FootprintReport(context.Background(), in)
		out := map[string]string{}
		for _, r := range rep.Resources {
			if r.Type == fs.TypeInstanceProfile {
				out[r.Name] = r.Reason
			}
		}
		return out
	}

	got := reasons(input())
	for name, want := range map[string]string{
		"spawn-instance-old": "litter: its role is gone, and no launch has used it within the 24h grace (" +
			instancerole.LastLaunchTagKey + "=" + instancerole.FormatLastLaunch(now.Add(-48*time.Hour)) + ")",
		"spawn-instance-young": "litter: its role is gone, but a launch used it within the 24h grace (" +
			instancerole.LastLaunchTagKey + "=" + instancerole.FormatLastLaunch(now.Add(-time.Hour)) + "); a later teardown deletes it after " +
			instancerole.FormatLastLaunch(now.Add(-time.Hour+instancerole.Grace)),
		"spawn-instance-bare": "litter: " + instancerole.KeepOrphanUnstamped,
	} {
		if got[name] != want {
			t.Errorf("%s: reason %q, want %q", name, got[name], want)
		}
	}
	for _, name := range []string{"spawn-instance-held", "spawn-instance-empty"} {
		if strings.Contains(got[name], "role is gone") {
			t.Errorf("%s, whose role is there, is called orphaned: %q", name, got[name])
		}
	}

	in := input()
	in.gaps = []FootprintGap{{Region: fs.RegionGlobal, Warning: "iam roles: AccessDenied"}}
	for name, why := range reasons(in) {
		if strings.Contains(why, "role is gone") {
			t.Errorf("with the role listing incomplete, %s is called orphaned: %q", name, why)
		}
	}
}
