package reaperdeploy

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/spore-host/libs/lifecycle"
	"github.com/spore-host/libs/lifecycle/lifecycletest"
	"github.com/spore-host/libs/tags"

	"github.com/spore-host/spawn/pkg/leasejudge/leasejudgetest"
)

// leaseWorld is an account's lifecycle table, with a clock.
type leaseWorld struct {
	now time.Time
	f   *lifecycletest.Fake
	c   *lifecycle.Client
}

func newLeaseWorld(t *testing.T) *leaseWorld {
	t.Helper()
	w := &leaseWorld{now: time.Now().Truncate(time.Second)}
	f := lifecycletest.New()
	w.f = f
	c, err := lifecycle.New(lifecycle.Options{
		DynamoDB:      func(string) (lifecycle.API, error) { return f, nil },
		ControlRegion: "us-east-1", Now: func() time.Time { return w.now },
		Sleep: func(context.Context, time.Duration) error { return nil },
	})
	if err != nil {
		t.Fatal(err)
	}
	w.c = c
	return w
}

// mark is a spawn launch marking scope (pkg/lifecyclemark), observe the
// reaper's account-idle sweep recording what it saw.
func (w *leaseWorld) mark(t *testing.T, scope string) {
	t.Helper()
	if err := w.c.MarkActive(context.Background(), tags.ToolSpawn, scope); err != nil {
		t.Fatal(err)
	}
}

func (w *leaseWorld) observe(t *testing.T, scope string, active bool) {
	t.Helper()
	if _, _, err := w.c.Observe(context.Background(), tags.ToolSpawn, scope, active); err != nil {
		t.Fatal(err)
	}
}

// tearDown is a teardown of scope that finished: spawn marked the scope,
// it went idle, and a teardown claimed it and removed spawn's item
// (lifecycle Lease.Finish), leaving it unmarked. It moves the clock on 2h.
func (w *leaseWorld) tearDown(t *testing.T, scope string) {
	t.Helper()
	w.mark(t, scope)
	w.observe(t, scope, false)
	w.now = w.now.Add(2 * time.Hour)
	l, err := w.c.Claim(context.Background(), tags.ToolSpawn, scope, 0)
	if err != nil {
		t.Fatal(err)
	}
	if err := l.Finish(context.Background()); err != nil {
		t.Fatal(err)
	}
}

