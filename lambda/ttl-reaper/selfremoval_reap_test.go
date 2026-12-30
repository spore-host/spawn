package main

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	ddbtypes "github.com/aws/aws-sdk-go-v2/service/dynamodb/types"
	s3types "github.com/aws/aws-sdk-go-v2/service/s3/types"
	schedtypes "github.com/aws/aws-sdk-go-v2/service/scheduler/types"
	"github.com/spore-host/calque/pkg/calquefootprint"
	"github.com/spore-host/libs/footprint"
	"github.com/spore-host/libs/lifecycle"

	fs "github.com/spore-host/spawn/pkg/footprintspawn"
	"github.com/spore-host/spawn/pkg/leasejudge"
	"github.com/spore-host/spawn/pkg/reaperdeploy"
)

// spawn#1761: REAPER_SELF_REMOVAL=reap carries the plan out
// (reaperdeploy.CarryOutSelfRemoval), under the global lease.

const selfBucket = "spawn-reaper-artifacts-" + idleAcct + "-us-east-1"

// selfRemovalWrites are a reap's calls, in the order it makes them: the
// artifact bucket's one ttl-reaper/ object, then the bucket; the schedule
// group and the five jobs, the first of them the point of no return; and,
// for each rule, its target, the rule and its invoke permission.
var selfRemovalWrites = []string{
	"s3:DeleteObject " + selfBucket + "/ttl-reaper/v0.170.0.zip",
	"s3:DeleteBucket " + selfBucket,
	"scheduler:CreateScheduleGroup " + reaperdeploy.TeardownScheduleGroup,
	"scheduler:CreateSchedule " + reaperdeploy.JobFunctionDelete,
	"scheduler:CreateSchedule " + reaperdeploy.JobRoleInline,
	"scheduler:CreateSchedule " + reaperdeploy.JobRoleManaged,
	"scheduler:CreateSchedule " + reaperdeploy.JobRole,
	"scheduler:CreateSchedule " + reaperdeploy.JobLogGroup,
	"events:RemoveTargets " + reaperdeploy.RuleName,
	"events:DeleteRule " + reaperdeploy.RuleName,
	"lambda:RemovePermission " + reaperdeploy.RuleName,
	"events:RemoveTargets " + reaperdeploy.InstanceEventRuleName,
	"events:DeleteRule " + reaperdeploy.InstanceEventRuleName,
	"lambda:RemovePermission " + reaperdeploy.InstanceEventRuleName,
}

// firstJob is the index in selfRemovalWrites of the first job: the point of
// no return.
const firstJob = 3

// selfReap is selfReapWorld with spawn's sweep reaping and the
// self-removal's reap confirmed: the reaper removes itself.
func selfReap(t *testing.T) (*idleWorld, *selfAWS) {
	t.Helper()
	w, f := selfReapWorld(t, accountIdleReap, accountIdleReport)
	w.r.selfRemoval = selfRemovalReap
	return w, f
}

// again is the run a grace after one that gave the global lease back. No
// creator marks anything in between: only a lease released, not finished,
// brings the global scope, and the removal with it, due again.
func (w *idleWorld) again() Summary {
	w.t.Helper()
	w.run()
	w.clock.add(leasejudge.MarkBound + 25*time.Hour)
	return w.run()
}

// globalReleased fails unless the global lease was given back: its item is
// there, active and unclaimed, so the scope comes due again a grace later.
func (w *idleWorld) globalReleased() {
	w.t.Helper()
	if !w.exists(string(fs.Tool), lifecycle.ScopeGlobal) {
		w.t.Fatalf("the global lease was finished: the removal would never be planned again\n%s", w.logs.String())
	}
	if it := w.item(lifecycle.ScopeGlobal); it.State != lifecycle.StateActive || it.Lease != nil {
		w.t.Fatalf("the global item is %s (lease %+v), want it released\n%s", it.State, it.Lease, w.logs.String())
	}
}

// wantResidue fails unless spawn's residue marker is in the control table
// (want) or is not (spore-host/libs#118). The marker names what the removal
// leaves: the teardown invoke role and the reaper region's schedule group.
func (w *idleWorld) wantResidue(want bool) {
	w.t.Helper()
	r, ok, err := w.lease.GetResidue(context.Background(), fs.Tool)
	if err != nil {
		w.t.Fatalf("read the residue marker: %v", err)
	}
	if ok != want {
		w.t.Fatalf("residue marker present %v, want %v (%+v)\n%s", ok, want, r, w.logs.String())
	}
	if !want {
		return
	}
	wantRes := []string{reaperdeploy.TeardownInvokeRoleARN(idleAcct), reaperdeploy.TeardownScheduleGroupARN("us-east-1", idleAcct)}
	slices.Sort(wantRes)
	if !slices.Equal(r.Resources, wantRes) {
		w.t.Errorf("the residue marker names %v, want %v", r.Resources, wantRes)
	}
}

