package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"strings"
	"time"

	"github.com/spore-host/calque/pkg/calquefootprint"
	"github.com/spore-host/libs/footprint"
	"github.com/spore-host/libs/lifecycle"

	fs "github.com/spore-host/spawn/pkg/footprintspawn"
	"github.com/spore-host/spawn/pkg/leasejudge"
	"github.com/spore-host/spawn/pkg/reaperconfig"
	"github.com/spore-host/spawn/pkg/teardown"
)

// The account-idle sweep's reap (spawn#1657): what REAPER_ACCOUNT_IDLE=reap
// and REAPER_CALQUE_IDLE=reap delete, and how each lease ends. accountidle.go
// is the verdict, the claim and the report; this is the rest.
//
// # spawn (REAPER_ACCOUNT_IDLE=reap)
//
// A scope due, claimed, still idle at the re-check after the claim, and not
// held (accountidle.go, Held plans), has its plan run in footprint ModeReap
// under the claimed lease, with pkg/teardown.NewAccountIdle: the deleter
// `spawn teardown` uses, less two types, run in its plan's order (what
// depends on a resource goes first; footprint NewPlan). For each row
// footprint.Execute re-reads the resource and applies the guard
// (footprint.Deletable) to what it reads: spawn's ownership tags, spawn's
// name patterns (pkg/footprintspawn), not spore-host:role=service, not
// permanent=true, not the instance boundary, not user data, not owned by a
// CloudFormation stack, not in use. It then heartbeats the lease (Lease.Step,
// which fails once a creator has marked the scope active since the claim)
// and deletes. pkg/teardown reads the instances again right before it deletes
// an instance profile, a role or a pool queue (spawn#1743), and refuses one a
// live instance holds. A delete that fails is failed, not retried; Execute
// skips what depends on it.
//
// The two types NewAccountIdle does not delete, without an AWS call:
// volumes, and instances. A detached spawn volume may hold the user's data,
// so the plan classes it user data (keepVolume): it is kept for good, with
// teardown.KeepVolumeReason telling the user to delete it by hand or with
// `spawn teardown`, and it does not keep the lease from finishing. An
// instance is refused (left for now): spawn's TTL sweeps end instances, and
// one that is running makes the scope active anyway.
//
// The shared spored-instance-role is deleted only whole, and only when
// teardown owns everything on it (pkg/teardown, "The shared role"): it is
// kept, with the reason, when it carries an inline policy teardown does not
// own (aws.IsSporedRoleInlinePolicyName: the ones spawn's own setup writes,
// not those a --iam-role launch writes), has a managed policy attached that
// teardown does not own (aws.IsSporedRoleManagedPolicyARN:
// AmazonSSMManagedInstanceCore and spawn's /spore-host/spored-* policies,
// not one a user attached), or sits in an instance profile the plan does not
// remove; otherwise its delete deletes its inline policies by name, detaches
// its managed policies (never deleting one: a permanent spored-policy-v<N>
// stays, and its own row says why) and deletes the role. All of that is read
// before the first change, so a refusal changes nothing.
//
// What never goes, whatever the plan says: what Deletable keeps (above);
// spawn-instance-boundary and spore-host/spawn-user-lifecycle, which `spawn
// setup-account --remove` alone removes (pkg/footprintspawn classes them
// permanent, and the member role's DeletePolicy is denied on
// policy/spore-host/spawn-*); a resource of a legacy name or another tool's
// (the name patterns); volumes (above); AMIs, snapshots and the objects in a
// results or staging bucket (not in spawn's footprint; an empty bucket goes
// only after pkg/bucketsweep's grace, as REAPER_EMPTY_BUCKETS deletes it).
//
// The member role is a second rail, not the first: it allows spawn's deletes
// only on resources tagged spawn:managed=true (iam:ResourceTag on a role,
// aws:ResourceTag on an instance profile, the only resource-tag key IAM
// defines for one; or by spawn's policy path and names), and denies DeletePolicy and DeletePolicyVersion on any policy
// tagged spore-host:permanent=true or spore-host:role=service
// (pkg/reaperiam). The guard requires spore-host:managed-by=spawn. Every
// spawn creator writes both tags, so both must hold; a resource with one and
// not the other is kept by the guard or fails AccessDenied, and a failure
// releases the lease. Either way it fails closed.
//
// The lease then ends one of three ways (leaseEnd): finished
// (lifecycle.Lease.Finish deletes the scope's item, and CloseTableIfEmpty
// deletes the region's lifecycle table if no tool's item is left in it) when
// every row ended deleted, gone, or kept for good; released (Lease.Release:
// the scope is ACTIVE again and its grace starts over, so the next teardown
// judges it afresh) when anything was refused, failed, stopped or not run, or
// skipped behind one of those; lost when the heartbeat found the lease taken
// (a creator marked the scope active mid-reap), when there is nothing to give
// back. A plan held, a footprint not planned, or a re-check that found
// activity releases it with nothing deleted, as before. A scope finished has
// no item, so the next run finds it unmarked and skips it until a creator
// marks it again.
//
// The global scope is finished only when calque's turn (below) neither left
// nor deleted anything, and, while REAPER_CALQUE_IDLE is report, only when
// calque has nothing deletable: a finished global scope is never judged again
// until a spawn creator marks it, and what calque left would wait for that,
// as would a spored policy a calque role still holds. When calque deleted
// something in the run, spawn's global plan may have kept what calque's
// resources held (a spored policy still attached to a calque role): on
// spawn's global turn its footprint was read before that delete, and when
// calque's own turn ran first, IAM may still list the role. The lease is
// released, not finished, so the next run plans it again.
//
// # calque (REAPER_CALQUE_IDLE, calque#229, calque#254)
//
// calque launches through spawn's pools, and its activity is part of the
// global verdict (accountVerdict). Its own scope is its one lease item,
// tool#calque#global in us-east-1: the item calque's creators mark
// (calque#253) and `calque teardown --mode reap` claims. Each run judges that
// item on its own (calqueScope), before any of spawn's scopes, whether or
// not spawn's global scope is due, or marked at all:
//
//   - No item: no calque creator has marked it (a calque older than
//     calque#253, or none ran here). It is not judged on its own, and
//     calque's turn comes on spawn's global turn, as before (below).
//   - An item that cannot be read, or observed, counts as active: nothing of
//     calque's is claimed or deleted, and it holds spawn's global scope (the
//     cross-tool hold, below).
//   - Otherwise calque's footprint (calquefootprint.Inventory over every
//     enabled region) is read, and the item observed as spawn's scopes are
//     (lifecycle Observe, conditional on the epoch it read, so a creator
//     that marked in between wins): ACTIVE when a resource is classed
//     active, a listing failed or the footprint could not be read, else
//     IDLE, with idleSince set by the first idle observation since the last
//     activation. So activity the footprint shows restarts calque's grace as
//     a creator's mark does, and, as for spawn's scopes, an active
//     observation takes the lease from a teardown running into it.
//   - The item as observed is judged by the timed rules (pkg/leasejudge):
//     in use (a creator's mark or MarkActive within the hour, a hold, a live
//     lease: a `calque teardown` running), idle for less than the grace, or
//     due.
//
// A due item is calque's turn. It is claimed with ClaimIfUnchanged on
// exactly the item judged, and the grace, so the stored idleSince must be
// past the grace too. Under the claim the footprint is read once more, and
// anything active in it, or a listing that failed, releases the claim. Then,
// under REAPER_CALQUE_IDLE=reap (confirmed, and not a dry run), the plan
// runs in reap mode (reapCalqueClaimed, below) and the lease ends by the same
// rule as spawn's; a finish closes the us-east-1 table if no tool's item is
// left in it. Otherwise (report) calque's rows are logged and the lease
// released: the item is ACTIVE again and its grace starts over, so an idle
// calque is reported once per grace, as spawn is, and a report never leaves
// the item due: a reap switched on after it waits a grace from that release.
//
// So calque's grace counts from the first run that saw calque idle, in an
// account where spawn runs as in one where only calque does, and calque is
// reaped a grace after that. Before calque#254 its item was observed idle
// only on spawn's global turn, so its grace started there: about 48 h
// after calque went quiet when spawn was present, and never in an account
// where spawn's global scope was never marked.
//
// The order. calque's scope is judged, and its turn run, before spawn's
// scopes are: calque's lease has ended before spawn's global lease is
// claimed, so the reaper never holds both, and spawn's footprint, read at
// spawn's first claim, is read after calque's deletes, so a calque role it
// deleted no longer holds spawn's managed policies there. spawn's global
// turn then neither runs calque's turn nor reports calque again in that run;
// it ends its lease by what calque's turn left (as below). Nothing of spawn's
// is planned on calque's behalf: calque's plan is calque's footprint under
// calque's patterns alone (calquefootprint.Patterns), and spawn's footprint
// is not read for it.
//
// The cross-tool hold. calque creates its worker roles with spawn's IAM
// helper, which attaches spawn's spored-baseline-policy (calque
// internal/pool). So calque's item, when it cannot be read or observed or
// is in use, holds spawn's global scope: it is counted active, with the
// reason, as calque's footprint activity counts for every scope. The hold
// is read again in the re-check after spawn's global claim, for a calque
// creator that marked in between.
//
// calque's turn on spawn's global turn (no item). With no calque item at
// this run's read, calque's turn runs only on the global scope's turn, while
// the reaper holds spawn's global lease, after the re-check that found the
// account still idle, only when the global plan is not held, and before
// spawn's global plan: calque's roles hold spawn's managed policies, which
// spawn's plan deletes only once nothing holds them (reapCalque). calque's
// footprint is read afresh. With nothing deletable in it, and still no
// calque lease item, the turn ends there: the lease table is not written for
// a tool that left nothing. Otherwise calque's item is observed idle and
// claimed exactly as observed (ClaimIfUnchanged); one a creator made since
// this run's first read is judged as above, and its grace refuses the turn.
// Under report, calque's rows are logged with spawn's global plan
// (reportCalque) and nothing is written. So an account where neither
// calque's item nor spawn's global scope was ever marked is not reaped:
// nothing would fence a launch there.
//
// The fence. From calque#253, calque's creators mark tool#calque#global
// before every create, submit, scale-up and launch (lifecycle MarkActive:
// global only, no regional calque items). A mark after the observation
// bumps the epoch, so the claim fails; once the claim is made, a creator
// waits for it and then refuses. That fence holds only for users who can
// write the lifecycle table (spawn-user-lifecycle); without it calque is as
// unfenced as spawn is. A calque from before calque#253 marks nothing: then
// no item exists until the turn on spawn's global turn makes one, which is
// claimed at once (grace 0, as lifecycle ClaimIfUnchanged allows a caller
// that has just recorded it idle), and what fences such a launch is reading
// calque's resources: active at the verdict (the global scope's grace, which
// every calque resource's activity restarts, and calque's own rule that a
// resource younger than calquefootprint.Grace is active), at the re-read
// under the claim, and in calque's deleter right before each delete. Only a
// launch that starts after that last read is not seen.
//
// The reap. The plan (calquefootprint.Patterns) runs in ModeReap under
// calque's claimed lease, which footprint.Execute heartbeats (Lease.Step,
// by its token) before each delete, with calquefootprint.NewAccountDeleter,
// which re-reads each queue, instance profile, role and security group
// right before its delete, refuses one in use, and has no S3 deleter:
// calque's S3 objects are left to `calque teardown --bucket`. calque's lease
// ends as spawn's does, by the same rule. On spawn's global turn it ends
// before the global scope's, and the table is closed only after the global
// scope's own finish.
//
// What calque's teardown never deletes: its instances (refused: spawn's
// reaper terminates them by TTL), AMIs and snapshots (user data), what is
// not tagged spore-host:managed-by=calque or is of a legacy name (kept, never
// deleted by name alone), anything tagged permanent=true or role=service, and
// another tool's. calque-nfs-sg's rules in a group that is not calque's are
// revoked only if the member role may (it may not): that delete fails, and
// the group stays.
//
// # Fail-safe
//
// Every read that fails counts as activity or holds the plan; every delete
// is preceded by a re-check and a heartbeat; a step that fails leaves the
// lease released, so the account is judged again after the grace. Neither
// switch turns on the other tool's deletion. REAPER_DRY_RUN=true wins over
// both: the sweep reports. GuardTeardown refuses the infra account and an
// unidentified one before any read. A deploy does not carry a reap set
// before reap deleted (pkg/reaperdeploy refuseCarriedReap; the SAM
// Makefile's merge_deploy_params.py), and the reaper does not trust that it
// did: each switch's reap runs as report, said at start and with each
// account's lines (REAP NOT CONFIRMED), unless its confirmation is set
// (REAPER_ACCOUNT_IDLE_REAP_CONFIRMED, REAPER_CALQUE_IDLE_REAP_CONFIRMED;
// reaperconfig.ConfirmedMode), which only a deploy that asks for reap writes.
// So a code-only deploy of this reaper onto a function that still has a reap
// from before spawn#1657 deletes nothing.