func TestLeaseIdlenessReadsTheVerdict(t *testing.T) {
	regions := []string{"us-east-1"}
	t.Run("no verdict is undetermined", func(t *testing.T) {
		w := newLeaseWorld(t)
		if v := LeaseIdleness(context.Background(), w.c, regions, w.now); v.Determined {
			t.Fatalf("%+v: want undetermined with no item", v)
		}
	})
	t.Run("an item no creator marked is undetermined", func(t *testing.T) {
		w := newLeaseWorld(t)
		w.observe(t, "us-east-1", false)
		w.observe(t, lifecycle.ScopeGlobal, false)
		w.now = w.now.Add(72 * time.Hour)
		if v := LeaseIdleness(context.Background(), w.c, regions, w.now); v.Determined {
			t.Fatalf("%+v: want undetermined for epoch-0 items (lease unavailable)", v)
		}
	})
	// spawn#1743: as the sweep no longer holds the global scope for a region
	// no creator has marked, a region without a verdict (never marked, or
	// observed but never marked, or its item removed by a regional teardown
	// that finished) is passed over; the global scope's verdict covers it.
	// The global scope itself must have one.
	t.Run("a region no creator marked is passed over", func(t *testing.T) {
		for name, unmarked := range map[string]func(w *leaseWorld){
			"no item":    func(*leaseWorld) {},
			"epoch 0":    func(w *leaseWorld) { w.observe(t, "eu-west-1", false) },
			"torn down":  func(w *leaseWorld) { w.tearDown(t, "eu-west-1") },
			"two of two": func(w *leaseWorld) { w.observe(t, "eu-west-1", false); w.tearDown(t, "us-east-1") },
		} {
			t.Run(name, func(t *testing.T) {
				w := newLeaseWorld(t)
				w.mark(t, "us-east-1")
				w.mark(t, lifecycle.ScopeGlobal)
				w.observe(t, "us-east-1", false)
				w.observe(t, lifecycle.ScopeGlobal, false)
				unmarked(w)
				w.now = w.now.Add(30 * time.Hour)
				v := LeaseIdleness(context.Background(), w.c, []string{"us-east-1", "eu-west-1"}, w.now)
				if !v.Determined || v.Active != "" || v.IdleFor < 29*time.Hour {
					t.Fatalf("%+v: want determined and idle about 30h, eu-west-1 passed over", v)
				}
			})
		}
	})
	t.Run("the global scope without a verdict is undetermined", func(t *testing.T) {
		w := newLeaseWorld(t)
		w.mark(t, "us-east-1")
		w.observe(t, "us-east-1", false)
		w.now = w.now.Add(30 * time.Hour)
		v := LeaseIdleness(context.Background(), w.c, regions, w.now)
		if v.Determined || !strings.Contains(v.Why, "no lifecycle verdict for "+lifecycle.ScopeGlobal) {
			t.Fatalf("%+v: want undetermined, naming the global scope", v)
		}
	})
	t.Run("a region whose verdict cannot be read is undetermined", func(t *testing.T) {
		w := newLeaseWorld(t)
		for _, sc := range []string{"us-east-1", lifecycle.ScopeGlobal} {
			w.mark(t, sc)
			w.observe(t, sc, false)
		}
		c, err := lifecycle.New(lifecycle.Options{
			DynamoDB: func(region string) (lifecycle.API, error) {
				if region == "eu-west-1" {
					return nil, errors.New("AccessDenied")
				}
				return w.f, nil
			},
			ControlRegion: "us-east-1", Now: func() time.Time { return w.now },
		})
		if err != nil {
			t.Fatal(err)
		}
		v := LeaseIdleness(context.Background(), c, []string{"us-east-1", "eu-west-1"}, w.now.Add(30*time.Hour))
		if v.Determined || !strings.Contains(v.Why, "eu-west-1 could not be read") {
			t.Fatalf("%+v: want undetermined, naming eu-west-1", v)
		}
	})
	t.Run("idle in every scope is the shortest idleness", func(t *testing.T) {
		w := newLeaseWorld(t)
		w.mark(t, "us-east-1")
		w.mark(t, lifecycle.ScopeGlobal)
		w.observe(t, "us-east-1", false)
		w.now = w.now.Add(10 * time.Hour)
		w.observe(t, lifecycle.ScopeGlobal, false)
		w.now = w.now.Add(5 * time.Hour)
		v := LeaseIdleness(context.Background(), w.c, regions, w.now)
		if !v.Determined || v.Active != "" || v.IdleFor != 5*time.Hour {
			t.Fatalf("%+v: want determined, idle for 5h (the global scope's)", v)
		}
	})
	t.Run("any active scope is active", func(t *testing.T) {
		w := newLeaseWorld(t)
		w.mark(t, "us-east-1")
		w.mark(t, lifecycle.ScopeGlobal)
		w.observe(t, lifecycle.ScopeGlobal, false)
		w.observe(t, "us-east-1", true)
		v := LeaseIdleness(context.Background(), w.c, regions, w.now.Add(48*time.Hour))
		if !v.Determined || !strings.Contains(v.Active, "us-east-1") {
			t.Fatalf("%+v: want active in us-east-1", v)
		}
	})
	t.Run("an unreadable table is undetermined", func(t *testing.T) {
		c, err := lifecycle.New(lifecycle.Options{DynamoDB: func(string) (lifecycle.API, error) { return nil, errors.New("AccessDenied") }})
		if err != nil {
			t.Fatal(err)
		}
		if v := LeaseIdleness(context.Background(), c, regions, time.Now()); v.Determined {
			t.Fatalf("%+v: want undetermined", v)
		}
	})
}

