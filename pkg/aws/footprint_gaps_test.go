package aws

import (
	"context"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	"github.com/aws/aws-sdk-go-v2/service/iam"
	rgt "github.com/aws/aws-sdk-go-v2/service/resourcegroupstaggingapi"
	"github.com/spore-host/libs/footprint"

	"github.com/spore-host/spawn/internal/sdkanswer"
	fs "github.com/spore-host/spawn/pkg/footprintspawn"
)

// spawn#1684: a failed read that can keep a resource from deletion is a
// FootprintGap, which holds the plan of its region and the global one; any
// other failure is only a warning. The account-idle sweep planned global
// deletions with the stacks unlisted because that one was only a warning.

// failing answers like fpAccount except where fail says the call is denied.
func failing(t *testing.T, fail func(service, op string, in any) bool) *Client {
	t.Helper()
	f := fpAccount(t)
	return NewClientFromConfig(sdkanswer.Config("us-east-1", func(service, op string, in any) (any, error) {
		if fail(service, op, in) {
			return nil, sdkanswer.Err("AccessDenied")
		}
		return f(service, op, in)
	}))
}

func call(service, op string) func(string, string, any) bool {
	return func(s, o string, _ any) bool { return s == service && o == op }
}

func gapRegions(gaps []FootprintGap) []string {
	seen := map[string]bool{}
	var out []string
	for _, g := range gaps {
		if !seen[g.Region] {
			seen[g.Region] = true
			out = append(out, g.Region)
		}
	}
	sort.Strings(out)
	return out
}

func TestFootprintGapsAreTheReadsThatCanKeepAResource(t *testing.T) {
	instanceByID := func(s, o string, in any) bool {
		if s != "EC2" || o != "DescribeInstances" {
			return false
		}
		fl := in.(*ec2.DescribeInstancesInput).Filters
		return len(fl) > 0 && aws.ToString(fl[0].Name) == "instance-id"
	}
	cases := []struct {
		name string
		fail func(service, op string, in any) bool
		// gaps are the regions the failure holds; none is a warning only.
		gaps    []string
		warning string
	}{
		// Gaps.
		{"stacks", call("CloudFormation", "DescribeStacks"), []string{"us-east-1"},
			"us-east-1: cloudformation stacks: "},
		// spawn#1689: what a stack made is kept with it.
		{"stack resources", call("CloudFormation", "ListStackResources"), []string{"us-east-1"},
			"us-east-1: cloudformation stack spawn-bot: its resources: "},
		{"the managed-by tag scan", call("Resource Groups Tagging API", "GetResources"), []string{"us-east-1"},
			"us-east-1: spore-host:managed-by tag scan"},
		{"network interfaces", call("EC2", "DescribeNetworkInterfaces"), []string{"us-east-1"},
			"us-east-1: network interfaces"},
		{"instance dependencies", instanceByID, []string{"us-east-1"}, "us-east-1: instance dependencies"},
		{"attached policies", call("IAM", "ListAttachedRolePolicies"), []string{fs.RegionGlobal}, "attached policies"},
		// The pool queue is in us-east-1, so its plan is held too.
		{"instances in every region", call("EC2", "DescribeRegions"), []string{fs.RegionGlobal, "us-east-1"},
			"instances in every enabled region"},

		// Warnings only.
		{"managed policies", call("IAM", "ListPolicies"), nil, "iam policies under /spore-host/"},
		{"policy tags", call("IAM", "ListPolicyTags"), nil, "tags: "},
		{"role tags", call("IAM", "ListRoleTags"), nil, "iam role spawn-instance-idle: tags"},
		{"profile tags", call("IAM", "ListInstanceProfileTags"), nil, "iam instance profile spawn-instance-busy: tags"},
		{"topics", call("SNS", "ListTopics"), nil, "us-east-1: sns topics"},
		{"topic tags", call("SNS", "ListTagsForResource"), nil, "us-east-1: sns topic spawn-pipeline-abc: tags"},
		{"calque queues", call("SQS", "ListQueues"), nil, "us-east-1: calque queues"},
		// Both the calque group and the security group names.
		{"security groups", call("EC2", "DescribeSecurityGroups"), nil, "us-east-1: security group names"},
		{"calque AMIs", call("EC2", "DescribeImages"), nil, "us-east-1: calque AMIs"},
		{"bucket tags", call("S3", "GetBucketTagging"), nil, "s3 bucket spawn-"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rep, gaps := failing(t, tc.fail).footprintReport(context.Background(), fpInput())
			warned := false
			for _, w := range rep.Warnings {
				warned = warned || strings.Contains(w, tc.warning)
			}
			if !warned {
				t.Fatalf("no warning containing %q in %v", tc.warning, rep.Warnings)
			}
			if got := gapRegions(gaps); strings.Join(got, ",") != strings.Join(tc.gaps, ",") {
				t.Errorf("gaps in %v, want %v (gaps %+v)", got, tc.gaps, gaps)
			}
			for _, g := range gaps {
				found := false
				for _, w := range rep.Warnings {
					found = found || w == g.Warning
				}
				if !found {
					t.Errorf("gap %q is not one of the warnings %v", g.Warning, rep.Warnings)
				}
			}
		})
	}
	// Nothing failed, nothing missing.
	if _, gaps := failing(t, func(string, string, any) bool { return false }).footprintReport(context.Background(), fpInput()); len(gaps) != 0 {
		t.Errorf("a complete footprint has gaps %+v", gaps)
	}
}