// The reap, end to end: the calls are exactly the plan's, in its order, each
// right after a heartbeat of the global lease; the jobs run at their offsets
// from when the removal is planned, as the invoke role, and delete
// themselves; the bucket is emptied and gone; and the global lease is
// finished, the reaper going.
func TestSelfRemovalReapCarriesOutThePlan(t *testing.T) {
	w, f := selfReap(t)
	// The removal is planned late in the run: the jobs' times count from
	// then, not from the run's start.
	var planned time.Time
	w.r.self.now = func() time.Time { planned = w.clock.Now().Add(7 * time.Minute); return planned }
	var events []string
	w.failUpdate = func(in *dynamodb.UpdateItemInput) error {
		if v, ok := in.ExpressionAttributeValues[":step"].(*ddbtypes.AttributeValueMemberS); ok && strings.HasPrefix(v.Value, "self-removal: ") {
			events = append(events, "beat")
		}
		return nil
	}
	f.onWrite = func(write string) { events = append(events, write) }

	sum := w.due(reapScopes...)
	logs := w.logs.String()
	if sum.SelfRemovalPlanned != 1 || sum.SelfRemovalRemoved != 1 || sum.SelfRemovalFailed != 0 || sum.Errors != 0 {
		t.Fatalf("%+v\n%s", sum, logs)
	}
	if !slices.Equal(f.writes, selfRemovalWrites) {
		t.Fatalf("writes\n got %q\nwant %q", f.writes, selfRemovalWrites)
	}
	var want []string
	for _, wr := range selfRemovalWrites {
		want = append(want, "beat", wr)
	}
	if !slices.Equal(events, want) {
		t.Errorf("each call must follow a heartbeat of the global lease:\n got %q\nwant %q", events, want)
	}
	if !f.gone || len(f.objects) != 0 {
		t.Errorf("the bucket is not gone: gone=%v objects=%v", f.gone, f.objects)
	}
	if len(f.schedules) != 5 {
		t.Fatalf("%d jobs, want 5", len(f.schedules))
	}
	for _, s := range f.schedules {
		if aws.ToString(s.GroupName) != reaperdeploy.TeardownScheduleGroup || s.ActionAfterCompletion != schedtypes.ActionAfterCompletionDelete ||
			aws.ToString(s.Target.RoleArn) != reaperdeploy.TeardownInvokeRoleARN(idleAcct) {
			t.Errorf("job %s: group %s, after completion %s, role %s", aws.ToString(s.Name), aws.ToString(s.GroupName),
				s.ActionAfterCompletion, aws.ToString(s.Target.RoleArn))
		}
	}
	if got, want := aws.ToString(f.schedules[0].ScheduleExpression), "at("+planned.Add(reaperdeploy.FunctionOffset).UTC().Format("2006-01-02T15:04:05")+")"; got != want {
		t.Errorf("the function's job runs %s, want %s: two minutes from when the removal was planned", got, want)
	}
	if w.exists(string(fs.Tool), lifecycle.ScopeGlobal) {
		t.Errorf("the global lease is not finished\n%s", logs)
	}
	// Finished with the residue marker in its place, which keeps the
	// control table for spawn's last mile (spore-host/libs#118).
	w.wantResidue(true)
	// In the one transaction that finishes the lease, not written after it.
	if strings.Contains(logs, "reaper-selfremoval: account="+idleAcct+": the residue marker") {
		t.Errorf("the marker was written alone, after the lease was finished:\n%s", logs)
	}
	wantLogs(t, logs,
		"the residue marker residue#spawn is written for",
		"it keeps the lifecycle table in us-east-1",
		"reaper-selfremoval REAP account="+idleAcct+" region=us-east-1 step=1/13 action=delete-artifact-bucket result=done name="+selfBucket,
		"step=3/13 action=one-shot result=done name="+reaperdeploy.JobFunctionDelete,
		"step=13/13 action=remove-permission result=done name="+reaperdeploy.InstanceEventRuleName,
		"reaper-selfremoval REAP account="+idleAcct+" region=us-east-1: removed: done=13 already=0 kept=0")
}

// Before the first job exists, a failed call stops the run: nothing after it
// is called, no job exists and the rules still invoke the reaper, which
// stays. The global lease is released, not finished, so that the next run a
// grace later plans the removal again and carries it out, redoing what was
// done (a group that exists is success).
func TestSelfRemovalReapStopsBeforeThePointOfNoReturn(t *testing.T) {
	for i := 0; i <= firstJob; i++ {
		failing := selfRemovalWrites[i]
		t.Run(failing, func(t *testing.T) {
			w, f := selfReap(t)
			f.fail = map[string]error{failing: errors.New("AccessDenied: no")}
			sum := w.due(reapScopes...)
			logs := w.logs.String()
			if sum.SelfRemovalPlanned != 1 || sum.SelfRemovalRemoved != 0 || sum.SelfRemovalFailed != 1 || sum.Errors != 1 {
				t.Fatalf("%+v\n%s", sum, logs)
			}
			want := slices.Clone(selfRemovalWrites[:i+1])
			if i == firstJob {
				// The first job's failed create is settled first: retried
				// once, then read, and not found (resolveOneShot).
				want = append(want, failing)
				wantLogs(t, logs, "AccessDenied: no; a retry of the create failed too (create one-shot teardown job "+reaperdeploy.JobFunctionDelete+": AccessDenied: no), and GetSchedule does not find the job")
			}
			if !slices.Equal(f.writes, want) {
				t.Fatalf("a failure must stop the run:\n got %q\nwant %q", f.writes, want)
			}
			if len(f.schedules) != 0 {
				t.Fatalf("a job exists: %d", len(f.schedules))
			}
			w.globalReleased()
			wantLogs(t, logs, "result=failed", "result=not-run",
				"stopped before the point of no return", "No one-shot job exists and the rules still invoke the reaper",
				"the global lease is released, not finished, so that the reaper's own removal is planned again a grace from now")

			// The next run, a grace later.
			delete(f.fail, failing)
			f.writes = nil
			if i >= 2 {
				f.missing = map[string]bool{"scheduler:CreateScheduleGroup": true} // it exists now
			}
			sum = w.again()
			if sum.SelfRemovalRemoved != 1 || sum.SelfRemovalFailed != 0 {
				t.Fatalf("the next run: %+v\n%s", sum, w.logs.String())
			}
			if want := selfRemovalWrites[min(i, 2):]; !slices.Equal(f.writes, want) {
				t.Errorf("the next run's writes\n got %q\nwant %q", f.writes, want)
			}
			if w.exists(string(fs.Tool), lifecycle.ScopeGlobal) {
				t.Error("the global lease is not finished once the reaper is removed")
			}
		})
	}
}

