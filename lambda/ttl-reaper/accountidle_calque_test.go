package main

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	ddbtypes "github.com/aws/aws-sdk-go-v2/service/dynamodb/types"
	"github.com/spore-host/calque/pkg/calquefootprint"
	"github.com/spore-host/libs/footprint"
	"github.com/spore-host/libs/lifecycle"

	fs "github.com/spore-host/spawn/pkg/footprintspawn"
	"github.com/spore-host/spawn/pkg/instancerole"
	"github.com/spore-host/spawn/pkg/leasejudge"
)

// calque#254: each run judges calque's scope on its own lease item,
// tool#calque#global, whether or not spawn's global scope is due or marked
// at all. Before, calque's item was observed idle only on spawn's global
// turn, so its grace started there: a calque-only account was never reaped,
// and with spawn present calque waited about two of spawn's turns.

const graceIdle = 24 * time.Hour

var (
	calqueGlobalKey = lifecycle.ItemKey(calquefootprint.Tool, lifecycle.ScopeGlobal)
	spawnGlobalKey  = lifecycle.ItemKey(fs.Tool, lifecycle.ScopeGlobal)
	calquePlanARNs  = []string{calqueQueue, calqueProfile, calqueRole}
)

// calqueMark is a calque creator marking calque's item (calque#253: global
// only, a MarkActive pulse).
func (w *idleWorld) calqueMark() {
	w.t.Helper()
	if err := w.creator("calque-cli").MarkActive(context.Background(), calquefootprint.Tool, lifecycle.ScopeGlobal); err != nil {
		w.t.Fatal(err)
	}
}

// calqueItem is calque's item as it stands, and whether it exists.
func (w *idleWorld) calqueItem() (lifecycle.Item, bool) {
	w.t.Helper()
	it, ok, err := w.lease.Get(context.Background(), calquefootprint.Tool, lifecycle.ScopeGlobal)
	if err != nil {
		w.t.Fatal(err)
	}
	return it, ok
}

// footprintReads counts every read of spawn's footprint: what spawn's plans,
// and only spawn's, are made from.
func (w *idleWorld) footprintReads() *int {
	n := 0
	inner := w.acct.footprintFor
	w.acct.footprintFor = func(ctx context.Context, regions []string, refs instancerole.References, now time.Time) idleFootprint {
		n++
		return inner(ctx, regions, refs, now)
	}
	return &n
}

// noSpawnPlan fails if anything of spawn's was read for a plan, re-checked
// or deleted.
func (w *idleWorld) noSpawnPlan(reads *int) {
	w.t.Helper()
	if *reads != 0 || len(w.deleter.describedARNs) != 0 || len(w.deleter.deleted) != 0 {
		w.t.Errorf("spawn's footprint was read %d time(s), and its deleter re-read %v and deleted %v: spawn was planned on calque's behalf",
			*reads, w.deleter.describedARNs, w.deleter.deleted)
	}
	for _, l := range strings.Split(w.logs.String(), "\n") {
		if strings.Contains(l, "account-idle REPORT account=") || strings.Contains(l, "account-idle REAP account=") ||
			strings.Contains(l, "account-idle DELETED account=") {
			w.t.Errorf("spawn's plan was logged: %s", l)
		}
	}
}