// parseCalqueIdle maps REAPER_CALQUE_IDLE onto calque's mode: reap, or report
// for anything else (unset, off, unrecognised). calque has no off of its own:
// REAPER_ACCOUNT_IDLE=off turns the whole sweep off, calque's report with it.
func parseCalqueIdle(v string) string {
	if m, ok := reaperconfig.ParseMode(v); ok && m == accountIdleReap {
		return accountIdleReap
	}
	return accountIdleReport
}

// calqueIdleModeFromEnv reads REAPER_CALQUE_IDLE as the reaper runs it: a
// reap only when REAPER_CALQUE_IDLE_REAP_CONFIRMED confirms it
// (calqueReapSwitch), with the warning for one that does not.
func calqueIdleModeFromEnv() (mode, unconfirmed string) {
	return calqueReapSwitch.confirmed(parseCalqueIdle(os.Getenv("REAPER_CALQUE_IDLE")),
		os.Getenv("REAPER_CALQUE_IDLE_REAP_CONFIRMED"))
}

// reapSwitch is a switch whose reap deletes, the variable that confirms it,
// and how a deploy confirms it.
type reapSwitch struct{ env, confirmEnv, how string }

var (
	spawnReapSwitch = reapSwitch{"REAPER_ACCOUNT_IDLE", reaperconfig.EnvAccountIdleReapConfirmed,
		"`spawn reaper deploy --account-idle reap`, or `make deploy ACCOUNT_IDLE=reap`"}
	calqueReapSwitch = reapSwitch{"REAPER_CALQUE_IDLE", reaperconfig.EnvCalqueIdleReapConfirmed,
		"`make deploy CALQUE_IDLE=reap`"}
)

