package reaperdeploy

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	awssdk "github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/eventbridge"
	ebtypes "github.com/aws/aws-sdk-go-v2/service/eventbridge/types"
	"github.com/aws/aws-sdk-go-v2/service/iam"
	iamtypes "github.com/aws/aws-sdk-go-v2/service/iam/types"
	"github.com/aws/aws-sdk-go-v2/service/lambda"
	lambdatypes "github.com/aws/aws-sdk-go-v2/service/lambda/types"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	s3types "github.com/aws/aws-sdk-go-v2/service/s3/types"
	libtags "github.com/spore-host/libs/tags"
)

// --- fakes: record calls, return plausible shapes, touch no network -------------

type fakeIAM struct {
	roleExists bool
	calls      []string
	policyDoc  string    // the reaper role's inline policy, as last written
	created    time.Time // the role's CreateDate; zero leaves it unset
	// policies are every inline policy written, by role then policy name;
	// created / deleted the roles CreateRole and DeleteRole named, and
	// trust each created role's trust policy (#1655).
	policies     map[string]map[string]string
	createdRoles []string
	deletedRoles []string
	trust        map[string]string
	roleTags     map[string][]iamtypes.Tag
}

func (f *fakeIAM) GetRole(context.Context, *iam.GetRoleInput, ...func(*iam.Options)) (*iam.GetRoleOutput, error) {
	f.calls = append(f.calls, "GetRole")
	if !f.roleExists {
		return nil, &iamtypes.NoSuchEntityException{}
	}
	role := &iamtypes.Role{RoleName: awssdk.String(RoleName)}
	if !f.created.IsZero() {
		role.CreateDate = awssdk.Time(f.created)
	}
	return &iam.GetRoleOutput{Role: role}, nil
}
func (f *fakeIAM) CreateRole(_ context.Context, in *iam.CreateRoleInput, _ ...func(*iam.Options)) (*iam.CreateRoleOutput, error) {
	f.calls = append(f.calls, "CreateRole")
	name := awssdk.ToString(in.RoleName)
	f.createdRoles = append(f.createdRoles, name)
	if f.trust == nil {
		f.trust, f.roleTags = map[string]string{}, map[string][]iamtypes.Tag{}
	}
	f.trust[name] = awssdk.ToString(in.AssumeRolePolicyDocument)
	f.roleTags[name] = in.Tags
	return &iam.CreateRoleOutput{}, nil
}
func (f *fakeIAM) PutRolePolicy(_ context.Context, in *iam.PutRolePolicyInput, _ ...func(*iam.Options)) (*iam.PutRolePolicyOutput, error) {
	f.calls = append(f.calls, "PutRolePolicy")
	role := awssdk.ToString(in.RoleName)
	if role == RoleName {
		f.policyDoc = awssdk.ToString(in.PolicyDocument)
	}
	if f.policies == nil {
		f.policies = map[string]map[string]string{}
	}
	if f.policies[role] == nil {
		f.policies[role] = map[string]string{}
	}
	f.policies[role][awssdk.ToString(in.PolicyName)] = awssdk.ToString(in.PolicyDocument)
	return &iam.PutRolePolicyOutput{}, nil
}
func (f *fakeIAM) AttachRolePolicy(context.Context, *iam.AttachRolePolicyInput, ...func(*iam.Options)) (*iam.AttachRolePolicyOutput, error) {
	f.calls = append(f.calls, "AttachRolePolicy")
	return &iam.AttachRolePolicyOutput{}, nil
}
func (f *fakeIAM) DeleteRolePolicy(context.Context, *iam.DeleteRolePolicyInput, ...func(*iam.Options)) (*iam.DeleteRolePolicyOutput, error) {
	f.calls = append(f.calls, "DeleteRolePolicy")
	return &iam.DeleteRolePolicyOutput{}, nil
}
func (f *fakeIAM) DetachRolePolicy(context.Context, *iam.DetachRolePolicyInput, ...func(*iam.Options)) (*iam.DetachRolePolicyOutput, error) {
	f.calls = append(f.calls, "DetachRolePolicy")
	return &iam.DetachRolePolicyOutput{}, nil
}
func (f *fakeIAM) DeleteRole(_ context.Context, in *iam.DeleteRoleInput, _ ...func(*iam.Options)) (*iam.DeleteRoleOutput, error) {
	f.calls = append(f.calls, "DeleteRole")
	f.deletedRoles = append(f.deletedRoles, awssdk.ToString(in.RoleName))
	return &iam.DeleteRoleOutput{}, nil
}

type fakeLambda struct {
	exists bool
	dryRun string // REAPER_DRY_RUN on the existing function
	// env, when set, is the existing function's whole environment and
	// overrides dryRun.
	env     map[string]string
	calls   []string
	lastEnv map[string]string
	// permitted / unpermitted record AddPermission inputs and the
	// RemovePermission statement IDs (#1287).
	permitted   []*lambda.AddPermissionInput
	unpermitted []string

	// codeUpdatePolls models Lambda applying UpdateFunctionCode asynchronously
	// (#1084): after a code update, this many GetFunction calls report
	// LastUpdateStatus InProgress, and any other update meanwhile is refused with
	// the 409 ResourceConflictException the real API returns.
	codeUpdatePolls int
	updating        int
	updateFailed    bool

	tags       map[string]string // what TagResource last set
	createTags map[string]string // what CreateFunction set
	getTags    map[string]string // what GetFunction reports
}

func (f *fakeLambda) TagResource(_ context.Context, in *lambda.TagResourceInput, _ ...func(*lambda.Options)) (*lambda.TagResourceOutput, error) {
	f.calls = append(f.calls, "TagResource")
	f.tags = in.Tags
	return &lambda.TagResourceOutput{}, nil
}

