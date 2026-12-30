package reaperdeploy

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"sort"
	"strings"
	"time"

	awssdk "github.com/aws/aws-sdk-go-v2/aws"
	cwlogs "github.com/aws/aws-sdk-go-v2/service/cloudwatchlogs"
	cwtypes "github.com/aws/aws-sdk-go-v2/service/cloudwatchlogs/types"
	"github.com/aws/aws-sdk-go-v2/service/eventbridge"
	ebtypes "github.com/aws/aws-sdk-go-v2/service/eventbridge/types"
	"github.com/aws/aws-sdk-go-v2/service/iam"
	iamtypes "github.com/aws/aws-sdk-go-v2/service/iam/types"
	"github.com/aws/aws-sdk-go-v2/service/lambda"
	lambdatypes "github.com/aws/aws-sdk-go-v2/service/lambda/types"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	s3types "github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/aws/aws-sdk-go-v2/service/scheduler"
	schedulertypes "github.com/aws/aws-sdk-go-v2/service/scheduler/types"
	"github.com/aws/smithy-go"
	libtags "github.com/spore-host/libs/tags"
	"github.com/spore-host/libs/tags/iamtags"
	"github.com/spore-host/libs/tags/s3tags"

	"github.com/spore-host/spawn/pkg/lifecyclemark"
	"github.com/spore-host/spawn/pkg/reaperconfig"
	"github.com/spore-host/spawn/pkg/sporetags"
)

// APIs is the slice of AWS each step needs, as interfaces, so the Deployer is
// testable without AWS and so each call site is visible in one place.
type IAMAPI interface {
	CreateRole(context.Context, *iam.CreateRoleInput, ...func(*iam.Options)) (*iam.CreateRoleOutput, error)
	GetRole(context.Context, *iam.GetRoleInput, ...func(*iam.Options)) (*iam.GetRoleOutput, error)
	PutRolePolicy(context.Context, *iam.PutRolePolicyInput, ...func(*iam.Options)) (*iam.PutRolePolicyOutput, error)
	AttachRolePolicy(context.Context, *iam.AttachRolePolicyInput, ...func(*iam.Options)) (*iam.AttachRolePolicyOutput, error)
	DeleteRolePolicy(context.Context, *iam.DeleteRolePolicyInput, ...func(*iam.Options)) (*iam.DeleteRolePolicyOutput, error)
	DetachRolePolicy(context.Context, *iam.DetachRolePolicyInput, ...func(*iam.Options)) (*iam.DetachRolePolicyOutput, error)
	DeleteRole(context.Context, *iam.DeleteRoleInput, ...func(*iam.Options)) (*iam.DeleteRoleOutput, error)
}

type LambdaAPI interface {
	CreateFunction(context.Context, *lambda.CreateFunctionInput, ...func(*lambda.Options)) (*lambda.CreateFunctionOutput, error)
	GetFunction(context.Context, *lambda.GetFunctionInput, ...func(*lambda.Options)) (*lambda.GetFunctionOutput, error)
	UpdateFunctionCode(context.Context, *lambda.UpdateFunctionCodeInput, ...func(*lambda.Options)) (*lambda.UpdateFunctionCodeOutput, error)
	UpdateFunctionConfiguration(context.Context, *lambda.UpdateFunctionConfigurationInput, ...func(*lambda.Options)) (*lambda.UpdateFunctionConfigurationOutput, error)
	TagResource(context.Context, *lambda.TagResourceInput, ...func(*lambda.Options)) (*lambda.TagResourceOutput, error)
	AddPermission(context.Context, *lambda.AddPermissionInput, ...func(*lambda.Options)) (*lambda.AddPermissionOutput, error)
	RemovePermission(context.Context, *lambda.RemovePermissionInput, ...func(*lambda.Options)) (*lambda.RemovePermissionOutput, error)
	DeleteFunction(context.Context, *lambda.DeleteFunctionInput, ...func(*lambda.Options)) (*lambda.DeleteFunctionOutput, error)
}

type EventsAPI interface {
	PutRule(context.Context, *eventbridge.PutRuleInput, ...func(*eventbridge.Options)) (*eventbridge.PutRuleOutput, error)
	PutTargets(context.Context, *eventbridge.PutTargetsInput, ...func(*eventbridge.Options)) (*eventbridge.PutTargetsOutput, error)
	DescribeRule(context.Context, *eventbridge.DescribeRuleInput, ...func(*eventbridge.Options)) (*eventbridge.DescribeRuleOutput, error)
	RemoveTargets(context.Context, *eventbridge.RemoveTargetsInput, ...func(*eventbridge.Options)) (*eventbridge.RemoveTargetsOutput, error)
	DeleteRule(context.Context, *eventbridge.DeleteRuleInput, ...func(*eventbridge.Options)) (*eventbridge.DeleteRuleOutput, error)
	// PutRule ignores Tags when it updates an existing rule, so the rule is
	// tagged with TagResource, keeping the first stamp ListTagsForResource
	// reads (#1810).
	TagResource(context.Context, *eventbridge.TagResourceInput, ...func(*eventbridge.Options)) (*eventbridge.TagResourceOutput, error)
	ListTagsForResource(context.Context, *eventbridge.ListTagsForResourceInput, ...func(*eventbridge.Options)) (*eventbridge.ListTagsForResourceOutput, error)
}

type S3API interface {
	HeadBucket(context.Context, *s3.HeadBucketInput, ...func(*s3.Options)) (*s3.HeadBucketOutput, error)
	CreateBucket(context.Context, *s3.CreateBucketInput, ...func(*s3.Options)) (*s3.CreateBucketOutput, error)
	PutObject(context.Context, *s3.PutObjectInput, ...func(*s3.Options)) (*s3.PutObjectOutput, error)
	// Tagging at creation, so a later teardown has POSITIVE evidence the bucket is
	// ours instead of inferring it from the name (#755's lesson: the stamp has to
	// be written at the creation site or nothing can act on it later).
	PutBucketTagging(context.Context, *s3.PutBucketTaggingInput, ...func(*s3.Options)) (*s3.PutBucketTaggingOutput, error)
	GetBucketTagging(context.Context, *s3.GetBucketTaggingInput, ...func(*s3.Options)) (*s3.GetBucketTaggingOutput, error)
	// Teardown needs all three: S3 refuses DeleteBucket on a non-empty bucket, so
	// the contents must be listed and removed first.
	ListObjectsV2(context.Context, *s3.ListObjectsV2Input, ...func(*s3.Options)) (*s3.ListObjectsV2Output, error)
	DeleteObject(context.Context, *s3.DeleteObjectInput, ...func(*s3.Options)) (*s3.DeleteObjectOutput, error)
	DeleteBucket(context.Context, *s3.DeleteBucketInput, ...func(*s3.Options)) (*s3.DeleteBucketOutput, error)
}

// Deployer converges the reaper's resources in one account.
type Deployer struct {
	// Logs is needed by Deploy (log group + retention, #1156) and by the idle
	// check. A nil Logs makes Deploy fail rather than leave the reaper's logs
	// unretained, makes the idle check report "undetermined", and makes
	// Teardown say it left the log group.
	Logs   LogsAPI
	IAM    IAMAPI
	Lambda LambdaAPI
	Events EventsAPI
	S3     S3API

	// Scheduler deletes the self-removal's schedule group on teardown
	// (spawn#1655). Nil makes Teardown say it left the group.
	Scheduler SchedulerAPI

	// Config is the account's config, for the lifecycle lease mark Deploy
	// makes before it creates anything (spawn#1654). New sets it; a zero
	// Config marks nothing.
	Config awssdk.Config

	// Fetch retrieves the artifact. Injectable so tests never reach the network and
	// so --artifact can supply a local file.
	Fetch func(ctx context.Context, ref string) ([]byte, error)

	// PropagationDelay is how long to wait after CREATING the execution role before
	// handing it to Lambda. IAM is eventually consistent and CreateFunction fails
	// with "The role defined for the function cannot be assumed by Lambda" if the
	// role is too fresh. Zero uses DefaultPropagationDelay; tests set it to a
	// negative value to skip the wait entirely, which keeps the unit suite fast
	// (it was 40s before this was injectable).
	PropagationDelay time.Duration

	// UpdatePoll is how often to check whether a code update has finished before
	// updating the configuration (#1084). Zero uses DefaultUpdatePoll; tests set
	// it negative to poll without sleeping.
	UpdatePoll time.Duration
}

// DefaultPropagationDelay is the post-CreateRole wait.
const DefaultPropagationDelay = 10 * time.Second

// DefaultUpdatePoll and updateWaitLimit bound the wait for a code update.
const (
	DefaultUpdatePoll = 2 * time.Second
	updateWaitLimit   = 3 * time.Minute
)

