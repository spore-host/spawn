package main

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	ec2types "github.com/aws/aws-sdk-go-v2/service/ec2/types"
	"github.com/aws/aws-sdk-go-v2/service/iam"
	iamtypes "github.com/aws/aws-sdk-go-v2/service/iam/types"
	"github.com/spore-host/libs/lifecycle"
	libtags "github.com/spore-host/libs/tags"

	"github.com/spore-host/spawn/internal/sdkanswer"
	spawnaws "github.com/spore-host/spawn/pkg/aws"
	fs "github.com/spore-host/spawn/pkg/footprintspawn"
	"github.com/spore-host/spawn/pkg/instancerole"
	"github.com/spore-host/spawn/pkg/leasejudge"
)

// spawn#1684: plans held, never run. The first account-idle report of the dev
// account planned global deletions with its CloudFormation stacks unlisted
// (a failed listing was only a warning) and with all 11 regions unmarked, so
// that a launch there could not have fenced the teardown. spawn#1743 dropped
// the unmarked-region hold (every launch on spawn's IAM now marks the global
// scope) and kept the unreadable-region and incomplete-footprint holds.

const idleRole = "arn:aws:iam::" + idleAcct + ":role/spawn-instance-abc"

// twoRegions is newIdleWorld covering us-east-1 and us-west-2, in mode.
func twoRegions(t *testing.T, mode string) *idleWorld {
	t.Helper()
	w := newIdleWorld(t)
	w.r.regions = []string{"us-east-1", "us-west-2"}
	w.ec2.regions = []string{"us-east-1", "us-west-2"}
	w.setMode(mode)
	return w
}

// due marks scopes, observes every scope idle, and runs again 25 h past the
// grace's start: a mark keeps the scope in use for leasejudge.MarkBound, and
// its idleness runs from then (spawn#1705).
func (w *idleWorld) due(scopes ...string) Summary {
	w.t.Helper()
	w.markActive(scopes...)
	w.run()
	w.clock.add(leasejudge.MarkBound + 25*time.Hour)
	return w.run()
}

// reportLines are the account-idle REPORT lines of scope since from.
func (w *idleWorld) reportLines(scope string, from int) []string {
	var out []string
	for _, l := range strings.Split(w.logs.String()[from:], "\n") {
		if strings.Contains(l, "account-idle REPORT account="+idleAcct+" region="+scope+" ") {
			out = append(out, l)
		}
	}
	return out
}

func (w *idleWorld) describedRole() bool {
	for _, a := range w.deleter.describedARNs {
		if a == idleRole {
			return true
		}
	}
	return false
}

// spawn#1743: a covered region no creator has marked no longer holds the
// global scope. Every launch on spawn's IAM marks the global scope itself, so
// a launch in that region is fenced by the global lease; the hold it
// replaced never lifted in a real account (the dev account's first report
// after the grace held global for the 10 of 11 regions nobody launched in).
// In both modes the global scope is claimed, re-checked and planned as any
// other, every covered region readable; the unmarked region is still
// skipped, never torn down.
func TestAccountIdleUnmarkedRegionDoesNotHoldGlobal(t *testing.T) {
	for _, mode := range []string{accountIdleReport, reapDryRun} {
		t.Run(mode, func(t *testing.T) {
			w := twoRegions(t, mode)
			sum := w.due("us-east-1", lifecycle.ScopeGlobal) // us-west-2 never marked
			if sum.AccountIdleHeldUnmarked != 0 || sum.AccountIdleHeldIncomplete != 0 || sum.AccountIdleClaimed != 2 ||
				sum.AccountIdleReported != 2 || sum.AccountIdleWouldDelete != 2 || sum.AccountIdleLeaseUnavailable != 1 {
				t.Fatalf("%+v: want global and us-east-1 claimed and reported, us-west-2 skipped, nothing held\n%s", sum, w.logs.String())
			}
			if len(w.deleter.deleted) != 0 {
				t.Fatalf("deleted %v", w.deleter.deleted)
			}
			if strings.Contains(w.logs.String(), "held") {
				t.Errorf("a plan is held:\n%s", w.logs.String())
			}
			// Claimable: the claim was taken on the global item, re-read
			// what the plan deletes, and released it.
			if !w.describedRole() {
				t.Error("the global plan did not re-read its role: it was not planned")
			}
			if it := w.item(lifecycle.ScopeGlobal); it.Lease != nil || it.State != lifecycle.StateActive {
				t.Errorf("global after the report: %+v, want released (ACTIVE, no lease)", it)
			}
			for _, want := range []string{
				"region=us-west-2: lease unavailable: no spawn creator has marked this scope active",
				"account-idle REPORT account=" + idleAcct + " region=global outcome=would-delete type=AWS::IAM::Role name=spawn-instance-abc",
				"account-idle REPORT account=" + idleAcct + " region=global would_delete=1 kept=0",
				"account-idle REPORT account=" + idleAcct + " region=us-east-1 would_delete=1 kept=1",
			} {
				if !strings.Contains(w.logs.String(), want) {
					t.Errorf("logs lack %q:\n%s", want, w.logs.String())
				}
			}
			if strings.Contains(w.logs.String(), "account-idle REPORT account="+idleAcct+" region=us-west-2") {
				t.Errorf("the unmarked region was planned:\n%s", w.logs.String())
			}
		})
	}
}

