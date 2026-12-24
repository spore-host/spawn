package main

import (
	"context"
	"errors"
	"fmt"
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
// takes no lease. It logs calque's rows as the run read them, deletes
// nothing, and restarts calque's grace with an active observation, so it is
// reported once per grace, and the report does not leave the item due: a
// reap switched on right after it waits a grace from the report.
func TestAccountIdleCalqueReportTakesNoLeaseAndDoesNotAdvanceToAReap(t *testing.T) {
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
			claimed := false
			w.beforeClaim = func(key string) {
				if key == calqueGlobalKey {
					claimed = true
				}
			}
			sum := w.run()
			if claimed || sum.CalqueIdleClaimed != 0 || sum.CalqueIdleReported != 1 || sum.CalqueIdleWouldDelete != 3 || sum.CalqueIdleReaped != 0 || sum.Errors != 0 {
				t.Fatalf("due: calque's lease claimed %v; %+v\n%s", claimed, sum, w.logs.String())
			}
			if len(*order) != 0 || len(w.calqueDeleter.describedARNs) != 0 {
				t.Fatalf("report mode deleted %v, re-read %v", *order, w.calqueDeleter.describedARNs)
			}
			it, ok := w.calqueItem()
			if !ok || it.State != lifecycle.StateActive || it.Lease != nil || !it.IdleSince.IsZero() || !it.LastActivityAt.Equal(w.clock.Now()) {
				t.Fatalf("calque's item %+v (exists %v), want its grace restarted: ACTIVE, no lease, its last activity now", it, ok)
			}
			wantLogs(t, w.logs.String(), "account-idle REPORT tool=calque account="+idleAcct+" region=us-east-1 deletable=true class=litter type=AWS::SQS::Queue name=calque-pool-x",
				"account-idle REPORT tool=calque account="+idleAcct+" would_delete=3 kept=0",
				"tool=calque: reported; its grace starts over")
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

// An item of calque's that cannot be read, or observed, counts as calque
// active: nothing of calque's is claimed or deleted and, as calque's
// activity is spawn's, nothing of spawn's either, for every scope (the
// cross-tool hold holds the global one). An item that cannot be read is all
// that is read of calque: its footprint is not inventoried.
func TestAccountIdleAnUnreadableCalqueItemCountsAsActive(t *testing.T) {
	for name, tc := range map[string]struct {
		fail      func(w *idleWorld)
		reads     int
		wantLog   string
		wantScope string
	}{
		"its read fails": {func(w *idleWorld) { w.unreadableKeys[calqueGlobalKey] = true }, 0,
			"tool=calque: lease unavailable (", "calque: its lease could not be read ("},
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
		}, 1, "tool=calque: lease unavailable, observe failed (", "calque: its lease could not be observed ("},
	} {
		t.Run(name, func(t *testing.T) {
			w, order := reapWorld(t, accountIdleReap)
			w.calque = calquePlan(w)
			calqueReads := 0
			inner := w.acct.calqueFor
			w.acct.calqueFor = func(ctx context.Context, now time.Time) (*calquefootprint.Footprint, error) {
				calqueReads++
				return inner(ctx, now)
			}
			w.markActive(reapScopes...)
			w.calqueMark()
			w.clock.add(leasejudge.MarkBound + time.Minute)
			w.run() // the first idle run of all three
			w.clock.add(graceIdle)
			tc.fail(w) // when calque, too, is due
			calqueReads = 0
			sum := w.run()
			if sum.CalqueIdleLeaseUnavailable != 1 || sum.CalqueIdleClaimed != 0 || len(w.calqueDeleter.deleted) != 0 {
				t.Errorf("calque: %+v, deleted %v; want unavailable, nothing claimed or deleted", sum, w.calqueDeleter.deleted)
			}
			if len(*order) != 0 || sum.AccountIdleClaimed != 0 || sum.AccountIdleActive != 2 {
				t.Errorf("deleted %v (claimed %d, active %d), want nothing of spawn's claimed\n%s", *order, sum.AccountIdleClaimed, sum.AccountIdleActive, w.logs.String())
			}
			if calqueReads != tc.reads {
				t.Errorf("calque's footprint read %d time(s), want %d", calqueReads, tc.reads)
			}
			wantLogs(t, w.logs.String(), tc.wantLog, "region=global: active: "+tc.wantScope, "region=us-east-1: active: "+tc.wantScope)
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

// A calque footprint that cannot be read, or read whole, counts as active, as
// every read that fails does: nothing of calque's is claimed and, as calque's
// activity is spawn's, nothing of spawn's either. It restarts calque's grace
// on its item (calque#254 review): what it could not see may be activity, so
// the next run that reads calque whole and idle does not reap it, and the
// reap comes a grace after that run.
func TestAccountIdleCalqueFootprintThatCannotBeReadCountsAsActive(t *testing.T) {
	for name, tc := range map[string]struct {
		fail    func(w *idleWorld)
		wantLog string
	}{
		"its read fails": {func(w *idleWorld) { w.calqErr = errors.New("ThrottlingException: rate exceeded") },
			"tool=calque: active: its footprint could not be read: ThrottlingException"},
		"a listing fails": {func(w *idleWorld) {
			w.calque = &calquefootprint.Footprint{Report: calquePlan(w).Report, Incomplete: []string{"iam"}}
		}, "tool=calque: active: listings failed: iam"},
	} {
		t.Run(name, func(t *testing.T) {
			w, order := reapWorld(t, accountIdleReap)
			w.calque = calquePlan(w)
			w.markActive(reapScopes...)
			w.calqueMark()
			w.clock.add(leasejudge.MarkBound + time.Minute)
			first := w.clock.Now()
			w.run()
			w.clock.add(graceIdle)
			tc.fail(w)
			sum := w.run()
			if len(*order) != 0 || sum.CalqueIdleClaimed != 0 || sum.AccountIdleClaimed != 0 || sum.CalqueIdleActive != 1 {
				t.Fatalf("deleted %v; %+v: want nothing claimed or deleted\n%s", *order, sum, w.logs.String())
			}
			if it, _ := w.calqueItem(); it.State != lifecycle.StateActive || !it.IdleSince.IsZero() || !it.LastActivityAt.Equal(w.clock.Now()) || it.Lease != nil {
				t.Errorf("calque's item %+v (idle since %s), want its grace restarted: ACTIVE, its last activity now", it, first)
			}
			wantLogs(t, w.logs.String(), tc.wantLog, "; counted active, its grace starts over",
				"region=global: active: calque: ")

			// Read whole and idle again, ten minutes on: not due, its grace
			// restarted; due a grace after that reading.
			w.calqErr, w.calque = nil, calquePlan(w)
			w.clock.add(10 * time.Minute)
			if sum = w.run(); sum.CalqueIdleClaimed != 0 || sum.CalqueIdleWaiting != 1 || len(*order) != 0 {
				t.Fatalf("read whole again: %+v, deleted %v; want calque waiting out its grace", sum, *order)
			}
			w.clock.add(graceIdle)
			w.run()
			if len(*order) < len(calquePlanARNs) || !slices.Equal((*order)[:len(calquePlanARNs)], calquePlanARNs) {
				t.Errorf("a grace after the whole reading: deleted %v, want calque's plan first", *order)
			}
		})
	}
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
// launch since the judgment) releases the lease with nothing deleted. As
// calque's activity is spawn's, it makes spawn's scopes active in that run
// too: the verdict reads calque afresh after its turn, rather than the
// reading its turn was claimed on.
func TestAccountIdleCalqueActiveUnderItsOwnClaimReleases(t *testing.T) {
	w, order := reapWorld(t, accountIdleReap)
	w.calque = calquePlan(w)
	active := calquePlan(w)
	active.Report.Resources[0] = calqueRes(calqueQueue, calquefootprint.TypeQueue, "us-east-1", "calque-pool-x", footprint.ClassActive, nil)
	launched := false
	inner := w.acct.calqueFor
	w.acct.calqueFor = func(ctx context.Context, now time.Time) (*calquefootprint.Footprint, error) {
		if it, ok, _ := w.lease.Get(ctx, calquefootprint.Tool, lifecycle.ScopeGlobal); ok && it.Lease != nil {
			launched = true
		}
		if launched {
			return active, nil
		}
		return inner(ctx, now)
	}
	w.calqueMark()
	w.clock.add(leasejudge.MarkBound + time.Minute)
	w.run() // calque's first idle run
	// spawn, marked an hour later: idle, and inside its grace, when
	// calque's is up.
	w.clock.add(time.Hour)
	w.markActive(reapScopes...)
	w.clock.add(leasejudge.MarkBound + time.Minute)
	w.run()
	w.clock.add(graceIdle - time.Hour - leasejudge.MarkBound - time.Minute)
	sum := w.run()
	if sum.CalqueIdleClaimed != 1 || sum.CalqueIdleReported != 0 || sum.CalqueIdleReaped != 0 || len(*order) != 0 {
		t.Errorf("%+v, deleted %v; want claimed, then released with nothing reported or deleted", sum, *order)
	}
	if it, ok := w.calqueItem(); !ok || it.State != lifecycle.StateActive || it.Lease != nil {
		t.Errorf("calque's item %+v (exists %v), want released", it, ok)
	}
	if sum.AccountIdleActive != 2 || sum.AccountIdleWaiting != 0 {
		t.Errorf("spawn's scopes: %+v; want both active, for calque's activity", sum)
	}
	logs := w.logs.String()
	wantLogs(t, logs, "tool=calque: active again after the claim (AWS::SQS::Queue calque-pool-x is active); released",
		"region=us-east-1: active: calque: AWS::SQS::Queue calque-pool-x is active")
	if strings.Contains(logs, "REPORT tool=calque") {
		t.Errorf("calque was reported though active under the claim:\n%s", logs)
	}
}

// teardownClaims is a `calque teardown` claiming calque's item, as it does
// before deleting (grace 0: the caller has judged it).
func (w *idleWorld) teardownClaims() *lifecycle.Lease {
	w.t.Helper()
	l, err := w.creator("calque-teardown").Claim(context.Background(), calquefootprint.Tool, lifecycle.ScopeGlobal, 0)
	if err != nil {
		w.t.Fatalf("calque teardown's claim: %v", err)
	}
	return l
}

// teardownFinishes is a `calque teardown` claiming calque's item, finishing
// it and closing the us-east-1 table if no tool's item is left.
func (w *idleWorld) teardownFinishes() {
	w.t.Helper()
	l := w.teardownClaims()
	if err := l.Finish(context.Background()); err != nil {
		w.t.Fatalf("calque teardown's finish: %v", err)
	}
	if _, err := w.creator("calque-teardown").CloseTableIfEmpty(context.Background(), leaseControlRegion); err != nil {
		w.t.Fatalf("calque teardown's close: %v", err)
	}
}

// calqueIdleOnce is a world whose calque item was marked, then recorded IDLE
// by a run past the mark's bound; it returns that run's time, calque's
// idleSince.
func (w *idleWorld) calqueIdleOnce() time.Time {
	w.t.Helper()
	w.calqueMark()
	w.clock.add(leasejudge.MarkBound + time.Minute)
	first := w.clock.Now()
	w.run()
	return first
}

// A reading of calque that is not whole (its footprint unread or incomplete,
// its workers not listed), and one made whole that finds calque active,
// restarts calque's grace on its item, as read at the start of calque's turn
// (lifecycle ActivateIfUnchanged): a `calque teardown` that began while the
// reaper read keeps its lease, and calque counts active (calque#254 review).
func TestAccountIdleCalqueReadingNotWholeOrActiveRestartsItsGraceAsRead(t *testing.T) {
	for name, tc := range map[string]struct {
		read    func(w *idleWorld)
		counted string
	}{
		"its footprint unread": {func(w *idleWorld) { w.calqErr = errors.New("NoSuchEntity: the role cannot be found") }, "counted active, "},
		"its footprint incomplete": {func(w *idleWorld) {
			w.calque = &calquefootprint.Footprint{Report: calquePlan(w).Report, Incomplete: []string{"iam"}}
		}, "counted active, "},
		"its workers not listed": {func(w *idleWorld) { w.ec2.calqueWorkersErr = errors.New("RequestLimitExceeded") }, "counted active, "},
		"read whole, a queue active": {func(w *idleWorld) {
			w.calque.Report.Resources[0] = calqueRes(calqueQueue, calquefootprint.TypeQueue, "us-east-1", "calque-pool-x", footprint.ClassActive, nil)
		}, ""},
	} {
		for _, during := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/teardown begun during the read %v", name, during), func(t *testing.T) {
				w, order := reapWorld(t, accountIdleReap)
				w.calque = calquePlan(w)
				w.calqueIdleOnce()
				w.clock.add(2 * time.Hour)
				tc.read(w)
				inner, claimed := w.acct.calqueFor, false
				w.acct.calqueFor = func(ctx context.Context, now time.Time) (*calquefootprint.Footprint, error) {
					if during && !claimed {
						claimed = true
						w.teardownClaims()
					}
					return inner(ctx, now)
				}
				sum := w.run()
				if sum.CalqueIdleActive != 1 || sum.CalqueIdleClaimed != 0 || sum.CalqueIdleLeaseUnavailable != 0 || len(*order) != 0 {
					t.Fatalf("%+v, deleted %v; want calque counted active, nothing claimed\n%s", sum, *order, w.logs.String())
				}
				it, _ := w.calqueItem()
				if during {
					if it.State != lifecycle.StateTeardown || it.Lease == nil || it.Lease.Owner != "calque-teardown" {
						t.Errorf("calque's item %+v, want calque teardown's lease standing", it)
					}
					wantLogs(t, w.logs.String(), "; "+tc.counted+"its item changed since this run read it (", "), so it counts in use and nothing is written")
					return
				}
				if it.State != lifecycle.StateActive || !it.IdleSince.IsZero() || !it.LastActivityAt.Equal(w.clock.Now()) || it.Lease != nil || it.Epoch != 1 {
					t.Errorf("calque's item %+v, want its grace restarted: ACTIVE, its last activity now, no lease, the epoch as read", it)
				}
				wantLogs(t, w.logs.String(), "tool=calque: active: ", "; "+tc.counted+"its grace starts over")
			})
		}
	}
}

// A write that restarts calque's grace and fails (not a refusal: a
// throttle) counts calque's lease unavailable, and so calque active: nothing
// is claimed, and the item is as it was.
func TestAccountIdleCalqueGraceThatCannotBeRestartedCountsActive(t *testing.T) {
	w, order := reapWorld(t, accountIdleReap)
	w.calque = calquePlan(w)
	first := w.calqueIdleOnce()
	w.clock.add(graceIdle)
	w.calque = &calquefootprint.Footprint{Report: calquePlan(w).Report, Incomplete: []string{"sqs"}}
	w.table.Err = activeWriteFails
	sum := w.run()
	w.table.Err = nil
	if sum.CalqueIdleLeaseUnavailable != 1 || sum.CalqueIdleActive != 0 || sum.CalqueIdleClaimed != 0 || len(*order) != 0 {
		t.Fatalf("%+v, deleted %v; want calque's lease unavailable, nothing claimed\n%s", sum, *order, w.logs.String())
	}
	if it, _ := w.calqueItem(); it.State != lifecycle.StateIdle || !it.IdleSince.Equal(first) || it.Lease != nil {
		t.Errorf("calque's item %+v, want it as it was: IDLE since %s", it, first)
	}
	wantLogs(t, w.logs.String(), "tool=calque: active: listings failed: sqs; counted active, its grace was not restarted (")
}

// activeWriteFails fails every write that records calque's item ACTIVE (a
// transaction, with the table's sentinel).
func activeWriteFails(_ string, in any) error {
	if tx, ok := in.(*dynamodb.TransactWriteItemsInput); ok {
		for _, ti := range tx.TransactItems {
			if u := ti.Update; u != nil {
				k, _ := u.Key["pk"].(*ddbtypes.AttributeValueMemberS)
				if _, act := u.ExpressionAttributeValues[":active"]; act && k != nil && k.Value == calqueGlobalKey {
					return errors.New("ThrottlingException: rate exceeded")
				}
			}
		}
	}
	return nil
}

// The reviewer's probe (calque#254 review): 30 h of readings of calque that
// are not whole, one of them with a queue active, then whole and idle ones.
// Each reading not whole restarts calque's grace, so calque is not claimed
// until a full grace after the last of them. Before, the item kept the
// idleSince of calque's first idle run, and the first whole reading, ten
// minutes after activity the reaper had seen, claimed it at once.
func TestAccountIdleCalqueReadingsNotWholeHoldItsReapAGraceAfterTheLast(t *testing.T) {
	w, order := reapWorld(t, accountIdleReap)
	w.calque = calquePlan(w)
	w.calqueIdleOnce()
	var last time.Time
	for h := 1; h <= 30; h++ {
		w.clock.add(time.Hour)
		fp := calquePlan(w)
		if h == 20 {
			fp.Report.Resources[0] = calqueRes(calqueQueue, calquefootprint.TypeQueue, "us-east-1", "calque-pool-x", footprint.ClassActive, nil)
		}
		fp.Incomplete = []string{"iam"}
		w.calque, last = fp, w.clock.Now()
		if sum := w.run(); sum.CalqueIdleActive != 1 || sum.CalqueIdleClaimed != 0 || len(*order) != 0 {
			t.Fatalf("hour %d, not whole: %+v, deleted %v\n%s", h, sum, *order, w.logs.String())
		}
	}
	w.calque = calquePlan(w)
	for _, at := range []time.Duration{10 * time.Minute, graceIdle - time.Minute, graceIdle} {
		w.clock.add(last.Add(at).Sub(w.clock.Now()))
		if sum := w.run(); sum.CalqueIdleClaimed != 0 || sum.CalqueIdleWaiting != 1 || len(*order) != 0 {
			t.Fatalf("%s after the last reading not whole: %+v, deleted %v; want calque waiting\n%s", at, sum, *order, w.logs.String())
		}
	}
	// Due a grace after the first whole, idle reading, ten minutes after the
	// last that was not.
	w.clock.add(last.Add(10*time.Minute + graceIdle).Sub(w.clock.Now()))
	if sum := w.run(); sum.CalqueIdleClaimed != 1 || !slices.Equal(*order, calquePlanARNs) {
		t.Fatalf("a grace after the first whole reading: %+v, deleted %v; want calque reaped\n%s", sum, *order, w.logs.String())
	}
}

// In report mode a grace that cannot be restarted after the report (its
// write fails) is an error, and leaves nothing claimed: the next run reports
// again, and restarts it then.
func TestAccountIdleCalqueReportWhoseGraceCannotBeRestartedIsAnError(t *testing.T) {
	w, order := reapWorld(t, accountIdleReport)
	w.calque = calquePlan(w)
	first := w.calqueIdleOnce()
	w.clock.add(graceIdle)
	w.table.Err = activeWriteFails
	sum := w.run()
	if sum.CalqueIdleReported != 1 || sum.CalqueIdleClaimed != 0 || sum.Errors != 1 || len(*order) != 0 {
		t.Fatalf("%+v, deleted %v; want reported, one error, nothing claimed\n%s", sum, *order, w.logs.String())
	}
	if it, _ := w.calqueItem(); it.State != lifecycle.StateIdle || it.Lease != nil || !it.IdleSince.Equal(first) {
		t.Errorf("calque's item %+v, want it as it was: IDLE since %s, no lease", it, first)
	}
	wantLogs(t, w.logs.String(), "tool=calque: reported, but its grace was not restarted (")
	w.table.Err = nil
	w.clock.add(10 * time.Minute)
	if sum = w.run(); sum.CalqueIdleReported != 1 || sum.Errors != 0 {
		t.Fatalf("the next run: %+v; want calque reported again", sum)
	}
	if it, _ := w.calqueItem(); it.State != lifecycle.StateActive || !it.IdleSince.IsZero() {
		t.Errorf("calque's item %+v, want its grace restarted", it)
	}
}

// A `calque teardown` that claims calque's item between its report and the
// grace's restart keeps its lease: the restart reads the item again, and
// leaves one in use alone.
func TestAccountIdleCalqueReportLeavesALeaseTakenSinceItsJudgment(t *testing.T) {
	w, _ := reapWorld(t, accountIdleReport)
	w.calque = calquePlan(w)
	w.calqueIdleOnce()
	w.clock.add(graceIdle)
	reported := "account-idle REPORT tool=calque account=" + idleAcct + " would_delete="
	took := false
	w.beforeGet = func(key string) {
		if key != calqueGlobalKey || took || !strings.Contains(w.logs.String(), reported) {
			return
		}
		took = true
		w.teardownClaims()
	}
	sum := w.run()
	if !took || sum.CalqueIdleReported != 1 || sum.Errors != 0 {
		t.Fatalf("took %v; %+v\n%s", took, sum, w.logs.String())
	}
	if it, _ := w.calqueItem(); it.State != lifecycle.StateTeardown || it.Lease == nil || it.Lease.Owner != "calque-teardown" {
		t.Errorf("calque's item %+v, want calque teardown's lease standing", it)
	}
	wantLogs(t, w.logs.String(), "tool=calque: reported; in use since (a lease is held by calque-teardown")
}

// A `calque teardown` that finishes calque's item between this run's read
// of it and the idle observation (here, while the reaper reads calque's
// footprint): the observation made the item again, and the table if the
// teardown had closed it, and both are removed. Nothing is claimed.
func TestAccountIdleCalqueObservationThatRemadeAFinishedItemIsUndone(t *testing.T) {
	for name, tc := range map[string]struct {
		mode       string
		spawnItems bool
		wantLog    string
	}{
		"while its footprint is read, the table closed with it": {accountIdleReap, false,
			"tool=calque: its item was finished since this run read it: the item and the table it made again are removed; nothing claimed"},
		"while its footprint is read, the table kept": {accountIdleReap, true,
			"tool=calque: its item was finished since this run read it: the item it made again is removed; nothing claimed"},
	} {
		t.Run(name, func(t *testing.T) {
			w, order := reapWorld(t, tc.mode)
			w.calque = calquePlan(w)
			if tc.spawnItems {
				w.markActive(reapScopes...)
			}
			w.calqueIdleOnce()
			w.clock.add(2 * time.Hour)
			inner, done := w.acct.calqueFor, false
			w.acct.calqueFor = func(ctx context.Context, now time.Time) (*calquefootprint.Footprint, error) {
				if !done {
					done = true
					w.teardownFinishes()
				}
				return inner(ctx, now)
			}
			closesBefore := len(w.table.Deletions())
			sum := w.run()
			if _, ok := w.calqueItem(); ok {
				t.Errorf("calque's item, finished by its teardown, is back: %+v", sum)
			}
			if sum.CalqueIdleClaimed != 0 || sum.CalqueIdleActive != 0 || len(*order) != 0 {
				t.Errorf("%+v, deleted %v; want nothing claimed, calque not active", sum, *order)
			}
			wantCloses := 0
			if !tc.spawnItems {
				wantCloses = 2 // the teardown's, and the undo's
			}
			if got := len(w.table.Deletions()) - closesBefore; got != wantCloses {
				t.Errorf("table closed %d time(s) in the run, want %d", got, wantCloses)
			}
			wantLogs(t, w.logs.String(), tc.wantLog)
		})
	}
}

// With no way to delete calque's footprint (no deleter), calque's turn is not
// claimed in reap mode, and what calque leaves keeps spawn's global lease
// from being finished.
func TestAccountIdleCalqueWithNoDeleterIsNotClaimed(t *testing.T) {
	w, order := reapWorld(t, accountIdleReap)
	w.calque = calquePlan(w)
	w.acct.calqueReaperFor = nil
	w.markActive(reapScopes...)
	w.calqueIdleOnce()
	w.clock.add(graceIdle)
	sum := w.run()
	if sum.CalqueIdleClaimed != 0 || len(w.calqueDeleter.deleted) != 0 {
		t.Errorf("%+v, calque deleted %v; want calque not claimed", sum, w.calqueDeleter.deleted)
	}
	if it, _ := w.calqueItem(); it.State != lifecycle.StateIdle || it.Lease != nil {
		t.Errorf("calque's item %+v, want IDLE with no lease", it)
	}
	if want := []string{reapSG, reapProfile, reapRole, reapPolicy}; !slices.Equal(*order, want) {
		t.Errorf("deleted %v, want spawn's plan, %v", *order, want)
	}
	if it := w.item(lifecycle.ScopeGlobal); it.State != lifecycle.StateActive || it.Lease != nil {
		t.Errorf("spawn's global: %+v, want released, not finished", it)
	}
	wantLogs(t, w.logs.String(), "tool=calque: no way to delete calque's footprint here; not claimed",
		"the lease is released, not finished: calque: no way to delete calque's footprint here")
}

// A live instance under one of calque's instance profiles is calque's
// worker, whether or not calque's footprint lists it (one scaled up before
// calque#227 carries no calque:managed tag): it is calque's activity, and
// blocks calque's reap, at the judgment (recorded, so the grace restarts) or
// under the claim (released).
func TestAccountIdleCalqueWorkerUnderItsProfileBlocksItsReap(t *testing.T) {
	const worker = "us-east-1: 1 live instance(s) run under calque's instance profiles"
	for name, underClaim := range map[string]bool{"at the judgment": false, "launched under the claim": true} {
		t.Run(name, func(t *testing.T) {
			w, order := reapWorld(t, accountIdleReap)
			w.calque = calquePlan(w)
			w.calqueIdleOnce()
			w.clock.add(graceIdle)
			if underClaim {
				w.beforeClaim = func(key string) {
					if key == calqueGlobalKey {
						w.ec2.calqueWorkers = 1
					}
				}
			} else {
				w.ec2.calqueWorkers = 1
			}
			sum := w.run()
			if len(*order) != 0 || len(w.calqueDeleter.describedARNs) != 0 || sum.CalqueIdleReaped != 0 {
				t.Fatalf("deleted %v, re-read %v; %+v: want nothing of calque's touched\n%s", *order, w.calqueDeleter.describedARNs, sum, w.logs.String())
			}
			if !slices.Equal(w.ec2.profiles, []string{calqueProfile}) {
				t.Errorf("asked for instances under %v, want calque's profile %s", w.ec2.profiles, calqueProfile)
			}
			it, _ := w.calqueItem()
			if it.State != lifecycle.StateActive || !it.IdleSince.IsZero() || it.Lease != nil {
				t.Errorf("calque's item %+v, want ACTIVE (its grace restarted) and no lease", it)
			}
			if underClaim {
				if sum.CalqueIdleClaimed != 1 {
					t.Errorf("%+v, want calque claimed, then released", sum)
				}
				wantLogs(t, w.logs.String(), "tool=calque: active again after the claim ("+worker+"); released")
			} else {
				if sum.CalqueIdleClaimed != 0 || sum.CalqueIdleActive != 1 {
					t.Errorf("%+v, want calque active, not claimed", sum)
				}
				wantLogs(t, w.logs.String(), "tool=calque: active: "+worker)
			}
		})
	}
}

// calque's item, read again at the re-check after spawn's global claim (the
// cross-tool hold), counts as active when that read fails: spawn's global
// lease is released, and nothing of spawn's global plan is deleted.
func TestAccountIdleCalqueItemUnreadableAtSpawnsReCheckHoldsItsGlobal(t *testing.T) {
	w, order := reapWorld(t, accountIdleReap)
	w.calque = calquePlan(w)
	w.markActive(reapScopes...)
	w.run()
	w.clock.add(2 * time.Hour)
	w.calqueIdleOnce() // calque goes quiet after spawn: waiting when spawn is due
	w.clock.add(graceIdle - 2*time.Hour)
	w.beforeClaim = func(key string) {
		if key == spawnGlobalKey {
			w.unreadableKeys[calqueGlobalKey] = true
		}
	}
	sum := w.run()
	if want := []string{reapSG}; !slices.Equal(*order, want) || sum.AccountIdleReleased != 1 || sum.CalqueIdleWaiting != 1 {
		t.Errorf("deleted %v, %+v; want the region's plan only and spawn's global released\n%s", *order, sum, w.logs.String())
	}
	if it := w.item(lifecycle.ScopeGlobal); it.State != lifecycle.StateActive || it.Lease != nil {
		t.Errorf("spawn's global: %+v, want released", it)
	}
	wantLogs(t, w.logs.String(), "region=global: active again after the claim (calque: its lease could not be read (")
}

// reapPolicyV2 is a policy of spawn's global plan that nothing in reapPlan
// holds or depends on: planned after reapPolicy, it is refused, not
// skipped, when a delete before it is refused.
const reapPolicyV2 = "arn:aws:iam::" + idleAcct + ":policy/spore-host/spored-policy-v2"

// globalDeletesWorld is a reap world whose spawn scopes are due and whose
// calque item is idle inside its grace, so calque's turn does not run and
// spawn's global plan does: reapPlan's profile, role and policy, then
// reapPolicyV2. reads counts the reads of calque's item.
func globalDeletesWorld(t *testing.T) (*idleWorld, *[]string, *int) {
	t.Helper()
	w, order := reapWorld(t, accountIdleReap)
	w.calque = calquePlan(w)
	w.report.Resources = append(w.report.Resources,
		reapRes(reapPolicyV2, fs.TypeManagedPolicy, fs.RegionGlobal, "spored-policy-v2", spawnTags(), fs.Facts{}))
	w.markActive(reapScopes...)
	w.run()
	w.clock.add(2 * time.Hour)
	w.calqueIdleOnce() // calque goes quiet after spawn: waiting when spawn is due
	w.clock.add(graceIdle - 2*time.Hour)
	reads := 0
	w.beforeGet = func(key string) {
		if key == calqueGlobalKey {
			reads++
		}
	}
	return w, order, &reads
}

// Each of spawn's global deletes reads calque's item once, right before it
// (spawn#1785): one GetItem per delete.
func TestAccountIdleReapReadsCalquesItemOnceBeforeEachGlobalDelete(t *testing.T) {
	w, order, reads := globalDeletesWorld(t)
	at := map[string]int{}
	w.deleter.onDelete = func(arn string) { at[arn] = *reads }
	sum := w.run()
	if want := []string{reapSG, reapProfile, reapRole, reapPolicy, reapPolicyV2}; !slices.Equal(*order, want) || sum.AccountIdleDeleted != 5 {
		t.Fatalf("deleted %v, want %v; %+v\n%s", *order, want, sum, w.logs.String())
	}
	for i, arn := range (*order)[2:] {
		if prev := (*order)[i+1]; at[arn]-at[prev] != 1 {
			t.Errorf("calque's item was read %d time(s) between the deletes of %s and %s, want once", at[arn]-at[prev], prev, arn)
		}
	}
}

// A calque creator that marks calque's item between two of spawn's global
// deletes (`calque pool create` making a worker role, which attaches
// spawn's spored-baseline-policy), after the re-check after spawn's global
// claim, is seen right before the next delete (spawn#1785). The delete
// before the mark stands; the next one is refused as in use, what waits on
// it is skipped, and every later delete is refused too, without reading
// calque's item again. spawn's global lease is released, as any refusal
// releases it: ACTIVE, its grace starting over. calque's item is only read:
// the creator's mark stands, and the next run finds spawn's global active.
func TestAccountIdleCalqueMarkBetweenSpawnsGlobalDeletesRefusesTheRest(t *testing.T) {
	w, order, reads := globalDeletesWorld(t)
	markedAt := -1
	w.deleter.onDelete = func(arn string) {
		if arn == reapProfile {
			w.calqueMark()
			markedAt = *reads
		}
	}
	sum := w.run()
	if want := []string{reapSG, reapProfile}; !slices.Equal(*order, want) {
		t.Fatalf("deleted %v, want %v: the profile, deleted before the mark, and nothing of spawn's global plan after it\n%s", *order, want, w.logs.String())
	}
	if got := *reads - markedAt; got != 1 {
		t.Errorf("calque's item was read %d time(s) after the mark, want once: before the role's delete, and not again once held", got)
	}
	if sum.AccountIdleDeleted != 2 || sum.AccountIdleLeftForNow != 3 || sum.AccountIdleFailed != 0 || sum.Errors != 0 ||
		sum.AccountIdleFinished != 1 || sum.AccountIdleReleased != 0 {
		t.Errorf("summary %+v; want the role and policy-v2 refused and policy-v3 skipped, left for now, the region finished, no failure", sum)
	}
	if it := w.item(lifecycle.ScopeGlobal); it.State != lifecycle.StateActive || it.Lease != nil || !it.IdleSince.IsZero() {
		t.Errorf("spawn's global: %+v, want released: ACTIVE, no lease, no idleSince", it)
	}
	if it, ok := w.calqueItem(); !ok || it.Lease != nil || !it.PulseAt.Equal(w.clock.Now()) {
		t.Errorf("calque's item: %+v (exists %v), want the creator's mark standing", it, ok)
	}
	held := "calque: its lease is in use: a creator marked it active at "
	logs := w.logs.String()
	wantLogs(t, logs,
		"account-idle DELETED account="+idleAcct+" region=global type=AWS::IAM::InstanceProfile name=spawn-instance-abc",
		"outcome=refused type=AWS::IAM::Role name=spawn-instance-abc arn="+reapRole+` reason="at the delete: in use: `+held,
		"outcome=skipped type=AWS::IAM::ManagedPolicy name=spored-policy-v3",
		"outcome=refused type=AWS::IAM::ManagedPolicy name=spored-policy-v2 arn="+reapPolicyV2+` reason="at the delete: in use: `+held,
		"account-idle REAP account="+idleAcct+" region=global deleted=1 gone=0 kept=0 refused=2 skipped=1 failed=0 left_for_now=3 lease=release",
	)
	if n := strings.Count(logs, "this delete and every later one of spawn's global plan are refused"); n != 1 {
		t.Errorf("the hold was logged %d time(s), want once:\n%s", n, logs)
	}

	w.clock.add(time.Hour - time.Minute)
	if sum := w.run(); len(*order) != 2 || sum.AccountIdleClaimed != 0 {
		t.Errorf("the next run: %+v, deleted %v; want nothing claimed or deleted while calque's mark is live", sum, *order)
	}
	wantLogs(t, w.logs.String(), "region=global: active: calque: its lease is in use: a creator marked it active at ")
}

// calque's item that cannot be read right before one of spawn's global
// deletes counts as in use, as every read that fails does: that delete and
// every later one are refused, not failed, and spawn's global lease is
// released.
func TestAccountIdleCalqueItemUnreadableBetweenSpawnsGlobalDeletesRefusesTheRest(t *testing.T) {
	w, order, _ := globalDeletesWorld(t)
	w.deleter.onDelete = func(arn string) {
		if arn == reapProfile {
			w.unreadableKeys[calqueGlobalKey] = true
		}
	}
	sum := w.run()
	delete(w.unreadableKeys, calqueGlobalKey)
	if want := []string{reapSG, reapProfile}; !slices.Equal(*order, want) {
		t.Fatalf("deleted %v, want %v\n%s", *order, want, w.logs.String())
	}
	if sum.AccountIdleLeftForNow != 3 || sum.AccountIdleFailed != 0 || sum.Errors != 0 {
		t.Errorf("summary %+v; want three left for now and no failure", sum)
	}
	if it := w.item(lifecycle.ScopeGlobal); it.State != lifecycle.StateActive || it.Lease != nil || !it.IdleSince.IsZero() {
		t.Errorf("spawn's global: %+v, want released", it)
	}
	unread := `reason="at the delete: in use: calque: its lease could not be read (`
	wantLogs(t, w.logs.String(),
		"outcome=refused type=AWS::IAM::Role name=spawn-instance-abc arn="+reapRole+" "+unread,
		"outcome=refused type=AWS::IAM::ManagedPolicy name=spored-policy-v2 arn="+reapPolicyV2+" "+unread,
		"region=global deleted=1 gone=0 kept=0 refused=2 skipped=1 failed=0 left_for_now=3 lease=release")
}

// With no calque item at the run's first read (a calque older than
// calque#253 marks none), calque's turn runs on spawn's global turn and
// finishes, leaving no item. A calque creator that marks after it, between
// two of spawn's global deletes, is seen right before the next one, as when
// calque's item was there (spawn#1785): the rest of spawn's global plan is
// refused, and its lease released.
func TestAccountIdleCalqueMarkAfterItsTurnOnSpawnsGlobalTurnRefusesSpawnsLaterDeletes(t *testing.T) {
	w, order := reapWorld(t, accountIdleReap)
	w.calque = calquePlan(w)
	w.deleter.onDelete = func(arn string) {
		if arn == reapProfile {
			w.calqueMark()
		}
	}
	sum := w.due(reapScopes...)
	want := append(append([]string{reapSG}, calquePlanARNs...), reapProfile)
	if !slices.Equal(*order, want) {
		t.Fatalf("deleted\n %v\nwant\n %v\n%s", *order, want, w.logs.String())
	}
	if sum.CalqueIdleFinished != 1 || sum.AccountIdleLeftForNow != 2 || sum.AccountIdleFailed != 0 || sum.AccountIdleReleased != 0 {
		t.Errorf("summary %+v; want calque's turn finished, the role refused and the policy behind it skipped", sum)
	}
	if it := w.item(lifecycle.ScopeGlobal); it.State != lifecycle.StateActive || it.Lease != nil {
		t.Errorf("spawn's global: %+v, want released", it)
	}
	if it, ok := w.calqueItem(); !ok || it.Lease != nil || it.PulseAt.IsZero() {
		t.Errorf("calque's item: %+v (exists %v), want the creator's mark standing", it, ok)
	}
	wantLogs(t, w.logs.String(),
		"outcome=refused type=AWS::IAM::Role name=spawn-instance-abc arn="+reapRole+` reason="at the delete: in use: calque: its lease is in use: a creator marked it active at `,
		"region=global deleted=1 gone=0 kept=0 refused=1 skipped=1 failed=0 left_for_now=2 lease=release")
}

// On spawn's global turn with no calque item at the run's first read, calque's
// item is read once more after calque's turn (spawn#1785). One that cannot be
// read then holds spawn's global scope as at the re-check: its lease is
// released, and nothing of its plan is run.
func TestAccountIdleCalqueItemUnreadableAfterItsTurnOnSpawnsGlobalTurnReleasesIt(t *testing.T) {
	w, order := reapWorld(t, accountIdleReap)
	w.calque = calquePlan(w)
	w.calqueDeleter.onDelete = func(arn string) {
		if arn == calqueRole {
			w.unreadableKeys[calqueGlobalKey] = true
		}
	}
	sum := w.due(reapScopes...)
	delete(w.unreadableKeys, calqueGlobalKey)
	want := append([]string{reapSG}, calquePlanARNs...)
	if !slices.Equal(*order, want) || sum.CalqueIdleFinished != 1 || sum.AccountIdleReleased != 1 || sum.AccountIdleReaped != 1 {
		t.Fatalf("deleted %v (want %v); %+v: want calque's turn, then spawn's global released unplanned\n%s", *order, want, sum, w.logs.String())
	}
	for _, arn := range []string{reapProfile, reapRole, reapPolicy} {
		if slices.Contains(w.deleter.describedARNs, arn) {
			t.Errorf("spawn's global plan was run: %s was re-read", arn)
		}
	}
	if it := w.item(lifecycle.ScopeGlobal); it.State != lifecycle.StateActive || it.Lease != nil {
		t.Errorf("spawn's global: %+v, want released", it)
	}
	logs := w.logs.String()
	wantLogs(t, logs, "region=global: active again after calque's turn (calque: its lease could not be read (")
	if strings.Contains(logs, "account-idle REAP account="+idleAcct+" region=global ") {
		t.Errorf("spawn's global plan was logged:\n%s", logs)
	}
}

// A calque claim that fails (a transient error) leaves calque's resources,
// so spawn's global lease, due in the same run, is released, not finished.
func TestAccountIdleCalqueClaimThatFailsKeepsSpawnsGlobalReleased(t *testing.T) {
	w, order := reapWorld(t, accountIdleReap)
	w.calque = calquePlan(w)
	w.markActive(reapScopes...)
	w.calqueIdleOnce()
	w.clock.add(graceIdle)
	w.table.Err = func(op string, in any) error {
		if u, ok := in.(*dynamodb.UpdateItemInput); ok {
			if _, claim := u.ExpressionAttributeValues[":lease"]; claim {
				if k, _ := u.Key["pk"].(*ddbtypes.AttributeValueMemberS); k != nil && k.Value == calqueGlobalKey {
					return errors.New("ThrottlingException: rate exceeded")
				}
			}
		}
		return nil
	}
	sum := w.run()
	if sum.CalqueIdleClaimed != 0 || len(w.calqueDeleter.deleted) != 0 {
		t.Errorf("%+v, calque deleted %v; want calque not claimed", sum, w.calqueDeleter.deleted)
	}
	if want := []string{reapSG, reapProfile, reapRole, reapPolicy}; !slices.Equal(*order, want) {
		t.Errorf("deleted %v, want spawn's plan, %v", *order, want)
	}
	if it := w.item(lifecycle.ScopeGlobal); it.State != lifecycle.StateActive || it.Lease != nil {
		t.Errorf("spawn's global: %+v, want released, not finished", it)
	}
	wantLogs(t, w.logs.String(), "tool=calque: not claimed: ",
		"region=global: spawn's plan is done, but the lease is released, not finished: calque: not claimed: ")
}

// A `calque teardown` that claims calque's item while the reaper reads a
// whole, idle footprint keeps its lease: the idle observation leaves a
// leased item alone, and the item as observed is in use, so calque counts
// active and is not claimed.
func TestAccountIdleCalqueTeardownBegunDuringAWholeReadKeepsItsLease(t *testing.T) {
	for _, mode := range []string{accountIdleReport, accountIdleReap} {
		t.Run(mode, func(t *testing.T) {
			w, order := reapWorld(t, mode)
			w.calque = calquePlan(w)
			w.calqueIdleOnce()
			w.clock.add(graceIdle)
			inner, claimed := w.acct.calqueFor, false
			w.acct.calqueFor = func(ctx context.Context, now time.Time) (*calquefootprint.Footprint, error) {
				if !claimed {
					claimed = true
					w.teardownClaims()
				}
				return inner(ctx, now)
			}
			sum := w.run()
			if sum.CalqueIdleActive != 1 || sum.CalqueIdleClaimed != 0 || sum.CalqueIdleReported != 0 || len(*order) != 0 {
				t.Fatalf("%+v, deleted %v; want calque in use, nothing claimed or reported\n%s", sum, *order, w.logs.String())
			}
			if it, _ := w.calqueItem(); it.State != lifecycle.StateTeardown || it.Lease == nil || it.Lease.Owner != "calque-teardown" {
				t.Errorf("calque's item %+v, want calque teardown's lease standing", it)
			}
			wantLogs(t, w.logs.String(), "tool=calque: in use by its lease: a lease is held by calque-teardown", "; not reaped")
		})
	}
}

// The grace's restart after a report writes calque's item only as its own
// read found it (lifecycle ActivateIfUnchanged): a `calque teardown` that
// claims the item between that read and the write keeps its lease, and one
// that finishes it there (closing the table) is not undone: neither the item
// nor the table is made again. Neither is an error: the next run judges the
// item as it is then.
func TestAccountIdleCalqueReportRestartsItsGraceOnlyAsRead(t *testing.T) {
	for name, tc := range map[string]struct {
		teardown func(w *idleWorld)
		check    func(t *testing.T, w *idleWorld, closes int)
	}{
		"a lease taken": {func(w *idleWorld) { w.teardownClaims() }, func(t *testing.T, w *idleWorld, _ int) {
			if it, _ := w.calqueItem(); it.State != lifecycle.StateTeardown || it.Lease == nil || it.Lease.Owner != "calque-teardown" {
				t.Errorf("calque's item %+v, want calque teardown's lease standing", it)
			}
		}},
		"finished, the table closed": {func(w *idleWorld) { w.teardownFinishes() }, func(t *testing.T, w *idleWorld, closes int) {
			if _, ok := w.calqueItem(); ok || closes != 1 || len(w.table.Keys(lifecycle.TableName)) != 0 {
				t.Errorf("item exists %v, %d close(s), table keys %v: want the teardown's finish and close to stand",
					ok, closes, w.table.Keys(lifecycle.TableName))
			}
		}},
	} {
		t.Run(name, func(t *testing.T) {
			w, order := reapWorld(t, accountIdleReport)
			w.calque = calquePlan(w)
			w.calqueIdleOnce()
			w.clock.add(graceIdle)
			reported := "account-idle REPORT tool=calque account=" + idleAcct + " would_delete="
			took := false
			w.beforeWrite = func(key string) {
				if key != calqueGlobalKey || took || !strings.Contains(w.logs.String(), reported) {
					return
				}
				took = true
				tc.teardown(w)
			}
			closesBefore := len(w.table.Deletions())
			sum := w.run()
			if !took || sum.CalqueIdleReported != 1 || sum.Errors != 0 || len(*order) != 0 {
				t.Fatalf("took %v; %+v, deleted %v\n%s", took, sum, *order, w.logs.String())
			}
			tc.check(t, w, len(w.table.Deletions())-closesBefore)
			wantLogs(t, w.logs.String(), "tool=calque: reported; its item changed since (",
				"), so its grace is not restarted here: it is judged again on the next run")
		})
	}
}

// finishedThenRemade is a `calque teardown` finishing calque's item while
// the reaper reads calque's footprint, so that the run's idle observation
// makes the item again; then runs once that observation has written, before
// it reads the item back. It reports whether then ran.
func (w *idleWorld) finishedThenRemade(then func()) *bool {
	inner, finished, written, ran := w.acct.calqueFor, false, false, false
	w.acct.calqueFor = func(ctx context.Context, now time.Time) (*calquefootprint.Footprint, error) {
		if !finished {
			finished = true
			w.teardownFinishes()
		}
		return inner(ctx, now)
	}
	w.beforeWrite = func(key string) {
		if key == calqueGlobalKey && finished {
			written = true
		}
	}
	w.beforeGet = func(key string) {
		if key == calqueGlobalKey && written && !ran {
			ran = true
			then()
		}
	}
	return &ran
}

// An idle observation that made calque's item again reads it back after its
// write, so the item it returns may be a calque creator's: one that marked
// it in between (MarkActive, Mark or AddHold, or a write with any one of
// their signs). That item is the creator's fence, and is left (calque#254
// review): calque counts active, and nothing is claimed or removed.
func TestAccountIdleCalqueObservationThatRemadeAnItemACreatorMarkedLeavesIt(t *testing.T) {
	stamp := func(w *idleWorld) ddbtypes.AttributeValue {
		return &ddbtypes.AttributeValueMemberS{Value: w.clock.Now().UTC().Format("2006-01-02T15:04:05.000Z")}
	}
	// raw is a write of one of a creator's signs alone, with no epoch: what
	// no writer of libs leaves, each sign checked on its own.
	raw := func(attr string, v func(w *idleWorld) ddbtypes.AttributeValue) func(w *idleWorld) {
		return func(w *idleWorld) {
			it := map[string]ddbtypes.AttributeValue{"pk": &ddbtypes.AttributeValueMemberS{Value: calqueGlobalKey},
				"state": &ddbtypes.AttributeValueMemberS{Value: string(lifecycle.StateIdle)}, attr: v(w)}
			if err := w.table.PutRaw(lifecycle.TableName, it); err != nil {
				w.t.Fatal(err)
			}
		}
	}
	for name, mark := range map[string]func(w *idleWorld){
		"a MarkActive": func(w *idleWorld) { w.calqueMark() },
		"a Mark": func(w *idleWorld) {
			if _, err := w.creator("calque-cli").Mark(context.Background(), calquefootprint.Tool, lifecycle.ScopeGlobal); err != nil {
				w.t.Fatal(err)
			}
		},
		"a hold": func(w *idleWorld) {
			if err := w.creator("calque-cli").AddHold(context.Background(), calquefootprint.Tool, lifecycle.ScopeGlobal, "lagotto"); err != nil {
				w.t.Fatal(err)
			}
		},
		"an epoch alone": raw("epoch", func(*idleWorld) ddbtypes.AttributeValue { return &ddbtypes.AttributeValueMemberN{Value: "1"} }),
		"a pulse alone":  raw("pulseAt", stamp),
		"a mark alone": raw("marks", func(w *idleWorld) ddbtypes.AttributeValue {
			return &ddbtypes.AttributeValueMemberM{Value: map[string]ddbtypes.AttributeValue{"tok": stamp(w)}}
		}),
		"a hold alone": raw("holds", func(*idleWorld) ddbtypes.AttributeValue {
			return &ddbtypes.AttributeValueMemberSS{Value: []string{"lagotto"}}
		}),
	} {
		t.Run(name, func(t *testing.T) {
			w, order := reapWorld(t, accountIdleReap)
			w.calque = calquePlan(w)
			w.markActive(reapScopes...) // the table stays when the teardown finishes
			w.calqueIdleOnce()
			w.clock.add(2 * time.Hour)
			ran := w.finishedThenRemade(func() { mark(w) })
			sum := w.run()
			if !*ran {
				t.Fatal("the observation never read its item back: this test raced nothing")
			}
			if _, ok := w.calqueItem(); !ok {
				t.Fatalf("the creator's item was removed: %+v\n%s", sum, w.logs.String())
			}
			if sum.CalqueIdleActive != 1 || sum.CalqueIdleClaimed != 0 || len(*order) != 0 {
				t.Errorf("%+v, deleted %v; want calque active, nothing claimed", sum, *order)
			}
			wantLogs(t, w.logs.String(), "tool=calque: its item was finished since this run read it: a calque creator marked it since (epoch ",
				"), so it is left, the creator's; counted active, nothing claimed",
				"region=global: active: calque: its item was made again since this run read it, and is left: ")
		})
	}
}

// An idle observation that made calque's item again and then failed (its
// read back) leaves the item, and counts calque active.
func TestAccountIdleCalqueObservationThatRemadeAnItemAndFailedCountsActive(t *testing.T) {
	w, order := reapWorld(t, accountIdleReap)
	w.calque = calquePlan(w)
	w.calqueIdleOnce()
	w.clock.add(2 * time.Hour)
	w.finishedThenRemade(func() { w.unreadableKeys[calqueGlobalKey] = true })
	sum := w.run()
	delete(w.unreadableKeys, calqueGlobalKey)
	if _, ok := w.calqueItem(); !ok {
		t.Error("the item the observation made was removed, though its observation failed")
	}
	if sum.CalqueIdleActive != 1 || sum.CalqueIdleLeaseUnavailable != 0 || sum.CalqueIdleClaimed != 0 || len(*order) != 0 {
		t.Errorf("%+v, deleted %v; want calque active, nothing claimed\n%s", sum, *order, w.logs.String())
	}
	wantLogs(t, w.logs.String(), "tool=calque: its item was finished since this run read it: the observation that made it again failed (",
		"; counted active, nothing claimed")
}

// An account with more of calque's instance profiles than one EC2 filter
// takes is asked about them 200 at a time, each profile once: a worker under
// the first of them, or the last, is seen.
func TestAccountIdleCalqueWorkersAreAskedForAFilterAtATime(t *testing.T) {
	for name, at := range map[string]func(n int) int{"the first": func(int) int { return 0 }, "the last": func(n int) int { return n - 1 }} {
		t.Run(name, func(t *testing.T) {
			w, order := reapWorld(t, accountIdleReap)
			fp := calquePlan(w)
			want := []string{calqueProfile}
			for i := range 400 {
				name := fmt.Sprintf("calque-pool-%03d", i)
				arn := "arn:aws:iam::" + idleAcct + ":instance-profile/" + name
				fp.Report.Resources = append(fp.Report.Resources,
					calqueRes(arn, calquefootprint.TypeInstanceProfile, calquefootprint.RegionGlobal, name, footprint.ClassLitter, nil))
				want = append(want, arn)
			}
			slices.Sort(want)
			w.calque = fp
			w.calqueIdleOnce()
			w.clock.add(graceIdle)
			w.ec2.profileCalls = nil
			w.ec2.calqueWorkers, w.ec2.workerProfile = 1, want[at(len(want))]
			sum := w.run()
			var sizes []int
			var asked []string
			for _, c := range w.ec2.profileCalls {
				sizes = append(sizes, len(c))
				asked = append(asked, c...)
			}
			if !slices.Equal(sizes, []int{200, 200, 1}) || !slices.Equal(asked, want) {
				t.Errorf("asked in calls of %v for %d profile(s), want calls of 200, 200, 1, each of the %d once", sizes, len(asked), len(want))
			}
			if sum.CalqueIdleActive != 1 || sum.CalqueIdleClaimed != 0 || len(*order) != 0 {
				t.Errorf("%+v, deleted %v; want calque active for the worker\n%s", sum, *order, w.logs.String())
			}
			wantLogs(t, w.logs.String(), "tool=calque: active: us-east-1: 1 live instance(s) run under calque's instance profiles; its grace starts over")
		})
	}
}
