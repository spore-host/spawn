package main

import (
	"context"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/spore-host/calque/pkg/calquefootprint"
	"github.com/spore-host/libs/footprint"
	"github.com/spore-host/libs/lifecycle"

	"github.com/spore-host/spawn/pkg/leasejudge"
)

// A stale lease (spawn#1762, accountidle.go): a run that ends while it
// holds a lease leaves it claimed until it is stale, and the run that then
// ends it logs it and counts it, once.

// runDiesAt runs the sweep as an invocation that is killed (the Lambda's
// timeout) right before d deletes arn: its goroutine ends there
// (runtime.Goexit), so nothing after that point runs, and the lease it holds
// is neither released nor finished.
func (w *idleWorld) runDiesAt(d *recordingDeleter, arn string) {
	w.t.Helper()
	prev := d.onDelete
	died := false
	d.onDelete = func(a string) {
		if a == arn {
			died = true
			runtime.Goexit()
		}
		if prev != nil {
			prev(a)
		}
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		var sum Summary
		w.r.sweepAccountIdle(context.Background(), w.acct, &infraReader{api: w.infra, now: w.clock.Now}, w.clock.Now(), &sum)
	}()
	<-done
	d.onDelete = prev
	if !died {
		w.t.Fatalf("the run never reached the delete of %s, so it did not die mid-reap:\n%s", arn, w.logs.String())
	}
}

// takeoverLines are the stale-lease lines logged since from, from
// "account-idle:" on (the world's log keeps log's timestamp).
func (w *idleWorld) takeoverLines(from int) []string {
	var out []string
	for _, l := range strings.Split(w.logs.String()[from:], "\n") {
		if strings.Contains(l, "stale lease taken over") {
			if i := strings.Index(l, "account-idle:"); i >= 0 {
				l = l[i:]
			}
			out = append(out, l)
		}
	}
	return out
}

// spawn's reap dies mid-plan holding the global lease. The next run, inside
// the stale bound, finds the scope in use by that lease and takes nothing
// over; the first run past it ends the lease with its observation, logs
// whose it was, where it stopped and when it last heartbeated, counts it
// once, and resumes the plan, which finishes. The run after that has
// nothing to take over.
func TestAccountIdleStaleSpawnLeaseIsTakenOverAndSaidSo(t *testing.T) {
	w, order := reapWorld(t, accountIdleReport)
	w.markActive(reapScopes...)
	w.run()
	w.clock.add(leasejudge.MarkBound + 25*time.Hour)
	died := w.clock.Now()
	w.runDiesAt(w.deleter, reapProfile)
	if want := []string{reapSG}; !slices.Equal(*order, want) {
		t.Fatalf("the dying run deleted %v, want %v", *order, want)
	}
	if it := w.item(lifecycle.ScopeGlobal); it.State != lifecycle.StateTeardown || it.Lease == nil {
		t.Fatalf("global after the run died: %+v, want TEARDOWN under the dead run's lease", it)
	}

	// Inside the stale bound the lease is live: in use, nothing taken over.
	w.clock.add(10 * time.Minute)
	from := w.logs.Len()
	sum := w.run()
	if sum.AccountIdleStaleTakeovers != 0 || sum.AccountIdleClaimed != 0 || len(*order) != 1 {
		t.Errorf("10 min after: %+v, deleted %v; want the lease live, nothing claimed or taken over", sum, *order)
	}
	if l := w.takeoverLines(from); len(l) != 0 {
		t.Errorf("a live lease was logged as taken over: %v", l)
	}
	wantLogs(t, w.logs.String()[from:], "region=global: active: in use by the lease: a lease is held by spawn-ttl-reaper")

	// Past it: taken over, said once, and the plan resumes.
	w.clock.add(lifecycle.DefaultStaleAfter)
	from = w.logs.Len()
	sum = w.run()
	if sum.AccountIdleStaleTakeovers != 1 || sum.CalqueIdleStaleTakeovers != 0 || sum.AccountIdleClaimed != 1 || sum.AccountIdleFinished != 1 {
		t.Errorf("past the stale bound: %+v; want one takeover, the scope claimed and finished", sum)
	}
	if want := []string{reapSG, reapProfile, reapRole, reapPolicy}; !slices.Equal(*order, want) {
		t.Errorf("deleted %v, want the rest of the plan after the takeover: %v", *order, want)
	}
	got := w.takeoverLines(from)
	want := "account-idle: account=" + idleAcct + " region=global: stale lease taken over by this run's observation: held by spawn-ttl-reaper, " +
		`at step "delete AWS::IAM::InstanceProfile ` + reapProfile + `", last heartbeat ` + died.UTC().Format(time.RFC3339) +
		" (30m0s before this run): a reaper run ended without releasing or finishing it, most likely an invocation that timed out mid-teardown"
	if len(got) != 1 || got[0] != want {
		t.Errorf("takeover lines %q,\nwant exactly\n %q", got, want)
	}
	// Logged before the claim it made way for.
	if logs := w.logs.String()[from:]; strings.Index(logs, "stale lease taken over") > strings.Index(logs, "account-idle DELETED") {
		t.Errorf("the takeover was logged after the resumed plan:\n%s", logs)
	}

	w.clock.add(time.Hour)
	from = w.logs.Len()
	if sum := w.run(); sum.AccountIdleStaleTakeovers != 0 || len(w.takeoverLines(from)) != 0 {
		t.Errorf("the run after: %+v, %v; want nothing left to take over", sum, w.takeoverLines(from))
	}
}

