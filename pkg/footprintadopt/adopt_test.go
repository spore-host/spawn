package footprintadopt

import (
	"context"
	"errors"
	"maps"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	awsmiddleware "github.com/aws/aws-sdk-go-v2/aws/middleware"
	cwlogs "github.com/aws/aws-sdk-go-v2/service/cloudwatchlogs"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	ec2types "github.com/aws/aws-sdk-go-v2/service/ec2/types"
	"github.com/aws/aws-sdk-go-v2/service/eventbridge"
	ebtypes "github.com/aws/aws-sdk-go-v2/service/eventbridge/types"
	"github.com/aws/aws-sdk-go-v2/service/fsx"
	fsxtypes "github.com/aws/aws-sdk-go-v2/service/fsx/types"
	"github.com/aws/aws-sdk-go-v2/service/iam"
	iamtypes "github.com/aws/aws-sdk-go-v2/service/iam/types"
	"github.com/aws/aws-sdk-go-v2/service/lambda"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/sns"
	"github.com/aws/aws-sdk-go-v2/service/sqs"
	"github.com/spore-host/libs/footprint"
	"github.com/spore-host/libs/tags"
	"github.com/spore-host/libs/tags/dynamodbtags"
	"github.com/spore-host/libs/tags/ec2tags"
	"github.com/spore-host/libs/tags/iamtags"
	"github.com/spore-host/libs/tags/s3tags"
	"github.com/spore-host/libs/tags/snstags"

	"github.com/spore-host/spawn/internal/sdkanswer"
	fs "github.com/spore-host/spawn/pkg/footprintspawn"
	"github.com/spore-host/spawn/pkg/sporetags"
)

const acct = "123456789012"

var (
	ctx     = context.Background()
	now     = time.Date(2026, 12, 29, 12, 0, 0, 0, time.UTC)
	made    = time.Date(2025, 3, 1, 8, 30, 15, 0, time.UTC)
	nowTag  = "2026-12-29T12:00:00Z"
	madeTag = "2025-03-01T08:30:15Z"
)

// legacy is the tag set of a resource spawn made before it wrote the
// spore-host:* tags: only its old spawn:managed tag.
func legacy(kv ...string) map[string]string {
	m := map[string]string{"spawn:managed": "true"}
	for i := 0; i+1 < len(kv); i += 2 {
		m[kv[i]] = kv[i+1]
	}
	return m
}

// world is a scripted account answering adopt's reads and writes
// (internal/sdkanswer), keyed by what each call names: an EC2 id, an IAM
// name, a bucket, a queue name, an ARN.
type world struct {
	mu      sync.Mutex
	live    map[string]map[string]string
	created map[string]time.Time
	gone    map[string]bool
	errOn   map[string]error // by "Service.Op"
	calls   []string
	// writes are the tags each write call sent, by "Service.Op key".
	writes map[string]map[string]string
}

func newWorld() *world {
	return &world{live: map[string]map[string]string{}, created: map[string]time.Time{}, gone: map[string]bool{},
		errOn: map[string]error{}, writes: map[string]map[string]string{}}
}

func (w *world) set(key string, t map[string]string) { w.live[key] = maps.Clone(t) }

func (w *world) taggers() ByType { return New(sdkanswer.Config("us-east-1", w.answer), acct) }

func (w *world) wrote() []string {
	w.mu.Lock()
	defer w.mu.Unlock()
	var out []string
	for k := range w.writes {
		out = append(out, k)
	}
	return out
}

