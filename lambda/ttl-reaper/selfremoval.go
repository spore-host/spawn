package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/lambda"
	"github.com/spore-host/libs/lifecycle"

	fs "github.com/spore-host/spawn/pkg/footprintspawn"
	"github.com/spore-host/spawn/pkg/instancerole"
	"github.com/spore-host/spawn/pkg/reaperconfig"
	"github.com/spore-host/spawn/pkg/reaperdeploy"
)

// The self-hosted reaper's removal of itself (spawn#1655, part of the
// leave-no-trace epic spore-host/spore-host#752).
//
// Only the reaper `spawn reaper deploy` made (spawn-ttl-reaper-selfscan,
// scanning only its own account: selfHostedFrom) removes itself. Never the
// operated reaper in spore.host's infra account, nor one a SAM stack made:
// those are the service, or a stack's to delete.
//
// When: the account-idle sweep (accountidle.go) has, in one run, claimed,
// re-checked and reported EVERY scope it judges (each scanned region, each
// region outside REAPER_REGIONS that spawn has marked (spawn#1830, below), and
// global; a scope no creator has marked counts when nothing in it is active,
// and since spawn#1743 it no longer holds the global scope; while any covered
// region's lease cannot be read the global scope is held, so the removal is
// not planned: spawn#1684), and the artifact bucket holds nothing but
// ttl-reaper/ objects. No plan held for an incomplete footprint counts. To
// make "every scope in one run" reachable, a scope that comes due while
// another is still inside its grace, with none active, is held until they all
// are (holdForSelfRemoval): each report releases its lease and restarts that
// scope's grace, so scopes reported in different runs would stay out of
// phase for good.
//
// And only after a run that leaves the global scope nothing to do on a later
// run (spawn#1761, selfRemovalLeaseBlocker): under REAPER_ACCOUNT_IDLE=reap,
// a run that finished the global lease, not one that released it (anything
// left for now, calque leaving or deleting anything) or lost it; under
// report, where every report releases the lease, a run in which calque's
// turn deleted nothing. A run in which calque deleted something restarts the
// global grace in either mode, so that a later run plans the global scope
// from a footprint read after the deletes.
//
// The regions the reaper does not scan (spawn#1830). spawn marks the
// lifecycle item of every region it launches in (tool#spawn#<region>, in that
// region's spore-host-lifecycle table), and its CLI last mile never declares
// a scope idle, so an item in a region outside REAPER_REGIONS outlives a
// reaper that judged only those: its removal would leave the item, and the
// table, for good. So while the self-removal applies (selfRemovalApplies),
// each run reads spawn's item in every region enabled in the account that
// the reaper does not scan (readUnscanned: one GetItem a region; a missing
// table is no item), before the verdict. A region whose item a creator has
// marked (Epoch > 0, the sweep's own rule) is judged with the scanned ones
// for the run: its signals, its footprint, its lease, the same grace, and in
// reap mode its finish and its table's close (keepsControlTable's rule for
// us-east-1). It then holds the removal as any scope does, until it is
// reported in the same run. A region whose item cannot be read, and a run in
// which the enabled regions cannot be listed, hold the removal itself
// (unscannedRegions.blocker), not the global scope's plan: such a region is
// not judged, and no region outside REAPER_REGIONS held the global scope
// before. A region no creator has marked holds nothing (spawn#1743). Any
// other reaper, and this one with REAPER_SELF_REMOVAL=off, reads nothing
// more than before.
//
// What: reaperdeploy.PlanSelfRemoval. The artifact bucket first, emptied
// of its ttl-reaper/ objects and deleted (only when tagged
// spore-host:managed-by=spawn and not role=service: spawn:managed alone is
// no claim, spawn#1658); then one-shot Scheduler jobs, run as
// spawn-reaper-teardown-invoke (made at deploy), that delete the function
// at +2m, empty the role at +4m and delete it at +5m (kept while another
// region's reaper shares it), and delete the log group at +15m; and, last,
// its rules, their targets and its invoke permissions.
//
// Every step is logged as
//
//	reaper-selfremoval <REPORT|REAP> step=<i>/<n> action=<what> how=<direct|one-shot|kept> offset=+<d> target=<api> resource=<arn>
//
// with a summary line. In report mode (the default) nothing is created or
// deleted. Under reap (spawn#1761) the run that plans the removal carries it
// out (reaperdeploy.CarryOutSelfRemoval, whose comment gives the order and
// the failure rule: nothing after a failure before the first job exists, so
// the reaper stays; everything after it, so no rule is left invoking a
// function the jobs delete), under the global lease, its heartbeat before
// every call, and logs each step's result:
//
//	reaper-selfremoval REAP account=<id> region=<r> step=<i>/<n> action=<what> result=<done|already|failed|stopped|uncertain|not-run|kept> name=<name> resource=<arn>
//
// with note="..." on a first job whose failed create was found to have made
// it after all, and error="..." on one that failed, stopped or is uncertain.
//
// Reap acts only (selfRemovalMode) while REAPER_SELF_REMOVAL=reap is
// confirmed (REAPER_SELF_REMOVAL_REAP_CONFIRMED, which only `spawn reaper
// deploy --self-removal reap` writes: before spawn#1761 reap reported, so a
// function may carry one no one meant to remove it with), and spawn's own
// account-idle sweep reaps (REAPER_ACCOUNT_IDLE=reap, confirmed, and not
// REAPER_DRY_RUN): a reaper that only reports spawn's footprint would leave
// it behind for good if it removed itself. Otherwise reap reports, saying
// why. REAPER_ACCOUNT_IDLE=reap alone never arms it.
const (
	selfRemovalOff    = reaperconfig.ModeOff
	selfRemovalReport = reaperconfig.ModeReport
	selfRemovalReap   = reaperconfig.ModeReap
)

