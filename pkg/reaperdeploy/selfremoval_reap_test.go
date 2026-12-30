package reaperdeploy

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	awssdk "github.com/aws/aws-sdk-go-v2/aws"
	s3types "github.com/aws/aws-sdk-go-v2/service/s3/types"
	libtags "github.com/spore-host/libs/tags"

	"github.com/spore-host/spawn/pkg/reaperconfig"
)

// spawn#1761: CarryOutSelfRemoval, and the deploy's gate on
// REAPER_SELF_REMOVAL=reap.

func srPlan(t *testing.T, s3F *fakeS3) (*Deployer, *SelfRemovalPlan, *fakeLambda) {
	t.Helper()
	lamF := &fakeLambda{exists: true, getTags: map[string]string{ArtifactBucketTag: DefaultBucketName(srAcct, "us-east-1"), "spawn:version": "0.170.0"}}
	d := srDeployer(lamF, s3F)
	p, err := d.PlanSelfRemoval(context.Background(), srInput())
	if err != nil {
		t.Fatal(err)
	}
	lamF.calls, s3F.calls = nil, nil
	return d, p, lamF
}

// The executor acts only on what the plan names as the reaper's own, by its
// exact name and ARN: a step that names anything else (another reaper's
// rule, another function, another bucket, a job or group of another tool's)
// is refused with no call at all. Before the first job a refusal stops the
// run; after it the other steps still run.
func TestCarryOutSelfRemovalActsOnlyOnTheReapersOwn(t *testing.T) {
	other := "spawn-ttl-reaper-production-schedule"
	for name, tc := range map[string]struct {
		step   string
		tamper func(p *SelfRemovalPlan, st *SelfRemovalStep)
		// stops: the refusal comes before the first job.
		stops bool
	}{
		"another bucket": {"delete-artifact-bucket", func(_ *SelfRemovalPlan, st *SelfRemovalStep) {
			st.Name, st.Resource = "someone-elses-bucket", "arn:aws:s3:::someone-elses-bucket"
		}, true},
		"the bucket under another ARN": {"delete-artifact-bucket", func(_ *SelfRemovalPlan, st *SelfRemovalStep) {
			st.Resource = "arn:aws:s3:::someone-elses-bucket"
		}, true},
		"another schedule group": {"create-schedule-group", func(_ *SelfRemovalPlan, st *SelfRemovalStep) {
			st.Name, st.Resource = "lagotto-teardown", TeardownScheduleGroupARN("us-east-1", srAcct)
		}, true},
		"another job": {"one-shot", func(_ *SelfRemovalPlan, st *SelfRemovalStep) {
			j := *st.Job
			j.Name = "lagotto-teardown-x"
			st.Name, st.Job = j.Name, &j
		}, true},
		"another reaper's rule": {"delete-rule", func(p *SelfRemovalPlan, st *SelfRemovalStep) {
			st.Name, st.Resource = other, ruleARN(p.Region, p.AccountID, other)
		}, false},
		"another reaper's target": {"remove-target", func(p *SelfRemovalPlan, st *SelfRemovalStep) {
			st.Name, st.Resource = other, ruleARN(p.Region, p.AccountID, other)
		}, false},
		"its rule in another account": {"delete-rule", func(p *SelfRemovalPlan, st *SelfRemovalStep) {
			st.Resource = ruleARN(p.Region, "999999999999", st.Name)
		}, false},
		"another function's statement": {"remove-permission", func(p *SelfRemovalPlan, st *SelfRemovalStep) {
			st.Resource = "arn:aws:lambda:us-east-1:" + srAcct + ":function:dashboard-api"
		}, false},
	} {
		t.Run(name, func(t *testing.T) {
			s3F := srTaggedBucket()
			d, p, lamF := srPlan(t, s3F)
			at := slices.IndexFunc(p.Steps, func(s SelfRemovalStep) bool { return s.Step == tc.step })
			tc.tamper(p, &p.Steps[at])
			evF, sch := d.Events.(*fakeEvents), d.Scheduler.(*fakeScheduler)
			run := d.CarryOutSelfRemoval(context.Background(), p, nil, SelfRemovalLimits{})

			r := run.Results[at]
			if r.Result != ResultFailed || r.Err == nil || !strings.Contains(r.Err.Error(), "self-removal refused") {
				t.Fatalf("step %d %s: %s %v, want it refused", at, r.Step, r.Result, r.Err)
			}
			for _, c := range append(append(slices.Clone(evF.untargeted), evF.deleted...), lamF.unpermitted...) {
				if c == other {
					t.Errorf("acted on %s", other)
				}
			}
			if tc.step == "remove-permission" && len(lamF.unpermitted) != 1 {
				t.Errorf("RemovePermission calls %v, want only the other rule's", lamF.unpermitted)
			}
			if tc.stops {
				if run.Committed || run.Stopped == nil {
					t.Errorf("a refusal before the first job must stop the run: %+v", run)
				}
				if len(sch.schedules) != 0 || len(evF.calls) != 0 || len(lamF.calls) != 0 {
					t.Errorf("the run went on: schedules %v, events %v, lambda %v", sch.schedules, evF.calls, lamF.calls)
				}
				if tc.step == "delete-artifact-bucket" && len(s3F.calls) != 0 {
					t.Errorf("S3 was called for a bucket the plan does not name: %v", s3F.calls)
				}
				return
			}
			if !run.Committed || len(run.FailedAfterCommit()) != 1 {
				t.Errorf("after the first job the run goes on, and the refusal is reported: %+v", run)
			}
		})
	}
}

