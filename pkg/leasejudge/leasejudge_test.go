package leasejudge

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

const scope = "us-east-1"

// world is one region's lifecycle table and a current client (the libs this
// build links) on a clock the test moves.
type world struct {
	t   *testing.T
	now time.Time
	f   *lifecycletest.Fake
	c   *lifecycle.Client
}

func newWorld(t *testing.T) *world {
	t.Helper()
	w := &world{t: t, now: time.Date(2026, 11, 16, 12, 0, 0, 0, time.UTC), f: lifecycletest.New()}
	c, err := lifecycle.New(lifecycle.Options{
		DynamoDB:      func(string) (lifecycle.API, error) { return w.f, nil },
		ControlRegion: "us-east-1", Owner: "spawn-ttl-reaper",
		Now:   func() time.Time { return w.now },
		Sleep: func(context.Context, time.Duration) error { return nil },
	})
	if err != nil {
		t.Fatal(err)
	}
	w.c = c
	return w
}

func (w *world) ok(err error) {
	w.t.Helper()
	if err != nil {
		w.t.Fatal(err)
	}
}

func (w *world) item() lifecycle.Item {
	w.t.Helper()
	it, ok, err := w.c.Get(context.Background(), tags.ToolSpawn, scope)
	if err != nil || !ok {
		w.t.Fatalf("no item: %v", err)
	}
	return it
}

// observeIdle is the reaper's idle Observe, with the current client.
func (w *world) observeIdle() lifecycle.Item {
	w.t.Helper()
	it, _, err := w.c.Observe(context.Background(), tags.ToolSpawn, scope, false)
	w.ok(err)
	return it
}

func (w *world) v055MarkActive() {
	w.t.Helper()
	w.ok(leasejudgetest.MarkActive(context.Background(), w.f, tags.ToolSpawn, scope, w.now))
}

// A mixed fleet, judged by one set of rules: an item each writer leaves, by
// spawn's creators (MarkActive, a pulse; spawn-ts makes the same write), by
// spawn CLIs on libs v0.55.0, by a lagotto-style creator mark, a hold and a
// teardown's lease.
func TestJudgeAMixedFleet(t *testing.T) {
	ctx := context.Background()
	t0 := time.Date(2026, 11, 16, 12, 0, 0, 0, time.UTC)
	for name, c := range map[string]struct {
		setup func(w *world)
		inUse string    // a fragment of WhyInUse, "" for not in use
		since time.Time // IdleSince when not in use
	}{
		"a current pulse, 10 minutes old": {
			setup: func(w *world) { w.ok(w.c.MarkActive(ctx, tags.ToolSpawn, scope)); w.now = w.now.Add(10 * time.Minute) },
			inUse: "a creator marked it active at 2026-11-16T12:00:00Z",
		},
		"a current pulse, observed idle, two hours old": {
			setup: func(w *world) {
				w.ok(w.c.MarkActive(ctx, tags.ToolSpawn, scope))
				w.now = w.now.Add(10 * time.Minute)
				w.observeIdle()
				w.now = w.now.Add(110 * time.Minute)
			},
			since: t0.Add(MarkBound), // the pulse's hour, not the observation's idleSince
		},
		"an older spawn's mark, not yet observed": {
			setup: func(w *world) { w.v055MarkActive(); w.now = w.now.Add(48 * time.Hour) },
			inUse: "an older spawn (libs v0.55.0) marked it ACTIVE",
		},
		"an older spawn's mark, observed idle by an older reaper": {
			setup: func(w *world) {
				w.v055MarkActive()
				w.ok(leasejudgetest.ObserveIdle(ctx, w.f, tags.ToolSpawn, scope, w.now.Add(time.Minute)))
				w.now = w.now.Add(30 * time.Hour)
			},
			since: t0.Add(time.Minute), // the stored idleSince, the one time it has
		},
		"a creator's live mark": {
			setup: func(w *world) {
				_, err := w.c.Mark(ctx, tags.ToolSpawn, scope)
				w.ok(err)
				w.now = w.now.Add(30 * time.Minute)
			},
			inUse: "a creator's mark from 2026-11-16T12:00:00Z is on it",
		},
		"a hold": {
			setup: func(w *world) {
				w.ok(w.c.AddHold(ctx, tags.ToolSpawn, scope, tags.ToolCalque))
				w.now = w.now.Add(72 * time.Hour)
			},
			inUse: "held by [calque]",
		},
		"a live lease": {
			setup: func(w *world) {
				w.ok(w.c.MarkActive(ctx, tags.ToolSpawn, scope))
				w.now = w.now.Add(2 * time.Hour)
				w.observeIdle()
				_, err := w.c.ClaimIfUnchanged(ctx, tags.ToolSpawn, scope, 0, lifecycle.ExpectOf(w.item(), true))
				w.ok(err)
			},
			inUse: "a lease is held by spawn-ttl-reaper (heartbeat 2026-11-16T14:00:00Z)",
		},
	} {
		t.Run(name, func(t *testing.T) {
			w := newWorld(t)
			c.setup(w)
			it := w.item()
			why := WhyInUse(w.c, it)
			switch {
			case c.inUse != "" && !strings.Contains(why, c.inUse):
				t.Fatalf("WhyInUse = %q, want it to say %q (item %+v)", why, c.inUse, it)
			case c.inUse == "" && why != "":
				t.Fatalf("in use (%s), want idle (item %+v)", why, it)
			case c.inUse != "":
				if s := IdleSince(w.c, it); !s.IsZero() || IdleFor(w.c, it, w.now) != 0 {
					t.Errorf("in use, but IdleSince %s, IdleFor %s; want zero", s, IdleFor(w.c, it, w.now))
				}
			default:
				if s := IdleSince(w.c, it); !s.Equal(c.since) {
					t.Errorf("IdleSince %s, want %s (item %+v)", s, c.since, it)
				}
				if d := IdleFor(w.c, it, w.now); d != w.now.Sub(c.since) {
					t.Errorf("IdleFor %s, want %s", d, w.now.Sub(c.since))
				}
			}
		})
	}
}