// Nor does a region whose teardown finished: Finish deletes spawn's item, so
// the region is unmarked again (spawn#1743's second reason). The global
// scope, idle past its grace, is planned regardless.
func TestAccountIdleARegionTornDownDoesNotHoldGlobal(t *testing.T) {
	for _, mode := range []string{accountIdleReport, reapDryRun} {
		t.Run(mode, func(t *testing.T) {
			w := twoRegions(t, mode)
			w.markActive("us-east-1", "us-west-2", lifecycle.ScopeGlobal)
			w.run()
			w.clock.add(leasejudge.MarkBound + 25*time.Hour)
			// us-west-2's teardown, as reap will finish it.
			ctx := context.Background()
			l, err := w.lease.Claim(ctx, fs.Tool, "us-west-2", 24*time.Hour)
			if err != nil {
				t.Fatal(err)
			}
			if err := l.Finish(ctx); err != nil {
				t.Fatal(err)
			}
			if _, ok, err := w.lease.Get(ctx, fs.Tool, "us-west-2"); err != nil || ok {
				t.Fatalf("us-west-2's item after Finish: present=%t, %v", ok, err)
			}
			from := w.logs.Len()
			sum := w.run()
			if sum.AccountIdleHeldUnmarked != 0 || sum.AccountIdleReported != 2 ||
				!strings.Contains(w.logs.String()[from:], "account-idle REPORT account="+idleAcct+" region=global would_delete=1 kept=0") {
				t.Fatalf("%+v: want global reported unheld once us-west-2 was torn down\n%s", sum, w.logs.String()[from:])
			}
		})
	}
}