func (w *world) answer(service, op string, in any) (any, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	call := service + "." + op
	w.calls = append(w.calls, call)
	if err := w.errOn[call]; err != nil {
		return nil, err
	}
	notFound := func(key, code string) error {
		if w.gone[key] {
			return sdkanswer.Err(code)
		}
		if _, ok := w.live[key]; !ok {
			return sdkanswer.Err(code)
		}
		return nil
	}
	record := func(key string, t map[string]string) {
		w.writes[call+" "+key] = t
		cur := w.live[key]
		if cur == nil {
			cur = map[string]string{}
		}
		for k, v := range t {
			cur[k] = v
		}
		w.live[key] = cur
	}
	created := func(key string) *time.Time {
		if t, ok := w.created[key]; ok {
			return aws.Time(t)
		}
		return nil
	}
	switch call {
	case "EC2.DescribeVolumes":
		k := in.(*ec2.DescribeVolumesInput).VolumeIds[0]
		if err := notFound(k, "InvalidVolume.NotFound"); err != nil {
			return nil, err
		}
		return &ec2.DescribeVolumesOutput{Volumes: []ec2types.Volume{{VolumeId: aws.String(k), Tags: ec2tags.FromMap(w.live[k]), CreateTime: created(k)}}}, nil
	case "EC2.DescribeSecurityGroups":
		k := in.(*ec2.DescribeSecurityGroupsInput).GroupIds[0]
		if err := notFound(k, "InvalidGroup.NotFound"); err != nil {
			return nil, err
		}
		return &ec2.DescribeSecurityGroupsOutput{SecurityGroups: []ec2types.SecurityGroup{{GroupId: aws.String(k), Tags: ec2tags.FromMap(w.live[k])}}}, nil
	case "EC2.DescribeKeyPairs":
		k := in.(*ec2.DescribeKeyPairsInput).KeyPairIds[0]
		if err := notFound(k, "InvalidKeyPair.NotFound"); err != nil {
			return nil, err
		}
		return &ec2.DescribeKeyPairsOutput{KeyPairs: []ec2types.KeyPairInfo{{KeyPairId: aws.String(k), Tags: ec2tags.FromMap(w.live[k]), CreateTime: created(k)}}}, nil
	case "EC2.DescribePlacementGroups":
		name := in.(*ec2.DescribePlacementGroupsInput).GroupNames[0]
		k := "pg-" + name
		if err := notFound(k, "InvalidPlacementGroup.Unknown"); err != nil {
			return nil, err
		}
		return &ec2.DescribePlacementGroupsOutput{PlacementGroups: []ec2types.PlacementGroup{{GroupId: aws.String(k), GroupName: aws.String(name),
			Tags: ec2tags.FromMap(w.live[k])}}}, nil
	case "EC2.DescribeAddresses":
		k := in.(*ec2.DescribeAddressesInput).AllocationIds[0]
		if err := notFound(k, "InvalidAllocationID.NotFound"); err != nil {
			return nil, err
		}
		return &ec2.DescribeAddressesOutput{Addresses: []ec2types.Address{{AllocationId: aws.String(k), Tags: ec2tags.FromMap(w.live[k])}}}, nil
	case "EC2.DescribeSpotInstanceRequests":
		k := in.(*ec2.DescribeSpotInstanceRequestsInput).SpotInstanceRequestIds[0]
		if err := notFound(k, "InvalidSpotInstanceRequestID.NotFound"); err != nil {
			return nil, err
		}
		return &ec2.DescribeSpotInstanceRequestsOutput{SpotInstanceRequests: []ec2types.SpotInstanceRequest{{SpotInstanceRequestId: aws.String(k),
			Tags: ec2tags.FromMap(w.live[k]), CreateTime: created(k)}}}, nil
	case "EC2.CreateTags":
		i := in.(*ec2.CreateTagsInput)
		record(i.Resources[0], ec2tags.ToMap(i.Tags))
	case "IAM.GetRole":
		k := aws.ToString(in.(*iam.GetRoleInput).RoleName)
		if err := notFound(k, "NoSuchEntity"); err != nil {
			return nil, err
		}
		return &iam.GetRoleOutput{Role: &iamtypes.Role{RoleName: aws.String(k), Tags: iamtags.FromMap(w.live[k]), CreateDate: created(k)}}, nil
	case "IAM.TagRole":
		i := in.(*iam.TagRoleInput)
		record(aws.ToString(i.RoleName), iamtags.ToMap(i.Tags))
	case "IAM.GetInstanceProfile":
		k := aws.ToString(in.(*iam.GetInstanceProfileInput).InstanceProfileName)
		if err := notFound(k, "NoSuchEntity"); err != nil {
			return nil, err
		}
		return &iam.GetInstanceProfileOutput{InstanceProfile: &iamtypes.InstanceProfile{InstanceProfileName: aws.String(k),
			Tags: iamtags.FromMap(w.live[k]), CreateDate: created(k)}}, nil
	case "IAM.TagInstanceProfile":
		i := in.(*iam.TagInstanceProfileInput)
		record(aws.ToString(i.InstanceProfileName), iamtags.ToMap(i.Tags))
	case "IAM.GetPolicy":
		k := aws.ToString(in.(*iam.GetPolicyInput).PolicyArn)
		if err := notFound(k, "NoSuchEntity"); err != nil {
			return nil, err
		}
		return &iam.GetPolicyOutput{Policy: &iamtypes.Policy{Arn: aws.String(k), Tags: iamtags.FromMap(w.live[k]), CreateDate: created(k)}}, nil
	case "IAM.TagPolicy":
		i := in.(*iam.TagPolicyInput)
		record(aws.ToString(i.PolicyArn), iamtags.ToMap(i.Tags))
	case "S3.GetBucketTagging":
		i := in.(*s3.GetBucketTaggingInput)
		k := aws.ToString(i.Bucket)
		if aws.ToString(i.ExpectedBucketOwner) != acct {
			return nil, sdkanswer.Err("AccessDenied")
		}
		if err := notFound(k, "NoSuchBucket"); err != nil {
			return nil, err
		}
		if len(w.live[k]) == 0 {
			return nil, sdkanswer.Err("NoSuchTagSet")
		}
		return &s3.GetBucketTaggingOutput{TagSet: s3tags.FromMap(w.live[k])}, nil
	case "S3.PutBucketTagging":
		i := in.(*s3.PutBucketTaggingInput)
		k := aws.ToString(i.Bucket)
		if aws.ToString(i.ExpectedBucketOwner) != acct {
			return nil, sdkanswer.Err("AccessDenied")
		}
		// PutBucketTagging replaces the whole set.
		w.writes[call+" "+k] = s3tags.ToMap(i.Tagging.TagSet)
		w.live[k] = s3tags.ToMap(i.Tagging.TagSet)
	case "SQS.GetQueueUrl":
		k := aws.ToString(in.(*sqs.GetQueueUrlInput).QueueName)
		if err := notFound(k, "AWS.SimpleQueueService.NonExistentQueue"); err != nil {
			return nil, err
		}
		return &sqs.GetQueueUrlOutput{QueueUrl: aws.String("https://sqs.us-east-1.amazonaws.com/" + acct + "/" + k)}, nil
	case "SQS.ListQueueTags":
		u := aws.ToString(in.(*sqs.ListQueueTagsInput).QueueUrl)
		return &sqs.ListQueueTagsOutput{Tags: maps.Clone(w.live[u[strings.LastIndex(u, "/")+1:]])}, nil
	case "SQS.TagQueue":
		i := in.(*sqs.TagQueueInput)
		u := aws.ToString(i.QueueUrl)
		record(u[strings.LastIndex(u, "/")+1:], i.Tags)
	case "SNS.ListTagsForResource":
		k := aws.ToString(in.(*sns.ListTagsForResourceInput).ResourceArn)
		if err := notFound(k, "NotFound"); err != nil {
			return nil, err
		}
		return &sns.ListTagsForResourceOutput{Tags: snstags.FromMap(w.live[k])}, nil
	case "SNS.TagResource":
		i := in.(*sns.TagResourceInput)
		record(aws.ToString(i.ResourceArn), snstags.ToMap(i.Tags))
	case "Lambda.ListTags":
		k := aws.ToString(in.(*lambda.ListTagsInput).Resource)
		if err := notFound(k, "ResourceNotFoundException"); err != nil {
			return nil, err
		}
		return &lambda.ListTagsOutput{Tags: maps.Clone(w.live[k])}, nil
	case "Lambda.TagResource":
		i := in.(*lambda.TagResourceInput)
		record(aws.ToString(i.Resource), i.Tags)
	case "CloudWatch Logs.ListTagsForResource":
		k := aws.ToString(in.(*cwlogs.ListTagsForResourceInput).ResourceArn)
		if err := notFound(k, "ResourceNotFoundException"); err != nil {
			return nil, err
		}
		return &cwlogs.ListTagsForResourceOutput{Tags: maps.Clone(w.live[k])}, nil
	case "CloudWatch Logs.TagResource":
		i := in.(*cwlogs.TagResourceInput)
		record(aws.ToString(i.ResourceArn), i.Tags)
	case "DynamoDB.ListTagsOfResource":
		k := aws.ToString(in.(*dynamodb.ListTagsOfResourceInput).ResourceArn)
		if err := notFound(k, "ResourceNotFoundException"); err != nil {
			return nil, err
		}
		return &dynamodb.ListTagsOfResourceOutput{Tags: dynamodbtags.FromMap(w.live[k])}, nil
	case "DynamoDB.TagResource":
		i := in.(*dynamodb.TagResourceInput)
		record(aws.ToString(i.ResourceArn), dynamodbtags.ToMap(i.Tags))
	case "EventBridge.ListTagsForResource":
		k := aws.ToString(in.(*eventbridge.ListTagsForResourceInput).ResourceARN)
		if err := notFound(k, "ResourceNotFoundException"); err != nil {
			return nil, err
		}
		var ts []ebtypes.Tag
		for kk, v := range w.live[k] {
			ts = append(ts, ebtypes.Tag{Key: aws.String(kk), Value: aws.String(v)})
		}
		return &eventbridge.ListTagsForResourceOutput{Tags: ts}, nil
	case "EventBridge.TagResource":
		i := in.(*eventbridge.TagResourceInput)
		t := map[string]string{}
		for _, tg := range i.Tags {
			t[aws.ToString(tg.Key)] = aws.ToString(tg.Value)
		}
		record(aws.ToString(i.ResourceARN), t)
	case "FSx.DescribeFileSystems":
		k := in.(*fsx.DescribeFileSystemsInput).FileSystemIds[0]
		if err := notFound(k, "FileSystemNotFound"); err != nil {
			return nil, err
		}
		var ts []fsxtypes.Tag
		for kk, v := range w.live[k] {
			ts = append(ts, fsxtypes.Tag{Key: aws.String(kk), Value: aws.String(v)})
		}
		return &fsx.DescribeFileSystemsOutput{FileSystems: []fsxtypes.FileSystem{{FileSystemId: aws.String(k), Tags: ts, CreationTime: created(k)}}}, nil
	case "FSx.TagResource":
		i := in.(*fsx.TagResourceInput)
		t := map[string]string{}
		for _, tg := range i.Tags {
			t[aws.ToString(tg.Key)] = aws.ToString(tg.Value)
		}
		record(idOf(aws.ToString(i.ResourceARN)), t)
	default:
		return nil, sdkanswer.Err("UnexpectedCall " + call)
	}
	return nil, nil
}

