package teardown

import (
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/spore-host/libs/footprint"

	"github.com/spore-host/spawn/internal/sdkanswer"
	"github.com/spore-host/spawn/pkg/instancerole"
)

// A role and its profile that both exist, both older than the grace and
// idle by IAM's record, may still be what a launch is reusing right now: it
// changes neither's age, and its instance is not up yet. Its spawn:last-launch
// stamp on the profile shows it (spawn#1739). While the stamp is within the
// grace, the pair is left for now: the profile refused, by footprint.Refuse
// rather than as in use, and the role it depends on skipped; with no error,
// and nothing deleted. Past the grace, or with no stamp (an older spawn's),
// the pair goes as before.
func TestARoleAndProfileALaunchStampedWithinTheGraceAreLeftForNow(t *testing.T) {
	pair := func(a *account) []footprint.Resource {
		a.attach(policyARN, "spawn-instance-abc")
		return iamPlan()[:3]
	}
	for _, c := range []struct {
		what  string
		stamp time.Time
	}{
		{"within the grace", insideGrace},
		{"stamped ahead of this clock", now.Add(time.Hour)},
	} {
		for _, mode := range modes {
			t.Run(c.what+"/"+string(mode), func(t *testing.T) {
				a := newAccount()
				a.tags["spawn-instance-abc"] = stamped(c.stamp)
				o := executed(t, a, mode, pair(a))
				want := "at the re-check: " + instancerole.KeepProfileLaunchedPrefix + instancerole.LastLaunchTagKey + "=" +
					instancerole.FormatLastLaunch(c.stamp) + "); left until " + instancerole.FormatLastLaunch(c.stamp.Add(instancerole.Grace))
				if act := o[profileARN]; act.Outcome != footprint.OutcomeRefused || act.Reason != want || act.Err != nil {
					t.Errorf("the profile: %s (%q, %v), want refused %q, with no error", act.Outcome, act.Reason, act.Err, want)
				}
				if strings.Contains(o[profileARN].Reason, "in use") {
					t.Errorf("the profile: %q, want it left for now, not in use", o[profileARN].Reason)
				}
				wantOutcome(t, "its role", o[roleARN], footprint.OutcomeSkipped, profileARN+" depends on it and was refused")
				wantOutcome(t, "the role's policy", o[policyARN], footprint.OutcomeSkipped, roleARN+" depends on it and was skipped")
				noDeletes(t, a)
			})
		}
	}

	// The role's own step reads the same stamp, for a plan with the role
	// and not its profile.
	for _, mode := range modes {
		t.Run("the role alone/"+string(mode), func(t *testing.T) {
			a := newAccount()
			a.tags["spawn-instance-abc"] = stamped(insideGrace)
			o := executed(t, a, mode, iamPlan()[1:2])
			if act := o[roleARN]; act.Outcome != footprint.OutcomeRefused ||
				!strings.HasPrefix(act.Reason, "at the re-check: "+instancerole.KeepProfileLaunchedPrefix) || act.Err != nil {
				t.Errorf("the role: %s (%q, %v), want refused as left for now", act.Outcome, act.Reason, act.Err)
			}
			noDeletes(t, a)
		})
	}

	for _, c := range []struct {
		what string
		tags map[string]string
	}{
		{"past the grace", stamped(pastGrace)},
		{"with no stamp: an older spawn's", spawnTags()},
	} {
		t.Run(c.what, func(t *testing.T) {
			a := newAccount()
			a.tags["spawn-instance-abc"] = c.tags
			o := executed(t, a, footprint.ModeReap, pair(a))
			for _, arn := range []string{profileARN, roleARN, policyARN} {
				wantOutcome(t, arn, o[arn], footprint.OutcomeDeleted, "")
			}
		})
	}
}

