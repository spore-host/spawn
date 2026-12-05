package stuckhint

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/aws/retry"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/ebs"
	ebstypes "github.com/aws/aws-sdk-go-v2/service/ebs/types"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	"github.com/aws/aws-sdk-go-v2/service/lambda"
	"github.com/aws/aws-sdk-go-v2/service/s3"
)

// syncBuffer is a bytes.Buffer safe for the timer's goroutine.
type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

// hangingEC2 is an AWS endpoint that never answers, until the test ends: a
// blackholed endpoint as the SDK sees it.
func hangingEC2(t *testing.T) (*httptest.Server, chan struct{}) {
	t.Helper()
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-release:
		case <-r.Context().Done():
		}
	}))
	t.Cleanup(func() {
		close(release)
		srv.Close()
	})
	return srv, release
}

func clientWith(srv *httptest.Server, h *Hint) *ec2.Client {
	return ec2.NewFromConfig(aws.Config{
		Region: "us-east-1", BaseEndpoint: aws.String(srv.URL), HTTPClient: srv.Client(),
		Credentials: credentials.NewStaticCredentialsProvider("AKID", "SECRET", ""),
		APIOptions:  append([]func(*middlewareStack) error(nil), h.Middleware),
	})
}

// #1699 acceptance: a call to an endpoint that never answers prints the hint,
// naming the operation and region and pointing at spawn doctor, once the
// threshold passes, and only once however many calls hang.
func TestHintOnAHangingCall(t *testing.T) {
	srv, _ := hangingEC2(t)
	var out syncBuffer
	h := New(&out, 50*time.Millisecond)
	c := clientWith(srv, h)
	for i := 0; i < 2; i++ {
		ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
		_, err := c.DescribeInstances(ctx, &ec2.DescribeInstancesInput{})
		cancel()
		if err == nil {
			t.Fatal("a hanging call returned")
		}
	}
	got := out.String()
	if strings.Count(got, "still waiting on") != 1 {
		t.Fatalf("printed %q, want the hint exactly once", got)
	}
	for _, want := range []string{"EC2 DescribeInstances in us-east-1", "if this hangs, run 'spawn doctor'"} {
		if !strings.Contains(got, want) {
			t.Errorf("hint %q does not say %q", got, want)
		}
	}
}

// A call that answers in time prints nothing.
func TestNoHintOnAQuickCall(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/xml")
		_, _ = w.Write([]byte(`<DescribeInstancesResponse xmlns="http://ec2.amazonaws.com/doc/2016-11-15/"><requestId>r</requestId><reservationSet/></DescribeInstancesResponse>`))
	}))
	t.Cleanup(srv.Close)
	var out syncBuffer
	h := New(&out, 200*time.Millisecond)
	if _, err := clientWith(srv, h).DescribeInstances(context.Background(), &ec2.DescribeInstancesInput{}); err != nil {
		t.Fatal(err)
	}
	time.Sleep(300 * time.Millisecond) // past the threshold: the stopped timer must not fire
	if out.String() != "" {
		t.Errorf("a quick call printed %q", out.String())
	}
}

// The middleware adds itself once however often it is applied.
func TestMiddlewareAddsItselfOnce(t *testing.T) {
	h := New(&syncBuffer{}, time.Second)
	stack := newStack()
	for i := 0; i < 2; i++ {
		if err := h.Middleware(stack); err != nil {
			t.Fatal(err)
		}
	}
	if n, m := len(stack.Initialize.List()), len(stack.Finalize.List()); n != 1 || m != 1 {
		t.Errorf("%d initialize and %d finalize middlewares, want 1 each", n, m)
	}
}

