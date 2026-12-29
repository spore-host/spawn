package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	awssdk "github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/feature/dynamodb/attributevalue"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	ddbtypes "github.com/aws/aws-sdk-go-v2/service/dynamodb/types"
	"github.com/aws/smithy-go"
	"github.com/spore-host/libs/lifecycle"
	"github.com/spore-host/libs/lifecycle/lifecycletest"

	"github.com/spore-host/spawn/pkg/lifecyclemark"
	"github.com/spore-host/spawn/pkg/scheduler"
	"github.com/spore-host/spawn/pkg/testutil"
)

// scheduleAWS answers what `spawn schedule resume` calls: the caller's
// identity (STS, account 123456789012, for the infra and the compute
// credentials alike), the schedule's record (DynamoDB GetItem: rec, or none
// when rec is nil), the record's status write (UpdateItem) and the
// EventBridge schedule's (UpdateSchedule, recorded with the State it sets).
// Each is recorded, in order, in the sequence it shares with the lease.
type scheduleAWS struct {
	mu     sync.Mutex
	seq    []string
	record map[string]any // the record as DynamoDB's wire JSON; nil: none
	// profiles are the compute account's instance profiles, by name: their
	// tags. IAM's GetInstanceProfile and TagInstanceProfile answer from
	// them (recorded with the profile's name), and tagDenied refuses every
	// TagInstanceProfile as AccessDenied (spawn#1802).
	profiles  map[string]map[string]string
	tagDenied bool
}

func (f *scheduleAWS) add(s string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.seq = append(f.seq, s)
}