// row is a footprint row as `spawn footprint` would list it, finished by
// footprintspawn's own rules from its tags and facts.
func row(typ, region, name, arn string, t map[string]string, f fs.Facts) footprint.Resource {
	r := footprint.Resource{ARN: arn, Type: typ, Region: region, Name: name, Tags: maps.Clone(t)}
	if r.Tags == nil {
		r.Tags = map[string]string{}
	}
	f.Account = acct
	fs.Finish(&r, f)
	return r
}

// run is Run as `spawn footprint --adopt` runs it once each row is
// reviewed: with Apply and no Only, Only names every row by its ARN. A
// refusal fails t.
func run(t *testing.T, rep *footprint.Report, tg ByType, opts Options) []Action {
	t.Helper()
	if opts.Apply && opts.Only == nil {
		for _, r := range rep.Resources {
			opts.Only = append(opts.Only, r.ARN)
		}
	}
	res, err := Run(ctx, rep, tg, opts)
	notCandidates := res.NotCandidates
	if err != nil {
		t.Fatalf("Run refused: %v (%+v)", err, notCandidates)
	}
	if len(res.NotCandidates) > 0 {
		t.Fatalf("--only values that name no candidate: %+v", res.NotCandidates)
	}
	return res.Actions
}

func report(rs ...footprint.Resource) *footprint.Report {
	rep := footprint.NewReport(fs.Tool, acct, now)
	rep.Resources = rs
	return rep
}

// want is the full tag set adopt writes on a resource with none of them: the
// five keys the issue lists, and nothing else.
func want(scope, created string) map[string]string {
	return map[string]string{
		tags.ManagedBy:       "spawn",
		tags.Scope:           scope,
		tags.Schema:          "1",
		tags.Created:         created,
		sporetags.AdoptedKey: nowTag,
	}
}

func roleRow(name string, t map[string]string, f fs.Facts) footprint.Resource {
	return row(fs.TypeRole, fs.RegionGlobal, name, "arn:aws:iam::"+acct+":role/"+name, t, f)
}

// A legacy-name residue row is tagged with exactly the listed tags (spawn#1811):
// managed-by=spawn, scope, schema=1, created (the role's creation time, from
// its re-read) and adopted (now). No spore-host:role, and no spawn:managed
// added (it carries its own already, untouched).
func TestAResidueCandidateIsTaggedWithExactlyTheListedTags(t *testing.T) {
	w := newWorld()
	w.set("spored-instance-role", legacy())
	w.created["spored-instance-role"] = made
	r := roleRow("spored-instance-role", legacy(), fs.Facts{Residue: "spawn's shared spored role"})
	if r.Ownership != footprint.OwnershipLegacyName || r.Class != footprint.ClassResidue {
		t.Fatalf("fixture: %s %s, want legacy-name residue", r.Ownership, r.Class)
	}
	acts := run(t, report(r), w.taggers(), Options{Apply: true, Now: now})
	if len(acts) != 1 || acts[0].Outcome != OutcomeAdopted {
		t.Fatalf("actions %+v, want one adopted", acts)
	}
	got := w.writes["IAM.TagRole spored-instance-role"]
	if !maps.Equal(got, want(sporetags.ScopeGlobal, madeTag)) {
		t.Errorf("TagRole wrote %v, want exactly %v", got, want(sporetags.ScopeGlobal, madeTag))
	}
	if !maps.Equal(acts[0].Tags, got) {
		t.Errorf("the action reports %v, the write sent %v", acts[0].Tags, got)
	}
	if !strings.Contains(acts[0].Reason, "legacy-name residue") || !strings.Contains(acts[0].Reason, "spawn's shared spored role") {
		t.Errorf("why %q does not name its ownership, class and the footprint's reason", acts[0].Reason)
	}
	if live := w.live["spored-instance-role"]; live["spawn:managed"] != "true" || live[tags.Role] != "" {
		t.Errorf("the role after adoption: %v", live)
	}
	// The footprint reads it as spawn's now.
	if o := fs.OwnershipOf("spored-instance-role", w.live["spored-instance-role"]); o != footprint.OwnershipTagged {
		t.Errorf("ownership after adoption %s, want tagged", o)
	}

	// A row only its name matched, with no tags at all: still exactly the
	// five, and no spawn:managed with them.
	w = newWorld()
	w.set("SpawnSweepCrossAccountRole", map[string]string{})
	w.created["SpawnSweepCrossAccountRole"] = made
	acts = run(t, report(roleRow("SpawnSweepCrossAccountRole", nil, fs.Facts{})), w.taggers(), Options{Apply: true, Now: now})
	if acts[0].Outcome != OutcomeAdopted {
		t.Fatalf("a name-only row: %s (%s %v)", acts[0].Outcome, acts[0].Reason, acts[0].Err)
	}
	if got := w.writes["IAM.TagRole SpawnSweepCrossAccountRole"]; !maps.Equal(got, want(sporetags.ScopeGlobal, madeTag)) {
		t.Errorf("a name-only row: TagRole wrote %v, want exactly %v", got, want(sporetags.ScopeGlobal, madeTag))
	}
}

// created comes from the re-read, else the listing, else the adoption time;
// a spore-host:* key the resource has keeps its value (never overwritten),
// and is not sent again.
func TestCreatedAndExistingKeys(t *testing.T) {
	w := newWorld()
	// No creation time on the re-read (a Lambda), none in the listing: now.
	fn := "arn:aws:lambda:us-east-1:" + acct + ":function:spawn-old"
	w.set(fn, legacy())
	// A log group: none on the re-read, the listing's.
	lg := "arn:aws:logs:us-east-1:" + acct + ":log-group:/aws/lambda/spawn-old"
	w.set(lg, legacy())
	// A role that carries spore-host:created and owner already.
	w.set("spawn-instance-old", legacy(tags.Created, "2024-01-01T00:00:00Z", tags.Owner, "AIDAEXAMPLE"))
	w.created["spawn-instance-old"] = made
	res := fs.Facts{Residue: "spore.host control-plane machinery"}
	acts := run(t, report(
		row(fs.TypeFunction, "us-east-1", "spawn-old", fn, legacy(), res),
		row(fs.TypeLogGroup, "us-east-1", "/aws/lambda/spawn-old", lg, legacy(), res),
		roleRow("spawn-instance-old", legacy(tags.Created, "2024-01-01T00:00:00Z", tags.Owner, "AIDAEXAMPLE"), fs.Facts{}),
	), w.taggers(), Options{Apply: true, Now: now, Created: map[string]time.Time{lg: made}})
	for _, a := range acts {
		if a.Outcome != OutcomeAdopted {
			t.Fatalf("%s: %s (%s %v)", a.Resource.Name, a.Outcome, a.Reason, a.Err)
		}
	}
	if got := w.writes["Lambda.TagResource "+fn]; !maps.Equal(got, want("us-east-1", nowTag)) {
		t.Errorf("function: wrote %v, want %v", got, want("us-east-1", nowTag))
	}
	if got := w.writes["CloudWatch Logs.TagResource "+lg]; !maps.Equal(got, want("us-east-1", madeTag)) {
		t.Errorf("log group: wrote %v, want %v", got, want("us-east-1", madeTag))
	}
	wantRole := want(sporetags.ScopeGlobal, madeTag)
	delete(wantRole, tags.Created)
	if got := w.writes["IAM.TagRole spawn-instance-old"]; !maps.Equal(got, wantRole) {
		t.Errorf("role with created: wrote %v, want %v (its spore-host:created kept)", got, wantRole)
	}
	if live := w.live["spawn-instance-old"]; live[tags.Created] != "2024-01-01T00:00:00Z" || live[tags.Owner] != "AIDAEXAMPLE" {
		t.Errorf("an existing spore-host:* value was overwritten: %v", live)
	}
}