// parseSelfRemoval maps REAPER_SELF_REMOVAL onto a mode: unset and anything
// unrecognised are report.
func parseSelfRemoval(v string) string {
	if m, ok := reaperconfig.ParseMode(v); ok {
		return m
	}
	return selfRemovalReport
}

// selfRemovalModeFromEnv reads REAPER_SELF_REMOVAL as the reaper runs it: a
// reap only when REAPER_SELF_REMOVAL_REAP_CONFIRMED confirms it
// (selfRemovalReapSwitch), with the warning for one that does not.
func selfRemovalModeFromEnv() (mode, unconfirmed string) {
	return selfRemovalReapSwitch.confirmed(parseSelfRemoval(os.Getenv("REAPER_SELF_REMOVAL")),
		os.Getenv("REAPER_SELF_REMOVAL_REAP_CONFIRMED"))
}

// selfRemovalMode is the mode the self-removal acts in, and, for a reap that
// reports, why. A confirmed reap (selfRemovalModeFromEnv) acts only while
// spawn's account-idle sweep reaps too (spawnReaps: REAPER_ACCOUNT_IDLE=reap,
// confirmed, and not REAPER_DRY_RUN). Under report the sweep deletes nothing
// of spawn's footprint, and a run's every lease is released whatever it
// left, so a reaper that removed itself then would leave that footprint for
// good; a dry run deletes nothing at all.
func (r *reaper) selfRemovalMode() (mode, reports string) {
	switch {
	case r.selfRemoval != selfRemovalReap:
		return r.selfRemoval, ""
	case r.dryRun:
		return selfRemovalReport, "REAPER_DRY_RUN=true"
	case r.accountIdle != accountIdleReap:
		return selfRemovalReport, fmt.Sprintf("REAPER_ACCOUNT_IDLE is %s, not reap: spawn's footprint is only reported, "+
			"and the reaper does not remove itself and leave it behind", r.accountIdle)
	}
	return selfRemovalReap, ""
}