// spawn#1705: the verdict is judged as the reaper's sweep judges it, by the
// timed rules (pkg/leasejudge): what keeps a scope in use counts whatever
// state the reaper last recorded, and an older spawn's mark, which records no
// time, is idle only from the observation after it.
func TestLeaseIdlenessJudgesByTheTimedRules(t *testing.T) {
	regions := []string{"us-east-1"}
	ctx := context.Background()
	// settled is both scopes marked and observed idle two days ago.
	settled := func(t *testing.T) *leaseWorld {
		w := newLeaseWorld(t)
		for _, sc := range []string{"us-east-1", lifecycle.ScopeGlobal} {
			w.mark(t, sc)
			w.observe(t, sc, false)
		}
		w.now = w.now.Add(48 * time.Hour)
		return w
	}
	t.Run("a creator's pulse within the hour is in use, though the reaper recorded IDLE", func(t *testing.T) {
		w := settled(t)
		w.mark(t, "us-east-1")
		w.observe(t, "us-east-1", false)
		if it, _, _ := w.c.Get(ctx, tags.ToolSpawn, "us-east-1"); it.State != lifecycle.StateIdle {
			t.Fatalf("the reaper recorded %s, want IDLE", it.State)
		}
		w.now = w.now.Add(10 * time.Minute)
		v := LeaseIdleness(ctx, w.c, regions, w.now)
		if !v.Determined || !strings.Contains(v.Active, "us-east-1 is in use (a creator marked it active at") {
			t.Fatalf("%+v: want us-east-1 in use by the pulse", v)
		}
	})
	t.Run("a hold is in use", func(t *testing.T) {
		w := settled(t)
		if err := w.c.AddHold(ctx, tags.ToolSpawn, lifecycle.ScopeGlobal, tags.ToolCalque); err != nil {
			t.Fatal(err)
		}
		w.observe(t, lifecycle.ScopeGlobal, false)
		if v := LeaseIdleness(ctx, w.c, regions, w.now.Add(72*time.Hour)); !strings.Contains(v.Active, "held by [calque]") {
			t.Fatalf("%+v: want the global scope in use by calque's hold", v)
		}
	})
	t.Run("an older spawn's mark is idle only from the observation after it", func(t *testing.T) {
		w := settled(t)
		if err := leasejudgetest.MarkActive(ctx, w.f, tags.ToolSpawn, "us-east-1", w.now); err != nil {
			t.Fatal(err)
		}
		if v := LeaseIdleness(ctx, w.c, regions, w.now); !strings.Contains(v.Active, "older spawn") {
			t.Fatalf("%+v: want in use by the older spawn's mark until the reaper observes", v)
		}
		w.now = w.now.Add(10 * time.Minute)
		w.observe(t, "us-east-1", false)
		w.now = w.now.Add(time.Hour)
		if v := LeaseIdleness(ctx, w.c, regions, w.now); !v.Determined || v.Active != "" || v.IdleFor != time.Hour {
			t.Fatalf("%+v: want idle for 1h, from the observation, not two days from the stamps before the mark", v)
		}
	})
}