// adoptable is one row of every type New tags, the key its fake answers to,
// and the write call that tags it.
type adoptable struct {
	row   footprint.Resource
	key   string
	write string
	scope string
}

func everyType() []adoptable {
	reg := "us-east-1"
	litter := fs.Facts{}
	res := fs.Facts{Residue: "spore.host control-plane machinery"}
	return []adoptable{
		{row(fs.TypeVolume, reg, "vol-0123456789abcdef0", "arn:aws:ec2:us-east-1:"+acct+":volume/vol-0123456789abcdef0", legacy(), litter),
			"vol-0123456789abcdef0", "EC2.CreateTags", reg},
		{row(fs.TypeSecurityGroup, reg, "spawn-mpi-x", "arn:aws:ec2:us-east-1:"+acct+":security-group/sg-0abc", legacy(), litter),
			"sg-0abc", "EC2.CreateTags", reg},
		{row(fs.TypeKeyPair, reg, "spawn-session-1", "arn:aws:ec2:us-east-1:"+acct+":key-pair/key-0abc", legacy(), litter),
			"key-0abc", "EC2.CreateTags", reg},
		{row(fs.TypePlacementGroup, reg, "spawn-pg-1", "arn:aws:ec2:us-east-1::placement-group/spawn-pg-1", legacy(), litter),
			"pg-spawn-pg-1", "EC2.CreateTags", reg},
		{row(fs.TypeEIP, reg, "eipalloc-0abc", "arn:aws:ec2:us-east-1:"+acct+":elastic-ip/eipalloc-0abc", legacy(), litter),
			"eipalloc-0abc", "EC2.CreateTags", reg},
		{row(fs.TypeSpotRequest, reg, "sir-0abc", "arn:aws:ec2:us-east-1:"+acct+":spot-instances-request/sir-0abc", legacy(), litter),
			"sir-0abc", "EC2.CreateTags", reg},
		{roleRow("SpawnSweepCrossAccountRole", legacy(), litter), "SpawnSweepCrossAccountRole", "IAM.TagRole", sporetags.ScopeGlobal},
		{row(fs.TypeInstanceProfile, fs.RegionGlobal, "spored-instance-role", "arn:aws:iam::"+acct+":instance-profile/spored-instance-role", legacy(), litter),
			"spored-instance-role", "IAM.TagInstanceProfile", sporetags.ScopeGlobal},
		{row(fs.TypeManagedPolicy, fs.RegionGlobal, "spored-policy-v2", "arn:aws:iam::"+acct+":policy/spore-host/spored-policy-v2", legacy(), litter),
			"arn:aws:iam::" + acct + ":policy/spore-host/spored-policy-v2", "IAM.TagPolicy", sporetags.ScopeGlobal},
		{row(fs.TypeBucket, "us-west-2", "spawn-reaper-artifacts-"+acct+"-us-west-2", "arn:aws:s3:::spawn-reaper-artifacts-"+acct+"-us-west-2", legacy(),
			fs.Facts{UserData: "may hold the user's data"}), "spawn-reaper-artifacts-" + acct + "-us-west-2", "S3.PutBucketTagging", "us-west-2"},
		{row(fs.TypeQueue, reg, "spawn-pool-run1", "arn:aws:sqs:us-east-1:"+acct+":spawn-pool-run1", legacy(), litter),
			"spawn-pool-run1", "SQS.TagQueue", reg},
		{row(fs.TypeTopic, reg, "spawn-pipeline-abc", "arn:aws:sns:us-east-1:"+acct+":spawn-pipeline-abc", legacy(), litter),
			"arn:aws:sns:us-east-1:" + acct + ":spawn-pipeline-abc", "SNS.TagResource", reg},
		{row(fs.TypeFunction, reg, "spawn-ttl-reaper-selfscan", "arn:aws:lambda:us-east-1:"+acct+":function:spawn-ttl-reaper-selfscan", legacy(), res),
			"arn:aws:lambda:us-east-1:" + acct + ":function:spawn-ttl-reaper-selfscan", "Lambda.TagResource", reg},
		{row(fs.TypeLogGroup, reg, "/aws/lambda/spawn-ttl-reaper-selfscan", "arn:aws:logs:us-east-1:"+acct+":log-group:/aws/lambda/spawn-ttl-reaper-selfscan", legacy(), res),
			"arn:aws:logs:us-east-1:" + acct + ":log-group:/aws/lambda/spawn-ttl-reaper-selfscan", "CloudWatch Logs.TagResource", reg},
		{row(fs.TypeTable, reg, "spawn-old-table", "arn:aws:dynamodb:us-east-1:"+acct+":table/spawn-old-table", legacy(), res),
			"arn:aws:dynamodb:us-east-1:" + acct + ":table/spawn-old-table", "DynamoDB.TagResource", reg},
		{row(fs.TypeEventBus, reg, "spawn-events", "arn:aws:events:us-east-1:"+acct+":event-bus/spawn-events", legacy(), res),
			"arn:aws:events:us-east-1:" + acct + ":event-bus/spawn-events", "EventBridge.TagResource", reg},
		{row(fs.TypeRule, reg, "spawn-ttl-reaper-selfscan-schedule", "arn:aws:events:us-east-1:"+acct+":rule/spawn-ttl-reaper-selfscan-schedule", legacy(), res),
			"arn:aws:events:us-east-1:" + acct + ":rule/spawn-ttl-reaper-selfscan-schedule", "EventBridge.TagResource", reg},
		{row(fs.TypeFileSystem, reg, "fs-0abc", "arn:aws:fsx:us-east-1:"+acct+":file-system/fs-0abc", legacy(), litter),
			"fs-0abc", "FSx.TagResource", reg},
	}
}

// Every type New tags re-reads and writes with its own call, and writes
// exactly the listed tags, scoped to its region (global for IAM).
func TestEveryTaggerWritesTheTagsWithItsOwnCall(t *testing.T) {
	rows := everyType()
	if len(rows) != len(New(aws.Config{}, acct)) {
		t.Fatalf("%d fixtures for %d taggers: add the new type here", len(rows), len(New(aws.Config{}, acct)))
	}
	for _, c := range rows {
		t.Run(c.row.Type, func(t *testing.T) {
			if _, ok := New(aws.Config{}, acct)[c.row.Type]; !ok {
				t.Fatalf("no tagger for %s", c.row.Type)
			}
			if ok, why := Candidate(c.row); !ok {
				t.Fatalf("fixture %s is no candidate: %s", c.row.Name, why)
			}
			w := newWorld()
			w.set(c.key, legacy())
			acts := run(t, report(c.row), w.taggers(), Options{Apply: true, Now: now})
			if acts[0].Outcome != OutcomeAdopted {
				t.Fatalf("%s: %s (%s %v)", c.row.Name, acts[0].Outcome, acts[0].Reason, acts[0].Err)
			}
			wantTags := want(c.scope, nowTag)
			if c.write == "S3.PutBucketTagging" {
				// The whole set: the bucket's own tag and the new ones.
				wantTags["spawn:managed"] = "true"
			}
			if got := w.writes[c.write+" "+c.key]; !maps.Equal(got, wantTags) {
				t.Errorf("%s wrote %v, want %v (all writes: %v)", c.write, got, wantTags, w.wrote())
			}
			if n := len(w.writes); n != 1 {
				t.Errorf("%d write calls, want 1: %v", n, w.wrote())
			}
		})
	}
}