// A profile stamp that is not a time cannot show the pair unused: it is
// kept, refused as unproven rather than in use, until a launch stamps it.
func TestARoleAndProfileWithAnUnreadableStampAreKept(t *testing.T) {
	for _, mode := range modes {
		t.Run(string(mode), func(t *testing.T) {
			a := newAccount()
			a.tags["spawn-instance-abc"] = spawnTags(instancerole.LastLaunchTagKey, "yesterday")
			a.attach(policyARN, "spawn-instance-abc")
			o := executed(t, a, mode, iamPlan()[:3])
			if act := o[profileARN]; act.Outcome != footprint.OutcomeRefused ||
				act.Reason != "at the re-check: "+instancerole.KeepProfileStampUnreadable || act.Err != nil {
				t.Errorf("the profile: %s (%q, %v), want refused %q", act.Outcome, act.Reason, act.Err, instancerole.KeepProfileStampUnreadable)
			}
			noDeletes(t, a)
		})
	}
}

// atTheDelete are the plans whose delete of a role and profile pair is
// decided again right before it (spawn#1749): the pair, whose profile's step
// comes first and deletes the profile, and the role alone, whose step
// deletes the profile with it (instancerole.Delete).
var atTheDelete = []struct {
	what string
	plan func(a *account) []footprint.Resource
	arn  string // the step whose delete is refused
}{
	{"the pair", func(a *account) []footprint.Resource {
		a.attach(policyARN, "spawn-instance-abc")
		return iamPlan()[:3]
	}, profileARN},
	{"the role alone", func(*account) []footprint.Resource { return iamPlan()[1:2] }, roleARN},
}

// spawn#1749: a launch that reuses an old, idle pair, and stamps its profile
// after the step's re-check read the stamp, keeps the pair. The stamp is read
// again right before the delete, after the instances are, and a stamp now
// within the grace refuses the delete as left for now (footprint.Refuse, not
// in use), with no error and nothing deleted. Before, the delete went by the
// re-check's read, and the launch came up on a profile whose role was gone.
func TestALaunchThatStampsThePairAfterTheReCheckKeepsIt(t *testing.T) {
	for _, c := range atTheDelete {
		for _, s := range []struct {
			what  string
			stamp map[string]string
			why   string
		}{
			{"within the grace", stamped(now), "at the delete: " + instancerole.KeepProfileLaunchedPrefix + instancerole.LastLaunchTagKey + "=" +
				instancerole.FormatLastLaunch(now) + "); left until " + instancerole.FormatLastLaunch(now.Add(instancerole.Grace))},
			{"not a time", spawnTags(instancerole.LastLaunchTagKey, "yesterday"), "at the delete: " + instancerole.KeepProfileStampUnreadable},
		} {
			t.Run(c.what+"/"+s.what, func(t *testing.T) {
				a := newAccount()
				rs := c.plan(a)
				// The re-check reads the instances first; the launch stamps
				// the profile by the second read, the delete's own.
				d, reads := countingDeleter(t, a, 2, func(a *account) { a.tags["spawn-instance-abc"] = s.stamp })
				o := execute(t, d, footprint.ModeReap, rs...)
				act := o[c.arn]
				if act.Outcome != footprint.OutcomeRefused || act.Reason != s.why || act.Err != nil {
					t.Errorf("%s: %s (%q, %v), want refused %q, with no error", c.arn, act.Outcome, act.Reason, act.Err, s.why)
				}
				if strings.Contains(act.Reason, "in use") {
					t.Errorf("%s: %q, want it left for now, not in use", c.arn, act.Reason)
				}
				if c.arn == profileARN {
					wantOutcome(t, "its role", o[roleARN], footprint.OutcomeSkipped, profileARN+" depends on it and was refused")
				}
				noDeletes(t, a)
				if *reads != 2 {
					t.Errorf("the instances were read %d time(s), want 2: at the re-check and right before the delete", *reads)
				}
			})
		}
	}
}

