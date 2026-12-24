package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	awssdk "github.com/aws/aws-sdk-go-v2/aws"
	ddbtypes "github.com/aws/aws-sdk-go-v2/service/dynamodb/types"
	"github.com/spore-host/libs/lifecycle"
	"github.com/spore-host/libs/lifecycle/lifecycletest"

	spawnaws "github.com/spore-host/spawn/pkg/aws"
	"github.com/spore-host/spawn/pkg/lifecyclemark"
	"github.com/spore-host/spawn/pkg/pipeline"
)

// pipelineAWS answers what `spawn pipeline launch` reads before it creates
// anything: the caller's identity (STS), the pipeline's orchestration record
// (DynamoDB GetItem: none, or a run in flight) and a stage type's EFA support
// (EC2 DescribeInstanceTypes: no such type). Everything else, the first
// create included (IAM, for the stage instance profile), is refused, so the
// launch stops there. Each call is recorded, in order, in the sequence it
// shares with the lifecycle lease.
type pipelineAWS struct {
	mu        sync.Mutex
	seq       []string
	activeRun bool // GetItem answers a RUNNING run of the pipeline
	// creates: the run's S3 upload, DynamoDB record and Lambda invoke are
	// accepted, and their request bodies kept, so a launch whose stage
	// profile is faked (pipelineStageProfiles) runs to the end.
	creates  bool
	uploaded []byte // the S3 PutObject body
	record   []byte // the DynamoDB PutItem request
}

func (f *pipelineAWS) add(s string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.seq = append(f.seq, s)
}

func (f *pipelineAWS) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	action := r.Header.Get("X-Amz-Target")
	if action == "" {
		form, _ := url.ParseQuery(string(body))
		action = form.Get("Action")
	}
	switch {
	case action == "GetCallerIdentity":
		w.Header().Set("Content-Type", "text/xml")
		_, _ = io.WriteString(w, `<GetCallerIdentityResponse xmlns="https://sts.amazonaws.com/doc/2011-06-15/"><GetCallerIdentityResult><Arn>arn:aws:iam::123456789012:user/test</Arn><UserId>AIDATEST</UserId><Account>123456789012</Account></GetCallerIdentityResult><ResponseMetadata><RequestId>t</RequestId></ResponseMetadata></GetCallerIdentityResponse>`)
	case action == "DynamoDB_20120810.GetItem":
		f.add("dynamodb:GetItem")
		w.Header().Set("Content-Type", "application/x-amz-json-1.0")
		out := map[string]any{}
		if f.activeRun {
			out["Item"] = map[string]any{
				"pipeline_id": map[string]any{"S": "lease-pipeline"},
				"run_id":      map[string]any{"S": "20261216T000000Z-0000"},
				"status":      map[string]any{"S": string(pipeline.StatusRunning)},
			}
		}
		_ = json.NewEncoder(w).Encode(out)
	case action == "DescribeInstanceTypes":
		f.add("ec2:DescribeInstanceTypes")
		w.Header().Set("Content-Type", "text/xml")
		_, _ = io.WriteString(w, `<DescribeInstanceTypesResponse xmlns="http://ec2.amazonaws.com/doc/2016-11-15/"><requestId>t</requestId><instanceTypeSet/></DescribeInstanceTypesResponse>`)
	case f.creates && r.Method == http.MethodPut:
		f.add("s3:PutObject")
		f.mu.Lock()
		f.uploaded = body
		f.mu.Unlock()
		w.WriteHeader(http.StatusOK)
	case f.creates && action == "DynamoDB_20120810.PutItem":
		f.add("dynamodb:PutItem")
		f.mu.Lock()
		f.record = body
		f.mu.Unlock()
		w.Header().Set("Content-Type", "application/x-amz-json-1.0")
		_, _ = io.WriteString(w, `{}`)
	case f.creates && r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/invocations"):
		f.add("lambda:Invoke")
		w.WriteHeader(http.StatusAccepted)
	default:
		service := "unexpected"
		if r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/invocations") {
			service, action = "lambda", "Invoke"
		} else if r.Method == http.MethodPut {
			service, action = "s3", "PutObject"
		} else if strings.HasPrefix(action, "DynamoDB_") {
			service = "dynamodb"
		} else if action != "" {
			service = "iam" // the only query API left on the path
		}
		f.add(service + ":" + action)
		w.WriteHeader(http.StatusForbidden)
		w.Header().Set("Content-Type", "text/xml")
		_, _ = io.WriteString(w, `<ErrorResponse><Error><Type>Sender</Type><Code>AccessDenied</Code><Message>not in this fake</Message></Error><RequestId>t</RequestId></ErrorResponse>`)
	}
}

