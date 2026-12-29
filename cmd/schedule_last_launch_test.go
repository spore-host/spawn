package cmd

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	awssdk "github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/iam"
	iamtypes "github.com/aws/aws-sdk-go-v2/service/iam/types"
	"github.com/spore-host/libs/tags/iamtags"

	"github.com/spore-host/spawn/pkg/instancerole"
	"github.com/spore-host/spawn/pkg/instancerole/instanceroletest"
)

// spawn#1802. A spawn-instance-* role and profile are kept by a launch's
// spawn:last-launch stamp on the profile, for 24 hours, and by a schedule
// whose record names them, which the instance-role sweep reads once, just
// before it deletes. A schedule written after that read is not among its
// references, so `spawn schedule create` and `resume` stamp the profiles
// first: the sweep's re-check of each role reads the profile again.

// The profiles stampParamsYAML names: spawn's own per-task one, another
// tool's per-task one (spore-host:managed-by=calque, with spawn:managed=true
// beside it, as spawn's library tagged it before #1800), and spawnd-role,
// which is not per-task.
const (
	stampOwnProfile   = "spawn-instance-sched"
	stampOtherProfile = "spawn-instance-calque"
)

// stampParamsYAML is multiRegionParamsYAML with an iam_role in the defaults
// (spawn's own profile) and in two rows (another tool's, and spawnd-role).
const stampParamsYAML = `defaults:
  region: ca-central-1
  instance_type: t3.micro
  ami: ami-0123456789abcdef0
  iam_role: ` + stampOwnProfile + `
params:
  - trial: a
  - trial: b
    region: us-west-2
    iam_role: ` + stampOtherProfile + `
  - trial: c
    region: ap-south-1
    iam_role: spawnd-role
`

// seedStampProfiles creates stampParamsYAML's two spawn-instance-* profiles
// in Substrate's IAM.
func seedStampProfiles(t *testing.T) func(awssdk.Config) {
	return func(cfg awssdk.Config) {
		t.Helper()
		c := iam.NewFromConfig(cfg)
		for name, tags := range map[string]map[string]string{
			stampOwnProfile:   {instancerole.ManagedTagKey: instancerole.ManagedTagValue, "spore-host:managed-by": "spawn"},
			stampOtherProfile: {instancerole.ManagedTagKey: instancerole.ManagedTagValue, "spore-host:managed-by": "calque"},
		} {
			if _, err := c.CreateInstanceProfile(context.Background(), &iam.CreateInstanceProfileInput{
				InstanceProfileName: awssdk.String(name), Tags: iamtags.FromMap(tags),
			}); err != nil {
				t.Fatalf("create instance profile %s: %v", name, err)
			}
		}
	}
}

// profileTagCalls is a wrap for createScheduleOnSubstrateWith: it records
// the profile each IAM TagInstanceProfile names, in order, and, when deny is
// set, answers each one AccessDenied instead of passing it on.
type profileTagCalls struct {
	mu     sync.Mutex
	tagged []string
	deny   bool
}

func (p *profileTagCalls) wrap(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		r.Body = io.NopCloser(bytes.NewReader(body))
		form, _ := url.ParseQuery(string(body))
		if form.Get("Action") == "TagInstanceProfile" {
			p.mu.Lock()
			p.tagged = append(p.tagged, form.Get("InstanceProfileName"))
			p.mu.Unlock()
			if p.deny {
				w.Header().Set("Content-Type", "text/xml")
				w.WriteHeader(http.StatusForbidden)
				_, _ = io.WriteString(w, `<ErrorResponse xmlns="https://iam.amazonaws.com/doc/2010-05-08/"><Error><Type>Sender</Type>`+
					`<Code>AccessDenied</Code><Message>not authorized to perform: iam:TagInstanceProfile</Message></Error>`+
					`<RequestId>t</RequestId></ErrorResponse>`)
				return
			}
		}
		next.ServeHTTP(w, r)
	})
}

// lastLaunchOn is the spawn:last-launch stamp on Substrate's profile name,
// or "".
func lastLaunchOn(t *testing.T, run scheduleCreateRun, name string) string {
	t.Helper()
	out, err := iam.NewFromConfig(run.env.AWSConfig).GetInstanceProfile(context.Background(),
		&iam.GetInstanceProfileInput{InstanceProfileName: awssdk.String(name)})
	if err != nil {
		t.Fatalf("get instance profile %s: %v", name, err)
	}
	return iamtags.ToMap(out.InstanceProfile.Tags)[instancerole.LastLaunchTagKey]
}