// A calque-only account (spawn's global scope absent, or present but never
// marked) is reaped a grace after the first run that saw calque idle, on
// calque's own item: spawn's global scope is never due there. Nothing of
// spawn's, its IAM included, is planned, and a finish that leaves the table
// empty closes it.
func TestAccountIdleCalqueOnlyAccountIsReapedAGraceAfterItsFirstIdleRun(t *testing.T) {
	for name, spawnItem := range map[string]bool{"spawn's global absent": false, "spawn's global never marked": true} {
		t.Run(name, func(t *testing.T) {
			w, order := reapWorld(t, accountIdleReap)
			w.calque = calquePlan(w)
			reads := w.footprintReads()
			if spawnItem {
				// An item no spawn creator marked (epoch 0): unmarked.
				w.observeIdle(lifecycle.ScopeGlobal)
			}
			w.calqueMark()
			w.clock.add(leasejudge.MarkBound + time.Minute)
			first := w.clock.Now()
			sum := w.run() // the first run since the creator's pulse
			it, _ := w.calqueItem()
			if sum.CalqueIdleWaiting != 1 || it.State != lifecycle.StateIdle || !it.IdleSince.Equal(first) {
				t.Fatalf("the first idle run: %+v, calque's item %+v; want it recorded IDLE since %s\n%s", sum, it, first, w.logs.String())
			}
			w.clock.add(graceIdle - time.Minute)
			if sum = w.run(); len(*order) != 0 || sum.CalqueIdleClaimed != 0 || sum.CalqueIdleWaiting != 1 {
				t.Fatalf("a minute inside the grace: deleted %v; %+v", *order, sum)
			}
			w.clock.add(time.Minute)
			sum = w.run()
			if !slices.Equal(*order, calquePlanARNs) {
				t.Fatalf("a grace after the first idle run: deleted %v, want calque's %v\n%s", *order, calquePlanARNs, w.logs.String())
			}
			if sum.CalqueIdleClaimed != 1 || sum.CalqueIdleReaped != 1 || sum.CalqueIdleDeleted != 3 || sum.CalqueIdleFinished != 1 ||
				sum.AccountIdleClaimed != 0 || sum.Errors != 0 {
				t.Errorf("summary %+v", sum)
			}
			if _, ok := w.calqueItem(); ok {
				t.Error("calque's item is left after its reap finished")
			}
			closed := len(w.table.Deletions()) == 1
			if closed == spawnItem {
				t.Errorf("table deletions %v: want the table closed only when no tool's item is left in it", w.table.Deletions())
			}
			w.noSpawnPlan(reads)
			wantLogs(t, w.logs.String(), "account-idle REAP tool=calque account="+idleAcct+" deleted=3 gone=0 kept=0 refused=0 skipped=0 failed=0 left_for_now=0 lease=finish")
		})
	}
}

// With spawn present, calque's grace counts from the first run that saw
// calque idle, not from spawn's global turn. calque goes quiet after
// spawn: spawn's global turn comes first and finds calque inside its grace,
// so it neither reports nor reaps calque; calque is reaped on the next run
// past its own grace, while spawn's global scope, released by its report,
// waits. (Before calque#254 calque's grace started on that global turn, as
// in the dev account on 2026-12-23: idle for 0s of the 24h grace.)
func TestAccountIdleCalqueGraceCountsFromItsFirstIdleRunNotSpawnsTurn(t *testing.T) {
	w, order := reapWorld(t, accountIdleReap)
	w.setMode(accountIdleReport)
	w.calque = calquePlan(w)
	reads := w.footprintReads()
	w.markActive(reapScopes...)
	w.run() // spawn idle from its marks' hour on
	w.clock.add(2 * time.Hour)
	w.calqueMark() // calque's last activity
	w.clock.add(leasejudge.MarkBound + time.Minute)
	first := w.clock.Now()
	w.run()
	if it, _ := w.calqueItem(); it.State != lifecycle.StateIdle || !it.IdleSince.Equal(first) {
		t.Fatalf("calque's item %+v, want IDLE since the first run that saw it idle, %s", it, first)
	}

	// spawn's global turn: due a grace after spawn went idle.
	w.clock.add(graceIdle - leasejudge.MarkBound - time.Minute)
	from := w.logs.Len()
	sum := w.run()
	if sum.AccountIdleReported != 2 || sum.CalqueIdleClaimed != 0 || sum.CalqueIdleWaiting != 1 || len(*order) != 0 {
		t.Fatalf("spawn's global turn: %+v, deleted %v; want spawn reported, calque waiting\n%s", sum, *order, w.logs.String()[from:])
	}
	got := w.logs.String()[from:]
	wantLogs(t, got, "tool=calque: its lease has been idle for 22h59m0s of the 24h0m0s grace; not reaped")
	if strings.Contains(got, "REPORT tool=calque") {
		t.Errorf("spawn's global turn reported calque, whose own turn reports it:\n%s", got)
	}
	if it, _ := w.calqueItem(); !it.IdleSince.Equal(first) {
		t.Errorf("spawn's global turn moved calque's idleSince to %s, want %s", it.IdleSince, first)
	}

	// A grace after calque's first idle run.
	w.clock.add(leasejudge.MarkBound + time.Minute)
	*reads, w.deleter.describedARNs = 0, nil
	sum = w.run()
	if !slices.Equal(*order, calquePlanARNs) || sum.CalqueIdleReaped != 1 || sum.AccountIdleClaimed != 0 {
		t.Fatalf("a grace after calque's first idle run: deleted %v, %+v; want calque reaped, spawn waiting\n%s", *order, sum, w.logs.String())
	}
	if *reads != 0 || len(w.deleter.describedARNs) != 0 {
		t.Errorf("calque's turn read spawn's footprint %d time(s) (spawn's deleter re-read %v)", *reads, w.deleter.describedARNs)
	}
	if len(w.table.Deletions()) != 0 {
		t.Error("calque's finish closed the table spawn's items are in")
	}
}