// pipelineLeaseRun is one `spawn pipeline launch` against pipelineAWS and a
// lifecycle lease of lifecycletest fakes: what it returned, the order of its
// lease and AWS calls, the fakes by table region, and what lifecyclemark
// told the user.
type pipelineLeaseRun struct {
	err     error
	seq     []string
	tables  map[string]*lifecycletest.Fake
	userOut string
	// With pipelineLease.creates: the uploaded definition and the record's
	// PutItem request. stderr is what the launch printed.
	uploaded, record []byte
	stderr           string
}

// launchPipelineWithLease runs runLaunchPipeline on the definition p, with
// the infra credentials the caller's own (SPAWN_INFRA_PROFILE=""), as in a
// self-hosted or single-account deployment, and the --region flag set to
// regionFlag.
func launchPipelineWithLease(t *testing.T, p *pipeline.Pipeline, regionFlag string, activeRun bool) pipelineLeaseRun {
	t.Helper()
	return launchPipeline(t, p, pipelineLease{regionFlag: regionFlag, activeRun: activeRun})
}

// pipelineLease is what launchPipeline runs a launch with.
type pipelineLease struct {
	regionFlag string
	activeRun  bool
	// createDelay is how many polls each new lease table answers CREATING
	// (lifecycletest.Fake.CreateDelay); held, the scopes whose lease a
	// teardown holds.
	createDelay int
	held        []string
	// creates runs the launch to the end: pipelineAWS.creates, with the stage
	// instance profile faked.
	creates bool
}

// launchPipeline is launchPipelineWithLease with the lease's tables in the
// test's hands. A mark's waits take no time.
func launchPipeline(t *testing.T, p *pipeline.Pipeline, o pipelineLease) pipelineLeaseRun {
	t.Helper()
	regionFlag, activeRun := o.regionFlag, o.activeRun
	dir := isolateAWSEnv(t)
	withLogDir(t, false)
	t.Setenv("HOME", dir)
	t.Setenv("USERPROFILE", dir)
	t.Setenv("AWS_ACCESS_KEY_ID", "AKIDTEST")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "secret")
	t.Setenv("AWS_REGION", "us-east-1")
	t.Setenv("AWS_MAX_ATTEMPTS", "1")
	t.Setenv("SPAWN_INFRA_PROFILE", "")

	file := filepath.Join(t.TempDir(), "pipeline.json")
	b, err := json.Marshal(p)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(file, b, 0o600); err != nil {
		t.Fatal(err)
	}

	f := &pipelineAWS{activeRun: activeRun, creates: o.creates}
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	t.Setenv("AWS_ENDPOINT_URL", srv.URL)

	prevBPA := pipelineBPACheck
	pipelineBPACheck = func(_ context.Context, _ *spawnaws.Client, cfg spawnaws.LaunchConfig) (spawnaws.BPACheck, error) {
		return spawnaws.BPACheck{BPA: spawnaws.BlockPublicAccess{Region: cfg.Region, Mode: spawnaws.BPAModeOff}}, nil
	}
	prevProfile := pipelineStageProfiles
	if o.creates {
		pipelineStageProfiles = func(*spawnaws.Client) stageProfileCreator { return fakeStageProfiles{} }
	}
	prevRegion, prevReplace, prevWait := flagRegion, flagReplace, flagWait
	flagRegion, flagReplace, flagWait = regionFlag, false, false
	t.Cleanup(func() {
		pipelineBPACheck, pipelineStageProfiles = prevBPA, prevProfile
		flagRegion, flagReplace, flagWait = prevRegion, prevReplace, prevWait
	})

	run := pipelineLeaseRun{tables: map[string]*lifecycletest.Fake{}}
	var debug, userOut bytes.Buffer
	restore := lifecyclemark.Override(func(_ awssdk.Config, region string) (lifecycle.API, error) {
		f.add("lease " + region)
		fk, ok := run.tables[region]
		if !ok {
			fk = lifecycletest.New()
			fk.CreateDelay = o.createDelay
			for _, s := range o.held {
				if leaseTableRegion(s) == region {
					holdSpawnLease(t, fk, s)
				}
			}
			run.tables[region] = fk
		}
		return fk, nil
	}, &userOut, func(format string, args ...any) { fmt.Fprintf(&debug, format+"\n", args...) })
	t.Cleanup(restore)
	t.Cleanup(lifecyclemark.OverrideSleep(func(context.Context, time.Duration) error { return nil }))

	run.stderr = captureStderr(t, func() {
		_ = captureStdout(t, func() { run.err = runLaunchPipeline(launchPipelineCmd, []string{file}) })
	})
	f.mu.Lock()
	run.seq = append([]string(nil), f.seq...)
	run.uploaded, run.record = f.uploaded, f.record
	f.mu.Unlock()
	run.userOut = userOut.String()
	if debug.Len() > 0 {
		t.Logf("lifecyclemark: %s", debug.String())
	}
	return run
}