// confirmed is mode as the reaper runs it (reaperconfig.ConfirmedMode): a
// reap whose confirmation does not confirm it runs as report, and
// unconfirmed is the warning that says so ("" for none). Before spawn#1657 a
// reap only reported, so a reaper may carry one from a deploy that never
// meant it to delete; a code-only deploy of this reaper onto it must not
// start deleting.
func (s reapSwitch) confirmed(mode, confirmation string) (string, string) {
	if got := reaperconfig.ConfirmedMode(mode, confirmation); got == mode {
		return mode, ""
	}
	set := "unset"
	if strings.TrimSpace(confirmation) != "" {
		set = fmt.Sprintf("%q, which confirms nothing", confirmation)
	}
	return accountIdleReport, fmt.Sprintf("REAP NOT CONFIRMED: %s=reap, but %s is %s, so this reaper runs it as "+
		"report and deletes nothing (spawn#1657). Before spawn#1657 reap only reported; only a deploy that asks "+
		"for reap confirms it: %s", s.env, s.confirmEnv, set, s.how)
}

// spawnReaps reports whether the sweep deletes spawn's footprint: reap asked
// for, and not a dry run.
func (r *reaper) spawnReaps() bool { return r.accountIdle == accountIdleReap && !r.dryRun }

// calqueReaps reports whether the sweep deletes calque's footprint: calque's
// reap asked for, the sweep on, and not a dry run.
func (r *reaper) calqueReaps() bool {
	on := r.accountIdle == accountIdleReport || r.accountIdle == accountIdleReap
	return on && r.calqueIdle == accountIdleReap && !r.dryRun
}