// What dropping the unmarked-region hold rests on (spawn#1743): a launch
// the global lease does not fence (a nested spore's child, whose role has no
// lease grant; an older spawn reusing spawn's IAM; an identity that may not
// write the table; spawn-ts v0.9.0, whose mark never refuses) is launched
// by, or is, a live spawn instance, and the global verdict sees one in every
// region enabled in the account, whether the reaper covers it and whether
// any creator ever marked it. Here a nested head runs in ap-south-1, which
// the reaper does not scan and nothing has marked: the global scope stays
// active, unclaimed, in both modes, while the covered region is reported.
// Once the head is gone the global scope is idle from then and comes due a
// grace later.
func TestAccountIdleALiveInstanceInAnUnscannedUnmarkedRegionKeepsGlobalActive(t *testing.T) {
	for _, mode := range []string{accountIdleReport, reapDryRun} {
		t.Run(mode, func(t *testing.T) {
			w := newIdleWorld(t) // covers us-east-1 only
			w.setMode(mode)
			w.ec2.regions = []string{"us-east-1", "ap-south-1"}
			head := &idleEC2{managed: 1, regions: w.ec2.regions}
			w.acct.ec2For = func(region string) ec2API {
				if region == "ap-south-1" {
					return head
				}
				return w.ec2
			}
			sum := w.due("us-east-1", lifecycle.ScopeGlobal)
			if sum.AccountIdleReported != 1 || sum.AccountIdleClaimed != 1 || sum.AccountIdleActive != 1 {
				t.Fatalf("%+v: want us-east-1 reported and global active\n%s", sum, w.logs.String())
			}
			w.has("region=global: active: ap-south-1: 1 spawn instance(s) pending through stopped")
			if strings.Contains(w.logs.String(), "account-idle REPORT account="+idleAcct+" region=global") || w.describedRole() {
				t.Fatalf("the global scope was planned with a spawn instance live in ap-south-1:\n%s", w.logs.String())
			}
			if it := w.item(lifecycle.ScopeGlobal); it.Lease != nil || it.State != lifecycle.StateActive {
				t.Errorf("global %+v, want ACTIVE and never claimed", it)
			}
			if _, ok, err := w.lease.Get(context.Background(), fs.Tool, "ap-south-1"); err != nil || ok {
				t.Fatalf("ap-south-1 has a lease item (present=%t, %v): the region must be unmarked for this test", ok, err)
			}

			// The head terminates: the global scope is idle from the next
			// run's observation, and due a grace after it.
			head.managed = 0
			mid := w.logs.Len()
			w.run()
			w.clock.add(12 * time.Hour)
			w.run()
			if strings.Contains(w.logs.String()[mid:], "region=global would_delete") {
				t.Fatalf("global planned inside its grace after the head ended:\n%s", w.logs.String()[mid:])
			}
			w.clock.add(13 * time.Hour)
			from := w.logs.Len()
			w.run()
			if !strings.Contains(w.logs.String()[from:], "account-idle REPORT account="+idleAcct+" region=global would_delete=1 kept=0") {
				t.Errorf("global not planned a grace after the head ended:\n%s", w.logs.String()[from:])
			}
		})
	}
}

// A covered region whose lease cannot be read still holds the global scope
// (spawn#1684, kept by spawn#1743): what its item holds cannot be told, and a
// read that fails counts against a teardown. In reap mode the global scope
// is not claimed; the hold lifts once the lease can be read.
func TestAccountIdleUnreadableRegionLeaseHoldsGlobal(t *testing.T) {
	for _, mode := range []string{accountIdleReport, reapDryRun} {
		t.Run(mode, func(t *testing.T) {
			w := twoRegions(t, mode)
			w.markActive("us-east-1", "us-west-2", lifecycle.ScopeGlobal)
			w.unreadable["us-west-2"] = true
			w.run()
			w.clock.add(25 * time.Hour)
			sum := w.run()
			if sum.AccountIdleHeldUnmarked != 1 || sum.AccountIdleReported != 1 {
				t.Fatalf("%+v: want global held and us-east-1 reported\n%s", sum, w.logs.String())
			}
			if !strings.Contains(w.logs.String(), "lease unreadable in 1 of 2 covered regions (the lease of us-west-2 could not be read or updated): "+
				"what is in use there cannot be told, so the global scope is held until it can be read (spawn#1684)") {
				t.Errorf("the hold does not name the unreadable region:\n%s", w.logs.String())
			}
			if mode == reapDryRun {
				if it := w.item(lifecycle.ScopeGlobal); it.Lease != nil || it.State != lifecycle.StateIdle {
					t.Errorf("global %+v: reap claimed a scope held for an unreadable region", it)
				}
				if w.describedRole() {
					t.Error("reap re-read the held global plan's role")
				}
			}
			// It lifts once the lease can be read: in reap mode at once (the
			// held scope was never claimed, so its grace did not restart),
			// in report mode a grace after the held report's release.
			delete(w.unreadable, "us-west-2")
			from := w.logs.Len()
			held := w.run().AccountIdleHeldUnmarked
			w.clock.add(25 * time.Hour)
			held += w.run().AccountIdleHeldUnmarked
			if held != 0 || !strings.Contains(w.logs.String()[from:], "account-idle REPORT account="+idleAcct+" region=global would_delete=1 kept=0") {
				t.Errorf("once us-west-2's lease is readable: held %d, want global reported unheld\n%s", held, w.logs.String()[from:])
			}
		})
	}
}