// Once a job exists the function goes at +2m whatever happens, and no run is
// left to finish the removal: every later step is attempted whatever an
// earlier one did, so that no rule is left invoking a deleted function, and
// what failed is reported for `spawn reaper teardown`.
func TestSelfRemovalReapGoesOnPastAFailureAfterThePointOfNoReturn(t *testing.T) {
	for i := firstJob + 1; i < len(selfRemovalWrites); i++ {
		failing := selfRemovalWrites[i]
		t.Run(failing, func(t *testing.T) {
			w, f := selfReap(t)
			f.fail = map[string]error{failing: errors.New("ThrottlingException: slow down")}
			sum := w.due(reapScopes...)
			logs := w.logs.String()
			if sum.SelfRemovalRemoved != 1 || sum.SelfRemovalFailed != 1 || sum.Errors != 1 {
				t.Fatalf("%+v\n%s", sum, logs)
			}
			if !slices.Equal(f.writes, selfRemovalWrites) {
				t.Fatalf("every step after the point of no return must be attempted:\n got %q\nwant %q", f.writes, selfRemovalWrites)
			}
			if w.exists(string(fs.Tool), lifecycle.ScopeGlobal) {
				t.Error("the global lease is not finished: the reaper is going")
			}
			wantLogs(t, logs, "result=failed", "removed, but 1 step(s) failed or could not be confirmed after the point of no return", "`spawn reaper teardown` removes it")
		})
	}
	t.Run("a target RemoveTargets reports it could not remove", func(t *testing.T) {
		w, f := selfReap(t)
		f.failedEntry = true
		sum := w.due(reapScopes...)
		if sum.SelfRemovalRemoved != 1 || sum.SelfRemovalFailed != 1 {
			t.Fatalf("%+v\n%s", sum, w.logs.String())
		}
		if !slices.Equal(f.writes, selfRemovalWrites) {
			t.Fatalf("writes %q", f.writes)
		}
		wantLogs(t, w.logs.String(), "action=remove-target result=failed", "1 entry failed: InternalFailure: try again",
			"removed, but 2 step(s) failed or could not be confirmed after the point of no return")
	})
}

// Not found is success for a delete, and an existing group or job for a
// create: a run that redoes a removal another run began completes it.
func TestSelfRemovalReapTakesWhatIsNotThereAsDone(t *testing.T) {
	w, f := selfReap(t)
	f.missing = map[string]bool{}
	for _, op := range []string{"s3:DeleteObject", "s3:DeleteBucket", "scheduler:CreateScheduleGroup", "scheduler:CreateSchedule",
		"events:RemoveTargets", "events:DeleteRule", "lambda:RemovePermission"} {
		f.missing[op] = true
	}
	sum := w.due(reapScopes...)
	if sum.SelfRemovalRemoved != 1 || sum.SelfRemovalFailed != 0 || sum.Errors != 0 {
		t.Fatalf("%+v\n%s", sum, w.logs.String())
	}
	if !slices.Equal(f.writes, selfRemovalWrites) {
		t.Fatalf("writes %q", f.writes)
	}
	wantLogs(t, w.logs.String(), "removed: done=0 already=13 kept=0")
}