// logReapModes says, once at start, what the sweep will delete, and which
// reap it runs as report for want of a confirmation.
func (r *reaper) logReapModes() {
	for _, w := range r.reapUnconfirmed {
		log.Printf("account-idle: %s", w)
	}
	switch {
	case (r.accountIdle == accountIdleReap || r.calqueIdle == accountIdleReap) && r.dryRun:
		log.Printf("account-idle: REAPER_DRY_RUN=true: the account-idle sweep reports and deletes nothing (REAPER_ACCOUNT_IDLE=%s, REAPER_CALQUE_IDLE=%s)", r.accountIdle, r.calqueIdle)
	case r.calqueIdle == accountIdleReap && !r.calqueReaps():
		log.Printf("account-idle: REAPER_CALQUE_IDLE=reap, but the account-idle sweep is off: calque is not reaped")
	}
	if r.spawnReaps() {
		log.Printf("account-idle: REAPER_ACCOUNT_IDLE=reap: spawn's footprint in an account idle past the grace is deleted (spawn#1657)")
	}
	if r.calqueReaps() {
		log.Printf("account-idle: REAPER_CALQUE_IDLE=reap: calque's footprint in an account idle past the grace is deleted (calque#229)")
	}
}

// leaseEnd is how a claimed lease ends.
type leaseEnd int

const (
	// endRelease: Lease.Release; the scope is ACTIVE again and its grace
	// starts over.
	endRelease leaseEnd = iota
	// endFinish: Lease.Finish deletes the item; then the table is closed if
	// empty.
	endFinish
	// endLost: the lease was taken from the sweep mid-reap; nothing to give
	// back.
	endLost
)

func (e leaseEnd) String() string {
	switch e {
	case endFinish:
		return "finish"
	case endLost:
		return "lost"
	}
	return "release"
}

// reapTally is what one reap did, row by row.
type reapTally struct {
	deleted, gone, kept, refused, skipped, failed, stopped int
	// leftForNow counts the rows a later teardown may remove: refused,
	// failed, stopped, not run, and skipped behind one of those
	// (skippedLeft). A row kept for good (Deletable's ownership, name,
	// role=service, permanent, user data or stack rule) and what is skipped
	// behind it only is not.
	leftForNow, skippedLeft int
}

// keptForGood is how many rows a later teardown leaves as well: kept, and
// skipped behind a kept row only.
func (t reapTally) keptForGood() int { return t.kept + t.skipped - t.skippedLeft }

// tallyOf counts res, a run of plan. Skipped rows are left for now when any
// step they wait on was left for now, followed through the plan's order
// (footprint Step.Then names later steps only).
func tallyOf(plan *footprint.Plan, res *footprint.Result) reapTally {
	var t reapTally
	tainted := make([]bool, len(res.Actions))
	for i, a := range res.Actions {
		left := false
		switch a.Outcome {
		case footprint.OutcomeDeleted:
			t.deleted++
		case footprint.OutcomeGone:
			t.gone++
		case footprint.OutcomeKept:
			t.kept++
		case footprint.OutcomeSkipped:
			t.skipped++
			if left = tainted[i]; left {
				t.skippedLeft++
			}
		case footprint.OutcomeRefused:
			t.refused++
			left = true
		case footprint.OutcomeFailed:
			t.failed++
			left = true
		case footprint.OutcomeStopped:
			t.stopped++
			left = true
		default: // not-run, and anything this build does not know
			left = true
		}
		if left {
			t.leftForNow++
			if i < len(plan.Steps) {
				for _, j := range plan.Steps[i].Then {
					if j >= 0 && j < len(tainted) {
						tainted[j] = true
					}
				}
			}
		}
	}
	return t
}