// waitForUpdate returns once the function's last update has finished. Lambda
// applies UpdateFunctionCode asynchronously (LastUpdateStatus InProgress) and
// refuses any other update with a 409 ResourceConflictException until it is
// done, so updating the configuration straight after the code failed every
// redeploy of an existing reaper half-way: new code live, configuration,
// schedule and version tag never written (#1084).
func (d *Deployer) waitForUpdate(ctx context.Context) error {
	poll := d.UpdatePoll
	if poll == 0 {
		poll = DefaultUpdatePoll
	}
	deadline := time.Now().Add(updateWaitLimit)
	for {
		out, err := d.Lambda.GetFunction(ctx, &lambda.GetFunctionInput{FunctionName: awssdk.String(FunctionName)})
		if err != nil {
			return fmt.Errorf("reaperdeploy: wait for code update: %w", err)
		}
		var cfg lambdatypes.FunctionConfiguration
		if out.Configuration != nil {
			cfg = *out.Configuration
		}
		switch cfg.LastUpdateStatus {
		case lambdatypes.LastUpdateStatusInProgress:
		case lambdatypes.LastUpdateStatusFailed:
			return fmt.Errorf("reaperdeploy: code update failed: %s (%s)",
				awssdk.ToString(cfg.LastUpdateStatusReason), cfg.LastUpdateStatusReasonCode)
		default:
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("reaperdeploy: code update still in progress after %s", updateWaitLimit)
		}
		if poll > 0 {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(poll):
			}
		}
	}
}

// Options are the inputs to a deploy.
type Options struct {
	AccountID string
	Region    string
	Version   string
	// Artifact overrides the release download: a local path or an explicit URL.
	// Exists so this is testable before any release carries the asset, and so
	// mirrored or air-gapped environments work.
	Artifact string
	Bucket   string
	// Schedule is the EventBridge expression. Empty keeps the existing rule's,
	// and uses DefaultSchedule only when there is none (#1214).
	Schedule string

	// Regions is REAPER_REGIONS as passed explicitly (--regions). Empty means
	// "not passed": a re-deploy keeps the existing function's regions, and only
	// a function with none (a fresh one) gets DefaultRegions. Resetting them to
	// the deploy region on every re-deploy silently stopped the reaper scanning
	// every other region it had been given (#1154).
	Regions string
	// DefaultRegions is used when Regions is empty and the function has no
	// REAPER_REGIONS of its own — normally the deploy region.
	DefaultRegions string

	// Settings are REAPER_* values this deploy sets explicitly, keyed by
	// variable name; every key must be one of reaperconfig.Settable(). An empty
	// value removes the variable, returning the reaper to its own default. Any
	// REAPER_* variable already on the function and not named here is kept.
	Settings map[string]string

	// LogRetentionDays is the retention set on the function's log group. Zero
	// keeps the existing group's retention, and uses DefaultLogRetentionDays only
	// for a group with none (#1214). CloudWatch accepts only certain values
	// (1, 3, 5, 7, 14, 30, 60, 90, ...) and rejects others itself.
	LogRetentionDays int32
}

// MergeEnv computes the environment a deploy writes, given the existing
// function's environment (nil for a fresh function).
//
// UpdateFunctionConfiguration replaces the WHOLE environment, so anything not
// carried over here is deleted. This used to carry over only REAPER_DRY_RUN,
// which meant an upgrade wiped REAPER_SPOT_REQUESTS=reap, a raised
// REAPER_MAX_AGE, the notify URL and everything else set by hand, and reset the
// scan regions (#1154). Now every existing REAPER_* variable survives unless
// this deploy explicitly sets it, and the only value a deploy forces is
// REAPER_SCAN_SELF=true, which is the whole shape of this deployment.
//
// REAPER_DRY_RUN is preserved like the rest — re-deploying must not silently
// DISARM a reaper an operator deliberately armed — and defaults to "true" only
// when absent, because a fresh deploy lands unarmed.
func MergeEnv(existing map[string]string, opts Options) map[string]string {
	env := EnvVars("", true) // a fresh deploy lands unarmed; `spawn reaper arm` flips it
	for k, v := range existing {
		if strings.HasPrefix(k, "REAPER_") {
			env[k] = v
		}
	}
	for k, v := range ForcedEnv() {
		env[k] = v
	}
	switch {
	case strings.TrimSpace(opts.Regions) != "":
		env["REAPER_REGIONS"] = opts.Regions
	case strings.TrimSpace(env["REAPER_REGIONS"]) == "" && strings.TrimSpace(opts.DefaultRegions) != "":
		env["REAPER_REGIONS"] = opts.DefaultRegions
	}
	for k, v := range opts.Settings {
		if strings.TrimSpace(v) == "" {
			delete(env, k)
			continue
		}
		env[k] = strings.TrimSpace(v)
	}
	// A confirmation follows its switch (reaperconfig.ConfirmedMode): written
	// by a deploy that set reap explicitly, kept while reap is carried,
	// dropped when the switch is not reap.
	for _, sw := range reapSwitches {
		if mode, _ := reaperconfig.ParseMode(env[sw.env]); mode != reaperconfig.ModeReap {
			delete(env, sw.confirmEnv)
		} else if sw.explicitReap(opts.Settings) {
			confirmed := strings.TrimSpace(opts.Version)
			if !reaperconfig.ReapConfirmed(confirmed) {
				confirmed = "true"
			}
			env[sw.confirmEnv] = confirmed
		}
	}
	return env
}

// reapSwitch is a switch whose reap deletes (spawn#1657): its variable, the
// variable that confirms its reap (reaperconfig.ConfirmedMode), the flag
// that sets it, and why a reap carried unconfirmed is refused.
type reapSwitch struct {
	env, confirmEnv, flag, carried string
}

// reapSwitches are the account-idle sweep's two, spawn's and, since #1761,
// calque's, and (#1761) the self-removal's. All are gated alike: only a
// deploy that sets one to reap writes its confirmation, a later deploy
// carries it while the switch stays reap and drops it otherwise, and a reap
// no deploy confirmed is not carried unasked (refuseCarriedReap).
var reapSwitches = []reapSwitch{
	{reaperconfig.EnvAccountIdle, reaperconfig.EnvAccountIdleReapConfirmed, "account-idle",
		"from this release reap DELETES spawn's footprint in a scope idle past the grace (spawn#1657); before it, " +
			"reap only reported, so this deploy will not carry it over unasked"},
	{reaperconfig.EnvCalqueIdle, reaperconfig.EnvCalqueIdleReapConfirmed, "calque-idle",
		"no deploy confirmed it (" + reaperconfig.EnvCalqueIdleReapConfirmed + " is unset or confirms nothing), so the reaper runs it " +
			"as report; a confirmed reap DELETES calque's footprint once calque has been idle past the grace " +
			"(calque#229), so this deploy will not confirm it unasked"},
	{reaperconfig.EnvSelfRemoval, reaperconfig.EnvSelfRemovalReapConfirmed, "self-removal",
		"from this release reap REMOVES the reaper itself once the account it scans is idle (spawn#1761): its " +
			"artifact bucket, rules and invoke permissions, and through one-shot jobs its function, role and log group; " +
			"before it, reap only reported, so this deploy will not carry it over unasked"},
}

// explicitReap reports whether this deploy sets the switch to reap.
func (sw reapSwitch) explicitReap(settings map[string]string) bool {
	v, ok := settings[sw.env]
	if !ok {
		return false
	}
	mode, _ := reaperconfig.ParseMode(v)
	return mode == reaperconfig.ModeReap
}

// refuseCarriedReap is the release gate on the account-idle sweep's reaps
// (spawn#1657, #1761). It reads the function before a deploy writes
// anything, and refuses when the function has a reap switch (reapSwitches)
// at reap that no deploy confirmed and this deploy does not set the switch
// itself. The reaper runs such a reap as report anyway
// (reaperconfig.ConfirmedMode); this says so before the deploy rather than in
// its logs. It returns the function's environment, nil for none.
func (d *Deployer) refuseCarriedReap(ctx context.Context, opts Options) (map[string]string, error) {
	out, err := d.Lambda.GetFunction(ctx, &lambda.GetFunctionInput{FunctionName: awssdk.String(FunctionName)})
	if err != nil {
		var nf *lambdatypes.ResourceNotFoundException
		if errors.As(err, &nf) {
			return nil, nil
		}
		return nil, fmt.Errorf("reaperdeploy: get function: %w", err)
	}
	var env map[string]string
	if cur := out.Configuration; cur != nil && cur.Environment != nil {
		env = cur.Environment.Variables
	}
	var why, pass []string
	for _, sw := range reapSwitches {
		if _, set := opts.Settings[sw.env]; set {
			continue
		}
		if mode, _ := reaperconfig.ParseMode(env[sw.env]); mode != reaperconfig.ModeReap {
			continue
		}
		if reaperconfig.ReapConfirmed(env[sw.confirmEnv]) {
			continue
		}
		why = append(why, fmt.Sprintf("%s=reap is set on %s, and %s", sw.env, FunctionName, sw.carried))
		pass = append(pass, fmt.Sprintf("Pass --%s reap to deploy it deleting, or --%s report to keep it reporting", sw.flag, sw.flag))
	}
	if len(why) == 0 {
		return env, nil
	}
	return nil, fmt.Errorf("reaperdeploy: refused: %s. Nothing was changed. %s", strings.Join(why, ". "), strings.Join(pass, ". "))
}

