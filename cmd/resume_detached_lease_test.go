package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	awssdk "github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/feature/dynamodb/attributevalue"
	ddbtypes "github.com/aws/aws-sdk-go-v2/service/dynamodb/types"
	"github.com/aws/smithy-go"
	"github.com/spore-host/libs/lifecycle"
	"github.com/spore-host/libs/lifecycle/lifecycletest"

	"github.com/spore-host/spawn/pkg/egressproxy/sweepproxy"
	"github.com/spore-host/spawn/pkg/lifecyclemark"
	"github.com/spore-host/spawn/pkg/sweep"
)

// resumeAWS answers the AWS calls a detached resume makes beyond what the
// tests stub: the caller's identity (account 123456789012), the sweep's
// orchestration record (DynamoDB GetItem) and the orchestrator invocation
// (Lambda Invoke). It records each, in order, in the sequence it shares with
// the lifecycle lease, so a test can see which came first.
type resumeAWS struct {
	mu     sync.Mutex
	record map[string]any // the sweep record, as DynamoDB's wire JSON
	seq    *[]string
	// atInvoke, when set, is recorded in the sequence as the orchestrator is
	// invoked: what held then.
	atInvoke func() string
	// profileGone, when set, says IAM has no instance profile of any name.
	profileGone func() bool
}

func (f *resumeAWS) add(s string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	*f.seq = append(*f.seq, s)
}

func (f *resumeAWS) ServeHTTP(w http.ResponseWriter, r *http.Request) {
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
	case action == "GetInstanceProfile":
		// The one profile there is: resumeTestProfile.
		form, _ := url.ParseQuery(string(body))
		f.add("iam:GetInstanceProfile " + form.Get("InstanceProfileName"))
		w.Header().Set("Content-Type", "text/xml")
		if f.profileGone != nil && f.profileGone() || form.Get("InstanceProfileName") != resumeTestProfile {
			w.WriteHeader(http.StatusNotFound)
			_, _ = io.WriteString(w, `<ErrorResponse xmlns="https://iam.amazonaws.com/doc/2010-05-08/"><Error><Type>Sender</Type><Code>NoSuchEntity</Code><Message>Instance Profile cannot be found.</Message></Error><RequestId>t</RequestId></ErrorResponse>`)
			return
		}
		_, _ = io.WriteString(w, `<GetInstanceProfileResponse xmlns="https://iam.amazonaws.com/doc/2010-05-08/"><GetInstanceProfileResult><InstanceProfile><InstanceProfileName>spawn-instance-mine</InstanceProfileName><Roles><member><RoleName>spawn-instance-mine</RoleName></member></Roles></InstanceProfile></GetInstanceProfileResult><ResponseMetadata><RequestId>t</RequestId></ResponseMetadata></GetInstanceProfileResponse>`)
	case action == "DynamoDB_20120810.GetItem":
		f.add("dynamodb:GetItem")
		w.Header().Set("Content-Type", "application/x-amz-json-1.0")
		_ = json.NewEncoder(w).Encode(map[string]any{"Item": f.record})
	case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/invocations"):
		if f.atInvoke != nil {
			f.add("at invoke: " + f.atInvoke())
		}
		f.add("lambda:Invoke " + r.URL.Path)
		w.WriteHeader(http.StatusAccepted)
	default:
		f.add("unexpected " + action + " " + r.Method + " " + r.URL.Path)
		w.WriteHeader(http.StatusForbidden)
		_, _ = io.WriteString(w, `{"__type":"AccessDeniedException","message":"not in this fake"}`)
	}
}

// resumeTestProfile is the instance profile resumeAWS knows (spelled out in
// its answer, which is a constant).
const resumeTestProfile = "spawn-instance-mine"

// ddbWire is av as DynamoDB's JSON wire format.
func ddbWire(t *testing.T, av ddbtypes.AttributeValue) any {
	t.Helper()
	switch v := av.(type) {
	case *ddbtypes.AttributeValueMemberS:
		return map[string]any{"S": v.Value}
	case *ddbtypes.AttributeValueMemberN:
		return map[string]any{"N": v.Value}
	case *ddbtypes.AttributeValueMemberBOOL:
		return map[string]any{"BOOL": v.Value}
	case *ddbtypes.AttributeValueMemberNULL:
		return map[string]any{"NULL": true}
	case *ddbtypes.AttributeValueMemberL:
		l := []any{}
		for _, e := range v.Value {
			l = append(l, ddbWire(t, e))
		}
		return map[string]any{"L": l}
	case *ddbtypes.AttributeValueMemberM:
		m := map[string]any{}
		for k, e := range v.Value {
			m[k] = ddbWire(t, e)
		}
		return map[string]any{"M": m}
	}
	t.Fatalf("ddbWire: unhandled attribute value %T", av)
	return nil
}

