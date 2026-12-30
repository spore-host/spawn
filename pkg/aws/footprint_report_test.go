package aws

import (
	"bytes"
	"context"
	"encoding/json"
	"maps"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/cloudformation"
	cfntypes "github.com/aws/aws-sdk-go-v2/service/cloudformation/types"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	ec2types "github.com/aws/aws-sdk-go-v2/service/ec2/types"
	"github.com/aws/aws-sdk-go-v2/service/iam"
	iamtypes "github.com/aws/aws-sdk-go-v2/service/iam/types"
	rgt "github.com/aws/aws-sdk-go-v2/service/resourcegroupstaggingapi"
	rgttypes "github.com/aws/aws-sdk-go-v2/service/resourcegroupstaggingapi/types"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	s3types "github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/aws/aws-sdk-go-v2/service/sns"
	snstypes "github.com/aws/aws-sdk-go-v2/service/sns/types"
	"github.com/aws/aws-sdk-go-v2/service/sqs"
	"github.com/spore-host/libs/footprint"
	libtags "github.com/spore-host/libs/tags"

	"github.com/spore-host/spawn/internal/sdkanswer"
	fs "github.com/spore-host/spawn/pkg/footprintspawn"
)

// spawn#1653: `spawn footprint -o json` in the libs/footprint schema. The
// account is answered in-process (internal/sdkanswer), so the real SDK
// clients, paginators and all, run against a scripted account.

const fpAcct = "123456789012"

func spawnT(kv ...string) map[string]string {
	m := map[string]string{libtags.ManagedBy: "spawn", "spawn:managed": "true"}
	for i := 0; i+1 < len(kv); i += 2 {
		m[kv[i]] = kv[i+1]
	}
	return m
}

func ec2T(m map[string]string) []ec2types.Tag {
	var out []ec2types.Tag
	for k, v := range m {
		out = append(out, ec2types.Tag{Key: aws.String(k), Value: aws.String(v)})
	}
	return out
}

func iamT(m map[string]string) []iamtypes.Tag {
	var out []iamtypes.Tag
	for k, v := range m {
		out = append(out, iamtypes.Tag{Key: aws.String(k), Value: aws.String(v)})
	}
	return out
}

// fpAccount is a scripted account: one region, and enough of each source for
// every class and ownership.
func fpAccount(t *testing.T) sdkanswer.Func {
	t.Helper()
	return func(service, op string, in any) (any, error) {
		switch service + "." + op {
		case "Resource Groups Tagging API.GetResources":
			// The spore-host:managed-by scan: a lagotto role-like queue
			// (foreign) and a spawn-tagged queue only the new tag marks.
			return &rgt.GetResourcesOutput{ResourceTagMappingList: []rgttypes.ResourceTagMapping{
				{ResourceARN: aws.String("arn:aws:sqs:us-east-1:" + fpAcct + ":lagotto-watch"), Tags: []rgttypes.Tag{{Key: aws.String(libtags.ManagedBy), Value: aws.String("lagotto")}}},
				{ResourceARN: aws.String("arn:aws:sqs:us-east-1:" + fpAcct + ":spawn-pool-run1"), Tags: []rgttypes.Tag{
					{Key: aws.String(libtags.ManagedBy), Value: aws.String("spawn")}, {Key: aws.String("spawn:managed"), Value: aws.String("true")}}},
			}}, nil
		case "IAM.ListPolicies":
			return &iam.ListPoliciesOutput{Policies: []iamtypes.Policy{
				{Arn: aws.String("arn:aws:iam::" + fpAcct + ":policy/spore-host/spawn-instance-boundary"), PolicyName: aws.String("spawn-instance-boundary"),
					Path: aws.String("/spore-host/"), AttachmentCount: aws.Int32(0), PermissionsBoundaryUsageCount: aws.Int32(0)},
				{Arn: aws.String("arn:aws:iam::" + fpAcct + ":policy/spore-host/spored-policy-v3"), PolicyName: aws.String("spored-policy-v3"),
					Path: aws.String("/spore-host/"), AttachmentCount: aws.Int32(0)},
				{Arn: aws.String("arn:aws:iam::" + fpAcct + ":policy/spore-host/spored-baseline-policy-v2"), PolicyName: aws.String("spored-baseline-policy-v2"),
					Path: aws.String("/spore-host/"), AttachmentCount: aws.Int32(2)},
			}}, nil
		case "IAM.ListPolicyTags":
			arn := aws.ToString(in.(*iam.ListPolicyTagsInput).PolicyArn)
			if strings.HasSuffix(arn, "boundary") {
				return &iam.ListPolicyTagsOutput{Tags: iamT(spawnT(libtags.Permanent, "true"))}, nil
			}
			return &iam.ListPolicyTagsOutput{Tags: iamT(spawnT())}, nil
		case "IAM.ListRoleTags":
			name := aws.ToString(in.(*iam.ListRoleTagsInput).RoleName)
			if strings.HasPrefix(name, "calque-") {
				return &iam.ListRoleTagsOutput{Tags: iamT(map[string]string{libtags.ManagedBy: "calque"})}, nil
			}
			return &iam.ListRoleTagsOutput{Tags: iamT(spawnT())}, nil
		case "IAM.ListInstanceProfileTags":
			return &iam.ListInstanceProfileTagsOutput{Tags: iamT(spawnT())}, nil
		case "IAM.ListAttachedRolePolicies":
			if aws.ToString(in.(*iam.ListAttachedRolePoliciesInput).RoleName) == "spawn-instance-busy" {
				return &iam.ListAttachedRolePoliciesOutput{AttachedPolicies: []iamtypes.AttachedPolicy{
					{PolicyArn: aws.String("arn:aws:iam::" + fpAcct + ":policy/spore-host/spored-baseline-policy-v2")}}}, nil
			}
			return nil, nil
		case "CloudFormation.DescribeStacks":
			return &cloudformation.DescribeStacksOutput{Stacks: []cfntypes.Stack{
				{StackName: aws.String("spawn-bot"), StackId: aws.String("arn:aws:cloudformation:us-east-1:" + fpAcct + ":stack/spawn-bot/1"),
					StackStatus: cfntypes.StackStatusCreateComplete, Tags: []cfntypes.Tag{{Key: aws.String(libtags.Role), Value: aws.String("service")}}},
				{StackName: aws.String("spawn-reaper-crossaccount"), StackId: aws.String("arn:aws:cloudformation:us-east-1:" + fpAcct + ":stack/spawn-reaper-crossaccount/2"),
					StackStatus: cfntypes.StackStatusUpdateComplete},
				{StackName: aws.String("spore-member-events"), StackId: aws.String("arn:aws:cloudformation:us-east-1:" + fpAcct + ":stack/spore-member-events/3"),
					StackStatus: cfntypes.StackStatusUpdateInProgress},
				{StackName: aws.String("someone-elses"), StackId: aws.String("arn:aws:cloudformation:us-east-1:" + fpAcct + ":stack/someone-elses/4"),
					StackStatus: cfntypes.StackStatusCreateComplete},
			}}, nil
		case "SNS.ListTopics":
			return &sns.ListTopicsOutput{Topics: []snstypes.Topic{
				{TopicArn: aws.String("arn:aws:sns:us-east-1:" + fpAcct + ":spawn-pipeline-abc")},
				{TopicArn: aws.String("arn:aws:sns:us-east-1:" + fpAcct + ":unrelated")},
			}}, nil
		case "SNS.ListTagsForResource":
			return &sns.ListTagsForResourceOutput{Tags: []snstypes.Tag{{Key: aws.String(libtags.ManagedBy), Value: aws.String("spawn")}}}, nil
		case "SQS.ListQueues":
			return &sqs.ListQueuesOutput{QueueUrls: []string{"https://sqs.us-east-1.amazonaws.com/" + fpAcct + "/calque-jobs"}}, nil
		case "SQS.ListQueueTags":
			return &sqs.ListQueueTagsOutput{Tags: map[string]string{libtags.ManagedBy: "calque"}}, nil
		case "EC2.DescribeSecurityGroups":
			f := in.(*ec2.DescribeSecurityGroupsInput).Filters[0]
			if aws.ToString(f.Name) == "group-name" {
				return &ec2.DescribeSecurityGroupsOutput{SecurityGroups: []ec2types.SecurityGroup{
					{GroupId: aws.String("sg-calque"), GroupName: aws.String("calque-nfs-sg"), Tags: ec2T(map[string]string{libtags.ManagedBy: "calque"})}}}, nil
			}
			return &ec2.DescribeSecurityGroupsOutput{SecurityGroups: []ec2types.SecurityGroup{
				{GroupId: aws.String("sg-busy"), GroupName: aws.String("spawn-dcv")},
				{GroupId: aws.String("sg-idle"), GroupName: aws.String("spawn-mpi-x")},
			}}, nil
		case "EC2.DescribeNetworkInterfaces":
			return &ec2.DescribeNetworkInterfacesOutput{NetworkInterfaces: []ec2types.NetworkInterface{
				{Groups: []ec2types.GroupIdentifier{{GroupId: aws.String("sg-busy")}}}}}, nil
		case "EC2.DescribeImages":
			return &ec2.DescribeImagesOutput{Images: []ec2types.Image{{ImageId: aws.String("ami-0123456789abcdef1"), Name: aws.String("calque-worker-2026")}}}, nil
		case "EC2.DescribeRegions":
			return &ec2.DescribeRegionsOutput{Regions: []ec2types.Region{{RegionName: aws.String("us-east-1")}}}, nil
		case "EC2.DescribeInstances":
			fl := in.(*ec2.DescribeInstancesInput).Filters
			if len(fl) > 0 && aws.ToString(fl[0].Name) == "instance-id" {
				return &ec2.DescribeInstancesOutput{Reservations: []ec2types.Reservation{{Instances: []ec2types.Instance{{
					InstanceId:         aws.String("i-0123456789abcdef0"),
					SecurityGroups:     []ec2types.GroupIdentifier{{GroupId: aws.String("sg-busy")}},
					IamInstanceProfile: &ec2types.IamInstanceProfile{Arn: aws.String("arn:aws:iam::" + fpAcct + ":instance-profile/spawn-instance-busy")},
				}}}}}, nil
			}
			// WorkersInUse: one live instance with the busy profile, in pool run1.
			return &ec2.DescribeInstancesOutput{Reservations: []ec2types.Reservation{{Instances: []ec2types.Instance{{
				InstanceId:         aws.String("i-0123456789abcdef0"),
				IamInstanceProfile: &ec2types.IamInstanceProfile{Arn: aws.String("arn:aws:iam::" + fpAcct + ":instance-profile/spawn-instance-busy")},
				Tags:               ec2T(map[string]string{"spawn:pool-run-id": "run1"}),
			}}}}}, nil
		case "S3.GetBucketTagging":
			return &s3.GetBucketTaggingOutput{TagSet: []s3types.Tag{{Key: aws.String("spawn:managed"), Value: aws.String("true")},
				{Key: aws.String(libtags.ManagedBy), Value: aws.String("spawn")}}}, nil
		case "S3.ListObjectVersions":
			return &s3.ListObjectVersionsOutput{Versions: []s3types.ObjectVersion{{Key: aws.String("task/out.json")}}}, nil
		}
		return nil, nil
	}
}