// ForcedEnv is what every deploy writes regardless of the existing
// environment.
func ForcedEnv() map[string]string {
	return map[string]string{"REAPER_SCAN_SELF": "true"}
}

// validateSettings rejects a setting the reaper would not understand before
// anything is touched. The check is reaperconfig's, which is also what the
// reaper parses with, so CLI and reaper cannot disagree about what is valid.
func validateSettings(settings map[string]string) error {
	for k, v := range settings {
		if err := reaperconfig.Validate(k, v); err != nil {
			return fmt.Errorf("reaperdeploy: %w", err)
		}
	}
	return nil
}

// settingActions describes the explicit settings for the deploy report. A
// secret's value is never included (REAPER_NOTIFY_URL is usually a webhook
// whose path is the credential).
func settingActions(settings map[string]string) []string {
	keys := make([]string, 0, len(settings))
	for k := range settings {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var out []string
	for _, k := range keys {
		v := strings.TrimSpace(settings[k])
		switch {
		case v == "":
			out = append(out, fmt.Sprintf("removed %s (the reaper's default applies)", k))
		case reaperconfig.Secret(k):
			out = append(out, fmt.Sprintf("set %s (value not shown)", k))
		default:
			out = append(out, fmt.Sprintf("set %s=%s", k, v))
		}
	}
	return out
}

// DefaultLogRetentionDays is the retention a deploy sets, matching every other
// spore.host Lambda (#653, #770) and the idle check's window.
const DefaultLogRetentionDays = 30

// ensureLogGroup creates the function's log group and sets its retention.
//
// Created here rather than left to Lambda, because the group Lambda creates on
// first invocation has NO retention and keeps logs forever, and a retention
// call cannot act on a group that does not exist yet (#827). So a deploy that
// only set retention would leave every fresh reaper unretained, and this one
// set none at all (#1156). Lambda writes to an existing group rather than
// creating its own, so creating it first is safe and idempotent.
//
// An existing group is tagged too (tagLogGroup): CreateLogGroup is the only
// call that tags it, so a group an older spawn or Lambda created stayed
// untagged through every upgrade, and `spawn footprint` listed it as
// legacy-name (#1810), foreign since spawn#1658.
func (d *Deployer) ensureLogGroup(ctx context.Context, opts Options) (string, error) {
	days := opts.LogRetentionDays
	if d.Logs == nil {
		return "", errors.New("reaperdeploy: no CloudWatch Logs client, so log retention cannot be set")
	}
	if days < 0 {
		return "", fmt.Errorf("reaperdeploy: log retention must be positive, got %d", days)
	}
	created := true
	if _, err := d.Logs.CreateLogGroup(ctx, &cwlogs.CreateLogGroupInput{
		LogGroupName: awssdk.String(LogGroupName()),
		Tags:         scopedTags(opts.Version, opts.Region),
	}); err != nil {
		var exists *cwtypes.ResourceAlreadyExistsException
		if !errors.As(err, &exists) {
			return "", fmt.Errorf("reaperdeploy: create log group %s: %w", LogGroupName(), err)
		}
		created = false
		d.tagLogGroup(ctx, LogGroupARN(opts.Region, opts.AccountID), scopedTags(opts.Version, opts.Region))
	}
	if days == 0 {
		// Not asked for: keep what the live group has, so a re-deploy does not
		// reset a retention chosen earlier (#1214). The default applies only to
		// a group with none — a fresh one, or one Lambda created (#827).
		days = DefaultLogRetentionDays
		if !created {
			live, err := d.liveRetention(ctx)
			if err != nil {
				return "", err
			}
			if live > 0 {
				return fmt.Sprintf("%s (kept retention %d days)", actionWord(false, "log group", LogGroupName()), live), nil
			}
		}
	}
	if _, err := d.Logs.PutRetentionPolicy(ctx, &cwlogs.PutRetentionPolicyInput{
		LogGroupName:    awssdk.String(LogGroupName()),
		RetentionInDays: awssdk.Int32(days),
	}); err != nil {
		return "", fmt.Errorf("reaperdeploy: set log retention on %s: %w", LogGroupName(), err)
	}
	return fmt.Sprintf("%s (retention %d days)", actionWord(created, "log group", LogGroupName()), days), nil
}

// liveRetention reads the existing log group's retention; 0 means none.
func (d *Deployer) liveRetention(ctx context.Context) (int32, error) {
	out, err := d.Logs.DescribeLogGroups(ctx, &cwlogs.DescribeLogGroupsInput{
		LogGroupNamePrefix: awssdk.String(LogGroupName()),
	})
	if err != nil {
		return 0, fmt.Errorf("reaperdeploy: read log group %s: %w", LogGroupName(), err)
	}
	for _, g := range out.LogGroups {
		if awssdk.ToString(g.LogGroupName) == LogGroupName() {
			return awssdk.ToInt32(g.RetentionInDays), nil
		}
	}
	return 0, nil
}

// liveSchedule is the existing rule's schedule, or DefaultSchedule when there
// is no rule (a fresh deploy) or it has none. A re-deploy without --schedule
// keeps it rather than resetting it to the default (#1214).
func (d *Deployer) liveSchedule(ctx context.Context) string {
	rule, err := d.Events.DescribeRule(ctx, &eventbridge.DescribeRuleInput{Name: awssdk.String(RuleName)})
	if err == nil && strings.TrimSpace(awssdk.ToString(rule.ScheduleExpression)) != "" {
		return awssdk.ToString(rule.ScheduleExpression)
	}
	return DefaultSchedule
}

// Result records what a deploy did, so the command can print it and a test can
// assert it without parsing output.
type Result struct {
	Actions     []string
	FunctionARN string
	RoleARN     string
	Bucket      string
	Key         string
	DryRun      bool
}

// Deploy converges role → artifact → function → schedule.
//
// Ordering matters and is not arbitrary: the role must exist before the function can
// reference it, the artifact must be in S3 before CreateFunction can read it, and the
// rule must target a function that exists. Each step is idempotent so a re-run after
// a partial failure converges rather than erroring.
func (d *Deployer) Deploy(ctx context.Context, opts Options) (*Result, error) {
	if opts.AccountID == "" || opts.Region == "" {
		return nil, errors.New("reaperdeploy: account ID and region are required")
	}
	if err := validateSettings(opts.Settings); err != nil {
		return nil, err
	}
	existingEnv, err := d.refuseCarriedReap(ctx, opts)
	if err != nil {
		return nil, err
	}
	if opts.Bucket == "" {
		opts.Bucket = DefaultBucketName(opts.AccountID, opts.Region)
	}
	res := &Result{Bucket: opts.Bucket, Key: ObjectKey(opts.Version)}

	// The reaper's bucket, function and rules are regional; its role is IAM.
	// Mark both scopes of the lifecycle lease before creating any (spawn#1654).
	if err := lifecyclemark.Mark(ctx, d.Config, opts.Region, lifecyclemark.ScopeGlobal); err != nil {
		return nil, err
	}

	roleARN, created, err := d.ensureRole(ctx, opts)
	if err != nil {
		return nil, err
	}
	res.RoleARN = roleARN
	res.Actions = append(res.Actions, actionWord(created, "role", RoleName))

	// The role the self-removal's one-shot jobs run as (spawn#1655), made
	// now so the reaper never creates a role when the account goes idle.
	invokeCreated, err := d.ensureTeardownInvokeRole(ctx, opts)
	if err != nil {
		return nil, err
	}
	res.Actions = append(res.Actions, actionWord(invokeCreated, "role", TeardownInvokeRoleName)+
		" (runs the reaper's self-removal jobs; may delete only the reaper's function, log group and role)")

	// IAM is eventually consistent: a role created a moment ago is not yet usable by
	// Lambda, which fails CreateFunction with "The role defined for the function
	// cannot be assumed by Lambda". Only wait when we just created it.
	if created {
		delay := d.PropagationDelay
		if delay == 0 {
			delay = DefaultPropagationDelay
		}
		if delay > 0 {
			res.Actions = append(res.Actions, "waited for IAM propagation")
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-time.After(delay):
			}
		}
	}

	bucketCreated, err := d.ensureBucket(ctx, opts.Bucket, opts.Region)
	if err != nil {
		return nil, err
	}
	res.Actions = append(res.Actions, actionWord(bucketCreated, "artifact bucket", opts.Bucket))

	zip, err := d.fetchArtifact(ctx, opts)
	if err != nil {
		return nil, err
	}
	if _, err := d.S3.PutObject(ctx, &s3.PutObjectInput{
		Bucket: awssdk.String(opts.Bucket),
		Key:    awssdk.String(res.Key),
		Body:   strings.NewReader(string(zip)),
	}); err != nil {
		return nil, fmt.Errorf("reaperdeploy: upload artifact: %w", err)
	}
	res.Actions = append(res.Actions, fmt.Sprintf("uploaded artifact s3://%s/%s (%d bytes)", opts.Bucket, res.Key, len(zip)))

	// Before the function, so the group exists before anything can invoke it.
	logAction, err := d.ensureLogGroup(ctx, opts)
	if err != nil {
		return nil, err
	}
	res.Actions = append(res.Actions, logAction)

	fnARN, fnCreated, dryRun, err := d.ensureFunction(ctx, opts, roleARN, res.Key)
	if err != nil {
		return nil, err
	}
	res.FunctionARN = fnARN
	res.DryRun = dryRun
	res.Actions = append(res.Actions, actionWord(fnCreated, "function", FunctionName))
	res.Actions = append(res.Actions, settingActions(opts.Settings)...)
	merged := MergeEnv(existingEnv, opts)
	live := "DELETES"
	if dryRun {
		live = "will delete, once `spawn reaper arm` arms the reaper,"
	}
	sweep, _ := accountIdleSettings(merged)
	if sweep == reaperconfig.ModeReap {
		res.Actions = append(res.Actions, fmt.Sprintf("!!! %s=reap: the account-idle sweep %s spawn's footprint "+
			"in a scope idle past the grace (never volumes, AMIs, snapshots, results, or the boundary, permanent "+
			"or service resources); --account-idle report keeps it reporting", reaperconfig.EnvAccountIdle, live))
	}
	if calqueIdleSettings(merged) == reaperconfig.ModeReap {
		if sweep == reaperconfig.ModeOff {
			// calque reaps only while the sweep runs (the reaper's calqueReaps).
			live = "will delete, once --account-idle turns the sweep on,"
		}
		res.Actions = append(res.Actions, fmt.Sprintf("!!! %s=reap: the account-idle sweep %s calque's footprint "+
			"once calque has been idle past the grace (its queues, worker roles and instance profiles, and "+
			"calque-nfs-sg; never its instances, AMIs, snapshots or S3 objects); --calque-idle report keeps it reporting",
			reaperconfig.EnvCalqueIdle, live))
	}
	if selfRemovalSettings(merged) == reaperconfig.ModeReap {
		removes := "REMOVES ITSELF"
		switch {
		case sweep != reaperconfig.ModeReap:
			// The self-removal acts only while spawn's sweep reaps (the
			// reaper's selfRemovalMode): one that only reports
			// would leave spawn's footprint behind it.
			removes = "will remove itself, once --account-idle reap deletes spawn's footprint first,"
		case dryRun:
			removes = "will remove itself, once `spawn reaper arm` arms the reaper,"
		}
		res.Actions = append(res.Actions, fmt.Sprintf("!!! %s=reap: the reaper %s once every scope it scans has been "+
			"idle past the grace and its account-idle reap has finished: its artifact bucket, rules and invoke "+
			"permissions, then through one-shot jobs its function, role and log group (spawn#1761); "+
			"--self-removal report keeps it reporting", reaperconfig.EnvSelfRemoval, removes))
	}

	if opts.Schedule == "" {
		opts.Schedule = d.liveSchedule(ctx)
	}
	if err := d.ensureSchedule(ctx, opts, fnARN); err != nil {
		return nil, err
	}
	res.Actions = append(res.Actions, fmt.Sprintf("scheduled %s (%s)", RuleName, opts.Schedule))

	if err := d.ensureInstanceEventRule(ctx, opts, fnARN); err != nil {
		return nil, err
	}
	res.Actions = append(res.Actions, fmt.Sprintf("subscribed %s to terminated-instance events in %s "+
		"(releases a launch Elastic IP at once; other regions wait for the sweep)", InstanceEventRuleName, opts.Region))

	return res, nil
}