// failures are the rows that failed, and the one stopped by a heartbeat that
// failed for any reason but the lease's loss: losing it to a creator's mark
// is the fence working, not an error.
func (t reapTally) failures(end leaseEnd) int {
	if end == endLost {
		return t.failed
	}
	return t.failed + t.stopped
}

// endOf is how a lease that ran a reap ends: lost when the heartbeat found it
// gone, else finished only when nothing is left for now.
func endOf(t reapTally, execErr error) leaseEnd {
	switch {
	case errors.Is(execErr, lifecycle.ErrLeaseLost):
		return endLost
	case t.leftForNow > 0:
		return endRelease
	}
	return endFinish
}

// scopeResources are the rows of rep in scope: the region's, or for the global
// scope the account-wide ones, with spawn's volumes kept (keepVolume).
func scopeResources(rep *footprint.Report, scope string) []footprint.Resource {
	var rs []footprint.Resource
	for _, res := range rep.Resources {
		if res.Region == scope || (scope == lifecycle.ScopeGlobal && res.Region == fs.RegionGlobal) {
			rs = append(rs, keepVolume(res))
		}
	}
	return rs
}

// keepVolume plans a volume that spawn's footprint classes litter or residue
// (one that is detached) as user data, which every teardown keeps: it may
// hold a user's data, and the reaper never deletes a volume
// (teardown.KeepVolumeReason). The row says so, in report mode as in reap
// mode. `spawn teardown`, which a user runs, still deletes one. Any other
// row is returned as it is.
func keepVolume(res footprint.Resource) footprint.Resource {
	if res.Type != fs.TypeVolume || (res.Class != footprint.ClassLitter && res.Class != footprint.ClassResidue) {
		return res
	}
	res.Class = footprint.ClassUserData
	var why string
	res.Deletable, why = fs.Deletable(res)
	res.Reason = why + " (" + string(footprint.ClassUserData) + ": " + teardown.KeepVolumeReason + ")"
	return res
}

// reapScope runs scope's plan in reap mode, under the claimed lease, and logs
// every row (`account-idle DELETED ...` for a row deleted, `account-idle REAP
// ... outcome=...` for the rest) and a summary line. It reports whether the plan was run unheld,
// and how the lease is to end.
func (r *reaper) reapScope(ctx context.Context, acct account, scope string, fp *idleFootprint, lease *lifecycle.Lease, h planHold, sum *Summary) (bool, leaseEnd) {
	if fp == nil || fp.report == nil || fp.reaper == nil {
		log.Printf("account-idle: account=%s region=%s: idle past the grace, but no footprint could be planned", acct.accountID, scope)
		return false, endRelease
	}
	rep := fp.report
	if rep.Account != acct.accountID {
		// The plan is for one account, and the deleter refuses any other.
		log.Printf("account-idle: account=%s region=%s: the footprint is for account %q; not reaped", acct.accountID, scope, rep.Account)
		return false, endRelease
	}
	if !h.none() {
		// Counted by the caller, once, before this is called.
		log.Printf("account-idle: account=%s region=%s: held: %s; released, nothing planned or deleted", acct.accountID, scope, h)
		return false, endRelease
	}
	for _, w := range rep.Warnings {
		log.Printf("account-idle REAP account=%s region=%s warning=%q", acct.accountID, scope, w)
	}
	plan, err := footprint.NewPlan(fs.Tool, fs.Patterns, scopeResources(rep, scope))
	if err != nil {
		log.Printf("account-idle: account=%s region=%s: plan: %v", acct.accountID, scope, err)
		return false, endRelease
	}
	res, err := footprint.Execute(ctx, plan, footprint.ModeReap, fp.reaper, lease)
	if res == nil {
		log.Printf("account-idle: account=%s region=%s: execute: %v", acct.accountID, scope, err)
		return false, endRelease
	}
	for _, a := range res.Actions {
		if a.Outcome == footprint.OutcomeDeleted {
			// DELETED leads the line, as every sweep's deletion does: what
			// pkg/reaperdeploy's idleness counts as work (ActionSentinels).
			log.Printf("account-idle DELETED account=%s region=%s type=%s name=%s arn=%s",
				acct.accountID, scope, a.Type, a.Name, a.ARN)
			continue
		}
		log.Printf("account-idle REAP account=%s region=%s outcome=%s type=%s name=%s arn=%s reason=%q",
			acct.accountID, scope, a.Outcome, a.Type, a.Name, a.ARN, actionWhy(a))
	}
	t := tallyOf(plan, res)
	end := endOf(t, err)
	failed := t.failures(end)
	log.Printf("account-idle REAP account=%s region=%s deleted=%d gone=%d kept=%d refused=%d skipped=%d failed=%d left_for_now=%d lease=%s",
		acct.accountID, scope, t.deleted, t.gone, t.kept, t.refused, t.skipped, failed, t.leftForNow, end)
	if end == endLost {
		log.Printf("account-idle: account=%s region=%s: the lease was lost mid-reap (a creator marked the scope active); the rest was not deleted", acct.accountID, scope)
	}
	sum.AccountIdleReaped++
	sum.AccountIdleDeleted += t.deleted
	sum.AccountIdleKept += t.keptForGood()
	sum.AccountIdleLeftForNow += t.leftForNow
	sum.AccountIdleFailed += failed
	if failed > 0 {
		sum.Errors++
	}
	return true, end
}

