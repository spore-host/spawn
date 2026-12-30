package aws

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	awsmiddleware "github.com/aws/aws-sdk-go-v2/aws/middleware"
	awshttp "github.com/aws/aws-sdk-go-v2/aws/transport/http"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	s3types "github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/aws/aws-sdk-go-v2/service/sts"
	"github.com/aws/smithy-go"
	smithyhttp "github.com/aws/smithy-go/transport/http"
	"github.com/spore-host/libs/footprint"

	"github.com/spore-host/spawn/internal/sdkanswer"
	fs "github.com/spore-host/spawn/pkg/footprintspawn"
)

// spawn#1818: every bucket the footprint lists gets its real region before
// it is classified, so the emptiness check and the class rules that need
// the region (the self-hosted reaper's default-named artifact bucket,
// spawn#1811) apply, and what reads or tags the bucket later does so in its
// region.

// s3World is an account's buckets as S3 answers for them, by name: the
// region each is in, its tags (none: NoSuchTagSet) and whether it holds an
// object. Like S3, its ListBuckets names each bucket's region only when the
// request carries a parameter (the SDK's types.Bucket.BucketRegion), and
// pages two at a time when one is sent; regionless never names one, as an
// endpoint that does not implement it. A call naming a bucket that is sent
// to another region's endpoint is answered as S3 does, with a 301.
type s3World struct {
	mu         sync.Mutex
	order      []string
	region     map[string]string
	tags       map[string]map[string]string
	objects    map[string]bool
	head       map[string]func() (*s3.HeadBucketOutput, error)
	regionless bool
	// calls are "Op bucket region" for each S3 call naming a bucket.
	calls []string
}

func newS3World() *s3World {
	return &s3World{region: map[string]string{}, tags: map[string]map[string]string{}, objects: map[string]bool{},
		head: map[string]func() (*s3.HeadBucketOutput, error){}}
}

func (w *s3World) bucket(name, region string, tags map[string]string) {
	w.order = append(w.order, name)
	w.region[name] = region
	if tags != nil {
		w.tags[name] = tags
	}
}

func (w *s3World) called(op string) []string {
	w.mu.Lock()
	defer w.mu.Unlock()
	var out []string
	for _, c := range w.calls {
		if strings.HasPrefix(c, op+" ") {
			out = append(out, c)
		}
	}
	return out
}

// redirect is S3's answer to a bucket call sent to another region's
// endpoint: a 301 naming the bucket's region in x-amz-bucket-region.
func redirect(region string) error {
	return &awshttp.ResponseError{ResponseError: &smithyhttp.ResponseError{
		Response: &smithyhttp.Response{Response: &http.Response{StatusCode: http.StatusMovedPermanently,
			Header: http.Header{bucketRegionHeader: []string{region}}}},
		Err: &smithy.GenericAPIError{Code: "PermanentRedirect", Message: "the bucket is in " + region},
	}}
}

