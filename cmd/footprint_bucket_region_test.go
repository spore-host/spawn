package cmd

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	sdkaws "github.com/aws/aws-sdk-go-v2/aws"
	awsmiddleware "github.com/aws/aws-sdk-go-v2/aws/middleware"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	ec2types "github.com/aws/aws-sdk-go-v2/service/ec2/types"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	s3types "github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/aws/aws-sdk-go-v2/service/sts"
	"github.com/spore-host/libs/footprint"
	"github.com/spore-host/libs/tags"
	"github.com/spore-host/libs/tags/s3tags"

	"github.com/spore-host/spawn/internal/sdkanswer"
	"github.com/spore-host/spawn/pkg/aws"
	"github.com/spore-host/spawn/pkg/footprintadopt"
	fs "github.com/spore-host/spawn/pkg/footprintspawn"
)

// spawn#1818, the issue's own case: `spawn footprint --adopt --only <the
// bucket's ARN> --yes` where the self-hosted reaper's default-named artifact
// bucket is in us-west-2 and the credentials default to us-east-1. The
// footprint takes the bucket's region from the bucket listing (S3 names it
// only to a ListBuckets that carries a parameter), so the bucket is
// foreign residue (spawn#1658) rather than region-unknown user data, and adopt
// re-reads and tags it in us-west-2, scoped to us-west-2. A bucket call sent
// to another region is answered as S3 does, with a redirect.
func TestFootprintAdoptTagsTheReaperBucketInItsRegion(t *testing.T) {
	ctx := context.Background()
	bucket := fs.ReaperArtifactBucketName(adoptAcct, "us-west-2")
	arn := "arn:aws:s3:::" + bucket
	var live map[string]string // nil: no tag set
	var tagCalls []string
	cfg := sdkanswer.ConfigContext("us-east-1", func(ctx context.Context, service, op string, in any) (any, error) {
		region := awsmiddleware.GetRegion(ctx)
		switch service + "." + op {
		case "STS.GetCallerIdentity":
			return &sts.GetCallerIdentityOutput{Account: sdkaws.String(adoptAcct), Arn: sdkaws.String("arn:aws:iam::" + adoptAcct + ":user/u")}, nil
		case "EC2.DescribeRegions":
			return &ec2.DescribeRegionsOutput{Regions: []ec2types.Region{{RegionName: sdkaws.String("us-west-2")}}}, nil
		case "S3.ListBuckets":
			l := in.(*s3.ListBucketsInput)
			b := s3types.Bucket{Name: sdkaws.String(bucket)}
			if l.MaxBuckets != nil || l.Prefix != nil || l.BucketRegion != nil || l.ContinuationToken != nil {
				b.BucketRegion = sdkaws.String("us-west-2")
			}
			return &s3.ListBucketsOutput{Buckets: []s3types.Bucket{b}}, nil
		case "S3.HeadBucket":
			return nil, sdkanswer.Err("UnexpectedCall HeadBucket: the listing names the region")
		case "S3.GetBucketTagging", "S3.PutBucketTagging":
			tagCalls = append(tagCalls, op+" "+region)
			switch {
			case region != "us-west-2":
				return nil, sdkanswer.Err("PermanentRedirect")
			case op == "PutBucketTagging":
				live = s3tags.ToMap(in.(*s3.PutBucketTaggingInput).Tagging.TagSet)
				return nil, nil
			case live == nil:
				return nil, sdkanswer.Err("NoSuchTagSet")
			}
			return &s3.GetBucketTaggingOutput{TagSet: s3tags.FromMap(live)}, nil
		}
		return nil, nil
	})
	client := aws.NewClientFromConfig(cfg)

	rep, full, gaps := gatherFootprintReport(ctx, client, []string{"us-west-2"})
	i := slices.IndexFunc(full.Resources, func(r footprint.Resource) bool { return r.ARN == arn })
	if i < 0 {
		t.Fatalf("%s is not in the footprint", bucket)
	}
	if r := full.Resources[i]; r.Region != "us-west-2" || r.Class != footprint.ClassResidue || r.Ownership != footprint.OwnershipForeign {
		t.Fatalf("%s: region %q, %s %s (%s); want us-west-2, foreign residue", bucket, r.Region, r.Ownership, r.Class, r.Reason)
	}

	var out strings.Builder
	now := time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)
	if err := adoptFootprint(ctx, &out, full, gaps, createdByARN(rep), footprintadopt.New(client.Config(), full.Account),
		[]string{arn}, true, now); err != nil {
		t.Fatalf("adopt: %v\n%s", err, out.String())
	}
	if live[tags.ManagedBy] != "spawn" || live[tags.Scope] != "us-west-2" {
		t.Errorf("the bucket's tags after adopt: %v; want managed-by=spawn, scope us-west-2", live)
	}
	// The footprint's read, adopt's re-read, and its write: all in us-west-2.
	if want := []string{"GetBucketTagging us-west-2", "GetBucketTagging us-west-2", "PutBucketTagging us-west-2"}; !slices.Equal(tagCalls, want) {
		t.Errorf("bucket tag calls %v, want %v", tagCalls, want)
	}
}