// leaseRun is one detached resume against resumeAWS and a lifecycle lease of
// lifecycletest fakes: what it returned, the order of its lease and AWS
// calls, the fakes by table region, and what it logged and printed.
type leaseRun struct {
	err     error
	seq     []string
	tables  map[string]*lifecycletest.Fake
	debug   string // lifecyclemark's diagnostic log
	log     string // the standard log, spawn's diagnostic log
	userOut string // lifecyclemark's user-visible output
}

// resumeDetachedWithLease runs resumeSweepDetached for rec, whose uploaded
// params are pf (nil: unreadable), with every table of the lease answered by
// a fake, made faulty by leaseErr when it is set.
func resumeDetachedWithLease(t *testing.T, rec *sweep.SweepRecord, pf *ParamFileFormat, leaseErr error) leaseRun {
	t.Helper()
	return resumeDetached(t, rec, leaseResume{pf: pf, leaseErr: leaseErr})
}

// leaseResume is what resumeDetached runs a resume with.
type leaseResume struct {
	pf       *ParamFileFormat // the uploaded params; nil: unreadable
	leaseErr error            // every lease table's fault, when set
	role     *roleIAMFake     // SpawnSweepCrossAccountRole's IAM; nil: the role exists
	// onLease runs as a mark reaches the lease table in region, as a
	// teardown that held the lease would finish then.
	onLease func(region string)
	// managementAccount is the compute account's Organization's management
	// account ("": none).
	managementAccount string
	// iamRecord is the sweep's local IAM record (nil: none), and profileGone,
	// when set, says IAM has no profile by its name.
	iamRecord   *SweepIAMRole
	profileGone func() bool
	// held are the scopes whose lease a teardown holds all through the
	// resume (spawn#1726); a mark's waits then take no time.
	held []string
}

// resumeDetached is resumeDetachedWithLease with the role and the lease's
// timing in the test's hands.
func resumeDetached(t *testing.T, rec *sweep.SweepRecord, o leaseResume) leaseRun {
	t.Helper()
	pf, leaseErr := o.pf, o.leaseErr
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

	item, err := attributevalue.MarshalMap(rec)
	if err != nil {
		t.Fatal(err)
	}
	if o.iamRecord != nil {
		if err := saveDetachedIAMRecord(rec.SweepID, o.iamRecord); err != nil {
			t.Fatal(err)
		}
	}
	var run leaseRun
	f := &resumeAWS{record: map[string]any{}, seq: &run.seq, profileGone: o.profileGone}
	for k, v := range item {
		f.record[k] = ddbWire(t, v)
	}
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	t.Setenv("AWS_ENDPOINT_URL", srv.URL)

	if pf == nil {
		stubDetachedParams(t, nil, &smithy.GenericAPIError{Code: "AccessDenied", Message: "no s3:GetObject"})
	} else {
		stubDetachedParams(t, pf, nil)
	}
	role := o.role
	if role == nil {
		role = &roleIAMFake{}
	}
	stubSweepRoleIAM(t, role)
	if o.managementAccount != "" {
		sweepRoleManagementAccount = func(context.Context, awssdk.Config) (string, error) { return o.managementAccount, nil }
	}
	f.atInvoke = func() string {
		role.mu.Lock()
		defer role.mu.Unlock()
		if role.created || role.err == nil {
			return "role present"
		}
		return "role missing"
	}

	run.tables = map[string]*lifecycletest.Fake{}
	var debug, userOut, stdLog bytes.Buffer
	restore := lifecyclemark.Override(func(_ awssdk.Config, region string) (lifecycle.API, error) {
		f.add("lease " + region)
		if o.onLease != nil {
			o.onLease(region)
		}
		fk, ok := run.tables[region]
		if !ok {
			fk = lifecycletest.New()
			for _, s := range o.held {
				if leaseTableRegion(s) == region {
					holdSpawnLease(t, fk, s)
				}
			}
			if leaseErr != nil {
				fk.Err = func(string, any) error { return leaseErr }
			}
			run.tables[region] = fk
		}
		return fk, nil
	}, &userOut, func(format string, args ...any) { fmt.Fprintf(&debug, format+"\n", args...) })
	t.Cleanup(restore)
	if len(o.held) > 0 {
		t.Cleanup(lifecyclemark.OverrideSleep(func(context.Context, time.Duration) error { return nil }))
	}
	prevLog := log.Writer()
	log.SetOutput(&stdLog)
	t.Cleanup(func() { log.SetOutput(prevLog) })

	_ = captureStderr(t, func() { run.err = resumeSweepDetached(context.Background(), rec.SweepID) })
	run.debug, run.log, run.userOut = debug.String(), stdLog.String(), userOut.String()
	return run
}

