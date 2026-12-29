// The spore.host tags (libs/tags) on what spawn creates (#1652). See
// pkg/sporetags for the keys and the precedence rule.

package aws

import (
	"context"
	"errors"
	"fmt"
	"os"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	ec2types "github.com/aws/aws-sdk-go-v2/service/ec2/types"
	"github.com/aws/aws-sdk-go-v2/service/iam"
	iamtypes "github.com/aws/aws-sdk-go-v2/service/iam/types"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	s3types "github.com/aws/aws-sdk-go-v2/service/s3/types"
	libtags "github.com/spore-host/libs/tags"
	"github.com/spore-host/libs/tags/iamtags"
	"github.com/spore-host/libs/tags/s3tags"

	"github.com/spore-host/spawn/pkg/instancerole"
	"github.com/spore-host/spawn/pkg/sporetags"
)

// recordCallerUserID keeps the caller's UserId from a GetCallerIdentity spawn
// made anyway, for spore-host:owner.
func (c *Client) recordCallerUserID(id *string) {
	if v := aws.ToString(id); v != "" {
		c.callerUserID.Store("id", v)
	}
}

// ownerTag is the spore-host:owner value for what this client creates: the
// caller's aws:userid when an earlier STS call recorded it, else "" (the tag
// is then left out rather than paid for with another call).
func (c *Client) ownerTag() string {
	if v, ok := c.callerUserID.Load("id"); ok {
		return v.(string)
	}
	return ""
}

// sporeTags is the spore.host tag set for a resource this client creates now
// in scope (a region, or sporetags.ScopeGlobal for IAM).
func (c *Client) sporeTags(scope string) map[string]string {
	return sporetags.For(scope, c.ownerTag())
}

// appendMissingTags appends to ts each key of m that ts does not already
// carry, in key order: the keys already in ts (spawn's own, and a caller's)
// win. This is how the spore-host:* set joins an EC2 tag list without
// replacing a caller-supplied spore-host:managed-by.
func appendMissingTags(ts []ec2types.Tag, m map[string]string) []ec2types.Tag {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		ts = appendTagUnique(ts, k, m[k])
	}
	return ts
}

// tagWarned holds the tagging operations a warning has been printed for, so a
// launch that converges several resources without the permission says so once.
var tagWarned sync.Map

// warnTagging reports, once per operation, that a resource could not be given
// the spore.host tags. It never fails the caller: the resource works without
// them, and is only invisible to leave-no-trace cleanup until a later run
// with the permission tags it.
var warnTagging = func(op, what string, err error) {
	if _, dup := tagWarned.LoadOrStore(op, true); dup {
		return
	}
	fmt.Fprintf(os.Stderr, "⚠️  could not tag %s with the spore-host:* tags (%s: %v); it works as before, but "+
		"leave-no-trace cleanup will not find it until a run allowed %s tags it (#1652)\n", what, op, err, op)
}

// warnConverge is warnTagging for a converge (tagging a resource that
// exists), except that an AccessDenied is not reported: the converge is
// opportunistic and runs on every use, so a principal that may not tag (the
// documented user baseline grants no iam:TagPolicy, for one) would see the
// warning on every launch for a resource that works the same either way. The
// create that left the resource untagged warned once already.
func warnConverge(op, what string, err error) {
	if IsAccessDenied(err) {
		return
	}
	warnTagging(op, what, err)
}

// The IAM tagging calls used to converge an existing resource's tags. They
// are optional interfaces, asserted on the IAM client a function was given:
// *iam.Client has them all, and a test fake that does not skips the converge.
type (
	roleTagger interface {
		TagRole(context.Context, *iam.TagRoleInput, ...func(*iam.Options)) (*iam.TagRoleOutput, error)
	}
	profileTagger interface {
		TagInstanceProfile(context.Context, *iam.TagInstanceProfileInput, ...func(*iam.Options)) (*iam.TagInstanceProfileOutput, error)
	}
	policyTagger interface {
		TagPolicy(context.Context, *iam.TagPolicyInput, ...func(*iam.Options)) (*iam.TagPolicyOutput, error)
	}
)