// Right before the pair's delete, after the instances, the role and then the
// profile are read again, the order the orphan path reads them in
// (instancerole.InspectOrphan): the profile, whose stamp is all a launch
// reusing the pair writes before its instance runs, after the role. With
// nothing changed the delete goes ahead.
func TestThePairIsReadAgainRoleThenProfileRightBeforeItsDelete(t *testing.T) {
	for _, c := range atTheDelete {
		t.Run(c.what, func(t *testing.T) {
			a := newAccount()
			rs := c.plan(a)
			mark := -1
			d, _ := countingDeleter(t, a, 2, func(a *account) { mark = len(a.calls) })
			o := execute(t, d, footprint.ModeReap, rs...)
			wantOutcome(t, c.arn, o[c.arn], footprint.OutcomeDeleted, "")
			a.mu.Lock()
			calls := slices.Clone(a.calls)
			gone := a.gone["profile/spawn-instance-abc"] && a.gone["role/spawn-instance-abc"]
			a.mu.Unlock()
			if !gone {
				// The role alone: its step deletes the profile with it, and
				// IAM deletes no role a profile holds.
				t.Errorf("the role and the profile are not both deleted: %v", calls)
			}
			if mark < 0 {
				t.Fatalf("the delete did not read the instances again: %v", calls)
			}
			after := calls[mark:]
			first := slices.IndexFunc(after, func(c string) bool {
				op := c[strings.Index(c, ".")+1:]
				return strings.HasPrefix(op, "Delete") || strings.HasPrefix(op, "Remove") || strings.HasPrefix(op, "Detach")
			})
			role := slices.Index(after, "IAM.GetRole")
			profile := slices.Index(after[max(role, 0):], "IAM.GetInstanceProfile")
			if first < 0 || role < 0 || profile < 0 || role+profile > first {
				t.Errorf("calls after the delete's read of the instances: %v; want IAM.GetRole, then IAM.GetInstanceProfile, before the first delete call", after)
			}
		})
	}
}

// A role that something else deleted between the profile's re-check and its
// delete leaves the profile orphaned: the orphan rule decides it then, as it
// would have at the re-check (spawn#1739), and the delete never takes a role
// out of it. Past the grace it goes; with no stamp it is kept as unproven.
func TestAPairWhoseRoleGoesBeforeTheProfileDeleteIsDecidedAsAnOrphan(t *testing.T) {
	prof := func() footprint.Resource { return iamPlan()[2] }
	for _, c := range []struct {
		what string
		tags map[string]string
		want footprint.Outcome
		why  string
	}{
		{"stamped past the grace", stamped(pastGrace), footprint.OutcomeDeleted, ""},
		{"with no stamp", spawnTags(), footprint.OutcomeRefused, "at the delete: " + instancerole.KeepOrphanUnstamped},
	} {
		t.Run(c.what, func(t *testing.T) {
			a := newAccount()
			a.tags["spawn-instance-abc"] = c.tags
			d, _ := countingDeleter(t, a, 2, func(a *account) { a.gone["role/spawn-instance-abc"] = true })
			act := execute(t, d, footprint.ModeReap, prof())[profileARN]
			wantOutcome(t, "the profile", act, c.want, c.why)
			if act.Err != nil {
				t.Errorf("the profile's error: %v, want none", act.Err)
			}
			if got := a.gone["profile/spawn-instance-abc"]; got != (c.want == footprint.OutcomeDeleted) {
				t.Errorf("the profile deleted: %v, want %v", got, c.want == footprint.OutcomeDeleted)
			}
			neverEmptied(t, a)
		})
	}
}

// Right before the pair's delete, a keep other than the stamp that has come
// about since the re-check refuses it in use too (spawn#1749): a profile made
// again since, so younger than the grace; the role put in another profile;
// the role used. The rule is applied whole at the delete, not the stamp
// alone.
func TestAKeepThatComesAboutAfterTheReCheckRefusesThePairsDelete(t *testing.T) {
	for _, c := range atTheDelete {
		for _, k := range []struct {
			what   string
			change func(a *account)
			why    string
		}{
			{"a profile made again", func(a *account) { a.profileCreated = now.Add(-time.Hour) }, instancerole.KeepProfileYoung},
			{"another profile", func(a *account) { a.otherProfiles = []string{"spawn-instance-other"} }, instancerole.KeepOtherProfiles},
			{"recent use", func(a *account) { a.roleLastUsed = now.Add(-time.Hour) }, instancerole.KeepRecentlyUsed},
		} {
			t.Run(c.what+"/"+k.what, func(t *testing.T) {
				a := newAccount()
				rs := c.plan(a)
				d, _ := countingDeleter(t, a, 2, k.change)
				act := execute(t, d, footprint.ModeReap, rs...)[c.arn]
				if want := "at the delete: in use: " + k.why; act.Outcome != footprint.OutcomeRefused || act.Reason != want || act.Err != nil {
					t.Errorf("%s: %s (%q, %v), want refused %q, with no error", c.arn, act.Outcome, act.Reason, act.Err, want)
				}
				noDeletes(t, a)
			})
		}
	}
}