// A dry run re-reads every candidate and writes nothing: no tag call is
// made, and each row reports the tags --yes would write.
func TestADryRunWritesNothing(t *testing.T) {
	w := newWorld()
	var rows []footprint.Resource
	for _, c := range everyType() {
		w.set(c.key, legacy())
		rows = append(rows, c.row)
	}
	acts := run(t, report(rows...), w.taggers(), Options{Now: now})
	for _, a := range acts {
		if a.Outcome != OutcomeWouldAdopt {
			t.Errorf("%s: %s (%s %v), want would-adopt", a.Resource.Name, a.Outcome, a.Reason, a.Err)
		}
		if a.Tags[tags.ManagedBy] != "spawn" || a.Tags[sporetags.AdoptedKey] != nowTag {
			t.Errorf("%s: the dry run reports tags %v", a.Resource.Name, a.Tags)
		}
	}
	if wr := w.wrote(); len(wr) > 0 {
		t.Errorf("a dry run wrote: %v", wr)
	}
	for _, call := range w.calls {
		op := call[strings.LastIndex(call, ".")+1:]
		if strings.HasPrefix(op, "Tag") || strings.HasPrefix(op, "Put") || strings.HasPrefix(op, "Create") {
			t.Errorf("a dry run called %s", call)
		}
	}
	for k, v := range w.live {
		if !maps.Equal(v, legacy()) {
			t.Errorf("%s changed in a dry run: %v", k, v)
		}
	}
}

// Every excluded class and condition is skipped with its reason, without a
// read or a write.
func TestExcludedRowsAreSkippedWithTheirReason(t *testing.T) {
	sg := func(name string, tg map[string]string, f fs.Facts) footprint.Resource {
		return row(fs.TypeSecurityGroup, "us-east-1", name, "arn:aws:ec2:us-east-1:"+acct+":security-group/sg-"+name, tg, f)
	}
	for _, c := range []struct {
		what string
		r    footprint.Resource
		why  string
	}{
		{"user-data", row(fs.TypeBucket, "us-east-1", "spawn-results-"+acct+"-us-east-1", "arn:aws:s3:::spawn-results-"+acct+"-us-east-1",
			legacy(), fs.Facts{UserData: "holds results"}), "user-data, which stays human-only"},
		{"a user's key pair", row(fs.TypeKeyPair, "us-east-1", "laptop", "arn:aws:ec2:us-east-1:"+acct+":key-pair/key-1",
			legacy("spawn:purpose", "ssh-key"), fs.Facts{UserData: "the user's workstation key pair"}), "user-data"},
		{"permanent (a stack made it)", sg("a", legacy(), fs.Facts{Stack: "spawn-bot"}), "permanent: adopt tags only residue and litter"},
		{"active", sg("b", legacy(), fs.Facts{InUse: "on 1 network interface(s)"}), "active, in use now"},
		{"role=service", sg("c", legacy(tags.Role, tags.RoleService), fs.Facts{}), "spore.host's own service"},
		{"permanent tag", sg("d", legacy(tags.Permanent, tags.PermanentTrue), fs.Facts{}), tags.Permanent + "=true"},
		{"another tool's managed-by", sg("e", legacy(tags.ManagedBy, "lagotto"), fs.Facts{}), "lagotto's (spore-host:managed-by=lagotto)"},
		{"lagotto's legacy tag", sg("f", legacy("lagotto:managed", "instance-profile"), fs.Facts{}), "lagotto's (lagotto:managed=instance-profile)"},
		{"calque's legacy tag", sg("g", legacy("calque:managed", "true"), fs.Facts{}), "calque's (calque:managed=true)"},
		{"another tool's name", sg("calque-nfs-sg", legacy(), fs.Facts{}), "calque's, by its name"},
		{"spawn's already", sg("h", legacy(tags.ManagedBy, "spawn"), fs.Facts{}), "carries spore-host:managed-by=\"spawn\" already"},
		{"an empty managed-by", sg("i", legacy(tags.ManagedBy, ""), fs.Facts{}), "carries spore-host:managed-by=\"\" already"},
		{"the boundary", row(fs.TypeManagedPolicy, fs.RegionGlobal, "spawn-instance-boundary", "arn:aws:iam::"+acct+":policy/spore-host/spawn-instance-boundary",
			nil, fs.Facts{}), "permissions boundary"},
		{"the user lifecycle policy", row(fs.TypeManagedPolicy, fs.RegionGlobal, fs.UserLifecyclePolicyName, "arn:aws:iam::"+acct+":policy/spore-host/"+fs.UserLifecyclePolicyName,
			nil, fs.Facts{}), "user lifecycle policy"},
		{"the infra account", func() footprint.Resource {
			r := footprint.Resource{ARN: "arn:aws:iam::" + fs.InfraAccountID + ":role/spawn-x", Type: fs.TypeRole, Region: fs.RegionGlobal, Name: "spawn-x", Tags: legacy()}
			fs.Finish(&r, fs.Facts{Account: fs.InfraAccountID})
			return r
		}(), "permanent"},
		{"a stack", row(fs.TypeStack, "us-east-1", "spawn-ttl-reaper-ec2", "arn:aws:cloudformation:us-east-1:"+acct+":stack/spawn-ttl-reaper-ec2/1",
			nil, fs.Facts{Residue: "a deployed spore.host stack (CREATE_COMPLETE)"}), "UpdateStack"},
		{"a schedule", row(fs.TypeSchedule, "us-east-1", "sched-20260101-000000", "arn:aws:scheduler:us-east-1:"+acct+":schedule/default/sched-20260101-000000",
			nil, fs.Facts{}), "cannot carry tags"},
		{"an instance", row(fs.TypeInstance, "us-east-1", "i-0123456789abcdef0", "arn:aws:ec2:us-east-1:"+acct+":instance/i-0123456789abcdef0",
			legacy(), fs.Facts{}), "terminated"},
		{"a type adopt has no tagger for", row("AWS::EC2::LaunchTemplate", "us-east-1", "lt-1", "arn:aws:ec2:us-east-1:"+acct+":launch-template/lt-1",
			legacy(), fs.Facts{}), "adopt does not tag AWS::EC2::LaunchTemplate"},
	} {
		t.Run(c.what, func(t *testing.T) {
			w := newWorld()
			acts := run(t, report(c.r), w.taggers(), Options{Now: now})
			if len(acts) != 1 || acts[0].Outcome != OutcomeSkipped {
				t.Fatalf("%+v, want skipped", acts)
			}
			if !strings.Contains(acts[0].Reason, c.why) {
				t.Errorf("reason %q, want it to say %q", acts[0].Reason, c.why)
			}
			// Named by --only, by its ARN and by its name, it is no
			// candidate, for the same reason: --yes refuses the run.
			for _, v := range []string{c.r.ARN, c.r.Name} {
				res, err := Run(ctx, report(c.r), w.taggers(), Options{Apply: true, Only: []string{v}, Now: now})
				if err == nil || len(res.NotCandidates) != 1 || !strings.Contains(res.NotCandidates[0].Reason, c.why) || len(res.Actions) > 0 {
					t.Errorf("--only %s --yes: err %v, %+v, want it refused as no candidate saying %q", v, err, res, c.why)
				}
			}
			if len(w.calls) > 0 {
				t.Errorf("a row that is no candidate was read or written: %v", w.calls)
			}
		})
	}
}

