package footprintadopt

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	"github.com/aws/aws-sdk-go-v2/service/iam"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/sqs"
	"github.com/aws/smithy-go"
	"github.com/spore-host/libs/footprint"
	"github.com/spore-host/libs/tags/ec2tags"
	"github.com/spore-host/libs/tags/iamtags"
	"github.com/spore-host/libs/tags/s3tags"

	fs "github.com/spore-host/spawn/pkg/footprintspawn"
)

// New returns adopt's taggers over cfg's credentials, for account: one per
// type a candidate can be (a type footprintspawn.Patterns registers names
// for, spawn#1658) that takes tags. Each re-reads with the type's own
// describe or list-tags call and writes with its own tag call:
//
//	AWS::EC2::Volume, SecurityGroup, KeyPair,     the type's Describe*;
//	PlacementGroup, EIP                           ec2:CreateTags
//	AWS::IAM::Role                                GetRole; TagRole
//	AWS::IAM::InstanceProfile                     GetInstanceProfile; TagInstanceProfile
//	AWS::IAM::ManagedPolicy                       GetPolicy; TagPolicy
//	AWS::S3::Bucket                               GetBucketTagging; PutBucketTagging,
//	                                              the bucket's tags and the new ones
//	AWS::SQS::Queue                               GetQueueUrl, ListQueueTags; TagQueue
//
// The types in Refused have none.
func New(cfg aws.Config, account string) ByType {
	c := &clients{cfg: cfg, account: account}
	ec := func(read func(context.Context, footprint.Resource) (Live, error)) Tagger {
		return typed{read: read, write: c.writeEC2}
	}
	return ByType{
		fs.TypeVolume:          ec(c.readVolume),
		fs.TypeSecurityGroup:   ec(c.readSecurityGroup),
		fs.TypeKeyPair:         ec(c.readKeyPair),
		fs.TypePlacementGroup:  ec(c.readPlacementGroup),
		fs.TypeEIP:             ec(c.readEIP),
		fs.TypeRole:            typed{read: c.readRole, write: c.writeRole},
		fs.TypeInstanceProfile: typed{read: c.readProfile, write: c.writeProfile},
		fs.TypeManagedPolicy:   typed{read: c.readPolicy, write: c.writePolicy},
		fs.TypeBucket:          typed{read: c.readBucket, write: c.writeBucket},
		fs.TypeQueue:           typed{read: c.readQueue, write: c.writeQueue},
	}
}

// typed is a Tagger from a read and a write.
type typed struct {
	read  func(ctx context.Context, r footprint.Resource) (Live, error)
	write func(ctx context.Context, r footprint.Resource, live Live, add map[string]string) error
}

func (t typed) Read(ctx context.Context, r footprint.Resource) (Live, error) { return t.read(ctx, r) }

func (t typed) Write(ctx context.Context, r footprint.Resource, live Live, add map[string]string) error {
	return t.write(ctx, r, live, add)
}

type clients struct {
	cfg     aws.Config
	account string
}

// regional is cfg in r's region; IAM and other account-wide rows keep cfg's.
func (c *clients) regional(r footprint.Resource) aws.Config {
	out := c.cfg.Copy()
	if r.Region != "" && r.Region != fs.RegionGlobal {
		out.Region = r.Region
	}
	return out
}

// idOf is the id an ARN ends in.
func idOf(arn string) string { return arn[strings.LastIndex(arn, "/")+1:] }

// hasCode reports whether err is an API error with one of codes.
func hasCode(err error, codes ...string) bool {
	var api smithy.APIError
	if !errors.As(err, &api) {
		return false
	}
	for _, c := range codes {
		if api.ErrorCode() == c {
			return true
		}
	}
	return false
}

var gone = Live{Gone: true}

func timeOf(t *time.Time) time.Time {
	if t == nil {
		return time.Time{}
	}
	return *t
}

// --- EC2 ---------------------------------------------------------------------

func (c *clients) ec2(r footprint.Resource) *ec2.Client { return ec2.NewFromConfig(c.regional(r)) }

func (c *clients) readVolume(ctx context.Context, r footprint.Resource) (Live, error) {
	out, err := c.ec2(r).DescribeVolumes(ctx, &ec2.DescribeVolumesInput{VolumeIds: []string{idOf(r.ARN)}})
	switch {
	case hasCode(err, "InvalidVolume.NotFound"):
		return gone, nil
	case err != nil:
		return Live{}, err
	case len(out.Volumes) == 0:
		return gone, nil
	}
	v := out.Volumes[0]
	return Live{Tags: ec2tags.ToMap(v.Tags), Created: timeOf(v.CreateTime), handle: aws.ToString(v.VolumeId)}, nil
}