// selfHosted is the reaper's own identity, set only for the reaper `spawn
// reaper deploy` made.
type selfHosted struct {
	accountID, region string
	// deployer plans the removal and, under reap, carries it out
	// (spawn#1761) over the reaper's own credentials, in its own region.
	deployer *reaperdeploy.Deployer
	// lambdaIn is a Lambda client in another region, for the check that
	// no reaper there shares the role.
	lambdaIn func(region string) reaperdeploy.LambdaAPI
	// now is the time the plan is made at: the one-shot jobs run at their
	// offsets from it, so it is read when the removal is planned, late in
	// the run, not at the run's start. Nil uses the run's start.
	now func() time.Time
	// left, when set, is how much of the invocation is left, in place of
	// the run's context deadline (invocationLeft). For the tests.
	left func() time.Duration
}

// invocationLeft is how much of the invocation is left, or nil for no
// bound: s.left, or the run's context deadline (the Lambda's own end, which
// no detached context outlives).
func (s *selfHosted) invocationLeft(ctx context.Context) func() time.Duration {
	if s.left != nil {
		return s.left
	}
	if dl, ok := ctx.Deadline(); ok {
		return func() time.Duration { return time.Until(dl) }
	}
	return nil
}

// selfHostedFrom is the reaper's identity when it is `spawn reaper deploy`'s:
// its function name is reaperdeploy.FunctionName, it scans its own account
// (REAPER_SCAN_SELF=true) and only that one. Anything else is nil.
func selfHostedFrom(cfg aws.Config, accounts []account) *selfHosted {
	if os.Getenv("AWS_LAMBDA_FUNCTION_NAME") != reaperdeploy.FunctionName ||
		!strings.EqualFold(os.Getenv("REAPER_SCAN_SELF"), "true") ||
		len(parseList(os.Getenv("REAPER_ROLE_ARNS"))) > 0 || strings.TrimSpace(os.Getenv("EC2_ROLE_ARN")) != "" ||
		len(accounts) != 1 || accounts[0].label != "self" || accounts[0].accountID == "" || cfg.Region == "" {
		return nil
	}
	return &selfHosted{
		accountID: accounts[0].accountID,
		region:    cfg.Region,
		deployer:  reaperdeploy.New(cfg),
		lambdaIn: func(region string) reaperdeploy.LambdaAPI {
			return lambda.NewFromConfig(regionalCopy(cfg, region))
		},
		now: time.Now,
	}
}

// selfRemovalApplies reports whether this run may plan the reaper's own
// removal for acct: the reaper is self-hosted, acct is its own account, and
// REAPER_SELF_REMOVAL is not off.
func (r *reaper) selfRemovalApplies(acct account) bool {
	return r.self != nil && r.selfRemoval != selfRemovalOff && r.selfRemoval != "" && acct.accountID == r.self.accountID
}

// selfResidue is what a committed self-removal leaves in acct, for spawn's
// residue marker (spore-host/libs#118): the teardown invoke role and the
// reaper region's teardown schedule group, which spawn's last mile
// (lastmilespawn.Residue) or `spawn reaper teardown` removes.
func (r *reaper) selfResidue(acct account) []string {
	region := leaseControlRegion
	if r.self != nil {
		region = r.self.region
	}
	return []string{
		reaperdeploy.TeardownInvokeRoleARN(acct.accountID),
		reaperdeploy.TeardownScheduleGroupARN(region, acct.accountID),
	}
}

// markResidue writes spawn's residue marker for a committed self-removal
// whose global lease was not finished with it: lost to a creator, or
// released. The item, or the marker, keeps the control table while the
// residue is left (spore-host/libs#118); a failure is logged, and
// keepsControlTable still keeps that table in this account.
func (r *reaper) markResidue(ctx context.Context, acct account) {
	ectx, cancel := endFresh(ctx)
	defer cancel()
	residue := r.selfResidue(acct)
	if err := acct.lease.MarkResidue(ectx, fs.Tool, residue); err != nil {
		log.Printf("reaper-selfremoval: account=%s: write the residue marker %s: %v", acct.accountID, lifecycle.ResidueKey(fs.Tool), err)
		return
	}
	log.Printf("reaper-selfremoval: account=%s: the residue marker %s is written for %s (spore-host/libs#118)",
		acct.accountID, lifecycle.ResidueKey(fs.Tool), strings.Join(residue, ", "))
}

