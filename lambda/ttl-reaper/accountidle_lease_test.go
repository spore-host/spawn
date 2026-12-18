package main

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	ddbtypes "github.com/aws/aws-sdk-go-v2/service/dynamodb/types"
	"github.com/spore-host/libs/lifecycle"
	libtags "github.com/spore-host/libs/tags"

	fs "github.com/spore-host/spawn/pkg/footprintspawn"
	"github.com/spore-host/spawn/pkg/leasejudge"
	"github.com/spore-host/spawn/pkg/leasejudge/leasejudgetest"
)

// spawn#1705: the account-idle sweep judges the lease by the readers' timed
// rules of libs (pkg/leasejudge), the rules lagotto and spawn-ts
// judge by, and claims only exactly what it judged. The fleet it judges is
// mixed: spawn CLIs up to v0.172.0 write libs v0.55.0 items.

// v055MarkActive is a spawn CLI on libs v0.55.0 (v0.172.0 and older)
// marking scopes: ACTIVE, epoch+1, idleSince removed, no time recorded.
func (w *idleWorld) v055MarkActive(scopes ...string) {
	w.t.Helper()
	for _, sc := range scopes {
		if err := leasejudgetest.MarkActive(context.Background(), w.table, fs.Tool, sc, w.clock.Now()); err != nil {
			w.t.Fatal(err)
		}
	}
}

// v055ObserveIdle is an older reaper's (libs v0.55.0) idle observation.
func (w *idleWorld) v055ObserveIdle(scope string) {
	w.t.Helper()
	if err := leasejudgetest.ObserveIdle(context.Background(), w.table, fs.Tool, scope, w.clock.Now()); err != nil {
		w.t.Fatal(err)
	}
}

// observeIdle is the reaper's own idle observation of scope, outside a run.
func (w *idleWorld) observeIdle(scope string) {
	w.t.Helper()
	if _, _, err := w.lease.Observe(context.Background(), fs.Tool, scope, false); err != nil {
		w.t.Fatal(err)
	}
}

// withRegions covers regions (all enabled in the account).
func (w *idleWorld) withRegions(regions ...string) *idleWorld {
	w.r.regions = regions
	w.ec2.regions = regions
	return w
}

// sentinel writes the closing sentinel CloseTableIfEmpty writes (any tool's:
// the table is shared), as written at since.
func (w *idleWorld) sentinel(since time.Time) {
	w.t.Helper()
	if err := w.table.PutRaw(lifecycle.TableName, map[string]ddbtypes.AttributeValue{
		"pk": s(lifecycle.SentinelKey), "token": s("closer"), "owner": s("lagotto-poller/us-east-1"),
		"since": s(since.UTC().Format("2006-01-02T15:04:05.000Z")),
	}); err != nil {
		w.t.Fatal(err)
	}
}

func (w *idleWorld) has(want ...string) {
	w.t.Helper()
	for _, l := range want {
		if !strings.Contains(w.logs.String(), l) {
			w.t.Errorf("logs lack %q:\n%s", l, w.logs.String())
		}
	}
}