// REAPER_CALQUE_IDLE=report, and a reap under REAPER_DRY_RUN: calque's turn
// claims, re-checks, logs calque's rows and releases its lease, deleting
// nothing. The release restarts calque's grace, so it is reported once per
// grace, and the report does not leave the item due: a reap switched on
// right after it waits a grace from the release.
func TestAccountIdleCalqueReportReleasesItsLeaseAndDoesNotAdvanceToAReap(t *testing.T) {
	for name, dryRun := range map[string]bool{"report": false, "reap under a dry run": true} {
		t.Run(name, func(t *testing.T) {
			w, order := reapWorld(t, accountIdleReport)
			if dryRun {
				w.r.calqueIdle, w.r.dryRun = accountIdleReap, true
			}
			w.calque = calquePlan(w)
			reads := w.footprintReads()
			w.calqueMark()
			w.clock.add(leasejudge.MarkBound + time.Minute)
			w.run()
			w.clock.add(graceIdle)
			sum := w.run()
			if sum.CalqueIdleClaimed != 1 || sum.CalqueIdleReported != 1 || sum.CalqueIdleWouldDelete != 3 || sum.CalqueIdleReaped != 0 {
				t.Fatalf("due: %+v\n%s", sum, w.logs.String())
			}
			if len(*order) != 0 || len(w.calqueDeleter.describedARNs) != 0 {
				t.Fatalf("report mode deleted %v, re-read %v", *order, w.calqueDeleter.describedARNs)
			}
			it, ok := w.calqueItem()
			if !ok || it.State != lifecycle.StateActive || it.Lease != nil || !it.IdleSince.IsZero() || !it.LastActivityAt.Equal(w.clock.Now()) {
				t.Fatalf("calque's item %+v (exists %v), want released: ACTIVE, no lease, its last activity now", it, ok)
			}
			wantLogs(t, w.logs.String(), "account-idle REPORT tool=calque account="+idleAcct+" region=us-east-1 deletable=true class=litter type=AWS::SQS::Queue name=calque-pool-x",
				"account-idle REPORT tool=calque account="+idleAcct+" would_delete=3 kept=0")
			if strings.Contains(w.logs.String(), "REAP tool=calque") {
				t.Errorf("report mode logged a reap:\n%s", w.logs.String())
			}

			// Reap switched on (and confirmed) right after the report.
			w.r.calqueIdle, w.r.dryRun = accountIdleReap, false
			w.clock.add(10 * time.Minute)
			if sum = w.run(); sum.CalqueIdleClaimed != 0 || sum.CalqueIdleWaiting != 1 || len(*order) != 0 {
				t.Fatalf("10 min after the report, under reap: %+v, deleted %v; want calque waiting out a new grace", sum, *order)
			}
			w.clock.add(graceIdle)
			if sum = w.run(); !slices.Equal(*order, calquePlanARNs) || sum.CalqueIdleReaped != 1 {
				t.Fatalf("a grace after the report, under reap: %+v, deleted %v", sum, *order)
			}
			w.noSpawnPlan(reads)
		})
	}
}