// assertFreshStamp fails t unless v is a spawn:last-launch time from the
// window [from, to], to the second.
func assertFreshStamp(t *testing.T, what, v string, from, to time.Time) {
	t.Helper()
	got, err := time.Parse(time.RFC3339, v)
	if err != nil {
		t.Errorf("%s: %s=%q, want the time of the write: %v", what, instancerole.LastLaunchTagKey, v, err)
		return
	}
	if got.Before(from.Truncate(time.Second)) || got.After(to) {
		t.Errorf("%s: %s=%s, want a time between %s and %s", what, instancerole.LastLaunchTagKey, v,
			from.Format(time.RFC3339), to.Format(time.RFC3339))
	}
}

// `spawn schedule create` stamps spawn:last-launch on each spawn-instance-*
// profile its params name, before it writes the schedule's record, and
// stores the profiles on the record for a resume. Another tool's profile
// gets no stamp, and nor does spawnd-role, which is not per-task. The create
// runs to its end.
func TestScheduleCreateStampsItsProfilesBeforeItsRecord(t *testing.T) {
	calls := &profileTagCalls{}
	before := time.Now()
	run := createScheduleOnSubstrateWith(t, stampParamsYAML, seedStampProfiles(t), calls.wrap)
	after := time.Now()
	if run.err != nil {
		t.Fatalf("create: %v\n%s", run.err, run.out)
	}
	if len(run.records) != 1 {
		t.Fatalf("%d schedule records, want the one the create wrote", len(run.records))
	}
	if want := []string{stampOtherProfile, stampOwnProfile, "spawnd-role"}; !slices.Equal(run.records[0].InstanceProfiles, want) {
		t.Errorf("the record stores instance profiles %v, want %v, those its params name", run.records[0].InstanceProfiles, want)
	}

	assertFreshStamp(t, stampOwnProfile, lastLaunchOn(t, run, stampOwnProfile), before, after)
	if v := lastLaunchOn(t, run, stampOtherProfile); v != "" {
		t.Errorf("%s, calque's profile, was stamped %s=%s: only spawn's own are", stampOtherProfile, instancerole.LastLaunchTagKey, v)
	}
	if !slices.Equal(calls.tagged, []string{stampOwnProfile}) {
		t.Errorf("TagInstanceProfile was called for %v, want only %s", calls.tagged, stampOwnProfile)
	}

	// The record is written with PutItem, the create's only one. The stamp
	// comes first.
	stamp, put := slices.Index(run.seq, "TagInstanceProfile"), slices.Index(run.seq, "PutItem")
	if stamp < 0 || put < 0 || stamp > put {
		t.Errorf("want the stamp (TagInstanceProfile) before the record's write (PutItem): %v", run.seq)
	}
	if strings.Contains(run.out, "could not stamp") {
		t.Errorf("a create whose stamp succeeded warned:\n%s", run.out)
	}
}

// The stamp is best-effort, as a launch's is (pkg/aws.stampLastLaunch): a
// compute identity that may not iam:TagInstanceProfile the profile gets a
// warning naming the profile and the refusal, and the schedule is still
// created.
func TestScheduleCreateGoesOnWhenItsStampIsRefused(t *testing.T) {
	calls := &profileTagCalls{deny: true}
	run := createScheduleOnSubstrateWith(t, stampParamsYAML, seedStampProfiles(t), calls.wrap)
	if run.err != nil {
		t.Fatalf("a refused stamp failed the create: %v\n%s", run.err, run.out)
	}
	if len(run.records) != 1 {
		t.Fatalf("%d schedule records, want the one the create wrote", len(run.records))
	}
	if !slices.Equal(calls.tagged, []string{stampOwnProfile}) {
		t.Errorf("TagInstanceProfile was called for %v, want only %s", calls.tagged, stampOwnProfile)
	}
	for _, want := range []string{
		"could not stamp " + instancerole.LastLaunchTagKey + " on instance profile " + stampOwnProfile,
		"AccessDenied",
		"The create goes on",
	} {
		if !strings.Contains(run.out, want) {
			t.Errorf("the warning does not say %q:\n%s", want, run.out)
		}
	}
	if strings.Contains(run.out, stampOtherProfile+" (") {
		t.Errorf("warned about %s, which is not spawn's and was never to be stamped:\n%s", stampOtherProfile, run.out)
	}
}