// A bucket the plan keeps (not spawn's, or tagged as the service) is never
// read or touched by the run, which carries out everything else.
func TestCarryOutSelfRemovalLeavesAKeptBucketAlone(t *testing.T) {
	for name, s3F := range map[string]*fakeS3{
		"untagged":              {bucketExists: true, objects: []string{"ttl-reaper/v0.170.0.zip"}},
		"tagged as the service": {bucketExists: true, objects: []string{"ttl-reaper/v0.170.0.zip"}, tagSet: serviceBucketTags()},
	} {
		t.Run(name, func(t *testing.T) {
			d, p, _ := srPlan(t, s3F)
			if p.Steps[0].How != HowKept {
				t.Fatalf("the plan does not keep the bucket: %+v", p.Steps[0])
			}
			run := d.CarryOutSelfRemoval(context.Background(), p, nil, SelfRemovalLimits{})
			if len(s3F.calls) != 0 {
				t.Errorf("S3 was called for a kept bucket: %v", s3F.calls)
			}
			if run.Results[0].Result != ResultKept || !run.Committed || run.Count(ResultDone) != len(p.Steps)-1 {
				t.Errorf("%+v", run)
			}
		})
	}
}

// The heartbeat runs before every call that changes anything, named for it;
// one that fails before the first job stops the run there, with nothing
// called after.
func TestCarryOutSelfRemovalBeatsBeforeEveryCall(t *testing.T) {
	s3F := srTaggedBucket()
	d, p, lamF := srPlan(t, s3F)
	evF, sch := d.Events.(*fakeEvents), d.Scheduler.(*fakeScheduler)
	var beats []string
	writes := func() int {
		n := len(sch.groups) + len(sch.schedules) + len(evF.calls) + len(lamF.calls)
		for _, c := range s3F.calls {
			if strings.HasPrefix(c, "Delete") {
				n++
			}
		}
		return n
	}
	run := d.CarryOutSelfRemoval(context.Background(), p, func(_ context.Context, step string) error {
		if writes() != len(beats) {
			t.Errorf("beat %q after %d calls, want one beat before each call", step, writes())
		}
		beats = append(beats, step)
		return nil
	}, SelfRemovalLimits{})
	if !run.Committed || run.Count(ResultDone) != len(p.Steps) || writes() != len(beats) {
		t.Fatalf("%+v: %d calls, %d beats", run, writes(), len(beats))
	}
	for _, b := range beats {
		if !strings.HasPrefix(b, "self-removal: ") {
			t.Errorf("beat %q", b)
		}
	}

	lost := errors.New("lease lost")
	s3F = srTaggedBucket()
	d, p, _ = srPlan(t, s3F)
	n := 0
	run = d.CarryOutSelfRemoval(context.Background(), p, func(context.Context, string) error {
		if n++; n == 3 { // the bucket's two objects, then the bucket
			return lost
		}
		return nil
	}, SelfRemovalLimits{})
	if !errors.Is(run.Stopped, lost) || run.Committed || run.Results[0].Result != ResultStopped {
		t.Fatalf("%+v", run)
	}
	if !slices.Equal(s3F.calls, []string{"HeadBucket", "GetBucketTagging", "ListObjectsV2", "DeleteObject:ttl-reaper/v0.169.0.zip", "DeleteObject:ttl-reaper/v0.170.0.zip"}) {
		t.Errorf("S3 calls %v", s3F.calls)
	}
	if sch := d.Scheduler.(*fakeScheduler); len(sch.groups)+len(sch.schedules) != 0 {
		t.Error("the run went on past a failed heartbeat")
	}
}

// serviceBucketTags are the tags of a bucket of spore.host's live service:
// here only to prove it is refused.
func serviceBucketTags() []s3types.Tag {
	return []s3types.Tag{
		{Key: awssdk.String(libtags.ManagedBy), Value: awssdk.String(string(libtags.ToolSpawn))},
		{Key: awssdk.String(libtags.Role), Value: awssdk.String(libtags.RoleService)},
	}
}