func (w *s3World) answer(ctx context.Context, service, op string, in any) (any, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	at := awsmiddleware.GetRegion(ctx)
	// inRegion is nil when bucket is in the region the call was sent to.
	inRegion := func(bucket string) error {
		w.calls = append(w.calls, op+" "+bucket+" "+at)
		if r := w.region[bucket]; r != at {
			return redirect(r)
		}
		return nil
	}
	switch service + "." + op {
	case "STS.GetCallerIdentity":
		return &sts.GetCallerIdentityOutput{Account: aws.String(fpAcct)}, nil
	case "S3.ListBuckets":
		l := in.(*s3.ListBucketsInput)
		param := l.MaxBuckets != nil || l.Prefix != nil || l.BucketRegion != nil || l.ContinuationToken != nil
		var all []s3types.Bucket
		for _, name := range w.order {
			b := s3types.Bucket{Name: aws.String(name), CreationDate: aws.Time(time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC))}
			if param && !w.regionless {
				b.BucketRegion = aws.String(w.region[name])
			}
			all = append(all, b)
		}
		if !param {
			return &s3.ListBucketsOutput{Buckets: all}, nil
		}
		start := 0
		if tok := aws.ToString(l.ContinuationToken); tok != "" {
			_, _ = fmt.Sscanf(tok, "page-%d", &start)
		}
		end := min(start+2, len(all))
		out := &s3.ListBucketsOutput{Buckets: all[start:end]}
		if end < len(all) {
			out.ContinuationToken = aws.String(fmt.Sprintf("page-%d", end))
		}
		return out, nil
	case "S3.HeadBucket":
		i := in.(*s3.HeadBucketInput)
		name := aws.ToString(i.Bucket)
		w.calls = append(w.calls, op+" "+name+" "+at)
		if got := aws.ToString(i.ExpectedBucketOwner); got != fpAcct {
			return nil, fmt.Errorf("HeadBucket %s: ExpectedBucketOwner %q, want %q", name, got, fpAcct)
		}
		if h := w.head[name]; h != nil {
			return h()
		}
		return nil, sdkanswer.Err("UnexpectedCall HeadBucket " + name)
	case "S3.GetBucketTagging":
		name := aws.ToString(in.(*s3.GetBucketTaggingInput).Bucket)
		if err := inRegion(name); err != nil {
			return nil, err
		}
		t, ok := w.tags[name]
		if !ok {
			return nil, sdkanswer.Err("NoSuchTagSet")
		}
		var ts []s3types.Tag
		for k, v := range t {
			ts = append(ts, s3types.Tag{Key: aws.String(k), Value: aws.String(v)})
		}
		return &s3.GetBucketTaggingOutput{TagSet: ts}, nil
	case "S3.ListObjectVersions":
		name := aws.ToString(in.(*s3.ListObjectVersionsInput).Bucket)
		if err := inRegion(name); err != nil {
			return nil, err
		}
		if w.objects[name] {
			return &s3.ListObjectVersionsOutput{Versions: []s3types.ObjectVersion{{Key: aws.String("out.json")}}}, nil
		}
		return &s3.ListObjectVersionsOutput{}, nil
	case "S3.ListMultipartUploads":
		if err := inRegion(aws.ToString(in.(*s3.ListMultipartUploadsInput).Bucket)); err != nil {
			return nil, err
		}
		return &s3.ListMultipartUploadsOutput{}, nil
	}
	return nil, nil
}

// footprintOf is the footprint of w's account, scanning us-west-2, built by
// the same scans and rules `spawn footprint` and the reaper's account-idle
// sweep use; the client's own region is us-east-1.
func footprintOf(t *testing.T, w *s3World) (*footprint.Report, []FootprintGap, map[string]footprint.Resource) {
	t.Helper()
	c := NewClientFromConfig(sdkanswer.ConfigContext("us-east-1", w.answer))
	rep, gaps := c.AccountFootprintWithGaps(context.Background(), fpAcct, []string{"us-west-2"}, time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC))
	by := map[string]footprint.Resource{}
	for _, r := range rep.Resources {
		by[r.Type+" "+r.Name] = r
	}
	return rep, gaps, by
}