// A creator taking the global lease (a launch) before the first job exists
// stops the run at the next heartbeat: the reaper stays, and the lease is
// the creator's, not released by the reaper. After the first job it cannot
// stay, so the removal goes on and says so.
func TestSelfRemovalReapAndALostLease(t *testing.T) {
	take := func(w *idleWorld, at string) func(string) {
		cli := w.creator("spawn-cli")
		return func(write string) {
			if write != at {
				return
			}
			w.clock.add(lifecycle.DefaultStaleAfter + time.Minute)
			if err := cli.MarkActive(context.Background(), fs.Tool, lifecycle.ScopeGlobal); err != nil {
				t.Errorf("the creator's MarkActive: %v", err)
			}
		}
	}
	t.Run("before the point of no return", func(t *testing.T) {
		w, f := selfReap(t)
		f.onWrite = take(w, selfRemovalWrites[0])
		sum := w.due(reapScopes...)
		logs := w.logs.String()
		if sum.SelfRemovalRemoved != 0 || sum.SelfRemovalFailed != 1 || sum.Errors != 0 {
			t.Fatalf("%+v\n%s", sum, logs)
		}
		if !slices.Equal(f.writes, selfRemovalWrites[:1]) {
			t.Fatalf("the lost lease must stop the run: %q", f.writes)
		}
		if it := w.item(lifecycle.ScopeGlobal); it.State != lifecycle.StateActive {
			t.Errorf("the global item is %s, want the creator's", it.State)
		}
		wantLogs(t, logs, "action=delete-artifact-bucket result=stopped", "stopped before the point of no return",
			"the global lease was lost (a creator marked the scope active), so the reaper stays")
		w.wantResidue(false) // the reaper stays: nothing is left behind
		if strings.Contains(logs, "so that the reaper's own removal is planned again") {
			t.Errorf("a lost lease is not the reaper's to release:\n%s", logs)
		}
	})
	t.Run("after the point of no return", func(t *testing.T) {
		w, f := selfReap(t)
		f.onWrite = take(w, selfRemovalWrites[firstJob])
		sum := w.due(reapScopes...)
		logs := w.logs.String()
		if sum.SelfRemovalRemoved != 1 || sum.SelfRemovalFailed != 0 {
			t.Fatalf("%+v\n%s", sum, logs)
		}
		if !slices.Equal(f.writes, selfRemovalWrites) {
			t.Fatalf("every step after the point of no return must be attempted: %q", f.writes)
		}
		if !w.exists(string(fs.Tool), lifecycle.ScopeGlobal) {
			t.Error("the reaper finished a lease a creator took")
		}
		// The reaper is going all the same: the marker is written alone.
		w.wantResidue(true)
		wantLogs(t, logs, "heartbeat failed after the point of no return", "`spawn reaper deploy` puts one back",
			"reaper-selfremoval: account="+idleAcct+": the residue marker residue#spawn is written for")
	})
}

// The bucket the plan names, and only as the plan allows: never one it keeps
// (tagged as the service, or not spawn's), and never one written into,
// re-tagged, or no longer readable since the plan, which is refused before
// any delete and so stops the run. One gone since the plan is success.
func TestSelfRemovalReapAndTheArtifactBucket(t *testing.T) {
	service := []s3types.Tag{
		{Key: aws.String("spore-host:managed-by"), Value: aws.String("spawn")},
		{Key: aws.String("spore-host:role"), Value: aws.String("service")},
	}
	for name, tc := range map[string]struct {
		setup   func(f *selfAWS)
		removed bool
		result  string
	}{
		"tagged as the service": {func(f *selfAWS) { f.tagSet = service }, true, "result=kept"},
		"not tagged as spawn's": {func(f *selfAWS) { f.tagged = false }, true, "result=kept"},
		"written into since the plan": {func(f *selfAWS) {
			f.onList = func(n int) {
				if n == 2 {
					f.objects = append(f.objects, "someones/data.csv")
				}
			}
		}, false, "refused: the artifact bucket holds objects spawn never wrote: bucket " + selfBucket},
		"tagged as the service since the plan": {func(f *selfAWS) {
			f.onTags = func(n int) {
				if n == 2 {
					f.tagSet = service
				}
			}
		}, false, "refused: bucket " + selfBucket + " is no longer tagged"},
		"its tags unreadable since the plan": {func(f *selfAWS) {
			f.onTags = func(n int) {
				if n == 2 {
					f.tagged = false
				}
			}
		}, false, "refused: the tags of bucket " + selfBucket + " could not be read again"},
		"gone since the plan": {func(f *selfAWS) {
			f.onTags = func(n int) { f.gone = n == 1 || f.gone }
		}, true, "action=delete-artifact-bucket result=already"},
	} {
		t.Run(name, func(t *testing.T) {
			w, f := selfReap(t)
			tc.setup(f)
			sum := w.due(reapScopes...)
			logs := w.logs.String()
			wantLogs(t, logs, tc.result)
			for _, wr := range f.writes {
				if strings.HasPrefix(wr, "s3:") {
					t.Errorf("wrote %s", wr)
				}
			}
			if !tc.removed {
				if sum.SelfRemovalRemoved != 0 || sum.SelfRemovalFailed != 1 || len(f.writes) != 0 {
					t.Fatalf("a refused bucket must stop the run: %+v writes=%q\n%s", sum, f.writes, logs)
				}
				w.globalReleased()
				return
			}
			if sum.SelfRemovalRemoved != 1 || !slices.Equal(f.writes, selfRemovalWrites[2:]) {
				t.Fatalf("%+v writes=%q\n%s", sum, f.writes, logs)
			}
		})
	}
}