func (d *Deployer) ensureRole(ctx context.Context, opts Options) (string, bool, error) {
	arn := fmt.Sprintf("arn:aws:iam::%s:role/%s", opts.AccountID, RoleName)

	created := false
	if got, err := d.IAM.GetRole(ctx, &iam.GetRoleInput{RoleName: awssdk.String(RoleName)}); err == nil {
		// A role an older spawn deployed gets the spore.host tags it lacks,
		// keeping any it has (#1652). Best-effort.
		if got != nil && got.Role != nil {
			d.convergeRoleTags(ctx, got.Role.Tags, opts.Version)
		}
	} else {
		var nse *iamtypes.NoSuchEntityException
		if !errors.As(err, &nse) {
			return "", false, fmt.Errorf("reaperdeploy: get role %s: %w", RoleName, err)
		}
		if _, err := d.IAM.CreateRole(ctx, &iam.CreateRoleInput{
			RoleName:                 awssdk.String(RoleName),
			AssumeRolePolicyDocument: awssdk.String(AssumeRolePolicy),
			Description:              awssdk.String("Execution role for the spawn ttl-reaper scanning this account (spawn#625)"),
			Tags:                     iamTags(opts.Version),
		}); err != nil {
			return "", false, fmt.Errorf("reaperdeploy: create role %s: %w", RoleName, err)
		}
		created = true
	}

	// Always re-apply: this is how a re-deploy picks up a widened permission set,
	// and it is the mechanism that heals a role created before the fsx:/ssm: grants
	// were added (#625).
	policy, err := PolicyDocument(opts.AccountID, opts.Bucket)
	if err != nil {
		return "", false, err
	}
	if _, err := d.IAM.PutRolePolicy(ctx, &iam.PutRolePolicyInput{
		RoleName:       awssdk.String(RoleName),
		PolicyName:     awssdk.String(PolicyName),
		PolicyDocument: awssdk.String(policy),
	}); err != nil {
		return "", false, fmt.Errorf("reaperdeploy: put role policy: %w", err)
	}

	// Logs. Without this the reaper runs and you cannot read what it did — which
	// matters most in dry-run, where the log IS the output.
	if _, err := d.IAM.AttachRolePolicy(ctx, &iam.AttachRolePolicyInput{
		RoleName:  awssdk.String(RoleName),
		PolicyArn: awssdk.String("arn:aws:iam::aws:policy/service-role/AWSLambdaBasicExecutionRole"),
	}); err != nil {
		return "", false, fmt.Errorf("reaperdeploy: attach basic execution policy: %w", err)
	}

	return arn, created, nil
}

// ensureBucket reports whether it created the bucket. An existing bucket is
// used as it is and deliberately not tagged: spore-host:managed-by=spawn is
// teardown's proof that spawn created the bucket (spawn#1658), and --bucket
// can name one it did not (#1086).
func (d *Deployer) ensureBucket(ctx context.Context, bucket, region string) (bool, error) {
	if _, err := d.S3.HeadBucket(ctx, &s3.HeadBucketInput{Bucket: awssdk.String(bucket)}); err == nil {
		return false, nil
	}
	in := &s3.CreateBucketInput{Bucket: awssdk.String(bucket)}
	// us-east-1 must NOT carry a LocationConstraint; every other region must.
	if region != "us-east-1" {
		in.CreateBucketConfiguration = &s3types.CreateBucketConfiguration{
			LocationConstraint: s3types.BucketLocationConstraint(region),
		}
	}
	if _, err := d.S3.CreateBucket(ctx, in); err != nil {
		// A bucket we already own is success, not failure — the HeadBucket above can
		// fail for permission reasons even when the bucket exists.
		var owned *s3types.BucketAlreadyOwnedByYou
		var exists *s3types.BucketAlreadyExists
		if errors.As(err, &owned) || errors.As(err, &exists) {
			return false, nil
		}
		return false, fmt.Errorf("reaperdeploy: create bucket %s: %w", bucket, err)
	}

	// Stamp it at the creation site, so a later teardown can prove the bucket is
	// ours rather than inferring it from the name. This is #755's lesson applied
	// here: spawn:created was read in three places and written in none, and the
	// two safety properties composed into a leak with no collector.
	//
	// Non-fatal: a deploy that cannot tag has still produced a working reaper, and
	// failing here would turn a cosmetic gap into an outage. The teardown handles
	// an untagged bucket explicitly rather than assuming the tag is present.
	bt := sporetags.For(region, "")
	bt[libtags.Component] = sporetags.ReaperComponent
	bt["spawn:managed"] = "true"
	bt[sporetags.LegacyComponentKey] = sporetags.ReaperComponent
	bt["spawn:created-by"] = "spawn reaper deploy"
	if _, err := d.S3.PutBucketTagging(ctx, &s3.PutBucketTaggingInput{
		Bucket:  awssdk.String(bucket),
		Tagging: s3tags.Tagging(bt),
	}); err != nil {
		fmt.Fprintf(os.Stderr, "⚠️  reaperdeploy: could not tag bucket %s (%v) — teardown will need --force-artifacts to remove it\n", bucket, err)
	}
	return true, nil
}

// spawnsBucket reports whether an artifact bucket's tags make it spawn's:
// spore-host:managed-by=spawn, the only tag that makes a resource spawn's
// (spawn#1658), and not spore-host:role=service, which marks spore.host's own
// live service and is never spawn's to delete. spawn:managed is not read:
// ensureBucket has written spore-host:managed-by=spawn beside it on every
// bucket it created since v0.168.0, and `spawn footprint --adopt` writes it,
// without spawn:managed, on one a person has reviewed. A bucket a deploy made
// from v0.127.0 to v0.167.x carries spawn:managed alone, and one made before
// v0.127.0 no tag at all; neither is spawn's until it is adopted.
func spawnsBucket(set []s3types.Tag) bool {
	m := make(map[string]string, len(set))
	for _, t := range set {
		m[awssdk.ToString(t.Key)] = awssdk.ToString(t.Value)
	}
	return libtags.IsManagedBy(m, libtags.ToolSpawn) && !libtags.IsService(m)
}