// #1699 review, finding 15, and the third review, finding 12: an operation
// that lasts as long as its data is healthy however long it takes, so it
// gets no hint, by service and operation: S3's uploads and copies, EBS's
// PutSnapshotBlock (BlockData), Lambda's ZipFile uploads. Anything else,
// however its input is shaped, gets one.
func TestNoHintOnALongUpload(t *testing.T) {
	for _, c := range []struct {
		service, op string
		want        bool
	}{
		{"S3", "PutObject", true}, {"S3", "UploadPart", true}, {"S3", "CopyObject", true}, {"S3", "CompleteMultipartUpload", true},
		{"EBS", "PutSnapshotBlock", true},
		{"Lambda", "UpdateFunctionCode", true}, {"Lambda", "CreateFunction", true}, {"Lambda", "PublishLayerVersion", true},
		{"S3", "GetObject", false}, {"S3", "ListObjectsV2", false}, {"EBS", "StartSnapshot", false},
		{"Lambda", "Invoke", false}, {"EC2", "DescribeInstances", false}, {"EC2", "PutObject", false},
	} {
		if got := LongRunning(c.service, c.op); got != c.want {
			t.Errorf("LongRunning(%s, %s) = %v, want %v", c.service, c.op, got, c.want)
		}
	}
	srv, _ := hangingEC2(t)
	cfg := func(h *Hint) aws.Config {
		return aws.Config{
			Region: "us-east-1", BaseEndpoint: aws.String(srv.URL), HTTPClient: srv.Client(),
			Credentials: credentials.NewStaticCredentialsProvider("AKID", "SECRET", ""),
			APIOptions:  append([]func(*middlewareStack) error(nil), h.Middleware),
		}
	}
	for name, call := range map[string]func(ctx context.Context, h *Hint){
		"S3 PutObject": func(ctx context.Context, h *Hint) {
			_, _ = s3.NewFromConfig(cfg(h), func(o *s3.Options) { o.UsePathStyle = true }).PutObject(ctx,
				&s3.PutObjectInput{Bucket: aws.String("b"), Key: aws.String("k"), Body: strings.NewReader("data")})
		},
		"EBS PutSnapshotBlock": func(ctx context.Context, h *Hint) {
			_, _ = ebs.NewFromConfig(cfg(h)).PutSnapshotBlock(ctx, &ebs.PutSnapshotBlockInput{SnapshotId: aws.String("snap-1"),
				BlockIndex: aws.Int32(0), BlockData: strings.NewReader("data"), DataLength: aws.Int32(4),
				Checksum: aws.String("x"), ChecksumAlgorithm: ebstypes.ChecksumAlgorithmChecksumAlgorithmSha256})
		},
		"Lambda UpdateFunctionCode": func(ctx context.Context, h *Hint) {
			_, _ = lambda.NewFromConfig(cfg(h)).UpdateFunctionCode(ctx, &lambda.UpdateFunctionCodeInput{FunctionName: aws.String("f"), ZipFile: []byte("zip")})
		},
	} {
		var out syncBuffer
		h := New(&out, 50*time.Millisecond)
		ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
		call(ctx, h)
		cancel()
		if out.String() != "" {
			t.Errorf("a slow %s printed the stuck hint: %q", name, out.String())
		}
	}
}

// #1699 third review, finding 16: inside `spawn doctor` the hint does not
// point at spawn doctor; it says what a hang there means.
func TestSetAdviceRewordsTheHint(t *testing.T) {
	srv, _ := hangingEC2(t)
	var out syncBuffer
	h := New(&out, 50*time.Millisecond)
	h.SetAdvice(DoctorAdvice)
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	_, _ = clientWith(srv, h).DescribeInstances(ctx, &ec2.DescribeInstancesInput{})
	if got := out.String(); !strings.Contains(got, "EC2 DescribeInstances in us-east-1") || strings.Contains(got, "run 'spawn doctor'") ||
		!strings.Contains(got, "network path to AWS") {
		t.Errorf("hint inside doctor %q", got)
	}
}