func (f *scheduleAWS) ServeHTTP(w http.ResponseWriter, r *http.Request) {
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
		if f.record != nil {
			out["Item"] = f.record
		}
		_ = json.NewEncoder(w).Encode(out)
	case action == "DynamoDB_20120810.UpdateItem":
		f.add("dynamodb:UpdateItem")
		w.Header().Set("Content-Type", "application/x-amz-json-1.0")
		_, _ = io.WriteString(w, `{}`)
	case action == "GetInstanceProfile" || action == "TagInstanceProfile":
		f.instanceProfile(w, action, body)
	case r.Method == http.MethodPut && strings.HasPrefix(r.URL.Path, "/schedules/"):
		var in struct{ State string }
		_ = json.Unmarshal(body, &in)
		f.add("scheduler:UpdateSchedule " + in.State)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"ScheduleArn":"arn:aws:scheduler:us-east-1:123456789012:schedule/default/x"}`)
	default:
		f.add("unexpected " + action + " " + r.Method + " " + r.URL.Path)
		w.WriteHeader(http.StatusForbidden)
		_, _ = io.WriteString(w, `{"__type":"AccessDeniedException","message":"not in this fake"}`)
	}
}

// instanceProfile answers IAM's GetInstanceProfile or TagInstanceProfile
// (the query protocol's form body) from f.profiles, in IAM's XML.
func (f *scheduleAWS) instanceProfile(w http.ResponseWriter, action string, body []byte) {
	form, _ := url.ParseQuery(string(body))
	name := form.Get("InstanceProfileName")
	f.add("iam:" + action + " " + name)
	reply := func(status int, v any) {
		w.Header().Set("Content-Type", "text/xml")
		w.WriteHeader(status)
		_ = xml.NewEncoder(w).Encode(v)
	}
	iamErr := func(status int, code string) {
		reply(status, iamXMLError{Type: "Sender", Code: code, Message: code + " in this fake", RequestID: "t"})
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	tags, ok := f.profiles[name]
	switch {
	case !ok:
		iamErr(http.StatusNotFound, "NoSuchEntity")
	case action == "TagInstanceProfile" && f.tagDenied:
		iamErr(http.StatusForbidden, "AccessDenied")
	case action == "TagInstanceProfile":
		for i := 1; form.Has(fmt.Sprintf("Tags.member.%d.Key", i)); i++ {
			tags[form.Get(fmt.Sprintf("Tags.member.%d.Key", i))] = form.Get(fmt.Sprintf("Tags.member.%d.Value", i))
		}
		reply(http.StatusOK, iamXMLTagProfile{RequestID: "t"})
	default:
		out := iamXMLGetProfile{Name: name, ID: "AIPATEST", Path: "/", Arn: "arn:aws:iam::123456789012:instance-profile/" + name,
			CreateDate: "2026-01-01T00:00:00Z", RequestID: "t"}
		for k, v := range tags {
			out.Tags = append(out.Tags, iamXMLTag{Key: k, Value: v})
		}
		reply(http.StatusOK, out)
	}
}

// IAM's query-protocol XML, for the answers instanceProfile gives.
type (
	iamXMLError struct {
		XMLName   xml.Name `xml:"https://iam.amazonaws.com/doc/2010-05-08/ ErrorResponse"`
		Type      string   `xml:"Error>Type"`
		Code      string   `xml:"Error>Code"`
		Message   string   `xml:"Error>Message"`
		RequestID string   `xml:"RequestId"`
	}
	iamXMLTagProfile struct {
		XMLName   xml.Name `xml:"https://iam.amazonaws.com/doc/2010-05-08/ TagInstanceProfileResponse"`
		RequestID string   `xml:"ResponseMetadata>RequestId"`
	}
	iamXMLTag struct {
		Key   string `xml:"Key"`
		Value string `xml:"Value"`
	}
	iamXMLGetProfile struct {
		XMLName    xml.Name    `xml:"https://iam.amazonaws.com/doc/2010-05-08/ GetInstanceProfileResponse"`
		ID         string      `xml:"GetInstanceProfileResult>InstanceProfile>InstanceProfileId"`
		Name       string      `xml:"GetInstanceProfileResult>InstanceProfile>InstanceProfileName"`
		Path       string      `xml:"GetInstanceProfileResult>InstanceProfile>Path"`
		Arn        string      `xml:"GetInstanceProfileResult>InstanceProfile>Arn"`
		CreateDate string      `xml:"GetInstanceProfileResult>InstanceProfile>CreateDate"`
		Tags       []iamXMLTag `xml:"GetInstanceProfileResult>InstanceProfile>Tags>member"`
		RequestID  string      `xml:"ResponseMetadata>RequestId"`
	}
)

// scheduleLeaseRun is one `spawn schedule resume` against scheduleAWS and a
// lifecycle lease of lifecycletest fakes.
type scheduleLeaseRun struct {
	err    error
	out    string // what the command wrote to stderr
	seq    []string
	tables map[string]*lifecycletest.Fake
	log    string // the standard log, spawn's diagnostic log
	stdLog *bytes.Buffer
}

// scheduleParams is what downloadScheduleParams returns in a test: the
// schedule's uploaded params, or err.
type scheduleParams struct {
	pf  *ParamFileFormat
	err error
}

// multiRegionParams is a schedule's params whose rows launch in us-west-2
// and ap-south-1, and, by the defaults, ca-central-1.
func multiRegionParams() *ParamFileFormat {
	return &ParamFileFormat{
		Defaults: map[string]interface{}{"region": "ca-central-1", "instance_type": "t3.micro"},
		Params:   []map[string]interface{}{{"trial": "a"}, {"trial": "b", "region": "us-west-2"}, {"trial": "c", "region": "ap-south-1"}},
	}
}

// resumeScheduleWithLease runs runScheduleResume on rec (nil: no such
// schedule) whose uploaded params are multiRegionParams, with the infra and
// compute credentials the caller's own.
func resumeScheduleWithLease(t *testing.T, rec *scheduler.ScheduleRecord) scheduleLeaseRun {
	t.Helper()
	return resumeScheduleWith(t, rec, scheduleParams{pf: multiRegionParams()})
}

// resumeScheduleWith is resumeScheduleWithLease with the params in the
// test's hands.
func resumeScheduleWith(t *testing.T, rec *scheduler.ScheduleRecord, params scheduleParams) scheduleLeaseRun {
	t.Helper()
	return resumeScheduleOn(t, &scheduleAWS{}, rec, params)
}

// resumeScheduleOn is resumeScheduleWith against f, whose instance profiles
// the test sets.
func resumeScheduleOn(t *testing.T, f *scheduleAWS, rec *scheduler.ScheduleRecord, params scheduleParams) scheduleLeaseRun {
	t.Helper()
	id := "sched-20261216-000000"
	if rec != nil {
		id = rec.ScheduleID
		item, err := attributevalue.MarshalMap(rec)
		if err != nil {
			t.Fatal(err)
		}
		f.record = map[string]any{}
		for k, v := range item {
			f.record[k] = ddbWire(t, v)
		}
	}
	prev := downloadScheduleParams
	downloadScheduleParams = func(_ context.Context, _ *scheduler.Client, r *scheduler.ScheduleRecord) (*ParamFileFormat, error) {
		f.add("s3:GetObject " + r.S3ParamsKey)
		return params.pf, params.err
	}
	t.Cleanup(func() { downloadScheduleParams = prev })
	run := scheduleLeaseEnv(t, f)
	// Run outside cobra, so the command's context is the test's.
	scheduleResumeCmd.SetContext(context.Background())
	run.out = captureStderr(t, func() { run.err = runScheduleResume(scheduleResumeCmd, []string{id}) })
	return finishScheduleRun(run, f)
}

// scheduleLeaseEnv points the AWS SDK at f, with the caller's own
// credentials for infra and compute alike, and the lifecycle lease at
// lifecycletest fakes. The run it returns is finished by finishScheduleRun.
func scheduleLeaseEnv(t *testing.T, f *scheduleAWS) *scheduleLeaseRun {
	t.Helper()
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	return scheduleLeaseEnvAt(t, srv.URL, f.add)
}

// scheduleLeaseEnvAt is scheduleLeaseEnv with the AWS SDK pointed at
// endpoint, and each lease client recorded with add.
func scheduleLeaseEnvAt(t *testing.T, endpoint string, add func(string)) *scheduleLeaseRun {
	t.Helper()
	dir := isolateAWSEnv(t)
	withLogDir(t, false)
	t.Setenv("HOME", dir)
	t.Setenv("USERPROFILE", dir)
	t.Setenv("AWS_ACCESS_KEY_ID", "AKIDTEST")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "secret")
	t.Setenv("AWS_REGION", "us-east-1")
	t.Setenv("AWS_MAX_ATTEMPTS", "1")
	t.Setenv("SPAWN_INFRA_PROFILE", "")
	t.Setenv("SPAWN_COMPUTE_PROFILE", "")
	_ = os.Unsetenv("SPAWN_COMPUTE_PROFILE")

	t.Setenv("AWS_ENDPOINT_URL", endpoint)

	run := &scheduleLeaseRun{tables: map[string]*lifecycletest.Fake{}}
	restore := lifecyclemark.Override(func(_ awssdk.Config, region string) (lifecycle.API, error) {
		add("lease " + region)
		fk, ok := run.tables[region]
		if !ok {
			fk = lifecycletest.New()
			run.tables[region] = fk
		}
		return fk, nil
	}, io.Discard, func(string, ...any) {})
	t.Cleanup(restore)
	run.stdLog = &bytes.Buffer{}
	prevLog := log.Writer()
	log.SetOutput(run.stdLog)
	t.Cleanup(func() { log.SetOutput(prevLog) })
	return run
}

// finishScheduleRun records what the run r called (on f) and logged.
func finishScheduleRun(r *scheduleLeaseRun, f *scheduleAWS) scheduleLeaseRun {
	f.mu.Lock()
	r.seq = append([]string(nil), f.seq...)
	f.mu.Unlock()
	r.log = r.stdLog.String()
	return *r
}

// marked reports whether the lease records spawn ACTIVE in scope.
func (r scheduleLeaseRun) marked(scope string) bool {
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

func (r scheduleLeaseRun) leaseCalls() []string {
	var out []string
	for _, s := range r.seq {
		if strings.HasPrefix(s, "lease ") {
			out = append(out, s)
		}
	}
	return out
}

// pausedSchedule is a paused schedule whose sweeps launch in eu-west-1 of
// account 123456789012, the compute credentials' account here.
func pausedSchedule() *scheduler.ScheduleRecord {
	now := time.Date(2026, 12, 16, 0, 0, 0, 0, time.UTC)
	return &scheduler.ScheduleRecord{
		ScheduleID: "sched-20261216-lease", UserID: "123456789012", ScheduleName: "lease",
		CreatedAt: now, UpdatedAt: now, ScheduleExpression: "cron(0 2 * * ? *)", ScheduleType: "recurring",
		Timezone: "UTC", NextExecutionTime: now.Add(2 * time.Hour), S3ParamsKey: "schedules/x/params.json",
		SweepName: "lease", MaxConcurrent: 1, Region: "eu-west-1", AWSAccountID: "123456789012",
		Status: string(scheduler.ScheduleStatusPaused),
	}
}

// `spawn schedule resume` marks spawn active, in the record's account, in
// every region the schedule's sweeps launch in and globally, before it
// writes anything: before the record goes active and before the EventBridge
// schedule is ENABLED (spawn#1722). A paused schedule is not pending to the
// reaper, so its account may be idle and a teardown running; once ENABLED
// it fires, and the sweep orchestrator launches each row in its own region
// (the review of #1734). The regions are the ones create stored on the
// record (LeaseRegions), so nothing else is read for them: no S3 call. They
// differ from the params' here, so marking the params' instead is seen.
func TestScheduleResumeMarksTheRegionsItsRecordStores(t *testing.T) {
	rec := pausedSchedule()
	rec.LeaseRegions = []string{"ap-south-1", "eu-west-1", "sa-east-1"}
	run := resumeScheduleWithLease(t, rec)
	if run.err != nil {
		t.Fatalf("resume: %v (calls: %v)", run.err, run.seq)
	}
	for _, s := range run.seq {
		if strings.HasPrefix(s, "s3:") || strings.HasPrefix(s, "unexpected ") {
			t.Errorf("a resume whose record stores its regions called %q; it needs nothing but the record (calls: %v)", s, run.seq)
		}
	}
	want := []string{"ap-south-1", "eu-west-1", "sa-east-1", lifecyclemark.ScopeGlobal}
	for _, scope := range want {
		if !run.marked(scope) {
			t.Errorf("%s is not marked ACTIVE in the lease; the record says the schedule's sweeps launch there (calls: %v)", scope, run.seq)
		}
	}
	assertMarkedBeforeTheResumeWrites(t, run)
	if len(run.tables) != len(want) {
		t.Errorf("lease tables touched in %d regions (%v), want the record's %d and the control region's",
			len(run.tables), run.leaseCalls(), len(want)-1)
	}
}

// A record written before create stored its regions has none, so a resume
// reads them from the schedule's uploaded params (with the infra
// credentials, as scheduler-handler reads them) and marks every one:
// ca-central-1 (the defaults', for the row with none), us-west-2 and
// ap-south-1 (two rows'), and global. Not eu-west-1, the record's region: no
// row launches there (spawn#1736).
func TestScheduleResumeOfAnOlderRecordMarksEveryRegionItsParamsName(t *testing.T) {
	run := resumeScheduleWithLease(t, pausedSchedule())
	if run.err != nil {
		t.Fatalf("resume: %v (calls: %v)", run.err, run.seq)
	}
	read := slices.Index(run.seq, "s3:GetObject schedules/x/params.json")
	if read < 0 {
		t.Fatalf("a resume of a record without its regions did not read its params: %v", run.seq)
	}
	want := []string{"ap-south-1", "ca-central-1", "us-west-2", lifecyclemark.ScopeGlobal}
	for _, scope := range want {
		if !run.marked(scope) {
			t.Errorf("%s is not marked ACTIVE in the lease; the schedule's sweeps launch there (calls: %v)", scope, run.seq)
		}
	}
	for i, s := range run.seq {
		if strings.HasPrefix(s, "lease ") && i < read {
			t.Errorf("the lease was marked (%s) before the params were read: %v", s, run.seq)
		}
	}
	assertMarkedBeforeTheResumeWrites(t, run)
	if _, ok := run.tables["eu-west-1"]; ok {
		t.Errorf("eu-west-1 (the record's region) was marked, and no row launches there: %v", run.leaseCalls())
	}
	if len(run.tables) != len(want) {
		t.Errorf("lease tables touched in %d regions (%v), want the %d the sweeps launch in and the control region's",
			len(run.tables), run.leaseCalls(), len(want)-1)
	}
}

// assertMarkedBeforeTheResumeWrites fails t unless run ENABLED the schedule,
// and made every lease call before the record's write and the ENABLE.
func assertMarkedBeforeTheResumeWrites(t *testing.T, run scheduleLeaseRun) {
	t.Helper()
	enabled := slices.Index(run.seq, "scheduler:UpdateSchedule ENABLED")
	if enabled < 0 {
		t.Fatalf("the schedule was not ENABLED: %v", run.seq)
	}
	firstWrite := slices.Index(run.seq, "dynamodb:UpdateItem")
	for i, s := range run.seq {
		if strings.HasPrefix(s, "lease ") && (i > enabled || firstWrite >= 0 && i > firstWrite) {
			t.Errorf("the lease was marked (%s) after the resume's first write: %v", s, run.seq)
		}
	}
}

// A record from before create stored its regions, whose params cannot be
// read, refuses the resume before anything is written (the review of
// #1734): its regions are not known, and marking fewer would leave the
// others unfenced. The refusal says the schedule predates the stored
// regions, how to re-create it with them, and, for whoever can grant it,
// the object and the permission the read needs.
func TestScheduleResumeOfAnOlderRecordRefusesWhenItsParamsCannotBeRead(t *testing.T) {
	for name, err := range map[string]error{
		"access denied": &smithy.GenericAPIError{Code: "AccessDenied", Message: "Access Denied"},
		"no such key":   &smithy.GenericAPIError{Code: "NoSuchKey", Message: "The specified key does not exist."},
		"undecodable":   errors.New("decode params: yaml: line 1: did not find expected key"),
	} {
		t.Run(name, func(t *testing.T) {
			run := resumeScheduleWith(t, pausedSchedule(), scheduleParams{err: err})
			if run.err == nil {
				t.Fatalf("the resume went on (calls: %v)", run.seq)
			}
			for _, want := range []string{
				"Nothing was changed",
				"created before spawn stored a schedule's regions on its record",
				"`spawn schedule cancel sched-20261216-lease` then `spawn schedule create`",
				"s3:GetObject on s3://spawn-schedules-eu-west-1/schedules/x/params.json",
				err.Error(),
			} {
				if !strings.Contains(run.err.Error(), want) {
					t.Errorf("the refusal does not say %q:\n%v", want, run.err)
				}
			}
			for _, s := range run.seq {
				if strings.HasPrefix(s, "lease ") || s == "dynamodb:UpdateItem" || strings.HasPrefix(s, "scheduler:") {
					t.Errorf("a resume whose params could not be read wrote %q: %v", s, run.seq)
				}
			}
		})
	}
}

// scheduleCreateRun is one `spawn schedule create` run to its end against
// Substrate, with the lease of lifecycletest fakes.
type scheduleCreateRun struct {
	err     error
	out     string
	seq     []string // each AWS operation, and each lease client ("lease <region>"), in order
	lease   *scheduleLeaseRun
	records []scheduler.ScheduleRecord
	env     *testutil.TestEnv // the Substrate the create ran against
}

// awsOpRecorder passes each request to next, and records its operation: the
// X-Amz-Target's, the query protocol's Action, or the REST method and path.
type awsOpRecorder struct {
	mu   sync.Mutex
	seq  []string
	next http.Handler
}

func (r *awsOpRecorder) add(s string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.seq = append(r.seq, s)
}

func (r *awsOpRecorder) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	body, _ := io.ReadAll(req.Body)
	req.Body = io.NopCloser(bytes.NewReader(body))
	op := req.Header.Get("X-Amz-Target")
	if i := strings.LastIndex(op, "."); i >= 0 {
		op = op[i+1:]
	}
	if op == "" && strings.HasPrefix(req.Header.Get("Content-Type"), "application/x-www-form-urlencoded") {
		form, _ := url.ParseQuery(string(body))
		op = form.Get("Action")
	}
	if op == "" {
		op = req.Method + " " + req.URL.Path
	}
	r.add(op)
	r.next.ServeHTTP(w, req)
}

// awsWrite reports whether the recorded operation op creates or changes
// something: a REST PUT, POST or DELETE, or an action that does.
func awsWrite(op string) bool {
	if strings.HasPrefix(op, "PUT ") || strings.HasPrefix(op, "DELETE ") {
		return true
	}
	if path, ok := strings.CutPrefix(op, "POST "); ok {
		// A REST-JSON read is a POST too (account:GetAccountInformation).
		last := path[strings.LastIndex(path, "/")+1:]
		for _, p := range []string{"get", "list", "describe"} {
			if strings.HasPrefix(last, p) {
				return false
			}
		}
		return true
	}
	for _, p := range []string{"Create", "Put", "Add", "Attach", "Tag", "Import", "Update", "Delete", "Associate", "Authorize"} {
		if strings.HasPrefix(op, p) {
			return true
		}
	}
	return false
}

// createScheduleOnSubstrate runs `spawn schedule create --at ... --region
// eu-west-1` on the params file paramsYAML, against Substrate, and returns
// what it called and the schedule records it left.
func createScheduleOnSubstrate(t *testing.T, paramsYAML string) scheduleCreateRun {
	t.Helper()
	return createScheduleOnSubstrateWith(t, paramsYAML, nil, nil)
}