// actionWhy is the reason logged for a row: its error, if it failed.
func actionWhy(a footprint.Action) string {
	if a.Err != nil {
		return a.Err.Error()
	}
	return a.Reason
}

// endFresh is a context for giving a lease back that outlives the run's: a
// lease left claimed would hold the scope for the stale bound (20 min).
func endFresh(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
}

// endLease ends a lease the reap ran under. tableRegion is where the item's
// table is: the scope's region, or the control region for the global scope.
// closeTable is false for a lease whose table another of the account's
// leases still uses this run (calque's global, ended before spawn's).
func (r *reaper) endLease(ctx context.Context, acct account, tool, scope string, lease *lifecycle.Lease, end leaseEnd, closeTable bool, sum *Summary) {
	ectx, cancel := endFresh(ctx)
	defer cancel()
	who := ""
	if tool != string(fs.Tool) {
		who = " tool=" + tool
	}
	switch end {
	case endLost:
		return
	case endRelease:
		if err := lease.Release(ectx); err != nil {
			log.Printf("account-idle:%s account=%s region=%s: release the lease: %v", who, acct.accountID, scope, err)
		}
		return
	}
	if err := lease.Finish(ectx); err != nil {
		log.Printf("account-idle:%s account=%s region=%s: finish the lease: %v; it goes stale and the scope is judged again", who, acct.accountID, scope, err)
		return
	}
	if tool == string(calquefootprint.Tool) {
		sum.CalqueIdleFinished++
	} else {
		sum.AccountIdleFinished++
	}
	tableRegion := scope
	if scope == lifecycle.ScopeGlobal {
		tableRegion = leaseControlRegion
	}
	if !closeTable {
		log.Printf("account-idle:%s account=%s region=%s: finished: the lease item is deleted", who, acct.accountID, scope)
		return
	}
	closed, err := acct.lease.CloseTableIfEmpty(ectx, tableRegion)
	switch {
	case err != nil:
		log.Printf("account-idle:%s account=%s region=%s: finished: the lease item is deleted; closing the lifecycle table in %s failed: %v", who, acct.accountID, scope, tableRegion, err)
	case closed:
		log.Printf("account-idle:%s account=%s region=%s: finished: the lease item is deleted, and the lifecycle table in %s with it (no tool's item was left)", who, acct.accountID, scope, tableRegion)
	default:
		log.Printf("account-idle:%s account=%s region=%s: finished: the lease item is deleted; the lifecycle table in %s stays (an item is left in it)", who, acct.accountID, scope, tableRegion)
	}
}

// reapCalque is calque's turn on spawn's global turn (see calque above), for
// an account in which calqueScope found no calque item: its teardown, under
// its own lease, while the sweep holds spawn's global one. It returns what it
// left for a later teardown ("" for nothing), and how many resources it
// deleted: either keeps spawn's global lease from being finished.
func (r *reaper) reapCalque(ctx context.Context, acct account, grace time.Duration, now time.Time, sum *Summary) (string, int) {
	left := func(format string, a ...any) (string, int) {
		why := fmt.Sprintf(format, a...)
		log.Printf("account-idle: account=%s tool=calque: %s", acct.accountID, why)
		return "calque: " + why, 0
	}
	if acct.calqueFor == nil || acct.calqueReaperFor == nil {
		return left("no way to read or delete calque's footprint here; not reaped")
	}
	fp, err := acct.calqueFor(ctx, now)
	if err != nil || fp == nil || fp.Report == nil {
		return left("footprint not read: %v; not reaped", err)
	}
	if len(fp.Incomplete) > 0 {
		return left("footprint incomplete, listings failed: %s; not reaped", strings.Join(fp.Incomplete, ", "))
	}
	deletable := calqueDeletable(fp)
	tool := calquefootprint.Tool
	_, exists, err := acct.lease.Get(ctx, tool, lifecycle.ScopeGlobal)
	if err != nil {
		return left("lease unreadable (%s): %v; not reaped", classifyScanError(err), err)
	}
	if deletable == 0 && !exists {
		log.Printf("account-idle: account=%s tool=calque: nothing to reap (%d resource(s), none calque's to delete); its lease is not written",
			acct.accountID, len(fp.Report.Resources))
		return "", 0
	}
	observed, _, err := acct.lease.Observe(ctx, tool, lifecycle.ScopeGlobal, false)
	if err != nil {
		return left("lease unavailable, observe failed (%s): %v; not reaped", classifyScanError(err), err)
	}
	if why := leasejudge.WhyInUse(acct.lease, observed); why != "" {
		return left("in use by its lease: %s; not reaped", why)
	}
	claimGrace := time.Duration(0)
	if exists {
		// An item that was there before this run: idle for the grace by its
		// own record, as spawn's scopes are judged.
		if idle := leasejudge.IdleFor(acct.lease, observed, now); idle < grace {
			return left("its lease has been idle for %s of the %s grace; not reaped", idle.Round(time.Minute), grace)
		}
		claimGrace = grace
	}
	lease, err := acct.lease.ClaimIfUnchanged(ctx, tool, lifecycle.ScopeGlobal, claimGrace, lifecycle.ExpectOf(observed, true))
	if err != nil {
		return left("not claimed: %v", err)
	}
	sum.CalqueIdleClaimed++
	end, turn, deleted := r.reapCalqueClaimed(ctx, acct, lease, now, sum)
	r.endLease(ctx, acct, string(tool), lifecycle.ScopeGlobal, lease, end, false, sum)
	return turn, deleted
}

