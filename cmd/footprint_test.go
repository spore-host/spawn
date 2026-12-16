package cmd

import (
	"context"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	sdkaws "github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	ec2types "github.com/aws/aws-sdk-go-v2/service/ec2/types"
	"github.com/aws/aws-sdk-go-v2/service/sts"

	"github.com/spore-host/spawn/internal/sdkanswer"
	"github.com/spore-host/spawn/pkg/aws"
	fs "github.com/spore-host/spawn/pkg/footprintspawn"
)

// #1161: --all-regions scans the regions ENABLED in the account
// (resolveCleanupRegions → GetEnabledRegions), not "every region spawn
// supports". The flag's help must say what the resolver does; the resolver's
// call is checked too, so the two cannot drift apart unnoticed.
func TestFootprintAllRegionsHelpMatchesTheResolver(t *testing.T) {
	b, err := os.ReadFile(filepath.Join(repoRootFromCmd(t), "cmd", "resources.go")) //nolint:gosec // fixed repo path
	if err != nil {
		t.Fatal(err)
	}
	if !regexp.MustCompile(`(?s)func resolveCleanupRegions\(.*?if allRegions \{\s*regions, err := client\.GetEnabledRegions\(ctx\)`).Match(b) {
		t.Fatal("resolveCleanupRegions no longer resolves --all-regions with GetEnabledRegions; update this test and the flag help together")
	}
	usage := footprintCmd.Flags().Lookup("all-regions").Usage
	if !strings.Contains(usage, "enabled in this account") {
		t.Errorf("--all-regions help %q does not say it scans the account's enabled regions", usage)
	}
	if strings.Contains(footprintCmd.Example, "spawn knows about") || strings.Contains(usage, "spawn supports") {
		t.Error("footprint help still describes --all-regions as every region spawn supports")
	}
}

// #1161: the help and footer must not call EventBridge rules "schedules".
// #1219: Scheduler schedules ARE scanned now, so the help must say so and must
// no longer claim they are not.
func TestFootprintSaysRulesNotSchedules(t *testing.T) {
	long := strings.Join(strings.Fields(footprintCmd.Long), " ")
	if strings.Contains(long, "EventBridge schedules") {
		t.Error("footprint help says it reports \"EventBridge schedules\"; rules and Scheduler schedules are different things")
	}
	if !strings.Contains(long, "default event bus") {
		t.Error("footprint help does not say which buses the EventBridge rules come from")
	}
	if !strings.Contains(long, "EventBridge Scheduler schedules (what 'spawn schedule' creates") {
		t.Error("footprint help does not say it scans the Scheduler schedules 'spawn schedule' creates")
	}
	if strings.Contains(long, "not scanned") {
		t.Error("footprint help still says something is not scanned")
	}
}

// #1300: the footprint names who deletes the per-task spawn-instance-* roles,
// and counts only those: the shared spored-instance-role and the reaper's own
// role are not per-task and must not be counted as reapable.
func TestFootprintNamesTheDeleterOfPerTaskRoles(t *testing.T) {
	var b strings.Builder
	renderFootprint(&b, footprintReport{Global: []aws.ControlPlaneResource{
		{Service: "iam", Kind: "role", Name: "spawn-instance-af541989", Why: "name"},
		{Service: "iam", Kind: "instance-profile", Name: "spawn-instance-af541989", Why: "name"},
		{Service: "iam", Kind: "role", Name: "spored-instance-role", Why: "name"},
		{Service: "iam", Kind: "role", Name: "spawn-ttl-reaper-ec2", Why: "name"},
	}})
	out := b.String()
	if !strings.Contains(out, "1 per-task spawn-instance-* role(s)") {
		t.Errorf("footprint does not count exactly the one per-task role:\n%s", out)
	}
	if !strings.Contains(out, "spawn cleanup --instance-roles") || !strings.Contains(out, "REAPER_INSTANCE_ROLES") {
		t.Errorf("footprint does not name the deleters:\n%s", out)
	}
}

// spawn#1689: the footprint's gaps reach its JSON. GatherFootprint's own
// (here the IAM role listing, which only the scans make) were dropped when
// the command rebuilt FootprintInput field by field, so a report made with
// the roles unlisted planned as if complete.
func TestFootprintKeepsTheScansGaps(t *testing.T) {
	client := aws.NewClientFromConfig(sdkanswer.Config("us-east-1", func(service, op string, _ any) (any, error) {
		switch service + "." + op {
		case "IAM.ListRoles":
			return nil, sdkanswer.Err("AccessDenied")
		case "STS.GetCallerIdentity":
			return &sts.GetCallerIdentityOutput{Account: sdkaws.String("123456789012"), Arn: sdkaws.String("arn:aws:iam::123456789012:user/u")}, nil
		case "EC2.DescribeRegions":
			return &ec2.DescribeRegionsOutput{Regions: []ec2types.Region{{RegionName: sdkaws.String("us-east-1")}}}, nil
		}
		return nil, nil
	}))
	_, full, gaps := gatherFootprintReport(context.Background(), client, []string{"us-east-1"})
	if full == nil || full.Account != "123456789012" {
		t.Fatalf("report %+v", full)
	}
	found := false
	for _, g := range gaps {
		found = found || (g.Region == fs.RegionGlobal && strings.Contains(g.Warning, "iam roles"))
	}
	if !found {
		t.Fatalf("gaps %+v lack the role listing that failed", gaps)
	}
	var out strings.Builder
	renderFootprintGaps(&out, gaps, nil)
	if !strings.Contains(out.String(), "Incomplete (") || !strings.Contains(out.String(), "'spawn teardown --plan' refuses a plan made now") {
		t.Errorf("the human view:\n%s", out.String())
	}
	// #1689 review: one already under "Could not read" is counted, not
	// printed twice.
	two := []aws.FootprintGap{{Region: "global", Warning: "iam roles: denied"}, {Region: "us-east-1", Warning: "us-east-1: cloudformation stacks: denied"}}
	out.Reset()
	renderFootprintGaps(&out, two, []string{"iam roles: denied"})
	if got := out.String(); strings.Count(got, "iam roles: denied") != 0 || !strings.Contains(got, "Incomplete (2)") ||
		!strings.Contains(got, `1 of them under "Could not read" above`) || !strings.Contains(got, "us-east-1: cloudformation stacks: denied") {
		t.Errorf("gaps already printed:\n%s", got)
	}
	out.Reset()
	renderFootprintGaps(&out, nil, nil)
	if out.Len() != 0 {
		t.Errorf("a complete footprint printed %q", out.String())
	}
}