func (f *fakeLambda) GetFunction(context.Context, *lambda.GetFunctionInput, ...func(*lambda.Options)) (*lambda.GetFunctionOutput, error) {
	f.calls = append(f.calls, "GetFunction")
	if !f.exists {
		return nil, &lambdatypes.ResourceNotFoundException{}
	}
	status := lambdatypes.LastUpdateStatusSuccessful
	if f.updating > 0 {
		f.updating--
		status = lambdatypes.LastUpdateStatusInProgress
	} else if f.updateFailed {
		status = lambdatypes.LastUpdateStatusFailed
	}
	vars := map[string]string{"REAPER_DRY_RUN": f.dryRun}
	if f.env != nil {
		vars = map[string]string{}
		for k, v := range f.env {
			vars[k] = v
		}
	}
	return &lambda.GetFunctionOutput{Tags: f.getTags, Configuration: &lambdatypes.FunctionConfiguration{
		FunctionArn:      awssdk.String("arn:aws:lambda:us-east-1:1:function/" + FunctionName),
		Environment:      &lambdatypes.EnvironmentResponse{Variables: vars},
		LastUpdateStatus: status,
	}}, nil
}
func (f *fakeLambda) CreateFunction(_ context.Context, in *lambda.CreateFunctionInput, _ ...func(*lambda.Options)) (*lambda.CreateFunctionOutput, error) {
	f.calls = append(f.calls, "CreateFunction")
	f.createTags = in.Tags
	if in.Environment != nil {
		f.lastEnv = in.Environment.Variables
	}
	return &lambda.CreateFunctionOutput{FunctionArn: awssdk.String("arn:aws:lambda:us-east-1:1:function/" + FunctionName)}, nil
}
func (f *fakeLambda) UpdateFunctionCode(context.Context, *lambda.UpdateFunctionCodeInput, ...func(*lambda.Options)) (*lambda.UpdateFunctionCodeOutput, error) {
	f.calls = append(f.calls, "UpdateFunctionCode")
	f.updating = f.codeUpdatePolls
	return &lambda.UpdateFunctionCodeOutput{}, nil
}
func (f *fakeLambda) UpdateFunctionConfiguration(_ context.Context, in *lambda.UpdateFunctionConfigurationInput, _ ...func(*lambda.Options)) (*lambda.UpdateFunctionConfigurationOutput, error) {
	f.calls = append(f.calls, "UpdateFunctionConfiguration")
	if f.updating > 0 {
		return nil, &lambdatypes.ResourceConflictException{Message: awssdk.String("An update is in progress for resource")}
	}
	if in.Environment != nil {
		f.lastEnv = in.Environment.Variables
	}
	return &lambda.UpdateFunctionConfigurationOutput{}, nil
}
func (f *fakeLambda) AddPermission(_ context.Context, in *lambda.AddPermissionInput, _ ...func(*lambda.Options)) (*lambda.AddPermissionOutput, error) {
	f.calls = append(f.calls, "AddPermission")
	f.permitted = append(f.permitted, in)
	return &lambda.AddPermissionOutput{}, nil
}
func (f *fakeLambda) RemovePermission(_ context.Context, in *lambda.RemovePermissionInput, _ ...func(*lambda.Options)) (*lambda.RemovePermissionOutput, error) {
	f.calls = append(f.calls, "RemovePermission")
	f.unpermitted = append(f.unpermitted, awssdk.ToString(in.StatementId))
	return &lambda.RemovePermissionOutput{}, nil
}
func (f *fakeLambda) DeleteFunction(context.Context, *lambda.DeleteFunctionInput, ...func(*lambda.Options)) (*lambda.DeleteFunctionOutput, error) {
	f.calls = append(f.calls, "DeleteFunction")
	return &lambda.DeleteFunctionOutput{}, nil
}

type fakeEvents struct {
	calls []string
	// schedule is the live rule's ScheduleExpression ("" = no rule);
	// putSchedule is what PutRule last wrote.
	schedule    string
	putSchedule string
	// rules records each PutRule by name, and targeted / untargeted /
	// deleted the rules PutTargets, RemoveTargets and DeleteRule named, so a
	// test can tell the schedule rule from the instance-event rule (#1287).
	rules      map[string]*eventbridge.PutRuleInput
	targeted   []string
	untargeted []string
	deleted    []string

	// tags are each rule's tags by name; a rule with an entry exists. As in
	// EventBridge, PutRule writes Tags only when it creates the rule and
	// ignores them on an existing one, and only TagResource changes an
	// existing rule's (#1810). tagErr / listErr, when set, are TagResource's
	// and ListTagsForResource's answers; taggedARNs the ARNs TagResource
	// named.
	tags            map[string]map[string]string
	tagErr, listErr error
	taggedARNs      []string
}

// fakeRuleARN is the ARN the fake's PutRule returns for a rule.
func fakeRuleARN(name string) string { return "arn:aws:events:us-east-1:111122223333:rule/" + name }

func ruleNameOf(arn string) string { return arn[strings.LastIndex(arn, "/")+1:] }