// stackAccount is a member account answered in-process: one deletable
// spawn-instance role and nothing else, its stacks listing denied when
// denyStacks is set, as the dev account's member role was.
func stackAccount(denyStacks bool) sdkanswer.Func {
	spawnTags := []iamtypes.Tag{{Key: aws.String(libtags.ManagedBy), Value: aws.String("spawn")}, {Key: aws.String("spawn:managed"), Value: aws.String("true")}}
	return func(service, op string, _ any) (any, error) {
		switch service + "." + op {
		case "CloudFormation.DescribeStacks":
			if denyStacks {
				return nil, sdkanswer.Err("AccessDenied")
			}
		case "IAM.ListRoles":
			return &iam.ListRolesOutput{Roles: []iamtypes.Role{{RoleName: aws.String("spawn-instance-abc"), Arn: aws.String(idleRole)}}}, nil
		case "IAM.ListRoleTags":
			return &iam.ListRoleTagsOutput{Tags: spawnTags}, nil
		case "EC2.DescribeRegions":
			return &ec2.DescribeRegionsOutput{Regions: []ec2types.Region{{RegionName: aws.String("us-east-1")}}}, nil
		}
		return nil, nil
	}
}

// useStackAccount plans w's account with pkg/aws's own footprint scan over
// stackAccount, so a denied stacks listing reaches the sweep as it does in
// production.
func (w *idleWorld) useStackAccount(denyStacks bool) {
	c := spawnaws.NewClientFromConfig(sdkanswer.Config("us-east-1", stackAccount(denyStacks)))
	w.acct.footprintFor = func(ctx context.Context, regions []string, _ instancerole.References, now time.Time) idleFootprint {
		rep, gaps := c.AccountFootprintWithGaps(ctx, idleAcct, regions, now)
		return idleFootprint{report: rep, gaps: gaps, deleter: w.deleter}
	}
}

// With the stacks listing denied, every region marked: the global plan is
// held, in report mode labelled with the failed listing, in reap mode not
// run at all (would_delete=0). The region whose listing failed is held too.
func TestAccountIdleStacksAccessDeniedHoldsTheGlobalPlan(t *testing.T) {
	t.Run("report", func(t *testing.T) {
		w := newIdleWorld(t)
		w.useStackAccount(true)
		sum := w.due("us-east-1", lifecycle.ScopeGlobal)
		if sum.AccountIdleHeldIncomplete != 2 || sum.AccountIdleReported != 0 || sum.AccountIdleWouldDelete != 0 {
			t.Fatalf("%+v: want both plans held, none reported\n%s", sum, w.logs.String())
		}
		lines := w.reportLines(lifecycle.ScopeGlobal, 0)
		for _, l := range lines {
			if !strings.Contains(l, "region=global held=true ") {
				t.Errorf("a global line is not labelled held: %s", l)
			}
		}
		for _, want := range []string{
			`region=global held=true reason="the footprint is incomplete, listings failed: us-east-1: cloudformation stacks: `,
			"(listing them needs cloudformation:DescribeStacks and cloudformation:ListStacks)",
			"region=global held=true outcome=would-delete type=AWS::IAM::Role name=spawn-instance-abc",
			"region=global held=true would_delete=1 kept=0",
			`region=us-east-1 held=true reason="the footprint is incomplete`,
		} {
			if !strings.Contains(w.logs.String(), want) {
				t.Errorf("logs lack %q:\n%s", want, w.logs.String())
			}
		}
	})
	t.Run("reap", func(t *testing.T) {
		w := newIdleWorld(t)
		w.setMode(accountIdleReap)
		w.useStackAccount(true)
		sum := w.due("us-east-1", lifecycle.ScopeGlobal)
		if sum.AccountIdleHeldIncomplete != 2 || sum.AccountIdleWouldDelete != 0 || sum.AccountIdleReported != 0 {
			t.Fatalf("%+v: want would_delete=0 and both plans held\n%s", sum, w.logs.String())
		}
		if w.deleter.described != 0 || len(w.reportLines(lifecycle.ScopeGlobal, 0)) != 0 {
			t.Errorf("reap planned a held scope: %d re-reads, lines %q", w.deleter.described, w.reportLines(lifecycle.ScopeGlobal, 0))
		}
		if !strings.Contains(w.logs.String(), "region=global: held: the footprint is incomplete, listings failed: us-east-1: cloudformation stacks:") ||
			!strings.Contains(w.logs.String(), "released, nothing planned or deleted") {
			t.Errorf("the hold is not explained:\n%s", w.logs.String())
		}
		// Released: the grace restarts, as after a report.
		if it := w.item(lifecycle.ScopeGlobal); it.Lease != nil || it.State != lifecycle.StateActive {
			t.Errorf("global after the hold: %+v, want ACTIVE with no lease", it)
		}
	})
}