// A bucket whose name carries no region gets its region from the listing,
// and so does every other: the footprint sends ListBuckets a parameter
// (S3 names no bucket's region without one) and reads every page. The
// self-hosted reaper's default-named artifact bucket, untagged, is then
// legacy-name residue, which `spawn footprint --adopt` takes; a results
// bucket's emptiness is checked in its region, and every bucket call goes
// there. Nothing needed HeadBucket.
func TestFootprintListsEveryBucketWithItsRegion(t *testing.T) {
	reaper := fs.ReaperArtifactBucketName(fpAcct, "us-west-2")
	results := "spawn-results-" + fpAcct + "-us-west-2"
	w := newS3World()
	w.bucket("spore-bench", "us-west-2", nil)
	w.bucket(reaper, "us-west-2", nil)
	w.bucket("unrelated-data", "eu-west-1", nil)
	w.bucket(results, "us-west-2", map[string]string{"spawn:managed": "true"})
	w.bucket("spawn-scratch", "eu-west-1", map[string]string{"spawn:managed": "true"})

	rep, gaps, by := footprintOf(t, w)
	if len(gaps) > 0 {
		t.Fatalf("gaps: %+v", gaps)
	}
	for _, name := range []string{"spore-bench", reaper, results, "spawn-scratch"} {
		r, ok := by[fs.TypeBucket+" "+name]
		if !ok {
			t.Fatalf("%s not in the report; have %v", name, fpKeys(by))
		}
		if r.Region != w.region[name] {
			t.Errorf("%s: region %q, want its own %s", name, r.Region, w.region[name])
		}
		if strings.Contains(r.Reason, "region is unknown") {
			t.Errorf("%s: %s", name, r.Reason)
		}
	}
	if _, ok := by[fs.TypeBucket+" unrelated-data"]; ok {
		t.Error("a bucket named like no spore.host resource was listed")
	}

	r := wantRes(t, by, fs.TypeBucket+" "+reaper, footprint.OwnershipLegacyName, footprint.ClassResidue, false)
	if !strings.Contains(r.Reason, "reaper's artifact bucket") {
		t.Errorf("the reaper's bucket: %s", r.Reason)
	}
	r = wantRes(t, by, fs.TypeBucket+" spore-bench", footprint.OwnershipLegacyName, footprint.ClassUserData, false)
	if !strings.Contains(r.Reason, "may hold the user's data") {
		t.Errorf("spore-bench: %s", r.Reason)
	}
	// Empty, checked in us-west-2: litter, and legacy-name, so not deleted.
	wantRes(t, by, fs.TypeBucket+" "+results, footprint.OwnershipLegacyName, footprint.ClassLitter, false)

	for _, op := range []string{"GetBucketTagging", "ListObjectVersions", "ListMultipartUploads"} {
		for _, c := range w.called(op) {
			f := strings.Fields(c)
			if f[2] != w.region[f[1]] {
				t.Errorf("%s was sent to %s, not the bucket's %s", c, f[2], w.region[f[1]])
			}
		}
	}
	if got := w.called("ListObjectVersions"); !slices.Equal(got, []string{"ListObjectVersions " + results + " us-west-2"}) {
		t.Errorf("emptiness checks %v, want the results bucket's, in us-west-2", got)
	}
	if got := w.called("HeadBucket"); len(got) > 0 {
		t.Errorf("HeadBucket %v: the listing named every bucket's region", got)
	}
	for _, warn := range rep.Warnings {
		if strings.HasPrefix(warn, "s3") {
			t.Errorf("warning: %s", warn)
		}
	}
}