// reapCalqueClaimed runs calque's plan once its lease is claimed, and says
// how the lease ends, what it left ("" for nothing) and how many resources
// it deleted.
func (r *reaper) reapCalqueClaimed(ctx context.Context, acct account, lease *lifecycle.Lease, now time.Time, sum *Summary) (leaseEnd, string, int) {
	left := func(format string, a ...any) (leaseEnd, string, int) {
		why := fmt.Sprintf(format, a...)
		log.Printf("account-idle: account=%s tool=calque: %s", acct.accountID, why)
		return endRelease, "calque: " + why, 0
	}
	// Read again now that calque's lease is held: what started since the
	// verdict releases it.
	fp, err := acct.calqueFor(ctx, now)
	if err != nil || fp == nil || fp.Report == nil {
		return left("footprint not read after the claim: %v; released", err)
	}
	if why := calqueActiveIn(fp); why != "" {
		return left("active again after the claim (%s); released", why)
	}
	deleter, err := acct.calqueReaperFor(ctx, now)
	if err != nil {
		return left("no deleter: %v; released", err)
	}
	plan, err := footprint.NewPlan(calquefootprint.Tool, calquefootprint.Patterns(), fp.Report.Resources)
	if err != nil {
		return left("plan: %v; released", err)
	}
	res, err := footprint.Execute(ctx, plan, footprint.ModeReap, deleter, lease)
	if res == nil {
		return left("execute: %v; released", err)
	}
	for i, a := range res.Actions {
		region := plan.Steps[i].Resource.Region
		if a.Outcome == footprint.OutcomeDeleted {
			log.Printf("account-idle DELETED tool=calque account=%s region=%s type=%s name=%s arn=%s",
				acct.accountID, region, a.Type, a.Name, a.ARN)
			continue
		}
		log.Printf("account-idle REAP tool=calque account=%s region=%s outcome=%s type=%s name=%s arn=%s reason=%q",
			acct.accountID, region, a.Outcome, a.Type, a.Name, a.ARN, actionWhy(a))
	}
	t := tallyOf(plan, res)
	end := endOf(t, err)
	failed := t.failures(end)
	log.Printf("account-idle REAP tool=calque account=%s deleted=%d gone=%d kept=%d refused=%d skipped=%d failed=%d left_for_now=%d lease=%s",
		acct.accountID, t.deleted, t.gone, t.kept, t.refused, t.skipped, failed, t.leftForNow, end)
	sum.CalqueIdleReaped++
	sum.CalqueIdleDeleted += t.deleted
	sum.CalqueIdleLeftForNow += t.leftForNow
	sum.CalqueIdleFailed += failed
	if failed > 0 {
		sum.Errors++
	}
	switch end {
	case endLost:
		log.Printf("account-idle: account=%s tool=calque: the lease was lost mid-reap (a hold or another teardown took it); the rest was not deleted", acct.accountID)
		return end, "calque: its lease was lost mid-reap", t.deleted
	case endRelease:
		return end, fmt.Sprintf("calque: %d of its resources are left for now", t.leftForNow), t.deleted
	}
	return end, "", t.deleted
}

// calqueJudgment is calque's scope as one run judged it on its own item
// (calqueScope; see calque above).
type calqueJudgment struct {
	// judged: calque's item was there, or could not be read, at this run's
	// read. spawn's global turn then neither runs calque's turn nor reports
	// calque in this run.
	judged bool
	// hold is why calque's item holds spawn's global scope ("" for none):
	// it could not be read or observed, or it is in use.
	hold string
	// read: calque's footprint was read, and footprint is why it made calque
	// active ("" for idle), the latest reading this run. The verdict uses it
	// rather than reading the footprint again.
	read      bool
	footprint string
	// left is what calque leaves for a later teardown ("" for nothing), and
	// deleted how many resources its turn deleted: spawn's global lease ends
	// by both, as by reapCalque's.
	left    string
	deleted int
}