// Every region marked and the footprint complete: global proceeds as today,
// through the same scan, in both modes.
func TestAccountIdleCompleteFootprintAndMarkedRegionsProceed(t *testing.T) {
	for _, mode := range []string{accountIdleReport, reapDryRun} {
		t.Run(mode, func(t *testing.T) {
			w := newIdleWorld(t)
			w.setMode(mode)
			w.useStackAccount(false)
			sum := w.due("us-east-1", lifecycle.ScopeGlobal)
			if sum.AccountIdleHeldUnmarked+sum.AccountIdleHeldIncomplete != 0 || sum.AccountIdleReported != 2 || sum.AccountIdleWouldDelete != 1 {
				t.Fatalf("%+v: want both scopes reported, the role would-delete\n%s", sum, w.logs.String())
			}
			if strings.Contains(w.logs.String(), "held=true") {
				t.Errorf("a complete plan is labelled held:\n%s", w.logs.String())
			}
			if !strings.Contains(w.logs.String(), "account-idle REPORT account="+idleAcct+" region=global would_delete=1 kept=0") || len(w.deleter.deleted) != 0 {
				t.Errorf("global not reported as before (deleted %v):\n%s", w.deleter.deleted, w.logs.String())
			}
		})
	}
}

// The hold cannot be bypassed: over every combination of the two covered
// regions' leases (marked, never marked, unreadable), the footprint's gaps
// (none, either region, global), the modes (report, reap under dry run, and
// reap, which deletes), and the operated and the self-hosted reaper, the
// global plan runs unheld exactly when no covered region's lease is
// unreadable and the footprint has no gap (a region never marked holds
// nothing, spawn#1743); a held one is never claimed in reap mode, never
// re-read there, never deleted from, and never plans the reaper's own
// removal; and the regions are judged as before: a marked region's plan is
// held only by a gap of its own, and one never marked is never planned.
func TestAccountIdleHoldCannotBeBypassed(t *testing.T) {
	const (
		marked = iota
		unmarked
		unreadable
	)
	stateName := []string{"marked", "unmarked", "unreadable"}
	regions := []string{"us-east-1", "us-west-2"}
	// ran is the summary line of scope's plan run unheld, in mode.
	ran := func(mode, scope string) string {
		if mode == accountIdleReap {
			return "account-idle REAP account=" + idleAcct + " region=" + scope + " deleted="
		}
		return "account-idle REPORT account=" + idleAcct + " region=" + scope + " would_delete="
	}
	planned := func(mode, scope string) string {
		if mode == accountIdleReap {
			return "account-idle REAP account=" + idleAcct + " region=" + scope + " "
		}
		return "account-idle REPORT account=" + idleAcct + " region=" + scope + " "
	}
	sg := "arn:aws:ec2:us-east-1:" + idleAcct + ":security-group/sg-0123456789abcdef0"
	for _, mode := range []string{accountIdleReport, reapDryRun, accountIdleReap} {
		for _, selfHosted := range []bool{false, true} {
			for s1 := marked; s1 <= unreadable; s1++ {
				for s2 := marked; s2 <= unreadable; s2++ {
					for _, gapIn := range []string{"", "us-east-1", "us-west-2", lifecycle.ScopeGlobal} {
						states := []int{s1, s2}
						name := fmt.Sprintf("%s/self=%t/%s,%s/gap=%s", mode, selfHosted, stateName[s1], stateName[s2], gapIn)
						t.Run(name, func(t *testing.T) {
							var w *idleWorld
							var self *selfAWS
							if selfHosted {
								w, self = selfWorld(t)
							} else {
								w = newIdleWorld(t)
							}
							w.r.regions = regions
							w.ec2.regions = regions
							w.setMode(mode)
							if gapIn != "" {
								w.gaps = []spawnaws.FootprintGap{{Region: gapIn, Warning: gapIn + ": cloudformation stacks: AccessDenied"}}
							}
							w.markActive(lifecycle.ScopeGlobal)
							anyUnreadable, nMarked := false, 0
							for i, r := range regions {
								switch states[i] {
								case marked:
									w.markActive(r)
									nMarked++
								case unmarked:
								case unreadable:
									w.markActive(r)
									w.unreadable[r] = true
									anyUnreadable = true
								}
							}
							w.run()
							w.clock.add(25 * time.Hour)
							sum := w.run()
							logs := w.logs.String()

							hold := anyUnreadable || gapIn != ""
							unheld := strings.Contains(logs, ran(mode, lifecycle.ScopeGlobal))
							if unheld == hold {
								t.Fatalf("hold=%t but the global plan ran unheld=%t: %+v\n%s", hold, unheld, sum, logs)
							}
							if self != nil && len(self.writes) != 0 {
								t.Fatalf("the reaper's own removal wrote %v", self.writes)
							}
							deleted := map[string]bool{}
							for _, a := range w.deleter.deleted {
								deleted[a] = true
							}
							switch {
							case mode != accountIdleReap && len(deleted) != 0:
								t.Fatalf("%s deleted %v", mode, w.deleter.deleted)
							case mode == accountIdleReap && deleted[idleRole] == hold:
								t.Fatalf("hold=%t, but the global plan's role deleted=%t (%v)", hold, deleted[idleRole], w.deleter.deleted)
							}
							for i, r := range regions {
								if states[i] == unmarked && strings.Contains(logs, planned(mode, r)) {
									t.Errorf("%s, never marked, was planned:\n%s", r, logs)
								}
							}
							if !hold {
								// Nothing held: every marked scope is
								// reported (or reaped), and the self-hosted
								// reaper plans its removal (a region never
								// marked, and idle, does not stop it).
								got := sum.AccountIdleReported
								if mode == accountIdleReap {
									got = sum.AccountIdleReaped
								}
								if got != 1+nMarked || strings.Contains(logs, "held=true") {
									t.Errorf("an unheld account: %+v, want %d run\n%s", sum, 1+nMarked, logs)
								}
								if selfHosted && sum.SelfRemovalPlanned != 1 {
									t.Errorf("the self-hosted reaper did not plan its removal: %+v\n%s", sum, logs)
								}
								return
							}
							for _, l := range w.reportLines(lifecycle.ScopeGlobal, 0) {
								if mode != accountIdleReport || !strings.Contains(l, "region=global held=true ") {
									t.Errorf("held global line in %s mode: %s", mode, l)
								}
							}
							if mode != accountIdleReport && w.describedRole() {
								t.Error("reap re-read the held global plan's role")
							}
							if mode != accountIdleReport && anyUnreadable {
								if it := w.item(lifecycle.ScopeGlobal); it.Lease != nil || it.State != lifecycle.StateIdle {
									t.Errorf("global %+v: reap claimed a scope held for an unreadable region", it)
								}
							}
							if sum.SelfRemovalPlanned != 0 || strings.Contains(logs, "reaper-selfremoval REPORT") {
								t.Errorf("the self-removal was planned under a held global scope:\n%s", logs)
							}
							for i, r := range regions {
								if states[i] != marked {
									continue
								}
								ranUnheld := strings.Contains(logs, ran(mode, r))
								heldByGap := gapIn == r
								if mode == accountIdleReap && r == "us-east-1" && deleted[sg] == heldByGap {
									t.Errorf("us-east-1 (marked, gap=%q): its group deleted=%t", gapIn, deleted[sg])
								}
								// The self-hosted reaper's own hold (spawn#1655)
								// does not apply: every judged scope came due
								// in the same run.
								if ranUnheld == heldByGap {
									t.Errorf("%s (marked, gap=%q) ran unheld=%t\n%s", r, gapIn, ranUnheld, logs)
								}
							}
						})
					}
				}
			}
		}
	}
}