// Activity calque's footprint shows is recorded on its item (an active
// Observe), so it restarts calque's grace even when no creator marked: a
// calque run whose user cannot write the lifecycle table. calque is reaped
// a grace after the activity ended, not a grace after its first idle run.
func TestAccountIdleCalqueFootprintActivityRestartsItsGrace(t *testing.T) {
	w, order := reapWorld(t, accountIdleReap)
	w.calque = calquePlan(w)
	w.calqueMark()
	w.clock.add(leasejudge.MarkBound + time.Minute)
	w.run() // the first idle run
	w.clock.add(graceIdle - 30*time.Minute)
	busy := calquePlan(w)
	busy.Report.Resources[0] = calqueRes(calqueQueue, calquefootprint.TypeQueue, "us-east-1", "calque-pool-x", footprint.ClassActive, nil)
	w.calque = busy
	sum := w.run()
	if it, _ := w.calqueItem(); sum.CalqueIdleActive != 1 || it.State != lifecycle.StateActive || !it.IdleSince.IsZero() {
		t.Fatalf("calque active: %+v, item %+v; want it recorded ACTIVE", sum, it)
	}
	wantLogs(t, w.logs.String(), "tool=calque: active: AWS::SQS::Queue calque-pool-x is active")
	w.calque = calquePlan(w)
	w.clock.add(30 * time.Minute) // a grace after the first idle run
	if sum = w.run(); len(*order) != 0 || sum.CalqueIdleClaimed != 0 {
		t.Fatalf("30 min after the activity: deleted %v; %+v", *order, sum)
	}
	w.clock.add(graceIdle)
	if w.run(); !slices.Equal(*order, calquePlanARNs) {
		t.Fatalf("a grace after the activity: deleted %v", *order)
	}
}

// An item of calque's that cannot be read, or observed, counts as active:
// nothing of calque's is claimed or deleted, and it holds spawn's global
// scope (the cross-tool hold): counted active, not claimed. The region's
// plan, which calque's item does not hold, is reaped.
func TestAccountIdleAnUnreadableCalqueItemCountsAsActive(t *testing.T) {
	for name, tc := range map[string]struct {
		fail    func(w *idleWorld)
		wantLog string
	}{
		"its read fails": {func(w *idleWorld) { w.unreadableKeys[calqueGlobalKey] = true },
			"region=global: active: calque: its lease could not be read ("},
		"its observation fails": {func(w *idleWorld) {
			// The sweep's first read of calque's item succeeds; Observe's
			// own read of it, the next, fails.
			reads := 0
			w.table.Err = func(_ string, in any) error {
				if g, ok := in.(*dynamodb.GetItemInput); ok {
					if k, _ := g.Key["pk"].(*ddbtypes.AttributeValueMemberS); k != nil && k.Value == calqueGlobalKey {
						if reads++; reads == 2 {
							return errors.New("ThrottlingException: rate exceeded")
						}
					}
				}
				return nil
			}
		}, "region=global: active: calque: its lease could not be observed ("},
	} {
		t.Run(name, func(t *testing.T) {
			w, order := reapWorld(t, accountIdleReap)
			w.calque = calquePlan(w)
			w.markActive(reapScopes...)
			w.calqueMark()
			w.clock.add(leasejudge.MarkBound + time.Minute)
			w.run() // the first idle run of all three
			w.clock.add(graceIdle)
			tc.fail(w) // when calque, too, is due
			sum := w.run()
			if sum.CalqueIdleLeaseUnavailable != 1 || sum.CalqueIdleClaimed != 0 || len(w.calqueDeleter.deleted) != 0 {
				t.Errorf("calque: %+v, deleted %v; want unavailable, nothing claimed or deleted", sum, w.calqueDeleter.deleted)
			}
			if want := []string{reapSG}; !slices.Equal(*order, want) || sum.AccountIdleClaimed != 1 {
				t.Errorf("deleted %v (claimed %d), want the region's plan only, %v\n%s", *order, sum.AccountIdleClaimed, want, w.logs.String())
			}
			wantLogs(t, w.logs.String(), tc.wantLog, "tool=calque: lease unavailable")
		})
	}
}