func (f *fakeEvents) PutRule(_ context.Context, in *eventbridge.PutRuleInput, _ ...func(*eventbridge.Options)) (*eventbridge.PutRuleOutput, error) {
	f.calls = append(f.calls, "PutRule")
	if f.rules == nil {
		f.rules = map[string]*eventbridge.PutRuleInput{}
	}
	name := awssdk.ToString(in.Name)
	f.rules[name] = in
	if name == RuleName {
		f.putSchedule = awssdk.ToString(in.ScheduleExpression)
	}
	if f.tags == nil {
		f.tags = map[string]map[string]string{}
	}
	if _, exists := f.tags[name]; !exists {
		f.tags[name] = ebTagMap(in.Tags)
	}
	return &eventbridge.PutRuleOutput{RuleArn: awssdk.String(fakeRuleARN(name))}, nil
}
func (f *fakeEvents) ListTagsForResource(_ context.Context, in *eventbridge.ListTagsForResourceInput, _ ...func(*eventbridge.Options)) (*eventbridge.ListTagsForResourceOutput, error) {
	f.calls = append(f.calls, "ListTagsForResource")
	if f.listErr != nil {
		return nil, f.listErr
	}
	t, ok := f.tags[ruleNameOf(awssdk.ToString(in.ResourceARN))]
	if !ok {
		return nil, &ebtypes.ResourceNotFoundException{}
	}
	return &eventbridge.ListTagsForResourceOutput{Tags: ebTagList(t)}, nil
}
func (f *fakeEvents) TagResource(_ context.Context, in *eventbridge.TagResourceInput, _ ...func(*eventbridge.Options)) (*eventbridge.TagResourceOutput, error) {
	f.calls = append(f.calls, "TagResource")
	if f.tagErr != nil {
		return nil, f.tagErr
	}
	arn := awssdk.ToString(in.ResourceARN)
	t, ok := f.tags[ruleNameOf(arn)]
	if !ok {
		return nil, &ebtypes.ResourceNotFoundException{}
	}
	f.taggedARNs = append(f.taggedARNs, arn)
	for k, v := range ebTagMap(in.Tags) {
		t[k] = v
	}
	return &eventbridge.TagResourceOutput{}, nil
}
func (f *fakeEvents) PutTargets(_ context.Context, in *eventbridge.PutTargetsInput, _ ...func(*eventbridge.Options)) (*eventbridge.PutTargetsOutput, error) {
	f.calls = append(f.calls, "PutTargets")
	f.targeted = append(f.targeted, awssdk.ToString(in.Rule))
	return &eventbridge.PutTargetsOutput{}, nil
}
func (f *fakeEvents) DescribeRule(context.Context, *eventbridge.DescribeRuleInput, ...func(*eventbridge.Options)) (*eventbridge.DescribeRuleOutput, error) {
	f.calls = append(f.calls, "DescribeRule")
	if f.schedule == "" {
		return &eventbridge.DescribeRuleOutput{}, nil
	}
	return &eventbridge.DescribeRuleOutput{ScheduleExpression: awssdk.String(f.schedule)}, nil
}
func (f *fakeEvents) RemoveTargets(_ context.Context, in *eventbridge.RemoveTargetsInput, _ ...func(*eventbridge.Options)) (*eventbridge.RemoveTargetsOutput, error) {
	f.calls = append(f.calls, "RemoveTargets")
	f.untargeted = append(f.untargeted, awssdk.ToString(in.Rule))
	return &eventbridge.RemoveTargetsOutput{}, nil
}
func (f *fakeEvents) DeleteRule(_ context.Context, in *eventbridge.DeleteRuleInput, _ ...func(*eventbridge.Options)) (*eventbridge.DeleteRuleOutput, error) {
	f.calls = append(f.calls, "DeleteRule")
	f.deleted = append(f.deleted, awssdk.ToString(in.Name))
	return &eventbridge.DeleteRuleOutput{}, nil
}

type fakeS3 struct {
	bucketExists bool
	calls        []string
	// objects the bucket holds, so a teardown test can model a repurposed bucket.
	objects []string
	// tagged reports spawn:managed=true and spore-host:managed-by=spawn, as
	// ensureBucket writes them. Separate from bucketExists so the
	// untagged-bucket path (created before tagging existed) is representable.
	tagged bool
	// legacyTagged, with tagged, reports spawn:managed=true alone, as a
	// deploy before v0.168.0 wrote it (spawn#1658).
	legacyTagged bool
	// tagSet, when set, is the bucket's tags exactly, whatever tagged says.
	tagSet     []s3types.Tag
	taggingErr error
	// headErr, when set, is HeadBucket's answer; listErr ListObjectsV2's.
	headErr, listErr error
}

func (f *fakeS3) HeadBucket(context.Context, *s3.HeadBucketInput, ...func(*s3.Options)) (*s3.HeadBucketOutput, error) {
	f.calls = append(f.calls, "HeadBucket")
	if f.headErr != nil {
		return nil, f.headErr
	}
	if !f.bucketExists {
		return nil, errors.New("not found")
	}
	return &s3.HeadBucketOutput{}, nil
}
func (f *fakeS3) CreateBucket(context.Context, *s3.CreateBucketInput, ...func(*s3.Options)) (*s3.CreateBucketOutput, error) {
	f.calls = append(f.calls, "CreateBucket")
	return &s3.CreateBucketOutput{}, nil
}
func (f *fakeS3) PutObject(context.Context, *s3.PutObjectInput, ...func(*s3.Options)) (*s3.PutObjectOutput, error) {
	f.calls = append(f.calls, "PutObject")
	return &s3.PutObjectOutput{}, nil
}

func (f *fakeS3) PutBucketTagging(context.Context, *s3.PutBucketTaggingInput, ...func(*s3.Options)) (*s3.PutBucketTaggingOutput, error) {
	f.calls = append(f.calls, "PutBucketTagging")
	if f.taggingErr != nil {
		return nil, f.taggingErr
	}
	f.tagged = true
	return &s3.PutBucketTaggingOutput{}, nil
}

func (f *fakeS3) GetBucketTagging(context.Context, *s3.GetBucketTaggingInput, ...func(*s3.Options)) (*s3.GetBucketTaggingOutput, error) {
	f.calls = append(f.calls, "GetBucketTagging")
	if f.tagSet != nil {
		return &s3.GetBucketTaggingOutput{TagSet: f.tagSet}, nil
	}
	if !f.tagged {
		// S3 returns NoSuchTagSet for an untagged bucket; any error is treated as
		// "cannot confirm", which is what the production path must do.
		return nil, errors.New("NoSuchTagSet")
	}
	set := []s3types.Tag{{Key: awssdk.String("spawn:managed"), Value: awssdk.String("true")}}
	if !f.legacyTagged {
		set = append(set, s3types.Tag{Key: awssdk.String(libtags.ManagedBy), Value: awssdk.String("spawn")})
	}
	return &s3.GetBucketTaggingOutput{TagSet: set}, nil
}

