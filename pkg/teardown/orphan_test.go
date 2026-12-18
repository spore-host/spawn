package teardown

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/spore-host/libs/footprint"
	"github.com/spore-host/libs/lifecycle"
	libtags "github.com/spore-host/libs/tags"

	"github.com/spore-host/spawn/internal/sdkanswer"
	fs "github.com/spore-host/spawn/pkg/footprintspawn"
	"github.com/spore-host/spawn/pkg/instancerole"
	"github.com/spore-host/spawn/pkg/poolqueue"
)

// An orphaned profile (spawn#1739): a per-task instance profile whose
// same-name role is gone, an earlier teardown having deleted the role and
// not the profile. Profile names are deterministic and a launch reuses an
// empty one (#1318), so the grace counts from the spawn:last-launch stamp
// every launch writes on it, not from its CreateDate (30 days ago in every
// test here, which therefore shows nothing).

const orphan = "spawn-instance-abc" // profileARN's name

var (
	pastGrace   = now.Add(-instancerole.Grace - time.Minute)
	insideGrace = now.Add(-instancerole.Grace + time.Minute)
)

// stamped are spawn's tags with the stamp at t.
func stamped(t time.Time) map[string]string {
	return spawnTags(instancerole.LastLaunchTagKey, instancerole.FormatLastLaunch(t))
}

// orphanAccount is an account where the profile's role is gone, and the
// profile carries tags.
func orphanAccount(tags map[string]string) *account {
	a := newAccount()
	a.gone["role/"+orphan] = true
	a.tags[orphan] = tags
	return a
}

// orphanPlan is the profile as `spawn footprint -o json` plans it: tagged,
// deletable litter.
func orphanPlan() []footprint.Resource {
	return []footprint.Resource{planned(profileARN, fs.TypeInstanceProfile, fs.RegionGlobal, orphan, spawnTags(), fs.Facts{})}
}

// someSchedules names the orphan from one enabled schedule.
type someSchedules struct{}

func (someSchedules) Describe() string { return "schedules (fake)" }
func (someSchedules) ProfileReferences(context.Context) (map[string][]string, error) {
	return map[string][]string{orphan: {"schedule sched-weekly"}}, nil
}

// orphanRun carries out the orphan plan in mode against a. between, when
// set, changes the account between the re-check and the delete: it runs, under
// the account's lock, at the delete's own read of the instances (the second
// read of the workers; the re-check made the first). It returns the
// profile's step and how many times the workers were read.
func orphanRun(t *testing.T, a *account, mode footprint.Mode, refs instancerole.References, between func()) (footprint.Action, int) {
	t.Helper()
	reads := 0
	d := New(sdkanswer.Config("us-east-1", a.answer), Options{Account: acct, Now: func() time.Time { return now }, RoleReferences: refs,
		Workers: func(context.Context) (poolqueue.InUse, error) {
			a.mu.Lock()
			defer a.mu.Unlock()
			if reads++; reads == 2 && between != nil {
				between()
			}
			return a.workers, a.workersErr
		}})
	plan, err := footprint.NewPlan(fs.Tool, fs.Patterns, orphanPlan())
	if err != nil {
		t.Fatal(err)
	}
	var l *lifecycle.Lease
	if mode == footprint.ModeReap {
		l = testLease(t)
	}
	res, err := footprint.Execute(ctx, plan, mode, d, l)
	if err != nil {
		t.Logf("execute: %v", err)
	}
	return outcomes(res)[profileARN], reads
}

// called is how many op calls the account answered.
func (a *account) called(op string) int {
	a.mu.Lock()
	defer a.mu.Unlock()
	n := 0
	for _, c := range a.calls {
		if c == op {
			n++
		}
	}
	return n
}

// neverEmptied fails if anything took a role out of the profile: the orphan
// delete must leave that to IAM's DeleteConflict.
func neverEmptied(t *testing.T, a *account) {
	t.Helper()
	if n := a.called("IAM.RemoveRoleFromInstanceProfile"); n != 0 {
		t.Errorf("a role was taken out of the profile %d time(s): %v", n, a.deletes())
	}
}

var modes = []footprint.Mode{footprint.ModeReport, footprint.ModeReap}