// stampResumeAWS is scheduleAWS with stampParamsYAML's two profiles.
func stampResumeAWS(deny bool) *scheduleAWS {
	return &scheduleAWS{tagDenied: deny, profiles: map[string]map[string]string{
		stampOwnProfile:   {instancerole.ManagedTagKey: instancerole.ManagedTagValue},
		stampOtherProfile: {instancerole.ManagedTagKey: instancerole.ManagedTagValue, "spore-host:managed-by": "calque"},
	}}
}

// `spawn schedule resume` stamps the profiles the record stores, with the
// compute credentials for the record's account, before the record goes
// active and the EventBridge schedule is ENABLED. A paused schedule names
// no role to the sweep, so a sweep that read the schedules just before the
// resume does not see it. Only spawn's own is stamped, and the resume
// still needs nothing but the record: no S3 call.
func TestScheduleResumeStampsItsProfilesBeforeTheRecordGoesActive(t *testing.T) {
	rec := pausedSchedule()
	rec.LeaseRegions = []string{"eu-west-1"}
	rec.InstanceProfiles = []string{stampOtherProfile, stampOwnProfile, "spored-instance-profile"}
	f := stampResumeAWS(false)
	before := time.Now()
	run := resumeScheduleOn(t, f, rec, scheduleParams{pf: multiRegionParams()})
	after := time.Now()
	if run.err != nil {
		t.Fatalf("resume: %v (calls: %v)", run.err, run.seq)
	}
	assertFreshStamp(t, stampOwnProfile, f.profiles[stampOwnProfile][instancerole.LastLaunchTagKey], before, after)
	if v, ok := f.profiles[stampOtherProfile][instancerole.LastLaunchTagKey]; ok {
		t.Errorf("%s, calque's profile, was stamped %s=%s", stampOtherProfile, instancerole.LastLaunchTagKey, v)
	}
	stamp := slices.Index(run.seq, "iam:TagInstanceProfile "+stampOwnProfile)
	write := slices.Index(run.seq, "dynamodb:UpdateItem")
	enable := slices.Index(run.seq, "scheduler:UpdateSchedule ENABLED")
	if stamp < 0 || write < 0 || enable < 0 || stamp > write || stamp > enable {
		t.Errorf("want the stamp before the record's status write and the ENABLE: %v", run.seq)
	}
	for _, s := range run.seq {
		if s == "iam:TagInstanceProfile "+stampOtherProfile || strings.Contains(s, "spored-instance-profile") ||
			strings.HasPrefix(s, "s3:") || strings.HasPrefix(s, "unexpected ") {
			t.Errorf("the resume called %q: %v", s, run.seq)
		}
	}
	assertMarkedBeforeTheResumeWrites(t, run)
}

// A refused stamp on resume is a warning, and the schedule is still
// resumed.
func TestScheduleResumeGoesOnWhenItsStampIsRefused(t *testing.T) {
	rec := pausedSchedule()
	rec.LeaseRegions = []string{"eu-west-1"}
	rec.InstanceProfiles = []string{stampOwnProfile}
	run := resumeScheduleOn(t, stampResumeAWS(true), rec, scheduleParams{pf: multiRegionParams()})
	if run.err != nil {
		t.Fatalf("a refused stamp failed the resume: %v (calls: %v)", run.err, run.seq)
	}
	if !slices.Contains(run.seq, "iam:TagInstanceProfile "+stampOwnProfile) || !slices.Contains(run.seq, "scheduler:UpdateSchedule ENABLED") {
		t.Errorf("want the stamp tried and the schedule ENABLED: %v", run.seq)
	}
	for _, want := range []string{
		"could not stamp " + instancerole.LastLaunchTagKey + " on instance profile " + stampOwnProfile,
		"AccessDenied",
		"The resume goes on",
	} {
		if !strings.Contains(run.out, want) {
			t.Errorf("the warning does not say %q:\n%s", want, run.out)
		}
	}
}