// notSpawnsBucketHint is what a kept artifact bucket's message says to do.
func notSpawnsBucketHint(bucket string) string {
	return fmt.Sprintf("review it and tag it with 'spawn footprint --adopt --only arn:aws:s3:::%s --yes'", bucket)
}

// artifactKeyPrefix is the only prefix the reaper writes under. Teardown refuses
// to delete a bucket holding anything else, because a bucket someone repurposed
// is not ours to empty.
const artifactKeyPrefix = "ttl-reaper/"

// removeArtifactBucket empties and deletes the artifact bucket.
//
// This closes the gap #653 recorded: teardown removed the rule, permission,
// function and role, and DELIBERATELY left the bucket, reporting what it kept.
// That was defensible as an explicit choice and is not defensible under "leave no
// trace" — and it blocks idle self-removal (#772), because a reaper that removes
// itself while leaving a bucket has converted a visible trace into a claimed-clean
// one, which is worse than leaving it.
//
// Two guards, because deleting a bucket destroys its contents irreversibly:
//
//   - the bucket must be TAGGED spore-host:managed-by=spawn (spawnsBucket), or
//     force must be set. The name embeds the account id so it cannot belong to
//     another account, but a name is not evidence that WE made it — someone
//     could have created it by hand. Nor is the legacy spawn:managed=true
//     alone, which a deploy before v0.168.0 wrote (spawn#1658): `spawn
//     footprint --adopt` tags such a bucket once a person has reviewed it.
//   - every object must be under ttl-reaper/. A bucket holding anything else has
//     been repurposed, and emptying it would destroy data this code never wrote.
//
// Returns the actions taken, so the caller reports work that actually happened
// rather than work it intended — the DeleteRule lesson a few lines up.
func (d *Deployer) removeArtifactBucket(ctx context.Context, bucket string, force bool) ([]string, error) {
	if _, err := d.S3.HeadBucket(ctx, &s3.HeadBucketInput{Bucket: awssdk.String(bucket)}); err != nil {
		return nil, nil // already gone: a teardown re-run converges
	}

	if !force {
		out, err := d.S3.GetBucketTagging(ctx, &s3.GetBucketTaggingInput{Bucket: awssdk.String(bucket)})
		managed := false
		if err == nil {
			managed = spawnsBucket(out.TagSet)
		}
		if !managed {
			// An untagged bucket predates the tagging above. Say what to do rather
			// than silently keeping it, which is the behaviour being fixed.
			return nil, fmt.Errorf("bucket %s is not tagged %s=%s (or is tagged %s=%s), so it cannot be "+
				"confirmed as spawn's (spawn:managed=true alone is no claim, spawn#1658); "+
				"%s, or re-run with --force-artifacts to remove it anyway",
				bucket, libtags.ManagedBy, libtags.ToolSpawn, libtags.Role, libtags.RoleService, notSpawnsBucketHint(bucket))
		}
	}

	var keys []string
	var token *string
	for {
		page, err := d.S3.ListObjectsV2(ctx, &s3.ListObjectsV2Input{
			Bucket:            awssdk.String(bucket),
			ContinuationToken: token,
		})
		if err != nil {
			return nil, fmt.Errorf("list %s: %w", bucket, err)
		}
		for _, o := range page.Contents {
			k := awssdk.ToString(o.Key)
			if !strings.HasPrefix(k, artifactKeyPrefix) {
				return nil, fmt.Errorf("bucket %s holds %q, which spawn never wrote — refusing to "+
					"empty a bucket that has been repurposed", bucket, k)
			}
			keys = append(keys, k)
		}
		if page.NextContinuationToken == nil {
			break
		}
		token = page.NextContinuationToken
	}

	for _, k := range keys {
		if _, err := d.S3.DeleteObject(ctx, &s3.DeleteObjectInput{
			Bucket: awssdk.String(bucket), Key: awssdk.String(k),
		}); err != nil {
			return nil, fmt.Errorf("delete %s/%s: %w", bucket, k, err)
		}
	}
	if _, err := d.S3.DeleteBucket(ctx, &s3.DeleteBucketInput{Bucket: awssdk.String(bucket)}); err != nil {
		return nil, fmt.Errorf("delete bucket %s: %w", bucket, err)
	}
	return []string{fmt.Sprintf("deleted artifact bucket %s (%d object(s))", bucket, len(keys))}, nil
}

func (d *Deployer) fetchArtifact(ctx context.Context, opts Options) ([]byte, error) {
	ref := opts.Artifact
	if ref == "" {
		if opts.Version == "" {
			return nil, errors.New("reaperdeploy: need --version or --artifact to locate the reaper Lambda zip")
		}
		ref = ArtifactURL(opts.Version)
	}
	fetch := d.Fetch
	if fetch == nil {
		fetch = DefaultFetch
	}
	b, err := fetch(ctx, ref)
	if err != nil {
		return nil, fmt.Errorf("reaperdeploy: fetch artifact %s: %w", ref, err)
	}
	if len(b) == 0 {
		return nil, fmt.Errorf("reaperdeploy: artifact %s is empty", ref)
	}
	// A zip starts "PK". Catching an HTML error page here beats deploying it and
	// getting Runtime.InvalidEntrypoint at invoke time.
	if len(b) < 2 || b[0] != 'P' || b[1] != 'K' {
		return nil, fmt.Errorf("reaperdeploy: artifact %s is not a zip (got %q…) — "+
			"a 404 page or an LFS pointer will look like this", ref, firstBytes(b, 16))
	}
	return b, nil
}

// DefaultFetch reads a local path or downloads an http(s) URL.
func DefaultFetch(ctx context.Context, ref string) ([]byte, error) {
	if !strings.HasPrefix(ref, "http://") && !strings.HasPrefix(ref, "https://") {
		return os.ReadFile(ref)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, ref, nil)
	if err != nil {
		return nil, err
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("HTTP %s", resp.Status)
	}
	return io.ReadAll(io.LimitReader(resp.Body, 256<<20))
}

// ArtifactBucketTag records, on the function, the bucket its artifact was
// uploaded to, so teardown removes that bucket rather than assuming the default
// name — a deploy with --bucket used to leave its bucket behind (#1157).
const ArtifactBucketTag = "spawn:artifact-bucket"

func functionTags(opts Options) map[string]string {
	t := scopedTags(opts.Version, opts.Region)
	if opts.Bucket != "" {
		t[ArtifactBucketTag] = opts.Bucket
	}
	return t
}

// keepFirstStamp returns t with the spore-host:created and spore-host:owner
// of existing, when it has them: re-tagging an upgraded function must not
// reset when it was first deployed, which cleanup's grace counts from.
func keepFirstStamp(t, existing map[string]string) map[string]string {
	for _, k := range []string{libtags.Created, libtags.Owner} {
		if v, ok := existing[k]; ok && v != "" {
			t[k] = v
		}
	}
	return t
}

func (d *Deployer) ensureFunction(ctx context.Context, opts Options, roleARN, key string) (arn string, created, dryRun bool, err error) {
	out, gerr := d.Lambda.GetFunction(ctx, &lambda.GetFunctionInput{FunctionName: awssdk.String(FunctionName)})
	if gerr == nil {
		// Update code first, then configuration. The reverse order can leave a
		// function configured for an artifact it is not yet running.
		if _, err := d.Lambda.UpdateFunctionCode(ctx, &lambda.UpdateFunctionCodeInput{
			FunctionName: awssdk.String(FunctionName),
			S3Bucket:     awssdk.String(opts.Bucket),
			S3Key:        awssdk.String(key),
		}); err != nil {
			return "", false, false, fmt.Errorf("reaperdeploy: update function code: %w", err)
		}
		if err := d.waitForUpdate(ctx); err != nil {
			return "", false, false, err
		}
		// Merge onto the existing environment: UpdateFunctionConfiguration
		// replaces all of it, so anything not carried over is deleted (#1154).
		var existing map[string]string
		if cur := out.Configuration; cur != nil && cur.Environment != nil {
			existing = cur.Environment.Variables
		}
		env := MergeEnv(existing, opts)
		if _, err := d.Lambda.UpdateFunctionConfiguration(ctx, &lambda.UpdateFunctionConfigurationInput{
			FunctionName: awssdk.String(FunctionName),
			Role:         awssdk.String(roleARN),
			Environment:  &lambdatypes.Environment{Variables: env},
			Timeout:      awssdk.Int32(900),
			MemorySize:   awssdk.Int32(256),
		}); err != nil {
			return "", false, false, fmt.Errorf("reaperdeploy: update function configuration: %w", err)
		}
		arn = awssdk.ToString(out.Configuration.FunctionArn)
		// Tags are only set by CreateFunction, so without this an upgraded reaper
		// kept the spawn:version it was first deployed with, and `spawn reaper
		// status` and the skew report (#654) read the wrong version (#1086).
		if _, err := d.Lambda.TagResource(ctx, &lambda.TagResourceInput{
			Resource: awssdk.String(arn),
			Tags:     keepFirstStamp(functionTags(opts), out.Tags),
		}); err != nil {
			return "", false, false, fmt.Errorf("reaperdeploy: tag function: %w", err)
		}
		return arn, false, env["REAPER_DRY_RUN"] == "true", nil
	}

	var nf *lambdatypes.ResourceNotFoundException
	if !errors.As(gerr, &nf) {
		return "", false, false, fmt.Errorf("reaperdeploy: get function: %w", gerr)
	}

	env := MergeEnv(nil, opts)
	fn, err := d.Lambda.CreateFunction(ctx, &lambda.CreateFunctionInput{
		FunctionName:  awssdk.String(FunctionName),
		Role:          awssdk.String(roleARN),
		Runtime:       lambdatypes.RuntimeProvidedal2023,
		Handler:       awssdk.String("bootstrap"),
		Architectures: []lambdatypes.Architecture{lambdatypes.ArchitectureArm64},
		Code:          &lambdatypes.FunctionCode{S3Bucket: awssdk.String(opts.Bucket), S3Key: awssdk.String(key)},
		Environment:   &lambdatypes.Environment{Variables: env},
		Timeout:       awssdk.Int32(900),
		MemorySize:    awssdk.Int32(256),
		Description:   awssdk.String("spawn ttl-reaper, scanning this account (spawn#625)"),
		Tags:          functionTags(opts),
	})
	if err != nil {
		return "", false, false, fmt.Errorf("reaperdeploy: create function: %w", err)
	}
	return awssdk.ToString(fn.FunctionArn), true, env["REAPER_DRY_RUN"] == "true", nil
}