// createScheduleOnSubstrateWith is createScheduleOnSubstrate with Substrate
// seeded first, by seed with Substrate's config, and each request the
// create makes passed through wrap, which may answer it itself. Either may
// be nil.
func createScheduleOnSubstrateWith(t *testing.T, paramsYAML string, seed func(awssdk.Config), wrap func(http.Handler) http.Handler) scheduleCreateRun {
	t.Helper()
	env := testutil.SubstrateServer(t)
	ctx := context.Background()
	if _, err := env.DynamoClient().CreateTable(ctx, &dynamodb.CreateTableInput{
		TableName:            awssdk.String(scheduler.TableName),
		BillingMode:          ddbtypes.BillingModePayPerRequest,
		AttributeDefinitions: []ddbtypes.AttributeDefinition{{AttributeName: awssdk.String("schedule_id"), AttributeType: ddbtypes.ScalarAttributeTypeS}},
		KeySchema:            []ddbtypes.KeySchemaElement{{AttributeName: awssdk.String("schedule_id"), KeyType: ddbtypes.KeyTypeHash}},
	}); err != nil {
		t.Fatalf("create table: %v", err)
	}
	if seed != nil {
		seed(env.AWSConfig)
	}
	target, err := url.Parse(env.URL)
	if err != nil {
		t.Fatal(err)
	}
	var next http.Handler = httputil.NewSingleHostReverseProxy(target)
	if wrap != nil {
		next = wrap(next)
	}
	rec := &awsOpRecorder{next: next}
	proxy := httptest.NewServer(rec)
	t.Cleanup(proxy.Close)
	lease := scheduleLeaseEnvAt(t, proxy.URL, rec.add)

	file := filepath.Join(t.TempDir(), "params.yaml")
	if err := os.WriteFile(file, []byte(paramsYAML), 0o600); err != nil {
		t.Fatal(err)
	}
	prevAt, prevCron, prevRegion, prevName := scheduleAt, scheduleCron, scheduleRegion, scheduleName
	scheduleAt, scheduleCron, scheduleRegion, scheduleName = "2027-01-01T00:00:00Z", "", "eu-west-1", "lease"
	t.Cleanup(func() {
		scheduleAt, scheduleCron, scheduleRegion, scheduleName = prevAt, prevCron, prevRegion, prevName
	})
	scheduleCreateCmd.SetContext(ctx)
	var run scheduleCreateRun
	run.out = captureStderr(t, func() { run.err = runScheduleCreate(scheduleCreateCmd, []string{file}) })
	rec.mu.Lock()
	run.seq = append([]string(nil), rec.seq...)
	rec.mu.Unlock()
	run.lease = lease
	run.env = env
	scan, err := env.DynamoClient().Scan(ctx, &dynamodb.ScanInput{TableName: awssdk.String(scheduler.TableName)})
	if err != nil {
		t.Fatalf("scan %s: %v", scheduler.TableName, err)
	}
	for _, it := range scan.Items {
		var r scheduler.ScheduleRecord
		if err := attributevalue.UnmarshalMap(it, &r); err != nil {
			t.Fatal(err)
		}
		run.records = append(run.records, r)
	}
	return run
}

