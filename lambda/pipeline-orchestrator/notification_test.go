package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	ec2types "github.com/aws/aws-sdk-go-v2/service/ec2/types"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/sns"
	snstypes "github.com/aws/aws-sdk-go-v2/service/sns/types"
	spawnaws "github.com/spore-host/spawn/pkg/aws"
	"github.com/spore-host/spawn/pkg/pipeline"
	"github.com/spore-host/spawn/pkg/testutil"
)

// #1733: a pipeline's notification_email reaches SNS. Every layer it passes
// through is tested on its own here or in pkg/pipeline and cmd, and
// TestNotificationEmailEndToEnd follows it from the definition to the publish.

const notifyAddr = "ops@example.com"

// callLog is the order of a run's AWS calls, shared by its fakes.
type callLog struct {
	mu    sync.Mutex
	calls []string
}

func (l *callLog) add(s string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.calls = append(l.calls, s)
}

func (l *callLog) snapshot() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]string(nil), l.calls...)
}

// fakeSNS is SNS as the orchestrator uses it. A subscription starts pending,
// as an email subscription does, until confirm (the address following its
// confirmation link). A publish records who was subscribed and who it was
// delivered to: SNS delivers nothing to a pending subscription.
type fakeSNS struct {
	mu        sync.Mutex
	log       *callLog
	subs      map[string][]*snsSub // topic ARN -> subscriptions
	published []snsPublish
}

type snsSub struct {
	protocol, endpoint string
	confirmed          bool
}

type snsPublish struct {
	topicARN, subject, message string
	subscribed, delivered      []string
}

func useFakeSNS(t *testing.T, log *callLog) *fakeSNS {
	t.Helper()
	f := &fakeSNS{log: log, subs: map[string][]*snsSub{}}
	old := snsClient
	t.Cleanup(func() { snsClient = old })
	snsClient = f
	return f
}

func (f *fakeSNS) CreateTopic(_ context.Context, in *sns.CreateTopicInput, _ ...func(*sns.Options)) (*sns.CreateTopicOutput, error) {
	f.log.add("sns:CreateTopic " + aws.ToString(in.Name))
	return &sns.CreateTopicOutput{TopicArn: aws.String("arn:aws:sns:us-east-1:123456789012:" + aws.ToString(in.Name))}, nil
}

func (f *fakeSNS) ListSubscriptionsByTopic(_ context.Context, in *sns.ListSubscriptionsByTopicInput, _ ...func(*sns.Options)) (*sns.ListSubscriptionsByTopicOutput, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.log.add("sns:ListSubscriptionsByTopic")
	out := &sns.ListSubscriptionsByTopicOutput{}
	for i, s := range f.subs[aws.ToString(in.TopicArn)] {
		arn := pendingSubscriptionARN
		if s.confirmed {
			arn = fmt.Sprintf("%s:sub-%d", aws.ToString(in.TopicArn), i)
		}
		out.Subscriptions = append(out.Subscriptions, snstypes.Subscription{
			TopicArn: in.TopicArn, Protocol: aws.String(s.protocol), Endpoint: aws.String(s.endpoint), SubscriptionArn: aws.String(arn),
		})
	}
	return out, nil
}

func (f *fakeSNS) Subscribe(_ context.Context, in *sns.SubscribeInput, _ ...func(*sns.Options)) (*sns.SubscribeOutput, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.log.add("sns:Subscribe " + aws.ToString(in.Protocol) + " " + aws.ToString(in.Endpoint))
	topic := aws.ToString(in.TopicArn)
	f.subs[topic] = append(f.subs[topic], &snsSub{protocol: aws.ToString(in.Protocol), endpoint: aws.ToString(in.Endpoint)})
	return &sns.SubscribeOutput{SubscriptionArn: aws.String("pending confirmation")}, nil
}