func (c *clients) readSecurityGroup(ctx context.Context, r footprint.Resource) (Live, error) {
	out, err := c.ec2(r).DescribeSecurityGroups(ctx, &ec2.DescribeSecurityGroupsInput{GroupIds: []string{idOf(r.ARN)}})
	switch {
	case hasCode(err, "InvalidGroup.NotFound"):
		return gone, nil
	case err != nil:
		return Live{}, err
	case len(out.SecurityGroups) == 0:
		return gone, nil
	}
	g := out.SecurityGroups[0]
	return Live{Tags: ec2tags.ToMap(g.Tags), handle: aws.ToString(g.GroupId)}, nil
}

func (c *clients) readKeyPair(ctx context.Context, r footprint.Resource) (Live, error) {
	out, err := c.ec2(r).DescribeKeyPairs(ctx, &ec2.DescribeKeyPairsInput{KeyPairIds: []string{idOf(r.ARN)}})
	switch {
	case hasCode(err, "InvalidKeyPair.NotFound"):
		return gone, nil
	case err != nil:
		return Live{}, err
	case len(out.KeyPairs) == 0:
		return gone, nil
	}
	k := out.KeyPairs[0]
	return Live{Tags: ec2tags.ToMap(k.Tags), Created: timeOf(k.CreateTime), handle: aws.ToString(k.KeyPairId)}, nil
}

// readPlacementGroup reads a placement group by its name (the footprint's ARN
// ends in it); CreateTags takes its id.
func (c *clients) readPlacementGroup(ctx context.Context, r footprint.Resource) (Live, error) {
	out, err := c.ec2(r).DescribePlacementGroups(ctx, &ec2.DescribePlacementGroupsInput{GroupNames: []string{r.Name}})
	switch {
	case hasCode(err, "InvalidPlacementGroup.Unknown"):
		return gone, nil
	case err != nil:
		return Live{}, err
	case len(out.PlacementGroups) == 0:
		return gone, nil
	}
	g := out.PlacementGroups[0]
	if aws.ToString(g.GroupId) == "" {
		return Live{}, fmt.Errorf("placement group %s: EC2 returned no group id to tag", r.Name)
	}
	return Live{Tags: ec2tags.ToMap(g.Tags), handle: aws.ToString(g.GroupId)}, nil
}

func (c *clients) readEIP(ctx context.Context, r footprint.Resource) (Live, error) {
	out, err := c.ec2(r).DescribeAddresses(ctx, &ec2.DescribeAddressesInput{AllocationIds: []string{idOf(r.ARN)}})
	switch {
	case hasCode(err, "InvalidAllocationID.NotFound"):
		return gone, nil
	case err != nil:
		return Live{}, err
	case len(out.Addresses) == 0:
		return gone, nil
	}
	a := out.Addresses[0]
	return Live{Tags: ec2tags.ToMap(a.Tags), handle: aws.ToString(a.AllocationId)}, nil
}

// writeEC2 is every EC2 type's write: CreateTags on the id the re-read
// returned.
func (c *clients) writeEC2(ctx context.Context, r footprint.Resource, live Live, add map[string]string) error {
	if live.handle == "" {
		return fmt.Errorf("%s: no EC2 id to tag", r.ARN)
	}
	_, err := c.ec2(r).CreateTags(ctx, &ec2.CreateTagsInput{Resources: []string{live.handle}, Tags: ec2tags.FromMap(add)})
	return err
}

// --- IAM ---------------------------------------------------------------------

func (c *clients) iam(r footprint.Resource) *iam.Client { return iam.NewFromConfig(c.regional(r)) }

func (c *clients) readRole(ctx context.Context, r footprint.Resource) (Live, error) {
	out, err := c.iam(r).GetRole(ctx, &iam.GetRoleInput{RoleName: aws.String(r.Name)})
	switch {
	case hasCode(err, "NoSuchEntity"):
		return gone, nil
	case err != nil:
		return Live{}, err
	case out.Role == nil:
		return Live{}, errors.New("iam:GetRole returned no role")
	}
	return Live{Tags: iamtags.ToMap(out.Role.Tags), Created: timeOf(out.Role.CreateDate)}, nil
}

func (c *clients) writeRole(ctx context.Context, r footprint.Resource, _ Live, add map[string]string) error {
	_, err := c.iam(r).TagRole(ctx, &iam.TagRoleInput{RoleName: aws.String(r.Name), Tags: iamtags.FromMap(add)})
	return err
}

func (c *clients) readProfile(ctx context.Context, r footprint.Resource) (Live, error) {
	out, err := c.iam(r).GetInstanceProfile(ctx, &iam.GetInstanceProfileInput{InstanceProfileName: aws.String(r.Name)})
	switch {
	case hasCode(err, "NoSuchEntity"):
		return gone, nil
	case err != nil:
		return Live{}, err
	case out.InstanceProfile == nil:
		return Live{}, errors.New("iam:GetInstanceProfile returned no instance profile")
	}
	return Live{Tags: iamtags.ToMap(out.InstanceProfile.Tags), Created: timeOf(out.InstanceProfile.CreateDate)}, nil
}

func (c *clients) writeProfile(ctx context.Context, r footprint.Resource, _ Live, add map[string]string) error {
	_, err := c.iam(r).TagInstanceProfile(ctx, &iam.TagInstanceProfileInput{InstanceProfileName: aws.String(r.Name), Tags: iamtags.FromMap(add)})
	return err
}