// multiRegionParamsYAML is multiRegionParams as a file, with an AMI in the
// defaults so seeding resolves none: rows in ca-central-1 (the defaults'),
// us-west-2 and ap-south-1, none in eu-west-1 (--region).
const multiRegionParamsYAML = `defaults:
  region: ca-central-1
  instance_type: t3.micro
  ami: ami-0123456789abcdef0
params:
  - trial: a
  - trial: b
    region: us-west-2
  - trial: c
    region: ap-south-1
`

// `spawn schedule create` marks every region the orchestrator will launch
// its rows in, and global, before it creates anything for the schedule (the
// review of #1734): it used to mark only --region. Not --region itself when
// no row lands there (spawn#1736): the defaults name another region, so a
// mark there would only make a lease table. The create runs to its end.
func TestScheduleCreateMarksEveryRegionItsParamsName(t *testing.T) {
	run := createScheduleOnSubstrate(t, multiRegionParamsYAML)
	if run.err != nil {
		t.Fatalf("create: %v\n%s", run.err, run.out)
	}
	for _, scope := range []string{"ap-south-1", "ca-central-1", "us-west-2", lifecyclemark.ScopeGlobal} {
		if !run.lease.marked(scope) {
			t.Errorf("%s is not marked ACTIVE in the lease; the schedule's sweeps launch there (calls: %v)", scope, run.seq)
		}
	}
	if _, ok := run.lease.tables["eu-west-1"]; ok {
		t.Errorf("eu-west-1 (--region) was marked, and no row launches there: %v", run.seq)
	}
	firstWrite := slices.IndexFunc(run.seq, awsWrite)
	if firstWrite < 0 {
		t.Fatalf("the create wrote nothing: %v", run.seq)
	}
	for i, s := range run.seq {
		if strings.HasPrefix(s, "lease ") && i > firstWrite {
			t.Errorf("the lease was marked (%s) after the create's first write (%s): %v", s, run.seq[firstWrite], run.seq)
		}
	}
}