// --if-idle-for (spawn#1654) judges idleness by the lifecycle verdict, and
// keeps the refusals it had: undetermined, and a reaper that does not run.
func TestIdleTeardownRefusal(t *testing.T) {
	ranLogs := func(now time.Time) *fakeLogs {
		return &fakeLogs{events: runs(now.Add(-40*time.Minute), now.Add(-10*time.Minute), 10*time.Minute)}
	}
	deployer := func(now time.Time, env map[string]string, logs *fakeLogs) *Deployer {
		d := idleDeployer(logs)
		if env == nil {
			env = map[string]string{"REAPER_REGIONS": "us-east-1"}
		}
		d.Lambda = &fakeLambda{exists: true, env: env}
		d.Events = &fakeEvents{}
		return d
	}
	idleFor := func(t *testing.T, d time.Duration) *leaseWorld {
		w := newLeaseWorld(t)
		for _, sc := range []string{"us-east-1", lifecycle.ScopeGlobal} {
			w.mark(t, sc)
			w.observe(t, sc, false)
		}
		w.now = w.now.Add(d)
		return w
	}
	ctx := context.Background()

	w := idleFor(t, 20*time.Hour)
	if why := deployer(w.now, nil, ranLogs(w.now)).IdleTeardownRefusal(ctx, w.c, nil, "us-east-1", 12*time.Hour, w.now); why != "" {
		t.Errorf("idle 20h, --if-idle-for 12h: refused (%s), want allowed", why)
	}
	// spawn#1743: a REAPER_REGIONS region no launch has marked does not keep
	// the reaper, as it no longer holds the sweep's global scope.
	two := map[string]string{"REAPER_REGIONS": "us-east-1,eu-west-1"}
	if why := deployer(w.now, two, ranLogs(w.now)).IdleTeardownRefusal(ctx, w.c, nil, "us-east-1", 12*time.Hour, w.now); why != "" {
		t.Errorf("idle 20h, eu-west-1 never marked, --if-idle-for 12h: refused (%s), want allowed", why)
	}
	for name, c := range map[string]struct {
		w    *leaseWorld
		env  map[string]string
		logs func(time.Time) *fakeLogs
		want time.Duration
		lerr error
		says string
	}{
		"idle too briefly":        {w: idleFor(t, 2*time.Hour), want: 12 * time.Hour, says: "less than"},
		"beyond the grace":        {w: idleFor(t, 20*time.Hour), want: 48 * time.Hour, says: "longer than the reaper's account-idle grace"},
		"the sweep is off":        {w: idleFor(t, 20*time.Hour), env: map[string]string{"REAPER_ACCOUNT_IDLE": "off"}, want: time.Hour, says: "is off"},
		"the reaper never ran":    {w: idleFor(t, 20*time.Hour), logs: func(time.Time) *fakeLogs { return &fakeLogs{} }, want: time.Hour, says: "broken schedule"},
		"the logs are unreadable": {w: idleFor(t, 20*time.Hour), logs: func(time.Time) *fakeLogs { return &fakeLogs{err: errors.New("denied")} }, want: time.Hour, says: "could not determine"},
		"no lifecycle table":      {w: idleFor(t, 20*time.Hour), lerr: errors.New("no client"), want: time.Hour, says: "could not determine"},
		"no verdict":              {w: newLeaseWorld(t), want: time.Hour, says: "no lifecycle verdict"},
	} {
		t.Run(name, func(t *testing.T) {
			logs := ranLogs(c.w.now)
			if c.logs != nil {
				logs = c.logs(c.w.now)
			}
			why := deployer(c.w.now, c.env, logs).IdleTeardownRefusal(ctx, c.w.c, c.lerr, "us-east-1", c.want, c.w.now)
			if !strings.Contains(why, c.says) {
				t.Errorf("refusal %q, want one saying %q", why, c.says)
			}
		})
	}

	// A longer grace lets a longer wait through.
	w = idleFor(t, 40*24*time.Hour)
	env := map[string]string{"REAPER_REGIONS": "us-east-1", "REAPER_ACCOUNT_IDLE_GRACE": "30d"}
	if why := deployer(w.now, env, ranLogs(w.now)).IdleTeardownRefusal(ctx, w.c, nil, "us-east-1", 30*24*time.Hour, w.now); why != "" {
		t.Errorf("grace 30d, idle 40d, --if-idle-for 30d: refused (%s)", why)
	}

	// Activity in one scope keeps the reaper.
	w = idleFor(t, 20*time.Hour)
	w.observe(t, lifecycle.ScopeGlobal, true)
	if why := deployer(w.now, nil, ranLogs(w.now)).IdleTeardownRefusal(ctx, w.c, nil, "us-east-1", time.Hour, w.now); !strings.Contains(why, "active") {
		t.Errorf("active global scope: %q, want refused as active", why)
	}
}