func (d *Deployer) ensureSchedule(ctx context.Context, opts Options, fnARN string) error {
	if err := d.putRule(ctx, &eventbridge.PutRuleInput{
		Name:               awssdk.String(RuleName),
		ScheduleExpression: awssdk.String(opts.Schedule),
		State:              ebtypes.RuleStateEnabled,
		Description:        awssdk.String("Invokes the spawn ttl-reaper (spawn#625)"),
		Tags:               ruleTags(opts),
	}, opts); err != nil {
		return fmt.Errorf("reaperdeploy: put rule: %w", err)
	}

	// The permission must exist before the target, or EventBridge accepts the target
	// and then silently fails every invocation with AccessDeniedException — visible
	// only in the rule's failed-invocation metric, which nobody is watching.
	if _, err := d.Lambda.AddPermission(ctx, &lambda.AddPermissionInput{
		FunctionName: awssdk.String(FunctionName),
		StatementId:  awssdk.String(RuleName),
		Action:       awssdk.String("lambda:InvokeFunction"),
		Principal:    awssdk.String("events.amazonaws.com"),
		SourceArn:    awssdk.String(fmt.Sprintf("arn:aws:events:%s:%s:rule/%s", opts.Region, opts.AccountID, RuleName)),
	}); err != nil {
		// Already present is success: this step is idempotent by re-running.
		var exists *lambdatypes.ResourceConflictException
		if !errors.As(err, &exists) {
			return fmt.Errorf("reaperdeploy: add invoke permission: %w", err)
		}
	}

	if _, err := d.Events.PutTargets(ctx, &eventbridge.PutTargetsInput{
		Rule:    awssdk.String(RuleName),
		Targets: []ebtypes.Target{{Id: awssdk.String("reaper"), Arn: awssdk.String(fnARN)}},
	}); err != nil {
		return fmt.Errorf("reaperdeploy: put targets: %w", err)
	}
	return nil
}

// ensureInstanceEventRule converges the terminated-instance rule (#1287) in
// the deploy region. Rules are regional, and a rule targets a function directly
// only in its own region, so the other REAPER_REGIONS are left to the sweep,
// which since #1287 releases a terminated instance's address without waiting
// out the grace. The release follows REAPER_ELASTIC_IPS and REAPER_DRY_RUN.
func (d *Deployer) ensureInstanceEventRule(ctx context.Context, opts Options, fnARN string) error {
	if err := d.putRule(ctx, &eventbridge.PutRuleInput{
		Name:         awssdk.String(InstanceEventRuleName),
		EventPattern: awssdk.String(InstanceEventPattern),
		State:        ebtypes.RuleStateEnabled,
		Description:  awssdk.String("Releases a terminated spawn instance's launch Elastic IPs (spawn#1287)"),
		Tags:         ruleTags(opts),
	}, opts); err != nil {
		return fmt.Errorf("reaperdeploy: put instance-event rule: %w", err)
	}
	// Permission before target, for the reason ensureSchedule gives.
	if _, err := d.Lambda.AddPermission(ctx, &lambda.AddPermissionInput{
		FunctionName: awssdk.String(FunctionName),
		StatementId:  awssdk.String(InstanceEventRuleName),
		Action:       awssdk.String("lambda:InvokeFunction"),
		Principal:    awssdk.String("events.amazonaws.com"),
		SourceArn:    awssdk.String(fmt.Sprintf("arn:aws:events:%s:%s:rule/%s", opts.Region, opts.AccountID, InstanceEventRuleName)),
	}); err != nil {
		var exists *lambdatypes.ResourceConflictException
		if !errors.As(err, &exists) {
			return fmt.Errorf("reaperdeploy: add instance-event invoke permission: %w", err)
		}
	}
	if _, err := d.Events.PutTargets(ctx, &eventbridge.PutTargetsInput{
		Rule:    awssdk.String(InstanceEventRuleName),
		Targets: []ebtypes.Target{{Id: awssdk.String("reaper"), Arn: awssdk.String(fnARN)}},
	}); err != nil {
		return fmt.Errorf("reaperdeploy: put instance-event targets: %w", err)
	}
	return nil
}

// Arm flips REAPER_DRY_RUN to false on the deployed function.
func (d *Deployer) Arm(ctx context.Context) error {
	out, err := d.Lambda.GetFunction(ctx, &lambda.GetFunctionInput{FunctionName: awssdk.String(FunctionName)})
	if err != nil {
		return fmt.Errorf("reaperdeploy: the reaper is not deployed in this account/region (%w) — run 'spawn reaper deploy' first", err)
	}
	env := map[string]string{}
	if out.Configuration != nil && out.Configuration.Environment != nil {
		for k, v := range out.Configuration.Environment.Variables {
			env[k] = v
		}
	}
	env["REAPER_DRY_RUN"] = "false"
	env["REAPER_SCAN_SELF"] = "true"
	if _, err := d.Lambda.UpdateFunctionConfiguration(ctx, &lambda.UpdateFunctionConfigurationInput{
		FunctionName: awssdk.String(FunctionName),
		Environment:  &lambdatypes.Environment{Variables: env},
	}); err != nil {
		return fmt.Errorf("reaperdeploy: arm: %w", err)
	}
	return nil
}

// Info is what Inspect found.
type Info struct {
	Deployed    bool
	Armed       bool
	Version     string
	Regions     string
	Schedule    string
	RuleEnabled bool
	FunctionARN string
	// InstanceEvents: the terminated-instance rule (#1287) exists and is enabled.
	InstanceEvents bool
	// ArtifactBucket is the bucket recorded at deploy time (ArtifactBucketTag);
	// empty for a reaper deployed before it was recorded.
	ArtifactBucket string
	// AccountIdle and AccountIdleGrace are the account-idle sweep's mode and
	// grace (REAPER_ACCOUNT_IDLE, REAPER_ACCOUNT_IDLE_GRACE, #1654), with the
	// reaper's defaults for unset or unparseable values.
	AccountIdle      string
	AccountIdleGrace time.Duration
}

// Inspect reports the deployed state without changing anything.
func (d *Deployer) Inspect(ctx context.Context) (Info, error) {
	var info Info
	out, err := d.Lambda.GetFunction(ctx, &lambda.GetFunctionInput{FunctionName: awssdk.String(FunctionName)})
	if err != nil {
		var nf *lambdatypes.ResourceNotFoundException
		if errors.As(err, &nf) {
			return info, nil // not deployed is a finding, not an error
		}
		return info, fmt.Errorf("reaperdeploy: get function: %w", err)
	}
	info.Deployed = true
	if c := out.Configuration; c != nil {
		info.FunctionARN = awssdk.ToString(c.FunctionArn)
		if c.Environment != nil {
			info.Armed = !strings.EqualFold(c.Environment.Variables["REAPER_DRY_RUN"], "true")
			info.Regions = c.Environment.Variables["REAPER_REGIONS"]
			info.AccountIdle, info.AccountIdleGrace = accountIdleSettings(c.Environment.Variables)
		} else {
			info.AccountIdle, info.AccountIdleGrace = accountIdleSettings(nil)
		}
	}
	if out.Tags != nil {
		info.Version = out.Tags["spawn:version"]
		info.ArtifactBucket = out.Tags[ArtifactBucketTag]
	}

	if rule, err := d.Events.DescribeRule(ctx, &eventbridge.DescribeRuleInput{Name: awssdk.String(RuleName)}); err == nil {
		info.Schedule = awssdk.ToString(rule.ScheduleExpression)
		info.RuleEnabled = rule.State == ebtypes.RuleStateEnabled
	}
	if rule, err := d.Events.DescribeRule(ctx, &eventbridge.DescribeRuleInput{Name: awssdk.String(InstanceEventRuleName)}); err == nil {
		info.InstanceEvents = rule.State == ebtypes.RuleStateEnabled
	}
	return info, nil
}