// The stacks warning names both actions an unnamed DescribeStacks is
// authorized as; it said only DescribeStacks, which the member role had.
func TestFootprintStacksWarningNamesListStacks(t *testing.T) {
	rep, gaps := failing(t, call("CloudFormation", "DescribeStacks")).footprintReport(context.Background(), fpInput())
	if len(gaps) != 1 || !strings.Contains(gaps[0].Warning, "cloudformation:DescribeStacks and cloudformation:ListStacks") {
		t.Errorf("gaps %+v, want one naming cloudformation:DescribeStacks and cloudformation:ListStacks", gaps)
	}
	if len(rep.Resources) == 0 {
		t.Error("a denied stack listing emptied the report")
	}
}

// A tag read that fails part-way leaves the resource untagged, not with the
// pages read before the failure: a later page could hold the permanent tag.
// Untagged is legacy-name, never deleted, which is why it is not a gap.
func TestFootprintTagsReadPartWayAreDropped(t *testing.T) {
	f := fpAccount(t)
	c := NewClientFromConfig(sdkanswer.Config("us-east-1", func(service, op string, in any) (any, error) {
		switch service + "." + op {
		case "IAM.ListPolicyTags":
			if in.(*iam.ListPolicyTagsInput).Marker == nil {
				return &iam.ListPolicyTagsOutput{Tags: iamT(spawnT()), IsTruncated: true, Marker: aws.String("2")}, nil
			}
			return nil, sdkanswer.Err("Throttling")
		case "IAM.ListRoleTags":
			if in.(*iam.ListRoleTagsInput).Marker == nil {
				return &iam.ListRoleTagsOutput{Tags: iamT(spawnT()), IsTruncated: true, Marker: aws.String("2")}, nil
			}
			return nil, sdkanswer.Err("Throttling")
		case "IAM.ListInstanceProfileTags":
			if in.(*iam.ListInstanceProfileTagsInput).Marker == nil {
				return &iam.ListInstanceProfileTagsOutput{Tags: iamT(spawnT()), IsTruncated: true, Marker: aws.String("2")}, nil
			}
			return nil, sdkanswer.Err("Throttling")
		}
		return f(service, op, in)
	}))
	rep, gaps := c.footprintReport(context.Background(), fpInput())
	if len(gaps) != 0 {
		t.Errorf("tag reads made gaps %+v", gaps)
	}
	by := map[string]footprint.Resource{}
	for _, r := range rep.Resources {
		by[r.Type+" "+r.Name] = r
	}
	for _, k := range []string{
		fs.TypeManagedPolicy + " spored-policy-v3",
		fs.TypeRole + " spawn-instance-idle",
		fs.TypeInstanceProfile + " spawn-instance-busy",
	} {
		wantRes(t, by, k, footprint.OwnershipLegacyName, by[k].Class, false)
	}
}