// keepsControlTable reports whether the reaper leaves the lifecycle table in
// tableRegion when a lease it ends there leaves the table empty: the control
// region's table in a self-hosted reaper's own account, whatever
// REAPER_SELF_REMOVAL says (spawn#1827). That table holds the global lease
// under which spawn's CLI last mile removes what the reaper's self-removal
// leaves behind (the teardown schedule groups and the teardown invoke role,
// reaperdeploy.TeardownScheduleGroup and TeardownInvokeRoleARN), and the last
// mile never creates a table (libs#116): a reaper that closed it, as its
// self-removal starts or on any earlier run, would strand that residue. An
// empty table costs nothing, and the last mile closes it once the residue is
// gone. Every other table, and every table in an account the reaper is not
// self-hosted in, closes as before.
func (r *reaper) keepsControlTable(acct account, tableRegion string) bool {
	return tableRegion == leaseControlRegion && r.self != nil && acct.accountID == r.self.accountID
}

// Per-scope judgments the account-idle sweep makes before it claims anything.
const (
	scopeUnavailable = iota // the lease could not be read or observed
	scopeUnmarked           // no spawn creator has marked it: never torn down
	scopeActive
	scopeWaiting // idle, inside the grace
	scopeDue     // idle past the grace
)

// scopeJudgment is one scope's observation in a run.
type scopeJudgment struct {
	scope   string
	reasons []string
	state   int
	idleFor time.Duration
	// item is the lease item as observed and judged: a claim is made only
	// while the item is still exactly this (lifecycle.ExpectOf).
	item lifecycle.Item
}

// holdForSelfRemoval reports which due scopes wait for the others, so that
// every scope comes due in one run and the self-removal can be planned. Only
// when nothing is active or unreadable (activity anywhere means the account
// is not idle, and the per-scope reports go on as before) and some scope is
// still inside its grace (it will come due within the grace, unless activity
// starts, which lifts the hold).
func holdForSelfRemoval(js []scopeJudgment) (held bool, waiting []string) {
	for _, j := range js {
		switch {
		case j.state == scopeUnavailable, j.state == scopeActive,
			j.state == scopeUnmarked && len(j.reasons) > 0:
			return false, nil
		case j.state == scopeWaiting:
			waiting = append(waiting, j.scope)
		}
	}
	return len(waiting) > 0, waiting
}

// selfRemovalBlocker says why the self-removal is not planned this run, given
// the scopes reported and those whose plan was held (spawn#1684): "" when
// every scope was reported, or has never been marked and is idle. (A region
// whose lease cannot be read also holds the global scope, which the caller
// checks first; one never marked does not, since spawn#1743.)
func selfRemovalBlocker(js []scopeJudgment, reported, held map[string]bool) string {
	var why []string
	for _, j := range js {
		switch {
		case reported[j.scope]:
		case held[j.scope]:
			why = append(why, j.scope+"'s plan is held")
		case j.state == scopeUnmarked && len(j.reasons) == 0:
		case j.state == scopeUnmarked:
			why = append(why, j.scope+" is active")
		case j.state == scopeUnavailable:
			why = append(why, j.scope+"'s lease could not be read")
		case j.state == scopeActive:
			why = append(why, j.scope+" is active")
		case j.state == scopeWaiting:
			why = append(why, j.scope+" is inside its grace")
		default:
			why = append(why, j.scope+" was not reported this run")
		}
	}
	return strings.Join(why, "; ")
}

// unscannedRegions is what spawn's lifecycle items say of the regions enabled
// in the account that the reaper does not scan (spawn#1830), read by
// readUnscanned.
type unscannedRegions struct {
	// marked are the regions whose item a spawn creator has marked: the
	// sweep judges them with the scanned regions.
	marked []string
	// unreadable are the regions whose item could not be read. Counted as
	// marked: they hold the self-removal, and are not judged.
	unreadable []string
	// err is why the enabled regions could not be listed: then no region
	// outside REAPER_REGIONS was read, and the self-removal is held.
	err error
}