// TeardownOptions controls how far a teardown goes.
type TeardownOptions struct {
	// Bucket is the artifact bucket to remove. Empty leaves it alone, which is
	// the pre-#653 behaviour and is kept only for callers that genuinely want it.
	Bucket string
	// KeepArtifacts leaves the bucket in place. The opt-OUT, deliberately: the
	// default is now to remove it, because silent retention is the thing being
	// fixed (#653).
	KeepArtifacts bool
	// ForceArtifacts removes the bucket even when it is not tagged
	// spore-host:managed-by=spawn. Needed for buckets created before the tag
	// existed (v0.168.0), unless `spawn footprint --adopt` has tagged them.
	ForceArtifacts bool
	// KeepLogs leaves the function's log group in place. Opt-out, like
	// KeepArtifacts: an orphaned group is a trace (#1156), but it is also the
	// only record of what the reaper did, which someone may want to keep.
	KeepLogs bool
}

// Teardown removes what Deploy created, most-dependent first, and now the
// artifact bucket too.
//
// It USED to leave the bucket deliberately, on the reasoning that emptying an S3
// bucket a user may have put other things in is a liberty — and it said so. That
// was a defensible explicit choice. It is not defensible under "leave no trace"
// (#653), and it blocks idle self-removal (#772): a reaper that removes itself
// while leaving a bucket has turned a visible trace into a claimed-clean one,
// which is worse than leaving it.
//
// The original concern is answered rather than overruled — removeArtifactBucket
// refuses a bucket that is not tagged as ours, and refuses one holding any object
// spawn did not write. So the liberty is only taken over a bucket that is
// provably spawn's and contains only spawn's artifacts.
func (d *Deployer) Teardown(ctx context.Context, opts TeardownOptions) ([]string, error) {
	var removed []string
	var firstErr error
	note := func(what string, err error) {
		if err == nil {
			removed = append(removed, what)
			return
		}
		if isNotFound(err) {
			return // already gone: a teardown re-run converges
		}
		if firstErr == nil {
			firstErr = err
		}
	}

	_, err := d.Events.RemoveTargets(ctx, &eventbridge.RemoveTargetsInput{
		Rule: awssdk.String(RuleName), Ids: []string{"reaper"},
	})
	note("rule target", err)

	// EventBridge's DeleteRule is idempotent: deleting a rule that does not exist
	// returns SUCCESS, not ResourceNotFoundException. So err==nil says nothing about
	// whether anything was there, and reporting "removed rule X" on a second
	// teardown was a claim about work that never happened. Check first, then act.
	if _, derr := d.Events.DescribeRule(ctx, &eventbridge.DescribeRuleInput{Name: awssdk.String(RuleName)}); derr == nil {
		_, err = d.Events.DeleteRule(ctx, &eventbridge.DeleteRuleInput{Name: awssdk.String(RuleName)})
		note("rule "+RuleName, err)
	}

	_, err = d.Lambda.RemovePermission(ctx, &lambda.RemovePermissionInput{
		FunctionName: awssdk.String(FunctionName), StatementId: awssdk.String(RuleName),
	})
	note("invoke permission", err)

	// The terminated-instance rule (#1287), the same three steps.
	_, err = d.Events.RemoveTargets(ctx, &eventbridge.RemoveTargetsInput{
		Rule: awssdk.String(InstanceEventRuleName), Ids: []string{"reaper"},
	})
	note("instance-event rule target", err)
	if _, derr := d.Events.DescribeRule(ctx, &eventbridge.DescribeRuleInput{Name: awssdk.String(InstanceEventRuleName)}); derr == nil {
		_, err = d.Events.DeleteRule(ctx, &eventbridge.DeleteRuleInput{Name: awssdk.String(InstanceEventRuleName)})
		note("rule "+InstanceEventRuleName, err)
	}
	_, err = d.Lambda.RemovePermission(ctx, &lambda.RemovePermissionInput{
		FunctionName: awssdk.String(FunctionName), StatementId: awssdk.String(InstanceEventRuleName),
	})
	note("instance-event invoke permission", err)

	_, err = d.Lambda.DeleteFunction(ctx, &lambda.DeleteFunctionInput{FunctionName: awssdk.String(FunctionName)})
	note("function "+FunctionName, err)

	_, err = d.IAM.DeleteRolePolicy(ctx, &iam.DeleteRolePolicyInput{
		RoleName: awssdk.String(RoleName), PolicyName: awssdk.String(PolicyName),
	})
	note("role policy", err)

	_, err = d.IAM.DetachRolePolicy(ctx, &iam.DetachRolePolicyInput{
		RoleName:  awssdk.String(RoleName),
		PolicyArn: awssdk.String(BasicExecutionPolicyARN),
	})
	note("basic execution policy", err)

	_, err = d.IAM.DeleteRole(ctx, &iam.DeleteRoleInput{RoleName: awssdk.String(RoleName)})
	note("role "+RoleName, err)

	// The self-removal's group and invoke role (spawn#1655): the human path
	// removes them too, rather than leaving them for the lazy last mile.
	// The group first, which deletes any one-shot job still in it, then the
	// role those jobs would have run as.
	switch {
	case d.Scheduler == nil:
		removed = append(removed, fmt.Sprintf("left schedule group %s, if any (no Scheduler client)", TeardownScheduleGroup))
	default:
		_, err = d.Scheduler.DeleteScheduleGroup(ctx, &scheduler.DeleteScheduleGroupInput{Name: awssdk.String(TeardownScheduleGroup)})
		note("schedule group "+TeardownScheduleGroup, err)
	}
	_, err = d.IAM.DeleteRolePolicy(ctx, &iam.DeleteRolePolicyInput{
		RoleName: awssdk.String(TeardownInvokeRoleName), PolicyName: awssdk.String(TeardownInvokePolicyName),
	})
	note("role policy "+TeardownInvokePolicyName, err)
	_, err = d.IAM.DeleteRole(ctx, &iam.DeleteRoleInput{RoleName: awssdk.String(TeardownInvokeRoleName)})
	note("role "+TeardownInvokeRoleName, err)

	// The log group after the function, so nothing can invoke it and have
	// Lambda recreate the group (unretained) behind us.
	switch {
	case opts.KeepLogs:
		removed = append(removed, fmt.Sprintf("kept log group %s (--keep-logs)", LogGroupName()))
	case d.Logs == nil:
		removed = append(removed, fmt.Sprintf("left log group %s (no CloudWatch Logs client)", LogGroupName()))
	default:
		_, err = d.Logs.DeleteLogGroup(ctx, &cwlogs.DeleteLogGroupInput{LogGroupName: awssdk.String(LogGroupName())})
		note("log group "+LogGroupName(), err)
	}

	// The bucket LAST: it is the only step whose failure should not stop the
	// rest, and the rest is what actually disarms the reaper. A teardown that
	// refused to remove the function because a bucket tag was missing would be
	// the wrong trade.
	switch {
	case opts.Bucket == "":
		// Nothing asked for.
	case opts.KeepArtifacts:
		removed = append(removed, fmt.Sprintf("kept artifact bucket %s (--keep-artifacts)", opts.Bucket))
	default:
		acts, berr := d.removeArtifactBucket(ctx, opts.Bucket, opts.ForceArtifacts)
		removed = append(removed, acts...)
		if berr != nil && firstErr == nil {
			firstErr = berr
		}
	}

	return removed, firstErr
}

func isNotFound(err error) bool {
	var iamNF *iamtypes.NoSuchEntityException
	var lamNF *lambdatypes.ResourceNotFoundException
	var ebNF *ebtypes.ResourceNotFoundException
	var logsNF *cwtypes.ResourceNotFoundException
	var schedNF *schedulertypes.ResourceNotFoundException
	return errors.As(err, &iamNF) || errors.As(err, &lamNF) || errors.As(err, &ebNF) || errors.As(err, &logsNF) ||
		errors.As(err, &schedNF)
}