// Every hold on the removal (spawn#1830's regions outside REAPER_REGIONS,
// spawn#1832's regional leases, and the global lease's own) still holds a
// reap: nothing is written. Where the sweep would finish the global lease,
// the reaper releases it instead, and once the hold is gone the next run a
// grace later removes the reaper, with no creator marking anything.
func TestSelfRemovalReapIsHeldAsTheReportIs(t *testing.T) {
	for name, tc := range map[string]struct {
		due   func(w *idleWorld) Summary
		clear func(w *idleWorld)
		why   []string
	}{
		"spawn#1830: a region it does not scan, unreadable": {func(w *idleWorld) Summary {
			w.ec2.regions = []string{"ap-south-1", "us-east-1", "us-west-2"}
			w.unreadable["ap-south-1"] = true
			return w.due(reapScopes...)
		}, func(w *idleWorld) { delete(w.unreadable, "ap-south-1") }, []string{"spawn's lease could not be read in ap-south-1"}},
		"spawn#1830: the enabled regions not listed": {func(w *idleWorld) Summary {
			fail := false
			w.acct.regionsFor = func() regionsAPI { return onceFailingRegions{w.ec2, &fail} }
			w.markActive(reapScopes...)
			w.run()
			w.clock.add(leasejudge.MarkBound + 25*time.Hour)
			fail = true
			return w.run()
		}, func(*idleWorld) {}, []string{"the account's enabled regions could not be listed"}},
		"spawn#1830: a marked region it does not scan, inside its grace": {func(w *idleWorld) Summary {
			w.ec2.regions = []string{"ap-south-1", "us-east-1", "us-west-2"}
			w.markActive(reapScopes...)
			w.run()
			w.clock.add(12 * time.Hour)
			w.markActive("ap-south-1")
			w.run()
			w.clock.add(13 * time.Hour)
			return w.run()
		}, func(*idleWorld) {}, []string{"held until ap-south-1 are too"}},
		"spawn#1832: a row of a region's plan left for now": {func(w *idleWorld) Summary {
			w.deleter.setInUse(reapSG, "an ENI uses it")
			return w.due(reapScopes...)
		}, func(w *idleWorld) { w.deleter.inUse = nil }, []string{"us-east-1: the lease was released, not finished"}},
		"spawn#1832: a region's lease lost at a heartbeat mid-reap": {func(w *idleWorld) Summary {
			w.report.Resources = append(w.report.Resources, reapRes(eastSG, fs.TypeSecurityGroup, "us-east-1", "spawn-mpi-east", spawnTags(), fs.Facts{}))
			w.deleter.onDelete = takeRegion(t, w, reapSG)
			return w.due(reapScopes...)
		}, func(w *idleWorld) { w.deleter.onDelete = nil }, []string{"region=us-east-1 deleted=1 gone=0 kept=0 refused=0 skipped=0 failed=0 left_for_now=1 lease=lost",
			"not planned: us-east-1: the lease was lost mid-reap"}},
		// After the region's last heartbeat: only its finish finds it lost.
		"a region's lease lost at its finish": {func(w *idleWorld) Summary {
			w.deleter.onDelete = takeRegion(t, w, reapSG)
			return w.due(reapScopes...)
		}, func(w *idleWorld) { w.deleter.onDelete = nil }, []string{"left_for_now=0 lease=finish",
			"region=us-east-1: finish the lease: lifecycle: finish tool#spawn#us-east-1: lifecycle: teardown lease lost",
			"not planned: us-east-1: the lease was lost mid-reap"}},
		"a region's lease not finished": {func(w *idleWorld) Summary {
			w.failDelete = func(key string) error {
				if key == lifecycle.ItemKey(fs.Tool, "us-east-1") {
					return errors.New("ProvisionedThroughputExceededException: slow down")
				}
				return nil
			}
			return w.due(reapScopes...)
		}, func(w *idleWorld) { w.failDelete = nil }, []string{"us-east-1: the lease could not be finished (lifecycle: finish"}},
		"a row of the global plan left for now": {func(w *idleWorld) Summary {
			w.deleter.setInUse(reapRole, "a spawn instance runs under it")
			return w.due(reapScopes...)
		}, func(w *idleWorld) { w.deleter.inUse = nil }, []string{"not planned: the global lease is released, not finished"}},
		"a repurposed bucket": {func(w *idleWorld) Summary {
			w.r.self.deployer.S3.(*selfAWS).objects = append(w.r.self.deployer.S3.(*selfAWS).objects, "someones/data.csv")
			return w.due(reapScopes...)
		}, func(w *idleWorld) {
			f := w.r.self.deployer.S3.(*selfAWS)
			f.objects = slices.DeleteFunc(f.objects, func(k string) bool { return k == "someones/data.csv" })
		}, []string{"not planned: the artifact bucket holds objects spawn never wrote"}},
	} {
		t.Run(name, func(t *testing.T) {
			w, f := selfReap(t)
			sum := tc.due(w)
			logs := w.logs.String()
			if sum.SelfRemovalRemoved != 0 || len(f.writes) != 0 {
				t.Fatalf("a held removal was carried out: %+v writes=%q\n%s", sum, f.writes, logs)
			}
			wantLogs(t, logs, tc.why...)
			if !strings.Contains(name, "inside its grace") {
				// The global scope was claimed, and its lease is given
				// back (where it was held, it was never claimed).
				w.globalReleased()
			}
			tc.clear(w)
			sum = w.again()
			if sum.SelfRemovalRemoved != 1 || !slices.Equal(f.writes, selfRemovalWrites) {
				t.Fatalf("once the hold is gone, the next run: %+v writes=%q\n%s", sum, f.writes, w.logs.String())
			}
		})
	}
}

// takeRegion is a creator marking us-east-1 active mid-reap, as at is
// deleted, once its lease is stale.
func takeRegion(t *testing.T, w *idleWorld, at string) func(string) {
	cli := w.creator("spawn-cli")
	return func(arn string) {
		if arn != at {
			return
		}
		w.clock.add(lifecycle.DefaultStaleAfter + time.Minute)
		if err := cli.MarkActive(context.Background(), fs.Tool, "us-east-1"); err != nil {
			t.Errorf("the creator's MarkActive: %v", err)
		}
	}
}