// readUnscanned reads spawn's lifecycle item in each region enabled in acct
// that the reaper does not scan. A table that does not exist has no item
// (lifecycle Get: not found is no item), and an item no creator has marked
// (none, or epoch 0) is not marked, as the sweep judges a scanned region.
func (r *reaper) readUnscanned(ctx context.Context, acct account) unscannedRegions {
	var u unscannedRegions
	if acct.regionsFor == nil {
		u.err = errors.New("no way to list the account's enabled regions")
		return u
	}
	enabled, err := instancerole.EnabledRegions(ctx, acct.regionsFor(), r.regions...)
	if err != nil {
		u.err = err
		return u
	}
	for _, region := range enabled {
		if slices.Contains(r.regions, region) {
			continue
		}
		it, exists, err := acct.lease.Get(ctx, fs.Tool, region)
		switch {
		case err != nil:
			log.Printf("account-idle: account=%s region=%s: spawn's lease in this region, which the reaper does not scan, "+
				"could not be read (%s): %v; the reaper's own removal is held until it can be", acct.accountID, region, classifyScanError(err), err)
			u.unreadable = append(u.unreadable, region)
		case exists && it.Epoch > 0:
			log.Printf("account-idle: account=%s region=%s: spawn is marked in this region, which the reaper does not scan: "+
				"judged with the scanned regions, so that the reaper's own removal does not leave its lease behind (spawn#1830)", acct.accountID, region)
			u.marked = append(u.marked, region)
		}
	}
	return u
}

// blocker says why the self-removal is not planned for a region the reaper
// does not judge ("" for none): one whose item could not be read, or the
// enabled regions not listed.
func (u unscannedRegions) blocker() string {
	switch {
	case u.err != nil:
		return "the account's enabled regions could not be listed, so whether spawn is marked in a region this reaper " +
			"does not scan cannot be told: " + u.err.Error()
	case len(u.unreadable) > 0:
		return fmt.Sprintf("spawn's lease could not be read in %s, which this reaper does not scan, so spawn may be marked there",
			strings.Join(u.unreadable, ", "))
	}
	return ""
}

// regionalLeaseBlocker says why the regional scopes whose reap this run did
// not finish their lease keep the self-removal from being planned ("" for
// none; spawn#1832). ends holds only such scopes, under reap: a released
// lease (a row of the region's plan left for now) is judged again a grace
// from now, and a lost one by the creator that took it, and either needs the
// reaper there; removing it would leave the region's rows and its lifecycle
// item for good, since spawn's CLI last mile never declares a scope idle.
// Report mode releases every lease it reports, by design, and records none.
func regionalLeaseBlocker(ends map[string]leaseEnd) string {
	var released, lost []string
	for scope, end := range ends {
		if end == endLost {
			lost = append(lost, scope)
		} else {
			released = append(released, scope)
		}
	}
	slices.Sort(released)
	slices.Sort(lost)
	var why []string
	if len(released) > 0 {
		why = append(why, strings.Join(released, ", ")+": the lease was released, not finished (something is left for now); judged again a grace from now")
	}
	if len(lost) > 0 {
		why = append(why, strings.Join(lost, ", ")+": the lease was lost mid-reap (a creator marked the scope active)")
	}
	return strings.Join(why, "; ")
}

// unfinishedLeaseBlocker says why the regional scopes whose lease the reap
// was to finish, and could not for a reason other than a creator taking it,
// keep the self-removal from being planned ("" for none; spawn#1761): such a
// lease goes stale, and the scope is judged again, so the reaper must stay.
func unfinishedLeaseBlocker(unfinished map[string]error) string {
	var why []string
	for scope, err := range unfinished {
		why = append(why, fmt.Sprintf("%s: the lease could not be finished (%v); it goes stale and the scope is judged again", scope, err))
	}
	slices.Sort(why)
	return strings.Join(why, "; ")
}