// A row that changed between the listing and the re-read is skipped, and
// says why: gone, another tool's tag, role=service, managed-by, the
// permanent tag, or any other change to its tags. Nothing is written.
func TestARowThatChangedIsSkipped(t *testing.T) {
	for _, c := range []struct {
		what string
		live map[string]string // nil: gone
		why  string
	}{
		{"gone", nil, "gone since it was listed"},
		{"gained calque's legacy tag", legacy("calque:managed", "true"), "calque's (calque:managed=true)"},
		{"gained lagotto's managed-by", legacy(tags.ManagedBy, "lagotto"), "lagotto's"},
		{"gained role=service", legacy(tags.Role, tags.RoleService), "spore.host's own service"},
		{"gained spawn's managed-by", legacy(tags.ManagedBy, "spawn"), "carries spore-host:managed-by=\"spawn\" already"},
		{"gained the permanent tag", legacy(tags.Permanent, tags.PermanentTrue), tags.Permanent},
		{"gained another tag", legacy("Project", "x"), "its tags are not the ones listed (Project)"},
		{"lost its tag", map[string]string{}, "its tags are not the ones listed (spawn:managed)"},
	} {
		t.Run(c.what, func(t *testing.T) {
			w := newWorld()
			if c.live != nil {
				w.set("spawn-instance-x", c.live)
			}
			r := roleRow("spawn-instance-x", legacy(), fs.Facts{})
			for _, apply := range []bool{false, true} {
				acts := run(t, report(r), w.taggers(), Options{Apply: apply, Now: now})
				if acts[0].Outcome != OutcomeSkipped || !strings.Contains(acts[0].Reason, "at the re-read: ") || !strings.Contains(acts[0].Reason, c.why) {
					t.Errorf("apply %v: %s %q, want skipped at the re-read saying %q", apply, acts[0].Outcome, acts[0].Reason, c.why)
				}
			}
			if wr := w.wrote(); len(wr) > 0 {
				t.Errorf("a changed row was written: %v", wr)
			}
		})
	}
}

// S3's PutBucketTagging replaces a bucket's whole tag set, so adopt writes
// the bucket's own tags with the new ones: none is lost. A bucket with no
// tags at all (NoSuchTagSet) gets the new ones alone.
func TestBucketTaggingMergesRatherThanReplaces(t *testing.T) {
	w := newWorld()
	b := "spawn-results-" + acct + "-us-east-1"
	own := legacy("Project", "climate", "CostCenter", "42", tags.Owner, "AIDAEXAMPLE")
	w.set(b, own)
	r := row(fs.TypeBucket, "us-east-1", b, "arn:aws:s3:::"+b, own, fs.Facts{})
	if r.Class != footprint.ClassLitter {
		t.Fatalf("fixture: %s", r.Class)
	}
	acts := run(t, report(r), w.taggers(), Options{Apply: true, Now: now, Created: map[string]time.Time{r.ARN: made}})
	if acts[0].Outcome != OutcomeAdopted {
		t.Fatalf("%s %s %v", acts[0].Outcome, acts[0].Reason, acts[0].Err)
	}
	wantSet := want("us-east-1", madeTag)
	maps.Copy(wantSet, own)
	if got := w.writes["S3.PutBucketTagging "+b]; !maps.Equal(got, wantSet) {
		t.Errorf("PutBucketTagging sent %v, want the bucket's tags and the new ones: %v", got, wantSet)
	}
	// The action reports only what was added.
	if _, ok := acts[0].Tags["Project"]; ok || acts[0].Tags[tags.ManagedBy] != "spawn" {
		t.Errorf("the action's tags %v, want only the added ones", acts[0].Tags)
	}

	// No tag set: listed with none, read with none.
	w2 := newWorld()
	w2.set("spawn-staging-"+acct+"-us-east-1", map[string]string{})
	r2 := row(fs.TypeBucket, "us-east-1", "spawn-staging-"+acct+"-us-east-1", "arn:aws:s3:::spawn-staging-"+acct+"-us-east-1", nil, fs.Facts{})
	acts = run(t, report(r2), w2.taggers(), Options{Apply: true, Now: now})
	if acts[0].Outcome != OutcomeAdopted {
		t.Fatalf("an untagged bucket: %s %s %v", acts[0].Outcome, acts[0].Reason, acts[0].Err)
	}
	if got := w2.writes["S3.PutBucketTagging spawn-staging-"+acct+"-us-east-1"]; !maps.Equal(got, want("us-east-1", nowTag)) {
		t.Errorf("an untagged bucket: sent %v", got)
	}
}

// A bucket carrying AWS system tags (what a deleted stack left, say) is
// skipped, not failed: PutBucketTagging replaces the whole set, and S3 lets
// no caller write the aws:* keys back.
func TestABucketWithSystemTagsIsSkipped(t *testing.T) {
	w := newWorld()
	b := "spawn-results-" + acct + "-us-east-1"
	own := legacy("aws:cloudformation:stack-name", "spawn-gone")
	w.set(b, own)
	r := row(fs.TypeBucket, "us-east-1", b, "arn:aws:s3:::"+b, own, fs.Facts{Litter: "its stack spawn-gone no longer exists"})
	if ok, why := Candidate(r); !ok {
		t.Fatalf("fixture: %s", why)
	}
	acts := run(t, report(r), w.taggers(), Options{Apply: true, Now: now})
	if acts[0].Outcome != OutcomeSkipped || !strings.Contains(acts[0].Reason, "AWS system tags (aws:cloudformation:stack-name)") {
		t.Errorf("%s %q, want skipped naming the system tag", acts[0].Outcome, acts[0].Reason)
	}
	if wr := w.wrote(); len(wr) > 0 {
		t.Errorf("wrote %v", wr)
	}
}

// A bucket is re-read and tagged in its own region, the row's, not the
// region the credentials default to (spawn#1818): S3 answers a bucket call
// sent to another region's endpoint with a 301, so a tag written there would
// fail. The self-hosted reaper's default-named artifact bucket, residue once
// the footprint knows its region, is the row `spawn footprint --adopt`
// exists for; its spore-host:scope is that region too.
func TestABucketIsReadAndTaggedInItsRegion(t *testing.T) {
	w := newWorld()
	b := fs.ReaperArtifactBucketName(acct, "us-west-2")
	w.set(b, map[string]string{})
	var sent []string
	cfg := sdkanswer.ConfigContext("us-east-1", func(ctx context.Context, service, op string, in any) (any, error) {
		if service == "S3" {
			sent = append(sent, op+" "+awsmiddleware.GetRegion(ctx))
			if awsmiddleware.GetRegion(ctx) != "us-west-2" {
				return nil, sdkanswer.Err("PermanentRedirect")
			}
		}
		return w.answer(service, op, in)
	})
	r := row(fs.TypeBucket, "us-west-2", b, "arn:aws:s3:::"+b, nil, fs.Facts{UserData: "may hold the user's data"})
	if ok, why := Candidate(r); !ok || r.Class != footprint.ClassResidue {
		t.Fatalf("fixture: %s %s", r.Class, why)
	}
	acts := run(t, report(r), New(cfg, acct), Options{Apply: true, Now: now})
	if acts[0].Outcome != OutcomeAdopted {
		t.Fatalf("%s %s %v", acts[0].Outcome, acts[0].Reason, acts[0].Err)
	}
	if calls := []string{"GetBucketTagging us-west-2", "PutBucketTagging us-west-2"}; !slices.Equal(sent, calls) {
		t.Errorf("S3 calls %v, want %v", sent, calls)
	}
	if got := w.writes["S3.PutBucketTagging "+b]; !maps.Equal(got, want("us-west-2", nowTag)) {
		t.Errorf("PutBucketTagging sent %v, want %v", got, want("us-west-2", nowTag))
	}
}