// Past the grace, with every rule holding, the orphan goes: would-delete in
// report mode, deleted in reap mode, by one DeleteInstanceProfile that the
// role and then the profile are read again right before, after the
// instances. Before spawn#1739 it was refused, however old.
func TestAnOrphanedProfilePastTheGraceIsDeleted(t *testing.T) {
	for _, mode := range modes {
		t.Run(string(mode), func(t *testing.T) {
			a := orphanAccount(stamped(pastGrace))
			// mark is where the account's calls stood at the delete's own
			// read of the instances: what follows it is the delete's, not
			// the re-check's, which reads the role and profile too.
			mark := -1
			act, reads := orphanRun(t, a, mode, collected(t), func() { mark = len(a.calls) })
			if mode == footprint.ModeReport {
				wantOutcome(t, "the orphan", act, footprint.OutcomeWouldDelete, "")
				noDeletes(t, a)
				return
			}
			wantOutcome(t, "the orphan", act, footprint.OutcomeDeleted, "")
			if d := a.deletes(); !slices.Equal(d, []string{"IAM.DeleteInstanceProfile"}) || !a.gone["profile/"+orphan] {
				t.Errorf("delete calls %v (gone %v), want the profile deleted by one IAM.DeleteInstanceProfile", d, a.gone["profile/"+orphan])
			}
			if reads != 2 {
				t.Errorf("the instances were read %d time(s), want twice: at the re-check and again at the delete", reads)
			}
			a.mu.Lock()
			calls := slices.Clone(a.calls)
			a.mu.Unlock()
			if want := []string{"IAM.GetRole", "IAM.GetInstanceProfile", "IAM.DeleteInstanceProfile"}; mark < 0 || !slices.Equal(calls[mark:], want) {
				t.Errorf("calls after the delete's read of the instances: %v (all: %v); want %v: the role, then the profile, read again right before the delete",
					calls[max(mark, 0):], calls, want)
			}
		})
	}
}

// Inside the grace, or with a stamp ahead of this clock, the orphan is left
// for now: refused, by footprint.Refuse rather than as in use, with no
// error, and with the time a later teardown may delete it.
func TestAnOrphanedProfileInsideTheGraceIsLeftForNow(t *testing.T) {
	for _, c := range []struct {
		what  string
		stamp time.Time
	}{
		{"within the grace", insideGrace},
		{"stamped ahead of this clock", now.Add(time.Hour)},
	} {
		for _, mode := range modes {
			t.Run(c.what+"/"+string(mode), func(t *testing.T) {
				a := orphanAccount(stamped(c.stamp))
				act, _ := orphanRun(t, a, mode, collected(t), nil)
				want := "at the re-check: its role is gone, but a launch used it within the 24h grace (" + instancerole.LastLaunchTagKey + "=" +
					instancerole.FormatLastLaunch(c.stamp) + "); a later teardown deletes it after " + instancerole.FormatLastLaunch(c.stamp.Add(instancerole.Grace))
				if act.Outcome != footprint.OutcomeRefused || act.Reason != want || act.Err != nil {
					t.Errorf("the orphan: %s (%q, %v), want refused %q with no error", act.Outcome, act.Reason, act.Err, want)
				}
				noDeletes(t, a)
			})
		}
	}
}

// Each other rule keeps the orphan on its own, past the grace, in either
// mode, refused with no error, and nothing deleted. The first is the
// orphan an older spawn left, with no stamp: kept and reported, not judged
// by its age, as released spawn kept every orphan (spawn#1738). It, and a
// stamp that is not a time, are refused as unproven, not in use: nothing
// is seen using them. The rest are refused in use.
func TestAnOrphanedProfileIsKeptUnlessEveryRuleHolds(t *testing.T) {
	old := instancerole.FormatLastLaunch(pastGrace)
	for _, c := range []struct {
		what  string
		tags  map[string]string
		setup func(a *account)
		refs  bool // a schedule names it
		want  string
	}{
		{"no stamp: an older spawn's", spawnTags(), nil, false, instancerole.KeepOrphanUnstamped},
		{"a stamp that is not a time", spawnTags(instancerole.LastLaunchTagKey, "yesterday"), nil, false, instancerole.KeepOrphanStampUnreadable},
		{"not tagged spawn:managed=true", map[string]string{libtags.ManagedBy: "spawn", instancerole.LastLaunchTagKey: old}, nil, false,
			"in use: " + instancerole.KeepProfileUntagged},
		{"spore.host's own service", spawnTags(instancerole.LastLaunchTagKey, old, libtags.Role, libtags.RoleService), nil, false,
			"in use: " + instancerole.KeepService},
		{"on a live instance", stamped(pastGrace), func(a *account) { a.workers.Profiles[orphan] = true }, false, "in use: attached to a live instance"},
		{"named by a schedule", stamped(pastGrace), nil, true, "in use: referenced by schedule sched-weekly"},
	} {
		for _, mode := range modes {
			t.Run(c.what+"/"+string(mode), func(t *testing.T) {
				a := orphanAccount(c.tags)
				if c.setup != nil {
					c.setup(a)
				}
				refs := collected(t)
				if c.refs {
					var err error
					if refs, err = instancerole.CollectReferences(ctx, someSchedules{}); err != nil {
						t.Fatal(err)
					}
				}
				act, _ := orphanRun(t, a, mode, refs, nil)
				wantOutcome(t, "the orphan", act, footprint.OutcomeRefused, "at the re-check: "+c.want)
				if act.Err != nil {
					t.Errorf("the orphan's error: %v, want none (a refusal, exit 0)", act.Err)
				}
				noDeletes(t, a)
			})
		}
	}
}