// The hint names the operation for every service, not only those whose
// client sets its metadata early: it runs after the operation's service
// metadata middleware (it named no Lambda or EBS call before).
func TestHintNamesTheOperationOfEveryService(t *testing.T) {
	srv, _ := hangingEC2(t)
	var out syncBuffer
	h := New(&out, 50*time.Millisecond)
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	_, _ = lambda.NewFromConfig(aws.Config{
		Region: "us-east-1", BaseEndpoint: aws.String(srv.URL), HTTPClient: srv.Client(),
		Credentials: credentials.NewStaticCredentialsProvider("AKID", "SECRET", ""),
		APIOptions:  append([]func(*middlewareStack) error(nil), h.Middleware),
	}).Invoke(ctx, &lambda.InvokeInput{FunctionName: aws.String("f")})
	if got := out.String(); !strings.Contains(got, "still waiting on Lambda Invoke in us-east-1") {
		t.Errorf("hint %q does not name the Lambda call", got)
	}
}

// #1699 final review, finding 5: the time spent getting credentials (an SSO
// login, a credential_process asking for an MFA code) is not the call
// hanging: the timer starts after signing.
func TestCredentialRetrievalIsNotTimed(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/xml")
		_, _ = w.Write([]byte(`<DescribeInstancesResponse xmlns="http://ec2.amazonaws.com/doc/2016-11-15/"><requestId>r</requestId><reservationSet/></DescribeInstancesResponse>`))
	}))
	t.Cleanup(srv.Close)
	slowCreds := aws.CredentialsProviderFunc(func(context.Context) (aws.Credentials, error) {
		time.Sleep(300 * time.Millisecond) // a prompt the user answers
		return aws.Credentials{AccessKeyID: "AKID", SecretAccessKey: "SECRET", Source: "test"}, nil
	})
	var out syncBuffer
	h := New(&out, 50*time.Millisecond)
	c := ec2.NewFromConfig(aws.Config{Region: "us-east-1", BaseEndpoint: aws.String(srv.URL), HTTPClient: srv.Client(),
		Credentials: slowCreds, APIOptions: append([]func(*middlewareStack) error(nil), h.Middleware)})
	if _, err := c.DescribeInstances(context.Background(), &ec2.DescribeInstancesInput{}); err != nil {
		t.Fatal(err)
	}
	if out.String() != "" {
		t.Errorf("slow credentials printed the stuck hint: %q", out.String())
	}
}

// #1699 targeted check: one timer per operation, from its first signed
// attempt: retries and their backoff count. Each attempt here fails in 40
// ms with a 503, and from one attempt's start to the next is 100 ms, under
// the 150 ms threshold; the operation as a whole, about 340 ms, outlasts it,
// so the hint prints. A timer per attempt would not.
func TestRetriesCountTowardTheHint(t *testing.T) {
	var attempts sync.Mutex
	n := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		attempts.Lock()
		n++
		attempts.Unlock()
		time.Sleep(40 * time.Millisecond)
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	t.Cleanup(srv.Close)
	var out syncBuffer
	h := New(&out, 150*time.Millisecond)
	c := ec2.NewFromConfig(aws.Config{Region: "us-east-1", BaseEndpoint: aws.String(srv.URL), HTTPClient: srv.Client(),
		Credentials: credentials.NewStaticCredentialsProvider("AKID", "SECRET", ""),
		Retryer: func() aws.Retryer {
			return retry.NewStandard(func(o *retry.StandardOptions) {
				o.MaxAttempts = 4
				o.Backoff = retry.BackoffDelayerFunc(func(int, error) (time.Duration, error) { return 60 * time.Millisecond, nil })
			})
		},
		APIOptions: append([]func(*middlewareStack) error(nil), h.Middleware)})
	_, _ = c.DescribeInstances(context.Background(), &ec2.DescribeInstancesInput{})
	attempts.Lock()
	defer attempts.Unlock()
	if n < 2 || !strings.Contains(out.String(), "still waiting on EC2 DescribeInstances") {
		t.Errorf("%d attempts, printed %q; want the hint over the retries", n, out.String())
	}
}
