package provider

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	"github.com/aws/aws-sdk-go-v2/service/ec2/types"
	"github.com/spore-host/spawn/pkg/shutdownbehavior"
)

// shutdownEC2 is a wire-level EC2 fake for the shutdown-behaviour calls: it
// answers DescribeInstances for i-self with the hibernation and lifecycle
// settings given, and records each ModifyInstanceAttribute.
type shutdownEC2 struct {
	mu          sync.Mutex
	describes   int
	hibernation bool
	spot        bool
	modifyErr   string // an error code ModifyInstanceAttribute answers with
	modified    []url.Values
	// attr is the shutdown behaviour DescribeInstanceAttribute answers with;
	// readErr an error code it answers with instead.
	attr     string
	readErr  string
	attrRead url.Values
}

func (f *shutdownEC2) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	form, _ := url.ParseQuery(string(body))
	f.mu.Lock()
	defer f.mu.Unlock()
	const ns = `xmlns="http://ec2.amazonaws.com/doc/2016-11-15/"`
	w.Header().Set("Content-Type", "text/xml")
	switch form.Get("Action") {
	case "DescribeInstances":
		f.describes++
		item := `<instanceId>i-self</instanceId>`
		if f.spot {
			item += `<instanceLifecycle>spot</instanceLifecycle>`
		}
		if f.hibernation {
			item += `<hibernationOptions><configured>true</configured></hibernationOptions>`
		}
		_, _ = w.Write([]byte(`<DescribeInstancesResponse ` + ns + `><requestId>r</requestId><reservationSet><item><reservationId>r-1</reservationId>` + // nosemgrep
			`<instancesSet><item>` + item + `</item></instancesSet></item></reservationSet></DescribeInstancesResponse>`))
	case "DescribeInstanceAttribute":
		f.attrRead = form
		if f.readErr != "" {
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte(`<Response><Errors><Error><Code>` + f.readErr + `</Code><Message>denied</Message></Error></Errors><RequestID>r</RequestID></Response>`)) // nosemgrep
			return
		}
		body := `<instanceId>i-self</instanceId>`
		if f.attr != "" {
			body += `<instanceInitiatedShutdownBehavior><value>` + f.attr + `</value></instanceInitiatedShutdownBehavior>`
		}
		_, _ = w.Write([]byte(`<DescribeInstanceAttributeResponse ` + ns + `><requestId>r</requestId>` + body + `</DescribeInstanceAttributeResponse>`)) // nosemgrep
	case "ModifyInstanceAttribute":
		f.modified = append(f.modified, form)
		if f.modifyErr != "" {
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte(`<Response><Errors><Error><Code>` + f.modifyErr + `</Code><Message>denied</Message></Error></Errors><RequestID>r</RequestID></Response>`)) // nosemgrep
			return
		}
		_, _ = w.Write([]byte(`<ModifyInstanceAttributeResponse ` + ns + `><requestId>r</requestId><return>true</return></ModifyInstanceAttributeResponse>`))
	default:
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`<Response><Errors><Error><Code>InvalidAction</Code><Message>x</Message></Error></Errors><RequestID>r</RequestID></Response>`))
	}
}

// seen returns the DescribeInstances count and the ModifyInstanceAttribute
// calls so far, under the lock the handler takes.
func (f *shutdownEC2) seen() (int, []url.Values) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.describes, append([]url.Values(nil), f.modified...)
}

func shutdownProvider(t *testing.T, f *shutdownEC2) *EC2Provider {
	t.Helper()
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	client := ec2.NewFromConfig(aws.Config{
		Region:       "us-west-2",
		Credentials:  credentials.NewStaticCredentialsProvider("AKID", "SECRET", ""),
		BaseEndpoint: aws.String(srv.URL),
		HTTPClient:   srv.Client(),
	})
	return &EC2Provider{
		ec2Client: client,
		identity:  &Identity{InstanceID: "i-self", Region: "us-west-2", Provider: "ec2"},
		config:    &Config{},
	}
}

// EC2Provider is spored's ShutdownBehaviorSetter (#1695).
var _ ShutdownBehaviorSetter = (*EC2Provider)(nil)