// `spawn schedule create` stores the regions it marked on the schedule's
// record (LeaseRegions), so `spawn schedule resume` marks them again from
// the record alone, with no S3 call (the review of #1734).
func TestScheduleCreateStoresTheRegionsItMarks(t *testing.T) {
	run := createScheduleOnSubstrate(t, multiRegionParamsYAML)
	if run.err != nil {
		t.Fatalf("create: %v\n%s", run.err, run.out)
	}
	if len(run.records) != 1 {
		t.Fatalf("%d schedule records, want the one the create wrote", len(run.records))
	}
	want := []string{"ap-south-1", "ca-central-1", "us-west-2"}
	if got := run.records[0].LeaseRegions; !slices.Equal(got, want) {
		t.Errorf("the record stores lease regions %v, want %v, the regions the create marked", got, want)
	}
}

// What `spawn schedule create` refuses while seeding its params only reads,
// and is refused before the lease is marked (the review of #1734): a mark
// has no undo, and the create marks every region its params name, each a
// lease table. An iam_role the orchestrator cannot pass
// (refuseUnpassableDetachedProfiles), and a Spot member that would stop
// (detachedSpotGuard, in the bootstrap), each refuse it with no lease call
// and nothing created.
func TestScheduleCreateRefusesBeforeMarking(t *testing.T) {
	for name, tc := range map[string]struct{ params, refusal string }{
		"an iam_role the orchestrator cannot pass": {
			strings.Replace(multiRegionParamsYAML, "  - trial: a\n", "  - trial: a\n    iam_role: AdminRole\n", 1), "AdminRole"},
		"a Spot member that would stop": {
			strings.Replace(multiRegionParamsYAML, "  - trial: a\n", "  - trial: a\n    spot: true\n    on_complete: stop\n", 1), "Spot"},
	} {
		t.Run(name, func(t *testing.T) {
			run := createScheduleOnSubstrate(t, tc.params)
			if run.err == nil || !strings.Contains(run.err.Error(), tc.refusal) {
				t.Fatalf("create: %v, want its refusal naming %q:\n%s", run.err, tc.refusal, run.out)
			}
			for _, s := range run.seq {
				if strings.HasPrefix(s, "lease ") || awsWrite(s) {
					t.Errorf("a create refused while seeding called %q (%v): %v", s, run.err, run.seq)
				}
			}
			if len(run.records) != 0 {
				t.Errorf("a refused create left %d schedule records", len(run.records))
			}
		})
	}
}