// ownedBySporeHost reports whether an IAM role or instance profile spawn found
// carries spore.host's ownership: spore-host:managed-by naming any tool, or
// spawn's legacy spawn:managed=true, which spawn's IAM code stamps on what it
// creates for itself (and, before #1800, for other tools too). Converging the spore-host:* tags onto a found resource
// that carries neither would claim for spore.host something it did not
// create, a role a caller named (#1780), so CreateOrGetInstanceProfile adds
// them only where this holds. spawn's fixed-name roles converge regardless
// (SetupSporedIAMRole, EnsureSweepCrossAccountRole,
// EnsureImportInfrastructure): no caller names them.
func ownedBySporeHost(tags []iamtypes.Tag) bool {
	m := iamtags.ToMap(tags)
	return m[libtags.ManagedBy] != "" || m["spawn:managed"] == "true"
}

// convergeRoleTags adds to the existing role the desired keys it lacks
// (sporetags.Converge: nothing it carries is changed). Best-effort.
func convergeRoleTags(ctx context.Context, api any, role string, existing []iamtypes.Tag, desired map[string]string) {
	add := sporetags.Converge(iamtags.ToMap(existing), desired)
	t, ok := api.(roleTagger)
	if len(add) == 0 || !ok {
		return
	}
	if _, err := t.TagRole(ctx, &iam.TagRoleInput{RoleName: aws.String(role), Tags: iamtags.FromMap(add)}); err != nil {
		warnConverge("iam:TagRole", "IAM role "+role, err)
	}
}

// convergeProfileTags is convergeRoleTags for an instance profile.
func convergeProfileTags(ctx context.Context, api any, profile string, existing []iamtypes.Tag, desired map[string]string) {
	add := sporetags.Converge(iamtags.ToMap(existing), desired)
	t, ok := api.(profileTagger)
	if len(add) == 0 || !ok {
		return
	}
	if _, err := t.TagInstanceProfile(ctx, &iam.TagInstanceProfileInput{InstanceProfileName: aws.String(profile), Tags: iamtags.FromMap(add)}); err != nil {
		warnConverge("iam:TagInstanceProfile", "instance profile "+profile, err)
	}
}

// stampLastLaunch writes instancerole.LastLaunchTagKey=launched on the
// existing per-task instance profile a launch is reusing (spawn#1739), which
// teardown's grace for the profile counts from. It is best-effort, as the
// converge is: the profile works the same without it, so a launch is not
// failed for it. IAM's ConcurrentModification is not waited out: another tag
// write on this profile is in flight, in practice a concurrent launch writing
// the same stamp, and a fan-out of launches (#648) would otherwise queue
// behind each other here. LimitExceeded, which retryIAM takes for success
// (isAlreadyExists), is a profile at IAM's 50-tag limit that did not take the
// stamp, so it is warned about.
func stampLastLaunch(ctx context.Context, api profileTagger, profile, launched string) {
	if err := writeLastLaunch(ctx, api, profile, launched); err != nil {
		warnStamp(profile, err)
	}
}

// writeLastLaunch is stampLastLaunch's write, returning what it could not
// write instead of warning: the one TagInstanceProfile that a launch and
// StampLastLaunch share. It retries throttling as retryIAM does, in a loop
// of its own rather than as a func value passed to retryIAM: the call graph
// internal/iamcoverage builds joins every func value retryIAM is passed, so
// `spawn schedule resume`, which reaches this write and no other IAM write,
// would be listed as needing iam:CreateRole and the rest of a launch's IAM.
func writeLastLaunch(ctx context.Context, api profileTagger, profile, launched string) error {
	in := &iam.TagInstanceProfileInput{InstanceProfileName: aws.String(profile),
		Tags: iamtags.FromMap(map[string]string{instancerole.LastLaunchTagKey: launched})}
	var err error
	for attempt := 0; attempt < 5; attempt++ {
		_, err = api.TagInstanceProfile(ctx, in)
		switch {
		case err == nil || isConcurrentModification(err):
			return nil
		case isLimitExceeded(err) || !isThrottle(err):
			return err
		}
		time.Sleep(time.Duration(attempt+1) * 500 * time.Millisecond)
	}
	return err
}