// marked reports whether the lease records spawn ACTIVE in scope.
func (r leaseRun) marked(scope string) bool {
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

// invokedAt is the index in the sequence of the orchestrator invocation, -1
// if there was none.
func (r leaseRun) invokedAt() int {
	return slices.IndexFunc(r.seq, func(s string) bool { return strings.HasPrefix(s, "lambda:Invoke ") })
}

// failedResumeRecord is a multi-region detached sweep the orchestrator gave
// up on: FAILED, which the reaper's account-idle sweep counts as finished
// (lambda/ttl-reaper sweepFinished), with members left in two regions, a
// member already launched in a third and an egress proxy in a fourth.
func failedResumeRecord() *sweep.SweepRecord {
	return &sweep.SweepRecord{
		SweepID: "sweep-resume-lease", SweepName: "lease", Status: "FAILED",
		AWSAccountID: "123456789012", Region: "us-east-1", TotalParams: 4, NextToLaunch: 1,
		MultiRegion: true,
		RegionStatus: map[string]*sweep.RegionProgress{
			"us-east-1": {NextToLaunch: []int{1}},
			"us-west-2": {NextToLaunch: []int{2, 3}},
		},
		Instances:     []sweep.SweepInstance{{Index: 0, Region: "eu-west-1", InstanceID: "i-0123456789abcdef0", State: "terminated"}},
		EgressProxies: []sweepproxy.Target{{Region: "ap-south-1", VPCID: "vpc-0123456789abcdef0"}},
	}
}

// A detached resume marks spawn active in the compute account's lifecycle
// lease, in every region the orchestrator may relaunch in and globally,
// before it re-invokes the orchestrator (spawn#1675), as a detached launch
// does before its first invocation. The sweep here is FAILED, which the
// reaper's account-idle sweep counts as finished: without the mark, a
// teardown holding a region's lease would not be waited for, and would not
// wait, while the orchestrator relaunches into that region.
func TestDetachedResumeMarksTheLeaseBeforeTheOrchestrator(t *testing.T) {
	pf := &ParamFileFormat{
		Defaults: map[string]interface{}{"region": "us-east-1"},
		Params: []map[string]interface{}{
			{"trial": "a"}, {"trial": "b"}, {"trial": "c", "region": "us-west-2"}, {"trial": "d", "region": "ca-central-1"},
		},
	}
	run := resumeDetachedWithLease(t, failedResumeRecord(), pf, nil)
	if run.err != nil {
		t.Fatalf("resume: %v", run.err)
	}
	inv := run.invokedAt()
	if inv < 0 {
		t.Fatalf("the orchestrator was not re-invoked: %v", run.seq)
	}
	want := []string{"us-east-1", "us-west-2", "eu-west-1", "ap-south-1", "ca-central-1", lifecyclemark.ScopeGlobal}
	for _, scope := range want {
		if !run.marked(scope) {
			t.Errorf("%s is not marked ACTIVE in the lease; the orchestrator may relaunch there (calls: %v)", scope, run.seq)
		}
	}
	for i, s := range run.seq {
		if strings.HasPrefix(s, "lease ") && i > inv {
			t.Errorf("the lease was marked (%s) after the orchestrator was re-invoked: %v", s, run.seq)
		}
	}
	if len(run.tables) != len(want)-1 {
		t.Errorf("lease tables touched in %d regions %v, want the %d the sweep can launch in", len(run.tables), run.seq, len(want)-1)
	}
	if run.userOut != "" || run.debug != "" {
		t.Errorf("a successful mark said something: user %q, log %q", run.userOut, run.debug)
	}
}

// Params the caller may not read (no policy spore.host provisions grants
// s3:GetObject on them) do not stop the mark: the record's regions are
// marked without them.
func TestDetachedResumeMarksTheRecordsRegionsWithoutTheParams(t *testing.T) {
	run := resumeDetachedWithLease(t, failedResumeRecord(), nil, nil)
	if run.err != nil {
		t.Fatalf("resume: %v", run.err)
	}
	if run.invokedAt() < 0 {
		t.Fatalf("the orchestrator was not re-invoked: %v", run.seq)
	}
	for _, scope := range []string{"us-east-1", "us-west-2", "eu-west-1", "ap-south-1", lifecyclemark.ScopeGlobal} {
		if !run.marked(scope) {
			t.Errorf("%s is not marked ACTIVE in the lease (calls: %v)", scope, run.seq)
		}
	}
}

// A refused mark is the normal case for a user whose IAM lacks the lease
// actions: the resume goes on, the user sees nothing from the lease, and
// spawn's diagnostic log has the one line pkg/lifecyclemark writes for it.
func TestDetachedResumeGoesOnWhenTheMarkIsRefused(t *testing.T) {
	denied := &smithy.GenericAPIError{Code: "AccessDeniedException", Message: "not authorized to perform dynamodb:DescribeTable"}
	run := resumeDetachedWithLease(t, failedResumeRecord(), nil, denied)
	if run.err != nil {
		t.Fatalf("a refused mark failed the resume: %v", run.err)
	}
	if run.invokedAt() < 0 {
		t.Fatalf("a refused mark stopped the orchestrator's re-invocation: %v", run.seq)
	}
	if run.userOut != "" {
		t.Errorf("a refused mark printed to the user: %q", run.userOut)
	}
	if !strings.Contains(run.debug, "could not mark spawn active") {
		t.Errorf("no diagnostic line for the refused mark: %q", run.debug)
	}
}

// Credentials for another account than the one the members launch in cannot
// mark that account's lease: nothing is marked (a mark there would only
// start a lease table in an account the sweep does not use), the diagnostic
// log says so, and the resume goes on, as requireDetachedSweepRole lets it.
func TestDetachedResumeMarksNothingWithAnotherAccountsCredentials(t *testing.T) {
	rec := failedResumeRecord()
	rec.AWSAccountID = "210987654321"
	run := resumeDetachedWithLease(t, rec, nil, nil)
	if run.err != nil {
		t.Fatalf("resume: %v", run.err)
	}
	if run.invokedAt() < 0 {
		t.Fatalf("the orchestrator was not re-invoked: %v", run.seq)
	}
	if len(run.tables) != 0 {
		t.Errorf("the lease of the credentials' account was marked, in %v; the members launch in %s", run.seq, rec.AWSAccountID)
	}
	if !strings.Contains(run.log, "not marking spawn active for resumed sweep") || !strings.Contains(run.log, rec.AWSAccountID) {
		t.Errorf("the diagnostic log does not say the lease was not marked, or for which account: %q", run.log)
	}
}

// detachedResumeRegions is every region the orchestrator may launch in: the
// record's, each queue's, each recorded member's, each egress proxy's and
// each the params name, sorted and once each.
func TestDetachedResumeRegions(t *testing.T) {
	for _, tc := range []struct {
		name string
		rec  *sweep.SweepRecord
		pf   *ParamFileFormat
		want []string
	}{
		{"single region, no params", &sweep.SweepRecord{Region: "us-east-2"}, nil, []string{"us-east-2"}},
		{"multi-region", failedResumeRecord(), nil, []string{"ap-south-1", "eu-west-1", "us-east-1", "us-west-2"}},
		{"params add their rows' and defaults' regions", &sweep.SweepRecord{Region: "us-east-2"},
			&ParamFileFormat{Defaults: map[string]interface{}{"region": "eu-north-1"},
				Params: []map[string]interface{}{{"region": "us-east-2"}, {"region": "sa-east-1"}, {}}},
			[]string{"eu-north-1", "sa-east-1", "us-east-2"}},
		{"nothing known", &sweep.SweepRecord{}, nil, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := detachedResumeRegions(tc.rec, tc.pf); !slices.Equal(got, tc.want) {
				t.Errorf("detachedResumeRegions = %v, want %v", got, tc.want)
			}
		})
	}
}