// The scopes a schedule marks: every region sweepRegions finds in its
// params (what create stores on the record), then global.
func TestScheduleLeaseScopes(t *testing.T) {
	regions := sweepRegions(multiRegionParams(), "eu-west-1")
	got := scheduleLeaseScopes(regions)
	want := []string{"ap-south-1", "ca-central-1", "us-west-2", lifecyclemark.ScopeGlobal}
	if !slices.Equal(got, want) {
		t.Errorf("scheduleLeaseScopes = %v, want %v", got, want)
	}
	if !slices.Equal(regions, want[:len(want)-1]) {
		t.Errorf("scheduleLeaseScopes changed the regions it was given: %v", regions)
	}
}

// sweepRegions is where the orchestrator places a sweep's rows
// (sweep.GroupParamsByRegion; NewScheduledSweepRecord for a schedule): a
// row's own region, else the defaults', else def. def, or the defaults'
// region, only when a row falls back to it (spawn#1736).
func TestSweepRegions(t *testing.T) {
	row := func(r string) map[string]interface{} {
		if r == "" {
			return map[string]interface{}{"trial": "x"}
		}
		return map[string]interface{}{"region": r}
	}
	for _, tc := range []struct {
		name     string
		defaults map[string]interface{}
		rows     []map[string]interface{}
		def      string
		want     []string
	}{
		{"a row with no region goes to def", nil, []map[string]interface{}{row(""), row("us-west-2")}, "eu-west-1", []string{"eu-west-1", "us-west-2"}},
		{"the defaults' region, not def", map[string]interface{}{"region": "ca-central-1"}, []map[string]interface{}{row(""), row("us-west-2")}, "eu-west-1", []string{"ca-central-1", "us-west-2"}},
		{"the defaults' region and no def, no --region", map[string]interface{}{"region": "ca-central-1"}, []map[string]interface{}{row("")}, "us-east-1", []string{"ca-central-1"}},
		{"every row its own: neither def nor the defaults'", map[string]interface{}{"region": "ca-central-1"}, []map[string]interface{}{row("us-west-2"), row("ap-south-1")}, "eu-west-1", []string{"ap-south-1", "us-west-2"}},
		{"an empty def adds nothing", nil, []map[string]interface{}{row(""), row("sa-east-1")}, "", []string{"sa-east-1"}},
		{"an empty region is no region", map[string]interface{}{"region": ""}, []map[string]interface{}{{"region": ""}}, "eu-west-1", []string{"eu-west-1"}},
		{"no rows: nothing launches", map[string]interface{}{"region": "ca-central-1"}, nil, "eu-west-1", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := sweepRegions(&ParamFileFormat{Defaults: tc.defaults, Params: tc.rows}, tc.def)
			if !slices.Equal(got, tc.want) {
				t.Errorf("sweepRegions = %v, want %v", got, tc.want)
			}
		})
	}
	if got := sweepRegions(nil, "eu-west-1"); !slices.Equal(got, []string{"eu-west-1"}) {
		t.Errorf("sweepRegions(nil) = %v, want def", got)
	}
}