// LastLaunchStampAPI is the IAM slice StampLastLaunch uses: it reads each
// profile's tags, then writes the stamp. *iam.Client satisfies it.
type LastLaunchStampAPI interface {
	GetInstanceProfile(ctx context.Context, in *iam.GetInstanceProfileInput, optFns ...func(*iam.Options)) (*iam.GetInstanceProfileOutput, error)
	TagInstanceProfile(ctx context.Context, in *iam.TagInstanceProfileInput, optFns ...func(*iam.Options)) (*iam.TagInstanceProfileOutput, error)
}

// NewLastLaunchStampIAM is the IAM client StampLastLaunch takes, from cfg:
// credentials for the account the profiles are in.
func NewLastLaunchStampIAM(cfg aws.Config) LastLaunchStampAPI { return iam.NewFromConfig(cfg) }

// StampLastLaunch writes instancerole.LastLaunchTagKey, the time now, on each
// of names that is spawn's own per-task instance profile. It is the stamp a
// launch writes on a profile it reuses (stampLastLaunch, spawn#1739), for a
// caller that names profiles something will launch with later: `spawn
// schedule create` and `spawn schedule resume` call it before they write the
// schedule's record (spawn#1802). The instance-role sweep reads the
// schedules once, before it deletes, so a schedule written after that read
// does not keep its role. The stamp does: each role's re-check reads it
// from the profile and keeps the pair for instancerole.Grace.
//
// Only spawn's own per-task profiles are stamped, the ones a launch stamps
// and a sweep or teardown may delete:
//   - a name outside instancerole.NamePrefix is passed over with no call
//     (instancerole.IsCandidate). That covers spored-instance-profile and
//     spawnd-role, which no sweep deletes;
//   - a profile whose tags carry no spore.host ownership (ownedBySporeHost),
//     or whose spore-host:managed-by names another tool
//     (sporetags.OtherOwner, spawn#1800), is read and not written. Neither
//     is spawn's, and the role sweep never deletes either.
//
// names may hold ARNs and repeats; each profile is stamped once. It never
// fails its caller, which goes on without the stamp, as a launch does. It
// returns the profiles it stamped, sorted, and why each of the others it
// would have stamped was not: its read or its write failed, or it does not
// exist.
func StampLastLaunch(ctx context.Context, api LastLaunchStampAPI, names []string) (stamped []string, failed map[string]error) {
	launched := instancerole.FormatLastLaunch(tagClock())
	seen := map[string]bool{}
	for _, raw := range names {
		name := strings.TrimSpace(instancerole.ProfileNameFromARN(strings.TrimSpace(raw)))
		if seen[name] || !instancerole.IsCandidate(name) {
			continue
		}
		seen[name] = true
		// The SDK's own retryer covers a throttled read; retryIAM is not used,
		// for the reason writeLastLaunch gives.
		got, err := api.GetInstanceProfile(ctx, &iam.GetInstanceProfileInput{InstanceProfileName: aws.String(name)})
		switch {
		case err != nil:
			err = fmt.Errorf("iam:GetInstanceProfile: %w", err)
		case got == nil || got.InstanceProfile == nil:
			err = errors.New("iam:GetInstanceProfile: empty response")
		default:
			tags := got.InstanceProfile.Tags
			if _, other := sporetags.OtherOwner(iamtags.ToMap(tags)); other || !ownedBySporeHost(tags) {
				continue
			}
			if err = writeLastLaunch(ctx, api, name, launched); err != nil {
				err = fmt.Errorf("iam:TagInstanceProfile: %w", err)
			}
		}
		if err != nil {
			if failed == nil {
				failed = map[string]error{}
			}
			failed[name] = err
			continue
		}
		stamped = append(stamped, name)
	}
	sort.Strings(stamped)
	return stamped, failed
}

// stampWarned is set once warnStamp has printed.
var stampWarned sync.Once