// selfRemovalLeaseBlocker says why the global lease, as this run ends it,
// keeps the self-removal from being planned ("" for nothing; spawn#1761):
// the reaper plans its removal only after a run that leaves the global scope
// nothing to do on a later run. end is how the global lease ends, and
// calqueDeleted how many of calque's resources this run deleted.
//
// When spawn reaps, that is a run that finished the global lease: one that
// released it (a row left for now, calque leaving or deleting anything) is
// judged again a grace later, and one that lost it was taken by a creator;
// either needs the reaper there. Report mode releases every lease it
// reports, by design, so its end says nothing; but calque's reap may still
// run under it, and a run in which calque deleted something restarts the
// global grace in either mode, so that a later run plans the global scope
// from a footprint read after those deletes (accountidle_reap.go).
func selfRemovalLeaseBlocker(spawnReaps bool, end leaseEnd, calqueDeleted int) string {
	switch {
	case spawnReaps && end == endLost:
		return "the global lease was lost mid-reap (a creator marked the scope active)"
	case calqueDeleted > 0:
		return fmt.Sprintf("calque deleted %d resource(s) in this run, so the global scope's grace restarts and a later run plans it "+
			"from a footprint read after the deletes", calqueDeleted)
	case spawnReaps && end != endFinish:
		return "the global lease is released, not finished: what is left of the global scope is planned again a grace from now"
	}
	return ""
}

// A reap's budgets (spawn#1761, reaperdeploy.SelfRemovalLimits): the steps
// up to the first job, the calls that settle a first job whose create's
// answer was lost, and, on a fresh budget once the first job exists, the
// steps after it, so that however long the bucket took, the rules are still
// removed. The run starts only with all of it left in the invocation, and
// creates the first job only with what must follow it left. Together they
// are well inside RolePolicyOffset (+4m), so the run is done before the
// role it runs as is emptied. Variables for the tests.
var (
	selfRemovalPreCommitBudget  = 60 * time.Second
	selfRemovalPostCommitBudget = 60 * time.Second
	selfRemovalResolveBudget    = 10 * time.Second
)

// selfRemovalBudget is all of a reap's budgets.
func selfRemovalBudget() time.Duration {
	return selfRemovalPreCommitBudget + 2*selfRemovalResolveBudget + selfRemovalPostCommitBudget
}

// removalOutcome is how a run's self-removal went, for the global lease
// (selfRemovalLeaseEnd).
type removalOutcome struct {
	// committed: the one-shot jobs exist, and the reaper is going.
	committed bool
	// leaseLost: the heartbeat found the global lease taken by a creator.
	leaseLost bool
}