// A failed tag write fails its row, with the error, and the rows after it
// still run; so does a failed re-read.
func TestAFailedWriteFailsItsRowAndTheRestRun(t *testing.T) {
	w := newWorld()
	w.set("spawn-instance-a", legacy())
	w.set("spawn-instance-b", legacy())
	vol := "vol-0123456789abcdef0"
	w.set(vol, legacy())
	w.errOn["IAM.TagRole"] = sdkanswer.Err("AccessDenied")
	w.errOn["EC2.DescribeVolumes"] = sdkanswer.Err("UnauthorizedOperation")
	topic := "arn:aws:sns:us-east-1:" + acct + ":spawn-pipeline-abc"
	w.set(topic, legacy())
	acts := run(t, report(
		roleRow("spawn-instance-a", legacy(), fs.Facts{}),
		row(fs.TypeVolume, "us-east-1", vol, "arn:aws:ec2:us-east-1:"+acct+":volume/"+vol, legacy(), fs.Facts{}),
		row(fs.TypeTopic, "us-east-1", "spawn-pipeline-abc", topic, legacy(), fs.Facts{}),
	), w.taggers(), Options{Apply: true, Now: now})
	if acts[0].Outcome != OutcomeFailed || acts[0].Err == nil || !strings.Contains(acts[0].Err.Error(), "AccessDenied") ||
		!strings.Contains(acts[0].Err.Error(), "role/spawn-instance-a") {
		t.Errorf("the failed write: %s %v", acts[0].Outcome, acts[0].Err)
	}
	if acts[1].Outcome != OutcomeFailed || acts[1].Err == nil || !strings.Contains(acts[1].Err.Error(), "re-read") {
		t.Errorf("the failed re-read: %s %v", acts[1].Outcome, acts[1].Err)
	}
	if acts[2].Outcome != OutcomeAdopted || w.writes["SNS.TagResource "+topic] == nil {
		t.Errorf("the row after the failures: %s %s %v", acts[2].Outcome, acts[2].Reason, acts[2].Err)
	}
}

// Scope is spawn's tag writer's: the region, global for IAM and anything
// account-wide.
func TestScope(t *testing.T) {
	for _, c := range []struct {
		r    footprint.Resource
		want string
	}{
		{footprint.Resource{Type: fs.TypeRole, Region: fs.RegionGlobal}, sporetags.ScopeGlobal},
		{footprint.Resource{Type: fs.TypeManagedPolicy, Region: ""}, sporetags.ScopeGlobal},
		{footprint.Resource{Type: fs.TypeBucket, Region: "eu-west-1"}, "eu-west-1"},
		{footprint.Resource{Type: fs.TypeVolume, Region: "us-east-2"}, "us-east-2"},
	} {
		if got := Scope(c.r); got != c.want {
			t.Errorf("Scope(%s in %q) = %q, want %q", c.r.Type, c.r.Region, got, c.want)
		}
	}
}

// count is how many calls call ("Service.Op") got.
func (w *world) count(call string) int {
	w.mu.Lock()
	defer w.mu.Unlock()
	n := 0
	for _, c := range w.calls {
		if c == call {
			n++
		}
	}
	return n
}

// --yes needs --only: Apply without Only, or with only blank values, is
// refused before any row is read (spawn#1811 review: the review decides
// each row; there is no adopting every candidate at once).
func TestApplyNeedsOnly(t *testing.T) {
	w := newWorld()
	w.set("spawn-instance-a", legacy())
	rep := report(roleRow("spawn-instance-a", legacy(), fs.Facts{}))
	for _, only := range [][]string{nil, {}, {"", "  "}} {
		res, err := Run(ctx, rep, w.taggers(), Options{Apply: true, Only: only, Now: now})
		if !errors.Is(err, ErrApplyNeedsOnly) || len(res.Actions) > 0 {
			t.Errorf("--yes --only %q: err %v, %d actions; want ErrApplyNeedsOnly and none", only, err, len(res.Actions))
		}
	}
	if len(w.calls) > 0 {
		t.Errorf("--yes without --only read or wrote: %v", w.calls)
	}
	for _, s := range []string{"--only", "dry run", "review each row", "no way to adopt every candidate"} {
		if !strings.Contains(ErrApplyNeedsOnly.Error(), s) {
			t.Errorf("the refusal does not say %q: %v", s, ErrApplyNeedsOnly)
		}
	}
}

// --only names rows by ARN or by name (an IAM name without regard to case),
// and Run re-reads and tags exactly those: the rest are not-selected, not
// read and not written. A dry run lists only those.
func TestOnlySelectsExactlyTheNamedRows(t *testing.T) {
	vol := "vol-0123456789abcdef0"
	volARN := "arn:aws:ec2:us-east-1:" + acct + ":volume/" + vol
	sg := func(name, id string) footprint.Resource {
		return row(fs.TypeSecurityGroup, "us-east-1", name, "arn:aws:ec2:us-east-1:"+acct+":security-group/"+id, legacy(), fs.Facts{})
	}
	rows := []footprint.Resource{
		roleRow("spawn-instance-a", legacy(), fs.Facts{}),
		roleRow("spawn-instance-b", legacy(), fs.Facts{}),
		row(fs.TypeVolume, "us-east-1", vol, volARN, legacy(), fs.Facts{}),
		sg("spawn-mpi-x", "sg-0aaa"),
		sg("spawn-mpi-y", "sg-0bbb"),
		row(fs.TypeQueue, "us-east-1", "spawn-pool-run1", "arn:aws:sqs:us-east-1:"+acct+":spawn-pool-run1", legacy(), fs.Facts{}),
	}
	for _, r := range rows {
		if ok, why := Eligible(r, New(aws.Config{}, acct)); !ok {
			t.Fatalf("fixture %s is no candidate: %s", r.Name, why)
		}
	}
	// The role by its name in another case, the volume by its ARN, a
	// security group by its name.
	only := []string{"SPAWN-Instance-A", volARN, " spawn-mpi-x", volARN}
	named := map[string]bool{"spawn-instance-a": true, vol: true, "spawn-mpi-x": true}
	for _, apply := range []bool{false, true} {
		w := newWorld()
		for _, k := range []string{"spawn-instance-a", "spawn-instance-b", vol, "sg-0aaa", "sg-0bbb", "spawn-pool-run1"} {
			w.set(k, legacy())
		}
		res, err := Run(ctx, report(rows...), w.taggers(), Options{Apply: apply, Only: only, Now: now})
		if err != nil || len(res.NotCandidates) > 0 {
			t.Fatalf("apply %v: %v %+v", apply, err, res.NotCandidates)
		}
		picked := OutcomeWouldAdopt
		if apply {
			picked = OutcomeAdopted
		}
		for _, a := range res.Actions {
			want := OutcomeNotSelected
			if named[a.Resource.Name] {
				want = picked
			}
			if a.Outcome != want {
				t.Errorf("apply %v: %s is %s (%s %v), want %s", apply, a.Resource.Name, a.Outcome, a.Reason, a.Err, want)
			}
		}
		for call, n := range map[string]int{"IAM.GetRole": 1, "EC2.DescribeVolumes": 1, "EC2.DescribeSecurityGroups": 1} {
			if got := w.count(call); got != n {
				t.Errorf("apply %v: %d %s, want %d (only the named rows are re-read)", apply, got, call, n)
			}
		}
		for _, c := range w.calls {
			if strings.HasPrefix(c, "SQS.") {
				t.Errorf("apply %v: a queue --only does not name was read: %s", apply, c)
			}
		}
		got := w.wrote()
		slices.Sort(got)
		var want []string
		if apply {
			want = []string{"EC2.CreateTags sg-0aaa", "EC2.CreateTags " + vol, "IAM.TagRole spawn-instance-a"}
			slices.Sort(want)
		}
		if !slices.Equal(got, want) {
			t.Errorf("apply %v: wrote %v, want %v", apply, got, want)
		}
	}
}