// A scope active again when its stale lease is found: the active
// observation removes the lease, which is a takeover all the same (the dead
// run's teardown ends there), and nothing is claimed.
func TestAccountIdleStaleSpawnLeaseOnAnActiveScopeIsSaidSo(t *testing.T) {
	w, order := reapWorld(t, accountIdleReport)
	w.markActive(reapScopes...)
	w.run()
	w.clock.add(leasejudge.MarkBound + 25*time.Hour)
	w.runDiesAt(w.deleter, reapProfile)
	w.clock.add(lifecycle.DefaultStaleAfter + time.Minute)
	w.ec2.managed = 1 // a spawn instance running: the account is in use
	from := w.logs.Len()
	sum := w.run()
	if sum.AccountIdleStaleTakeovers != 1 || sum.AccountIdleClaimed != 0 || len(*order) != 1 {
		t.Errorf("%+v, deleted %v; want the stale lease taken over by the observation, nothing claimed or deleted", sum, *order)
	}
	if l := w.takeoverLines(from); len(l) != 1 || !strings.Contains(l[0], "region=global: stale lease taken over by this run's observation: held by spawn-ttl-reaper") {
		t.Errorf("takeover lines %q, want global's, by the observation", l)
	}
	if it := w.item(lifecycle.ScopeGlobal); it.State != lifecycle.StateActive || it.Lease != nil {
		t.Errorf("global: %+v, want ACTIVE with no lease", it)
	}
}

// A live lease is not a stale one, even when this run's write ends it: an
// active observation removes any lease (activity beats a teardown, whose
// next Step then fails), and that is no takeover of a dead run's lease.
func TestAccountIdleLiveLeaseEndedByActivityIsNoTakeover(t *testing.T) {
	w, _ := reapWorld(t, accountIdleReport)
	w.markActive(reapScopes...)
	w.run()
	w.clock.add(leasejudge.MarkBound + 25*time.Hour)
	w.runDiesAt(w.deleter, reapProfile)
	w.clock.add(10 * time.Minute)
	w.ec2.managed = 1
	from := w.logs.Len()
	sum := w.run()
	if it := w.item(lifecycle.ScopeGlobal); it.State != lifecycle.StateActive || it.Lease != nil {
		t.Fatalf("global: %+v, want the live lease removed by the active observation", it)
	}
	if sum.AccountIdleStaleTakeovers != 0 || len(w.takeoverLines(from)) != 0 {
		t.Errorf("%+v, %v; a live lease was logged as a stale one taken over", sum, w.takeoverLines(from))
	}
}

// The takeover where libs documents it (lifecycle ClaimIfUnchanged: "a
// TEARDOWN one whose lease has gone stale, which it takes over"): an
// observation that records nothing leaves the stale lease for the claim,
// which takes it over and is said to. The same lease is counted once, by
// the write that ended it, not by every run that saw it.
func TestAccountIdleStaleLeaseTakenOverByTheClaimIsSaidSo(t *testing.T) {
	w, order := reapWorld(t, accountIdleReport)
	w.markActive(reapScopes...)
	w.run()
	w.clock.add(leasejudge.MarkBound + 25*time.Hour)
	w.runDiesAt(w.deleter, reapProfile)
	w.skipWrite = func(key string) bool { return key == spawnGlobalKey }

	// Its idleness runs from the lease's last heartbeat plus the stale
	// bound (lifecycle IdleSince): waiting, and the lease still on it.
	w.clock.add(lifecycle.DefaultStaleAfter + time.Minute)
	from := w.logs.Len()
	if sum := w.run(); sum.AccountIdleStaleTakeovers != 0 || sum.AccountIdleWaiting != 1 {
		t.Fatalf("%+v, %v; want global waiting under the lease no write ended", sum, w.takeoverLines(from))
	}
	if it := w.item(lifecycle.ScopeGlobal); it.Lease == nil {
		t.Fatalf("global: %+v, want the stale lease still on it", it)
	}

	w.clock.add(graceIdle)
	from = w.logs.Len()
	sum := w.run()
	if sum.AccountIdleStaleTakeovers != 1 || sum.AccountIdleClaimed != 1 {
		t.Errorf("a grace later: %+v; want the claim to take the stale lease over, counted once", sum)
	}
	if want := []string{reapSG, reapProfile, reapRole, reapPolicy}; !slices.Equal(*order, want) {
		t.Errorf("deleted %v, want %v", *order, want)
	}
	if l := w.takeoverLines(from); len(l) != 1 || !strings.Contains(l[0], "region=global: stale lease taken over by this run's claim: held by spawn-ttl-reaper") {
		t.Errorf("takeover lines %q, want one, by the claim", l)
	}
}