// A mixed fleet in one account, every scope judged by the same rules: what a
// current creator (spawn, spawn-ts) leaves, what spawn CLIs and reapers on
// libs v0.55.0 leave, a creator's mark, and calque's hold.
func TestAccountIdleJudgesAMixedFleetByTheTimedRules(t *testing.T) {
	w := newIdleWorld(t).withRegions("us-east-1", "us-east-2", "us-west-1", "us-west-2", "eu-west-1", "eu-west-2")
	ctx := context.Background()

	// A day and more ago.
	w.v055MarkActive("us-west-1")  // an older CLI ...
	w.v055ObserveIdle("us-west-1") // ... and an older reaper: IDLE since now, no stamps
	w.markActive(lifecycle.ScopeGlobal, "us-west-2")
	w.observeIdle(lifecycle.ScopeGlobal)
	w.observeIdle("us-west-2")
	w.clock.add(31 * time.Hour)

	// Now.
	w.v055MarkActive("us-west-2") // an older CLI marks over an item a current writer stamped
	w.v055MarkActive("us-east-2") // an older CLI, the scope's first mark
	w.markActive("us-east-1")     // a current creator's pulse (spawn, spawn-ts)
	if _, err := w.lease.Mark(ctx, fs.Tool, "eu-west-1"); err != nil {
		t.Fatal(err) // a creator still running, its mark not yet ended
	}
	if err := w.lease.AddHold(ctx, fs.Tool, "eu-west-2", libtags.ToolCalque); err != nil {
		t.Fatal(err)
	}

	sum := w.run()
	if sum.AccountIdleScopes != 7 || sum.AccountIdleActive != 3 || sum.AccountIdleWaiting != 2 ||
		sum.AccountIdleClaimed != 2 || sum.AccountIdleReported != 2 || sum.AccountIdleLeaseUnavailable != 0 || sum.AccountIdleHeldUnmarked != 0 {
		t.Fatalf("%+v: want 3 in use (pulse, mark, hold), 2 waiting (the older CLI's marks), 2 reported (us-west-1, global)\n%s", sum, w.logs.String())
	}
	w.has(
		"region=us-east-1: active: in use by the lease: a creator marked it active at 2026-11-17T19:00:00Z",
		"region=eu-west-1: active: in use by the lease: a creator's mark from 2026-11-17T19:00:00Z is on it",
		"region=eu-west-2: active: in use by the lease: held by [calque]",
		// The older CLI's mark records no time; it is idle from the Observe
		// that followed it, never from the older times beside it.
		"region=us-west-2: idle for 0s of the 24h0m0s grace",
		"region=us-east-2: idle for 0s of the 24h0m0s grace",
		"account-idle REPORT account="+idleAcct+" region=us-west-1 would_delete=0 kept=0",
		"account-idle REPORT account="+idleAcct+" region=global would_delete=1 kept=0",
	)
	if it := w.item("us-west-2"); it.State != lifecycle.StateIdle || it.Lease != nil {
		t.Errorf("us-west-2 %+v, want IDLE and unclaimed", it)
	}
	if len(w.deleter.deleted) != 0 {
		t.Fatalf("deleted %v", w.deleter.deleted)
	}

	// A grace on: the older CLI's scopes come due a grace after the
	// observation that followed their marks; the pulse a grace after its
	// hour in use; the creator whose mark was never ended is idle from when
	// the reaper removed the mark; the hold holds.
	w.clock.add(24 * time.Hour)
	from := w.logs.Len()
	sum = w.run()
	if sum.AccountIdleClaimed != 2 || sum.AccountIdleActive != 1 || sum.AccountIdleWaiting != 4 {
		t.Fatalf("a grace on: %+v, want us-west-2 and us-east-2 claimed, eu-west-2 held, 4 waiting\n%s", sum, w.logs.String()[from:])
	}
	for _, want := range []string{
		"account-idle REPORT account=" + idleAcct + " region=us-west-2 would_delete=0",
		"account-idle REPORT account=" + idleAcct + " region=us-east-2 would_delete=0",
		"region=us-east-1: idle for 23h0m0s of the 24h0m0s grace",
		"region=eu-west-1: idle for 0s of the 24h0m0s grace",
	} {
		if !strings.Contains(w.logs.String()[from:], want) {
			t.Errorf("a grace on, the logs lack %q:\n%s", want, w.logs.String()[from:])
		}
	}
}

// spawn#1684's remaining hold stands under the timed judgment: a region an
// older spawn marked, one in use by a creator's pulse, and one no creator
// has marked hold nothing (spawn#1743); one whose lease cannot be read holds
// the global scope, and the hold lifts once it can be read.
func TestAccountIdleHoldsUnderTheTimedJudgment(t *testing.T) {
	w := newIdleWorld(t).withRegions("us-east-1", "us-west-2", "eu-west-1")
	w.markActive(lifecycle.ScopeGlobal, "us-east-1")
	w.v055MarkActive("us-west-2")
	w.run()
	w.clock.add(leasejudge.MarkBound + 25*time.Hour)
	w.markActive("us-east-1") // in use again

	sum := w.run() // eu-west-1 never marked
	if sum.AccountIdleHeldUnmarked != 0 || sum.AccountIdleReported != 2 || sum.AccountIdleActive != 1 {
		t.Fatalf("%+v: want global and us-west-2 reported, us-east-1 in use, eu-west-1 holding nothing\n%s", sum, w.logs.String())
	}
	w.has("account-idle REPORT account="+idleAcct+" region=global would_delete=1 kept=0",
		"region=eu-west-1: lease unavailable: no spawn creator has marked this scope active")

	w.unreadable["us-west-2"] = true
	w.run() // the first idle observation since the release
	w.clock.add(25 * time.Hour)
	from := w.logs.Len()
	sum = w.run()
	if sum.AccountIdleHeldUnmarked != 1 {
		t.Fatalf("us-west-2 unreadable: %+v, want global held\n%s", sum, w.logs.String()[from:])
	}
	w.has(`region=global held=true reason="lease unreadable in 1 of 3 covered regions (the lease of us-west-2 could not be read or updated): `)

	delete(w.unreadable, "us-west-2")
	w.run()
	w.clock.add(25 * time.Hour)
	from = w.logs.Len()
	sum = w.run()
	if sum.AccountIdleHeldUnmarked != 0 || !strings.Contains(w.logs.String()[from:], "account-idle REPORT account="+idleAcct+" region=global would_delete=1 kept=0") {
		t.Fatalf("readable again: %+v, want the global plan reported, not held\n%s", sum, w.logs.String()[from:])
	}
}