// calque's turn and spawn's global turn due in the same run: calque's runs
// first and once, its lease ended before spawn's global lease is claimed (the
// reaper never holds both), and spawn's footprint is read after calque's
// deletes. spawn's global turn neither reaps nor reports calque again, and
// its lease is released, not finished, as calque deleted in this run.
func TestAccountIdleCalqueTurnRunsBeforeSpawnsAndOnce(t *testing.T) {
	w, order := reapWorld(t, accountIdleReap)
	w.calque = calquePlan(w)
	w.markActive(reapScopes...)
	w.calqueMark()
	w.clock.add(leasejudge.MarkBound + time.Minute)
	w.run()
	w.clock.add(graceIdle)

	readAt := -1
	inner := w.acct.footprintFor
	w.acct.footprintFor = func(ctx context.Context, regions []string, refs instancerole.References, now time.Time) idleFootprint {
		if readAt < 0 {
			readAt = len(*order)
		}
		return inner(ctx, regions, refs, now)
	}
	bothHeld, spawnClaimed := false, false
	w.beforeClaim = func(key string) {
		if key != spawnGlobalKey {
			return
		}
		spawnClaimed = true
		if it, ok, err := w.lease.Get(context.Background(), calquefootprint.Tool, lifecycle.ScopeGlobal); err != nil || (ok && it.Lease != nil) {
			bothHeld = true
		}
	}
	sum := w.run()

	want := append(append([]string{}, calquePlanARNs...), reapSG, reapProfile, reapRole, reapPolicy)
	if !slices.Equal(*order, want) {
		t.Fatalf("deleted\n %v\nwant\n %v\n%s", *order, want, w.logs.String())
	}
	if !spawnClaimed || bothHeld {
		t.Errorf("spawn's global claimed %v, with calque's lease still held %v", spawnClaimed, bothHeld)
	}
	if readAt != len(calquePlanARNs) {
		t.Errorf("spawn's footprint was read after %d delete(s), want after calque's %d", readAt, len(calquePlanARNs))
	}
	if !slices.Equal(w.calqueDeleter.describedARNs, calquePlanARNs) || sum.CalqueIdleClaimed != 1 || sum.CalqueIdleReaped != 1 {
		t.Errorf("calque's plan re-read %v; %+v: want it run once", w.calqueDeleter.describedARNs, sum)
	}
	if sum.AccountIdleFinished != 1 || sum.CalqueIdleFinished != 1 {
		t.Errorf("summary %+v; want calque's and the region's leases finished", sum)
	}
	if it := w.item(lifecycle.ScopeGlobal); it.State != lifecycle.StateActive || it.Lease != nil {
		t.Errorf("spawn's global: %+v, want released", it)
	}
	logs := w.logs.String()
	wantLogs(t, logs, "region=global: spawn's plan is done, but the lease is released, not finished: calque deleted 3 resource(s) earlier in this run")
	if strings.Contains(logs, "REPORT tool=calque") || strings.Count(logs, "account-idle REAP tool=calque account="+idleAcct+" deleted=") != 1 {
		t.Errorf("calque was reported, or reaped more than once:\n%s", logs)
	}
	if len(w.table.Deletions()) != 0 {
		t.Error("calque's finish closed the table spawn's items are in")
	}
}

// A calque creator that marks after calque's scope was judged (here, after
// calque's report released its lease), as spawn's global lease is claimed,
// is seen by the re-check: the cross-tool hold is read again there, and
// spawn's global lease released with nothing planned.
func TestAccountIdleCalqueMarkAfterItsJudgmentHoldsSpawnsGlobalAtTheReCheck(t *testing.T) {
	w, order := reapWorld(t, accountIdleReport)
	w.calque = calquePlan(w)
	w.markActive(reapScopes...)
	w.calqueMark()
	w.clock.add(leasejudge.MarkBound + time.Minute)
	w.run()
	w.clock.add(graceIdle)
	marked := false
	w.beforeClaim = func(key string) {
		if key == spawnGlobalKey && !marked {
			marked = true
			w.calqueMark()
		}
	}
	sum := w.run()
	if !marked {
		t.Fatal("spawn's global scope was never claimed: this test raced nothing")
	}
	if want := []string{reapSG}; !slices.Equal(*order, want) || sum.AccountIdleReleased != 1 || sum.CalqueIdleReported != 1 {
		t.Errorf("deleted %v, %+v; want the region's plan only and the global lease released\n%s", *order, sum, w.logs.String())
	}
	wantLogs(t, w.logs.String(), "region=global: active again after the claim (calque: its lease is in use: a creator marked it active at ")
}

// A calque footprint that cannot be read counts as active, as every read
// that fails does: calque's item is recorded ACTIVE (its grace restarts),
// nothing of calque's is claimed, and, as calque's activity is spawn's,
// nothing of spawn's either.
func TestAccountIdleCalqueFootprintThatCannotBeReadCountsAsActive(t *testing.T) {
	w, order := reapWorld(t, accountIdleReap)
	w.calque = calquePlan(w)
	w.markActive(reapScopes...)
	w.calqueMark()
	w.clock.add(leasejudge.MarkBound + time.Minute)
	w.run()
	w.clock.add(graceIdle)
	w.calqErr = errors.New("ThrottlingException: rate exceeded")
	sum := w.run()
	if len(*order) != 0 || sum.CalqueIdleClaimed != 0 || sum.AccountIdleClaimed != 0 || sum.CalqueIdleActive != 1 {
		t.Fatalf("deleted %v; %+v: want nothing claimed or deleted\n%s", *order, sum, w.logs.String())
	}
	if it, _ := w.calqueItem(); it.State != lifecycle.StateActive || !it.IdleSince.IsZero() {
		t.Errorf("calque's item %+v, want recorded ACTIVE", it)
	}
	wantLogs(t, w.logs.String(), "tool=calque: active: its footprint could not be read: ThrottlingException",
		"region=global: active: calque: its footprint could not be read")
}