// The production wiring (newAccount) hands the sweep the footprint's gaps,
// so a denied stack listing reaches the hold.
func TestNewAccountPassesTheFootprintGapsThrough(t *testing.T) {
	a := newAccount(idleAcct, idleAcct, sdkanswer.Config("us-east-1", stackAccount(true)))
	fp := a.footprintFor(context.Background(), []string{"us-east-1"}, instancerole.References{}, time.Date(2026, 12, 3, 0, 0, 0, 0, time.UTC))
	if fp.report == nil || fp.deleter == nil {
		t.Fatalf("footprint %+v: no report or deleter", fp)
	}
	if len(fp.gaps) != 1 || fp.gaps[0].Region != "us-east-1" || !strings.Contains(fp.gaps[0].Warning, "cloudformation stacks") {
		t.Errorf("gaps %+v, want the us-east-1 stack listing", fp.gaps)
	}
}

// A plan that cannot be made is not reported, and the self-hosted reaper's
// removal is not planned without a reported global plan.
func TestAccountIdleUnplannableFootprintIsNotReported(t *testing.T) {
	cases := map[string]struct {
		setup    func(w *idleWorld)
		log      string
		reported int // us-east-1's plan is still made when only global's fails
	}{
		"no footprint":    {func(w *idleWorld) { w.acct.footprintFor = nil }, "idle past the grace, but no footprint could be planned", 0},
		"another account": {func(w *idleWorld) { w.report.Account = "444455556666" }, `the footprint is for account "444455556666"; not reported`, 0},
		"a resource listed twice": {func(w *idleWorld) { w.report.Resources = append(w.report.Resources, w.report.Resources[1]) },
			"region=global: plan: footprint: resource " + idleRole + " listed twice", 1},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			w, f := selfWorld(t)
			tc.setup(w)
			sum := w.due("us-east-1", lifecycle.ScopeGlobal)
			if sum.AccountIdleClaimed != 2 || sum.AccountIdleReported != tc.reported {
				t.Fatalf("%+v\n%s", sum, w.logs.String())
			}
			if !strings.Contains(w.logs.String(), tc.log) {
				t.Errorf("logs lack %q:\n%s", tc.log, w.logs.String())
			}
			if sum.SelfRemovalPlanned != 0 || len(f.writes) != 0 ||
				!strings.Contains(w.logs.String(), "reaper-selfremoval: account="+idleAcct+": not planned: ") {
				t.Errorf("the removal was planned without a reported global plan: %+v\n%s", sum, w.logs.String())
			}
		})
	}
}

