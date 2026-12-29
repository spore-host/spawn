package main

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	ddbtypes "github.com/aws/aws-sdk-go-v2/service/dynamodb/types"
	"github.com/spore-host/calque/pkg/calquefootprint"
	"github.com/spore-host/libs/footprint"
	"github.com/spore-host/libs/lifecycle"

	"github.com/spore-host/spawn/pkg/leasejudge"
)

// spawn#1786: calque's turn counts the two ends that leave its resources for
// a later run without running its plan, so that a summary consumer can tell
// them from a turn that never came due: a claim that fails
// (calque_idle_not_claimed) and a claim released before the plan ran
// (calque_idle_released).

// calqueTurns are the two places calque's turn runs: on calque's own item
// (calqueScope), and on spawn's global turn when calque has no item
// (reapCalque).
var calqueTurns = []string{"calque's own turn", "spawn's global turn"}

// dueForCalque makes w's calque turn due on the next run, in the place turn
// names: spawn's scopes marked, and calque's item marked and observed idle
// once (its own turn), or absent (spawn's global turn).
func (w *idleWorld) dueForCalque(turn string) {
	w.t.Helper()
	w.markActive(reapScopes...)
	if turn == calqueTurns[0] {
		w.calqueIdleOnce()
		w.clock.add(graceIdle)
		return
	}
	w.run()
	w.clock.add(leasejudge.MarkBound + 25*time.Hour)
}

// A calque claim that fails is counted in calque_idle_not_claimed, on
// either turn. A refusal (here, a calque creator marking between the
// claim's read and its write, so the item changed since its judgment) is
// the fence working and is not an error. Any other failure (here, a
// throttled DynamoDB write) is an error too, counted once in Errors, as a
// grace that cannot be restarted is: the Lambda keeps no state between
// runs, so a claim that keeps failing shows as errors on every run.
func TestAccountIdleCalqueClaimThatFailsIsCounted(t *testing.T) {
	for _, turn := range calqueTurns {
		for _, refused := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s/refused=%t", turn, refused), func(t *testing.T) {
				w, _ := reapWorld(t, accountIdleReap)
				w.calque = calquePlan(w)
				w.dueForCalque(turn)
				if refused {
					marked := false
					w.beforeClaim = func(key string) {
						if key == calqueGlobalKey && !marked {
							marked = true
							w.calqueMark()
						}
					}
				} else {
					w.table.Err = func(_ string, in any) error {
						if u, ok := in.(*dynamodb.UpdateItemInput); ok {
							if _, claim := u.ExpressionAttributeValues[":lease"]; claim {
								if k, _ := u.Key["pk"].(*ddbtypes.AttributeValueMemberS); k != nil && k.Value == calqueGlobalKey {
									return errors.New("ThrottlingException: rate exceeded")
								}
							}
						}
						return nil
					}
				}
				sum := w.run()
				wantErrors := 1
				if refused {
					wantErrors = 0
				}
				if sum.CalqueIdleNotClaimed != 1 || sum.CalqueIdleClaimed != 0 || sum.CalqueIdleReleased != 0 || sum.Errors != wantErrors {
					t.Errorf("summary %+v: want calque_idle_not_claimed 1, nothing claimed or released, errors %d\n%s", sum, wantErrors, w.logs.String())
				}
				if len(w.calqueDeleter.deleted) != 0 || len(w.calqueDeleter.describedARNs) != 0 {
					t.Errorf("calque's plan ran: re-read %v, deleted %v", w.calqueDeleter.describedARNs, w.calqueDeleter.deleted)
				}
				if it, ok := w.calqueItem(); !ok || it.Lease != nil {
					t.Errorf("calque's item %+v (exists %v): want it there, with no lease", it, ok)
				}
				wantLogs(t, w.logs.String(), "tool=calque: not claimed: ")
			})
		}
	}
}

// A calque claim released before its plan ran is counted in
// calque_idle_released, on either turn: the re-read under the claim found
// calque active (a queue, here), or could not read its footprint, which
// counts as activity, as a read that fails does at spawn's re-check
// (account_idle_released). Neither is an error, and nothing is deleted.
func TestAccountIdleCalqueClaimReleasedBeforeItsPlanRanIsCounted(t *testing.T) {
	underClaim := map[string]struct {
		read    func(w *idleWorld) (*calquefootprint.Footprint, error)
		wantLog string
	}{
		"active under the claim": {func(w *idleWorld) (*calquefootprint.Footprint, error) {
			fp := calquePlan(w)
			fp.Report.Resources[0] = calqueRes(calqueQueue, calquefootprint.TypeQueue, "us-east-1", "calque-pool-x", footprint.ClassActive, nil)
			return fp, nil
		}, "tool=calque: active again after the claim (AWS::SQS::Queue calque-pool-x is active); released"},
		"footprint not read after the claim": {func(*idleWorld) (*calquefootprint.Footprint, error) {
			return nil, errors.New("ThrottlingException: rate exceeded")
		}, "tool=calque: footprint not read after the claim: ThrottlingException: rate exceeded; released"},
	}
	for _, turn := range calqueTurns {
		for name, tc := range underClaim {
			t.Run(turn+"/"+name, func(t *testing.T) {
				w, _ := reapWorld(t, accountIdleReap)
				w.calque = calquePlan(w)
				inner := w.acct.calqueFor
				w.acct.calqueFor = func(ctx context.Context, now time.Time) (*calquefootprint.Footprint, error) {
					if it, ok, _ := w.lease.Get(ctx, calquefootprint.Tool, lifecycle.ScopeGlobal); ok && it.Lease != nil {
						return tc.read(w)
					}
					return inner(ctx, now)
				}
				w.dueForCalque(turn)
				sum := w.run()
				if sum.CalqueIdleClaimed != 1 || sum.CalqueIdleReleased != 1 || sum.CalqueIdleReaped != 0 || sum.CalqueIdleNotClaimed != 0 || sum.Errors != 0 {
					t.Errorf("summary %+v: want calque claimed, then released before its plan, and no error\n%s", sum, w.logs.String())
				}
				if len(w.calqueDeleter.deleted) != 0 || len(w.calqueDeleter.describedARNs) != 0 {
					t.Errorf("calque's plan ran: re-read %v, deleted %v", w.calqueDeleter.describedARNs, w.calqueDeleter.deleted)
				}
				if it, ok := w.calqueItem(); !ok || it.Lease != nil || it.State != lifecycle.StateActive {
					t.Errorf("calque's item %+v (exists %v): want it released", it, ok)
				}
				wantLogs(t, w.logs.String(), tc.wantLog)
			})
		}
	}
}

// Neither counter counts a turn whose plan ran: a calque reaped whole is
// claimed and reaped, not released.
func TestAccountIdleCalquePlanThatRanIsNeitherNotClaimedNorReleased(t *testing.T) {
	for _, turn := range calqueTurns {
		t.Run(turn, func(t *testing.T) {
			w, _ := reapWorld(t, accountIdleReap)
			w.calque = calquePlan(w)
			w.dueForCalque(turn)
			sum := w.run()
			if sum.CalqueIdleReaped != 1 || sum.CalqueIdleDeleted != 3 || sum.CalqueIdleNotClaimed != 0 || sum.CalqueIdleReleased != 0 {
				t.Errorf("summary %+v: want calque's plan run, and neither counted\n%s", sum, w.logs.String())
			}
		})
	}
}