// fpInput is what the existing scans would have handed FootprintReport.
func fpInput() FootprintInput {
	return FootprintInput{
		Account: fpAcct, Regions: []string{"us-east-1"}, Now: time.Date(2026, 11, 16, 12, 0, 0, 0, time.UTC),
		Tagged: []ManagedResource{
			{ARN: "arn:aws:ec2:us-east-1:" + fpAcct + ":instance/i-0123456789abcdef0", Service: "ec2", ResourceType: "instance",
				ID: "i-0123456789abcdef0", Region: "us-east-1", State: "running", Tags: spawnT()},
			{ARN: "arn:aws:ec2:us-east-1:" + fpAcct + ":volume/vol-0123456789abcdef0", Service: "ec2", ResourceType: "volume",
				ID: "vol-0123456789abcdef0", Region: "us-east-1", State: "available", Tags: spawnT()},
			{ARN: "arn:aws:ec2:us-east-1:" + fpAcct + ":security-group/sg-busy", Service: "ec2", ResourceType: "security-group",
				ID: "sg-busy", Region: "us-east-1", Tags: spawnT()},
			{ARN: "arn:aws:ec2:us-east-1:" + fpAcct + ":security-group/sg-idle", Service: "ec2", ResourceType: "security-group",
				ID: "sg-idle", Region: "us-east-1", Tags: spawnT()},
			{ARN: "arn:aws:ec2:us-east-1::image/ami-mine", Service: "ec2", ResourceType: "image", ID: "ami-mine", Region: "us-east-1", Tags: spawnT()},
		},
		Global: []ControlPlaneResource{
			{Service: "iam", Kind: "role", Name: "spawn-instance-busy", ARN: "arn:aws:iam::" + fpAcct + ":role/spawn-instance-busy"},
			{Service: "iam", Kind: "instance-profile", Name: "spawn-instance-busy", ARN: "arn:aws:iam::" + fpAcct + ":instance-profile/spawn-instance-busy",
				profileRoleARNs: []string{"arn:aws:iam::" + fpAcct + ":role/spawn-instance-busy"}},
			{Service: "iam", Kind: "role", Name: "spawn-instance-idle", ARN: "arn:aws:iam::" + fpAcct + ":role/spawn-instance-idle"},
			{Service: "iam", Kind: "role", Name: "calque-worker", ARN: "arn:aws:iam::" + fpAcct + ":role/calque-worker"},
			{Service: "s3", Kind: "bucket", Name: "spawn-results-" + fpAcct + "-us-east-1", ARN: "arn:aws:s3:::spawn-results-" + fpAcct + "-us-east-1", bucketRegion: "us-east-1"},
			{Service: "s3", Kind: "bucket", Name: "spawn-staging-" + fpAcct + "-us-east-1", ARN: "arn:aws:s3:::spawn-staging-" + fpAcct + "-us-east-1", bucketRegion: "us-east-1"},
		},
	}
}

func fpReport(t *testing.T) (*footprint.Report, map[string]footprint.Resource) {
	t.Helper()
	c := NewClientFromConfig(sdkanswer.Config("us-east-1", fpAccount(t)))
	rep := c.FootprintReport(context.Background(), fpInput())
	byName := map[string]footprint.Resource{}
	for _, r := range rep.Resources {
		byName[r.Type+" "+r.Name] = r
	}
	return rep, byName
}

func wantRes(t *testing.T, by map[string]footprint.Resource, key string, own footprint.Ownership, class footprint.Class, deletable bool) footprint.Resource {
	t.Helper()
	r, ok := by[key]
	if !ok {
		t.Fatalf("%s not in the report; have %v", key, fpKeys(by))
	}
	if r.Ownership != own || r.Class != class || r.Deletable != deletable {
		t.Errorf("%s: ownership %s class %s deletable %v (%s), want %s %s %v", key, r.Ownership, r.Class, r.Deletable, r.Reason, own, class, deletable)
	}
	return r
}

func fpKeys(m map[string]footprint.Resource) []string {
	var out []string
	for k := range m {
		out = append(out, k)
	}
	return out
}