// calqueScope judges calque's scope on its own lease item, and runs calque's
// turn when it is due (see calque above). It is run once per account and
// run, before spawn's scopes are judged.
func (r *reaper) calqueScope(ctx context.Context, acct account, grace time.Duration, now time.Time, sum *Summary) calqueJudgment {
	var j calqueJudgment
	if acct.calqueFor == nil {
		return j
	}
	say := func(format string, a ...any) string {
		why := fmt.Sprintf(format, a...)
		log.Printf("account-idle: account=%s tool=calque: %s", acct.accountID, why)
		return why
	}
	tool := calquefootprint.Tool
	_, exists, err := acct.lease.Get(ctx, tool, lifecycle.ScopeGlobal)
	switch {
	case err != nil:
		sum.CalqueIdleLeaseUnavailable++
		j.judged = true
		j.hold = fmt.Sprintf("its lease could not be read (%s): %v", classifyScanError(err), err)
		j.left = "calque: " + say("lease unavailable (%s): %v; counted active, nothing claimed", classifyScanError(err), err)
		return j
	case !exists:
		// No calque creator has marked it: calque's turn is on spawn's
		// global turn (reapCalque, reportCalque).
		return j
	}
	j.judged = true
	fp, active := readCalque(ctx, acct, now)
	j.read, j.footprint = true, active
	// The signals' verdict, recorded as spawn's are: an active one restarts
	// calque's grace, an idle one sets idleSince once.
	observed, _, err := acct.lease.Observe(ctx, tool, lifecycle.ScopeGlobal, active != "")
	if err != nil {
		sum.CalqueIdleLeaseUnavailable++
		j.hold = fmt.Sprintf("its lease could not be observed (%s): %v", classifyScanError(err), err)
		j.left = "calque: " + say("lease unavailable, observe failed (%s): %v; counted active, nothing claimed", classifyScanError(err), err)
		return j
	}
	if active != "" {
		sum.CalqueIdleActive++
		j.left = "calque: " + say("active: %s", active)
		return j
	}
	if why := leasejudge.WhyInUse(acct.lease, observed); why != "" {
		sum.CalqueIdleActive++
		j.hold = "its lease is in use: " + why
		j.left = "calque: " + say("in use by its lease: %s; not reaped", why)
		return j
	}
	if idle := leasejudge.IdleFor(acct.lease, observed, now); idle < grace {
		sum.CalqueIdleWaiting++
		why := say("its lease has been idle for %s of the %s grace; not reaped", idle.Round(time.Minute), grace)
		if calqueDeletable(fp) > 0 {
			j.left = "calque: " + why
		}
		return j
	}
	// Due: claimed exactly as judged, and with the grace, so the stored
	// idleSince, which every activation removes, must be past it too.
	lease, err := acct.lease.ClaimIfUnchanged(ctx, tool, lifecycle.ScopeGlobal, grace, lifecycle.ExpectOf(observed, true))
	if err != nil {
		j.left = "calque: " + say("not claimed: %v", err)
		return j
	}
	sum.CalqueIdleClaimed++
	// The turn read the footprint again, and a reap changed it: the verdict
	// reads it afresh.
	j.read, j.footprint = false, ""
	if r.calqueReaps() {
		var end leaseEnd
		end, j.left, j.deleted = r.reapCalqueClaimed(ctx, acct, lease, now, sum)
		// The table may close: no lease of spawn's is held in it now, and
		// CloseTableIfEmpty keeps it while any tool's item is left.
		r.endLease(ctx, acct, string(tool), lifecycle.ScopeGlobal, lease, end, true, sum)
		return j
	}
	j.left = r.reportCalqueClaimed(ctx, acct, now, sum)
	// Report: the lease goes back, ACTIVE, and calque's grace starts over.
	r.endLease(ctx, acct, string(tool), lifecycle.ScopeGlobal, lease, endRelease, false, sum)
	return j
}

// reportCalqueClaimed is calque's turn in report mode, once its lease is
// claimed: the footprint read again, and its rows logged unless anything in
// it is active. It deletes nothing, and returns what calque leaves for a
// later teardown ("" for nothing).
func (r *reaper) reportCalqueClaimed(ctx context.Context, acct account, now time.Time, sum *Summary) string {
	fp, active := readCalque(ctx, acct, now)
	if active != "" {
		log.Printf("account-idle: account=%s tool=calque: active again after the claim (%s); released", acct.accountID, active)
		return "calque: active again after the claim (" + active + ")"
	}
	would := logCalqueReport(acct, fp)
	sum.CalqueIdleReported++
	sum.CalqueIdleWouldDelete += would
	return calqueReportLeft(would)
}

// calqueItemHold is why calque's item holds spawn's global scope now (""
// for none): it cannot be read, or it is in use. A missing item holds
// nothing.
func calqueItemHold(ctx context.Context, acct account) string {
	if acct.calqueFor == nil {
		return ""
	}
	it, exists, err := acct.lease.Get(ctx, calquefootprint.Tool, lifecycle.ScopeGlobal)
	switch {
	case err != nil:
		return fmt.Sprintf("its lease could not be read (%s): %v", classifyScanError(err), err)
	case !exists:
		return ""
	}
	if why := leasejudge.WhyInUse(acct.lease, it); why != "" {
		return "its lease is in use: " + why
	}
	return ""
}

// calqueDeletable is how many of fp's rows are deletable; none for a
// footprint not read.
func calqueDeletable(fp *calquefootprint.Footprint) int {
	n := 0
	if fp == nil || fp.Report == nil {
		return n
	}
	for _, res := range fp.Report.Resources {
		if res.Deletable {
			n++
		}
	}
	return n
}
