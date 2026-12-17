package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	awssdk "github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/feature/dynamodb/attributevalue"
	ddbtypes "github.com/aws/aws-sdk-go-v2/service/dynamodb/types"
	"github.com/spore-host/libs/lifecycle"
	"github.com/spore-host/libs/lifecycle/lifecycletest"

	"github.com/spore-host/spawn/pkg/lifecyclemark"
	"github.com/spore-host/spawn/pkg/scheduler"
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

// scheduleLeaseRun is one `spawn schedule resume` against scheduleAWS and a
// lifecycle lease of lifecycletest fakes.
type scheduleLeaseRun struct {
	err    error
	seq    []string
	tables map[string]*lifecycletest.Fake
	log    string // the standard log, spawn's diagnostic log
}

// resumeScheduleWithLease runs runScheduleResume on rec (nil: no such
// schedule), with the infra and compute credentials the caller's own.
func resumeScheduleWithLease(t *testing.T, rec *scheduler.ScheduleRecord) scheduleLeaseRun {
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

	f := &scheduleAWS{}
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
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	t.Setenv("AWS_ENDPOINT_URL", srv.URL)

	run := scheduleLeaseRun{tables: map[string]*lifecycletest.Fake{}}
	restore := lifecyclemark.Override(func(_ awssdk.Config, region string) (lifecycle.API, error) {
		f.add("lease " + region)
		fk, ok := run.tables[region]
		if !ok {
			fk = lifecycletest.New()
			run.tables[region] = fk
		}
		return fk, nil
	}, io.Discard, func(string, ...any) {})
	t.Cleanup(restore)
	var stdLog bytes.Buffer
	prevLog := log.Writer()
	log.SetOutput(&stdLog)
	t.Cleanup(func() { log.SetOutput(prevLog) })

	// Run outside cobra, so the command's context is the test's.
	scheduleResumeCmd.SetContext(context.Background())
	_ = captureStderr(t, func() { run.err = runScheduleResume(scheduleResumeCmd, []string{id}) })
	f.mu.Lock()
	run.seq = append([]string(nil), f.seq...)
	f.mu.Unlock()
	run.log = stdLog.String()
	return run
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

// `spawn schedule resume` marks spawn active in the record's region and
// globally, in the record's account, before it writes anything: before the
// record goes active and before the EventBridge schedule is ENABLED
// (spawn#1722). A paused schedule is not pending to the reaper, so its
// account may be idle and a teardown running; once ENABLED it fires, and
// its sweep launches into eu-west-1.
func TestScheduleResumeMarksTheRecordsRegionBeforeEnabling(t *testing.T) {
	run := resumeScheduleWithLease(t, pausedSchedule())
	if run.err != nil {
		t.Fatalf("resume: %v (calls: %v)", run.err, run.seq)
	}
	enabled := slices.Index(run.seq, "scheduler:UpdateSchedule ENABLED")
	if enabled < 0 {
		t.Fatalf("the schedule was not ENABLED: %v", run.seq)
	}
	for _, scope := range []string{"eu-west-1", lifecyclemark.ScopeGlobal} {
		if !run.marked(scope) {
			t.Errorf("%s is not marked ACTIVE in the lease; the schedule's sweeps launch there (calls: %v)", scope, run.seq)
		}
	}
	firstWrite := slices.Index(run.seq, "dynamodb:UpdateItem")
	for i, s := range run.seq {
		if strings.HasPrefix(s, "lease ") && (i > enabled || firstWrite >= 0 && i > firstWrite) {
			t.Errorf("the lease was marked (%s) after the resume's first write: %v", s, run.seq)
		}
	}
	if len(run.tables) != 2 {
		t.Errorf("lease tables touched in %d regions (%v), want eu-west-1's and the control region's", len(run.tables), run.leaseCalls())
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