// The new inventory sources: /spore-host/ policies, stacks, spawn-pipeline-*
// topics, and calque's resources as foreign.
func TestFootprintReportNewSources(t *testing.T) {
	_, by := fpReport(t)

	wantRes(t, by, fs.TypeManagedPolicy+" spawn-instance-boundary", footprint.OwnershipTagged, footprint.ClassPermanent, false)
	wantRes(t, by, fs.TypeManagedPolicy+" spored-policy-v3", footprint.OwnershipTagged, footprint.ClassLitter, true)
	// Attached twice, once to a role listed here: the other holder is
	// outside the footprint, so it is active, and kept (spawn#1720).
	wantRes(t, by, fs.TypeManagedPolicy+" spored-baseline-policy-v2", footprint.OwnershipTagged, footprint.ClassActive, false)

	// Only spore-host:managed-by=spawn is spawn's (spawn#1658): a stack with
	// only spawn's name is foreign, listed and never deleted. One tagged
	// spore-host:role=service alone is spore.host's own service, not
	// spawn's, and is not listed at all.
	if r, ok := by[fs.TypeStack+" spawn-bot"]; ok {
		t.Errorf("the service's stack (role=service, no managed-by) is listed: %s %s", r.Ownership, r.Class)
	}
	wantRes(t, by, fs.TypeStack+" spawn-reaper-crossaccount", footprint.OwnershipForeign, footprint.ClassResidue, false)
	wantRes(t, by, fs.TypeStack+" spore-member-events", footprint.OwnershipForeign, footprint.ClassActive, false)
	if _, ok := by[fs.TypeStack+" someone-elses"]; ok {
		t.Error("a stack not named like spore.host's was listed")
	}

	wantRes(t, by, fs.TypeTopic+" spawn-pipeline-abc", footprint.OwnershipTagged, footprint.ClassLitter, false)
	if _, ok := by[fs.TypeTopic+" unrelated"]; ok {
		t.Error("a topic not named spawn-pipeline-* was listed")
	}

	for _, k := range []string{
		fs.TypeQueue + " calque-jobs", fs.TypeSecurityGroup + " calque-nfs-sg", fs.TypeRole + " calque-worker", fs.TypeQueue + " lagotto-watch",
	} {
		wantRes(t, by, k, footprint.OwnershipForeign, footprint.ClassLitter, false)
	}
	wantRes(t, by, fs.TypeImage+" calque-worker-2026", footprint.OwnershipForeign, footprint.ClassUserData, false)
}

// Classification of what the existing scans found, and the dependencies.
func TestFootprintReportClassifiesAndLinks(t *testing.T) {
	_, by := fpReport(t)

	// Active is never deletable (spawn#1720).
	inst := wantRes(t, by, fs.TypeInstance+" i-0123456789abcdef0", footprint.OwnershipTagged, footprint.ClassActive, false)
	wantRes(t, by, fs.TypeVolume+" vol-0123456789abcdef0", footprint.OwnershipTagged, footprint.ClassLitter, true)
	wantRes(t, by, fs.TypeSecurityGroup+" spawn-dcv", footprint.OwnershipTagged, footprint.ClassActive, false)
	wantRes(t, by, fs.TypeSecurityGroup+" spawn-mpi-x", footprint.OwnershipTagged, footprint.ClassLitter, true)
	wantRes(t, by, fs.TypeImage+" ami-mine", footprint.OwnershipTagged, footprint.ClassUserData, false)
	prof := wantRes(t, by, fs.TypeInstanceProfile+" spawn-instance-busy", footprint.OwnershipTagged, footprint.ClassActive, false)
	role := wantRes(t, by, fs.TypeRole+" spawn-instance-busy", footprint.OwnershipTagged, footprint.ClassActive, false)
	wantRes(t, by, fs.TypeRole+" spawn-instance-idle", footprint.OwnershipTagged, footprint.ClassLitter, true)
	wantRes(t, by, fs.TypeQueue+" spawn-pool-run1", footprint.OwnershipTagged, footprint.ClassActive, false)
	wantRes(t, by, fs.TypeBucket+" spawn-results-"+fpAcct+"-us-east-1", footprint.OwnershipTagged, footprint.ClassUserData, false)
	wantRes(t, by, fs.TypeBucket+" spawn-staging-"+fpAcct+"-us-east-1", footprint.OwnershipTagged, footprint.ClassLitter, true)

	has := func(r footprint.Resource, arn string) bool {
		for _, d := range r.DependsOn {
			if d == arn {
				return true
			}
		}
		return false
	}
	if !has(inst, "arn:aws:ec2:us-east-1:"+fpAcct+":security-group/sg-busy") || !has(inst, prof.ARN) {
		t.Errorf("instance depends_on %v, want its security group and profile", inst.DependsOn)
	}
	if !has(prof, role.ARN) {
		t.Errorf("profile depends_on %v, want its role", prof.DependsOn)
	}
	if !has(role, "arn:aws:iam::"+fpAcct+":policy/spore-host/spored-baseline-policy-v2") {
		t.Errorf("role depends_on %v, want its attached policy", role.DependsOn)
	}
}

// The report round-trips through footprint.Decode, which is what
// `spawn teardown --plan` reads it with.
func TestFootprintReportRoundTrips(t *testing.T) {
	rep, _ := fpReport(t)
	var buf bytes.Buffer
	if err := json.NewEncoder(&buf).Encode(rep); err != nil {
		t.Fatal(err)
	}
	got, err := footprint.Decode(&buf)
	if err != nil {
		t.Fatalf("Decode: %v\n%s", err, buf.String())
	}
	if got.Tool != fs.Tool || got.Account != fpAcct || len(got.Resources) != len(rep.Resources) {
		t.Fatalf("decoded tool %q account %q %d resources, want spawn %s %d", got.Tool, got.Account, len(got.Resources), fpAcct, len(rep.Resources))
	}
	for i := range rep.Resources {
		a, b := rep.Resources[i], got.Resources[i]
		if a.ARN != b.ARN || a.Class != b.Class || a.Ownership != b.Ownership || a.Deletable != b.Deletable || len(a.DependsOn) != len(b.DependsOn) {
			t.Errorf("resource %d changed in the round trip: %+v -> %+v", i, a, b)
		}
	}
	if _, err := footprint.NewPlan(fs.Tool, fs.Patterns, got.Resources); err != nil {
		t.Errorf("the decoded report does not make a plan: %v", err)
	}
}

// Every class and ownership the report gives is one Decode accepts, and a
// failed listing is a warning, never a dropped report.
func TestFootprintReportWarnsOnAFailedSource(t *testing.T) {
	f := fpAccount(t)
	c := NewClientFromConfig(sdkanswer.Config("us-east-1", func(service, op string, in any) (any, error) {
		if service == "CloudFormation" {
			return nil, sdkanswer.Err("AccessDenied")
		}
		return f(service, op, in)
	}))
	rep := c.FootprintReport(context.Background(), fpInput())
	found := false
	for _, w := range rep.Warnings {
		found = found || strings.Contains(w, "cloudformation:DescribeStacks")
	}
	if !found {
		t.Errorf("warnings %v do not name the denied cloudformation:DescribeStacks", rep.Warnings)
	}
	if len(rep.Resources) == 0 {
		t.Error("a denied source emptied the report")
	}
}

// An instance check that fails makes every role, profile and pool queue
// active: "unused" could not be shown.
func TestFootprintReportFailsClosedOnInstances(t *testing.T) {
	f := fpAccount(t)
	c := NewClientFromConfig(sdkanswer.Config("us-east-1", func(service, op string, in any) (any, error) {
		if service == "EC2" && op == "DescribeRegions" {
			return nil, sdkanswer.Err("UnauthorizedOperation")
		}
		return f(service, op, in)
	}))
	rep := c.FootprintReport(context.Background(), fpInput())
	for _, r := range rep.Resources {
		if (r.Type == fs.TypeRole || r.Type == fs.TypeInstanceProfile) && r.Ownership == footprint.OwnershipTagged && r.Class != footprint.ClassActive {
			t.Errorf("%s %s is %s although instances could not be read", r.Type, r.Name, r.Class)
		}
	}
}