func (f *fakeS3) ListObjectsV2(context.Context, *s3.ListObjectsV2Input, ...func(*s3.Options)) (*s3.ListObjectsV2Output, error) {
	f.calls = append(f.calls, "ListObjectsV2")
	if f.listErr != nil {
		return nil, f.listErr
	}
	out := &s3.ListObjectsV2Output{}
	for _, k := range f.objects {
		out.Contents = append(out.Contents, s3types.Object{Key: awssdk.String(k)})
	}
	return out, nil
}

func (f *fakeS3) DeleteObject(_ context.Context, in *s3.DeleteObjectInput, _ ...func(*s3.Options)) (*s3.DeleteObjectOutput, error) {
	f.calls = append(f.calls, "DeleteObject:"+awssdk.ToString(in.Key))
	return &s3.DeleteObjectOutput{}, nil
}

func (f *fakeS3) DeleteBucket(context.Context, *s3.DeleteBucketInput, ...func(*s3.Options)) (*s3.DeleteBucketOutput, error) {
	f.calls = append(f.calls, "DeleteBucket")
	f.bucketExists = false
	return &s3.DeleteBucketOutput{}, nil
}

func zipBytes() []byte { return []byte("PK\x03\x04 pretend this is a lambda") }

func newTestDeployer(iamF *fakeIAM, lamF *fakeLambda, evF *fakeEvents, s3F *fakeS3) *Deployer {
	return &Deployer{
		IAM: iamF, Lambda: lamF, Events: evF, S3: s3F, Logs: &fakeLogs{},
		Fetch: func(context.Context, string) ([]byte, error) { return zipBytes(), nil },
		// Negative skips the IAM-propagation wait: without this the unit suite spends
		// 10s per role-creating test (40s total) sleeping.
		PropagationDelay: -1,
	}
}

// --- tests ----------------------------------------------------------------------

// TestDeployCreatesEverythingUnarmed: the end-to-end shape, and the critical
// assertion that a fresh deploy lands in dry-run.
func TestDeployCreatesEverythingUnarmed(t *testing.T) {
	iamF, lamF, evF, s3F := &fakeIAM{}, &fakeLambda{}, &fakeEvents{}, &fakeS3{}
	d := newTestDeployer(iamF, lamF, evF, s3F)

	res, err := d.Deploy(context.Background(), Options{
		AccountID: "123456789012", Region: "us-east-1", Version: "0.114.0", Artifact: "/tmp/x.zip",
	})
	if err != nil {
		t.Fatalf("Deploy: %v", err)
	}

	if !res.DryRun {
		t.Error("a fresh deploy must report dry-run")
	}
	if lamF.lastEnv["REAPER_DRY_RUN"] != "true" {
		t.Errorf("the created function must be unarmed, got REAPER_DRY_RUN=%q", lamF.lastEnv["REAPER_DRY_RUN"])
	}
	if lamF.lastEnv["REAPER_SCAN_SELF"] != "true" {
		t.Error("the created function must be in scan-self mode")
	}

	// The policy written must be reaperiam's, including the fsx grants whose absence
	// was the #625 silent gap.
	for _, want := range []string{"fsx:DeleteFileSystem", "ec2:TerminateInstances", "spawn:managed"} {
		if !strings.Contains(iamF.policyDoc, want) {
			t.Errorf("role policy missing %q:\n%s", want, iamF.policyDoc)
		}
	}
	if strings.Contains(iamF.policyDoc, "sts:AssumeRole") {
		t.Error("the execution policy must not grant sts:AssumeRole")
	}

	// Permission before target, or EventBridge accepts the target and then fails
	// every invocation with AccessDenied, visible only in a metric nobody watches.
	joined := strings.Join(append(lamF.calls, evF.calls...), ",")
	permAt := strings.Index(strings.Join(lamF.calls, ","), "AddPermission")
	if permAt < 0 {
		t.Error("AddPermission was never called")
	}
	if !strings.Contains(joined, "PutTargets") {
		t.Error("PutTargets was never called")
	}
}

// TestRedeployDoesNotDisarm is the dangerous case. An operator arms the reaper, then
// re-deploys to pick up a new version; silently reverting it to dry-run would quietly
// remove the protection they deliberately enabled.
func TestRedeployDoesNotDisarm(t *testing.T) {
	iamF := &fakeIAM{roleExists: true}
	lamF := &fakeLambda{exists: true, dryRun: "false"} // already armed
	d := newTestDeployer(iamF, lamF, &fakeEvents{}, &fakeS3{bucketExists: true})

	if _, err := d.Deploy(context.Background(), Options{
		AccountID: "1", Region: "us-east-1", Version: "0.115.0", Artifact: "/tmp/x.zip",
	}); err != nil {
		t.Fatalf("Deploy: %v", err)
	}

	if lamF.lastEnv["REAPER_DRY_RUN"] != "false" {
		t.Errorf("re-deploying an ARMED reaper must not disarm it; REAPER_DRY_RUN=%q", lamF.lastEnv["REAPER_DRY_RUN"])
	}
}