// An --only value that names no candidate is reported with why: not found
// (a non-IAM name in another case among them), no candidate as listed, or
// ambiguous. With --yes the whole run is refused before any row is read or
// tagged, the valid values' rows too; a dry run reports them and lists the
// rows the valid values name.
func TestAnOnlyThatIsNoCandidateRefusesTheApply(t *testing.T) {
	sg := func(region, name, id string) footprint.Resource {
		return row(fs.TypeSecurityGroup, region, name, "arn:aws:ec2:"+region+":"+acct+":security-group/"+id, legacy(), fs.Facts{})
	}
	b := "spawn-results-" + acct + "-us-east-1"
	rows := []footprint.Resource{
		roleRow("spawn-instance-a", legacy(), fs.Facts{}),
		roleRow("spawn-instance-new", map[string]string{tags.ManagedBy: "spawn"}, fs.Facts{}),
		roleRow("calque-worker", map[string]string{tags.ManagedBy: "calque"}, fs.Facts{}),
		row(fs.TypeBucket, "us-east-1", b, "arn:aws:s3:::"+b, legacy(), fs.Facts{UserData: "holds results"}),
		sg("us-east-1", "spawn-mpi-x", "sg-0aaa"),
		sg("us-west-2", "spawn-mpi-x", "sg-0bbb"),
		sg("us-east-1", "spawn-mpi-z", "sg-0ccc"),
		row(fs.TypeStack, "us-east-1", "spawn-ttl-reaper-ec2", "arn:aws:cloudformation:us-east-1:"+acct+":stack/spawn-ttl-reaper-ec2/1",
			nil, fs.Facts{Residue: "a deployed spore.host stack (CREATE_COMPLETE)"}),
	}
	misses := map[string]string{
		"nope":                 "not found",
		"SPAWN-MPI-Z":          "not found",
		"spawn-instance-new":   "carries spore-host:managed-by=\"spawn\" already",
		"calque-worker":        "calque's",
		b:                      "user-data, which stays human-only",
		"spawn-mpi-x":          "it names 2 candidates (AWS::EC2::SecurityGroup in us-east-1, AWS::EC2::SecurityGroup in us-west-2): pass the ARN",
		"spawn-ttl-reaper-ec2": "UpdateStack",
	}
	only := []string{rows[0].ARN}
	for v := range misses {
		only = append(only, v)
	}
	slices.Sort(only[1:])
	check := func(t *testing.T, got []NotCandidate) {
		t.Helper()
		if len(got) != len(misses) {
			t.Errorf("%d not-candidates, want %d: %+v", len(got), len(misses), got)
		}
		for _, nc := range got {
			if want, ok := misses[nc.Value]; !ok || !strings.Contains(nc.Reason, want) {
				t.Errorf("not a candidate: %s (%s), want it to say %q", nc.Value, nc.Reason, want)
			}
		}
	}

	w := newWorld()
	w.set("spawn-instance-a", legacy())
	res, err := Run(ctx, report(rows...), w.taggers(), Options{Apply: true, Only: only, Now: now})
	if err == nil || !strings.Contains(err.Error(), "nothing was read or tagged") || len(res.Actions) > 0 {
		t.Errorf("--yes with values that name no candidate: err %v, %d actions; want the run refused", err, len(res.Actions))
	}
	check(t, res.NotCandidates)
	if len(w.calls) > 0 {
		t.Errorf("a refused --yes read or wrote: %v", w.calls)
	}

	w = newWorld()
	w.set("spawn-instance-a", legacy())
	res, err = Run(ctx, report(rows...), w.taggers(), Options{Only: only, Now: now})
	if err != nil {
		t.Fatal(err)
	}
	check(t, res.NotCandidates)
	for _, a := range res.Actions {
		want := OutcomeNotSelected
		if a.Resource.Name == "spawn-instance-a" {
			want = OutcomeWouldAdopt
		}
		if a.Outcome != want {
			t.Errorf("dry run: %s %s is %s, want %s", a.Resource.Region, a.Resource.Name, a.Outcome, want)
		}
	}
	if wr := w.wrote(); len(wr) > 0 {
		t.Errorf("a dry run wrote %v", wr)
	}

	// The ARN picks one of the two security groups that share a name.
	res, err = Run(ctx, report(rows...), w.taggers(), Options{Only: []string{rows[5].ARN}, Now: now})
	if err != nil || len(res.NotCandidates) > 0 {
		t.Fatalf("%v %+v", err, res.NotCandidates)
	}
	for _, a := range res.Actions {
		if a.Resource.ARN == rows[5].ARN && a.Outcome == OutcomeNotSelected || a.Resource.ARN != rows[5].ARN && a.Outcome != OutcomeNotSelected {
			t.Errorf("--only the us-west-2 group's ARN: %s %s is %s", a.Resource.Region, a.Resource.Name, a.Outcome)
		}
	}
}

// Matches: ARNs and names exactly, IAM names without regard to case.
func TestMatches(t *testing.T) {
	role := footprint.Resource{Type: fs.TypeRole, Name: "SpawnSweepCrossAccountRole", ARN: "arn:aws:iam::" + acct + ":role/SpawnSweepCrossAccountRole"}
	vol := footprint.Resource{Type: fs.TypeVolume, Name: "vol-0abc", ARN: "arn:aws:ec2:us-east-1:" + acct + ":volume/vol-0abc"}
	for _, c := range []struct {
		r    footprint.Resource
		v    string
		want bool
	}{
		{role, role.ARN, true},
		{role, role.Name, true},
		{role, "spawnsweepcrossaccountrole", true},
		{role, "SpawnSweep", false},
		{role, "", false},
		{vol, vol.ARN, true},
		{vol, "vol-0abc", true},
		{vol, "VOL-0ABC", false},
		{vol, strings.ToUpper(vol.ARN), false},
	} {
		if got := Matches(c.r, c.v); got != c.want {
			t.Errorf("Matches(%s %s, %q) = %v, want %v", c.r.Type, c.r.Name, c.v, got, c.want)
		}
	}
	if got := ParseOnly([]string{" a ", "", "b", "a", "  "}); !slices.Equal(got, []string{"a", "b"}) {
		t.Errorf("ParseOnly = %q", got)
	}
}