// removeSelf plans the self-hosted reaper's removal and logs it, under the
// global scope's lease. Report mode creates nothing and deletes nothing;
// under reap (selfRemovalMode) the plan is carried out.
func (r *reaper) removeSelf(ctx context.Context, acct account, lease *lifecycle.Lease, now time.Time, sum *Summary) removalOutcome {
	s := r.self
	if s.now != nil {
		now = s.now().UTC()
	}
	mode, reports := r.selfRemovalMode()
	in := reaperdeploy.SelfRemovalInput{AccountID: s.accountID, Region: s.region, Now: now, LambdaIn: s.lambdaIn}
	if acct.regionsFor == nil {
		in.RegionsErr = errors.New("no way to list the account's enabled regions")
	} else {
		in.Regions, in.RegionsErr = instancerole.EnabledRegions(ctx, acct.regionsFor(), s.region)
	}
	plan, err := s.deployer.PlanSelfRemoval(ctx, in)
	if err != nil {
		sum.SelfRemovalBlocked++
		log.Printf("reaper-selfremoval: account=%s region=%s: not planned: %v", s.accountID, s.region, err)
		return removalOutcome{}
	}
	if reports != "" {
		log.Printf("reaper-selfremoval: account=%s region=%s: REAPER_SELF_REMOVAL=reap, but it reports: %s", s.accountID, s.region, reports)
	}
	label := strings.ToUpper(mode)
	for i, st := range plan.Steps {
		line := fmt.Sprintf("reaper-selfremoval %s step=%d/%d action=%s how=%s offset=+%s target=%s resource=%s",
			label, i+1, len(plan.Steps), st.Step, st.How, st.Offset, st.Target, st.Resource)
		if j := st.Job; j != nil {
			line += fmt.Sprintf(" name=%s group=%s at=%s input=%s", j.Name, reaperdeploy.TeardownScheduleGroup, j.At.UTC().Format(time.RFC3339), j.Input)
		}
		if st.Reason != "" {
			line += fmt.Sprintf(" reason=%q", st.Reason)
		}
		log.Printf("%s", line)
	}
	sum.SelfRemovalPlanned++
	sum.SelfRemovalOneShots += len(plan.OneShots())
	log.Printf("reaper-selfremoval %s account=%s region=%s steps=%d one_shots=%d direct=%d kept=%d group=%s invoke_role=%s role_kept=%q",
		label, s.accountID, s.region, len(plan.Steps), len(plan.OneShots()), plan.Count(reaperdeploy.HowDirect), plan.Count(reaperdeploy.HowKept),
		reaperdeploy.TeardownScheduleGroup, reaperdeploy.TeardownInvokeRoleARN(s.accountID), plan.RoleKept)
	if mode != selfRemovalReap {
		return removalOutcome{}
	}
	return r.carryOutSelfRemoval(ctx, plan, lease, sum)
}