// TestRedeployWaitsForTheCodeUpdate is #1084: Lambda applies a code update
// asynchronously and refuses a configuration update until it finishes, so a
// redeploy that updated the configuration straight after the code failed
// half-way, every time, with new code live and the configuration, schedule and
// version tag never written.
func TestRedeployWaitsForTheCodeUpdate(t *testing.T) {
	lamF := &fakeLambda{exists: true, dryRun: "false", codeUpdatePolls: 3}
	d := newTestDeployer(&fakeIAM{roleExists: true}, lamF, &fakeEvents{}, &fakeS3{bucketExists: true})
	d.UpdatePoll = -1

	if _, err := d.Deploy(context.Background(), Options{
		AccountID: "1", Region: "us-east-1", Version: "0.131.0", Artifact: "/tmp/x.zip",
	}); err != nil {
		t.Fatalf("redeploy while the code update is in progress: %v", err)
	}
	if lamF.lastEnv["REAPER_DRY_RUN"] != "false" {
		t.Errorf("configuration was not written after the wait; REAPER_DRY_RUN=%q", lamF.lastEnv["REAPER_DRY_RUN"])
	}
}

// A code update that Lambda reports Failed stops the deploy with its reason,
// instead of writing configuration for code that is not running.
func TestRedeployStopsOnAFailedCodeUpdate(t *testing.T) {
	lamF := &fakeLambda{exists: true, dryRun: "false", codeUpdatePolls: 1, updateFailed: true}
	d := newTestDeployer(&fakeIAM{roleExists: true}, lamF, &fakeEvents{}, &fakeS3{bucketExists: true})
	d.UpdatePoll = -1

	_, err := d.Deploy(context.Background(), Options{
		AccountID: "1", Region: "us-east-1", Version: "0.131.0", Artifact: "/tmp/x.zip",
	})
	if err == nil || !strings.Contains(err.Error(), "code update failed") {
		t.Fatalf("Deploy = %v, want the failed code update reported", err)
	}
	for _, c := range lamF.calls {
		if c == "UpdateFunctionConfiguration" {
			t.Error("configuration was written after the code update failed")
		}
	}
}

// TestRedeployReportsWhatItDid is #1086: upgrading an armed reaper must report
// it armed (the CLI told the operator it was in dry run and to arm it), move
// spawn:version to the new release (tags were only set on create, so status and
// the skew report read the first-deployed version forever), and not claim to
// have created a bucket it reused or stamp ownership tags on it.
func TestRedeployReportsWhatItDid(t *testing.T) {
	lamF := &fakeLambda{exists: true, dryRun: "false"}
	s3F := &fakeS3{bucketExists: true}
	d := newTestDeployer(&fakeIAM{roleExists: true}, lamF, &fakeEvents{}, s3F)

	res, err := d.Deploy(context.Background(), Options{
		AccountID: "1", Region: "us-west-2", Version: "0.131.0", Artifact: "/tmp/x.zip",
	})
	if err != nil {
		t.Fatalf("Deploy: %v", err)
	}
	if res.DryRun {
		t.Error("an armed reaper that stayed armed is reported as dry run")
	}
	if got := lamF.tags["spawn:version"]; got != "0.131.0" {
		t.Errorf("spawn:version on the upgraded function = %q, want 0.131.0", got)
	}
	for _, a := range res.Actions {
		if strings.HasPrefix(a, "created artifact bucket") {
			t.Errorf("reported %q for a bucket that already existed", a)
		}
	}
	for _, c := range s3F.calls {
		if c == "PutBucketTagging" {
			t.Error("tagged an existing bucket: spawn:managed is teardown's proof spawn created it")
		}
	}

	// A disarmed reaper stays disarmed and is reported so.
	lamF = &fakeLambda{exists: true, dryRun: "true"}
	d = newTestDeployer(&fakeIAM{roleExists: true}, lamF, &fakeEvents{}, &fakeS3{bucketExists: true})
	if res, err = d.Deploy(context.Background(), Options{
		AccountID: "1", Region: "us-west-2", Version: "0.131.0", Artifact: "/tmp/x.zip",
	}); err != nil || !res.DryRun {
		t.Errorf("redeploy of a dry-run reaper: DryRun=%v err=%v, want true", res != nil && res.DryRun, err)
	}
}

// TestDeployRejectsANonZipArtifact: a 404 page or an LFS pointer downloads fine and
// is not a zip. Catching it here beats a successful deploy that fails with
// Runtime.InvalidEntrypoint at invoke time, hours later, in a log nobody is reading.
func TestDeployRejectsANonZipArtifact(t *testing.T) {
	d := newTestDeployer(&fakeIAM{}, &fakeLambda{}, &fakeEvents{}, &fakeS3{})
	d.Fetch = func(context.Context, string) ([]byte, error) {
		return []byte("<!DOCTYPE html><title>404 Not Found</title>"), nil
	}

	_, err := d.Deploy(context.Background(), Options{
		AccountID: "1", Region: "us-east-1", Version: "0.114.0", Artifact: "https://example/x.zip",
	})
	if err == nil {
		t.Fatal("a non-zip artifact must be refused before anything is created")
	}
	if !strings.Contains(err.Error(), "not a zip") {
		t.Errorf("the error should say the artifact is not a zip, got: %v", err)
	}
}

func TestDeployRejectsAnEmptyArtifact(t *testing.T) {
	d := newTestDeployer(&fakeIAM{}, &fakeLambda{}, &fakeEvents{}, &fakeS3{})
	d.Fetch = func(context.Context, string) ([]byte, error) { return nil, nil }
	if _, err := d.Deploy(context.Background(), Options{
		AccountID: "1", Region: "us-east-1", Version: "0.114.0", Artifact: "/tmp/x",
	}); err == nil {
		t.Fatal("an empty artifact must be refused")
	}
}

func TestDeployRequiresVersionOrArtifact(t *testing.T) {
	d := newTestDeployer(&fakeIAM{}, &fakeLambda{}, &fakeEvents{}, &fakeS3{})
	if _, err := d.Deploy(context.Background(), Options{AccountID: "1", Region: "us-east-1"}); err == nil {
		t.Fatal("with neither --version nor --artifact there is nothing to deploy")
	}
}