// A listing that names no region (an endpoint that does not implement it)
// leaves HeadBucket to: its answer's region on a 200, the x-amz-bucket-region
// of its error on a 301 (or 403). One whose region no answer names stays as
// it was listed: user data, global, with HeadBucket's error in its reason
// and a warning, never a gap.
func TestFootprintAsksHeadBucketForARegionTheListingLeftOut(t *testing.T) {
	reaper := fs.ReaperArtifactBucketName(fpAcct, "us-west-2")
	w := newS3World()
	w.regionless = true
	w.bucket(reaper, "us-west-2", nil)
	w.bucket("spore-bench", "eu-west-1", nil)
	w.bucket("spore-gone", "us-west-2", nil)
	w.head[reaper] = func() (*s3.HeadBucketOutput, error) {
		return &s3.HeadBucketOutput{BucketRegion: aws.String("us-west-2")}, nil
	}
	w.head["spore-bench"] = func() (*s3.HeadBucketOutput, error) { return nil, redirect("eu-west-1") }
	w.head["spore-gone"] = func() (*s3.HeadBucketOutput, error) { return nil, sdkanswer.Err("NotFound") }

	rep, gaps, by := footprintOf(t, w)
	if len(gaps) > 0 {
		t.Fatalf("gaps: %+v; a bucket whose region is unknown is kept, and keeps nothing", gaps)
	}

	r := wantRes(t, by, fs.TypeBucket+" "+reaper, footprint.OwnershipLegacyName, footprint.ClassResidue, false)
	if r.Region != "us-west-2" {
		t.Errorf("the reaper's bucket: region %q, want HeadBucket's us-west-2", r.Region)
	}
	r = wantRes(t, by, fs.TypeBucket+" spore-bench", footprint.OwnershipLegacyName, footprint.ClassUserData, false)
	if r.Region != "eu-west-1" || !strings.Contains(r.Reason, "may hold the user's data") {
		t.Errorf("spore-bench: region %q (%s), want the 301's eu-west-1", r.Region, r.Reason)
	}
	r = wantRes(t, by, fs.TypeBucket+" spore-gone", footprint.OwnershipLegacyName, footprint.ClassUserData, false)
	if r.Region != fs.RegionGlobal {
		t.Errorf("spore-gone: region %q, want %s", r.Region, fs.RegionGlobal)
	}
	if !strings.Contains(r.Reason, "its region is unknown, so whether it is empty could not be checked") || !strings.Contains(r.Reason, "NotFound") {
		t.Errorf("spore-gone: reason %q, want the region unknown, with HeadBucket's error", r.Reason)
	}
	if !slices.ContainsFunc(rep.Warnings, func(s string) bool {
		return strings.Contains(s, "s3 bucket spore-gone: region") && strings.Contains(s, "NotFound")
	}) {
		t.Errorf("no warning for spore-gone's region: %q", rep.Warnings)
	}

	// Each HeadBucket was sent once, from the client's region; the bucket's
	// reads then went to the region it named.
	if got := w.called("HeadBucket"); len(got) != 3 {
		t.Errorf("HeadBucket %v, want one per bucket", got)
	}
	for _, c := range w.called("GetBucketTagging") {
		if f := strings.Fields(c); f[2] != w.region[f[1]] {
			t.Errorf("%s was sent to %s, not the bucket's %s", c, f[2], w.region[f[1]])
		}
	}
	if got := w.called("GetBucketTagging"); len(got) != 2 {
		t.Errorf("GetBucketTagging %v, want the two buckets whose region was read", got)
	}
}

// headBucketRegion through the SDK's own HTTP stack, against a server that
// answers HeadBucket as S3 does: the region in x-amz-bucket-region on a 200,
// on a 301 (another region's endpoint) and on a 403 (no s3:ListBucket on
// the bucket); none on a 404.
func TestHeadBucketRegionReadsTheHeaderOfEveryAnswer(t *testing.T) {
	for _, c := range []struct {
		status int
		region string
		err    bool
	}{
		{http.StatusOK, "us-west-2", false},
		{http.StatusMovedPermanently, "eu-west-1", false},
		{http.StatusForbidden, "ap-southeast-2", false},
		{http.StatusNotFound, "", true},
	} {
		srv := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
			if r.Method != http.MethodHead {
				http.Error(rw, "not a HeadBucket", http.StatusBadRequest)
				return
			}
			if got := r.Header.Get("X-Amz-Expected-Bucket-Owner"); got != fpAcct {
				http.Error(rw, "expected bucket owner "+got, http.StatusBadRequest)
				return
			}
			if c.region != "" {
				rw.Header().Set(bucketRegionHeader, c.region)
			}
			rw.WriteHeader(c.status)
		}))
		sc := s3.NewFromConfig(aws.Config{
			Region: "us-east-1", BaseEndpoint: aws.String(srv.URL),
			Credentials: credentials.NewStaticCredentialsProvider("a", "b", ""),
			Retryer:     func() aws.Retryer { return aws.NopRetryer{} },
		})
		got, err := headBucketRegion(context.Background(), sc, "spore-bench", fpAcct)
		srv.Close()
		switch {
		case c.err && err == nil:
			t.Errorf("%d: region %q, want an error", c.status, got)
		case !c.err && (err != nil || got != c.region):
			t.Errorf("%d: region %q, err %v; want %s", c.status, got, err, c.region)
		}
	}
}