// putRule is PutRule, retried once without the tags when it is refused as
// AccessDenied: tagging a rule also needs events:TagResource, and a reaper
// whose rule is untagged still runs (#1652).
//
// PutRule writes Tags only when it creates the rule; updating an existing
// one ignores them. So a rule an older spawn created untagged stayed so
// through every upgrade (#1810), and once PutRule succeeds the rule is
// tagged as well (tagRule). Not after the untagged retry: that refusal was
// events:TagResource itself.
func (d *Deployer) putRule(ctx context.Context, in *eventbridge.PutRuleInput, opts Options) error {
	out, err := d.Events.PutRule(ctx, in)
	if err == nil {
		name := awssdk.ToString(in.Name)
		arn := ""
		if out != nil {
			arn = awssdk.ToString(out.RuleArn)
		}
		if arn == "" {
			arn = ruleARN(opts.Region, opts.AccountID, name)
		}
		d.tagRule(ctx, name, arn, in.Tags)
		return nil
	}
	var apiErr smithy.APIError
	if len(in.Tags) == 0 || !errors.As(err, &apiErr) || !strings.Contains(apiErr.ErrorCode(), "AccessDenied") {
		return err
	}
	untagged := *in
	untagged.Tags = nil
	if _, uerr := d.Events.PutRule(ctx, &untagged); uerr != nil {
		return uerr
	}
	fmt.Fprintf(os.Stderr, "⚠️  reaperdeploy: rule %s was created without the spore-host:* tags (%v) (#1652)\n", awssdk.ToString(in.Name), err)
	return nil
}

// tagRule writes tags on the existing rule name (at arn), keeping the first
// stamp it has (retag). Best-effort, like the role's (#1652): a failure
// warns, and the rule invokes the reaper untagged, as before.
func (d *Deployer) tagRule(ctx context.Context, name, arn string, tags []ebtypes.Tag) {
	if len(tags) == 0 {
		return
	}
	cur, err := d.Events.ListTagsForResource(ctx, &eventbridge.ListTagsForResourceInput{ResourceARN: awssdk.String(arn)})
	if err == nil {
		var existing []ebtypes.Tag
		if cur != nil {
			existing = cur.Tags
		}
		if add := retag(ebTagMap(tags), ebTagMap(existing)); add != nil {
			_, err = d.Events.TagResource(ctx, &eventbridge.TagResourceInput{ResourceARN: awssdk.String(arn), Tags: ebTagList(add)})
		}
	}
	if err != nil {
		warnUntagged("rule", name, err)
	}
}

// tagLogGroup writes t on the existing log group at arn, keeping the first
// stamp it has (retag). Best-effort, like tagRule.
func (d *Deployer) tagLogGroup(ctx context.Context, arn string, t map[string]string) {
	cur, err := d.Logs.ListTagsForResource(ctx, &cwlogs.ListTagsForResourceInput{ResourceArn: awssdk.String(arn)})
	if err == nil {
		var existing map[string]string
		if cur != nil {
			existing = cur.Tags
		}
		if add := retag(t, existing); add != nil {
			_, err = d.Logs.TagResource(ctx, &cwlogs.TagResourceInput{ResourceArn: awssdk.String(arn), Tags: add})
		}
	}
	if err != nil {
		warnUntagged("log group", LogGroupName(), err)
	}
}

// retag is what to write on an existing resource that has existing and
// should have want: want with existing's first stamp (keepFirstStamp), or
// nil when existing already has all of it. A stamp that could not be read
// is never overwritten: the callers write nothing when the read fails.
func retag(want, existing map[string]string) map[string]string {
	want = keepFirstStamp(want, existing)
	for k, v := range want {
		if cur, ok := existing[k]; !ok || cur != v {
			return want
		}
	}
	return nil
}

// warnUntagged says an existing resource of the reaper's was not tagged. It
// still works and keeps the tags it had; an untagged one is foreign in
// `spawn footprint` (spawn#1658), which no teardown deletes.
func warnUntagged(kind, name string, err error) {
	fmt.Fprintf(os.Stderr, "⚠️  reaperdeploy: could not tag %s %s (%v); it works as before and keeps the tags it had "+
		"(an untagged one is foreign in `spawn footprint`, not spawn's) (#1810)\n", kind, name, err)
}

// ruleTags are an EventBridge rule's tags: the function's, without the
// artifact bucket.
func ruleTags(opts Options) []ebtypes.Tag {
	return ebTagList(scopedTags(opts.Version, opts.Region))
}

// ebTagList is t as EventBridge tags, sorted by key.
func ebTagList(t map[string]string) []ebtypes.Tag {
	out := make([]ebtypes.Tag, 0, len(t))
	keys := make([]string, 0, len(t))
	for k := range t {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		out = append(out, ebtypes.Tag{Key: awssdk.String(k), Value: awssdk.String(t[k])})
	}
	return out
}

// ebTagMap is EventBridge tags as a map.
func ebTagMap(tags []ebtypes.Tag) map[string]string {
	out := make(map[string]string, len(tags))
	for _, t := range tags {
		out[awssdk.ToString(t.Key)] = awssdk.ToString(t.Value)
	}
	return out
}

// roleTagger is TagRole, asserted on the IAM client: *iam.Client has it, and
// a test fake without it skips the converge.
type roleTagger interface {
	TagRole(context.Context, *iam.TagRoleInput, ...func(*iam.Options)) (*iam.TagRoleOutput, error)
}

// convergeRoleTags adds to the existing execution role the spore.host tags it
// lacks (sporetags.Converge never changes one it has).
func (d *Deployer) convergeRoleTags(ctx context.Context, existing []iamtypes.Tag, version string) {
	desired := map[string]string{}
	for k, v := range scopedTags(version, sporetags.ScopeGlobal) {
		if strings.HasPrefix(k, "spore-host:") {
			desired[k] = v
		}
	}
	add := sporetags.Converge(iamtags.ToMap(existing), desired)
	t, ok := d.IAM.(roleTagger)
	if len(add) == 0 || !ok {
		return
	}
	if _, err := t.TagRole(ctx, &iam.TagRoleInput{RoleName: awssdk.String(RoleName), Tags: iamtags.FromMap(add)}); err != nil {
		fmt.Fprintf(os.Stderr, "⚠️  reaperdeploy: could not add the spore-host:* tags to role %s (%v); it works as before (#1652)\n", RoleName, err)
	}
}

func iamTags(version string) []iamtypes.Tag {
	return iamtags.FromMap(scopedTags(version, sporetags.ScopeGlobal))
}

func actionWord(created bool, kind, name string) string {
	if created {
		return "created " + kind + " " + name
	}
	return "converged " + kind + " " + name
}

func firstBytes(b []byte, n int) string {
	if len(b) < n {
		n = len(b)
	}
	return string(b[:n])
}

// New builds a Deployer with real AWS clients.
//
// It exists so cmd/ never constructs an SDK client itself: cmd is meant to be a thin
// CLI layer that delegates AWS work to pkg/ (#326/#327), and TestNoNewAWSSDKImportsInCmd
// enforces it. Writing this constructor was the right answer to that gate; adding four
// services to its allowlist would have been the wrong one.
func New(cfg awssdk.Config) *Deployer {
	return &Deployer{
		IAM:    iam.NewFromConfig(cfg),
		Lambda: lambda.NewFromConfig(cfg),
		Events: eventbridge.NewFromConfig(cfg),
		S3:     s3.NewFromConfig(cfg),
		Logs:   cwlogs.NewFromConfig(cfg),
		Config: cfg,

		Scheduler: scheduler.NewFromConfig(cfg),
	}
}

// calqueIdleSettings reads calque's switch (REAPER_CALQUE_IDLE) from a
// reaper's environment the way the reaper does: report for anything but
// reap (reaperconfig.ParseCalqueMode), and for a reap that is not confirmed
// (reaperconfig.ConfirmedMode).
func calqueIdleSettings(env map[string]string) string {
	mode, ok := reaperconfig.ParseCalqueMode(env[reaperconfig.EnvCalqueIdle])
	if !ok {
		mode = reaperconfig.ModeReport
	}
	return reaperconfig.ConfirmedMode(mode, env[reaperconfig.EnvCalqueIdleReapConfirmed])
}

// selfRemovalSettings reads the self-removal's switch (REAPER_SELF_REMOVAL)
// from a reaper's environment the way the reaper does: report for an unset
// or unrecognised value, and for a reap that is not confirmed
// (reaperconfig.ConfirmedMode).
func selfRemovalSettings(env map[string]string) string {
	mode, ok := reaperconfig.ParseMode(env[reaperconfig.EnvSelfRemoval])
	if !ok {
		mode = reaperconfig.ModeReport
	}
	return reaperconfig.ConfirmedMode(mode, env[reaperconfig.EnvSelfRemovalReapConfirmed])
}

// accountIdleSettings reads the account-idle sweep's settings from a reaper's
// environment the way the reaper does: an unset or unrecognised mode is
// report, and so is a reap that is not confirmed (reaperconfig.ConfirmedMode);
// an unset or unparseable grace is the default.
func accountIdleSettings(env map[string]string) (string, time.Duration) {
	mode, ok := reaperconfig.ParseMode(env[reaperconfig.EnvAccountIdle])
	if !ok {
		mode = reaperconfig.ModeReport
	}
	mode = reaperconfig.ConfirmedMode(mode, env[reaperconfig.EnvAccountIdleReapConfirmed])
	grace, err := reaperconfig.ParseAccountIdleGrace(env[reaperconfig.EnvAccountIdleGrace])
	if err != nil {
		grace = reaperconfig.DefaultAccountIdleGrace
	}
	return mode, grace
}