// Only the self-hosted reaper's own account, and only with the self-removal
// not off, even while spawn's sweep reaps.
func TestSelfRemovalReapOnlyForTheSelfHostedReaper(t *testing.T) {
	for name, setup := range map[string]func(w *idleWorld){
		"off":               func(w *idleWorld) { w.r.selfRemoval = selfRemovalOff },
		"another account":   func(w *idleWorld) { w.r.self.accountID = "444455556666" },
		"not self-hosted":   func(w *idleWorld) { w.r.self = nil },
		"report, not reap":  func(w *idleWorld) { w.r.selfRemoval = selfRemovalReport },
		"an unset selfmode": func(w *idleWorld) { w.r.selfRemoval = "" },
	} {
		t.Run(name, func(t *testing.T) {
			w, f := selfReap(t)
			setup(w)
			sum := w.due(reapScopes...)
			if sum.SelfRemovalRemoved != 0 || sum.SelfRemovalFailed != 0 || len(f.writes) != 0 {
				t.Fatalf("%+v writes=%q\n%s", sum, f.writes, w.logs.String())
			}
			if (name == "report, not reap") != (sum.SelfRemovalPlanned == 1) {
				t.Errorf("planned %d", sum.SelfRemovalPlanned)
			}
		})
	}
}

// A reap is carried out only with the time it is given left in the
// invocation; otherwise nothing is written, and the next run does it.
func TestSelfRemovalReapNeedsItsTime(t *testing.T) {
	w, f := selfReap(t)
	w.markActive(reapScopes...)
	w.run()
	w.clock.add(leasejudge.MarkBound + 25*time.Hour)
	ctx, cancel := context.WithTimeout(context.Background(), selfRemovalBudget()/3)
	defer cancel()
	var sum Summary
	w.r.sweepAccountIdle(ctx, w.acct, &infraReader{api: w.infra, now: w.clock.Now}, w.clock.Now(), &sum)
	if sum.SelfRemovalPlanned != 1 || sum.SelfRemovalRemoved != 0 || sum.SelfRemovalFailed != 1 || len(f.writes) != 0 {
		t.Fatalf("%+v writes=%q\n%s", sum, f.writes, w.logs.String())
	}
	wantLogs(t, w.logs.String(), "reaper-selfremoval REAP account="+idleAcct+" region=us-east-1: not carried out: ",
		fmt.Sprintf("of the invocation is left, under the %s the removal is given; nothing was created or deleted", selfRemovalBudget()))
	w.globalReleased()
	if sum := w.again(); sum.SelfRemovalRemoved != 1 {
		t.Fatalf("the next run: %+v\n%s", sum, w.logs.String())
	}
}

// withFirstJobRetried is selfRemovalWrites with the first job's create made
// twice: its failed create, then the retry that settles it.
func withFirstJobRetried() []string {
	return slices.Insert(slices.Clone(selfRemovalWrites), firstJob+1, selfRemovalWrites[firstJob])
}

// A first job whose create Scheduler carried out, though its answer was lost
// (a timeout, the run's deadline, a dropped connection), is a job that
// deletes the function at +2m: the run is committed, and goes on to remove
// the rules, rather than stop and leave them invoking a function that is
// gone. The create is retried once (a ConflictException: the job is there),
// and else the job is read (GetSchedule); when neither can tell, the run
// goes on as if it existed, and reports the step as uncertain.
func TestSelfRemovalReapSettlesAFirstJobWhoseAnswerWasLost(t *testing.T) {
	const lost = "RequestError: send request failed: read: connection reset by peer"
	first := selfRemovalWrites[firstJob]
	for name, tc := range map[string]struct {
		retry, get error // the retry's answer (nil: Scheduler's own), and GetSchedule's
		failed     int
		want       []string
	}{
		"the retry finds the job": {nil, nil, 0, []string{"step=3/13 action=one-shot result=done name=" + reaperdeploy.JobFunctionDelete,
			`note="the create answered ` + "create one-shot teardown job " + reaperdeploy.JobFunctionDelete + ": " + lost +
				`; a retry of the create found the job there (ConflictException)"`,
			"reaper-selfremoval REAP account=" + idleAcct + " region=us-east-1: removed: done=13"}},
		"the retry fails, and GetSchedule finds the job": {errors.New("ThrottlingException: slow down"), nil, 0, []string{
			"step=3/13 action=one-shot result=done name=" + reaperdeploy.JobFunctionDelete,
			"ThrottlingException: slow down), and GetSchedule found the job there",
			"reaper-selfremoval REAP account=" + idleAcct + " region=us-east-1: removed: done=13"}},
		"neither can tell": {errors.New("ThrottlingException: slow down"), errors.New("ThrottlingException: GetSchedule"), 1, []string{
			"step=3/13 action=one-shot result=uncertain name=" + reaperdeploy.JobFunctionDelete,
			"GetSchedule could not tell whether the job exists (ThrottlingException: GetSchedule), so the run goes on as if it did",
			"removed, but 1 step(s) failed or could not be confirmed after the point of no return",
			"uncertain one-shot " + reaperdeploy.FunctionARN("us-east-1", idleAcct)}},
	} {
		t.Run(name, func(t *testing.T) {
			w, f := selfReap(t)
			f.lose = map[string]error{first: errors.New(lost)}
			f.getErr = tc.get
			creates := 0
			var events []string
			w.failUpdate = func(in *dynamodb.UpdateItemInput) error {
				if v, ok := in.ExpressionAttributeValues[":step"].(*ddbtypes.AttributeValueMemberS); ok && strings.HasPrefix(v.Value, "self-removal: ") {
					events = append(events, "beat")
				}
				return nil
			}
			f.onWrite = func(write string) {
				events = append(events, write)
				if write == first {
					if creates++; creates == 2 && tc.retry != nil {
						f.fail = map[string]error{first: tc.retry}
					}
				}
			}
			sum := w.due(reapScopes...)
			logs := w.logs.String()
			if sum.SelfRemovalRemoved != 1 || sum.SelfRemovalFailed != tc.failed || sum.Errors != tc.failed {
				t.Fatalf("%+v: want removed, %d failed\n%s", sum, tc.failed, logs)
			}
			if want := withFirstJobRetried(); !slices.Equal(f.writes, want) {
				t.Fatalf("the rules must be removed once the first job exists:\n got %q\nwant %q", f.writes, want)
			}
			var want []string
			for _, wr := range withFirstJobRetried() {
				want = append(want, "beat", wr)
			}
			if !slices.Equal(events, want) {
				t.Errorf("each call, the retry too, must follow a heartbeat of the global lease:\n got %q\nwant %q", events, want)
			}
			if len(f.schedules) != 5 {
				t.Errorf("%d jobs, want 5", len(f.schedules))
			}
			if w.exists(string(fs.Tool), lifecycle.ScopeGlobal) {
				t.Errorf("the global lease is not finished: the reaper is going\n%s", logs)
			}
			wantLogs(t, logs, tc.want...)
		})
	}
}