// A mark waits for a teardown that holds the lease, up to lifecycle's 10
// minutes, and what was true before the wait may not be after it. The resume
// checks SpawnSweepCrossAccountRole after its mark, not before (spawn#1675
// review): here a teardown deletes the role while the resume's mark waits,
// and the role is re-created before the orchestrator is invoked to launch
// through it. Checked before the mark, the role passed, and the orchestrator
// was invoked with no role to assume, every relaunch failing while the user
// read "Sweep resumed in detached mode!".
func TestDetachedResumeChecksTheRoleAfterTheLeaseWait(t *testing.T) {
	role := &roleIAMFake{}
	var deleted bool
	run := resumeDetached(t, failedResumeRecord(), leaseResume{role: role, onLease: func(region string) {
		// us-west-2 is a region only the resume's own mark of the sweep's
		// regions reaches; the role's provisioning marks global alone.
		if region == "us-west-2" && !deleted {
			deleted = true
			_, _ = role.DeleteRole(context.Background(), nil)
		}
	}})
	if !deleted {
		t.Fatalf("the resume never marked us-west-2: %v", run.seq)
	}
	if run.err != nil {
		t.Fatalf("resume: %v", run.err)
	}
	inv := run.invokedAt()
	if inv < 1 {
		t.Fatalf("the orchestrator was not re-invoked: %v", run.seq)
	}
	if run.seq[inv-1] != "at invoke: role present" {
		t.Errorf("the orchestrator was invoked with %s, deleted during the lease wait (calls: %v, IAM: %v)",
			sweepCrossAccountRoleName, run.seq, role.allOps())
	}
	if !slices.Contains(role.allOps(), "CreateRole") {
		t.Errorf("the deleted role was not re-created: IAM %v", role.allOps())
	}
}