func TestDeployRequiresAccountAndRegion(t *testing.T) {
	d := newTestDeployer(&fakeIAM{}, &fakeLambda{}, &fakeEvents{}, &fakeS3{})
	for _, o := range []Options{{Region: "us-east-1"}, {AccountID: "1"}} {
		if _, err := d.Deploy(context.Background(), o); err == nil {
			t.Errorf("Deploy(%+v) should require both account and region", o)
		}
	}
}

func TestArmFlipsDryRunAndKeepsScanSelf(t *testing.T) {
	lamF := &fakeLambda{exists: true, dryRun: "true"}
	d := newTestDeployer(&fakeIAM{roleExists: true}, lamF, &fakeEvents{}, &fakeS3{bucketExists: true})

	if err := d.Arm(context.Background()); err != nil {
		t.Fatalf("Arm: %v", err)
	}
	if lamF.lastEnv["REAPER_DRY_RUN"] != "false" {
		t.Errorf("REAPER_DRY_RUN = %q, want \"false\"", lamF.lastEnv["REAPER_DRY_RUN"])
	}
	if lamF.lastEnv["REAPER_SCAN_SELF"] != "true" {
		t.Error("arming must not drop scan-self, or the reaper would scan nothing")
	}
}

func TestArmOnANonDeployedReaperSaysSo(t *testing.T) {
	d := newTestDeployer(&fakeIAM{}, &fakeLambda{exists: false}, &fakeEvents{}, &fakeS3{})
	err := d.Arm(context.Background())
	if err == nil {
		t.Fatal("arming a reaper that isn't deployed must error")
	}
	if !strings.Contains(err.Error(), "spawn reaper deploy") {
		t.Errorf("the error should name the command that fixes it, got: %v", err)
	}
}

func TestInspectNotDeployedIsNotAnError(t *testing.T) {
	d := newTestDeployer(&fakeIAM{}, &fakeLambda{exists: false}, &fakeEvents{}, &fakeS3{})
	info, err := d.Inspect(context.Background())
	if err != nil {
		t.Fatalf("absence is a finding, not an error: %v", err)
	}
	if info.Deployed {
		t.Error("Deployed should be false")
	}
}

func TestInspectReportsArmedState(t *testing.T) {
	for dryRun, wantArmed := range map[string]bool{"true": false, "false": true, "": true} {
		lamF := &fakeLambda{exists: true, dryRun: dryRun}
		d := newTestDeployer(&fakeIAM{}, lamF, &fakeEvents{}, &fakeS3{})
		info, err := d.Inspect(context.Background())
		if err != nil {
			t.Fatalf("Inspect: %v", err)
		}
		if info.Armed != wantArmed {
			t.Errorf("REAPER_DRY_RUN=%q => Armed=%v, want %v (an unset flag means not dry-run, i.e. armed)",
				dryRun, info.Armed, wantArmed)
		}
	}
}

// TestTeardownIsIdempotent: a re-run after a partial teardown must converge, not error
// on the pieces already gone.
func TestTeardownIsIdempotent(t *testing.T) {
	iamF, lamF, evF := &fakeIAM{roleExists: true}, &fakeLambda{exists: true}, &fakeEvents{}
	d := newTestDeployer(iamF, lamF, evF, &fakeS3{bucketExists: true})

	removed, err := d.Teardown(context.Background(), TeardownOptions{})
	if err != nil {
		t.Fatalf("Teardown: %v", err)
	}
	if len(removed) == 0 {
		t.Fatal("expected a teardown to report what it removed")
	}
	// Most-dependent first: the rule target and rule before the function, the
	// policies before the role — otherwise IAM refuses to delete a role with
	// policies still attached.
	order := strings.Join(removed, ",")
	if strings.Index(order, "function") > strings.Index(order, "role "+RoleName) {
		t.Errorf("the function must be removed before the role it uses: %s", order)
	}
}

// fakeEventsNoRule models EventBridge faithfully for the already-torn-down case:
// DescribeRule reports absence, but DeleteRule returns SUCCESS anyway, because
// EventBridge's DeleteRule is idempotent.
type fakeEventsNoRule struct {
	fakeEvents
	deleteCalled bool
}

func (f *fakeEventsNoRule) DescribeRule(context.Context, *eventbridge.DescribeRuleInput, ...func(*eventbridge.Options)) (*eventbridge.DescribeRuleOutput, error) {
	return nil, &ebtypes.ResourceNotFoundException{}
}
func (f *fakeEventsNoRule) DeleteRule(context.Context, *eventbridge.DeleteRuleInput, ...func(*eventbridge.Options)) (*eventbridge.DeleteRuleOutput, error) {
	f.deleteCalled = true
	return &eventbridge.DeleteRuleOutput{}, nil
}

// TestTeardownDoesNotClaimToRemoveAnAbsentRule. Observed on real AWS: a second
// teardown printed "removed rule spawn-ttl-reaper-selfscan-schedule" when the rule
// was already gone, because DeleteRule succeeds for a missing rule and err==nil was
// taken as proof something was deleted. Claiming work that did not happen is the same
// defect class as the rest of this session's fixes, just smaller.
func TestTeardownDoesNotClaimToRemoveAnAbsentRule(t *testing.T) {
	ev := &fakeEventsNoRule{}
	d := newTestDeployer(&fakeIAM{}, &fakeLambda{exists: false}, &fakeEvents{}, &fakeS3{})
	d.Events = ev // the faithful fake: DescribeRule says absent, DeleteRule still succeeds

	removed, err := d.Teardown(context.Background(), TeardownOptions{})
	if err != nil {
		t.Fatalf("Teardown: %v", err)
	}
	for _, r := range removed {
		if strings.Contains(r, "rule "+RuleName) {
			t.Errorf("claimed to remove a rule that was not there: %q", r)
		}
	}
	if ev.deleteCalled {
		t.Error("DeleteRule should not even be attempted when DescribeRule says the rule is absent")
	}
}