// calque's own turn dies mid-reap holding calque's lease. Past the stale
// bound, the next run ends that lease (an observation when calque reads
// idle, an activation when it reads active), logs it as calque's, and
// counts it in calque's counter.
func TestAccountIdleStaleCalqueLeaseIsTakenOverAndSaidSo(t *testing.T) {
	for name, c := range map[string]struct {
		active bool
		by     string
	}{
		"idle":   {by: "observation"},
		"active": {active: true, by: "activation"},
	} {
		t.Run(name, func(t *testing.T) {
			w, order := reapWorld(t, accountIdleReap)
			w.calque = calquePlan(w)
			w.calqueMark()
			w.clock.add(leasejudge.MarkBound + time.Minute)
			w.run()
			w.clock.add(graceIdle)
			w.runDiesAt(w.calqueDeleter, calqueProfile)
			if it, ok := w.calqueItem(); !ok || it.State != lifecycle.StateTeardown || it.Lease == nil {
				t.Fatalf("calque's item after the run died: %+v (exists %v), want TEARDOWN under its lease", it, ok)
			}
			if c.active {
				w.calque = calquePlan(w)
				w.calque.Report.Resources[0] = calqueRes(calqueQueue, calquefootprint.TypeQueue, "us-east-1", "calque-pool-x", footprint.ClassActive, nil)
			}
			w.clock.add(lifecycle.DefaultStaleAfter + time.Minute)
			from := w.logs.Len()
			sum := w.run()
			if sum.CalqueIdleStaleTakeovers != 1 || sum.AccountIdleStaleTakeovers != 0 {
				t.Errorf("%+v; want one takeover, calque's", sum)
			}
			l := w.takeoverLines(from)
			if len(l) != 1 || !strings.HasPrefix(l[0], "account-idle: account="+idleAcct+" tool=calque: stale lease taken over by this run's "+c.by+
				": held by spawn-ttl-reaper, at step \"delete "+calquefootprint.TypeInstanceProfile+" "+calqueProfile+"\"") {
				t.Errorf("takeover lines %q, want calque's, by the %s", l, c.by)
			}
			if c.active {
				if it, _ := w.calqueItem(); it.State != lifecycle.StateActive || it.Lease != nil {
					t.Errorf("calque's item %+v, want ACTIVE with no lease", it)
				}
				if len(*order) != 1 {
					t.Errorf("deleted %v while calque reads active", *order)
				}
			} else if sum.CalqueIdleClaimed != 1 || !slices.Contains(*order, calqueRole) {
				t.Errorf("%+v, deleted %v; want calque's turn claimed again and the plan resumed", sum, *order)
			}
		})
	}
}

// calque's claim takes a stale lease over the same way, when no observation
// ended it first.
func TestAccountIdleStaleCalqueLeaseTakenOverByTheClaimIsSaidSo(t *testing.T) {
	w, order := reapWorld(t, accountIdleReap)
	w.calque = calquePlan(w)
	w.calqueMark()
	w.clock.add(leasejudge.MarkBound + time.Minute)
	w.run()
	w.clock.add(graceIdle)
	w.runDiesAt(w.calqueDeleter, calqueProfile)
	w.skipWrite = func(key string) bool { return key == calqueGlobalKey }
	w.clock.add(lifecycle.DefaultStaleAfter + time.Minute)
	from := w.logs.Len()
	if sum := w.run(); sum.CalqueIdleStaleTakeovers != 0 || sum.CalqueIdleWaiting != 1 {
		t.Fatalf("%+v, %v; want calque waiting under the lease no write ended", sum, w.takeoverLines(from))
	}
	w.clock.add(graceIdle)
	from = w.logs.Len()
	sum := w.run()
	if sum.CalqueIdleStaleTakeovers != 1 || sum.CalqueIdleClaimed != 1 || !slices.Contains(*order, calqueRole) {
		t.Errorf("a grace later: %+v, deleted %v; want calque's claim to take the stale lease over, and the plan resumed", sum, *order)
	}
	if l := w.takeoverLines(from); len(l) != 1 || !strings.HasPrefix(l[0], "account-idle: account="+idleAcct+" tool=calque: stale lease taken over by this run's claim: held by spawn-ttl-reaper") {
		t.Errorf("takeover lines %q, want one, calque's, by the claim", l)
	}
}

// What a run with no stale lease logs is what it logged before: no line,
// no count (the report golden pins the rest, byte for byte).
func TestAccountIdleNoStaleLeaseNoTakeover(t *testing.T) {
	w, _ := reapWorld(t, accountIdleReap)
	w.calque = calquePlan(w)
	sum := w.due(reapScopes...)
	if sum.AccountIdleStaleTakeovers != 0 || sum.CalqueIdleStaleTakeovers != 0 || len(w.takeoverLines(0)) != 0 {
		t.Errorf("%+v, %v; want no takeover", sum, w.takeoverLines(0))
	}
	if sum.AccountIdleClaimed == 0 || sum.CalqueIdleClaimed == 0 {
		t.Errorf("%+v: the scenario no longer claims both tools' leases, so it shows nothing", sum)
	}
}