// The hazard the stored idleSince guards against (package documentation): a
// spawn CLI on libs v0.55.0 marks an item a current writer stamped long ago,
// and the reaper's idle Observe stamps it again. Dated from the older
// lastActivityAt, as lifecycle's IdleSince did up to libs v0.57.0, the item
// is idle from before that mark, and a claim on that judgment takes the scope
// minutes after the older CLI began creating. lifecycle's IdleSince, which
// leasejudge's is, dates it from the Observe that followed the mark (libs#96;
// spawn#1718 added the same rule here before libs had it), and a claim with
// the grace is refused.
func TestJudgeKeepsAnOlderSpawnsMark(t *testing.T) {
	ctx := context.Background()
	w := newWorld(t)
	w.ok(w.c.MarkActive(ctx, tags.ToolSpawn, scope))
	w.now = w.now.Add(10 * time.Minute)
	w.observeIdle()
	w.now = w.now.Add(72 * time.Hour)

	w.v055MarkActive() // an older CLI starts creating
	marked := w.now
	if why := WhyInUse(w.c, w.item()); !strings.Contains(why, "older spawn") {
		t.Fatalf("after the older mark: %q, want in use by an older spawn", why)
	}
	w.now = w.now.Add(5 * time.Minute)
	it := w.observeIdle() // the reaper's next run sees no instance yet

	// lifecycle's own rule, since libs v0.58.0. leasejudge relies on it and no
	// longer adds the stored idleSince itself.
	if libs := w.c.IdleSince(it, MarkBound); libs.Before(marked) {
		t.Fatalf("lifecycle.IdleSince %s is before the older mark (%s): libs no longer dates an item's idleness from its stored "+
			"idleSince (libs#96); restore leasejudge's stored-idleSince rule (spawn#1718) or fix libs", libs, marked)
	}
	if got := IdleSince(w.c, it); got.Before(marked) {
		t.Fatalf("IdleSince %s is before the older spawn's mark at %s: a claim could take what it is creating", got, marked)
	}
	if d := IdleFor(w.c, it, w.now); d != 0 {
		t.Errorf("IdleFor %s, want 0 (idle from the observation just made)", d)
	}

	grace := 24 * time.Hour
	if _, err := w.c.ClaimIfUnchanged(ctx, tags.ToolSpawn, scope, grace, lifecycle.ExpectOf(it, true)); !errors.Is(err, lifecycle.ErrNotClaimable) {
		t.Fatalf("a claim with the grace: %v, want refused", err)
	}
	// Rule 1 of CLAUDE.md's gates: what the refusal above prevents. The item
	// is claimable as such: a claim with no grace, which trusts the caller's
	// judgment, takes it. So the judgment (idle for 0) and the grace are what
	// keep the older CLI's scope.
	if l, err := w.c.ClaimIfUnchanged(ctx, tags.ToolSpawn, scope, 0, lifecycle.ExpectOf(it, true)); err != nil || l == nil {
		t.Fatalf("a grace-0 claim: %v; want it to succeed, or this test shows nothing", err)
	}
}

// An idle Observe removes a creator mark older than MarkBound. Up to libs
// v0.57.0, lifecycle's IdleSince then fell back to the mark's own time, an
// hour earlier than it judged a moment before; since libs v0.58.0 the
// Observe stamps the time it removed the mark (libs#96). leasejudge, which
// judges by lifecycle's rule, does not move back.
func TestJudgeDoesNotMoveBackWhenADeadMarkIsRemoved(t *testing.T) {
	ctx := context.Background()
	w := newWorld(t)
	_, err := w.c.Mark(ctx, tags.ToolSpawn, scope) // a creator that dies
	w.ok(err)
	w.now = w.now.Add(MarkBound + 10*time.Minute)
	before := IdleSince(w.c, w.item())
	if !before.Equal(w.now.Add(-10 * time.Minute)) {
		t.Fatalf("before the Observe: idle since %s, want the mark's time plus MarkBound", before)
	}
	it := w.observeIdle()
	if len(it.Marks) != 0 {
		t.Fatalf("the dead mark is still there: %+v", it.Marks)
	}
	if after := IdleSince(w.c, it); after.Before(before) {
		t.Errorf("after the Observe removed the dead mark: idle since %s, before the %s it was judged a moment earlier", after, before)
	}
}

// No time at all is never taken for idle.
func TestIdleForNeedsATime(t *testing.T) {
	w := newWorld(t)
	if d := IdleFor(w.c, lifecycle.Item{State: lifecycle.StateIdle, StampState: lifecycle.StateIdle}, w.now); d != 0 {
		t.Errorf("an IDLE item with no time: idle for %s, want 0", d)
	}
}