func (f *fakeSNS) Publish(_ context.Context, in *sns.PublishInput, _ ...func(*sns.Options)) (*sns.PublishOutput, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.log.add("sns:Publish " + aws.ToString(in.Subject))
	p := snsPublish{topicARN: aws.ToString(in.TopicArn), subject: aws.ToString(in.Subject), message: aws.ToString(in.Message)}
	for _, s := range f.subs[p.topicARN] {
		p.subscribed = append(p.subscribed, s.endpoint)
		if s.confirmed {
			p.delivered = append(p.delivered, s.endpoint)
		}
	}
	f.published = append(f.published, p)
	return &sns.PublishOutput{MessageId: aws.String("m")}, nil
}

func (f *fakeSNS) Options() sns.Options { return sns.Options{Region: "us-east-1"} }

// confirm is every subscribed address following its confirmation link.
func (f *fakeSNS) confirm() {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, subs := range f.subs {
		for _, s := range subs {
			s.confirmed = true
		}
	}
}

func (f *fakeSNS) publishes() []snsPublish {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]snsPublish(nil), f.published...)
}

// snsCalls is the SNS calls in log.
func snsCalls(log *callLog) []string {
	var out []string
	for _, c := range log.snapshot() {
		if strings.HasPrefix(c, "sns:") {
			out = append(out, c)
		}
	}
	return out
}

// ---- the orchestrator's notify path, alone ----------------------------------

// sendNotification subscribes the run's address to the pipeline's topic and
// publishes there.
func TestSendNotificationGoesToTheRunsAddress(t *testing.T) {
	log := &callLog{}
	f := useFakeSNS(t, log)
	state := &pipeline.PipelineState{PipelineID: "pl-n", NotificationEmail: notifyAddr, CreatedAt: time.Now()}
	if err := sendNotification(context.Background(), state, "Spawn Pipeline: COMPLETED", "done"); err != nil {
		t.Fatal(err)
	}
	calls := snsCalls(log)
	if !slices.Contains(calls, "sns:CreateTopic spawn-pipeline-pl-n") || !slices.Contains(calls, "sns:Subscribe email "+notifyAddr) {
		t.Errorf("SNS calls %v: want the pipeline's topic, and %s subscribed to it by email", calls, notifyAddr)
	}
	pub := f.publishes()
	if len(pub) != 1 || pub[0].subject != "Spawn Pipeline: COMPLETED" || pub[0].message != "done" ||
		pub[0].topicARN != "arn:aws:sns:us-east-1:123456789012:spawn-pipeline-pl-n" || !slices.Equal(pub[0].subscribed, []string{notifyAddr}) {
		t.Errorf("published %+v: want one message to spawn-pipeline-pl-n, whose subscriber is %s", pub, notifyAddr)
	}
}

// Without a notification email nothing is sent, and nothing is created: no
// topic, no subscription, no publish.
func TestNoNotificationEmailCallsNoSNS(t *testing.T) {
	log := &callLog{}
	useFakeSNS(t, log)
	state := &pipeline.PipelineState{PipelineID: "pl-quiet", CreatedAt: time.Now()}
	if err := subscribeNotificationEmail(context.Background(), state); err != nil {
		t.Fatal(err)
	}
	if err := sendNotification(context.Background(), state, "Spawn Pipeline: COMPLETED", "done"); err != nil {
		t.Fatal(err)
	}
	if calls := snsCalls(log); len(calls) != 0 {
		t.Errorf("a run without a notification email called SNS: %v", calls)
	}
}

// The address is subscribed once, and reported pending until it confirms.
func TestEnsureEmailSubscriptionReportsPendingUntilConfirmed(t *testing.T) {
	log := &callLog{}
	f := useFakeSNS(t, log)
	ctx := context.Background()
	const topic = "arn:aws:sns:us-east-1:123456789012:spawn-pipeline-pl-p"
	for i := 0; i < 2; i++ {
		pending, err := ensureEmailSubscription(ctx, topic, notifyAddr)
		if err != nil || !pending {
			t.Fatalf("call %d: pending=%v err=%v, want a pending subscription", i, pending, err)
		}
	}
	f.confirm()
	if pending, err := ensureEmailSubscription(ctx, topic, notifyAddr); err != nil || pending {
		t.Errorf("after confirming: pending=%v err=%v", pending, err)
	}
	n := 0
	for _, c := range snsCalls(log) {
		if strings.HasPrefix(c, "sns:Subscribe ") {
			n++
		}
	}
	if n != 1 {
		t.Errorf("subscribed %d times, want once: %v", n, snsCalls(log))
	}
}

