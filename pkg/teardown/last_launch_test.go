package teardown

import (
	"strings"
	"testing"
	"time"

	"github.com/spore-host/libs/footprint"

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