// The facts come from one DescribeInstances, read once: neither can change
// for the life of the instance.
func TestEC2Provider_ShutdownFactsReadOnce(t *testing.T) {
	for _, c := range []struct {
		hibernation, spot bool
	}{{false, false}, {true, false}, {false, true}} {
		f := &shutdownEC2{hibernation: c.hibernation, spot: c.spot}
		p := shutdownProvider(t, f)
		for i := 0; i < 3; i++ {
			got, err := p.ShutdownFacts(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			if got != (ShutdownFacts{Hibernation: c.hibernation, Spot: c.spot}) {
				t.Errorf("facts = %+v, want hibernation %t spot %t", got, c.hibernation, c.spot)
			}
		}
		if n, _ := f.seen(); n != 1 {
			t.Errorf("DescribeInstances called %d times, want once", n)
		}
	}
}

// SetShutdownBehavior sends the attribute, and only it, for this instance.
func TestEC2Provider_SetShutdownBehavior(t *testing.T) {
	f := &shutdownEC2{}
	p := shutdownProvider(t, f)
	if err := p.SetShutdownBehavior(context.Background(), shutdownbehavior.Terminate); err != nil {
		t.Fatal(err)
	}
	_, modified := f.seen()
	if len(modified) != 1 {
		t.Fatalf("ModifyInstanceAttribute calls = %d, want 1", len(modified))
	}
	form := modified[0]
	if form.Get("InstanceId") != "i-self" || form.Get("InstanceInitiatedShutdownBehavior.Value") != "terminate" {
		t.Errorf("ModifyInstanceAttribute sent %v, want i-self's InstanceInitiatedShutdownBehavior=terminate", form)
	}
	for k := range form {
		if k != "Action" && k != "Version" && k != "InstanceId" && !strings.HasPrefix(k, "InstanceInitiatedShutdownBehavior") {
			t.Errorf("ModifyInstanceAttribute also sent %s=%q; the grant covers the shutdown behaviour only", k, form.Get(k))
		}
	}
	f.mu.Lock()
	f.modifyErr = "UnauthorizedOperation"
	f.mu.Unlock()
	err := p.SetShutdownBehavior(context.Background(), shutdownbehavior.Stop)
	if err == nil || !strings.Contains(err.Error(), "i-self") || !strings.Contains(err.Error(), "UnauthorizedOperation") {
		t.Errorf("a refused set returned %v, want an error naming the instance and the code", err)
	}
}

type fakeDescribe struct {
	out *ec2.DescribeInstancesOutput
	err error
}

func (f fakeDescribe) DescribeInstances(context.Context, *ec2.DescribeInstancesInput, ...func(*ec2.Options)) (*ec2.DescribeInstancesOutput, error) {
	return f.out, f.err
}

func TestReadShutdownFacts_Failures(t *testing.T) {
	ctx := context.Background()
	if _, err := readShutdownFacts(ctx, fakeDescribe{err: io.ErrUnexpectedEOF}, "i-self"); err == nil {
		t.Error("a failed DescribeInstances gave facts")
	}
	other := &ec2.DescribeInstancesOutput{Reservations: []types.Reservation{{Instances: []types.Instance{{InstanceId: aws.String("i-other")}}}}}
	if _, err := readShutdownFacts(ctx, fakeDescribe{out: other}, "i-self"); err == nil || !strings.Contains(err.Error(), "no such instance") {
		t.Errorf("facts for another instance were taken as this one's: %v", err)
	}
}

// The facts the provider caches are the first successful read's, so a failed
// first read leaves the next call to try again.
func TestEC2Provider_ShutdownFactsRetriesAFailedRead(t *testing.T) {
	f := &shutdownEC2{hibernation: true}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		first := f.describes == 0
		if first {
			f.describes++
		}
		f.mu.Unlock()
		if first {
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte(`<Response><Errors><Error><Code>Unavailable</Code><Message>x</Message></Error></Errors><RequestID>r</RequestID></Response>`))
			return
		}
		f.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	p := &EC2Provider{
		ec2Client: ec2.NewFromConfig(aws.Config{
			Region:           "us-west-2",
			Credentials:      credentials.NewStaticCredentialsProvider("AKID", "SECRET", ""),
			BaseEndpoint:     aws.String(srv.URL),
			HTTPClient:       srv.Client(),
			RetryMaxAttempts: 1,
		}),
		identity: &Identity{InstanceID: "i-self"},
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if _, err := p.ShutdownFacts(ctx); err == nil {
		t.Fatal("the first, failing read returned facts")
	}
	got, err := p.ShutdownFacts(ctx)
	if n, _ := f.seen(); err != nil || !got.Hibernation || n != 2 {
		t.Errorf("after a failed read, the next = %+v, %v after %d DescribeInstances; want the instance's "+
			"(hibernation configured), read again", got, err, n)
	}
}

// Config.Lifecycle and shutdownbehavior.FromTags are two readings of the same
// tags: spored's (configFromTags, then Lifecycle) and the launch's (from the
// RunInstances request). They must agree, or the attribute the launch sets and
// the one spored keeps would differ for the same instance.
func TestConfigLifecycleAgreesWithTheLaunchsReading(t *testing.T) {
	for _, tags := range []map[string]string{
		{},
		{"spawn:ttl": "8h"},
		{"spawn:on-complete": "terminate"},
		{"spawn:on-complete": "Stop"},
		{"spawn:on-complete": " stop "},
		{"spawn:on-complete": "terminate\n"},
		{"spawn:on-complete": "hibernate"},
		{"spawn:on-complete": "exit"},
		{"spawn:on-complete": "snapshot"},
		{"spawn:idle-timeout": "1h"},
		{"spawn:idle-timeout": "1d"},
		{"spawn:idle-timeout": "0"},
		{"spawn:idle-timeout": "soon"},
		{"spawn:idle-timeout": "1h", "spawn:hibernate-on-idle": "true"},
		{"spawn:idle-timeout": "1h", "spawn:terminate-on-idle": "true"},
		{"spawn:idle-timeout": "1h", "spawn:terminate-on-idle": "true", "spawn:hibernate-on-idle": "true"},
		{"spawn:idle-timeout": "0", "spawn:terminate-on-idle": "true"},
		{"spawn:idle-timeout": "30m", "spawn:on-complete": "terminate", "spawn:terminate-on-idle": "true"},
	} {
		var desc []types.TagDescription
		for k, v := range tags {
			desc = append(desc, types.TagDescription{Key: aws.String(k), Value: aws.String(v)})
		}
		cfg, _ := configFromTags(desc)
		if got, want := cfg.Lifecycle(), shutdownbehavior.FromTags(tags); got != want {
			t.Errorf("tags %v: spored reads %+v, the launch %+v", tags, got, want)
		}
	}
}

// ShutdownBehavior reads the attribute, and only it, of this instance.
func TestEC2Provider_ShutdownBehavior(t *testing.T) {
	for _, v := range []string{"stop", "terminate"} {
		f := &shutdownEC2{attr: v}
		got, err := shutdownProvider(t, f).ShutdownBehavior(context.Background())
		if err != nil || string(got) != v {
			t.Errorf("read %q: got %q, %v", v, got, err)
		}
		f.mu.Lock()
		sent := f.attrRead
		f.mu.Unlock()
		if sent.Get("InstanceId") != "i-self" || sent.Get("Attribute") != "instanceInitiatedShutdownBehavior" {
			t.Errorf("DescribeInstanceAttribute sent %v, want i-self's instanceInitiatedShutdownBehavior", sent)
		}
	}
	for name, f := range map[string]*shutdownEC2{
		"refused":       {readErr: "UnauthorizedOperation"},
		"no value":      {},
		"another value": {attr: "hibernate"},
	} {
		if got, err := shutdownProvider(t, f).ShutdownBehavior(context.Background()); err == nil {
			t.Errorf("%s: read %q with no error", name, got)
		}
	}
}

// spored trims spawn:on-complete as the launch does (#1695), so an action
// with stray space is the one both act on.
func TestConfigFromTagsTrimsOnComplete(t *testing.T) {
	cfg, _ := configFromTags([]types.TagDescription{{Key: aws.String("spawn:on-complete"), Value: aws.String(" stop\n")}})
	if cfg.OnComplete != "stop" {
		t.Errorf("OnComplete = %q, want %q", cfg.OnComplete, "stop")
	}
}