// A record written by a spawn before #1733 has no address; the definition it
// uploaded has. The orchestrator takes the definition's, and never overrides
// the record's own.
func TestAdoptNotificationEmail(t *testing.T) {
	for _, tc := range []struct{ record, def, want string }{
		{"", notifyAddr, notifyAddr},
		{"record@example.com", "def@example.com", "record@example.com"},
		{"", "", ""},
	} {
		st := &pipeline.PipelineState{NotificationEmail: tc.record}
		adoptNotificationEmail(st, &pipeline.Pipeline{NotificationEmail: tc.def})
		if st.NotificationEmail != tc.want {
			t.Errorf("record %q, definition %q: adopted %q, want %q", tc.record, tc.def, st.NotificationEmail, tc.want)
		}
	}
	adoptNotificationEmail(&pipeline.PipelineState{}, nil) // no definition: no panic
}

// The orchestrator's own read of the record carries the address `spawn
// pipeline launch` wrote.
func TestOrchestratorReadsTheNotificationEmailFromTheRecord(t *testing.T) {
	store := useSubstrateTable(t)
	ctx := context.Background()
	def := &pipeline.Pipeline{PipelineID: "pl-read", PipelineName: "read", S3Bucket: "bkt", NotificationEmail: notifyAddr,
		Stages: []pipeline.Stage{{StageID: "only", InstanceType: "t3.micro", InstanceCount: 1, Command: "true"}}}
	if err := store.Put(ctx, pipeline.NewRunState(def, pipeline.RunInfo{RunID: "r1", CreatedAt: time.Now()})); err != nil {
		t.Fatal(err)
	}
	st, err := loadPipelineState(ctx, "pl-read")
	if err != nil {
		t.Fatal(err)
	}
	if st.NotificationEmail != notifyAddr {
		t.Errorf("orchestrator read NotificationEmail %q from the record, want %s", st.NotificationEmail, notifyAddr)
	}
}

// ---- end to end ---------------------------------------------------------------

// notifyRun is one run of a one-stage pipeline, from its definition to the
// orchestrator's last message. The definition is loaded and validated from
// JSON, uploaded, and recorded with NewRunState (what `spawn pipeline launch`
// does) in the Substrate emulator; the orchestrator's handler runs it from
// there, reading and saving the record in the emulator. EC2, the stage
// markers, prices and SNS are fakes; the clock moves two minutes a pass.
type notifyRun struct {
	t     *testing.T
	log   *callLog
	sns   *fakeSNS
	store *pipeline.Store
	state *pipeline.PipelineState // as launched
	event PipelineEvent
}

// notifyCase is a way a run ends.
type notifyCase struct {
	name    string
	stage   string        // extra JSON for the stage
	top     string        // extra JSON for the pipeline
	created time.Duration // how long before now the run was created
	marker  string        // the marker the stage instance writes, if any
	price   float64       // $/h of the stage's instance type
	subject string        // the notification it sends
	status  pipeline.PipelineStatus
	failed  bool // the handler returns an error
	// confirmed: the address follows its confirmation link while the stage
	// launches, so the message reaches it. A run that ends before launching
	// a stage gives it no time to.
	confirmed bool
}

// The ways a run ends that notify, as notification_email documents
// (pkg/pipeline Pipeline.NotificationEmail and `spawn pipeline launch --help`).
var notifyCases = []notifyCase{
	{name: "completed", marker: pipeline.MarkerComplete, price: 1,
		subject: "Spawn Pipeline: COMPLETED", status: pipeline.StatusCompleted, confirmed: true},
	{name: "stage failed", marker: pipeline.MarkerFailed, price: 1,
		subject: "Spawn Pipeline: FAILED", status: pipeline.StatusFailed, confirmed: true},
	{name: "budget exceeded", top: `, "max_cost_usd": 1`, price: 1e9,
		subject: "Spawn Pipeline: Budget Exceeded", status: pipeline.StatusCancelled, confirmed: true},
	{name: "deadline exceeded", created: 30 * 24 * time.Hour, price: 1,
		subject: "Spawn Pipeline: FAILED (deadline exceeded)", status: pipeline.StatusFailed},
	{name: "setup failed", stage: `, "efa_enabled": true`, price: 1,
		subject: "Spawn Pipeline: FAILED (setup)", status: pipeline.StatusFailed, failed: true},
}