// fakeStageProfiles stands in for IAM: the stage profile "exists".
type fakeStageProfiles struct{}

func (fakeStageProfiles) CreateOrGetInstanceProfile(context.Context, spawnaws.IAMRoleConfig) (string, error) {
	return "spawn-instance-test", nil
}

// marked reports whether the lease records spawn ACTIVE in scope.
func (r pipelineLeaseRun) marked(scope string) bool {
	region := scope
	if scope == lifecyclemark.ScopeGlobal {
		region = lifecyclemark.ControlRegion
	}
	f := r.tables[region]
	if f == nil {
		return false
	}
	it := f.Item(lifecycle.TableName, lifecycle.ItemKey(lifecyclemark.Tool, scope))
	s, ok := it["state"].(*ddbtypes.AttributeValueMemberS)
	return ok && s.Value == string(lifecycle.StateActive)
}

// leaseCalls is the lease calls in the sequence.
func (r pipelineLeaseRun) leaseCalls() []string {
	var out []string
	for _, s := range r.seq {
		if strings.HasPrefix(s, "lease ") {
			out = append(out, s)
		}
	}
	return out
}

// leasePipeline is a pipeline whose stages run in three regions, one of them
// twice and one by default (us-east-1).
func leasePipeline() *pipeline.Pipeline {
	return &pipeline.Pipeline{
		PipelineID: "lease-pipeline", PipelineName: "lease", S3Bucket: "my-pipeline-data",
		Stages: []pipeline.Stage{
			{StageID: "prep", InstanceType: "t3.micro", InstanceCount: 1, Region: "us-west-2", Command: "true"},
			{StageID: "train", InstanceType: "t3.micro", InstanceCount: 1, Command: "true", DependsOn: []string{"prep"}},
			{StageID: "eval", InstanceType: "t3.micro", InstanceCount: 1, Region: "eu-west-1", Command: "true", DependsOn: []string{"train"}},
			{StageID: "report", InstanceType: "t3.micro", InstanceCount: 1, Region: "us-west-2", Command: "true", DependsOn: []string{"eval"}},
		},
	}
}

