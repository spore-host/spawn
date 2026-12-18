package teardown

import (
	"context"
	"maps"
	"slices"
	"testing"
	"time"

	"github.com/spore-host/libs/footprint"

	"github.com/spore-host/spawn/internal/sdkanswer"
	fs "github.com/spore-host/spawn/pkg/footprintspawn"
	"github.com/spore-host/spawn/pkg/poolqueue"
)

const queueARN = "arn:aws:sqs:us-east-1:" + acct + ":spawn-pool-run1"

// inUseAtDelete are the steps whose delete reads the workers again
// (spawn#1743), each with the launch that comes to hold it and what that
// delete refuses then.
var inUseAtDelete = []struct {
	what   string
	step   func() footprint.Resource
	launch func(a *account)
	why    string
	del    string // the delete call the refusal keeps from the account
}{
	{"an instance profile",
		func() footprint.Resource {
			return planned(profileARN, fs.TypeInstanceProfile, fs.RegionGlobal, "spawn-instance-abc", spawnTags(), fs.Facts{})
		},
		func(a *account) { a.workers.Profiles["spawn-instance-abc"] = true },
		"at the delete: in use: attached to a live instance", "IAM.DeleteInstanceProfile"},
	{"a role",
		func() footprint.Resource {
			return planned(roleARN, fs.TypeRole, fs.RegionGlobal, "spawn-instance-abc", spawnTags(), fs.Facts{})
		},
		func(a *account) { a.workers.Profiles["spawn-instance-abc"] = true },
		"at the delete: in use: its instance profile spawn-instance-abc is attached to a live instance", "IAM.DeleteRole"},
	{"a pool queue",
		func() footprint.Resource {
			return planned(queueARN, fs.TypeQueue, "us-east-1", "spawn-pool-run1", spawnTags(poolqueue.RunIDTagKey, "run1"), fs.Facts{})
		},
		func(a *account) { a.workers.RunIDs["run1"] = true },
		"at the delete: in use: " + poolqueue.KeepInUse, "SQS.DeleteQueue"},
}

// countingDeleter is New over a, whose Workers counts its reads and, when
// at is that read's number, runs launch first, under the account's lock.
// Each read is a copy of a.workers as they are then: a later launch is not
// in an earlier read.
func countingDeleter(t *testing.T, a *account, at int, launch func(*account)) (footprint.ByType, *int) {
	t.Helper()
	reads := new(int)
	return New(sdkanswer.Config("us-east-1", a.answer), Options{Account: acct, Now: func() time.Time { return now }, RoleReferences: collected(t),
		Workers: func(context.Context) (poolqueue.InUse, error) {
			a.mu.Lock()
			defer a.mu.Unlock()
			if *reads++; *reads == at && launch != nil {
				launch(a)
			}
			return snapshot(a.workers), a.workersErr
		}}), reads
}

func snapshot(u poolqueue.InUse) poolqueue.InUse {
	return poolqueue.InUse{Profiles: maps.Clone(u.Profiles), RunIDs: maps.Clone(u.RunIDs), Regions: maps.Clone(u.Regions)}
}

func execute(t *testing.T, d footprint.ByType, mode footprint.Mode, rs ...footprint.Resource) map[string]footprint.Action {
	t.Helper()
	plan, err := footprint.NewPlan(fs.Tool, fs.Patterns, rs)
	if err != nil {
		t.Fatal(err)
	}
	var l = testLease(t)
	if mode == footprint.ModeReport {
		l = nil
	}
	res, err := footprint.Execute(ctx, plan, mode, d, l)
	if err != nil {
		t.Logf("execute: %v", err)
	}
	return outcomes(res)
}

// spawn#1743: an instance that comes to hold an instance profile, a role or
// a pool queue after its re-check read the workers, and before its delete,
// keeps it. The delete reads the workers again and refuses it in use, with
// no error; before, the delete went by the re-check's read, so the instance
// lost its profile, its role or its queue.
func TestALaunchAfterTheReCheckKeepsWhatItHolds(t *testing.T) {
	for _, c := range inUseAtDelete {
		t.Run(c.what, func(t *testing.T) {
			a := newAccount()
			a.tags["spawn-pool-run1"] = spawnTags(poolqueue.RunIDTagKey, "run1")
			// The re-check makes the first read; the instance is there by
			// the second, the delete's own.
			d, reads := countingDeleter(t, a, 2, c.launch)
			act := execute(t, d, footprint.ModeReap, c.step())[c.step().ARN]
			wantOutcome(t, c.what, act, footprint.OutcomeRefused, c.why)
			if act.Err != nil {
				t.Errorf("%s: error %v, want none (a refusal)", c.what, act.Err)
			}
			if slices.Contains(a.deletes(), c.del) {
				t.Errorf("%s: deleted (%v) under the instance that holds it", c.what, a.deletes())
			}
			if *reads != 2 {
				t.Errorf("%s: the workers were read %d time(s), want 2: at the re-check and right before the delete", c.what, *reads)
			}
		})
	}
}

// Without the launch, the same delete goes ahead: the second read is what
// refuses above, not the read itself.
func TestTheReadBeforeTheDeleteLetsAnUnheldOneGo(t *testing.T) {
	for _, c := range inUseAtDelete {
		t.Run(c.what, func(t *testing.T) {
			a := newAccount()
			a.tags["spawn-pool-run1"] = spawnTags(poolqueue.RunIDTagKey, "run1")
			d, reads := countingDeleter(t, a, 0, nil)
			act := execute(t, d, footprint.ModeReap, c.step())[c.step().ARN]
			wantOutcome(t, c.what, act, footprint.OutcomeDeleted, "")
			if !slices.Contains(a.deletes(), c.del) {
				t.Errorf("%s: not deleted (%v)", c.what, a.deletes())
			}
			if *reads != 2 {
				t.Errorf("%s: the workers were read %d time(s), want 2", c.what, *reads)
			}
		})
	}
}

// The reaper's plans for every scope of an account share one Deleter
// (spawn#1743): a regional plan's re-check reads the workers, and the
// global plan's re-checks later use that read, which an instance launched
// in between is not in. Its delete reads them again and keeps what the
// instance holds.
func TestAPlanAfterAnotherSeesALaunchBetweenThem(t *testing.T) {
	a := newAccount()
	a.tags["spawn-pool-run1"] = spawnTags(poolqueue.RunIDTagKey, "run1")
	d, reads := countingDeleter(t, a, 0, nil)
	q := inUseAtDelete[2].step()
	if o := execute(t, d, footprint.ModeReport, q)[q.ARN]; o.Outcome != footprint.OutcomeWouldDelete {
		t.Fatalf("the regional plan's queue: %s (%q, %v), want would-delete", o.Outcome, o.Reason, o.Err)
	}
	a.mu.Lock()
	a.workers.Profiles["spawn-instance-abc"] = true // a launch, between the plans
	a.mu.Unlock()
	p := inUseAtDelete[0].step()
	act := execute(t, d, footprint.ModeReap, p)[p.ARN]
	wantOutcome(t, "the global plan's profile", act, footprint.OutcomeRefused, "at the delete: in use: attached to a live instance")
	noDeletes(t, a)
	if *reads != 2 {
		t.Errorf("the workers were read %d time(s), want 2: the first plan's re-check, and the delete", *reads)
	}
}