// When the role is gone after the wait and cannot be re-created, the resume
// stops before the orchestrator is invoked, and says what to run.
func TestDetachedResumeStopsWhenTheRoleIsGoneAfterTheLeaseWait(t *testing.T) {
	role := &roleIAMFake{createErr: errCreateRoleDenied}
	run := resumeDetached(t, failedResumeRecord(), leaseResume{role: role, onLease: func(region string) {
		if region == "us-west-2" {
			_, _ = role.DeleteRole(context.Background(), nil)
		}
	}})
	if run.invokedAt() >= 0 {
		t.Fatalf("the orchestrator was invoked with no %s: %v", sweepCrossAccountRoleName, run.seq)
	}
	if !isRoleRefusal(run.err) {
		t.Fatalf("resume error %v, want the role refusal", run.err)
	}
	for _, want := range []string{"spawn sweep setup", "spawn resume --sweep-id sweep-resume-lease --detach", "not re-invoked"} {
		if !strings.Contains(run.err.Error(), want) {
			t.Errorf("refusal %q does not say %q", run.err, want)
		}
	}
	if strings.Contains(run.err.Error(), "--no-detach") {
		t.Errorf("refusal %q tells a detached resume to use --no-detach, which has no checkpoint to resume from", run.err)
	}
}

// The account boundary comes before the lease (spawn#1675 review): a resume
// with credentials for an account SpawnSweepCrossAccountRole may never be in
// (here the compute account is its Organization's management account), the
// account the sweep's record names, refuses as a detached launch does, and
// writes nothing there first, not even a lease table in any region.
func TestDetachedResumeMakesNoLifecycleCallInAForbiddenAccount(t *testing.T) {
	role := &roleIAMFake{}
	run := resumeDetached(t, failedResumeRecord(), leaseResume{role: role, managementAccount: "123456789012"})
	if !isRoleRefusal(run.err) || !strings.Contains(run.err.Error(), "spawn will not create it") {
		t.Fatalf("resume error %v, want the account-boundary refusal", run.err)
	}
	for _, s := range run.seq {
		if strings.HasPrefix(s, "lease ") || strings.HasPrefix(s, "lambda:") {
			t.Errorf("the resume reached %q in a forbidden account (calls: %v)", s, run.seq)
		}
	}
	if len(run.tables) != 0 || run.debug != "" {
		t.Errorf("the lease was touched in %d regions (log %q)", len(run.tables), run.debug)
	}
	if ops := role.allOps(); len(ops) != 0 {
		t.Errorf("IAM calls %v in a forbidden account", ops)
	}
}