// calque's own turn is fenced by its own lease: a creator that takes the
// lease over mid-reap (here, one whose heartbeat went stale) stops it at
// the next heartbeat, before the next delete. The lease, lost, is not given
// back, and the creator's mark stands.
func TestAccountIdleCalqueTurnIsFencedByItsLease(t *testing.T) {
	w, order := reapWorld(t, accountIdleReap)
	w.calque = calquePlan(w)
	w.calqueMark()
	w.clock.add(leasejudge.MarkBound + time.Minute)
	w.run()
	w.clock.add(graceIdle)
	epoch := func() int64 { it, _ := w.calqueItem(); return it.Epoch }()
	w.calqueDeleter.onDelete = func(arn string) {
		if arn == calqueProfile {
			w.clock.add(lifecycle.DefaultStaleAfter + time.Minute)
			w.calqueMark()
		}
	}
	sum := w.run()
	if want := []string{calqueQueue, calqueProfile}; !slices.Equal(*order, want) {
		t.Errorf("deleted %v, want %v: the role is deleted only under the lease", *order, want)
	}
	if sum.CalqueIdleClaimed != 1 || sum.CalqueIdleLeftForNow != 1 || sum.CalqueIdleFinished != 0 || sum.CalqueIdleFailed != 0 {
		t.Errorf("summary %+v", sum)
	}
	if it, ok := w.calqueItem(); !ok || it.State != lifecycle.StateActive || it.Lease != nil || it.Epoch != epoch+1 {
		t.Errorf("calque's item %+v (exists %v), want the creator's mark (epoch %d)", it, ok, epoch+1)
	}
	wantLogs(t, w.logs.String(), "account-idle REAP tool=calque account="+idleAcct+" region=global outcome=stopped type=AWS::IAM::Role",
		"lease=lost", "tool=calque: the lease was lost mid-reap")
}

// Activity calque's footprint shows once calque's own lease is claimed (a
// launch since the judgment) releases the lease with nothing reported or
// deleted, in either mode.
func TestAccountIdleCalqueActiveUnderItsOwnClaimReleases(t *testing.T) {
	for _, mode := range []string{accountIdleReport, accountIdleReap} {
		t.Run(mode, func(t *testing.T) {
			w, order := reapWorld(t, mode)
			w.calque = calquePlan(w)
			active := calquePlan(w)
			active.Report.Resources[0] = calqueRes(calqueQueue, calquefootprint.TypeQueue, "us-east-1", "calque-pool-x", footprint.ClassActive, nil)
			inner := w.acct.calqueFor
			w.acct.calqueFor = func(ctx context.Context, now time.Time) (*calquefootprint.Footprint, error) {
				if it, ok, _ := w.lease.Get(ctx, calquefootprint.Tool, lifecycle.ScopeGlobal); ok && it.Lease != nil {
					return active, nil
				}
				return inner(ctx, now)
			}
			w.calqueMark()
			w.clock.add(leasejudge.MarkBound + time.Minute)
			w.run()
			w.clock.add(graceIdle)
			sum := w.run()
			if sum.CalqueIdleClaimed != 1 || sum.CalqueIdleReported != 0 || sum.CalqueIdleReaped != 0 || len(*order) != 0 {
				t.Errorf("%+v, deleted %v; want claimed, then released with nothing reported or deleted", sum, *order)
			}
			if it, ok := w.calqueItem(); !ok || it.State != lifecycle.StateActive || it.Lease != nil {
				t.Errorf("calque's item %+v (exists %v), want released", it, ok)
			}
			logs := w.logs.String()
			wantLogs(t, logs, "tool=calque: active again after the claim (AWS::SQS::Queue calque-pool-x is active); released")
			if strings.Contains(logs, "REPORT tool=calque") {
				t.Errorf("calque was reported though active under the claim:\n%s", logs)
			}
		})
	}
}
