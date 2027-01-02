package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	ec2types "github.com/aws/aws-sdk-go-v2/service/ec2/types"
	"github.com/spore-host/calque/pkg/calquefootprint"
	"github.com/spore-host/libs/footprint"
	"github.com/spore-host/libs/lifecycle"

	fs "github.com/spore-host/spawn/pkg/footprintspawn"
	"github.com/spore-host/spawn/pkg/instancerole"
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
// policy/spore-host/spawn-*); a resource not tagged
// spore-host:managed-by=spawn (found by its name or the legacy spawn:managed
// tag alone, foreign since spawn#1658) or another tool's; volumes (above); AMIs, snapshots and the objects in a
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
//   - An item that cannot be read counts as calque active, and so does one
//     in use as read, by the timed rules (pkg/leasejudge): a creator's mark
//     or MarkActive within the hour, a hold, a live lease (a `calque
//     teardown` running). Nothing else is read for it, calque's footprint
//     included, and nothing is written: no observation takes a running
//     teardown's lease.
//   - Otherwise calque's activity is read: its footprint
//     (calquefootprint.Inventory over every enabled region), and its
//     workers, the live instances in every enabled region under one of the
//     instance profiles the footprint lists, 200 profiles to a query
//     (calqueWorkers: the footprint lists only instances tagged
//     calque:managed=true, which a worker scaled up before calque#227 is
//     not).
//   - A reading that finds calque active, and one not made whole (a
//     footprint not read whole, workers not listed: counted active, as
//     calque's own listings fail on what a teardown deletes), restart
//     calque's grace, as a creator's mark does: the item is recorded ACTIVE,
//     its idleSince removed, on the item as this run read it, before its
//     footprint (lifecycle ActivateIfUnchanged, activateCalque). That write
//     takes no lease and never removes a live one: an item changed since
//     the read (a `calque teardown` that claimed it while the reaper read, a
//     creator's mark) is left as it is, and calque counts in use for the
//     run; one whose write fails counts as calque active too.
//   - A reading made whole that finds calque idle is recorded as spawn's
//     scopes' are (an idle lifecycle ObserveDetail, conditional on the epoch
//     it read, so a creator that marked in between wins, and leaving a
//     leased or marked item alone): IDLE, with idleSince set by the first
//     idle observation since the last activation. An observation that made
//     the item again (a calque teardown finished it since the read) is
//     undone, the table too if it made that (undoCalqueObservation), and
//     nothing is claimed; but only an item exactly as that observation
//     makes it, with no epoch, pulse, mark or hold. The observation reads
//     the item back after its write, so a creator that marked in between is
//     in what it returns, and that item is left, the creator's fence. An
//     item left so, and an observation that fails, count as calque active.
//   - The item as observed is judged by the timed rules: in use (an idle
//     observation leaves a leased or marked item alone), idle for less than
//     the grace, or due.
//
// A due item is calque's turn. Under REAPER_CALQUE_IDLE=reap (confirmed, and
// not a dry run) it is claimed with ClaimIfUnchanged on exactly the item
// judged, and the grace, so the stored idleSince must be past the grace too;
// with no way to delete calque's footprint (no deleter) it is not claimed.
// A claim that fails is counted (Summary.CalqueIdleNotClaimed, spawn#1786):
// a refusal (the item changed since its judgment) is the fence working, and
// any other failure is an error too (Summary.Errors), as a grace that
// cannot be restarted is. Under the claim the footprint and the workers are
// read once more, and anything active in them, or a listing that failed,
// releases the claim (Summary.CalqueIdleReleased). Either leaves calque's
// resources for a later run. Then the plan runs in reap mode
// (reapCalqueClaimed, below) and the lease ends by the same rule as
// spawn's; a finish closes the us-east-1 table if no tool's item is left in
// it. Otherwise (report) no lease is taken: calque's rows, as this run read
// them, are logged, and its grace restarts (restartCalqueGrace), on the
// item as read again then (lifecycle ActivateIfUnchanged, which takes no
// lease): an item in use, changed or gone since is left as it is. So an
// idle calque is reported once per grace, as spawn is, and a report never
// leaves the item due: a reap
// switched on after it waits a grace from the report. A grace whose write
// fails is an error (Summary.Errors), and the next run reports again;
// nothing is left claimed.
//
// So calque's grace counts from the first run that saw calque idle, in an
// account where spawn runs as in one where only calque does, and calque is
// reaped a grace after that. Before calque#254 its item was observed idle
// only on spawn's global turn, so its grace started there: about 48 h
// after calque went quiet when spawn was present, and never in an account
// where spawn's global scope was never marked.
//
// What calque's turn reads of the account. Only calque's own signals: not
// spawn's infra sweeps, pipelines and schedules, spawn's pool queues or
// FSx, which calque does not use (it launches through spawn/pkg/aws and
// taskcohort, mounts EFS, and keeps its own queues), and not spawn's
// instances as such: calque's workers are what of them is calque's, read
// by tag (the footprint) and by instance profile (calqueWorkers).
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
// internal/pool). calque's activity as its scope was judged (its item in use
// or unreadable included) counts for every one of spawn's scopes, the global
// one with them, and calque's item is read again (calqueItemHold), for a
// calque creator that marked in between: in the re-check after spawn's
// global claim; after calque's turn on spawn's global turn (no item, below),
// where a hold releases the lease as the re-check does; and right before
// each delete of spawn's global plan (calqueHoldDeleter, spawn#1785), where
// a hold refuses that delete and every later one as in use, and the lease
// is released. What was deleted before a creator marked stays deleted. A
// mark made after the last read before a delete is not seen by it, and is
// left to pkg/teardown's own re-check of that delete.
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
// `spawn reaper deploy` accepts exactly the values this recognises
// (reaperconfig.ParseCalqueMode, #1761).
func parseCalqueIdle(v string) string {
	if m, ok := reaperconfig.ParseCalqueMode(v); ok {
		return m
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
// how a deploy confirms it, and the issue from which its reap deletes.
type reapSwitch struct{ env, confirmEnv, how, since string }

var (
	spawnReapSwitch = reapSwitch{"REAPER_ACCOUNT_IDLE", reaperconfig.EnvAccountIdleReapConfirmed,
		"`spawn reaper deploy --account-idle reap`, or `make deploy ACCOUNT_IDLE=reap`", "spawn#1657"}
	calqueReapSwitch = reapSwitch{"REAPER_CALQUE_IDLE", reaperconfig.EnvCalqueIdleReapConfirmed,
		"`spawn reaper deploy --calque-idle reap`, or `make deploy CALQUE_IDLE=reap`", "spawn#1657"}
	// selfRemovalReapSwitch is the self-removal's (selfremoval.go), which
	// only `spawn reaper deploy`'s reaper reads.
	selfRemovalReapSwitch = reapSwitch{reaperconfig.EnvSelfRemoval, reaperconfig.EnvSelfRemovalReapConfirmed,
		"`spawn reaper deploy --self-removal reap`", "spawn#1761"}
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
		"report and deletes nothing (%s). Before %s reap only reported; only a deploy that asks "+
		"for reap confirms it: %s", s.env, s.confirmEnv, set, s.since, s.since, s.how)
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
	if r.self != nil && r.selfRemoval == selfRemovalReap {
		if mode, reports := r.selfRemovalMode(); mode == selfRemovalReap {
			log.Printf("reaper-selfremoval: REAPER_SELF_REMOVAL=reap: the reaper removes itself once every scope it judges is idle past the grace and reaped (spawn#1761)")
		} else {
			log.Printf("reaper-selfremoval: REAPER_SELF_REMOVAL=reap, but it reports: %s", reports)
		}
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
	// endFinishLeavingResidue: the global lease of a self-hosted reaper whose
	// removal committed. Lease.FinishLeavingResidue deletes the item and
	// writes spawn's residue marker in one transaction (spore-host/libs#118),
	// so no tool closes the control table while the teardown residue is
	// left; spawn's last mile, or `spawn reaper teardown`, clears it once
	// the residue is gone.
	endFinishLeavingResidue
)

func (e leaseEnd) String() string {
	switch e {
	case endFinish:
		return "finish"
	case endLost:
		return "lost"
	case endFinishLeavingResidue:
		return "finish, leaving the residue marker"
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
	deleter := fp.reaper
	if scope == lifecycle.ScopeGlobal {
		// The cross-tool hold, read again right before each delete
		// (spawn#1785).
		deleter = &calqueHoldDeleter{Deleter: fp.reaper, acct: acct}
	}
	res, err := footprint.Execute(ctx, plan, footprint.ModeReap, deleter, lease)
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
// leases still uses this run (calque's global, ended before spawn's). It
// returns why a lease it was to finish was not (nil otherwise): such a
// scope is judged again, so it holds the self-removal (spawn#1832).
func (r *reaper) endLease(ctx context.Context, acct account, tool, scope string, lease *lifecycle.Lease, end leaseEnd, closeTable bool, sum *Summary) error {
	ectx, cancel := endFresh(ctx)
	defer cancel()
	who := ""
	if tool != string(fs.Tool) {
		who = " tool=" + tool
	}
	switch end {
	case endLost:
		return nil
	case endRelease:
		if err := lease.Release(ectx); err != nil {
			log.Printf("account-idle:%s account=%s region=%s: release the lease: %v", who, acct.accountID, scope, err)
		}
		return nil
	}
	if end == endFinishLeavingResidue {
		residue := r.selfResidue(acct)
		if err := lease.FinishLeavingResidue(ectx, residue); err != nil {
			// A lost lease is not finished, but the marker is written alone
			// unless err says it was not (lifecycle.Lease.FinishLeavingResidue).
			log.Printf("account-idle:%s account=%s region=%s: finish the lease leaving %s: %v", who, acct.accountID, scope,
				lifecycle.ResidueKey(fs.Tool), err)
			return err
		}
		log.Printf("account-idle:%s account=%s region=%s: the residue marker %s is written for %s: it keeps the lifecycle table in %s "+
			"until spawn's last mile or `spawn reaper teardown` removes them (spore-host/libs#118)",
			who, acct.accountID, scope, lifecycle.ResidueKey(fs.Tool), strings.Join(residue, ", "), leaseControlRegion)
	} else if err := lease.Finish(ectx); err != nil {
		log.Printf("account-idle:%s account=%s region=%s: finish the lease: %v; it goes stale and the scope is judged again", who, acct.accountID, scope, err)
		return err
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
		return nil
	}
	if r.keepsControlTable(acct, tableRegion) {
		log.Printf("account-idle:%s account=%s region=%s: finished: the lease item is deleted; the lifecycle table in %s stays: "+
			"in a self-hosted reaper's own account it holds the global lease under which spawn's last mile removes the reaper's "+
			"teardown residue (spawn#1827)", who, acct.accountID, scope, tableRegion)
		return nil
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
	return nil
}

// reapCalque is calque's turn on spawn's global turn (see calque above), for
// an account in which calqueScope found no calque item: its teardown, under
// its own lease, while the sweep holds spawn's global one. It returns what it
// left for a later teardown ("" for nothing), and how many resources it
// deleted: either keeps spawn's global lease from being finished. And why
// calque's lease, which it was to finish, was not (calqueUnfinished; "" for
// none): that holds the reaper's own removal.
func (r *reaper) reapCalque(ctx context.Context, acct account, grace time.Duration, now time.Time, sum *Summary) (string, int, string) {
	left := func(format string, a ...any) (string, int, string) {
		why := fmt.Sprintf(format, a...)
		log.Printf("account-idle: account=%s tool=calque: %s", acct.accountID, why)
		return "calque: " + why, 0, ""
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
		return "", 0, ""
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
		calqueNotClaimed(err, sum)
		return left("not claimed: %v", err)
	}
	sum.CalqueIdleClaimed++
	end, turn, deleted := r.reapCalqueClaimed(ctx, acct, lease, now, sum)
	err = r.endLease(ctx, acct, string(tool), lifecycle.ScopeGlobal, lease, end, false, sum)
	return turn, deleted, calqueUnfinished(err)
}

// calqueUnfinished says why calque's lease, which its turn was to finish,
// was not ("" for a lease finished, or not to be finished: spawn#1761):
// lost at its finish (a calque creator, or `calque teardown`, took it after
// the turn's last heartbeat), or a finish that failed, which leaves the
// lease to go stale. calque is judged again either way, on its own item, so
// the reaper must stay for it, as for a region whose lease it could not
// finish (spawn#1832).
func calqueUnfinished(err error) string {
	switch {
	case err == nil:
		return ""
	case errors.Is(err, lifecycle.ErrLeaseLost):
		return fmt.Sprintf("calque: its lease was lost at its finish (a calque creator or teardown took it): %v; calque is judged again", err)
	}
	return fmt.Sprintf("calque: its lease could not be finished: %v; it goes stale and calque is judged again", err)
}

// calqueNotClaimed counts a claim of calque's item that failed
// (spawn#1786), on calque's own turn or on spawn's global turn. A refusal
// (lifecycle ErrNotClaimable: the item changed since its judgment, a
// creator's mark, a hold, another claim) is the fence working, and is not
// an error. Any other failure (a DynamoDB error) is one, as a grace that
// cannot be restarted is (restartCalqueGrace): the Lambda keeps no state
// between runs, so a claim that keeps failing is seen as Errors non-zero on
// every run it fails. Either way nothing is claimed, and the turn is tried
// again on the next run.
func calqueNotClaimed(err error, sum *Summary) {
	sum.CalqueIdleNotClaimed++
	if !errors.Is(err, lifecycle.ErrNotClaimable) {
		sum.Errors++
	}
}

// reapCalqueClaimed runs calque's plan once its lease is claimed, and says
// how the lease ends, what it left ("" for nothing) and how many resources
// it deleted. Its callers claim only with acct.calqueReaperFor set.
func (r *reaper) reapCalqueClaimed(ctx context.Context, acct account, lease *lifecycle.Lease, now time.Time, sum *Summary) (leaseEnd, string, int) {
	left := func(format string, a ...any) (leaseEnd, string, int) {
		why := fmt.Sprintf(format, a...)
		log.Printf("account-idle: account=%s tool=calque: %s", acct.accountID, why)
		return endRelease, "calque: " + why, 0
	}
	// released is a claim the re-read below releases before the plan runs
	// (spawn#1786): calque active under it, or not read.
	released := func(format string, a ...any) (leaseEnd, string, int) {
		sum.CalqueIdleReleased++
		return left(format, a...)
	}
	// Read again now that calque's lease is held: what started since the
	// verdict releases it.
	fp, err := acct.calqueFor(ctx, now)
	if err != nil || fp == nil || fp.Report == nil {
		return released("footprint not read after the claim: %v; released", err)
	}
	if why := calqueActiveIn(fp); why != "" {
		return released("active again after the claim (%s); released", why)
	}
	if why, _ := r.calqueWorkers(ctx, acct, fp); why != "" {
		return released("active again after the claim (%s); released", why)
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
	// read: calque's activity was judged this run, and footprint is why
	// calque is active ("" for idle): its footprint or workers, or its item
	// in use or unreadable. The verdict counts it for every scope rather
	// than reading calque's footprint again.
	read      bool
	footprint string
	// left is what calque leaves for a later teardown ("" for nothing), and
	// deleted how many resources its turn deleted: spawn's global lease ends
	// by both, as by reapCalque's. unfinished is why its turn's lease was
	// not finished as it was to be (calqueUnfinished), which holds the
	// reaper's own removal.
	left       string
	deleted    int
	unfinished string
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
	// active counts calque active, for why, and logs the line spawn's
	// global lease ends by.
	active := func(why, format string, a ...any) calqueJudgment {
		j.read, j.footprint = true, why
		j.left = "calque: " + say(format, a...)
		return j
	}
	tool := calquefootprint.Tool
	it, exists, err := acct.lease.Get(ctx, tool, lifecycle.ScopeGlobal)
	switch {
	case err != nil:
		sum.CalqueIdleLeaseUnavailable++
		j.judged = true
		return active(fmt.Sprintf("its lease could not be read (%s): %v", classifyScanError(err), err),
			"lease unavailable (%s): %v; counted active, nothing read or claimed", classifyScanError(err), err)
	case !exists:
		// No calque creator has marked it: calque's turn is on spawn's
		// global turn (reapCalque, reportCalque).
		return j
	}
	j.judged = true
	// In use as read (a creator within the hour, a hold, a live lease: a
	// `calque teardown` running): calque is active, and nothing is read or
	// written. Its footprint is not inventoried, and no observation is made
	// that could take a running teardown's lease.
	if why := leasejudge.WhyInUse(acct.lease, it); why != "" {
		sum.CalqueIdleActive++
		return active("its lease is in use: "+why, "in use by its lease: %s; not read or reaped", why)
	}
	// A lease left stale by a run that died is ended by the activation or
	// the observation below, or by the claim (accountidle.go, A stale lease).
	stale := staleLease(acct.lease, it)
	fp, why, known := r.readCalqueActivity(ctx, acct, now)
	if !known || why != "" {
		// Active, or a reading not whole (a footprint not read whole, workers
		// not listed: counted active, as calque's own listings fail on what
		// a teardown deletes). Either restarts calque's grace, as a
		// creator's mark does, on the item as read above: a teardown that
		// claimed it since keeps its lease (activateCalque).
		counted := ""
		if !known {
			counted = "counted active, "
		}
		return active(why, "active: %s; %s%s", why, counted, r.activateCalque(ctx, acct, it, stale, now, sum))
	}
	// An idle reading, made whole: recorded as spawn's are, idleSince set by
	// the first idle observation since the last activation. An idle
	// observation leaves a leased or marked item alone.
	o, err := acct.lease.ObserveDetail(ctx, tool, lifecycle.ScopeGlobal, false)
	if o.MadeItem {
		// The item was gone at the write: a calque teardown finished since
		// the read above, and this observation made it again.
		what, removed := r.undoCalqueObservation(ctx, acct, o, err)
		if !removed {
			// Left: the observation failed, a creator marked it since, or
			// it could not be removed. Its state is not known idle.
			sum.CalqueIdleActive++
			return active("its item was made again since this run read it, and is left: "+what,
				"its item was finished since this run read it: %s; counted active, nothing claimed", what)
		}
		j.read, j.footprint = true, ""
		j.left = "calque: " + say("its item was finished since this run read it: %s; nothing claimed", what)
		return j
	}
	if err != nil {
		sum.CalqueIdleLeaseUnavailable++
		return active(fmt.Sprintf("its lease could not be observed (%s): %v", classifyScanError(err), err),
			"lease unavailable, observe failed (%s): %v; counted active, nothing claimed", classifyScanError(err), err)
	}
	j.read, j.footprint = true, ""
	observed := o.Item
	if staleLeaseEnded(stale, observed) {
		tookOverStaleLease(acct, string(tool), lifecycle.ScopeGlobal, stale, "observation", now, sum)
	}
	if inUse := leasejudge.WhyInUse(acct.lease, observed); inUse != "" {
		// In use since the read above: the idle observation left it alone.
		sum.CalqueIdleActive++
		return active("its lease is in use: "+inUse, "in use by its lease: %s; not reaped", inUse)
	}
	if idle := leasejudge.IdleFor(acct.lease, observed, now); idle < grace {
		sum.CalqueIdleWaiting++
		w := say("its lease has been idle for %s of the %s grace; not reaped", idle.Round(time.Minute), grace)
		if calqueDeletable(fp) > 0 {
			j.left = "calque: " + w
		}
		return j
	}
	if !r.calqueReaps() {
		// Report takes no lease: calque's rows, as this run read them, are
		// logged, and its grace starts over.
		would := logCalqueReport(acct, fp)
		sum.CalqueIdleReported++
		sum.CalqueIdleWouldDelete += would
		j.left = calqueReportLeft(would)
		r.restartCalqueGrace(ctx, acct, sum)
		return j
	}
	if acct.calqueReaperFor == nil {
		j.left = "calque: " + say("no way to delete calque's footprint here; not claimed")
		return j
	}
	// Due: claimed exactly as judged, and with the grace, so the stored
	// idleSince, which every activation removes, must be past it too.
	lease, err := acct.lease.ClaimIfUnchanged(ctx, tool, lifecycle.ScopeGlobal, grace, lifecycle.ExpectOf(observed, true))
	if err != nil {
		calqueNotClaimed(err, sum)
		j.left = "calque: " + say("not claimed: %v", err)
		return j
	}
	sum.CalqueIdleClaimed++
	if observed.Lease != nil {
		// ClaimIfUnchanged claims an item that carries a lease only by
		// taking a stale one over, and this one did.
		tookOverStaleLease(acct, string(tool), lifecycle.ScopeGlobal, observed.Lease, "claim", now, sum)
	}
	// The turn reads the footprint again, and a reap changes it: the
	// verdict reads it afresh.
	j.read, j.footprint = false, ""
	var end leaseEnd
	end, j.left, j.deleted = r.reapCalqueClaimed(ctx, acct, lease, now, sum)
	// The table may close: no lease of spawn's is held in it now, and
	// CloseTableIfEmpty keeps it while any tool's item is left.
	j.unfinished = calqueUnfinished(r.endLease(ctx, acct, string(tool), lifecycle.ScopeGlobal, lease, end, true, sum))
	return j
}

// readCalqueActivity reads calque's activity now, its footprint and its
// workers (calqueWorkers). It says why calque is active ("" for idle), and
// whether that is known: not when the footprint could not be read whole
// (calquefootprint classes what it could not see active) or the workers
// could not be listed.
func (r *reaper) readCalqueActivity(ctx context.Context, acct account, now time.Time) (*calquefootprint.Footprint, string, bool) {
	fp, why := readCalque(ctx, acct, now)
	if fp == nil || len(fp.Incomplete) > 0 {
		return fp, why, false
	}
	if why != "" {
		return fp, why, true
	}
	why, known := r.calqueWorkers(ctx, acct, fp)
	return fp, why, known
}

// filterValuesMax is the most values calqueWorkers puts in one EC2 filter,
// within EC2's cap on a filter's values: an account with more of calque's
// instance profiles is asked about them 200 at a time.
const filterValuesMax = 200

// calqueWorkers is why calque's workers make it active ("" for none), and
// whether that is known: the live instances, in every region enabled in the
// account, running under an instance profile fp lists. calquefootprint lists
// only the instances tagged calque:managed=true, as their workers' queues
// are judged, and a worker scaled up before calque#227 is not tagged so; its
// profile is calque's all the same. (calque's deleter re-reads a profile's
// and a role's users by profile right before deleting either.)
func (r *reaper) calqueWorkers(ctx context.Context, acct account, fp *calquefootprint.Footprint) (string, bool) {
	var profiles []string
	for _, res := range fp.Report.Resources {
		if res.Type == calquefootprint.TypeInstanceProfile && res.ARN != "" {
			profiles = append(profiles, res.ARN)
		}
	}
	if len(profiles) == 0 {
		return "", true
	}
	sort.Strings(profiles)
	if acct.regionsFor == nil {
		return "no way to list the account's enabled regions, so calque's workers are unknown", false
	}
	enabled, err := instancerole.EnabledRegions(ctx, acct.regionsFor(), r.regions...)
	if err != nil {
		return "the account's enabled regions could not be listed, so calque's workers are unknown: " + err.Error(), false
	}
	// Each region's instances read at once (eachRead, spawn#1839), its
	// queries one after another, then judged in the regions' order: the
	// first region, in order, that could not be listed decides, whichever
	// failed first.
	counts := make([]int, len(enabled))
	errs := make([]error, len(enabled))
	eachRead(len(enabled), func(i int) {
		for chunk := range slices.Chunk(profiles, filterValuesMax) {
			c, err := countInstances(ctx, acct.ec2For(enabled[i]), []ec2types.Filter{
				{Name: aws.String("instance-state-name"), Values: liveInstanceStates},
				{Name: aws.String("iam-instance-profile.arn"), Values: chunk},
			})
			if err != nil {
				errs[i] = err
				return
			}
			counts[i] += c
		}
	})
	var why []string
	for i, region := range enabled {
		if errs[i] != nil {
			return fmt.Sprintf("the instances in %s could not be listed, so calque's workers are unknown: %v", region, errs[i]), false
		}
		if counts[i] > 0 {
			why = append(why, fmt.Sprintf("%s: %d live instance(s) run under calque's instance profiles", region, counts[i]))
		}
	}
	return strings.Join(why, "; "), true
}

// activateCalque records calque ACTIVE on its item as it was read, it
// (lifecycle ActivateIfUnchanged), so calque's grace starts over, and says
// what it did. It takes no lease, and never takes or removes a live one: an
// item changed since the read (a `calque teardown` that claimed it, a
// creator's mark, which restarts the grace itself) is left as it is, and so
// is one whose write fails. calque counts active for this run either way: a
// write that fails is counted as its lease unavailable, any other outcome as
// active. stale is it's stale lease, if any: a write that succeeds removes
// it, and says so (accountidle.go, A stale lease).
func (r *reaper) activateCalque(ctx context.Context, acct account, it lifecycle.Item, stale *lifecycle.LeaseInfo, now time.Time, sum *Summary) string {
	err := acct.lease.ActivateIfUnchanged(ctx, calquefootprint.Tool, lifecycle.ScopeGlobal, lifecycle.ExpectOf(it, true))
	switch {
	case err == nil:
		sum.CalqueIdleActive++
		if stale != nil {
			// The write removes a stale lease on it, as judged.
			tookOverStaleLease(acct, string(calquefootprint.Tool), lifecycle.ScopeGlobal, stale, "activation", now, sum)
		}
		return "its grace starts over"
	case errors.Is(err, lifecycle.ErrChanged):
		sum.CalqueIdleActive++
		return fmt.Sprintf("its item changed since this run read it (%v), so it counts in use and nothing is written", err)
	}
	sum.CalqueIdleLeaseUnavailable++
	return fmt.Sprintf("its grace was not restarted (%s): %v; nothing is written", classifyScanError(err), err)
}

// restartCalqueGrace records calque ACTIVE once its report is logged, on its
// item as read here (lifecycle ActivateIfUnchanged, which takes no lease):
// its grace starts over, so an idle calque is reported once per grace, and a
// reap switched on after a report waits a grace from it. An item in use
// since its judgment, or changed since this read (a creator's mark restarts
// the grace itself, and a teardown's lease is never taken), is left as it
// is, and so is one gone since. One whose write fails is an error, and is
// reported again on the next run.
func (r *reaper) restartCalqueGrace(ctx context.Context, acct account, sum *Summary) {
	say := func(format string, a ...any) {
		log.Printf("account-idle: account=%s tool=calque: %s", acct.accountID, fmt.Sprintf(format, a...))
	}
	tool := calquefootprint.Tool
	it, exists, err := acct.lease.Get(ctx, tool, lifecycle.ScopeGlobal)
	switch {
	case err != nil:
		sum.Errors++
		say("reported, but its grace was not restarted: its lease could not be read (%s): %v; it is reported again on the next run", classifyScanError(err), err)
		return
	case !exists:
		say("reported; its item is gone since (a calque teardown finished), so no grace is restarted")
		return
	}
	if why := leasejudge.WhyInUse(acct.lease, it); why != "" {
		say("reported; in use since (%s), so its grace is not restarted here", why)
		return
	}
	switch err := acct.lease.ActivateIfUnchanged(ctx, tool, lifecycle.ScopeGlobal, lifecycle.ExpectOf(it, true)); {
	case err == nil:
		say("reported; its grace starts over")
	case errors.Is(err, lifecycle.ErrChanged):
		say("reported; its item changed since (%v), so its grace is not restarted here: it is judged again on the next run", err)
	default:
		sum.Errors++
		say("reported, but its grace was not restarted (%s): %v; it is reported again on the next run", classifyScanError(err), err)
	}
}

// undoCalqueObservation removes what an idle observation of calque's item
// made (lifecycle ObserveDetail) when the item was gone at its write: a
// calque teardown finished between this run's read and the write. The item
// goes, as written, and the table too when the observation made it (the
// teardown had closed it). It says what it did, and whether the item was
// removed.
//
// Only an item exactly as an idle observation makes it is removed: no epoch,
// pulse, mark or hold. The observation reads the item again after its
// write, so the item it returns may already carry a creator's MarkActive,
// Mark or AddHold made in between, each of which bumps the epoch; removing
// that, even as read, would remove the creator's fence. Such an item, like
// one whose observation failed, is left, to be judged on the next run.
func (r *reaper) undoCalqueObservation(ctx context.Context, acct account, o lifecycle.Observation, observeErr error) (string, bool) {
	it := o.Item
	switch {
	case observeErr != nil:
		return fmt.Sprintf("the observation that made it again failed (%v), so it is left, to be judged on the next run", observeErr), false
	case it.Epoch != 0 || !it.PulseAt.IsZero() || len(it.Marks) > 0 || len(it.Holds) > 0:
		return fmt.Sprintf("a calque creator marked it since (epoch %d), so it is left, the creator's", it.Epoch), false
	}
	if err := acct.lease.RemoveIfUnchanged(ctx, calquefootprint.Tool, lifecycle.ScopeGlobal, lifecycle.ExpectOf(it, true)); err != nil {
		return fmt.Sprintf("the item it made again could not be removed (%v), so it is left, to be judged on the next run", err), false
	}
	if !o.MadeTable {
		return "the item it made again is removed", true
	}
	switch closed, err := acct.lease.CloseTableIfEmpty(ctx, leaseControlRegion); {
	case err != nil:
		return fmt.Sprintf("the item it made again is removed; the table it made could not be closed: %v", err), true
	case closed:
		return "the item and the table it made again are removed", true
	}
	return "the item it made again is removed; the table it made stays (an item is in it)", true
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

// calqueHoldDeleter is spawn's global deleter with the cross-tool hold read
// again right before each delete (spawn#1785): calqueItemHold, after
// footprint.Execute's re-check and heartbeat, before the delete it wraps. A
// calque creator that marks calque's item after the re-check after spawn's
// global claim (`calque pool create` making a worker role, which attaches
// spawn's spored-baseline-policy) is seen there, before spawn's next
// delete. While the hold is set the delete is refused as in use
// (teardown.InUse), as pkg/teardown refuses one a live instance holds: the
// step is refused, what waits on it is skipped, and the lease is released
// (endOf), so spawn's global scope is ACTIVE again and its grace starts
// over. What was deleted before stays deleted. An item that cannot be read
// holds it, as it does everywhere.
//
// Once seen, the hold refuses every later delete of the plan without
// reading again: calque in use makes spawn's global scope active, and a
// scope active is not deleted from. So it costs one GetItem per delete,
// and none once held. It reads calque's item only, and writes nothing.
type calqueHoldDeleter struct {
	footprint.Deleter
	acct account
	held string
}

// Delete refuses r while calque's item holds spawn's global scope, and
// otherwise deletes it.
func (d *calqueHoldDeleter) Delete(ctx context.Context, r footprint.Resource) error {
	if d.held == "" {
		if d.held = calqueItemHold(ctx, d.acct); d.held != "" {
			log.Printf("account-idle: account=%s region=%s: calque: %s; this delete and every later one of spawn's global plan are refused",
				d.acct.accountID, lifecycle.ScopeGlobal, d.held)
		}
	}
	if d.held != "" {
		return teardown.InUse("calque: " + d.held)
	}
	return d.Deleter.Delete(ctx, r)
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