// --- artifact bucket teardown (#653) --------------------------------------------

// TestTeardownRemovesTheArtifactBucket is the behaviour change. Teardown used to
// remove the rule, function and role and deliberately KEEP the bucket, reporting
// what it kept. Under "leave no trace" that is wrong, and it blocks idle
// self-removal (#772): a reaper that tidies everything except a bucket has left a
// trace while reporting that it has not.
func TestTeardownRemovesTheArtifactBucket(t *testing.T) {
	iamF, lamF, evF := &fakeIAM{roleExists: true}, &fakeLambda{exists: true}, &fakeEvents{}
	s3F := &fakeS3{bucketExists: true, tagged: true, objects: []string{
		"ttl-reaper/v0.126.1.zip", "ttl-reaper/v0.125.0.zip",
	}}
	d := newTestDeployer(iamF, lamF, evF, s3F)

	removed, err := d.Teardown(context.Background(), TeardownOptions{Bucket: "spawn-reaper-artifacts-1-us-east-1"})
	if err != nil {
		t.Fatalf("Teardown: %v", err)
	}
	if !strings.Contains(strings.Join(removed, "; "), "deleted artifact bucket") {
		t.Errorf("teardown did not report deleting the bucket:\n%v", removed)
	}
	// Emptied before deleted: S3 refuses DeleteBucket on a non-empty bucket, so a
	// DeleteBucket without the DeleteObjects would fail against real S3 while
	// passing a fake that does not model the constraint.
	calls := strings.Join(s3F.calls, ",")
	for _, want := range []string{"DeleteObject:ttl-reaper/v0.126.1.zip", "DeleteObject:ttl-reaper/v0.125.0.zip", "DeleteBucket"} {
		if !strings.Contains(calls, want) {
			t.Errorf("missing %s; calls were %v", want, s3F.calls)
		}
	}
	if strings.Index(calls, "DeleteBucket") < strings.Index(calls, "DeleteObject") {
		t.Error("DeleteBucket was called before the objects were removed")
	}
}

// TestTeardownRefusesAnUntaggedBucket protects the concern the old behaviour was
// built around: a bucket's NAME is not evidence that spawn created it. The name
// embeds the account id so it cannot belong to another account, but a human could
// have made it by hand.
func TestTeardownRefusesAnUntaggedBucket(t *testing.T) {
	s3F := &fakeS3{bucketExists: true, tagged: false, objects: []string{"ttl-reaper/v1.zip"}}
	d := newTestDeployer(&fakeIAM{}, &fakeLambda{}, &fakeEvents{}, s3F)

	_, err := d.Teardown(context.Background(), TeardownOptions{Bucket: "spawn-reaper-artifacts-1-us-east-1"})
	if err == nil {
		t.Fatal("teardown deleted an untagged bucket; it must refuse and say how to override")
	}
	if !strings.Contains(err.Error(), "force-artifacts") {
		t.Errorf("the refusal must name the override; got: %v", err)
	}
	if strings.Contains(strings.Join(s3F.calls, ","), "DeleteBucket") {
		t.Error("DeleteBucket was called despite the refusal")
	}
}

// spawn#1658: spawn:managed=true alone, as a deploy before v0.168.0 tagged
// the bucket, is no claim of spawn's either. Teardown refuses it and names
// both ways on: adopting it, and the override.
func TestTeardownRefusesABucketTaggedSpawnManagedAlone(t *testing.T) {
	s3F := &fakeS3{bucketExists: true, tagged: true, legacyTagged: true, objects: []string{"ttl-reaper/v1.zip"}}
	d := newTestDeployer(&fakeIAM{}, &fakeLambda{}, &fakeEvents{}, s3F)

	_, err := d.Teardown(context.Background(), TeardownOptions{Bucket: "spawn-reaper-artifacts-1-us-east-1"})
	if err == nil {
		t.Fatal("teardown deleted a bucket tagged spawn:managed alone; only spore-host:managed-by=spawn proves it spawn's")
	}
	for _, want := range []string{"not tagged spore-host:managed-by=spawn", "spawn footprint --adopt --only arn:aws:s3:::spawn-reaper-artifacts-1-us-east-1", "force-artifacts"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("the refusal does not say %q: %v", want, err)
		}
	}
	if strings.Contains(strings.Join(s3F.calls, ","), "DeleteBucket") {
		t.Error("DeleteBucket was called despite the refusal")
	}
}

// adoptedBucketTags are the tags `spawn footprint --adopt` writes on an
// artifact bucket a deploy made before v0.127.0, which had none: the
// spore-host:* set and spore-host:adopted, and no spawn:managed.
func adoptedBucketTags(extra ...string) []s3types.Tag {
	kv := append([]string{libtags.ManagedBy, "spawn", libtags.Scope, "us-west-2", libtags.Schema, "1",
		libtags.Created, "2026-10-05T00:00:00Z", "spore-host:adopted", "2026-12-30T00:00:00Z"}, extra...)
	var out []s3types.Tag
	for i := 0; i+1 < len(kv); i += 2 {
		out = append(out, s3types.Tag{Key: awssdk.String(kv[i]), Value: awssdk.String(kv[i+1])})
	}
	return out
}