// What the sweep deletes is said once, at start, after REAPER_DRY_RUN is
// read: reap deletes; under a dry run it reports; calque's reap needs the
// sweep on.
func TestAccountIdleReapModesAreSaidAtStart(t *testing.T) {
	t.Setenv("REAPER_ACCOUNT_IDLE", "reap")
	t.Setenv("REAPER_CALQUE_IDLE", "reap")
	t.Setenv("REAPER_ACCOUNT_IDLE_REAP_CONFIRMED", "0.180.0")
	t.Setenv("REAPER_CALQUE_IDLE_REAP_CONFIRMED", "0.180.0")
	m, mw := accountIdleModeFromEnv()
	c, cw := calqueIdleModeFromEnv()
	if m != accountIdleReap || c != accountIdleReap || mw != "" || cw != "" {
		t.Fatalf("modes %q, %q (%q, %q)", m, c, mw, cw)
	}
	cases := []struct {
		name          string
		r             reaper
		want, notWant []string
	}{
		{"both reap", reaper{accountIdle: accountIdleReap, calqueIdle: accountIdleReap},
			[]string{"REAPER_ACCOUNT_IDLE=reap: spawn's footprint in an account idle past the grace is deleted",
				"REAPER_CALQUE_IDLE=reap: calque's footprint in an account idle past the grace is deleted"},
			[]string{"DRY_RUN"}},
		{"dry run", reaper{accountIdle: accountIdleReap, calqueIdle: accountIdleReap, dryRun: true},
			[]string{"REAPER_DRY_RUN=true: the account-idle sweep reports and deletes nothing"},
			[]string{"is deleted"}},
		{"calque alone", reaper{accountIdle: accountIdleReport, calqueIdle: accountIdleReap},
			[]string{"REAPER_CALQUE_IDLE=reap: calque's footprint"},
			[]string{"REAPER_ACCOUNT_IDLE=reap"}},
		{"sweep off", reaper{accountIdle: accountIdleOff, calqueIdle: accountIdleReap},
			[]string{"REAPER_CALQUE_IDLE=reap, but the account-idle sweep is off: calque is not reaped"},
			[]string{"is deleted"}},
		{"report", reaper{accountIdle: accountIdleReport, calqueIdle: accountIdleReport}, nil,
			[]string{"account-idle"}},
		{"an unconfirmed reap", reaper{accountIdle: accountIdleReport, calqueIdle: accountIdleReport,
			reapUnconfirmed: []string{"REAP NOT CONFIRMED: REAPER_ACCOUNT_IDLE=reap, but ..."}},
			[]string{"account-idle: REAP NOT CONFIRMED: REAPER_ACCOUNT_IDLE=reap, but ..."},
			[]string{"is deleted"}},
	}
	for _, c := range cases {
		w := newIdleWorld(t)
		c.r.logReapModes()
		for _, want := range c.want {
			if !strings.Contains(w.logs.String(), want) {
				t.Errorf("%s: logs lack %q:\n%s", c.name, want, w.logs.String())
			}
		}
		for _, nw := range c.notWant {
			if strings.Contains(w.logs.String(), nw) {
				t.Errorf("%s: logs have %q:\n%s", c.name, nw, w.logs.String())
			}
		}
	}
}