// A closing sentinel a closer that died left (any tool's CloseTableIfEmpty:
// the table is shared) is taken over by the sweep's own Observe (libs#88,
// v0.57.0), and the scopes are judged. Before, every Observe in that table
// failed, the scopes were lease unavailable on every run, and they held the
// global plan for good. A live closer's sentinel is left alone and the
// scopes skipped for the run.
func TestAccountIdleTakesOverADeadClosersSentinel(t *testing.T) {
	w := newIdleWorld(t)
	w.markActive("us-east-1", lifecycle.ScopeGlobal)
	w.clock.add(2 * time.Hour)
	w.sentinel(w.clock.Now().Add(-30 * time.Minute)) // older than lifecycle's 20 min StaleAfter

	sum := w.run()
	if sum.AccountIdleLeaseUnavailable != 0 || sum.AccountIdleWaiting != 2 {
		t.Fatalf("%+v: want both scopes judged past a dead closer's sentinel\n%s", sum, w.logs.String())
	}
	if w.table.Item(lifecycle.TableName, lifecycle.SentinelKey) != nil {
		t.Error("the dead closer's sentinel is still there")
	}

	w.markActive("us-east-1") // the next Observe writes, so it meets the sentinel
	w.sentinel(w.clock.Now().Add(-time.Minute))
	sum = w.run()
	if sum.AccountIdleLeaseUnavailable == 0 || sum.AccountIdleClaimed != 0 {
		t.Fatalf("a live closer's sentinel: %+v, want the scope it blocks skipped\n%s", sum, w.logs.String())
	}
	w.has("lease unavailable, observe failed", lifecycle.ErrTableClosing.Error())
	if w.table.Item(lifecycle.TableName, lifecycle.SentinelKey) == nil {
		t.Error("a live closer's sentinel was removed")
	}
}

// A creator that marks the scope after the sweep judged it, and before its
// claim lands, wins: the claim is made only on the item exactly as judged
// (lifecycle ClaimIfUnchanged, ExpectOf), so it is refused, nothing is
// planned, and the creator's mark stands. The same for a spawn CLI on libs
// v0.55.0, whose mark records no time.
func TestAccountIdleACreatorRacingTheClaimWins(t *testing.T) {
	for name, mark := range map[string]func(w *idleWorld){
		"a current creator":             func(w *idleWorld) { w.markActive("us-east-1") },
		"an older spawn (libs v0.55.0)": func(w *idleWorld) { w.v055MarkActive("us-east-1") },
	} {
		t.Run(name, func(t *testing.T) {
			w := newIdleWorld(t)
			w.markActive("us-east-1", lifecycle.ScopeGlobal)
			w.run()
			w.clock.add(leasejudge.MarkBound + 25*time.Hour)
			epoch := w.item("us-east-1").Epoch
			raced := false
			w.table.Err = func(op string, in any) error {
				u, ok := in.(*dynamodb.UpdateItemInput)
				if raced || !ok || !strings.Contains(aws.ToString(u.UpdateExpression), "#lease = :lease") {
					return nil
				}
				if k, _ := u.Key["pk"].(*ddbtypes.AttributeValueMemberS); k != nil && k.Value == lifecycle.ItemKey(fs.Tool, "us-east-1") {
					raced = true
					mark(w) // between the sweep's read and its claim's write
				}
				return nil
			}
			sum := w.run()
			if !raced {
				t.Fatal("the claim of us-east-1 was never attempted: this test raced nothing")
			}
			if sum.AccountIdleClaimed != 1 || sum.AccountIdleReported != 1 {
				t.Fatalf("%+v: want only global claimed and reported\n%s", sum, w.logs.String())
			}
			w.has("region=us-east-1: not claimed: ")
			if strings.Contains(w.logs.String(), "account-idle REPORT account="+idleAcct+" region=us-east-1 ") {
				t.Error("us-east-1 was reported after a creator marked it")
			}
			if it := w.item("us-east-1"); it.State != lifecycle.StateActive || it.Lease != nil || it.Epoch != epoch+1 {
				t.Errorf("us-east-1 %+v, want the creator's mark standing (ACTIVE at epoch %d, no lease)", it, epoch+1)
			}
		})
	}
}