// Right before the delete the orphan is decided again, from what the
// account says then: whatever changed since the re-check keeps it, and
// nothing ever takes a role out of it. A launch reusing it re-creates the
// role first, stamps the profile, and then puts the role back in it; each
// step is caught, the last by IAM itself, which will not delete a profile
// that holds a role.
func TestAnOrphanedProfileIsReCheckedRightBeforeTheDelete(t *testing.T) {
	denied := sdkanswer.Err("UnauthorizedOperation")
	roleBack := func(a *account) func() { return func() { delete(a.gone, "role/"+orphan) } }
	for _, c := range []struct {
		what string
		// between changes the account between the re-check and the delete;
		// atDelete, just before DeleteInstanceProfile, after the last read.
		between, atDelete func(a *account) func()
		want              footprint.Outcome
		why               string
		// tried: DeleteInstanceProfile is called (and refused by IAM).
		tried bool
	}{
		{what: "a launch re-creates its role",
			between: func(a *account) func() {
				return func() { delete(a.gone, "role/"+orphan); a.outOfProfile[orphan] = true }
			},
			want: footprint.OutcomeRefused, why: "at the delete: in use: " + instancerole.KeepOrphanRoleBack},
		{what: "a launch puts its role back in it", between: roleBack,
			want: footprint.OutcomeRefused, why: "at the delete: in use: " + instancerole.KeepOrphanRoleBack},
		{what: "a launch stamps it",
			between: func(a *account) func() { return func() { a.tags[orphan] = stamped(now) } },
			want:    footprint.OutcomeRefused, why: "at the delete: its role is gone, but a launch used it within the 24h grace"},
		{what: "an instance comes up with it",
			between: func(a *account) func() { return func() { a.workers.Profiles[orphan] = true } },
			want:    footprint.OutcomeRefused, why: "at the delete: in use: attached to a live instance"},
		{what: "the instances cannot be read again",
			between: func(a *account) func() { return func() { a.workersErr = denied } },
			want:    footprint.OutcomeFailed, why: "delete failed"},
		{what: "a launch puts its role back after the last read", atDelete: roleBack,
			want: footprint.OutcomeRefused, why: "at the delete: in use: IAM reports a role in it: a launch with the same policies is reusing it", tried: true},
		{what: "something else deletes it",
			between: func(a *account) func() { return func() { a.gone["profile/"+orphan] = true } },
			want:    footprint.OutcomeGone, why: "not found at the delete"},
	} {
		t.Run(c.what, func(t *testing.T) {
			a := orphanAccount(stamped(pastGrace))
			var between func()
			if c.between != nil {
				between = c.between(a)
			}
			if c.atDelete != nil {
				a.before["IAM.DeleteInstanceProfile"] = c.atDelete(a)
			}
			act, _ := orphanRun(t, a, footprint.ModeReap, collected(t), between)
			wantOutcome(t, "the orphan", act, c.want, c.why)
			switch {
			case c.want == footprint.OutcomeFailed:
				if !errors.Is(act.Err, denied) || errors.Is(act.Err, ErrInUse) {
					t.Errorf("the orphan's error: %v, want the read's", act.Err)
				}
			case act.Err != nil:
				t.Errorf("the orphan's error: %v, want none", act.Err)
			}
			if c.want != footprint.OutcomeGone && a.gone["profile/"+orphan] {
				t.Error("the profile was deleted")
			}
			if n := a.called("IAM.DeleteInstanceProfile"); (n > 0) != c.tried {
				t.Errorf("IAM.DeleteInstanceProfile called %d time(s), want it called: %v", n, c.tried)
			}
			neverEmptied(t, a)
		})
	}
}