func (c *clients) readPolicy(ctx context.Context, r footprint.Resource) (Live, error) {
	out, err := c.iam(r).GetPolicy(ctx, &iam.GetPolicyInput{PolicyArn: aws.String(r.ARN)})
	switch {
	case hasCode(err, "NoSuchEntity"):
		return gone, nil
	case err != nil:
		return Live{}, err
	case out.Policy == nil:
		return Live{}, errors.New("iam:GetPolicy returned no policy")
	}
	return Live{Tags: iamtags.ToMap(out.Policy.Tags), Created: timeOf(out.Policy.CreateDate)}, nil
}

func (c *clients) writePolicy(ctx context.Context, r footprint.Resource, _ Live, add map[string]string) error {
	_, err := c.iam(r).TagPolicy(ctx, &iam.TagPolicyInput{PolicyArn: aws.String(r.ARN), Tags: iamtags.FromMap(add)})
	return err
}

// --- S3 ----------------------------------------------------------------------

func (c *clients) s3(r footprint.Resource) *s3.Client { return s3.NewFromConfig(c.regional(r)) }

// readBucket reads a bucket's tags as this account's (ExpectedBucketOwner).
// A bucket with no tags answers NoSuchTagSet.
func (c *clients) readBucket(ctx context.Context, r footprint.Resource) (Live, error) {
	out, err := c.s3(r).GetBucketTagging(ctx, &s3.GetBucketTaggingInput{Bucket: aws.String(r.Name), ExpectedBucketOwner: c.owner()})
	switch {
	case hasCode(err, "NoSuchBucket"):
		return gone, nil
	case hasCode(err, "NoSuchTagSet"):
		return Live{Tags: map[string]string{}}, nil
	case err != nil:
		return Live{}, err
	}
	live := Live{Tags: s3tags.ToMap(out.TagSet)}
	if sys := systemTags(live.Tags); len(sys) > 0 {
		live.Refused = fmt.Sprintf("it carries AWS system tags (%s), which S3's PutBucketTagging, replacing the whole set, "+
			"cannot write back: tag it by hand, with a call that adds tags rather than replacing them", strings.Join(sys, ", "))
	}
	return live, nil
}

// systemTags are the keys of t that AWS reserves (aws:...), such as the
// aws:cloudformation:* tags CloudFormation puts on what it made, sorted.
func systemTags(t map[string]string) []string {
	var out []string
	for _, k := range sortedKeys(t) {
		if strings.HasPrefix(strings.ToLower(k), "aws:") {
			out = append(out, k)
		}
	}
	return out
}

// writeBucket merges: PutBucketTagging replaces a bucket's whole tag set, so
// it writes the tags the re-read found and add together. A bucket carrying
// AWS system tags never reaches it (readBucket refuses it): S3 does not let
// a caller write those.
func (c *clients) writeBucket(ctx context.Context, r footprint.Resource, live Live, add map[string]string) error {
	merged := make(map[string]string, len(live.Tags)+len(add))
	for k, v := range live.Tags {
		merged[k] = v
	}
	for k, v := range add {
		if _, ok := merged[k]; !ok {
			merged[k] = v
		}
	}
	_, err := c.s3(r).PutBucketTagging(ctx, &s3.PutBucketTaggingInput{Bucket: aws.String(r.Name), ExpectedBucketOwner: c.owner(),
		Tagging: s3tags.Tagging(merged)})
	return err
}

func (c *clients) owner() *string {
	if c.account == "" {
		return nil
	}
	return aws.String(c.account)
}

// --- SQS ---------------------------------------------------------------------

func (c *clients) readQueue(ctx context.Context, r footprint.Resource) (Live, error) {
	q := sqs.NewFromConfig(c.regional(r))
	u, err := q.GetQueueUrl(ctx, &sqs.GetQueueUrlInput{QueueName: aws.String(r.Name), QueueOwnerAWSAccountId: c.owner()})
	switch {
	case hasCode(err, "AWS.SimpleQueueService.NonExistentQueue", "QueueDoesNotExist"):
		return gone, nil
	case err != nil:
		return Live{}, err
	}
	url := aws.ToString(u.QueueUrl)
	out, err := q.ListQueueTags(ctx, &sqs.ListQueueTagsInput{QueueUrl: aws.String(url)})
	switch {
	case hasCode(err, "AWS.SimpleQueueService.NonExistentQueue", "QueueDoesNotExist"):
		return gone, nil
	case err != nil:
		return Live{}, err
	}
	t := out.Tags
	if t == nil {
		t = map[string]string{}
	}
	return Live{Tags: t, handle: url}, nil
}

func (c *clients) writeQueue(ctx context.Context, r footprint.Resource, live Live, add map[string]string) error {
	_, err := sqs.NewFromConfig(c.regional(r)).TagQueue(ctx, &sqs.TagQueueInput{QueueUrl: aws.String(live.handle), Tags: add})
	return err
}