// The retry of the first job's create is a write, and is made only under
// the lease: a heartbeat before it that finds the lease taken (a creator
// marked the global scope) makes no retry, and the job is only read. Found,
// the run is committed and goes on, the lease lost as after any commit;
// not found, it stops, and the reaper stays.
func TestSelfRemovalReapRetriesTheFirstJobOnlyUnderTheLease(t *testing.T) {
	first := selfRemovalWrites[firstJob]
	for name, tc := range map[string]struct {
		answer  func(f *selfAWS) // the create's lost answer, or its failure
		removed bool
		want    []string
	}{
		"the job is there": {func(f *selfAWS) { f.lose = map[string]error{first: errors.New("RequestError: connection reset")} }, true, []string{
			"not retried: heartbeat: ", "and GetSchedule found the job there",
			"the global lease's heartbeat failed after the point of no return"}},
		"the job is not there": {func(f *selfAWS) { f.fail = map[string]error{first: errors.New("RequestError: connection reset")} }, false, []string{
			"action=one-shot result=stopped name=" + reaperdeploy.JobFunctionDelete, "not retried: heartbeat: ",
			"and GetSchedule does not find the job", "stopped before the point of no return",
			"the global lease was lost (a creator marked the scope active), so the reaper stays"}},
	} {
		t.Run(name, func(t *testing.T) {
			w, f := selfReap(t)
			tc.answer(f)
			cli := w.creator("spawn-cli")
			f.onWrite = func(write string) {
				if write == first {
					w.clock.add(lifecycle.DefaultStaleAfter + time.Minute)
					if err := cli.MarkActive(context.Background(), fs.Tool, lifecycle.ScopeGlobal); err != nil {
						t.Errorf("the creator's MarkActive: %v", err)
					}
				}
			}
			sum := w.due(reapScopes...)
			logs := w.logs.String()
			want := selfRemovalWrites[:firstJob+1]
			if tc.removed {
				want = selfRemovalWrites
			}
			if !slices.Equal(f.writes, want) {
				t.Fatalf("writes\n got %q\nwant %q\n%s", f.writes, want, logs)
			}
			if (sum.SelfRemovalRemoved == 1) != tc.removed || sum.Errors != 0 {
				t.Fatalf("%+v\n%s", sum, logs)
			}
			if it := w.item(lifecycle.ScopeGlobal); it.State != lifecycle.StateActive {
				t.Errorf("the global item is %s, want the creator's", it.State)
			}
			wantLogs(t, logs, tc.want...)
		})
	}
}

// The steps after the point of no return have a budget of their own, made
// when the first job exists, not what the steps before it left of theirs:
// here the steps before it take most of their budget, and the ones after
// it, together, more than what is left of it.
func TestSelfRemovalReapGivesTheStepsAfterThePointOfNoReturnABudgetOfTheirOwn(t *testing.T) {
	pre, post, resolve := selfRemovalPreCommitBudget, selfRemovalPostCommitBudget, selfRemovalResolveBudget
	t.Cleanup(func() {
		selfRemovalPreCommitBudget, selfRemovalPostCommitBudget, selfRemovalResolveBudget = pre, post, resolve
	})
	selfRemovalPreCommitBudget, selfRemovalPostCommitBudget, selfRemovalResolveBudget = 600*time.Millisecond, 10*time.Second, time.Second

	w, f := selfReap(t)
	f.delay = map[string]time.Duration{selfRemovalWrites[0]: 300 * time.Millisecond}
	for _, wr := range selfRemovalWrites[firstJob+1:] {
		f.delay[wr] = 50 * time.Millisecond // 500ms in all
	}
	start := time.Now()
	sum := w.due(reapScopes...)
	logs := w.logs.String()
	if took := time.Since(start); took < selfRemovalPreCommitBudget {
		t.Fatalf("the run took %s, under the %s the steps before the point of no return are given: the test proves nothing", took, selfRemovalPreCommitBudget)
	}
	if sum.SelfRemovalRemoved != 1 || sum.SelfRemovalFailed != 0 || sum.Errors != 0 {
		t.Fatalf("%+v\n%s", sum, logs)
	}
	if !slices.Equal(f.writes, selfRemovalWrites) {
		t.Fatalf("writes\n got %q\nwant %q\n%s", f.writes, selfRemovalWrites, logs)
	}
	wantLogs(t, logs, "reaper-selfremoval REAP account="+idleAcct+" region=us-east-1: removed: done=13")
}