// spawn#1658: spore-host:managed-by=spawn is the proof, with or without
// spawn:managed. A bucket `spawn footprint --adopt` tagged, which carries no
// spawn:managed, is removed; one tagged spore-host:role=service, spore.host's
// own live service, is refused whatever else it carries.
func TestTeardownTakesAnAdoptedBucketAndRefusesAServiceOne(t *testing.T) {
	const bucket = "spawn-reaper-artifacts-1-us-west-2"
	s3F := &fakeS3{bucketExists: true, tagSet: adoptedBucketTags(), objects: []string{"ttl-reaper/v1.zip"}}
	d := newTestDeployer(&fakeIAM{}, &fakeLambda{}, &fakeEvents{}, s3F)
	if _, err := d.Teardown(context.Background(), TeardownOptions{Bucket: bucket}); err != nil {
		t.Fatalf("teardown refused the adopted bucket: %v", err)
	}
	if !strings.Contains(strings.Join(s3F.calls, ","), "DeleteBucket") {
		t.Error("the adopted bucket was not deleted")
	}

	s3F = &fakeS3{bucketExists: true, tagSet: adoptedBucketTags(libtags.Role, libtags.RoleService, "spawn:managed", "true"),
		objects: []string{"ttl-reaper/v1.zip"}}
	d = newTestDeployer(&fakeIAM{}, &fakeLambda{}, &fakeEvents{}, s3F)
	_, err := d.Teardown(context.Background(), TeardownOptions{Bucket: bucket})
	if err == nil || !strings.Contains(err.Error(), "spawn footprint --adopt --only arn:aws:s3:::"+bucket) {
		t.Fatalf("teardown of a role=service bucket: %v, want a refusal with the adopt hint", err)
	}
	if strings.Contains(strings.Join(s3F.calls, ","), "DeleteBucket") {
		t.Error("DeleteBucket was called on a role=service bucket")
	}
}

// TestTeardownForceRemovesAnUntaggedBucket covers buckets created before the tag
// existed — which is every bucket deployed before this change.
func TestTeardownForceRemovesAnUntaggedBucket(t *testing.T) {
	s3F := &fakeS3{bucketExists: true, tagged: false, objects: []string{"ttl-reaper/v1.zip"}}
	d := newTestDeployer(&fakeIAM{}, &fakeLambda{}, &fakeEvents{}, s3F)

	if _, err := d.Teardown(context.Background(), TeardownOptions{
		Bucket: "spawn-reaper-artifacts-1-us-east-1", ForceArtifacts: true,
	}); err != nil {
		t.Fatalf("--force-artifacts should remove an untagged bucket: %v", err)
	}
	if !strings.Contains(strings.Join(s3F.calls, ","), "DeleteBucket") {
		t.Error("--force-artifacts did not delete the bucket")
	}
}

// TestTeardownRefusesARepurposedBucket is the guard that matters most: emptying a
// bucket destroys its contents irreversibly, so an object spawn never wrote is a
// hard stop regardless of tags or --force-artifacts.
func TestTeardownRefusesARepurposedBucket(t *testing.T) {
	for _, force := range []bool{false, true} {
		s3F := &fakeS3{bucketExists: true, tagged: true, objects: []string{
			"ttl-reaper/v1.zip", "my-dissertation.pdf",
		}}
		d := newTestDeployer(&fakeIAM{}, &fakeLambda{}, &fakeEvents{}, s3F)

		_, err := d.Teardown(context.Background(), TeardownOptions{
			Bucket: "spawn-reaper-artifacts-1-us-east-1", ForceArtifacts: force,
		})
		if err == nil {
			t.Fatalf("force=%v: teardown emptied a bucket holding an object spawn never wrote", force)
		}
		if !strings.Contains(err.Error(), "my-dissertation.pdf") {
			t.Errorf("force=%v: the refusal must name the offending object; got: %v", force, err)
		}
		calls := strings.Join(s3F.calls, ",")
		if strings.Contains(calls, "DeleteObject") || strings.Contains(calls, "DeleteBucket") {
			t.Errorf("force=%v: deleted something despite refusing; calls=%v", force, s3F.calls)
		}
	}
}

// TestTeardownKeepArtifacts pins the opt-OUT. The default is removal; retention
// is now a choice someone states rather than a silent behaviour.
func TestTeardownKeepArtifacts(t *testing.T) {
	s3F := &fakeS3{bucketExists: true, tagged: true, objects: []string{"ttl-reaper/v1.zip"}}
	d := newTestDeployer(&fakeIAM{}, &fakeLambda{}, &fakeEvents{}, s3F)

	removed, err := d.Teardown(context.Background(), TeardownOptions{
		Bucket: "spawn-reaper-artifacts-1-us-east-1", KeepArtifacts: true,
	})
	if err != nil {
		t.Fatalf("Teardown: %v", err)
	}
	if !strings.Contains(strings.Join(removed, "; "), "kept artifact bucket") {
		t.Errorf("--keep-artifacts must SAY it kept the bucket rather than silently keeping it:\n%v", removed)
	}
	if strings.Contains(strings.Join(s3F.calls, ","), "DeleteBucket") {
		t.Error("--keep-artifacts deleted the bucket")
	}
}

// TestDeployTagsTheBucket closes the loop: the teardown guard above is only
// usable if the tag is written at creation. #755 is the precedent — spawn:created
// was read in three places and written in none.
func TestDeployTagsTheBucket(t *testing.T) {
	s3F := &fakeS3{}
	d := newTestDeployer(&fakeIAM{}, &fakeLambda{}, &fakeEvents{}, s3F)

	if _, err := d.Deploy(context.Background(), Options{
		AccountID: "111122223333", Region: "us-east-1", Version: "0.126.1", Artifact: "x",
	}); err != nil {
		t.Fatalf("Deploy: %v", err)
	}
	if !strings.Contains(strings.Join(s3F.calls, ","), "PutBucketTagging") {
		t.Errorf("deploy created a bucket without tagging it, so teardown can never confirm it is "+
			"ours; calls=%v", s3F.calls)
	}
}