// carryOutSelfRemoval carries plan out under lease (spawn#1761;
// reaperdeploy.CarryOutSelfRemoval gives the order and the failure rule)
// and logs each step's result and the outcome.
func (r *reaper) carryOutSelfRemoval(ctx context.Context, plan *reaperdeploy.SelfRemovalPlan, lease *lifecycle.Lease, sum *Summary) removalOutcome {
	s := r.self
	left := s.invocationLeft(ctx)
	if left != nil && left() < selfRemovalBudget() {
		sum.SelfRemovalFailed++
		log.Printf("reaper-selfremoval REAP account=%s region=%s: not carried out: %s of the invocation is left, under the %s "+
			"the removal is given; nothing was created or deleted, and the removal is planned again a grace from now",
			s.accountID, s.region, left().Round(time.Second), selfRemovalBudget())
		return removalOutcome{}
	}
	run := s.deployer.CarryOutSelfRemoval(ctx, plan, lease.Step, reaperdeploy.SelfRemovalLimits{
		PreCommit: selfRemovalPreCommitBudget, PostCommit: selfRemovalPostCommitBudget,
		Resolve: selfRemovalResolveBudget, Left: left,
	})
	for i, res := range run.Results {
		line := fmt.Sprintf("reaper-selfremoval REAP account=%s region=%s step=%d/%d action=%s result=%s name=%s resource=%s",
			s.accountID, s.region, i+1, len(run.Results), res.Step, res.Result, res.Name, res.Resource)
		if res.Err != nil && res.Result != reaperdeploy.ResultNotRun {
			line += fmt.Sprintf(" error=%q", res.Err.Error())
		}
		if res.Note != "" {
			line += fmt.Sprintf(" note=%q", res.Note)
		}
		log.Printf("%s", line)
	}
	out := removalOutcome{committed: run.Committed,
		leaseLost: errors.Is(run.Stopped, lifecycle.ErrLeaseLost) || errors.Is(run.HeartbeatErr, lifecycle.ErrLeaseLost)}
	jobs := plan.OneShots()
	failed := run.FailedAfterCommit()
	switch {
	case run.Committed:
		sum.SelfRemovalRemoved++
		at := ""
		if len(jobs) > 0 {
			at = jobs[0].At.UTC().Format(time.RFC3339)
		}
		if len(failed) == 0 {
			log.Printf("reaper-selfremoval REAP account=%s region=%s: removed: done=%d already=%d kept=%d; nothing invokes the reaper "+
				"now, and the one-shot jobs in %s delete its function at %s, then its role (unless kept) and its log group",
				s.accountID, s.region, run.Count(reaperdeploy.ResultDone), run.Count(reaperdeploy.ResultAlready), run.Count(reaperdeploy.ResultKept),
				reaperdeploy.TeardownScheduleGroup, at)
			break
		}
		sum.SelfRemovalFailed++
		sum.Errors++
		var unfinished []string
		for _, f := range failed {
			unfinished = append(unfinished, f.Result+" "+f.Step+" "+f.Resource)
		}
		log.Printf("reaper-selfremoval REAP account=%s region=%s: removed, but %d step(s) failed or could not be confirmed after the "+
			"point of no return, and the run went on past them: %s. The one-shot jobs delete its function at %s; what those steps "+
			"remove may be left (an invoke permission goes with the function, and a function whose job could not be confirmed "+
			"stays, no longer invoked), and `spawn reaper teardown` removes it",
			s.accountID, s.region, len(failed), strings.Join(unfinished, "; "), at)
	default:
		sum.SelfRemovalFailed++
		why := "the global lease was lost (a creator marked the scope active), so the reaper stays"
		switch {
		case out.leaseLost:
			// A creator taking the lease is the fence working, not a failure.
		case errors.Is(run.Stopped, reaperdeploy.ErrSelfRemovalOutOfTime):
			// Nor is a run with too little time left: the next one has more.
			why = "the removal is planned again a grace from now"
		default:
			sum.Errors++
			why = "the removal is planned again a grace from now"
		}
		log.Printf("reaper-selfremoval REAP account=%s region=%s: stopped before the point of no return: %v. No one-shot job "+
			"exists and the rules still invoke the reaper; %s", s.accountID, s.region, run.Stopped, why)
	}
	if run.HeartbeatErr != nil {
		again := ""
		if errors.Is(run.HeartbeatErr, lifecycle.ErrLeaseLost) {
			again = "; a creator has marked spawn active in the account since, which the reaper no longer watches: " +
				"`spawn reaper deploy` puts one back"
		}
		log.Printf("reaper-selfremoval REAP account=%s region=%s: the global lease's heartbeat failed after the point of no return (%v); "+
			"the removal went on, as stopping would leave the rules invoking a function the jobs delete, and none of its steps "+
			"touches anything spawn's creators use%s", s.accountID, s.region, run.HeartbeatErr, again)
	}
	return out
}

// selfRemovalLeaseEnd is how the global lease ends once the run's
// self-removal is decided, given end, how the sweep would end it. A lease
// the removal's heartbeat found lost is not given back. Under reap
// (selfRemovalMode), a removal that did not reach its point of no return
// (held, not planned, or stopped) releases a lease the sweep would finish:
// a finished global scope has no item, so it is not judged again until a
// creator marks it, and the removal is planned only on its turn, so it would
// never be planned again. Released, the global scope comes due a grace from
// now, and the removal with it, the reaper still being there. Report mode,
// and a removal that committed, end the lease as the sweep does.
func (r *reaper) selfRemovalLeaseEnd(acct account, end leaseEnd, out removalOutcome) leaseEnd {
	if out.leaseLost {
		return endLost
	}
	mode, _ := r.selfRemovalMode()
	if mode == selfRemovalReap && out.committed && end == endFinish {
		// The reaper is going and leaves its teardown residue: the lease
		// is finished with spawn's residue marker written in its place
		// (spore-host/libs#118).
		return endFinishLeavingResidue
	}
	if mode != selfRemovalReap || out.committed || end != endFinish {
		return end
	}
	log.Printf("reaper-selfremoval: account=%s: the global lease is released, not finished, so that the reaper's own removal "+
		"is planned again a grace from now (spawn#1761)", acct.accountID)
	return endRelease
}