func notifyDefinition(tc notifyCase, email string) string {
	top := tc.top
	if email != "" {
		top += fmt.Sprintf(`, "notification_email": %q`, email)
	}
	return fmt.Sprintf(`{
  "pipeline_id": "pl-e2e-notify",
  "pipeline_name": "e2e notify",
  "s3_bucket": "bkt",
  "s3_prefix": "pfx",
  "stages": [{"stage_id": "only", "instance_type": "t3.micro", "instance_count": 1, "region": "us-east-1",
              "ami": "ami-0123456789abcdef0", "command": "true"%s}]%s
}`, tc.stage, top)
}

// launchNotifyRun launches the case's run with the given address. legacy
// writes the record as a spawn before #1733 did, without the address.
func launchNotifyRun(t *testing.T, tc notifyCase, email string, legacy bool) *notifyRun {
	t.Helper()
	ctx := context.Background()
	env := testutil.SubstrateServer(t)
	store := useSubstrateTableIn(t, env)

	// `spawn pipeline launch`: load and validate, upload, record.
	def, err := pipeline.LoadPipelineFromJSON([]byte(notifyDefinition(tc, email)))
	if err != nil {
		t.Fatal(err)
	}
	if err := def.Validate(); err != nil {
		t.Fatal(err)
	}
	runID, err := pipeline.NewRunID(time.Now())
	if err != nil {
		t.Fatal(err)
	}
	s3c := env.S3Client()
	const bucket = "spawn-pipelines-us-east-1"
	key := fmt.Sprintf("pipelines/%s/runs/%s/config.json", def.PipelineID, runID)
	body, err := json.MarshalIndent(def, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s3c.CreateBucket(ctx, &s3.CreateBucketInput{Bucket: aws.String(bucket)}); err != nil {
		t.Fatal(err)
	}
	if _, err := s3c.PutObject(ctx, &s3.PutObjectInput{Bucket: aws.String(bucket), Key: aws.String(key), Body: bytes.NewReader(body)}); err != nil {
		t.Fatal(err)
	}
	state := pipeline.NewRunState(def, pipeline.RunInfo{
		RunID: runID, UserID: "123456789012", ConfigKey: fmt.Sprintf("s3://%s/%s", bucket, key),
		InstanceProfile: "spawn-instance-test", CreatedAt: time.Now().UTC().Add(-tc.created),
	})
	if legacy {
		state.NotificationEmail = ""
	}
	if err := store.Put(ctx, state); err != nil {
		t.Fatal(err)
	}

	r := &notifyRun{t: t, log: &callLog{}, store: store, state: state, event: PipelineEvent{PipelineID: def.PipelineID, RunID: runID}}
	r.sns = useFakeSNS(t, r.log)
	ec := &fakeEC2{states: map[string]string{}, terminated: map[string][]string{}}
	fm := &fakeMarkers{present: map[string]bool{}}
	if tc.marker != "" {
		fm.present[pipeline.StageInstanceMarkerKey(state.DataPrefix(), "only", 0, tc.marker)] = true
	}
	clock := time.Now()

	oldS3, oldCache, oldMarkers, oldEC2, oldLaunch, oldNet, oldPrice, oldAMI, oldPut :=
		s3Client, definitionCacheDir, markers, ec2ForRegion, launchEC2ForRegion, netEC2ForRegion, priceFn, recommendedAMIFn, putObjectFn
	oldLoad, oldSave, oldReinvoke, oldNotify, oldSubscribe, oldCleanup, oldPoll, oldNow :=
		loadStateFn, saveStateFn, reinvokeFn, notifyFn, subscribeFn, cleanupNetFn, pollInterval, nowFn
	t.Cleanup(func() {
		s3Client, definitionCacheDir, markers, ec2ForRegion, launchEC2ForRegion, netEC2ForRegion, priceFn, recommendedAMIFn, putObjectFn =
			oldS3, oldCache, oldMarkers, oldEC2, oldLaunch, oldNet, oldPrice, oldAMI, oldPut
		loadStateFn, saveStateFn, reinvokeFn, notifyFn, subscribeFn, cleanupNetFn, pollInterval, nowFn =
			oldLoad, oldSave, oldReinvoke, oldNotify, oldSubscribe, oldCleanup, oldPoll, oldNow
	})
	s3Client, definitionCacheDir, markers = s3c, t.TempDir(), fm
	ec2ForRegion = func(_ context.Context, region string) (stageEC2API, error) {
		return regionalEC2{f: ec, region: region}, nil
	}
	launchEC2ForRegion = func(context.Context, string) (runInstancesAPI, error) {
		return &notifyLauncher{log: r.log, ec2: ec, sns: r.sns, confirm: tc.confirmed}, nil
	}
	netEC2ForRegion = func(_ context.Context, region string) (networkEC2API, error) {
		r.log.add("ec2:network " + region)
		return nil, errors.New("ec2 refused the security group")
	}
	priceFn = func(context.Context, string, string) (spawnaws.DisplayPrice, error) {
		return spawnaws.DisplayPrice{PricePerHour: tc.price, Source: "live"}, nil
	}
	recommendedAMIFn = func(context.Context, string, string) (string, error) {
		t.Error("AMI lookup for a stage that names its AMI")
		return "", errors.New("no lookup")
	}
	putObjectFn = func(context.Context, *s3.PutObjectInput) error { return nil }
	reinvokeFn = func(context.Context, string, string) error {
		t.Error("the orchestrator re-invoked itself")
		return nil
	}
	// The real record reads and writes, notify and subscribe; nothing to clean.
	loadStateFn, saveStateFn, notifyFn, subscribeFn = loadPipelineState, savePipelineState, sendNotification, subscribeNotificationEmail
	cleanupNetFn = func(context.Context, *pipeline.PipelineState) {}
	pollInterval = time.Millisecond
	nowFn = func() time.Time { clock = clock.Add(2 * time.Minute); return clock }
	return r
}

// invoke is the orchestrator Lambda invoked for the run.
func (r *notifyRun) invoke() error {
	return handler(context.Background(), r.event)
}

// record is the run's record as the orchestrator left it.
func (r *notifyRun) record() *pipeline.PipelineState {
	r.t.Helper()
	st, err := r.store.Get(context.Background(), r.state.PipelineID)
	if err != nil || st == nil {
		r.t.Fatalf("read the record: %v %v", st, err)
	}
	return st
}

// notifyLauncher launches a stage instance that is running at once, and is
// where the address confirms its subscription, if the case says it does.
type notifyLauncher struct {
	log     *callLog
	ec2     *fakeEC2
	sns     *fakeSNS
	confirm bool
}

func (l *notifyLauncher) RunInstances(_ context.Context, _ *ec2.RunInstancesInput, _ ...func(*ec2.Options)) (*ec2.RunInstancesOutput, error) {
	l.log.add("ec2:RunInstances")
	l.ec2.mu.Lock()
	id := fmt.Sprintf("i-%d", len(l.ec2.states)+1)
	l.ec2.states[id] = "running"
	l.ec2.mu.Unlock()
	if l.confirm {
		l.sns.confirm()
	}
	return &ec2.RunInstancesOutput{Instances: []ec2types.Instance{{
		InstanceId: aws.String(id), State: &ec2types.InstanceState{Name: ec2types.InstanceStateNameRunning},
	}}}, nil
}

// A pipeline whose definition sets notification_email sends its notification
// to that address on every way a run ends that notifies, launched as `spawn
// pipeline launch` launches it. The address is subscribed when the run
// starts, before any stage launches, so an address that confirms while the
// run is in flight receives the run's message: it used to be subscribed only
// by that message, which so never reached it.
func TestNotificationEmailEndToEnd(t *testing.T) {
	for _, tc := range notifyCases {
		t.Run(tc.name, func(t *testing.T) {
			r := launchNotifyRun(t, tc, notifyAddr, false)
			if err := r.invoke(); (err != nil) != tc.failed {
				t.Fatalf("handler: %v (failed=%v)", err, tc.failed)
			}
			r.assertNotified(tc)

			if tc.failed {
				// Lambda retries a failed async invocation; the retry finds
				// the run finished and sends nothing more.
				if err := r.invoke(); err != nil {
					t.Errorf("retried invocation: %v", err)
				}
				if n := len(r.sns.publishes()); n != 1 {
					t.Errorf("%d notifications after the retry, want 1", n)
				}
			}
		})
	}
}

// A run recorded by a spawn before #1733, whose record lacks the address its
// uploaded definition has, notifies the address once this orchestrator runs
// it, and the orchestrator's saves keep it in the record.
func TestNotificationEmailOfARunLaunchedBeforeTheFix(t *testing.T) {
	r := launchNotifyRun(t, notifyCases[0], notifyAddr, true)
	if r.state.NotificationEmail != "" {
		t.Fatal("the legacy record was written with the address")
	}
	if err := r.invoke(); err != nil {
		t.Fatal(err)
	}
	r.assertNotified(notifyCases[0])
}

// Without notification_email, no run sends anything or creates anything in
// SNS, however it ends.
func TestNoNotificationEmailEndToEnd(t *testing.T) {
	for _, tc := range notifyCases {
		t.Run(tc.name, func(t *testing.T) {
			r := launchNotifyRun(t, tc, "", false)
			if err := r.invoke(); (err != nil) != tc.failed {
				t.Fatalf("handler: %v (failed=%v)", err, tc.failed)
			}
			if got := r.record(); got.Status != tc.status {
				t.Fatalf("run ended %s, want %s: the case did not happen; calls %v", got.Status, tc.status, r.log.snapshot())
			}
			if calls := snsCalls(r.log); len(calls) != 0 {
				t.Errorf("a pipeline without notification_email called SNS: %v", calls)
			}
		})
	}
}

// assertNotified checks the run ended as the case does, and sent exactly its
// notification to the address, subscribed before any stage launched.
func (r *notifyRun) assertNotified(tc notifyCase) {
	t := r.t
	t.Helper()
	got := r.record()
	if got.Status != tc.status {
		t.Fatalf("run ended %s, want %s: the case did not happen; calls %v", got.Status, tc.status, r.log.snapshot())
	}
	if got.NotificationEmail != notifyAddr {
		t.Errorf("the record the orchestrator left has NotificationEmail %q, want %s", got.NotificationEmail, notifyAddr)
	}

	calls := r.log.snapshot()
	sub := slices.Index(calls, "sns:Subscribe email "+notifyAddr)
	if sub < 0 {
		t.Fatalf("%s was never subscribed; calls %v", notifyAddr, calls)
	}
	for i, c := range calls {
		if (c == "ec2:RunInstances" || strings.HasPrefix(c, "ec2:network") || strings.HasPrefix(c, "sns:Publish")) && i < sub {
			t.Errorf("%s came before the address was subscribed: it is subscribed when the run starts; calls %v", c, calls)
		}
	}

	pub := r.sns.publishes()
	if len(pub) != 1 {
		t.Fatalf("published %d notifications, want 1 (%q): %+v", len(pub), tc.subject, pub)
	}
	p := pub[0]
	if p.subject != tc.subject {
		t.Errorf("notification subject %q, want %q", p.subject, tc.subject)
	}
	if !strings.Contains(p.message, r.state.PipelineID) {
		t.Errorf("notification does not name the pipeline:\n%s", p.message)
	}
	if p.topicARN != "arn:aws:sns:us-east-1:123456789012:spawn-pipeline-"+r.state.PipelineID {
		t.Errorf("published to %s, not the pipeline's topic", p.topicARN)
	}
	if !slices.Equal(p.subscribed, []string{notifyAddr}) {
		t.Errorf("the topic's subscribers were %v when it published, want %s alone", p.subscribed, notifyAddr)
	}
	if tc.confirmed && !slices.Equal(p.delivered, []string{notifyAddr}) {
		t.Errorf("delivered to %v, want %s, which confirmed while the run was in flight", p.delivered, notifyAddr)
	}
}