// GatherFootprint's own scans: the tagged scan and the IAM role and profile
// listings are gaps; the control plane's and the bucket listing are not.
func TestGatherFootprintGaps(t *testing.T) {
	taggedScan := func(s, o string, in any) bool {
		if s != "Resource Groups Tagging API" || o != "GetResources" {
			return false
		}
		tf := in.(*rgt.GetResourcesInput).TagFilters
		return len(tf) > 0 && aws.ToString(tf[0].Key) == "spawn:managed"
	}
	cases := []struct {
		name string
		fail func(service, op string, in any) bool
		gaps []string
		note string
	}{
		{"the tagged scan", taggedScan, []string{"us-east-1"}, "us-east-1: tagged scan"},
		{"roles", call("IAM", "ListRoles"), []string{fs.RegionGlobal}, "iam roles"},
		{"instance profiles", call("IAM", "ListInstanceProfiles"), []string{fs.RegionGlobal}, "iam instance profiles"},
		{"buckets", call("S3", "ListBuckets"), nil, "s3: "},
		{"functions", call("Lambda", "ListFunctions"), nil, "us-east-1: lambda"},
		{"log groups", call("CloudWatch Logs", "DescribeLogGroups"), nil, "us-east-1: logs"},
		{"event buses", call("EventBridge", "ListEventBuses"), nil, "us-east-1: events buses"},
		{"rules", call("EventBridge", "ListRules"), nil, "us-east-1: events"},
		{"schedules", call("Scheduler", "ListSchedules"), nil, "us-east-1: scheduler"},
		{"tables", call("DynamoDB", "ListTables"), nil, "us-east-1: dynamodb"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c := NewClientFromConfig(sdkanswer.Config("us-east-1", func(service, op string, in any) (any, error) {
				if tc.fail(service, op, in) {
					return nil, sdkanswer.Err("AccessDenied")
				}
				return nil, nil
			}))
			in := c.GatherFootprint(context.Background(), []string{"us-east-1"})
			noted := false
			for _, n := range in.Notes {
				noted = noted || strings.HasPrefix(n, tc.note)
			}
			if !noted {
				t.Fatalf("no note starting %q in %v", tc.note, in.Notes)
			}
			if got := gapRegions(in.gaps); strings.Join(got, ",") != strings.Join(tc.gaps, ",") {
				t.Errorf("gaps in %v, want %v (%+v)", got, tc.gaps, in.gaps)
			}
			// What the report carries: the gathered gaps, each a warning.
			in.Account = fpAcct
			rep, gaps := c.footprintReport(context.Background(), in)
			if got := gapRegions(gaps); strings.Join(got, ",") != strings.Join(tc.gaps, ",") {
				t.Errorf("the report's gaps are in %v, want %v", got, tc.gaps)
			}
			for _, g := range gaps {
				found := false
				for _, w := range rep.Warnings {
					found = found || w == g.Warning
				}
				if !found {
					t.Errorf("gap %q is not a warning", g.Warning)
				}
			}
		})
	}
}

// AccountFootprintWithGaps is AccountFootprint with its gaps, and
// AccountFootprint is unchanged by them.
func TestAccountFootprintWithGaps(t *testing.T) {
	c := NewClientFromConfig(sdkanswer.Config("us-east-1", func(service, op string, _ any) (any, error) {
		if service == "CloudFormation" || (service == "IAM" && op == "ListRoles") {
			return nil, sdkanswer.Err("AccessDenied")
		}
		return nil, nil
	}))
	now := time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC)
	rep, gaps := c.AccountFootprintWithGaps(context.Background(), fpAcct, []string{"us-east-1"}, now)
	if got := gapRegions(gaps); strings.Join(got, ",") != fs.RegionGlobal+",us-east-1" {
		t.Errorf("gaps in %v, want global (roles) and us-east-1 (stacks): %+v", got, gaps)
	}
	plain := c.AccountFootprint(context.Background(), fpAcct, []string{"us-east-1"}, now)
	if rep.Account != fpAcct || len(plain.Warnings) != len(rep.Warnings) || len(plain.Resources) != len(rep.Resources) {
		t.Errorf("AccountFootprint %+v differs from AccountFootprintWithGaps' report %+v", plain, rep)
	}
}

// ScanGlobalFootprint still returns every note, gap or not.
func TestScanGlobalFootprintKeepsEveryNote(t *testing.T) {
	c := failing(t, func(s, o string, _ any) bool { return s == "IAM" || (s == "S3" && o == "ListBuckets") })
	_, notes := c.ScanGlobalFootprint(context.Background())
	joined := strings.Join(notes, "\n")
	for _, want := range []string{"iam roles: ", "iam instance profiles: ", "s3: "} {
		if !strings.Contains(joined, want) {
			t.Errorf("notes %q lack %q", notes, want)
		}
	}
}