// A REAPER_SELF_REMOVAL=reap from before spawn#1761, when it only reported,
// is not carried by a deploy that does not say what the self-removal does:
// it is refused before any write, and another switch (--account-idle reap
// included) is no answer about it.
func TestDeployRefusesToCarryAnUnconfirmedSelfRemovalReap(t *testing.T) {
	existing := map[string]string{
		"REAPER_SCAN_SELF":          "true",
		"REAPER_DRY_RUN":            "false",
		"REAPER_REGIONS":            "us-east-1",
		reaperconfig.EnvSelfRemoval: "reap",
	}
	for _, settings := range []map[string]string{nil, {reaperconfig.EnvAccountIdle: "reap"}, {reaperconfig.EnvEmptyBuckets: "reap"}} {
		lamF, _, err := redeploy(t, existing, Options{DefaultRegions: "us-east-1", Settings: settings})
		if err == nil {
			t.Errorf("settings %v carried an unconfirmed self-removal reap", settings)
			continue
		}
		for _, want := range []string{"REAPER_SELF_REMOVAL=reap", "REMOVES the reaper itself", "--self-removal reap", "--self-removal report", "Nothing was changed"} {
			if !strings.Contains(err.Error(), want) {
				t.Errorf("settings %v: the refusal should say %q: %v", settings, want, err)
			}
		}
		if !slices.Equal(lamF.calls, []string{"GetFunction"}) || lamF.lastEnv != nil {
			t.Errorf("settings %v: the refusal must come before any write: %v", settings, lamF.calls)
		}
	}
}

// --self-removal reap is answered as the sweep's switches are: only it writes
// the self-removal's confirmation (never --account-idle reap), a plain
// deploy carries a confirmed one and drops it with the switch, and the
// deploy flags what the reaper will do, and what it waits for.
func TestAnExplicitSelfRemovalSettingPassesTheGate(t *testing.T) {
	const flag = "!!! REAPER_SELF_REMOVAL=reap: the reaper "
	armed := map[string]string{"REAPER_SCAN_SELF": "true", "REAPER_DRY_RUN": "false", "REAPER_REGIONS": "us-east-1"}
	for _, tc := range []struct {
		settings  map[string]string
		existing  map[string]string
		confirmed bool
		flagged   string
	}{
		{map[string]string{reaperconfig.EnvSelfRemoval: "reap"}, armed, true,
			"will remove itself, once --account-idle reap deletes spawn's footprint first,"},
		{map[string]string{reaperconfig.EnvSelfRemoval: "reap", reaperconfig.EnvAccountIdle: "reap"}, armed, true, "REMOVES ITSELF once"},
		{map[string]string{reaperconfig.EnvSelfRemoval: "reap", reaperconfig.EnvAccountIdle: "reap"},
			map[string]string{"REAPER_SCAN_SELF": "true", "REAPER_DRY_RUN": "true"}, true, "will remove itself, once `spawn reaper arm` arms the reaper,"},
		{map[string]string{reaperconfig.EnvSelfRemoval: "report"}, armed, false, ""},
		{map[string]string{reaperconfig.EnvAccountIdle: "reap"}, armed, false, ""},
	} {
		lamF, res, err := redeploy(t, tc.existing, Options{DefaultRegions: "us-east-1", Settings: tc.settings})
		if err != nil {
			t.Fatalf("%v: %v", tc.settings, err)
		}
		if _, ok := lamF.lastEnv[reaperconfig.EnvSelfRemovalReapConfirmed]; ok != tc.confirmed {
			t.Errorf("%v: confirmation written = %v, want %v (%v)", tc.settings, ok, tc.confirmed, lamF.lastEnv)
		}
		actions := strings.Join(res.Actions, "\n")
		switch {
		case tc.flagged == "" && strings.Contains(actions, flag):
			t.Errorf("%v: flagged a self-removal reap:\n%s", tc.settings, actions)
		case tc.flagged != "" && !strings.Contains(actions, flag+tc.flagged):
			t.Errorf("%v: want the flag %q:\n%s", tc.settings, flag+tc.flagged, actions)
		}
		if !tc.confirmed {
			continue
		}
		next, res, err := redeploy(t, lamF.lastEnv, Options{DefaultRegions: "us-east-1"})
		if err != nil {
			t.Fatalf("a plain deploy after %v: %v", tc.settings, err)
		}
		if next.lastEnv[reaperconfig.EnvSelfRemovalReapConfirmed] != "0.136.0" || !strings.Contains(strings.Join(res.Actions, "\n"), flag) {
			t.Errorf("a plain deploy should carry the confirmed reap, flagged: %v", next.lastEnv)
		}
		off, _, err := redeploy(t, next.lastEnv, Options{DefaultRegions: "us-east-1", Settings: map[string]string{reaperconfig.EnvSelfRemoval: "report"}})
		if err != nil {
			t.Fatal(err)
		}
		if v, ok := off.lastEnv[reaperconfig.EnvSelfRemovalReapConfirmed]; ok {
			t.Errorf("--self-removal report kept the confirmation %q", v)
		}
	}
}
