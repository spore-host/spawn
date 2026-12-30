package aws

import (
	"context"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	cwlogs "github.com/aws/aws-sdk-go-v2/service/cloudwatchlogs"
	"github.com/aws/aws-sdk-go-v2/service/eventbridge"
	ebtypes "github.com/aws/aws-sdk-go-v2/service/eventbridge/types"
	"github.com/aws/aws-sdk-go-v2/service/lambda"
	"github.com/spore-host/libs/footprint"
	libtags "github.com/spore-host/libs/tags"

	"github.com/spore-host/spawn/internal/sdkanswer"
	fs "github.com/spore-host/spawn/pkg/footprintspawn"
	"github.com/spore-host/spawn/pkg/reaperdeploy"
)

// The self-hosted reaper's function, rules and log group, as `spawn reaper
// deploy` tags them since #1810, are the reaper's machinery: tagged, residue,
// and never deletable, the same as its function. Before #1810 the schedule
// rule and the log group kept no tags on an upgraded reaper and were
// legacy-name (foreign since spawn#1658); tagging them changes their
// ownership and nothing else, so no
// plan deletes them while the reaper is live.
func TestFootprintClassesTheReapersTaggedRulesAndLogGroupLikeItsFunction(t *testing.T) {
	for _, tagged := range []bool{true, false} {
		tags := map[string]string{}
		if tagged {
			tags = map[string]string{libtags.ManagedBy: "spawn", libtags.Component: "ttl-reaper", "spawn:managed": "true"}
		}
		answer := fpAccount(t)
		c := NewClientFromConfig(sdkanswer.Config("us-east-1", func(service, op string, in any) (any, error) {
			switch in.(type) {
			case *lambda.ListTagsInput:
				return &lambda.ListTagsOutput{Tags: tags}, nil
			case *cwlogs.ListTagsForResourceInput:
				return &cwlogs.ListTagsForResourceOutput{Tags: tags}, nil
			case *eventbridge.ListTagsForResourceInput:
				var out []ebtypes.Tag
				for k, v := range tags {
					out = append(out, ebtypes.Tag{Key: aws.String(k), Value: aws.String(v)})
				}
				return &eventbridge.ListTagsForResourceOutput{Tags: out}, nil
			}
			return answer(service, op, in)
		}))
		in := fpInput()
		in.ControlPlane = []ControlPlaneResource{
			{Service: "lambda", Kind: "function", Name: reaperdeploy.FunctionName, Region: "us-east-1",
				ARN: reaperdeploy.FunctionARN("us-east-1", fpAcct)},
			{Service: "logs", Kind: "log-group", Name: reaperdeploy.LogGroupName(), Region: "us-east-1",
				ARN: reaperdeploy.LogGroupARN("us-east-1", fpAcct)},
			{Service: "events", Kind: "rule", Name: reaperdeploy.RuleName, Region: "us-east-1",
				ARN: "arn:aws:events:us-east-1:" + fpAcct + ":rule/" + reaperdeploy.RuleName},
			{Service: "events", Kind: "rule", Name: reaperdeploy.InstanceEventRuleName, Region: "us-east-1",
				ARN: "arn:aws:events:us-east-1:" + fpAcct + ":rule/" + reaperdeploy.InstanceEventRuleName},
		}
		by := map[string]footprint.Resource{}
		for _, r := range c.FootprintReport(context.Background(), in).Resources {
			by[r.Type+" "+r.Name] = r
		}
		own := footprint.OwnershipForeign
		if tagged {
			own = footprint.OwnershipTagged
		}
		for _, k := range []string{
			fs.TypeFunction + " " + reaperdeploy.FunctionName,
			fs.TypeLogGroup + " " + reaperdeploy.LogGroupName(),
			fs.TypeRule + " " + reaperdeploy.RuleName,
			fs.TypeRule + " " + reaperdeploy.InstanceEventRuleName,
		} {
			wantRes(t, by, k, own, footprint.ClassResidue, false)
		}
	}
}