// With compute credentials for another account than the record's, nothing
// is marked (they cannot mark that account's lease: spawn#1675's rule), the
// diagnostic log says why, and the resume goes on. A record without an
// account (from before #1026), from which scheduler-handler starts no
// sweep, marks nothing either.
func TestScheduleResumeMarksOnlyInTheRecordsAccount(t *testing.T) {
	for name, account := range map[string]string{"another account": "999988887777", "no account": ""} {
		t.Run(name, func(t *testing.T) {
			rec := pausedSchedule()
			rec.AWSAccountID = account
			run := resumeScheduleWithLease(t, rec)
			if run.err != nil {
				t.Fatalf("resume: %v (calls: %v)", run.err, run.seq)
			}
			if !slices.Contains(run.seq, "scheduler:UpdateSchedule ENABLED") {
				t.Errorf("the schedule was not ENABLED: %v", run.seq)
			}
			if l := run.leaseCalls(); len(l) > 0 {
				t.Errorf("marked the lease with credentials for another account than the record's %q: %v", account, run.seq)
			}
			if account != "" && (!strings.Contains(run.log, "not marking spawn active for resumed schedule") || !strings.Contains(run.log, account)) {
				t.Errorf("the diagnostic log does not say why nothing was marked: %q", run.log)
			}
		})
	}
}