// A record from before create stored its regions or its profiles has its
// params read for its regions, and the resume stamps the profiles they
// name. One that stores its regions and no profiles is not read for them
// (the resume needs nothing but the record), so nothing is stamped, and the
// diagnostic log says why.
func TestScheduleResumeOfAnOlderRecordStampsWhatItsParamsName(t *testing.T) {
	pf := multiRegionParams()
	pf.Defaults["iam_role"] = stampOwnProfile

	t.Run("no stored regions: its params are read", func(t *testing.T) {
		f := stampResumeAWS(false)
		run := resumeScheduleOn(t, f, pausedSchedule(), scheduleParams{pf: pf})
		if run.err != nil {
			t.Fatalf("resume: %v (calls: %v)", run.err, run.seq)
		}
		if _, ok := f.profiles[stampOwnProfile][instancerole.LastLaunchTagKey]; !ok {
			t.Errorf("%s, which the params name, was not stamped: %v", stampOwnProfile, run.seq)
		}
	})
	t.Run("stored regions, no stored profiles: nothing is read or stamped", func(t *testing.T) {
		f := stampResumeAWS(false)
		rec := pausedSchedule()
		rec.LeaseRegions = []string{"eu-west-1"}
		run := resumeScheduleOn(t, f, rec, scheduleParams{pf: pf})
		if run.err != nil {
			t.Fatalf("resume: %v (calls: %v)", run.err, run.seq)
		}
		for _, s := range run.seq {
			if strings.HasPrefix(s, "s3:") || strings.HasPrefix(s, "iam:") {
				t.Errorf("the resume called %q: %v", s, run.seq)
			}
		}
		if !strings.Contains(run.log, "not stamping "+instancerole.LastLaunchTagKey) {
			t.Errorf("the diagnostic log does not say the profiles were not stamped: %q", run.log)
		}
	})
}

// Only the credentials for the record's account stamp, as only they mark
// the lease: a profile of the same name in another account is not the
// schedule's. With credentials for another account the resume makes no IAM
// call, and goes on.
func TestScheduleResumeStampsOnlyInTheRecordsAccount(t *testing.T) {
	rec := pausedSchedule()
	rec.AWSAccountID = "999988887777"
	rec.LeaseRegions = []string{"eu-west-1"}
	rec.InstanceProfiles = []string{stampOwnProfile}
	f := stampResumeAWS(false)
	run := resumeScheduleOn(t, f, rec, scheduleParams{pf: multiRegionParams()})
	if run.err != nil {
		t.Fatalf("resume: %v (calls: %v)", run.err, run.seq)
	}
	for _, s := range run.seq {
		if strings.HasPrefix(s, "iam:") {
			t.Errorf("stamped with credentials for another account than the record's: %v", run.seq)
		}
	}
	if !slices.Contains(run.seq, "scheduler:UpdateSchedule ENABLED") {
		t.Errorf("the schedule was not ENABLED: %v", run.seq)
	}
}

// The window this closes (spawn#1802). A sweep reads the schedules, and only
// then lists, re-reads and deletes the roles. A schedule created in between,
// naming an old, idle role whose profile carries no recent stamp, is not in
// what the sweep read. With the stamp create writes before its record, the
// role's re-check sees a launch within 24 hours and keeps it, for now; the
// next sweep keeps it by the schedule's record. Without the stamp, as before
// #1802, the sweep deletes the role under the new schedule.
func TestAScheduleCreatedMidSweepKeepsItsRole(t *testing.T) {
	ctx := context.Background()
	for name, stamped := range map[string]bool{"create stamps first": true, "no stamp, as before #1802": false} {
		t.Run(name, func(t *testing.T) {
			sc := instanceroletest.New()
			refs, err := instancerole.CollectReferences(ctx, sc.Source())
			if err != nil {
				t.Fatal(err)
			}
			inUse, err := instancerole.ProfilesInUse(ctx, sc.EC2Clients())
			if err != nil {
				t.Fatal(err)
			}

			// `spawn schedule create`, between the sweep's read and its deletes:
			// the stamp, then the record.
			if stamped {
				out := captureStderr(t, func() {
					stampScheduleProfiles(ctx, sc.IAM, []string{instanceroletest.RoleIdle}, "create")
				})
				if out != "" {
					t.Errorf("the stamp warned: %s", out)
				}
			}
			sc.Schedules.Add("sched-mid-sweep", instanceroletest.RoleIdle)

			res, err := instancerole.Sweep(ctx, sc.IAM, inUse, refs, sc.Now, true)
			if err != nil {
				t.Fatal(err)
			}
			deleted := slices.Contains(sc.IAM.DeletedSorted(), instanceroletest.RoleIdle)
			if !stamped {
				if !deleted {
					t.Fatalf("without the stamp the sweep kept %s; this test no longer shows the window it closes", instanceroletest.RoleIdle)
				}
				return
			}
			if deleted {
				t.Fatalf("the sweep deleted %s, which a schedule created after its read names", instanceroletest.RoleIdle)
			}
			var d instancerole.Decision
			for _, x := range res.Decisions {
				if x.Name == instanceroletest.RoleIdle {
					d = x
				}
			}
			if !d.Wait || !strings.HasPrefix(d.Reason, instancerole.KeepProfileLaunchedPrefix) {
				t.Errorf("%s: kept for %q (wait %v), want the fresh stamp's reason, %q...", d.Name, d.Reason, d.Wait,
					instancerole.KeepProfileLaunchedPrefix)
			}
			// The others went as in any sweep of the scenario: only the
			// new schedule's role is kept by it.
			if got, want := sc.IAM.DeletedSorted(), []string{instanceroletest.RoleEnded, instanceroletest.RolePaused}; !slices.Equal(got, want) {
				t.Errorf("deleted %v, want %v", got, want)
			}

			// The next sweep reads the new record, and keeps the role by it.
			refs, err = instancerole.CollectReferences(ctx, sc.Source())
			if err != nil {
				t.Fatal(err)
			}
			if got := refs.For(instanceroletest.RoleIdle); !slices.Equal(got, []string{instancerole.ScheduleLabel("sched-mid-sweep")}) {
				t.Errorf("the next sweep's references for %s = %v, want the new schedule", instanceroletest.RoleIdle, got)
			}
		})
	}
}

