package instancerole

import (
	"strings"
	"testing"
	"time"
)

// orphanDeletable is an orphaned profile every condition allows deleting:
// spawn's, holding no role, on no instance, named by no schedule, and last
// stamped by a launch two days ago.
func orphanDeletable() OrphanFacts {
	return OrphanFacts{
		Name: "spawn-instance-af541989",
		Tags: map[string]string{ManagedTagKey: ManagedTagValue, LastLaunchTagKey: FormatLastLaunch(now.Add(-48 * time.Hour))},
	}
}

// Each condition of the orphan rule (spawn#1739) is required on its own:
// break exactly one, keep the rest deletable, and the profile is kept for
// that reason. Only the grace is a wait, and only a stamp missing or not a
// time is unproven.
func TestDecideOrphanEachConditionIsRequired(t *testing.T) {
	if d := DecideOrphan(orphanDeletable(), now); !d.Delete || d.Wait {
		t.Fatalf("the baseline must be deletable, got %+v", d)
	}
	cases := []struct {
		name   string
		mutate func(*OrphanFacts)
		want   string
		wait   bool
	}{
		{"no stamp: an older spawn's", func(f *OrphanFacts) { delete(f.Tags, LastLaunchTagKey) }, KeepOrphanUnstamped, false},
		{"a stamp that is not a time", func(f *OrphanFacts) { f.Tags[LastLaunchTagKey] = "last week" }, KeepOrphanStampUnreadable, false},
		{"stamped within the grace", func(f *OrphanFacts) { f.Tags[LastLaunchTagKey] = FormatLastLaunch(now.Add(-Grace + time.Minute)) },
			"its role is gone, but a launch used it within the 24h grace", true},
		{"stamped ahead of this clock", func(f *OrphanFacts) { f.Tags[LastLaunchTagKey] = FormatLastLaunch(now.Add(time.Hour)) },
			"its role is gone, but a launch used it within the 24h grace", true},
		{"holds a role", func(f *OrphanFacts) { f.Roles = []string{"spawn-instance-af541989"} }, KeepOrphanHoldsRolePrefix + "spawn-instance-af541989", false},
		{"on an instance", func(f *OrphanFacts) { f.InUse = true }, KeepInUse, false},
		{"named by a schedule", func(f *OrphanFacts) { f.ReferencedBy = []string{"schedule s1"} }, KeepReferencedPrefix + "schedule s1", false},
		{"not tagged spawn:managed=true", func(f *OrphanFacts) { delete(f.Tags, ManagedTagKey) }, KeepProfileUntagged, false},
		{"spore.host's service", func(f *OrphanFacts) { f.Tags["spore-host:role"] = "service" }, KeepService, false},
		{"dual-claimed by calque (spawn#1800)", func(f *OrphanFacts) { f.Tags["spore-host:managed-by"] = "calque" },
			KeepOtherToolPrefix + "calque: calque's, not spawn's", false},
		{"not the per-task prefix", func(f *OrphanFacts) { f.Name = "my-own-profile" }, KeepNotPerTask, false},
		{"the shared spored profile", func(f *OrphanFacts) { f.Name = SharedProfileName }, KeepShared, false},
		{"a pre-#1319 pool profile", func(f *OrphanFacts) {
			f.Name = LegacyPoolWorkerRoleName("run1")
			f.Tags[PoolRunIDTagKey] = "run1"
		}, KeepNotPerTask, false},
		{"a pool profile its run id does not name", func(f *OrphanFacts) {
			f.Name = PoolWorkerRoleName("run1")
			f.Tags[PoolRunIDTagKey] = "run2"
		}, KeepPoolProfileUnmatched, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f := orphanDeletable()
			c.mutate(&f)
			d := DecideOrphan(f, now)
			if d.Delete || d.Wait != c.wait || !strings.HasPrefix(d.Reason, c.want) {
				t.Errorf("got %+v, want kept (wait %v) for %q", d, c.wait, c.want)
			}
			// Only a stamp that cannot show the profile unused is unproven:
			// nothing is seen using it, and it is not kept as in use.
			if unproven := c.want == KeepOrphanUnstamped || c.want == KeepOrphanStampUnreadable; d.Unproven != unproven {
				t.Errorf("got %+v, want unproven %v", d, unproven)
			}
		})
	}
	// A pool profile its run id names is a per-task profile like any other.
	f := orphanDeletable()
	f.Name = PoolWorkerRoleName("run1")
	f.Tags[PoolRunIDTagKey] = "run1"
	if d := DecideOrphan(f, now); !d.Delete {
		t.Errorf("a matching pool profile: %+v, want deletable", d)
	}
}

// The grace is the per-task rule's, and it is exclusive: a stamp exactly
// Grace old may go, one a second younger may not.
func TestDecideOrphanGraceBoundary(t *testing.T) {
	for _, c := range []struct {
		age  time.Duration
		wait bool
	}{{Grace, false}, {Grace - time.Second, true}} {
		f := orphanDeletable()
		f.Tags[LastLaunchTagKey] = FormatLastLaunch(now.Add(-c.age))
		if d := DecideOrphan(f, now); d.Wait != c.wait || d.Delete == c.wait {
			t.Errorf("stamp %v old: %+v, want wait %v", c.age, d, c.wait)
		}
	}
}