// A refusal that can be decided before the lease's mark is decided before it
// (spawn#1675 review). A mark has no undo: one followed by a refusal left
// spawn marked active in every region the sweep may launch in, holding off
// their idle teardowns for the hour a pulse lasts, while nothing ran. Here
// the sweep's profile came from --instance-profile and is gone, so spawn
// cannot re-create it, and the resume stops before it marks anything.
func TestDetachedResumeRefusesAGoneProfileBeforeTheMark(t *testing.T) {
	const profile = resumeTestProfile
	run := resumeDetached(t, failedResumeRecord(), leaseResume{
		iamRecord:   &SweepIAMRole{Profile: profile, Verbatim: true, Flags: "--instance-profile " + profile},
		profileGone: func() bool { return true },
	})
	if run.err == nil || !strings.Contains(run.err.Error(), "instance profile "+profile+" no longer exists") {
		t.Fatalf("resume error %v, want the gone profile's refusal", run.err)
	}
	if !slices.Contains(run.seq, "iam:GetInstanceProfile "+profile) {
		t.Fatalf("the profile was never checked: %v", run.seq)
	}
	for _, s := range run.seq {
		if strings.HasPrefix(s, "lease ") || strings.HasPrefix(s, "lambda:") {
			t.Errorf("the resume reached %q before refusing a profile it could not re-create (calls: %v)", s, run.seq)
		}
	}
	if len(run.tables) != 0 {
		t.Errorf("spawn was marked active in %d regions by a resume that then refused", len(run.tables))
	}
}

// The profile is checked again after the mark, which may have waited for a
// teardown that reaped it: a profile there before the wait and gone after it
// is found gone (here, and not re-creatable, so the resume stops before the
// orchestrator is invoked). That failure is the kind that keeps the pulse.
func TestDetachedResumeChecksTheProfileAgainAfterTheMark(t *testing.T) {
	const profile = resumeTestProfile
	var gone atomic.Bool
	run := resumeDetached(t, failedResumeRecord(), leaseResume{
		iamRecord:   &SweepIAMRole{Profile: profile, Verbatim: true, Flags: "--instance-profile " + profile},
		onLease:     func(string) { gone.Store(true) },
		profileGone: gone.Load,
	})
	if run.err == nil || !strings.Contains(run.err.Error(), "instance profile "+profile+" no longer exists") {
		t.Fatalf("resume error %v, want the gone profile's refusal after the wait", run.err)
	}
	if run.invokedAt() >= 0 {
		t.Errorf("the orchestrator was invoked with a profile deleted during the lease wait: %v", run.seq)
	}
	first, last := slices.Index(run.seq, "iam:GetInstanceProfile "+profile), -1
	for i, s := range run.seq {
		if s == "iam:GetInstanceProfile "+profile {
			last = i
		}
	}
	lease := slices.IndexFunc(run.seq, func(s string) bool { return strings.HasPrefix(s, "lease ") })
	if first < 0 || lease < 0 || first > lease || last < lease {
		t.Errorf("want the profile checked before the mark and again after it: %v", run.seq)
	}
}

// A teardown that holds a region's lease all through the resume's mark
// stops the resume there (spawn#1726): the orchestrator is not re-invoked,
// and neither the role nor a profile is re-created.
func TestDetachedResumeStopsWhileATeardownRuns(t *testing.T) {
	role := &roleIAMFake{err: errNoCrossAccountRole}
	run := resumeDetached(t, failedResumeRecord(), leaseResume{role: role, held: []string{"us-west-2"}})
	if !errors.Is(run.err, lifecyclemark.ErrTeardownRunning) {
		t.Fatalf("resume with a teardown running in us-west-2: %v, want ErrTeardownRunning", run.err)
	}
	if run.invokedAt() >= 0 {
		t.Errorf("the orchestrator was re-invoked while a teardown ran: %v", run.seq)
	}
	if role.created {
		t.Errorf("%s was re-created while a teardown ran", sweepCrossAccountRoleName)
	}
	for _, s := range run.seq {
		if strings.HasPrefix(s, "iam:") {
			t.Errorf("IAM call %s while a teardown ran: %v", s, run.seq)
		}
	}
}