// spawn#1689: a held plan is counted once, unreadable first (as
// account_idle_held_unmarked, whose name predates spawn#1743), else
// incomplete, and report and reap count the same: in report mode the
// counting no longer waits for reportScope, which returns before it without
// a footprint or for one of another account.
func TestAccountIdleHeldPlanIsCountedOnceInEitherMode(t *testing.T) {
	type counts struct{ unreadable, incomplete int }
	cases := map[string]struct {
		setup func(w *idleWorld)
		want  counts
	}{
		// Global held for both reasons: counted as unreadable only.
		"unreadable and incomplete": {func(w *idleWorld) {
			w.gaps = []spawnaws.FootprintGap{{Region: lifecycle.ScopeGlobal, Warning: "global: iam roles: AccessDenied"}}
		}, counts{1, 0}},
		// No footprint: reportScope returns at once.
		"unreadable, no footprint": {func(w *idleWorld) { w.acct.footprintFor = nil }, counts{1, 0}},
		// Another account's footprint, with a gap in us-east-1: us-east-1
		// and global are held incomplete, though reportScope reports
		// neither (global is counted unreadable).
		"incomplete, another account's footprint": {func(w *idleWorld) {
			w.report.Account = "999999999999"
			w.gaps = []spawnaws.FootprintGap{{Region: "us-east-1", Warning: "us-east-1: cloudformation stacks: AccessDenied"}}
		}, counts{1, 1}},
	}
	for name, c := range cases {
		got := map[string]counts{}
		for _, mode := range []string{accountIdleReport, reapDryRun} {
			w := twoRegions(t, mode)
			c.setup(w)
			w.markActive("us-west-2")
			w.unreadable["us-west-2"] = true
			sum := w.due("us-east-1", lifecycle.ScopeGlobal)
			got[mode] = counts{sum.AccountIdleHeldUnmarked, sum.AccountIdleHeldIncomplete}
			if sum.AccountIdleReported != 0 && name != "unreadable and incomplete" {
				t.Errorf("%s, %s: %d reported, want none\n%s", name, mode, sum.AccountIdleReported, w.logs.String())
			}
		}
		for mode, g := range got {
			if g != c.want {
				t.Errorf("%s, %s: held unreadable=%d incomplete=%d, want %d and %d", name, mode, g.unreadable, g.incomplete, c.want.unreadable, c.want.incomplete)
			}
		}
	}
}