// `spawn pipeline launch` marks spawn active in the lifecycle lease, in
// every region a stage launches in and globally, before it creates anything
// for the run (the stage instance profile is first) and so before it hands
// the run to the orchestrator (spawn#1721). The infra credentials here are
// the caller's own, an account an idle teardown can claim: without the mark,
// a teardown holding a stage region's lease is not waited for, and the
// orchestrator launches the stage into a region being torn down.
func TestPipelineLaunchMarksTheStageRegionsBeforeCreating(t *testing.T) {
	run := launchPipelineWithLease(t, leasePipeline(), "", false)
	if run.err == nil || !strings.Contains(run.err.Error(), "create stage instance profile") {
		t.Fatalf("launch: %v, want it stopped at the stage instance profile, which the fake refuses (calls: %v)", run.err, run.seq)
	}
	for _, scope := range []string{"us-east-1", "us-west-2", "eu-west-1", lifecyclemark.ScopeGlobal} {
		if !run.marked(scope) {
			t.Errorf("%s is not marked ACTIVE in the lease; a stage launches there (calls: %v)", scope, run.seq)
		}
	}
	firstCreate := slices.IndexFunc(run.seq, func(s string) bool { return strings.HasPrefix(s, "iam:") })
	if firstCreate < 0 {
		t.Fatalf("no IAM call: the launch did not reach the stage instance profile (calls: %v)", run.seq)
	}
	for _, want := range []string{"lease us-east-1", "lease us-west-2", "lease eu-west-1"} {
		if at := slices.Index(run.seq, want); at < 0 || at > firstCreate {
			t.Errorf("%q is not before the first create (%s): %v", want, run.seq[firstCreate], run.seq)
		}
	}
	if len(run.tables) != 3 {
		t.Errorf("lease tables touched in %d regions (%v), want the 3 the stages launch in", len(run.tables), run.leaseCalls())
	}
}

// A first launch in a self-hosted account creates the lease's table in each
// stage region, a few seconds each. Those waits are no teardown's: however
// long they take together, the launch says nothing of a teardown (the
// review of #1732; lifecyclemark counts only a teardown's waits, per
// scope), and marks every region.
func TestPipelineLaunchSaysNothingOfATeardownWhileTablesAreMade(t *testing.T) {
	p := leasePipeline()
	for i, r := range []string{"ap-south-1", "ca-central-1", "eu-central-1"} {
		p.Stages = append(p.Stages, pipeline.Stage{StageID: fmt.Sprintf("more%d", i), InstanceType: "t3.micro", InstanceCount: 1,
			Region: r, Command: "true", DependsOn: []string{"report"}})
	}
	run := launchPipeline(t, p, pipelineLease{createDelay: 4})
	if strings.Contains(run.userOut, "teardown") {
		t.Errorf("the tables being made printed %q: no teardown holds any lease", run.userOut)
	}
	for _, scope := range []string{"ap-south-1", "ca-central-1", "eu-central-1", "eu-west-1", "us-east-1", "us-west-2", lifecyclemark.ScopeGlobal} {
		if !run.marked(scope) {
			t.Errorf("%s is not marked ACTIVE (calls: %v)", scope, run.seq)
		}
	}
}

// A teardown still holding a stage region's lease after the mark's wait
// stops the launch before it creates an instance, profile or record
// (spawn#1726): no IAM, S3, record or orchestrator call, and the error says
// a teardown is running there. (Scopes already marked stay marked for up
// to an hour.) The user was told about the wait.
func TestPipelineLaunchStopsWhileATeardownRuns(t *testing.T) {
	run := launchPipeline(t, leasePipeline(), pipelineLease{held: []string{"eu-west-1"}})
	if !errors.Is(run.err, lifecyclemark.ErrTeardownRunning) || !strings.Contains(run.err.Error(), "eu-west-1") {
		t.Fatalf("launch: %v, want ErrTeardownRunning naming eu-west-1 (calls: %v)", run.err, run.seq)
	}
	for _, s := range run.seq {
		if strings.HasPrefix(s, "iam:") || strings.HasPrefix(s, "s3:") || strings.HasPrefix(s, "lambda:") || s == "dynamodb:PutItem" {
			t.Errorf("the launch went on to %q while a teardown runs: %v", s, run.seq)
		}
	}
	if !strings.Contains(run.userOut, "waiting for spawn's teardown lease in eu-west-1") {
		t.Errorf("the user was not told about the wait: %q", run.userOut)
	}
}