// warnStamp reports, once, that a launch could not stamp the profile it
// reuses. Unlike warnConverge it reports an AccessDenied too: a principal
// that may not tag the profile leaves its stamp behind every launch, and
// that is worth knowing once.
var warnStamp = func(profile string, err error) {
	stampWarned.Do(func() {
		fmt.Fprintf(os.Stderr, "⚠️  could not record this launch on instance profile %s (iam:TagInstanceProfile: %v); "+
			"the launch goes on, but teardown judges the profile by its previous %s, if it has one (#1739)\n",
			profile, err, instancerole.LastLaunchTagKey)
	})
}

// convergePolicyTags is convergeRoleTags for a managed policy.
func convergePolicyTags(ctx context.Context, api any, arn string, existing []iamtypes.Tag, desired map[string]string) {
	add := sporetags.Converge(iamtags.ToMap(existing), desired)
	t, ok := api.(policyTagger)
	if len(add) == 0 || !ok {
		return
	}
	if _, err := t.TagPolicy(ctx, &iam.TagPolicyInput{PolicyArn: aws.String(arn), Tags: iamtags.FromMap(add)}); err != nil {
		warnConverge("iam:TagPolicy", "managed policy "+arn, err)
	}
}

// createPolicyTagged is CreatePolicy with in's tags, and once more without
// them when IAM refuses the tagged call as AccessDenied: a principal granted
// iam:CreatePolicy but not iam:TagPolicy, which tag-on-create also needs,
// still gets the policy, untagged and warned about, rather than losing it.
func createPolicyTagged(ctx context.Context, create func(*iam.CreatePolicyInput) error, in *iam.CreatePolicyInput) error {
	err := create(in)
	if err == nil || len(in.Tags) == 0 || !IsAccessDenied(err) {
		return err
	}
	untagged := *in
	untagged.Tags = nil
	if uerr := create(&untagged); uerr != nil {
		return uerr
	}
	warnTagging("iam:TagPolicy", "managed policy "+aws.ToString(in.PolicyName), err)
	return nil
}

// appendMissingS3Tags is appendMissingTags for S3 tags.
func appendMissingS3Tags(ts []s3types.Tag, m map[string]string) []s3types.Tag {
	have := make(map[string]bool, len(ts))
	for _, t := range ts {
		have[aws.ToString(t.Key)] = true
	}
	for _, t := range s3tags.FromMap(m) {
		if !have[aws.ToString(t.Key)] {
			ts = append(ts, t)
		}
	}
	return ts
}

// bucketTagAPI is the S3 slice convergeBucketTags uses.
type bucketTagAPI interface {
	GetBucketTagging(context.Context, *s3.GetBucketTaggingInput, ...func(*s3.Options)) (*s3.GetBucketTaggingOutput, error)
	PutBucketTagging(context.Context, *s3.PutBucketTaggingInput, ...func(*s3.Options)) (*s3.PutBucketTaggingOutput, error)
}

// convergeBucketTags adds to an existing bucket that spawn made (it carries
// spawn:managed=true) the desired tags it lacks, keeping every tag it has.
// PutBucketTagging replaces the whole set, so the write is the bucket's tags
// plus the additions. A bucket spawn did not make is left alone, and so is
// any failure: the bucket works untagged. owner, when set, is the expected
// bucket owner.
func convergeBucketTags(ctx context.Context, api bucketTagAPI, bucket, owner string, desired map[string]string) {
	var exp *string
	if owner != "" {
		exp = aws.String(owner)
	}
	got, err := api.GetBucketTagging(ctx, &s3.GetBucketTaggingInput{Bucket: aws.String(bucket), ExpectedBucketOwner: exp})
	if err != nil {
		return
	}
	existing := s3tags.ToMap(got.TagSet)
	add := sporetags.Converge(existing, desired)
	if existing["spawn:managed"] != "true" || len(add) == 0 {
		return
	}
	if _, err := api.PutBucketTagging(ctx, &s3.PutBucketTaggingInput{Bucket: aws.String(bucket), ExpectedBucketOwner: exp,
		Tagging: &s3types.Tagging{TagSet: appendMissingS3Tags(got.TagSet, add)}}); err != nil {
		warnConverge("s3:PutBucketTagging", "S3 bucket "+bucket, err)
	}
}