// spawn#1689: a listed stack keeps what it made. Its resources
// (ListStackResources) and the aws:cloudformation:stack-id tag link each one
// to the stack: the stack's row depends on it, and it is classed permanent,
// which holds in a plan of one scope too, where a regional stack's row is
// not in the global plan of the role it made.
func TestFootprintStackKeepsWhatItMade(t *testing.T) {
	const crossStack = "arn:aws:cloudformation:us-east-1:" + fpAcct + ":stack/spawn-reaper-crossaccount/2"
	const botStack = "arn:aws:cloudformation:us-east-1:" + fpAcct + ":stack/spawn-bot/1"
	const otherStack = "arn:aws:cloudformation:us-east-1:" + fpAcct + ":stack/someone-elses/4"
	base := fpAccount(t)
	c := NewClientFromConfig(sdkanswer.Config("us-east-1", func(service, op string, in any) (any, error) {
		if service+"."+op == "CloudFormation.ListStackResources" && aws.ToString(in.(*cloudformation.ListStackResourcesInput).StackName) == crossStack {
			return &cloudformation.ListStackResourcesOutput{StackResourceSummaries: []cfntypes.StackResourceSummary{
				{ResourceType: aws.String(fs.TypeRole), PhysicalResourceId: aws.String("spawn-instance-idle"), ResourceStatus: cfntypes.ResourceStatusCreateComplete},
				{ResourceType: aws.String(fs.TypeSecurityGroup), PhysicalResourceId: aws.String("sg-idle"), ResourceStatus: cfntypes.ResourceStatusCreateComplete},
				{ResourceType: aws.String(fs.TypeQueue), PhysicalResourceId: aws.String("https://sqs.us-east-1.amazonaws.com/" + fpAcct + "/spawn-pool-run1"),
					ResourceStatus: cfntypes.ResourceStatusUpdateComplete},
				// Deleted by the stack: no longer its.
				{ResourceType: aws.String(fs.TypeRole), PhysicalResourceId: aws.String("spawn-instance-busy"), ResourceStatus: cfntypes.ResourceStatusDeleteComplete},
				// Another type of the same name is not the role.
				{ResourceType: aws.String(fs.TypeLogGroup), PhysicalResourceId: aws.String("spawn-instance-idle"), ResourceStatus: cfntypes.ResourceStatusCreateComplete},
			}}, nil
		}
		return base(service, op, in)
	}))
	in := fpInput()
	// The volume carries the bot stack's ID tag; a key pair another,
	// unlisted, stack's.
	in.Tagged[1].Tags = spawnT(cfnStackIDTag, botStack)
	in.Tagged = append(in.Tagged, ManagedResource{ARN: "arn:aws:ec2:us-east-1:" + fpAcct + ":key-pair/key-0123456789abcdef0", Service: "ec2",
		ResourceType: "key-pair", ID: "key-0123456789abcdef0", Region: "us-east-1", Tags: spawnT(cfnStackIDTag, otherStack, "spawn:purpose", "ssh-key-session")})
	rep, gaps := c.FootprintReportWithGaps(context.Background(), in)
	if len(gaps) != 0 {
		t.Fatalf("gaps %+v", gaps)
	}
	by := map[string]footprint.Resource{}
	for _, r := range rep.Resources {
		by[r.ARN] = r
	}
	role := "arn:aws:iam::" + fpAcct + ":role/spawn-instance-idle"
	sg := "arn:aws:ec2:us-east-1:" + fpAcct + ":security-group/sg-idle"
	queue := "arn:aws:sqs:us-east-1:" + fpAcct + ":spawn-pool-run1"
	vol := "arn:aws:ec2:us-east-1:" + fpAcct + ":volume/vol-0123456789abcdef0"
	key := "arn:aws:ec2:us-east-1:" + fpAcct + ":key-pair/key-0123456789abcdef0"
	for arn, stack := range map[string]string{role: "spawn-reaper-crossaccount", sg: "spawn-reaper-crossaccount", queue: "spawn-reaper-crossaccount",
		vol: "spawn-bot", key: "someone-elses"} {
		r := by[arn]
		if r.Class != footprint.ClassPermanent || r.Deletable || !strings.Contains(r.Reason, "made by the CloudFormation stack "+stack) {
			t.Errorf("%s: class %s deletable %v (%s), want permanent, kept for the stack %s", arn, r.Class, r.Deletable, r.Reason, stack)
		}
	}
	deps := func(arn string) []string { return by[arn].DependsOn }
	if got := strings.Join(deps(crossStack), ","); !strings.Contains(got, role) || !strings.Contains(got, sg) || !strings.Contains(got, queue) {
		t.Errorf("the cross-account stack depends_on %v, want its role, security group and queue", deps(crossStack))
	}
	if !slicesContain(deps(botStack), vol) || slicesContain(deps(botStack), key) || slicesContain(deps(crossStack), key) {
		t.Errorf("bot stack depends_on %v, want the volume its tag names and not the other stack's key", deps(botStack))
	}
	// What the stack deleted, and the other type, are not its.
	if busy := by["arn:aws:iam::"+fpAcct+":role/spawn-instance-busy"]; busy.Class != footprint.ClassActive || busy.Deletable {
		t.Errorf("a role the stack deleted: %s %v (%s), want it judged as before: active, and kept", busy.Class, busy.Deletable, busy.Reason)
	}
	// One scope at a time, as the reaper plans: the global plan holds the
	// role, though the stack is not in it.
	var global []footprint.Resource
	for _, r := range rep.Resources {
		if r.Region == fs.RegionGlobal {
			global = append(global, r)
		}
	}
	plan, err := footprint.NewPlan(fs.Tool, fs.Patterns, global)
	if err != nil {
		t.Fatal(err)
	}
	res, err := footprint.Execute(context.Background(), plan, footprint.ModeReport, passDeleter{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, a := range res.Actions {
		if a.ARN == role && a.Outcome != footprint.OutcomeKept {
			t.Errorf("the global plan alone: the stack's role is %s (%s), want kept", a.Outcome, a.Reason)
		}
	}
	// And the whole plan orders without a cycle.
	if _, err := footprint.NewPlan(fs.Tool, fs.Patterns, rep.Resources); err != nil {
		t.Errorf("plan: %v", err)
	}
}

// passDeleter re-reads every resource as planned and deletes nothing.
type passDeleter struct{}

func (passDeleter) Describe(_ context.Context, r footprint.Resource) (footprint.Resource, error) {
	return footprint.Resource{Tags: r.Tags}, nil
}
func (passDeleter) Delete(context.Context, footprint.Resource) error { return nil }

func slicesContain(xs []string, s string) bool {
	for _, x := range xs {
		if x == s {
			return true
		}
	}
	return false
}

// spawn#1689: the physical IDs a stack's resources carry, per type.
func TestListedStackOwns(t *testing.T) {
	st := listedStack{arn: "arn:aws:cloudformation:us-east-1:" + fpAcct + ":stack/spawn-x/1", name: "spawn-x", region: "us-east-1", resources: []stackResource{
		{typ: fs.TypeRole, physical: "spawn-r"},
		{typ: fs.TypeManagedPolicy, physical: "arn:aws:iam::" + fpAcct + ":policy/spore-host/spawn-p"},
		{typ: fs.TypeQueue, physical: "https://sqs.us-east-1.amazonaws.com/" + fpAcct + "/spawn-q"},
		{typ: fs.TypeRule, physical: "spawn-bus|spawn-rule"},
		{typ: fs.TypeRule, physical: "spawn-default-rule"},
		{typ: fs.TypeSecurityGroup, physical: "sg-1"},
		{typ: fs.TypeFunction, physical: ""},
	}}
	for _, c := range []struct {
		r    footprint.Resource
		want bool
	}{
		{footprint.Resource{ARN: "arn:aws:iam::" + fpAcct + ":role/spawn-r", Type: fs.TypeRole, Region: fs.RegionGlobal, Name: "spawn-r"}, true},
		{footprint.Resource{ARN: "arn:aws:iam::" + fpAcct + ":policy/spore-host/spawn-p", Type: fs.TypeManagedPolicy, Region: fs.RegionGlobal, Name: "spawn-p"}, true},
		{footprint.Resource{ARN: "arn:aws:sqs:us-east-1:" + fpAcct + ":spawn-q", Type: fs.TypeQueue, Region: "us-east-1", Name: "spawn-q"}, true},
		{footprint.Resource{ARN: "arn:aws:events:us-east-1:" + fpAcct + ":rule/spawn-bus/spawn-rule", Type: fs.TypeRule, Region: "us-east-1", Name: "spawn-rule"}, true},
		// #1689 review: a rule is its bus and name. The same name on
		// another bus is not the stack's; no "|" is the default bus.
		{footprint.Resource{ARN: "arn:aws:events:us-east-1:" + fpAcct + ":rule/other-bus/spawn-rule", Type: fs.TypeRule, Region: "us-east-1", Name: "spawn-rule"}, false},
		{footprint.Resource{ARN: "arn:aws:events:us-east-1:" + fpAcct + ":rule/spawn-rule", Type: fs.TypeRule, Region: "us-east-1", Name: "spawn-rule"}, false},
		{footprint.Resource{ARN: "arn:aws:events:us-east-1:" + fpAcct + ":rule/spawn-default-rule", Type: fs.TypeRule, Region: "us-east-1", Name: "spawn-default-rule"}, true},
		{footprint.Resource{ARN: "arn:aws:events:us-east-1:" + fpAcct + ":rule/spawn-bus/spawn-default-rule", Type: fs.TypeRule, Region: "us-east-1", Name: "spawn-default-rule"}, false},
		{footprint.Resource{ARN: "arn:aws:ec2:us-east-1:" + fpAcct + ":security-group/sg-1", Type: fs.TypeSecurityGroup, Region: "us-east-1", Name: "spawn-dcv"}, true},
		// Another region's is not this stack's; nor another type's; nor
		// one whose physical ID the stack does not know.
		{footprint.Resource{ARN: "arn:aws:sqs:us-west-2:" + fpAcct + ":spawn-q", Type: fs.TypeQueue, Region: "us-west-2", Name: "spawn-q"}, false},
		{footprint.Resource{ARN: "arn:aws:iam::" + fpAcct + ":instance-profile/spawn-r", Type: fs.TypeInstanceProfile, Region: fs.RegionGlobal, Name: "spawn-r"}, false},
		{footprint.Resource{ARN: "arn:aws:lambda:us-east-1:" + fpAcct + ":function:spawn-f", Type: fs.TypeFunction, Region: "us-east-1", Name: "spawn-f"}, false},
	} {
		if got := st.owns(c.r); got != c.want {
			t.Errorf("%s: owns = %v, want %v", c.r.ARN, got, c.want)
		}
	}
}

// spawn#1689 review: only a stack that exists, and can still remove what it
// made, keeps it. What a failed stack made, what its stack could not
// delete, and what a deleted stack left are litter, saying why, so teardown
// can remove them; a stack ID in a region not scanned holds the plan; and a
// stack-made bucket holding user data keeps its user-data reason.
func TestFootprintStackLinksOnlyWhatItCanStillOwn(t *testing.T) {
	const crossStack = "arn:aws:cloudformation:us-east-1:" + fpAcct + ":stack/spawn-reaper-crossaccount/2"
	const failedStack = "arn:aws:cloudformation:us-east-1:" + fpAcct + ":stack/spawn-old/5"
	const goneStack = "arn:aws:cloudformation:us-east-1:" + fpAcct + ":stack/spawn-gone/6"
	const westStack = "arn:aws:cloudformation:us-west-2:" + fpAcct + ":stack/spawn-west/7"
	// Not named like spore.host's, so not listed, but it exists, failed.
	const theirsFailed = "arn:aws:cloudformation:us-east-1:" + fpAcct + ":stack/theirs-failed/9"
	base := fpAccount(t)
	c := NewClientFromConfig(sdkanswer.Config("us-east-1", func(service, op string, in any) (any, error) {
		switch service + "." + op {
		case "CloudFormation.DescribeStacks":
			out, _ := base(service, op, in)
			d := *out.(*cloudformation.DescribeStacksOutput)
			d.Stacks = append(append([]cfntypes.Stack(nil), d.Stacks...), cfntypes.Stack{StackName: aws.String("spawn-old"), StackId: aws.String(failedStack),
				StackStatus: cfntypes.StackStatusDeleteFailed}, cfntypes.Stack{StackName: aws.String("theirs-failed"), StackId: aws.String(theirsFailed),
				StackStatus: cfntypes.StackStatusRollbackFailed})
			return &d, nil
		case "CloudFormation.ListStackResources":
			switch aws.ToString(in.(*cloudformation.ListStackResourcesInput).StackName) {
			case crossStack:
				return &cloudformation.ListStackResourcesOutput{StackResourceSummaries: []cfntypes.StackResourceSummary{
					// Could not delete it: it blocks the stack's delete.
					{ResourceType: aws.String(fs.TypeSecurityGroup), PhysicalResourceId: aws.String("sg-idle"), ResourceStatus: cfntypes.ResourceStatusDeleteFailed},
					// Holds user data.
					{ResourceType: aws.String(fs.TypeBucket), PhysicalResourceId: aws.String("spawn-results-" + fpAcct + "-us-east-1"),
						ResourceStatus: cfntypes.ResourceStatusCreateComplete},
				}}, nil
			case failedStack:
				return &cloudformation.ListStackResourcesOutput{StackResourceSummaries: []cfntypes.StackResourceSummary{
					{ResourceType: aws.String(fs.TypeRole), PhysicalResourceId: aws.String("spawn-instance-idle"), ResourceStatus: cfntypes.ResourceStatusDeleteFailed},
				}}, nil
			}
		}
		return base(service, op, in)
	}))
	in := fpInput()
	// The volume was made by a stack that no longer exists; a key pair by
	// one in a region not scanned.
	in.Tagged[1].Tags = spawnT(cfnStackIDTag, goneStack)
	in.Tagged = append(in.Tagged, ManagedResource{ARN: "arn:aws:ec2:us-east-1:" + fpAcct + ":key-pair/key-0123456789abcdef0", Service: "ec2",
		ResourceType: "key-pair", ID: "key-0123456789abcdef0", Region: "us-east-1", Tags: spawnT(cfnStackIDTag, westStack)},
		ManagedResource{ARN: "arn:aws:ec2:us-east-1:" + fpAcct + ":key-pair/key-0123456789abcdef1", Service: "ec2",
			ResourceType: "key-pair", ID: "key-0123456789abcdef1", Region: "us-east-1", Tags: spawnT(cfnStackIDTag, theirsFailed)})
	rep, gaps := c.FootprintReportWithGaps(context.Background(), in)
	by := map[string]footprint.Resource{}
	for _, r := range rep.Resources {
		by[r.ARN] = r
	}
	// Each leftover is released from the stack the footprint read
	// (StackReleased), so that footprint.Deletable, which refuses what a
	// stack's tags name (libs#100), passes it: by the plan, and at the
	// re-check, whose live tags may carry the stack's even where the
	// footprint's did not. What a stack still owns is released from nothing.
	for arn, want := range map[string]struct {
		class     footprint.Class
		deletable bool
		reason    string
		released  string
	}{
		"arn:aws:iam::" + fpAcct + ":role/spawn-instance-idle":              {footprint.ClassLitter, true, "its stack spawn-old is DELETE_FAILED: teardown may delete it", failedStack},
		"arn:aws:ec2:us-east-1:" + fpAcct + ":security-group/sg-idle":       {footprint.ClassLitter, true, "its stack spawn-reaper-crossaccount could not delete it (DELETE_FAILED)", crossStack},
		"arn:aws:ec2:us-east-1:" + fpAcct + ":volume/vol-0123456789abcdef0": {footprint.ClassLitter, true, "its stack " + goneStack + " no longer exists", goneStack},
		"arn:aws:s3:::spawn-results-" + fpAcct + "-us-east-1":               {footprint.ClassUserData, false, "user-data", ""},
	} {
		r := by[arn]
		if r.Class != want.class || r.Deletable != want.deletable || !strings.Contains(r.Reason, want.reason) {
			t.Errorf("%s: class %s deletable %v (%s), want %s %v saying %q", arn, r.Class, r.Deletable, r.Reason, want.class, want.deletable, want.reason)
		}
		if r.StackReleased != want.released {
			t.Errorf("%s: stack_released %q, want %q", arn, r.StackReleased, want.released)
		}
		// As the re-check sees it: its live tags name the stack.
		live := r
		live.Tags = maps.Clone(r.Tags)
		live.Tags[footprint.StackIDTag] = want.released
		if ok, why := fs.Deletable(live); want.deletable && !ok {
			t.Errorf("%s, its stack's tags read live: refused (%s)", arn, why)
		}
	}
	for _, stack := range []string{crossStack, failedStack} {
		for _, d := range by[stack].DependsOn {
			if strings.Contains(d, "sg-idle") || strings.Contains(d, "spawn-instance-idle") {
				t.Errorf("%s depends on %s, which it cannot remove: a kept stack would keep it", stack, d)
			}
		}
	}
	// Another stack's, failed: not kept for it, and released from it.
	if k := by["arn:aws:ec2:us-east-1:"+fpAcct+":key-pair/key-0123456789abcdef1"]; k.Class == footprint.ClassPermanent ||
		!strings.Contains(k.Reason, "its stack theirs-failed is ROLLBACK_FAILED") || k.StackReleased != theirsFailed ||
		strings.Contains(k.Reason, footprint.StackReason("theirs-failed")) {
		t.Errorf("a key pair a failed stack made: %s (%s), stack_released %q", k.Class, k.Reason, k.StackReleased)
	}
	// #1689 review: made by a stack in a region not scanned, it cannot be
	// judged here: out of every plan, and no gap, which would hold the
	// scope's plan on every run for being out of scope, not for a failed
	// listing.
	key := by["arn:aws:ec2:us-east-1:"+fpAcct+":key-pair/key-0123456789abcdef0"]
	if key.Deletable || !strings.Contains(key.Reason, "is in us-west-2, which this footprint does not scan") || key.StackReleased != "" {
		t.Errorf("a key pair made by a stack in an unscanned region: deletable %v (%s), stack_released %q", key.Deletable, key.Reason, key.StackReleased)
	}
	if len(gaps) != 0 {
		t.Errorf("gaps %+v: being out of scope is not a failed listing", gaps)
	}
}

// #1689 review: buckets are listed account-wide, so the footprint of one
// region lists a bucket in another, which a stack there made. It is out of
// every plan, with no gap, or every run's global plan (and `teardown --plan`)
// would be held for a region it was never asked about.
func TestFootprintOutOfScopeStackBucketIsKeptWithoutAGap(t *testing.T) {
	const westBucket = "spawn-staging-" + fpAcct + "-us-west-2"
	const westStack = "arn:aws:cloudformation:us-west-2:" + fpAcct + ":stack/spawn-west/7"
	base := fpAccount(t)
	c := NewClientFromConfig(sdkanswer.Config("us-east-1", func(service, op string, in any) (any, error) {
		if service+"."+op == "S3.GetBucketTagging" && aws.ToString(in.(*s3.GetBucketTaggingInput).Bucket) == westBucket {
			return &s3.GetBucketTaggingOutput{TagSet: []s3types.Tag{{Key: aws.String("spawn:managed"), Value: aws.String("true")},
				{Key: aws.String(libtags.ManagedBy), Value: aws.String("spawn")}, {Key: aws.String(cfnStackIDTag), Value: aws.String(westStack)}}}, nil
		}
		return base(service, op, in)
	}))
	in := fpInput()
	in.Global = append(in.Global, ControlPlaneResource{Service: "s3", Kind: "bucket", Name: westBucket, ARN: "arn:aws:s3:::" + westBucket, bucketRegion: "us-west-2"})
	rep, gaps := c.FootprintReportWithGaps(context.Background(), in)
	if len(gaps) != 0 {
		t.Errorf("gaps %+v for a bucket out of scope", gaps)
	}
	for _, r := range rep.Resources {
		if r.ARN == "arn:aws:s3:::"+westBucket && (r.Deletable || !strings.Contains(r.Reason, "us-west-2, which this footprint does not scan")) {
			t.Errorf("the us-west-2 bucket: deletable %v (%s); want it kept out of every plan", r.Deletable, r.Reason)
		}
	}
	// A bucket in an unscanned region is out of scope whatever region its
	// stack's ID names (here a scanned one, where the stack is gone).
	eastStackTag := "arn:aws:cloudformation:us-east-1:" + fpAcct + ":stack/spawn-gone/6"
	c2 := NewClientFromConfig(sdkanswer.Config("us-east-1", func(service, op string, in any) (any, error) {
		if service+"."+op == "S3.GetBucketTagging" && aws.ToString(in.(*s3.GetBucketTaggingInput).Bucket) == westBucket {
			return &s3.GetBucketTaggingOutput{TagSet: []s3types.Tag{{Key: aws.String(libtags.ManagedBy), Value: aws.String("spawn")},
				{Key: aws.String(cfnStackIDTag), Value: aws.String(eastStackTag)}}}, nil
		}
		return base(service, op, in)
	}))
	rep, gaps = c2.FootprintReportWithGaps(context.Background(), in)
	for _, r := range rep.Resources {
		if r.ARN == "arn:aws:s3:::"+westBucket && (r.Deletable || strings.Contains(r.Reason, "no longer exists")) {
			t.Errorf("a us-west-2 bucket, a us-east-1 stack's tag: deletable %v (%s); want it out of scope", r.Deletable, r.Reason)
		}
	}
	if len(gaps) != 0 {
		t.Errorf("gaps %+v", gaps)
	}
	// In scope, the same bucket's stack is judged: gone, so litter.
	in.Regions = []string{"us-east-1", "us-west-2"}
	rep, _ = c.FootprintReportWithGaps(context.Background(), in)
	for _, r := range rep.Resources {
		if r.ARN == "arn:aws:s3:::"+westBucket && !strings.Contains(r.Reason, "no longer exists") {
			t.Errorf("the us-west-2 bucket with us-west-2 scanned: %s (%s); want its stack judged", r.Class, r.Reason)
		}
	}
}

// #1741 review: nothing a live listed stack holds is released, whichever
// stack its tags name or the listing returns first. A resource a gone or a
// failed stack retained may since have been imported into another stack,
// which its tags do not name; and a role (no tags) a failed stack lists may
// be listed by a live one too. Each is kept with the live stack.
func TestFootprintNothingALiveStackHoldsIsReleased(t *testing.T) {
	const crossStack = "arn:aws:cloudformation:us-east-1:" + fpAcct + ":stack/spawn-reaper-crossaccount/2" // UPDATE_COMPLETE
	const failedStack = "arn:aws:cloudformation:us-east-1:" + fpAcct + ":stack/spawn-old/5"
	const goneStack = "arn:aws:cloudformation:us-east-1:" + fpAcct + ":stack/spawn-gone/6"
	const vol = "arn:aws:ec2:us-east-1:" + fpAcct + ":volume/vol-0123456789abcdef0"
	const sg = "arn:aws:ec2:us-east-1:" + fpAcct + ":security-group/sg-idle"
	const role = "arn:aws:iam::" + fpAcct + ":role/spawn-instance-idle"
	base := fpAccount(t)
	c := NewClientFromConfig(sdkanswer.Config("us-east-1", func(service, op string, in any) (any, error) {
		switch service + "." + op {
		case "CloudFormation.DescribeStacks":
			out, _ := base(service, op, in)
			d := *out.(*cloudformation.DescribeStacksOutput)
			// The failed stack first, so that a first match would be it.
			d.Stacks = append([]cfntypes.Stack{{StackName: aws.String("spawn-old"), StackId: aws.String(failedStack),
				StackStatus: cfntypes.StackStatusDeleteFailed}}, d.Stacks...)
			return &d, nil
		case "CloudFormation.ListStackResources":
			switch aws.ToString(in.(*cloudformation.ListStackResourcesInput).StackName) {
			case failedStack:
				return &cloudformation.ListStackResourcesOutput{StackResourceSummaries: []cfntypes.StackResourceSummary{
					{ResourceType: aws.String(fs.TypeRole), PhysicalResourceId: aws.String("spawn-instance-idle"), ResourceStatus: cfntypes.ResourceStatusDeleteFailed},
					{ResourceType: aws.String(fs.TypeSecurityGroup), PhysicalResourceId: aws.String("sg-idle"), ResourceStatus: cfntypes.ResourceStatusDeleteFailed},
				}}, nil
			case crossStack:
				return &cloudformation.ListStackResourcesOutput{StackResourceSummaries: []cfntypes.StackResourceSummary{
					{ResourceType: aws.String(fs.TypeRole), PhysicalResourceId: aws.String("spawn-instance-idle"), ResourceStatus: cfntypes.ResourceStatusCreateComplete},
					{ResourceType: aws.String(fs.TypeSecurityGroup), PhysicalResourceId: aws.String("sg-idle"), ResourceStatus: cfntypes.ResourceStatusImportComplete},
					{ResourceType: aws.String(fs.TypeVolume), PhysicalResourceId: aws.String("vol-0123456789abcdef0"), ResourceStatus: cfntypes.ResourceStatusImportComplete},
				}}, nil
			}
		}
		return base(service, op, in)
	}))
	in := fpInput()
	// The volume is tagged with a stack that no longer exists, the security
	// group with the failed one: each retained, then imported.
	in.Tagged[1].Tags = spawnT(cfnStackIDTag, goneStack)
	in.Tagged[3].Tags = spawnT(cfnStackIDTag, failedStack)
	rep, _ := c.FootprintReportWithGaps(context.Background(), in)
	by := map[string]footprint.Resource{}
	for _, r := range rep.Resources {
		by[r.ARN] = r
	}
	for _, arn := range []string{vol, sg, role} {
		r, ok := by[arn]
		if !ok {
			t.Fatalf("%s is not in the footprint", arn)
		}
		if r.Deletable || r.StackReleased != "" || r.Class != footprint.ClassPermanent || !strings.Contains(r.Reason, "spawn-reaper-crossaccount") {
			t.Errorf("%s, held by a live stack: class %s deletable %v (%s), stack_released %q; want it kept with spawn-reaper-crossaccount",
				arn, r.Class, r.Deletable, r.Reason, r.StackReleased)
		}
		if !slices.Contains(by[crossStack].DependsOn, arn) {
			t.Errorf("spawn-reaper-crossaccount depends on %v, want %s", by[crossStack].DependsOn, arn)
		}
		if slices.Contains(by[failedStack].DependsOn, arn) {
			t.Errorf("the failed stack depends on %s too", arn)
		}
	}
}

// #1741 review: the footprint lists this account's stacks only, so a
// stack-id tag naming a stack in another account names one it never read:
// not "no longer exists", not released, and out of every plan.
func TestFootprintAnotherAccountsStackIsNotGone(t *testing.T) {
	const theirs = "arn:aws:cloudformation:us-east-1:999999999999:stack/spawn-gone/6"
	const vol = "arn:aws:ec2:us-east-1:" + fpAcct + ":volume/vol-0123456789abcdef0"
	in := fpInput()
	in.Tagged[1].Tags = spawnT(cfnStackIDTag, theirs)
	rep, gaps := NewClientFromConfig(sdkanswer.Config("us-east-1", fpAccount(t))).FootprintReportWithGaps(context.Background(), in)
	found := false
	for _, r := range rep.Resources {
		if r.ARN != vol {
			continue
		}
		found = true
		if r.Deletable || r.StackReleased != "" || r.Class != footprint.ClassPermanent ||
			strings.Contains(r.Reason, "no longer exists") || !strings.Contains(r.Reason, "not in this account") {
			t.Errorf("a volume tagged with another account's stack: class %s deletable %v (%s), stack_released %q; want it kept",
				r.Class, r.Deletable, r.Reason, r.StackReleased)
		}
	}
	if !found {
		t.Fatalf("the volume is not in the footprint")
	}
	if len(gaps) != 0 {
		t.Errorf("gaps %+v: another account's stack is not a failed listing", gaps)
	}
	// With the footprint's own account unknown, no stack's tag is matched to
	// it, this account's included: kept, saying so.
	in = fpInput()
	in.Account = ""
	in.Tagged[1].Tags = spawnT(cfnStackIDTag, "arn:aws:cloudformation:us-east-1:"+fpAcct+":stack/spawn-gone/6")
	rep, _ = NewClientFromConfig(sdkanswer.Config("us-east-1", fpAccount(t))).FootprintReportWithGaps(context.Background(), in)
	for _, r := range rep.Resources {
		if r.ARN == vol && (r.Deletable || r.StackReleased != "" || !strings.Contains(r.Reason, "which the footprint could not read")) {
			t.Errorf("the volume, the footprint's account unknown: deletable %v (%s), stack_released %q", r.Deletable, r.Reason, r.StackReleased)
		}
	}
	// Nor does release release another account's stack, wherever it is
	// called from.
	b := &fpBuilder{account: fpAcct}
	r := footprint.Resource{ARN: vol}
	if b.release(&r, theirs); r.StackReleased != "" {
		t.Errorf("released from another account's stack: %q", r.StackReleased)
	}
	if b.release(&r, "arn:aws:cloudformation:us-east-1:"+fpAcct+":stack/spawn-gone/6"); r.StackReleased == "" {
		t.Error("not released from this account's stack")
	}
	r = footprint.Resource{ARN: vol}
	if (&fpBuilder{}).release(&r, theirs); r.StackReleased != "" {
		t.Error("released with the footprint's account unknown")
	}
}

// spawn#1689 review: with its region's stacks unlisted, a stack ID cannot be
// judged either way: not permanent, and the region's gap holds the plan.
func TestFootprintStackTagWithTheStacksUnlisted(t *testing.T) {
	in := fpInput()
	in.Tagged[1].Tags = spawnT(cfnStackIDTag, "arn:aws:cloudformation:us-east-1:"+fpAcct+":stack/spawn-maybe/8")
	rep, gaps := failing(t, call("CloudFormation", "DescribeStacks")).footprintReport(context.Background(), in)
	for _, r := range rep.Resources {
		if r.ARN == "arn:aws:ec2:us-east-1:"+fpAcct+":volume/vol-0123456789abcdef0" && (r.Class == footprint.ClassPermanent || strings.Contains(r.Reason, "no longer exists")) {
			t.Errorf("the volume, its stack unknown: %s (%s)", r.Class, r.Reason)
		}
		// A stack that could not be read releases nothing: the guard keeps
		// what its tags name for it (libs#100).
		if r.ARN == "arn:aws:ec2:us-east-1:"+fpAcct+":volume/vol-0123456789abcdef0" &&
			(r.Deletable || r.StackReleased != "" || !strings.Contains(r.Reason, footprint.StackReason("spawn-maybe"))) {
			t.Errorf("the volume, its stack unread: deletable %v (%s), stack_released %q", r.Deletable, r.Reason, r.StackReleased)
		}
	}
	if len(gaps) == 0 || gaps[0].Region != "us-east-1" {
		t.Errorf("gaps %+v, want the stacks listing's", gaps)
	}
}

// A stack mid-operation still holds what it made (libs#100's StackReleased),
// even what it has failed to delete so far: that is kept with the stack,
// which is active, not released as a failed stack's leftover.
func TestFootprintStackMidOperationKeepsWhatItFailedToDelete(t *testing.T) {
	const busyStack = "arn:aws:cloudformation:us-east-1:" + fpAcct + ":stack/spore-member-events/3" // UPDATE_IN_PROGRESS
	const sg = "arn:aws:ec2:us-east-1:" + fpAcct + ":security-group/sg-idle"
	base := fpAccount(t)
	c := NewClientFromConfig(sdkanswer.Config("us-east-1", func(service, op string, in any) (any, error) {
		if service+"."+op == "CloudFormation.ListStackResources" && aws.ToString(in.(*cloudformation.ListStackResourcesInput).StackName) == busyStack {
			return &cloudformation.ListStackResourcesOutput{StackResourceSummaries: []cfntypes.StackResourceSummary{
				{ResourceType: aws.String(fs.TypeSecurityGroup), PhysicalResourceId: aws.String("sg-idle"), ResourceStatus: cfntypes.ResourceStatusDeleteFailed},
			}}, nil
		}
		return base(service, op, in)
	}))
	rep, _ := c.FootprintReportWithGaps(context.Background(), fpInput())
	by := map[string]footprint.Resource{}
	for _, r := range rep.Resources {
		by[r.ARN] = r
	}
	if r := by[sg]; r.Deletable || r.StackReleased != "" || r.Class != footprint.ClassPermanent || !strings.Contains(r.Reason, "spore-member-events") {
		t.Errorf("what a stack mid-update failed to delete: class %s deletable %v (%s), stack_released %q; want it kept with the stack",
			r.Class, r.Deletable, r.Reason, r.StackReleased)
	}
	if !slices.Contains(by[busyStack].DependsOn, sg) {
		t.Errorf("the stack depends on %v, want %s", by[busyStack].DependsOn, sg)
	}
}

// spawn#1720: a policy attached only to roles the footprint lists with it is
// not in use of its own (residue, deletable: footprint.Execute deletes it
// after them, and skips it if one is kept); one held by anything else, or
// the boundary of anything, is active, so never deletable. Classing every
// attached policy active, as before, kept spawn's spored policies through
// every idle teardown once active was kept.
func TestFootprintClassesAPolicyByWhatHoldsIt(t *testing.T) {
	pol := func(name string) string { return "arn:aws:iam::" + fpAcct + ":policy/spore-host/" + name }
	base := fpAccount(t)
	c := NewClientFromConfig(sdkanswer.Config("us-east-1", func(service, op string, in any) (any, error) {
		switch service + "." + op {
		case "IAM.ListPolicies":
			return &iam.ListPoliciesOutput{Policies: []iamtypes.Policy{
				{Arn: aws.String(pol("spored-policy-v3")), PolicyName: aws.String("spored-policy-v3"), AttachmentCount: aws.Int32(1)},
				{Arn: aws.String(pol("spored-policy-v4")), PolicyName: aws.String("spored-policy-v4"), AttachmentCount: aws.Int32(2)},
				{Arn: aws.String(pol("spored-policy-v5")), PolicyName: aws.String("spored-policy-v5"), AttachmentCount: aws.Int32(2)},
				{Arn: aws.String(pol("spored-policy-v6")), PolicyName: aws.String("spored-policy-v6"), PermissionsBoundaryUsageCount: aws.Int32(1)},
			}}, nil
		case "IAM.ListAttachedRolePolicies":
			var ap []iamtypes.AttachedPolicy
			switch aws.ToString(in.(*iam.ListAttachedRolePoliciesInput).RoleName) {
			case "spawn-instance-idle":
				for _, n := range []string{"spored-policy-v3", "spored-policy-v4", "spored-policy-v5"} {
					ap = append(ap, iamtypes.AttachedPolicy{PolicyArn: aws.String(pol(n))})
				}
			case "calque-worker":
				ap = []iamtypes.AttachedPolicy{{PolicyArn: aws.String(pol("spored-policy-v4"))}}
			}
			return &iam.ListAttachedRolePoliciesOutput{AttachedPolicies: ap}, nil
		}
		return base(service, op, in)
	}))
	rep, gaps := c.FootprintReportWithGaps(context.Background(), fpInput())
	if len(gaps) != 0 {
		t.Fatalf("gaps %+v", gaps)
	}
	by := map[string]footprint.Resource{}
	for _, r := range rep.Resources {
		by[r.Type+" "+r.Name] = r
	}
	// Only on spawn-instance-idle; and on it and on calque's role, which
	// teardown keeps, and footprint.Execute then skips the policy.
	wantRes(t, by, fs.TypeManagedPolicy+" spored-policy-v3", footprint.OwnershipTagged, footprint.ClassResidue, true)
	wantRes(t, by, fs.TypeManagedPolicy+" spored-policy-v4", footprint.OwnershipTagged, footprint.ClassResidue, true)
	// On one listed role, and one role (or user, or group) not listed.
	r := wantRes(t, by, fs.TypeManagedPolicy+" spored-policy-v5", footprint.OwnershipTagged, footprint.ClassActive, false)
	if !strings.Contains(r.Reason, "attached to 1 user(s), group(s) or role(s) this footprint does not list") {
		t.Errorf("spored-policy-v5: %s", r.Reason)
	}
	// A boundary, whatever lists it.
	wantRes(t, by, fs.TypeManagedPolicy+" spored-policy-v6", footprint.OwnershipTagged, footprint.ClassActive, false)

	// Planned alone, as the reaper plans the global scope: the policy on
	// calque's role is skipped behind it; the one only spawn's idle role
	// holds goes after it.
	var global []footprint.Resource
	for _, r := range rep.Resources {
		if r.Region == fs.RegionGlobal {
			global = append(global, r)
		}
	}
	plan, err := footprint.NewPlan(fs.Tool, fs.Patterns, global)
	if err != nil {
		t.Fatal(err)
	}
	res, err := footprint.Execute(context.Background(), plan, footprint.ModeReport, passDeleter{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]footprint.Outcome{}
	for _, a := range res.Actions {
		got[a.Name] = a.Outcome
	}
	if got["spored-policy-v3"] != footprint.OutcomeWouldDelete || got["spored-policy-v4"] != footprint.OutcomeSkipped {
		t.Errorf("spored-policy-v3 %s, spored-policy-v4 %s: want would-delete, and skipped behind calque's role", got["spored-policy-v3"], got["spored-policy-v4"])
	}
}

// spawn#1811: the self-hosted reaper's artifact bucket under `spawn reaper
// deploy`'s default name holds only the reaper's code, so the footprint
// classes it residue (adoptable), not user data; one named with --bucket
// keeps the user-data class of any other bucket. Neither is deletable: no
// pattern names either.
func TestFootprintReportReaperArtifactBucketByItsDefaultName(t *testing.T) {
	def := fs.ReaperArtifactBucketName(fpAcct, "us-east-1")
	in := fpInput()
	in.Global = append(in.Global,
		ControlPlaneResource{Service: "s3", Kind: "bucket", Name: def, ARN: "arn:aws:s3:::" + def, bucketRegion: "us-east-1"},
		ControlPlaneResource{Service: "s3", Kind: "bucket", Name: "spawn-my-reaper-code", ARN: "arn:aws:s3:::spawn-my-reaper-code", bucketRegion: "us-east-1"},
	)
	rep := NewClientFromConfig(sdkanswer.Config("us-east-1", fpAccount(t))).FootprintReport(context.Background(), in)
	by := map[string]footprint.Resource{}
	for _, r := range rep.Resources {
		by[r.Type+" "+r.Name] = r
	}
	r := wantRes(t, by, fs.TypeBucket+" "+def, footprint.OwnershipTagged, footprint.ClassResidue, false)
	if !strings.Contains(r.Reason, "reaper's artifact bucket") {
		t.Errorf("the default bucket's reason %q", r.Reason)
	}
	wantRes(t, by, fs.TypeBucket+" spawn-my-reaper-code", footprint.OwnershipTagged, footprint.ClassUserData, false)
}