// Report mode writes the lease and nothing else, and of the lease only what
// it wrote before libs v0.57.0 (its Observe, and for a scope due the claim,
// a heartbeat before each resource it would delete, and the release) plus
// Observe's removal of a dead closer's sentinel. No
// idle-as-judged write, no Finish, no table closed or made; nothing deleted.
// Reap mode, which reports until spawn#1657, the same.
func TestAccountIdleReportModeWritesOnlyTheLease(t *testing.T) {
	for _, mode := range []string{accountIdleReport, accountIdleReap} {
		t.Run(mode, func(t *testing.T) {
			w := newIdleWorld(t)
			w.r.accountIdle = mode
			w.markActive("us-east-1", lifecycle.ScopeGlobal)
			w.clock.add(2 * time.Hour)
			w.sentinel(w.clock.Now().Add(-30 * time.Minute))

			type write struct{ op, key string }
			var writes []write
			keyOf := func(k map[string]ddbtypes.AttributeValue) string {
				v, _ := k["pk"].(*ddbtypes.AttributeValueMemberS)
				if v == nil {
					return "?"
				}
				return v.Value
			}
			w.table.Err = func(op string, in any) error {
				switch v := in.(type) {
				case *dynamodb.GetItemInput, *dynamodb.ScanInput, *dynamodb.DescribeTableInput:
				case *dynamodb.UpdateItemInput:
					writes = append(writes, write{op, keyOf(v.Key)})
				case *dynamodb.DeleteItemInput:
					writes = append(writes, write{op, keyOf(v.Key)})
				case *dynamodb.TransactWriteItemsInput:
					for _, ti := range v.TransactItems {
						switch {
						case ti.Update != nil:
							writes = append(writes, write{op, keyOf(ti.Update.Key)})
						case ti.ConditionCheck == nil:
							writes = append(writes, write{op, "a write that is not an update"})
						}
					}
				default:
					writes = append(writes, write{op, ""})
				}
				return nil
			}
			w.run() // observes: idle, recorded; the dead closer's sentinel goes
			w.clock.add(leasejudge.MarkBound + 25*time.Hour)
			sum := w.run() // due: claimed, reported, released
			if sum.AccountIdleReported != 2 {
				t.Fatalf("%+v: want both scopes reported\n%s", sum, w.logs.String())
			}

			per := map[write]int{}
			for _, wr := range writes {
				per[wr]++
			}
			region, global := lifecycle.ItemKey(fs.Tool, "us-east-1"), lifecycle.ItemKey(fs.Tool, lifecycle.ScopeGlobal)
			want := map[write]int{
				{"DeleteItem", lifecycle.SentinelKey}: 1, // Observe's removal of the dead closer's
				{"TransactWriteItems", region}:        2, // its Observe, met by the sentinel, then again
				{"TransactWriteItems", global}:        1, // its Observe
				// The claim; a Step (heartbeat) before the one resource it
				// would delete, which footprint.Execute makes in report mode
				// too; the release.
				{"UpdateItem", region}: 3,
				{"UpdateItem", global}: 3,
			}
			for wr, n := range per {
				if want[wr] != n {
					t.Errorf("%s on %s: %d writes, want %d", wr.op, wr.key, n, want[wr])
				}
			}
			for wr, n := range want {
				if per[wr] != n {
					t.Errorf("%s on %s: %d writes, want %d", wr.op, wr.key, per[wr], n)
				}
			}
			if len(w.deleter.deleted) != 0 {
				t.Errorf("deleted %v", w.deleter.deleted)
			}
		})
	}
}
