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
// What: reaperdeploy.PlanSelfRemoval. One-shot Scheduler jobs, run as
// spawn-reaper-teardown-invoke (made at deploy), delete the function at +2m,
// empty the role at +4m and delete it at +5m (kept while another region's
// reaper shares it), and delete the log group at +15m; the reaper itself
// empties and deletes the artifact bucket (only when tagged
// spore-host:managed-by=spawn and not role=service: spawn:managed alone is
// no claim, spawn#1658)
// and, last, its rules, their targets and its invoke permissions.
//
// REPORT MODE ONLY. Every step is logged as
//
//	reaper-selfremoval REPORT step=<i>/<n> action=<what> how=<direct|one-shot|kept> offset=+<d> target=<api> resource=<arn>
//
// with a summary line, and nothing is created or deleted.
// REAPER_SELF_REMOVAL=reap is accepted and reports, saying so
// (effectiveSelfRemovalMode, pinned by a test): the account-idle sweep's
// reap (spawn#1657, REAPER_ACCOUNT_IDLE=reap) does not arm it.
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

// selfRemovalModeFromEnv reads REAPER_SELF_REMOVAL, saying so when reap was
// asked for.
func selfRemovalModeFromEnv() string {
	m := parseSelfRemoval(os.Getenv("REAPER_SELF_REMOVAL"))
	if m == selfRemovalReap {
		log.Printf("REAPER_SELF_REMOVAL=reap: the reaper cannot remove itself yet (spawn#1657); it reports")
	}
	return m
}

// effectiveSelfRemovalMode is the mode the self-removal acts in. Reap
// reports until the self-removal's own reap is armed (not by spawn#1657's
// account-idle reap); a test pins this.
func effectiveSelfRemovalMode(m string) string {
	if m == selfRemovalReap {
		return selfRemovalReport
	}
	return m
}

// selfHosted is the reaper's own identity, set only for the reaper `spawn
// reaper deploy` made.
type selfHosted struct {
	accountID, region string
	// deployer plans the removal (and, from spawn#1657, creates its jobs)
	// over the reaper's own credentials, in its own region.
	deployer *reaperdeploy.Deployer
	// lambdaIn is a Lambda client in another region, for the check that
	// no reaper there shares the role.
	lambdaIn func(region string) reaperdeploy.LambdaAPI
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
	}
}

// selfRemovalApplies reports whether this run may plan the reaper's own
// removal for acct: the reaper is self-hosted, acct is its own account, and
// REAPER_SELF_REMOVAL is not off.
func (r *reaper) selfRemovalApplies(acct account) bool {
	return r.self != nil && r.selfRemoval != selfRemovalOff && r.selfRemoval != "" && acct.accountID == r.self.accountID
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

// removeSelf plans the self-hosted reaper's removal and logs it, under the
// global scope's lease. Report mode: it creates nothing and deletes nothing.
func (r *reaper) removeSelf(ctx context.Context, acct account, lease *lifecycle.Lease, now time.Time, sum *Summary) {
	s := r.self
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
		return
	}
	mode := effectiveSelfRemovalMode(r.selfRemoval)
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
	if mode == selfRemovalReap {
		// spawn#1657. Unreachable while effectiveSelfRemovalMode maps reap to
		// report: the one-shot jobs first, so a failure leaves the rules
		// invoking a reaper whose next run creates the same jobs again.
		if _, err := reaperdeploy.CreateOneShots(ctx, s.deployer.Scheduler, s.region, s.accountID, plan.Version,
			plan.OneShots(), lease.Step); err != nil {
			log.Printf("reaper-selfremoval: account=%s region=%s: the one-shot jobs could not all be created: %v", s.accountID, s.region, err)
			return
		}
	}
	sum.SelfRemovalPlanned++
	sum.SelfRemovalOneShots += len(plan.OneShots())
	log.Printf("reaper-selfremoval %s account=%s region=%s steps=%d one_shots=%d direct=%d kept=%d group=%s invoke_role=%s role_kept=%q",
		label, s.accountID, s.region, len(plan.Steps), len(plan.OneShots()), plan.Count(reaperdeploy.HowDirect), plan.Count(reaperdeploy.HowKept),
		reaperdeploy.TeardownScheduleGroup, reaperdeploy.TeardownInvokeRoleARN(s.accountID), plan.RoleKept)
}