// The first job is created only while the invocation has left what the
// steps after it are given; otherwise the run stops before it, with no job
// and the rules untouched, and the global lease is released for the next
// run. Too little time is not an error.
func TestSelfRemovalReapCreatesTheFirstJobOnlyWithTimeForWhatFollows(t *testing.T) {
	w, f := selfReap(t)
	left := time.Hour
	w.r.self.left = func() time.Duration { return left }
	f.onWrite = func(write string) {
		if write == "s3:DeleteBucket "+selfBucket {
			left = selfRemovalPostCommitBudget + 2*selfRemovalResolveBudget - time.Second
		}
	}
	sum := w.due(reapScopes...)
	logs := w.logs.String()
	if sum.SelfRemovalPlanned != 1 || sum.SelfRemovalRemoved != 0 || sum.SelfRemovalFailed != 1 || sum.Errors != 0 {
		t.Fatalf("%+v\n%s", sum, logs)
	}
	if want := selfRemovalWrites[:firstJob]; !slices.Equal(f.writes, want) {
		t.Fatalf("writes\n got %q\nwant %q", f.writes, want)
	}
	if len(f.schedules) != 0 {
		t.Fatalf("a job exists: %d", len(f.schedules))
	}
	w.globalReleased()
	wantLogs(t, logs, "step=3/13 action=one-shot result=stopped name="+reaperdeploy.JobFunctionDelete,
		"too little of the invocation is left for the steps after the first job: 1m19s left, and they are given 1m20s",
		"stopped before the point of no return", "No one-shot job exists and the rules still invoke the reaper")

	left, f.onWrite, f.writes = time.Hour, nil, nil
	f.missing = map[string]bool{"scheduler:CreateScheduleGroup": true}
	if sum := w.again(); sum.SelfRemovalRemoved != 1 || sum.SelfRemovalFailed != 0 {
		t.Fatalf("the next run: %+v\n%s", sum, w.logs.String())
	}
	if want := selfRemovalWrites[2:]; !slices.Equal(f.writes, want) {
		t.Errorf("the next run's writes\n got %q\nwant %q", f.writes, want)
	}
}

// calque's lease, which its turn was to finish, lost at its finish (a calque
// teardown took it and deleted the item, so no hold sees it), or not
// finished, holds the reaper's own removal on either turn: calque is judged
// again, and the reaper must be there to do it. Under reap the global lease
// is released, not finished, so the removal is planned again a grace later.
func TestSelfRemovalHeldByCalquesUnfinishedLease(t *testing.T) {
	for _, turn := range calqueTurns {
		for _, mode := range []string{selfRemovalReport, selfRemovalReap} {
			t.Run(turn+"/"+mode, func(t *testing.T) {
				w, f := selfReapWorld(t, accountIdleReap, accountIdleReap)
				w.r.selfRemoval = mode
				w.calque = calquePlan(w)
				// Under its claim calque's footprint is found empty: its
				// turn deletes nothing, and is to finish its lease.
				inner := w.acct.calqueFor
				w.acct.calqueFor = func(ctx context.Context, now time.Time) (*calquefootprint.Footprint, error) {
					if it, ok, _ := w.lease.Get(ctx, calquefootprint.Tool, lifecycle.ScopeGlobal); ok && it.Lease != nil {
						return &calquefootprint.Footprint{Report: footprint.NewReport(calquefootprint.Tool, idleAcct, now)}, nil
					}
					return inner(ctx, now)
				}
				w.dueForCalque(turn)
				w.failDelete = func(key string) error {
					if key != calqueGlobalKey {
						return nil
					}
					if _, err := w.table.DeleteItem(context.Background(), &dynamodb.DeleteItemInput{TableName: aws.String(lifecycle.TableName),
						Key: map[string]ddbtypes.AttributeValue{"pk": &ddbtypes.AttributeValueMemberS{Value: key}}}); err != nil {
						t.Fatal(err)
					}
					return &ddbtypes.ConditionalCheckFailedException{Message: aws.String("The conditional request failed")}
				}
				sum := w.run()
				logs := w.logs.String()
				if sum.SelfRemovalPlanned != 0 || sum.SelfRemovalBlocked != 1 || len(f.writes) != 0 {
					t.Fatalf("%+v writes=%q: want the removal held\n%s", sum, f.writes, logs)
				}
				if _, ok := w.calqueItem(); ok {
					t.Fatal("calque's item is there: a hold, not calque's lease, would keep the removal")
				}
				wantLogs(t, logs, "tool=calque account="+idleAcct+" region=global: finish the lease: ",
					"reaper-selfremoval: account="+idleAcct+": not planned: calque: its lease was lost at its finish (a calque creator or teardown took it): ",
					"teardown lease lost; calque is judged again")
				if mode == selfRemovalReap {
					w.globalReleased()
				}
			})
		}
	}
}
