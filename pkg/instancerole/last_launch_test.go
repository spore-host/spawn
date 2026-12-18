package instancerole

import (
	"context"
	"strings"
	"testing"
	"time"
)

// A role and profile old and idle by every other measure are kept while a
// launch stamped the profile (LastLaunchTagKey) within Grace: such a launch
// reuses both, changes neither's age, and has no instance up yet
// (spawn#1739). That keep is a wait. A stamp that is not a time is kept as
// unproven. With no stamp, which an older spawn's launches left, the pair is
// decided as before. Only the profile's stamp counts.
func TestDecideKeepsAPairALaunchStampedWithinTheGrace(t *testing.T) {
	for _, c := range []struct {
		name           string
		mutate         func(*Facts)
		del            bool
		wait, unproven bool
		want           string
	}{
		{"no stamp: an older spawn's", func(*Facts) {}, true, false, false, ""},
		{"stamped exactly the grace ago", func(f *Facts) { f.ProfileTags[LastLaunchTagKey] = FormatLastLaunch(now.Add(-Grace)) }, true, false, false, ""},
		{"stamped a second inside the grace", func(f *Facts) { f.ProfileTags[LastLaunchTagKey] = FormatLastLaunch(now.Add(-Grace + time.Second)) },
			false, true, false, KeepProfileLaunchedPrefix + LastLaunchTagKey + "=" + FormatLastLaunch(now.Add(-Grace+time.Second)) +
				"); left until " + FormatLastLaunch(now.Add(time.Second))},
		{"stamped ahead of this clock", func(f *Facts) { f.ProfileTags[LastLaunchTagKey] = FormatLastLaunch(now.Add(time.Hour)) },
			false, true, false, KeepProfileLaunchedPrefix},
		{"a stamp that is not a time", func(f *Facts) { f.ProfileTags[LastLaunchTagKey] = "last week" }, false, false, true, KeepProfileStampUnreadable},
		{"the stamp on the role, not the profile", func(f *Facts) { f.RoleTags[LastLaunchTagKey] = FormatLastLaunch(now) }, true, false, false, ""},
		// What uses it now, or will, says so before the stamp does.
		{"stamped and on an instance", func(f *Facts) {
			f.ProfileTags[LastLaunchTagKey] = FormatLastLaunch(now)
			f.InUse = true
		}, false, false, false, KeepInUse},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := deletable()
			c.mutate(&f)
			v := decide(f, now, Options{})
			if v.Delete != c.del || v.Wait != c.wait || v.Unproven != c.unproven || !strings.HasPrefix(v.Reason, c.want) {
				t.Errorf("got %+v, want delete %v, wait %v, unproven %v, reason %q", v, c.del, c.wait, c.unproven, c.want)
			}
			if ok, why := Decide(f, now); ok != c.del || why != v.Reason {
				t.Errorf("Decide: %v %q, want %v %q", ok, why, c.del, v.Reason)
			}
		})
	}
}

// The sweeps that delete pairs (the reaper's, `spawn cleanup
// --instance-roles`) and Inspect keep a pair a launch stamped within the
// grace, and say it is a wait.
func TestSweepAndInspectKeepAPairALaunchStampedWithinTheGrace(t *testing.T) {
	stamped := func() map[string]*fakeRole {
		r := oldRole()
		r.profileTags[LastLaunchTagKey] = FormatLastLaunch(now.Add(-time.Hour))
		return map[string]*fakeRole{"spawn-instance-stamped": r, "spawn-instance-bare": oldRole()}
	}
	f := &fakeIAM{roles: stamped()}
	res, err := Sweep(context.Background(), f, map[string]bool{}, noRefs(t), now, true)
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range f.mutations() {
		if strings.Contains(m, "spawn-instance-stamped") {
			t.Errorf("reap touched the stamped pair: %s", m)
		}
	}
	for _, d := range res.Decisions {
		switch d.Name {
		case "spawn-instance-stamped":
			if d.Delete || !d.Wait || !strings.HasPrefix(d.Reason, KeepProfileLaunchedPrefix) {
				t.Errorf("the stamped pair: %+v, want kept, a wait", d)
			}
		case "spawn-instance-bare":
			if !d.Deleted {
				t.Errorf("the unstamped pair: %+v, want deleted, as before the stamp", d)
			}
		}
	}

	d, _, err := Inspect(context.Background(), &fakeIAM{roles: stamped()}, "spawn-instance-stamped", map[string]bool{}, noRefs(t), now, Options{})
	if err != nil || d.Delete || !d.Wait {
		t.Errorf("Inspect: %+v, %v; want kept, a wait", d, err)
	}
}