// Another tool's profile, named by a schedule created mid-sweep, is not
// stamped. The sweep keeps that role anyway, as another tool's
// (KeepOtherToolPrefix), so it never needed the stamp.
func TestAScheduleNamingAnotherToolsProfileDoesNotStampIt(t *testing.T) {
	ctx := context.Background()
	sc := instanceroletest.New()
	sc.IAM.ProfileTags = map[string]map[string]string{instanceroletest.RoleIdle: {"spore-host:managed-by": "calque"}}
	_ = captureStderr(t, func() { stampScheduleProfiles(ctx, sc.IAM, []string{instanceroletest.RoleIdle}, "create") })
	for _, m := range sc.IAM.Mutated {
		if strings.HasPrefix(m, "TagInstanceProfile ") {
			t.Errorf("stamped another tool's profile: %v", sc.IAM.Mutated)
		}
	}
	if _, ok := sc.IAM.ProfileTags[instanceroletest.RoleIdle][instancerole.LastLaunchTagKey]; ok {
		t.Errorf("%s carries %s", instanceroletest.RoleIdle, instancerole.LastLaunchTagKey)
	}
	refs, err := instancerole.CollectReferences(ctx, sc.Source())
	if err != nil {
		t.Fatal(err)
	}
	res, err := instancerole.Sweep(ctx, sc.IAM, map[string]bool{}, refs, sc.Now, true)
	if err != nil {
		t.Fatal(err)
	}
	for _, d := range res.Decisions {
		if d.Name == instanceroletest.RoleIdle && (d.Deleted || !strings.HasPrefix(d.Reason, instancerole.KeepOtherToolPrefix+"calque")) {
			t.Errorf("%s: deleted %v, reason %q; want it kept as calque's", d.Name, d.Deleted, d.Reason)
		}
	}
}

// A refused stamp (here IAM's tag limit, which a launch's stamp warns about
// too) is one warning naming the profile and the refusal.
func TestStampScheduleProfilesWarnsOnARefusal(t *testing.T) {
	sc := instanceroletest.New()
	sc.IAM.TagErr = &iamtypes.LimitExceededException{Message: awssdk.String("tag limit")}
	out := captureStderr(t, func() {
		stampScheduleProfiles(context.Background(), sc.IAM, []string{instanceroletest.RoleIdle}, "create")
	})
	for _, want := range []string{
		"could not stamp " + instancerole.LastLaunchTagKey + " on instance profile " + instanceroletest.RoleIdle,
		"tag limit",
		"The create goes on",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("the warning does not say %q:\n%s", want, out)
		}
	}
	if len(sc.IAM.DeletedSorted()) != 0 {
		t.Errorf("deleted %v", sc.IAM.DeletedSorted())
	}
}