// --region names where the orchestrator runs (and creates the run's
// notification topic): marked too, though no stage launches there.
func TestPipelineLaunchMarksTheOrchestratorsRegion(t *testing.T) {
	run := launchPipelineWithLease(t, leasePipeline(), "ca-central-1", false)
	if !run.marked("ca-central-1") {
		t.Errorf("the orchestrator's region ca-central-1 is not marked (calls: %v)", run.seq)
	}
}

// A launch refused by a read-only check marks nothing: MarkActive has no
// undo, and a mark keeps the account in use for an hour. A run in flight
// (the record's status is not terminal) is refused before the mark, as is
// an efa_enabled stage whose type has no EFA.
func TestPipelineLaunchRefusesBeforeMarking(t *testing.T) {
	t.Run("a run in flight", func(t *testing.T) {
		run := launchPipelineWithLease(t, leasePipeline(), "", true)
		if run.err == nil || !strings.Contains(run.err.Error(), "lease-pipeline") {
			t.Fatalf("launch: %v, want the run in flight refused (calls: %v)", run.err, run.seq)
		}
		if l := run.leaseCalls(); len(l) > 0 {
			t.Errorf("a refused launch marked the lease: %v", run.seq)
		}
	})
	t.Run("a stage type without EFA", func(t *testing.T) {
		p := leasePipeline()
		p.Stages[2].EFAEnabled = true
		run := launchPipelineWithLease(t, p, "", false)
		if run.err == nil || !strings.Contains(run.err.Error(), "efa_enabled") {
			t.Fatalf("launch: %v, want the EFA stage refused (calls: %v)", run.err, run.seq)
		}
		if l := run.leaseCalls(); len(l) > 0 {
			t.Errorf("a refused launch marked the lease: %v", run.seq)
		}
	})
}

// The scopes: each stage's effective region (empty is us-east-1) and the
// orchestrator's, once each, sorted, then global.
func TestPipelineLeaseScopes(t *testing.T) {
	got := pipelineLeaseScopes(leasePipeline(), "us-west-2")
	want := []string{"eu-west-1", "us-east-1", "us-west-2", lifecyclemark.ScopeGlobal}
	if !slices.Equal(got, want) {
		t.Errorf("pipelineLeaseScopes = %v, want %v", got, want)
	}
	got = pipelineLeaseScopes(leasePipeline(), "ap-south-1")
	want = []string{"ap-south-1", "eu-west-1", "us-east-1", "us-west-2", lifecyclemark.ScopeGlobal}
	if !slices.Equal(got, want) {
		t.Errorf("pipelineLeaseScopes = %v, want %v", got, want)
	}
}

// In the source: the mark is after the read-only refusals and before the
// first create, the upload, the record and the orchestrator's invocation.
func TestPipelineLaunchMarksBeforeTheOrchestrator(t *testing.T) {
	calls := funcCalls(t, "pipeline.go")["runLaunchPipeline"]
	at := func(name string) int { return slices.Index(calls, name) }
	mark := at("Mark")
	if mark < 0 {
		t.Fatalf("runLaunchPipeline does not call lifecyclemark.Mark: %v", calls)
	}
	for _, before := range []string{"Get", "checkEFAStages", "warnPipelineBlockPublicAccess"} {
		if b := at(before); b < 0 || b > mark {
			t.Errorf("runLaunchPipeline calls %v: want %s before Mark", calls, before)
		}
	}
	for _, after := range []string{"CreateOrGetInstanceProfile", "PutObject", "createPipelineRecord", "Invoke"} {
		if a := at(after); a < 0 || a < mark {
			t.Errorf("runLaunchPipeline calls %v: want Mark before %s", calls, after)
		}
	}
}