// A resume refused from the record alone writes nothing, not even the
// lease: MarkActive has no undo. A cancelled or completed schedule cannot
// run again, and one that is gone cannot be resumed.
func TestScheduleResumeRefusesBeforeMarking(t *testing.T) {
	for _, status := range []scheduler.ScheduleStatus{scheduler.ScheduleStatusCancelled, scheduler.ScheduleStatusCompleted, ""} {
		name := string(status)
		if status == "" {
			name = "gone"
		}
		t.Run(name, func(t *testing.T) {
			var rec *scheduler.ScheduleRecord
			if status != "" {
				rec = pausedSchedule()
				rec.Status = string(status)
			}
			run := resumeScheduleWithLease(t, rec)
			if run.err == nil {
				t.Fatalf("resumed a %s schedule (calls: %v)", name, run.seq)
			}
			if status != "" && !strings.Contains(run.err.Error(), "cannot run again") {
				t.Errorf("err = %v, want the refusal to say it cannot run again", run.err)
			}
			for _, s := range run.seq {
				if strings.HasPrefix(s, "lease ") || s == "dynamodb:UpdateItem" || strings.HasPrefix(s, "scheduler:") {
					t.Errorf("a refused resume wrote %q: %v", s, run.seq)
				}
			}
		})
	}
}

// The refusal from the record names the status it found.
func TestRefuseScheduleResume(t *testing.T) {
	for status, refused := range map[scheduler.ScheduleStatus]bool{
		scheduler.ScheduleStatusPaused: false, scheduler.ScheduleStatusActive: false,
		scheduler.ScheduleStatusCancelled: true, scheduler.ScheduleStatusCompleted: true, "": true,
	} {
		err := refuseScheduleResume(&scheduler.ScheduleRecord{ScheduleID: "s", Status: string(status)})
		if (err != nil) != refused {
			t.Errorf("status %q: err = %v, want refused %v", status, err, refused)
		}
		if err != nil && !strings.Contains(err.Error(), fmt.Sprintf("is %s,", status)) {
			t.Errorf("status %q: the refusal %q does not name it", status, err)
		}
	}
}