// A read the rule needs right before the pair's delete that fails fails the
// step, with nothing deleted: the delete does not go by the re-check's read
// instead (spawn#1749). At the profile's step the role and its profiles are
// read only for the rule; at the role's, the role and the profile are (its
// profiles are read before, for the instances that hold them).
func TestAReadThatFailsRightBeforeThePairsDeleteFailsTheStep(t *testing.T) {
	for _, c := range []struct {
		what  string
		plan  func(a *account) []footprint.Resource
		arn   string
		reads []string
	}{
		{"the pair", atTheDelete[0].plan, profileARN, []string{"IAM.GetRole", "IAM.ListInstanceProfilesForRole"}},
		{"the role alone", atTheDelete[1].plan, roleARN, []string{"IAM.GetRole", "IAM.GetInstanceProfile"}},
	} {
		for _, read := range c.reads {
			t.Run(c.what+"/"+read, func(t *testing.T) {
				a := newAccount()
				rs := c.plan(a)
				d, _ := countingDeleter(t, a, 2, func(a *account) { a.errOn[read] = sdkanswer.Err("ServiceFailure") })
				act := execute(t, d, footprint.ModeReap, rs...)[c.arn]
				if act.Outcome != footprint.OutcomeFailed || act.Err == nil || !strings.Contains(act.Err.Error(), "ServiceFailure") {
					t.Errorf("%s: %s (%q, %v), want failed with the read's error", c.arn, act.Outcome, act.Reason, act.Err)
				}
				noDeletes(t, a)
			})
		}
	}
}

// A role that something else deleted between the role's re-check and its
// delete is not found at the delete, not a failure (spawn#1749): what the
// step was to delete is gone.
func TestARoleGoneRightBeforeItsDeleteIsNotFound(t *testing.T) {
	a := newAccount()
	rs := atTheDelete[1].plan(a)
	d, _ := countingDeleter(t, a, 2, func(a *account) {
		a.before["IAM.GetRole"] = func() { a.gone["role/spawn-instance-abc"] = true }
	})
	act := execute(t, d, footprint.ModeReap, rs...)[roleARN]
	if act.Outcome != footprint.OutcomeGone || act.Err != nil {
		t.Errorf("the role: %s (%q, %v), want gone, with no error", act.Outcome, act.Reason, act.Err)
	}
	noDeletes(t, a)
}

// The profile is read once more, closest to taking its role out of it
// (deleteProfileAndRoles), and a stamp a launch wrote after the rule's own
// read of the profile refuses the delete there, as left for now, with
// nothing changed (spawn#1749): between that read and the first change no
// other call is made.
func TestAStampWrittenAfterTheRulesReadIsSeenBeforeTheRoleIsTakenOut(t *testing.T) {
	a := newAccount()
	rs := atTheDelete[0].plan(a)
	d, _ := countingDeleter(t, a, 2, func(a *account) {
		// The rule reads the role, the profile and then the role's
		// profiles: the launch stamps the profile at that last read.
		a.before["IAM.ListInstanceProfilesForRole"] = func() { a.tags["spawn-instance-abc"] = stamped(now) }
	})
	act := execute(t, d, footprint.ModeReap, rs...)[profileARN]
	want := "at the delete: " + instancerole.KeepProfileLaunchedPrefix + instancerole.LastLaunchTagKey + "=" +
		instancerole.FormatLastLaunch(now) + "); left until " + instancerole.FormatLastLaunch(now.Add(instancerole.Grace))
	if act.Outcome != footprint.OutcomeRefused || act.Reason != want || act.Err != nil {
		t.Errorf("the profile: %s (%q, %v), want refused %q, with no error", act.Outcome, act.Reason, act.Err, want)
	}
	noDeletes(t, a)
}
