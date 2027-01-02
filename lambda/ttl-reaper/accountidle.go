package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"sort"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	ddbtypes "github.com/aws/aws-sdk-go-v2/service/dynamodb/types"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	ec2types "github.com/aws/aws-sdk-go-v2/service/ec2/types"
	"github.com/aws/aws-sdk-go-v2/service/fsx"
	fsxtypes "github.com/aws/aws-sdk-go-v2/service/fsx/types"
	"github.com/aws/aws-sdk-go-v2/service/iam"
	"github.com/aws/aws-sdk-go-v2/service/sqs"
	"github.com/spore-host/calque/pkg/calquefootprint"
	"github.com/spore-host/libs/footprint"
	"github.com/spore-host/libs/lifecycle"

	spawnaws "github.com/spore-host/spawn/pkg/aws"
	fs "github.com/spore-host/spawn/pkg/footprintspawn"
	"github.com/spore-host/spawn/pkg/instancerole"
	"github.com/spore-host/spawn/pkg/leasejudge"
	"github.com/spore-host/spawn/pkg/poolqueue"
	"github.com/spore-host/spawn/pkg/reaperconfig"
	"github.com/spore-host/spawn/pkg/scheduler"
	"github.com/spore-host/spawn/pkg/tagprefix"
)

// The account-idle sweep (spawn#1654, part of the leave-no-trace epic
// spore-host/spore-host#752): judge, per onboarded member account and scope,
// whether anything spawn manages is active, and once nothing has been for the
// grace (24 h), plan the teardown of everything spawn created there.
//
// The sweep computes the verdict, takes the shared-account teardown lease
// (libs/lifecycle), re-checks, and plans with spawn's own footprint rules
// (pkg/aws AccountFootprintWithGaps, the `spawn footprint -o json` scan). In
// report mode (REAPER_ACCOUNT_IDLE=report, the default) it runs the plan
// through footprint.Execute in ModeReport, with a deleter
// (pkg/teardown.NewReportOnly) that cannot delete, logs every row and a
// summary, and releases the lease: it deletes nothing. In reap mode
// (REAPER_ACCOUNT_IDLE=reap, spawn#1657) it runs the same plan in ModeReap
// with pkg/teardown.NewAccountIdle, and finishes the lease when nothing is left for now,
// else releases it; calque's footprint is deleted only under
// REAPER_CALQUE_IDLE=reap (calque#229). calque's scope is judged on its own
// lease item, before spawn's, on every run (calque#254). What reap deletes,
// in what order, what it never deletes, how each lease ends, and calque's
// turn are in accountidle_reap.go.
// REAPER_DRY_RUN=true makes both switches report. Reap also holds a plan
// differently (see Held plans): not claimed, or not planned, rather than
// logged held.
//
// # The verdict
//
// Active, in a region, when any of these is live; every read that fails counts
// as active, because a verdict built on a gap could tear down what it could
// not see:
//
//   - a spawn:managed instance pending, running, shutting-down, stopping or
//     stopped (member account, DescribeInstances);
//   - an egress proxy instance, tagged spawn:egress-proxy (member account);
//   - an FSx filesystem spawn manages that is being created or changed, or is
//     younger than the ephemeral-orphan grace (member account);
//   - a spawn-pool-* queue that has workers, messages, is younger than its
//     grace or cannot be read (member account, pkg/poolqueue's own rule);
//   - for the account, from the infra account's tables on the reaper's own
//     credentials: a sweep or a pipeline that is not finished, or a schedule
//     that will still fire. These are what the orchestrator Lambdas launch
//     from, so they cover the launches no CLI marks;
//   - calque's activity: any resource its footprint (pkg/calquefootprint,
//     every enabled region) classes active, a listing it could not make, and,
//     when calque has a lease item (tool#calque#global), a live instance under
//     one of its instance profiles, or the item itself in use (a calque
//     creator within the hour, a running `calque teardown`, a hold) or
//     unreadable. calque launches through spawn pools, so its activity is
//     spawn's, for every scope. Counted only when spawn's own signals are all
//     idle; read then, unless calque's own scope judged it earlier in the
//     run, which reads no footprint for an item in use or unreadable. The
//     re-check after spawn's global claim reads calque's item again: calque
//     creates its roles with spawn's IAM (the cross-tool hold, calque#254;
//     accountidle_reap.go).
//
// The global scope (IAM) is active when any judged region is, or when a
// spawn instance is live in any region enabled in the account, judged or
// not: a role is in use wherever its instance runs.
//
// The regions judged are REAPER_REGIONS and, while the self-hosted reaper may
// remove itself from the account (selfRemovalApplies), every other enabled
// region in which spawn's lifecycle item is marked (spawn#1830,
// selfremoval.go). Each is judged as a scanned region is, in every step
// below: its signals, its lease, its grace, its footprint and its plan.
//
// # The lease
//
// A scope is judged only once some spawn creator has marked it active
// (lifecycle.Item.Epoch > 0; spawn's CLI calls MarkActive before it creates,
// pkg/lifecyclemark). A scope no creator has marked, because spawn never ran
// there or no one who ran it could write the lease table, has no such item:
// its lease is UNAVAILABLE, and it is not idle-torn-down, because nothing
// would stop a teardown racing a launch there. The sweep says so and skips
// it, and never creates the table itself for an account no creator has
// marked. A lease that cannot be read at all (the member role predates this
// grant, or DynamoDB failed) is skipped the same way. One mark is enough:
// `spawn setup-account` marks the global scope, so an account set up with
// it has its global scope judged even when its users cannot write the
// table, and their launches are then not fenced against its teardown (what
// protects them is below).
//
// Each scope is judged on its own item. The global scope's is marked by
// every spawn create of IAM and, since spawn#1743, by every launch whose
// instance runs on spawn's IAM, created or reused, in any region
// (lifecyclemark.LaunchScopes; internal/iamcoverage
// TestEveryLaunchMarksTheGlobalLease holds every launch path to it). So the
// global lease fences a launch in a region no creator has marked as well as
// in any other, and the global scope needs no region to have been marked
// (see Held plans).
//
// What that rests on, for the launches the global lease does not fence: a
// nested spore's children (the nested role has no lease grant, spawn#1672);
// a spawn older than spawn#1743 reusing spawn's IAM, which marks only its
// region; any creator whose identity may not write the table, whose mark
// fails silently; and spawn-ts (v0.9.0), which marks the global scope
// whenever its launch has an instance profile, but whose mark never refuses
// a launch: when a teardown holds the lease it waits, then launches into the
// running teardown. Each is launched by, or is, a live spawn instance, and
// the global verdict counts a spawn instance pending through stopped in
// every region enabled in the account, scanned or not (accountVerdict). A
// nested child's head is one for as long as it can launch, and the grace
// covers a head that ends mid-launch, so no global teardown is claimed while
// it launches. An unfenced launch from a workstation is one from the moment
// its RunInstances returns: the re-check after the claim sees it, and so does
// the deleter, which reads the instances again right before it deletes each
// instance profile, role or pool queue and refuses one a live instance holds
// (pkg/teardown, spawn#1743). What remains is what has always remained for a
// creator the lease does not fence, in any scope: a launch whose
// RunInstances lands in a region after that read covered it and before the
// delete, a window about as long as one read of every enabled region.
//
// Each run records what the signals say with lifecycle Observe, as the one
// component that sees every activity signal of spawn: ACTIVE while one is
// live, IDLE (with idleSince) when none is. That record is also what ends an
// older spawn's ACTIVE, which records no time (libs v0.55.0), and what takes
// over a closing sentinel a closer that died left in the table (libs#88).
// Whether the scope is idle, and since when, is then judged from the item as
// observed, by the readers' timed rules (pkg/leasejudge: lifecycle InUse and
// IdleSince, spawn#1705), the rules lagotto and spawn-ts judge by. A live
// lease, a hold, or a creator's MarkActive or mark younger than an hour keeps
// the scope in use whatever the signals say (counted active), and idleness is
// measured from the last activity the item records, or from its stored
// idleSince when that is later: an older spawn's mark records no time but
// removes idleSince. A scope due is claimed with lifecycle ClaimIfUnchanged on
// exactly the item judged (lifecycle.ExpectOf) and the grace, so a creator
// that marked since the judgment, a hold, another claim or a stored idleSince
// younger than the grace refuses it.
//
// Each report releases the lease, which (lifecycle.Lease.Release) returns the
// scope to ACTIVE and stamps its last activity, restarting its grace: an
// account that stays idle is reported once per grace period, not on every
// run. A reap that left something for now (refused, failed, not run)
// releases it the same way; one that left nothing finishes it.
//
// Report mode writes only the lease, and only these: the Observe of every
// judged scope and, for a scope due, the claim, a heartbeat (Lease.Step,
// which footprint.Execute makes before each resource, in report mode too)
// and the release. Observe also
// removes a closing sentinel a dead closer left (a conditional DeleteItem of
// that one key, from libs v0.57.0; before, the scope's Observe failed until
// someone else removed it). The sweep never idles an item as judged
// (lifecycle SetIdleIfUnchanged: its own idle Observe is that write). Only
// reap finishes a lease (Lease.Finish) or closes a table
// (CloseTableIfEmpty). calque's item, when it exists, is written in either
// mode (calque#254): an idle Observe on a run that read calque whole and
// idle; on one that read it active or not whole, and in report mode once it
// is due, an ActivateIfUnchanged on the item as read, which restarts its
// grace and takes no lease. Only calque's reap claims it, and only that reap
// finishes it.
//
// # A stale lease (spawn#1762)
//
// A run that ends while it holds a lease (the invocation's 900 s timeout, a
// crash) neither releases nor finishes it. The lease stays claimed, and the
// scope in use, until its heartbeat is StaleAfter (20 min) old. The next
// write to the item that a run makes after that ends it: spawn's Observe
// (whichever verdict it records, it removes a stale lease), calque's idle
// Observe or ActivateIfUnchanged, or a ClaimIfUnchanged, which takes a stale
// lease over.
// The sweep compares the item as it read it with what that write left, and
// logs the lease it ended ("stale lease taken over by this run's
// observation|activation|claim", naming its holder, the step it last
// recorded and its last heartbeat), counted once, in
// account_idle_stale_takeovers or calque_idle_stale_takeovers. Taking it over
// is safe, and already was: the lease fences one teardown from another, and
// a stale lease is one no live holder can still act under (its next Step
// fails). The line exists so that such a run is seen.
//
// # Held plans (spawn#1684)
//
// A plan is HELD, never run, while either of these holds:
//
//   - for the global scope, any region the reaper covers has a lease that
//     cannot be read (the read or the Observe failed: a member role without
//     the grant there, DynamoDB failing, a closer still deleting the table).
//     The reaper cannot tell what that region's item holds (a creator's live
//     mark, a teardown's lease), and a read that fails counts against a
//     teardown here as everywhere in this sweep. It lifts by itself once the
//     lease can be read. A region no creator has marked does not hold the
//     global scope any more (spawn#1743, the owner's decision of
//     2026-12-18, amending spawn#1684's): it never lifted in a real account,
//     as users launch in a few of the covered regions, and a regional
//     teardown that finishes removes spawn's item from its region, leaving
//     it unmarked again. Every launch on spawn's IAM marks the global scope
//     instead (The lease). The regional scopes are judged as before: one no
//     creator has marked is skipped, never torn down.
//   - the footprint is incomplete for the scope: a listing failed whose rows
//     can keep a resource from deletion (pkg/aws FootprintGap; a gap in a
//     region holds that region's plan and the global one).
//
// In reap mode a held global scope is not claimed and nothing is planned or
// deleted; a scope held for an incomplete footprint (known only once it is
// claimed and its footprint read) is released with nothing planned. In
// report mode the full plan is still logged, every line labelled held=true,
// after a line giving the reason, so reports stay informative. A held plan is
// counted once (spawn#1689), in account_idle_held_unmarked when it is held for
// an unreadable region (the metric's name predates spawn#1743, when it also
// counted regions never marked, and is kept so that queries and alarms on it
// still read it), else in account_idle_held_incomplete, and the same in both
// modes: unreadable before the claim, incomplete once the footprint is read,
// whether or not a plan is then logged. It is not counted in
// account_idle_reported or account_idle_would_delete, and the self-hosted
// reaper never plans its own removal under one.
//
// How often a hold is logged differs by mode, and is left so (spawn#1689).
// Report mode claims and releases a held scope as it does any other, and the
// release restarts the grace: a hold is logged and counted once per grace
// period. Reap mode never claims a held global scope, so nothing restarts its
// grace: it stays due, and its hold is logged and counted on every run (every
// Schedule, 10 minutes by default) until the hold lifts. It is not
// rate-limited: the Lambda keeps no state between runs to limit it with, and
// a held reap is an account the owner has to act on (a covered region whose
// lease the member role cannot read), which a once-per-grace line would leave
// looking resolved for a day. So under reap, account_idle_held_unmarked is how
// many global scopes are held now, not how many holds began; alarm on it being
// non-zero, not on its sum. A scope held for an incomplete footprint is
// claimed and released in either mode, so it is once per grace in both.
const (
	accountIdleOff    = reaperconfig.ModeOff
	accountIdleReport = reaperconfig.ModeReport
	accountIdleReap   = reaperconfig.ModeReap
)

// defaultAccountIdleGrace is how long a scope must be idle before the sweep
// plans its teardown: the epic's 24 h.
const defaultAccountIdleGrace = reaperconfig.DefaultAccountIdleGrace

// leaseControlRegion is where the lifecycle table holding scope "global"
// lives: pkg/lifecyclemark.ControlRegion, which spawn's creators write (a
// test holds the two equal).
const leaseControlRegion = "us-east-1"

// leaseOwner names the reaper in the leases it takes.
const leaseOwner = "spawn-ttl-reaper"

// egressProxyTag is pkg/egressproxy/deploy.ProxyTag (a test holds the two
// equal), repeated so the reaper does not import the proxy's launch code.
const egressProxyTag = "spawn:egress-proxy"

// The infra-account tables whose records say an orchestrator is working for a
// member account. sweepsTable and pipelinesTable are pkg/sweep's and
// pkg/pipeline's (a test holds them equal); the schedules are
// pkg/scheduler.TableName. All in pkg/scheduler.TableRegion.
const (
	sweepsTable    = "spawn-sweep-orchestration"
	pipelinesTable = "spawn-pipeline-orchestration"
)

// activeQueueReasons are pkg/poolqueue's reasons for keeping a queue that
// mean it is (or may be) in use. The others (not a pool queue, untagged, not
// spawn's, the service's) say nothing about activity.
var activeQueueReasons = map[string]bool{
	poolqueue.KeepInUse:         true,
	poolqueue.KeepCountsUnknown: true,
	poolqueue.KeepNotEmpty:      true,
	poolqueue.KeepNoCreated:     true,
	poolqueue.KeepYoung:         true,
}

// parseAccountIdle maps REAPER_ACCOUNT_IDLE onto a mode. Unset and any
// unrecognised value are report, as for every deletion sweep added after the
// reaper shipped.
func parseAccountIdle(v string) string {
	if m, ok := reaperconfig.ParseMode(v); ok {
		return m
	}
	return accountIdleReport
}

// parseAccountIdleGrace reads REAPER_ACCOUNT_IDLE_GRACE ("24h", "2d", ...).
// Unset, unparseable or not positive is the default.
func parseAccountIdleGrace(v string) time.Duration {
	if strings.TrimSpace(v) == "" {
		return defaultAccountIdleGrace
	}
	d, err := reaperconfig.ParseAccountIdleGrace(v)
	if err != nil {
		log.Printf("invalid REAPER_ACCOUNT_IDLE_GRACE %q, using default %s", v, defaultAccountIdleGrace)
		return defaultAccountIdleGrace
	}
	return d
}

// leaseWaitTimeout bounds how long one lifecycle call of the sweep waits for
// a lease table (lifecycle Options.WaitTimeout, whose default is 10 min). Of
// the calls the sweep makes, only Observe waits so: it re-creates a table
// deleted since the Get before it, waits for it to become ACTIVE and, from
// libs v0.60.0 (libs#103), for it to accept the write. The sweep runs inside
// the reaper's one invocation (Timeout 900 s in template.yaml, every 10 min),
// last for each account but before the next account's TTL reaps, so a
// 10-minute wait would cost the accounts after it their reaping. A new table
// turns ACTIVE, and accepts writes, in seconds. Past the bound, Observe fails
// and the scope is skipped this run (lease unavailable), which tears nothing
// down.
const leaseWaitTimeout = 2 * time.Minute

// newLeaseClient is the lifecycle client for an account's lease tables, over
// cfg (the member role's credentials).
func newLeaseClient(cfg aws.Config) (*lifecycle.Client, error) {
	return lifecycle.New(leaseOptions(cfg))
}

// leaseOptions are newLeaseClient's options.
func leaseOptions(cfg aws.Config) lifecycle.Options {
	return lifecycle.Options{
		DynamoDB: func(region string) (lifecycle.API, error) {
			c := cfg.Copy()
			c.Region = region
			return dynamodb.NewFromConfig(c), nil
		},
		ControlRegion: leaseControlRegion,
		Owner:         leaseOwner,
		WaitTimeout:   leaseWaitTimeout,
	}
}

// infraTablesAPI is the one DynamoDB call the infra-account signals make, on
// the reaper's own credentials.
type infraTablesAPI interface {
	Scan(ctx context.Context, in *dynamodb.ScanInput, optFns ...func(*dynamodb.Options)) (*dynamodb.ScanOutput, error)
}

// infraActivity is what the infra account's tables say is working for each
// member account. err, when set, is why they could not all be read: then every
// account counts as active.
type infraActivity struct {
	byAccount map[string][]string
	err       error
}

func (a infraActivity) reasons(account string) []string {
	if a.err != nil {
		return []string{"the infra account's sweep, pipeline and schedule tables could not all be read: " + a.err.Error()}
	}
	return a.byAccount[account]
}

// infraReader reads the infra tables at most once per run for the verdicts,
// and afresh for each post-claim re-check.
type infraReader struct {
	api    infraTablesAPI
	now    func() time.Time
	cached *infraActivity
}

func (i *infraReader) get(ctx context.Context) infraActivity {
	if i.cached == nil {
		a := i.fresh(ctx)
		i.cached = &a
	}
	return *i.cached
}

func (i *infraReader) fresh(ctx context.Context) infraActivity {
	now := time.Now
	if i.now != nil {
		now = i.now
	}
	return readInfraActivity(ctx, i.api, now())
}

// readInfraActivity scans the three tables in full. Scan, not Query: no index
// is keyed on the target account, and a record the sweep did not see would
// hide a running orchestrator.
func readInfraActivity(ctx context.Context, api infraTablesAPI, now time.Time) infraActivity {
	if api == nil {
		return infraActivity{err: errors.New("no client for the infra account's tables")}
	}
	out := infraActivity{byAccount: map[string][]string{}}
	add := func(acct, why string) {
		if acct != "" {
			out.byAccount[acct] = append(out.byAccount[acct], why)
		}
	}
	scan := func(table, projection string, each func(map[string]ddbtypes.AttributeValue)) error {
		p := dynamodb.NewScanPaginator(api, &dynamodb.ScanInput{
			TableName:                aws.String(table),
			ProjectionExpression:     aws.String(projection),
			ExpressionAttributeNames: map[string]string{"#s": "status"},
		})
		for p.HasMorePages() {
			page, err := p.NextPage(ctx)
			var nf *ddbtypes.ResourceNotFoundException
			if errors.As(err, &nf) {
				// No such table in this account (a self-hosted reaper's own
				// account normally has none): no orchestrator works from it.
				return nil
			}
			if err != nil {
				return fmt.Errorf("scan %s: %w", table, err)
			}
			for _, it := range page.Items {
				each(it)
			}
		}
		return nil
	}
	var errs []error
	if err := scan(sweepsTable, "sweep_id, aws_account_id, user_id, #s", func(it map[string]ddbtypes.AttributeValue) {
		if st := avS(it, "status"); !sweepFinished(st) {
			add(firstOf(avS(it, "aws_account_id"), avS(it, "user_id")), fmt.Sprintf("sweep %s is %s", avS(it, "sweep_id"), orUnknown(st)))
		}
	}); err != nil {
		errs = append(errs, err)
	}
	if err := scan(pipelinesTable, "pipeline_id, user_id, #s", func(it map[string]ddbtypes.AttributeValue) {
		if st := avS(it, "status"); !pipelineFinished(st) {
			add(avS(it, "user_id"), fmt.Sprintf("pipeline %s is %s", avS(it, "pipeline_id"), orUnknown(st)))
		}
	}); err != nil {
		errs = append(errs, err)
	}
	if err := scan(scheduler.TableName, "schedule_id, aws_account_id, user_id, #s, execution_count, max_executions, end_after", func(it map[string]ddbtypes.AttributeValue) {
		if schedulePending(it, now) {
			add(firstOf(avS(it, "aws_account_id"), avS(it, "user_id")), fmt.Sprintf("schedule %s will still fire", avS(it, "schedule_id")))
		}
	}); err != nil {
		errs = append(errs, err)
	}
	out.err = errors.Join(errs...)
	return out
}

// sweepFinished: pkg/sweep's terminal statuses. Anything else, including an
// unknown or missing status, is still working.
func sweepFinished(status string) bool {
	switch status {
	case "COMPLETED", "FAILED", "CANCELLED":
		return true
	}
	return false
}

// pipelineFinished: pkg/pipeline.PipelineStatus.IsTerminal's statuses.
func pipelineFinished(status string) bool { return sweepFinished(status) }

// schedulePending: an active schedule that has executions left and has not
// ended. Unparseable limits count as pending.
func schedulePending(it map[string]ddbtypes.AttributeValue, now time.Time) bool {
	if avS(it, "status") != "active" {
		return false
	}
	if maxRaw := avN(it, "max_executions"); maxRaw != "" && maxRaw != "0" {
		var maxN, count int
		if _, err := fmt.Sscan(maxRaw, &maxN); err == nil {
			if _, err := fmt.Sscan(firstOf(avN(it, "execution_count"), "0"), &count); err == nil && count >= maxN {
				return false
			}
		}
	}
	if end := avS(it, "end_after"); end != "" {
		if t, err := time.Parse(time.RFC3339Nano, end); err == nil && !t.IsZero() && t.Year() > 1 && now.After(t) {
			return false
		}
	}
	return true
}

func avS(it map[string]ddbtypes.AttributeValue, k string) string {
	if v, ok := it[k].(*ddbtypes.AttributeValueMemberS); ok {
		return v.Value
	}
	return ""
}

func avN(it map[string]ddbtypes.AttributeValue, k string) string {
	if v, ok := it[k].(*ddbtypes.AttributeValueMemberN); ok {
		return v.Value
	}
	return ""
}

func firstOf(vs ...string) string {
	for _, v := range vs {
		if v != "" {
			return v
		}
	}
	return ""
}

func orUnknown(s string) string {
	if s == "" {
		return "of unknown status"
	}
	return s
}

// verdict is what was active in each scope of one account: a scope with no
// reasons is idle.
type verdict struct {
	scopes map[string][]string
}

func (v verdict) add(scope, why string) {
	v.scopes[scope] = append(v.scopes[scope], why)
}

func (v verdict) reasons(scope string) []string { return v.scopes[scope] }

func (v verdict) anyActive() bool {
	for _, rs := range v.scopes {
		if len(rs) > 0 {
			return true
		}
	}
	return false
}

// liveInstanceStates are the states in which an instance holds what it uses:
// pending through stopped.
var liveInstanceStates = []string{"pending", "running", "shutting-down", "stopping", "stopped"}

// accountVerdict reads every activity signal of acct, for each region judged
// (regions: REAPER_REGIONS, and the regions the self-removal adds, spawn#1830)
// and the global scope. calque, when not nil, is what calque's footprint said
// of its activity earlier in this run (calqueScope, "" for idle), used
// instead of reading the footprint again; nil reads it afresh, as the
// re-check after a claim does.
func (r *reaper) accountVerdict(ctx context.Context, acct account, regions []string, infra infraActivity, now time.Time, calque *string) verdict {
	v := verdict{scopes: map[string][]string{lifecycle.ScopeGlobal: nil}}
	for _, region := range regions {
		v.scopes[region] = nil
	}
	everywhere := func(why string) {
		for scope := range v.scopes {
			v.add(scope, why)
		}
	}
	for _, why := range infra.reasons(acct.accountID) {
		everywhere("infra: " + why)
	}

	// Pool workers, once for the account, over every enabled region, the
	// regions read at once (spawn#1839).
	var inUse poolqueue.InUse
	var inUseErr error
	var enabled []string
	if acct.regionsFor == nil {
		inUseErr = errors.New("no way to list the account's enabled regions")
	} else if enabled, inUseErr = instancerole.EnabledRegions(ctx, acct.regionsFor(), regions...); inUseErr == nil {
		regs := make(map[string]instancerole.EC2Describer, len(enabled))
		for _, region := range enabled {
			regs[region] = acct.ec2For(region)
		}
		inUse, inUseErr = poolqueue.WorkersInUseConcurrently(ctx, regs, readConcurrency)
	}
	if inUseErr != nil {
		everywhere("pool workers could not be read: " + inUseErr.Error())
	}

	// The global scope also sees instances in regions the reaper does not
	// judge: IAM is used wherever an instance runs. (A failed region listing
	// already made every scope active, above.)
	scanned := map[string]bool{}
	for _, region := range regions {
		scanned[region] = true
	}
	var others []string
	for _, region := range enabled {
		if !scanned[region] {
			others = append(others, region)
		}
	}
	// Each judged region's signals, and each other region's instances, read
	// at once (eachRead, spawn#1839), each into its own slot, then added in
	// the order they always were: the judged regions', then the others'.
	signals := make([][]string, len(regions))
	live := make([]string, len(others))
	eachRead(len(regions)+len(others), func(i int) {
		if i < len(regions) {
			signals[i] = r.regionSignals(ctx, acct, regions[i], inUse, inUseErr == nil, now)
			return
		}
		live[i-len(regions)] = liveInstances(ctx, acct.ec2For(others[i-len(regions)]))
	})
	for i, region := range regions {
		for _, why := range signals[i] {
			v.add(region, why)
			v.add(lifecycle.ScopeGlobal, region+": "+why)
		}
	}
	for i, region := range others {
		if live[i] != "" {
			v.add(lifecycle.ScopeGlobal, region+": "+live[i])
		}
	}

	// calque, only when spawn's own signals say idle: it cannot change an
	// active verdict, and its inventory lists every enabled region.
	if !v.anyActive() {
		var why string
		if calque != nil {
			why = *calque
		} else {
			why = r.calqueActivity(ctx, acct, now)
		}
		if why != "" {
			everywhere("calque: " + why)
		}
	}
	return v
}

// regionSignals are the member-account signals of one region.
func (r *reaper) regionSignals(ctx context.Context, acct account, region string, inUse poolqueue.InUse, inUseKnown bool, now time.Time) []string {
	var out []string
	if why := liveInstances(ctx, acct.ec2For(region)); why != "" {
		out = append(out, why)
	}
	if why := liveEgressProxies(ctx, acct.ec2For(region)); why != "" {
		out = append(out, why)
	}
	if acct.fsxFor == nil {
		out = append(out, "no FSx client, so filesystems could not be read")
	} else if why := fsxInUse(ctx, acct.fsxFor(region), now); why != "" {
		out = append(out, why)
	}
	switch {
	case acct.sqsFor == nil:
		out = append(out, "no SQS client, so pool queues could not be read")
	case inUseKnown:
		res, err := poolqueue.Sweep(ctx, acct.sqsFor(region), nil, inUse, poolqueue.Options{
			Account: acct.accountID, Region: region, Now: now, Delete: false,
		})
		if err != nil {
			out = append(out, "pool queues could not be read: "+err.Error())
			break
		}
		for _, d := range res.Queues {
			if !d.Delete && (activeQueueReasons[d.Reason] || d.Err != nil) {
				out = append(out, fmt.Sprintf("pool queue %s: %s", d.Name, d.Reason))
			}
		}
	}
	return out
}

// liveInstances is why spawn's instances make the region active, or "".
func liveInstances(ctx context.Context, api ec2API) string {
	n, err := countInstances(ctx, api, []ec2types.Filter{
		{Name: aws.String(tagprefix.FilterTag("managed")), Values: []string{"true"}},
		{Name: aws.String("instance-state-name"), Values: liveInstanceStates},
	})
	switch {
	case err != nil:
		return "instances could not be read: " + err.Error()
	case n > 0:
		return fmt.Sprintf("%d spawn instance(s) pending through stopped", n)
	}
	return ""
}

// liveEgressProxies is why the region's egress proxies make it active, or "".
func liveEgressProxies(ctx context.Context, api ec2API) string {
	n, err := countInstances(ctx, api, []ec2types.Filter{
		{Name: aws.String("tag-key"), Values: []string{egressProxyTag}},
		{Name: aws.String("instance-state-name"), Values: liveInstanceStates},
	})
	switch {
	case err != nil:
		return "egress proxies could not be read: " + err.Error()
	case n > 0:
		return fmt.Sprintf("%d egress proxy instance(s)", n)
	}
	return ""
}

func countInstances(ctx context.Context, api ec2API, filters []ec2types.Filter) (int, error) {
	if api == nil {
		return 0, errors.New("no EC2 client")
	}
	n := 0
	p := ec2.NewDescribeInstancesPaginator(api, &ec2.DescribeInstancesInput{Filters: filters})
	for p.HasMorePages() {
		page, err := p.NextPage(ctx)
		if err != nil {
			return 0, err
		}
		for _, rv := range page.Reservations {
			n += len(rv.Instances)
		}
	}
	return n, nil
}

// fsxInUse is why spawn's FSx filesystems make the region active, or "": one
// being created or changed, or younger than ephemeralOrphanGrace (made for a
// launch that has not tagged its instance yet).
func fsxInUse(ctx context.Context, api fsxAPI, now time.Time) string {
	p := fsx.NewDescribeFileSystemsPaginator(api, &fsx.DescribeFileSystemsInput{})
	var why []string
	for p.HasMorePages() {
		page, err := p.NextPage(ctx)
		if err != nil {
			return "FSx filesystems could not be read: " + err.Error()
		}
		for _, f := range page.FileSystems {
			managed := false
			for _, t := range f.Tags {
				if aws.ToString(t.Key) == tagprefix.Tag("managed") && aws.ToString(t.Value) == "true" {
					managed = true
				}
			}
			if !managed {
				continue
			}
			id := aws.ToString(f.FileSystemId)
			switch f.Lifecycle {
			case fsxtypes.FileSystemLifecycleCreating, fsxtypes.FileSystemLifecycleUpdating:
				why = append(why, fmt.Sprintf("FSx %s is %s", id, f.Lifecycle))
			case fsxtypes.FileSystemLifecycleDeleting, fsxtypes.FileSystemLifecycleFailed:
			default:
				if c := aws.ToTime(f.CreationTime); !c.IsZero() && now.Sub(c) < ephemeralOrphanGrace {
					why = append(why, fmt.Sprintf("FSx %s was created %s ago", id, now.Sub(c).Round(time.Minute)))
				}
			}
		}
	}
	return strings.Join(why, "; ")
}

// calqueActivity is why calque's footprint makes the account active, or "".
// A listing calque could not complete is classed active by calquefootprint
// itself, so it counts here too.
func (r *reaper) calqueActivity(ctx context.Context, acct account, now time.Time) string {
	if acct.calqueFor == nil {
		return ""
	}
	_, why := readCalque(ctx, acct, now)
	return why
}

// readCalque reads calque's footprint, and says why it makes calque active
// ("" for idle). A footprint that could not be read is nil, and active.
func readCalque(ctx context.Context, acct account, now time.Time) (*calquefootprint.Footprint, string) {
	fp, err := acct.calqueFor(ctx, now)
	if err != nil {
		return nil, "its footprint could not be read: " + err.Error()
	}
	if fp == nil || fp.Report == nil {
		return nil, "its footprint came back empty-handed"
	}
	return fp, calqueActiveIn(fp)
}

// calqueActiveIn is why fp makes calque active, or "": a resource classed
// active, or a listing that failed.
func calqueActiveIn(fp *calquefootprint.Footprint) string {
	var why []string
	for _, res := range fp.Report.Resources {
		if res.Class == footprint.ClassActive {
			why = append(why, fmt.Sprintf("%s %s is active", res.Type, res.Name))
		}
	}
	if len(fp.Incomplete) > 0 {
		why = append(why, "listings failed: "+strings.Join(fp.Incomplete, ", "))
	}
	sort.Strings(why)
	return strings.Join(why, "; ")
}

// sweepAccountIdle runs the account-idle sweep for one account.
func (r *reaper) sweepAccountIdle(ctx context.Context, acct account, infra *infraReader, now time.Time, sum *Summary) {
	// Unset is off here: configure always sets a mode (report by default),
	// so only a reaper built without one, in a test, has none.
	if r.accountIdle == accountIdleOff || r.accountIdle == "" {
		return
	}
	// A reap this reaper runs as report, said with every account's lines
	// (reapSwitch.confirmed).
	for _, w := range r.reapUnconfirmed {
		log.Printf("account-idle: account=%s: %s", acct.accountID, w)
	}
	// Never in the infra account, nor one the reaper could not identify
	// (#750, #1660): first, before any read.
	if err := GuardTeardown(acct.accountID); err != nil {
		log.Printf("account-idle: account=%s: refused: %v", acct.label, err)
		// An account, not a row: see Summary.AccountIdleRefused.
		sum.AccountIdleRefused++
		return
	}
	if acct.lease == nil {
		log.Printf("account-idle: account=%s: lease unavailable (no lifecycle client); skipped", acct.accountID)
		sum.AccountIdleLeaseUnavailable++
		return
	}
	// How long the sweep has run, and how much of the invocation is left, at
	// each phase below and at its end (logMargin, spawn#1839).
	began := time.Now()
	defer logMargin(ctx, acct, "done", began)
	grace := r.accountIdleGrace
	if grace <= 0 {
		grace = defaultAccountIdleGrace
	}
	// calque's scope first, on its own item (calque#254, accountidle_reap.go):
	// its turn, when due, ends before any of spawn's leases is claimed, and
	// before spawn's footprint is read. What it found of calque's activity
	// is the verdict's calque signal: an item that cannot be read, or is in
	// use, counts as calque active, for every scope (the cross-tool hold).
	cq := r.calqueScope(ctx, acct, grace, now, sum)
	logMargin(ctx, acct, "calque", began)
	var calqueSeen *string
	if cq.read {
		calqueSeen = &cq.footprint
	}
	// The regions judged: REAPER_REGIONS and, while the reaper may remove
	// itself from this account, every other enabled region spawn has marked
	// (spawn#1830, selfremoval.go), so that its removal leaves no lease
	// behind. Any other reaper judges REAPER_REGIONS alone, as before.
	selfRemoval := r.selfRemovalApplies(acct)
	regions := r.regions
	var unscanned unscannedRegions
	if selfRemoval {
		unscanned = r.readUnscanned(ctx, acct)
		regions = append(append([]string{}, r.regions...), unscanned.marked...)
	}
	v := r.accountVerdict(ctx, acct, regions, infra.get(ctx), now, calqueSeen)
	scopes := append(append([]string{}, regions...), lifecycle.ScopeGlobal)

	// First every scope's observation, then the claims: the self-hosted
	// reaper's own removal (selfremoval.go) needs every scope judged before
	// any is claimed.
	judged := make([]scopeJudgment, 0, len(scopes))
	for _, scope := range scopes {
		j := scopeJudgment{scope: scope, reasons: v.reasons(scope)}
		active := len(j.reasons) > 0
		it, exists, err := acct.lease.Get(ctx, fs.Tool, scope)
		switch {
		case err != nil:
			log.Printf("account-idle: account=%s region=%s: lease unavailable (%s): %v; skipped", acct.accountID, scope, classifyScanError(err), err)
			sum.AccountIdleLeaseUnavailable++
			j.state = scopeUnavailable
			judged = append(judged, j)
			continue
		case !exists || it.Epoch == 0:
			log.Printf("account-idle: account=%s region=%s: lease unavailable: no spawn creator has marked this scope active "+
				"(spawn has not run here, or its users cannot write %s); never idle-torn-down; skipped", acct.accountID, scope, lifecycle.TableName)
			sum.AccountIdleLeaseUnavailable++
			j.state = scopeUnmarked
			judged = append(judged, j)
			continue
		}
		sum.AccountIdleScopes++
		// A lease left stale by a run that died is ended by this
		// observation, or by the claim below (A stale lease).
		stale := staleLease(acct.lease, it)
		// The signals' verdict, recorded; then the item as it now stands is
		// judged by the timed rules (see The lease).
		observed, _, err := acct.lease.Observe(ctx, fs.Tool, scope, active)
		if err != nil {
			log.Printf("account-idle: account=%s region=%s: lease unavailable, observe failed (%s): %v; skipped", acct.accountID, scope, classifyScanError(err), err)
			sum.AccountIdleLeaseUnavailable++
			j.state = scopeUnavailable
			judged = append(judged, j)
			continue
		}
		if staleLeaseEnded(stale, observed) {
			tookOverStaleLease(acct, string(fs.Tool), scope, stale, "observation", now, sum)
		}
		j.item = observed
		inUse := leasejudge.WhyInUse(acct.lease, observed)
		j.idleFor = leasejudge.IdleFor(acct.lease, observed, now)
		switch {
		case active:
			sum.AccountIdleActive++
			log.Printf("account-idle: account=%s region=%s: active: %s", acct.accountID, scope, strings.Join(j.reasons, "; "))
			j.state = scopeActive
		case inUse != "":
			sum.AccountIdleActive++
			log.Printf("account-idle: account=%s region=%s: active: in use by the lease: %s", acct.accountID, scope, inUse)
			j.state = scopeActive
		case j.idleFor < grace:
			sum.AccountIdleWaiting++
			log.Printf("account-idle: account=%s region=%s: idle for %s of the %s grace", acct.accountID, scope, j.idleFor.Round(time.Minute), grace)
			j.state = scopeWaiting
		default:
			j.state = scopeDue
		}
		judged = append(judged, j)
	}
	logMargin(ctx, acct, "judged", began)

	held, waiting := false, []string(nil)
	if selfRemoval {
		held, waiting = holdForSelfRemoval(judged)
	}
	unreadable := unreadableHold(judged)
	var fp *idleFootprint
	reported, heldScopes := map[string]bool{}, map[string]bool{}
	// regionalEnds are the regional scopes whose reap this run did not
	// finish their lease (spawn#1832, regionalLeaseBlocker), and
	// unfinished those whose lease it was to finish and could not, for a
	// reason other than a creator taking it (spawn#1761).
	regionalEnds := map[string]leaseEnd{}
	unfinished := map[string]error{}
	for _, j := range judged {
		if j.state != scopeDue {
			continue
		}
		logMargin(ctx, acct, j.scope, began)
		scope := j.scope
		// removal is the global scope's self-removal, once planned.
		var removal removalOutcome
		if held {
			sum.AccountIdleHeld++
			log.Printf("account-idle: account=%s region=%s: idle for %s, past the grace; held until %s are too, so the reaper's "+
				"own removal is planned in the same run (spawn#1655)", acct.accountID, scope, j.idleFor.Round(time.Minute), strings.Join(waiting, ", "))
			continue
		}
		h := planHold{}
		if scope == lifecycle.ScopeGlobal {
			h.unreadable = unreadable
		}
		if h.unreadable != "" {
			// Counted here, before the claim, in either mode, so report and
			// reap count the same holds whatever follows (spawn#1689): a
			// claim that fails, activity at the re-check, no footprint.
			sum.AccountIdleHeldUnmarked++
		}
		if h.unreadable != "" && r.accountIdle == accountIdleReap {
			// Reap holds before the claim: nothing is claimed, planned or
			// deleted while a covered region's lease cannot be read.
			heldScopes[scope] = true
			log.Printf("account-idle: account=%s region=%s: idle for %s, past the grace; held: %s; not claimed, nothing planned or deleted",
				acct.accountID, scope, j.idleFor.Round(time.Minute), h.unreadable)
			if selfRemoval {
				sum.SelfRemovalBlocked++
				log.Printf("reaper-selfremoval: account=%s: not planned: the global scope is held: %s", acct.accountID, h.unreadable)
			}
			continue
		}
		// Exactly as judged: anything that changed the item since (a creator
		// marked, a hold, another claim) refuses the claim. The grace is
		// passed too, so the stored idleSince, which every MarkActive of
		// any version removes, must also be past it.
		lease, err := acct.lease.ClaimIfUnchanged(ctx, fs.Tool, scope, grace, lifecycle.ExpectOf(j.item, true))
		if err != nil {
			log.Printf("account-idle: account=%s region=%s: not claimed: %v", acct.accountID, scope, err)
			continue
		}
		sum.AccountIdleClaimed++
		if j.item.Lease != nil {
			// ClaimIfUnchanged claims an item that carries a lease only by
			// taking a stale one over, and this one did.
			tookOverStaleLease(acct, string(fs.Tool), scope, j.item.Lease, "claim", now, sum)
		}
		// Re-read every signal now that the lease stops new creators: activity
		// that started since the verdict above releases the claim.
		recheck := r.accountVerdict(ctx, acct, regions, infra.fresh(ctx), now, nil)
		if scope == lifecycle.ScopeGlobal {
			// The cross-tool hold, read again: a calque creator that marked
			// since calque's scope was judged.
			if why := calqueItemHold(ctx, acct); why != "" {
				recheck.add(scope, "calque: "+why)
			}
		}
		if again := recheck.reasons(scope); len(again) > 0 {
			sum.AccountIdleReleased++
			log.Printf("account-idle: account=%s region=%s: active again after the claim (%s); released", acct.accountID, scope, strings.Join(again, "; "))
			releaseLease(ctx, lease, acct.accountID, scope)
			continue
		}
		if fp == nil && acct.footprintFor != nil {
			refs := r.roleReferences(ctx)
			f := acct.footprintFor(ctx, regions, refs, now)
			if r.spawnReaps() && acct.reaperFor != nil {
				// One deleter for every scope's plan (spawn#1743), built
				// with the footprint, once a plan is needed.
				f.reaper = acct.reaperFor(refs, now)
			}
			fp = &f
		}
		if fp != nil {
			h.incomplete = incompleteHold(scope, fp.gaps)
		}
		if h.unreadable == "" && h.incomplete != "" {
			// Each held plan is counted once: as unreadable (above) when it
			// is, else here, before reportScope, whose early returns would
			// otherwise leave it uncounted in report mode (spawn#1689).
			sum.AccountIdleHeldIncomplete++
		}
		// calque's turn on spawn's global turn, when calque's scope was not
		// judged on its own item this run (it had none) and calque reaps:
		// before spawn's global plan, whose managed policies calque's roles
		// may hold (accountidle_reap.go). When it was judged, its turn has
		// run or been refused already, and is not run again: the global
		// lease ends by what it left.
		calqueLeft, calqueDeleted, calqueUnfinished := "", 0, ""
		if scope == lifecycle.ScopeGlobal && cq.judged {
			calqueLeft, calqueDeleted, calqueUnfinished = cq.left, cq.deleted, cq.unfinished
		}
		calqueReaped := scope == lifecycle.ScopeGlobal && !cq.judged && h.none() && r.calqueReaps()
		if calqueReaped {
			calqueLeft, calqueDeleted, calqueUnfinished = r.reapCalque(ctx, acct, grace, now, sum)
			// The cross-tool hold, read once more (spawn#1785): calque had
			// no item at this run's first read, nor at the re-check, but a
			// calque creator may have made or marked one since, during
			// calque's turn. It releases the lease as the re-check does,
			// before anything of spawn's global plan is run.
			if why := calqueItemHold(ctx, acct); why != "" {
				sum.AccountIdleReleased++
				log.Printf("account-idle: account=%s region=%s: active again after calque's turn (calque: %s); released", acct.accountID, scope, why)
				releaseLease(ctx, lease, acct.accountID, scope)
				continue
			}
		}
		end := endRelease
		if r.spawnReaps() {
			var ran bool
			if ran, end = r.reapScope(ctx, acct, scope, fp, lease, h, sum); ran {
				reported[scope] = true
				if scope != lifecycle.ScopeGlobal && end != endFinish {
					// spawn#1832: judged again a grace from now (released)
					// or by its new holder (lost), so the reaper must stay.
					regionalEnds[scope] = end
				}
			}
		} else if r.reportScope(ctx, acct, scope, fp, lease, h, sum) {
			reported[scope] = true
		}
		if !h.none() {
			heldScopes[scope] = true
		}
		if scope == lifecycle.ScopeGlobal {
			// Report mode logs calque's verdicts with the plan, held or not;
			// reap logs nothing for a plan it holds. Not when calque's scope
			// was judged on its own item: its own turn reports it, once per
			// grace.
			if !cq.judged && !calqueReaped && (h.none() || r.accountIdle != accountIdleReap) {
				calqueLeft = r.reportCalque(ctx, acct, now)
			}
			switch {
			case end != endFinish:
			case calqueLeft != "":
				// A finished global scope is not judged again until a spawn
				// creator marks it: keep it while calque has anything left.
				end = endRelease
				log.Printf("account-idle: account=%s region=%s: spawn's plan is done, but the lease is released, not finished: %s", acct.accountID, scope, calqueLeft)
			case calqueDeleted > 0 && !cq.judged:
				// spawn's plan was made from a footprint read before
				// calque's turn: a spored policy that a calque role held
				// then was kept with it, though the role is gone now. The
				// next run plans from a fresh footprint (spawn#1657).
				end = endRelease
				log.Printf("account-idle: account=%s region=%s: spawn's plan is done, but the lease is released, not finished: calque deleted %d resource(s) after spawn's footprint was read; the next run plans what they held",
					acct.accountID, scope, calqueDeleted)
			case calqueDeleted > 0:
				// calque's turn ran first, so spawn's footprint was read
				// after its deletes; but IAM lists a deleted role for a
				// while, and spawn's plan would then have kept what it held.
				// The next run plans again.
				end = endRelease
				log.Printf("account-idle: account=%s region=%s: spawn's plan is done, but the lease is released, not finished: calque deleted %d resource(s) earlier in this run, which IAM may still list; the next run plans what they held",
					acct.accountID, scope, calqueDeleted)
			}
			// Global is the last scope: every other one has been judged
			// and, if it was due, reported. The removal is planned only
			// after a run that leaves the global scope nothing to do on a
			// later one (spawn#1761, selfRemovalLeaseBlocker). Under reap,
			// one not carried out keeps the global scope for a later run
			// (selfRemovalLeaseEnd).
			if selfRemoval {
				leaseWhy := selfRemovalLeaseBlocker(r.spawnReaps(), end, calqueDeleted)
				switch why := selfRemovalBlocker(judged, reported, heldScopes); {
				case !h.none():
					sum.SelfRemovalBlocked++
					log.Printf("reaper-selfremoval: account=%s: not planned: the global scope is held: %s", acct.accountID, h.String())
				case why != "":
					sum.SelfRemovalBlocked++
					log.Printf("reaper-selfremoval: account=%s: not planned: %s", acct.accountID, why)
				case regionalLeaseBlocker(regionalEnds) != "":
					sum.SelfRemovalBlocked++
					log.Printf("reaper-selfremoval: account=%s: not planned: %s", acct.accountID, regionalLeaseBlocker(regionalEnds))
				case unfinishedLeaseBlocker(unfinished) != "":
					sum.SelfRemovalBlocked++
					log.Printf("reaper-selfremoval: account=%s: not planned: %s", acct.accountID, unfinishedLeaseBlocker(unfinished))
				case unscanned.blocker() != "":
					// A region outside REAPER_REGIONS that could not be read
					// (spawn#1830): it is not judged, so it holds the removal.
					sum.SelfRemovalBlocked++
					log.Printf("reaper-selfremoval: account=%s: not planned: %s", acct.accountID, unscanned.blocker())
				case calqueUnfinished != "":
					// calque's lease, which its turn was to finish, was not
					// (spawn#1761): calque is judged again.
					sum.SelfRemovalBlocked++
					log.Printf("reaper-selfremoval: account=%s: not planned: %s", acct.accountID, calqueUnfinished)
				case leaseWhy != "":
					sum.SelfRemovalBlocked++
					log.Printf("reaper-selfremoval: account=%s: not planned: %s", acct.accountID, leaseWhy)
				default:
					removal = r.removeSelf(ctx, acct, lease, now, sum)
				}
				end = r.selfRemovalLeaseEnd(acct, end, removal)
			}
		}
		if !r.spawnReaps() {
			// Report: the lease goes back as it always has.
			releaseLease(ctx, lease, acct.accountID, scope)
			continue
		}
		endErr := r.endLease(ctx, acct, string(fs.Tool), scope, lease, end, true, sum)
		if removal.committed && end != endFinishLeavingResidue {
			// The reaper is going, and its global lease was not finished
			// with the marker (lost, or released): the marker is written
			// alone (spore-host/libs#118).
			r.markResidue(ctx, acct)
		}
		if err := endErr; err != nil && scope != lifecycle.ScopeGlobal {
			// A regional lease the reap was to finish and could not (taken
			// by a creator after the reap's last heartbeat, or a write that
			// failed) goes stale, and the scope is judged again: the reaper
			// must stay for it (spawn#1832, spawn#1761).
			if errors.Is(err, lifecycle.ErrLeaseLost) {
				regionalEnds[scope] = endLost
			} else {
				unfinished[scope] = err
			}
		}
	}
}

// idleFootprint is what account.footprintFor gives the sweep: spawn's
// footprint, the listings it could not complete that leave a plan a blind
// spot (pkg/aws FootprintGap), and a deleter that re-checks a plan and
// cannot delete. reaper is the deleter that does delete (pkg/teardown.NewAccountIdle),
// set by the sweep only when spawn reaps (account.reaperFor).
type idleFootprint struct {
	report  *footprint.Report
	gaps    []spawnaws.FootprintGap
	deleter footprint.Deleter
	reaper  footprint.Deleter
}

// planHold is why a due scope's plan is held (spawn#1684): unreadable for
// the global scope while a covered region's lease cannot be read, incomplete
// while its footprint has a gap in the scope. Empty strings: not held.
type planHold struct {
	unreadable, incomplete string
}

func (h planHold) none() bool { return h.unreadable == "" && h.incomplete == "" }

func (h planHold) String() string {
	var why []string
	for _, w := range []string{h.unreadable, h.incomplete} {
		if w != "" {
			why = append(why, w)
		}
	}
	return strings.Join(why, "; ")
}

// unreadableHold is why the global scope is held while a region the reaper
// covers has a lease that cannot be read or observed (spawn#1684): "" once
// every covered region's can be. A region no creator has marked does not
// hold it (spawn#1743): every launch on spawn's IAM marks the global scope
// itself, so the global lease fences a launch there.
func unreadableHold(js []scopeJudgment) string {
	var unreadable []string
	covered := 0
	for _, j := range js {
		if j.scope == lifecycle.ScopeGlobal {
			continue
		}
		covered++
		if j.state == scopeUnavailable {
			unreadable = append(unreadable, j.scope)
		}
	}
	if len(unreadable) == 0 {
		return ""
	}
	sort.Strings(unreadable)
	return fmt.Sprintf("lease unreadable in %d of %d covered regions (the lease of %s could not be read or updated): "+
		"what is in use there cannot be told, so the global scope is held until it can be read (spawn#1684)",
		len(unreadable), covered, strings.Join(unreadable, ", "))
}

// incompleteHold is why scope's plan is held for its footprint's gaps: any
// gap holds the global scope, a region's gap that region's. "" when none
// applies.
func incompleteHold(scope string, gaps []spawnaws.FootprintGap) string {
	var why []string
	for _, g := range gaps {
		if scope == lifecycle.ScopeGlobal || g.Region == scope {
			why = append(why, g.Warning)
		}
	}
	if len(why) == 0 {
		return ""
	}
	return "the footprint is incomplete, listings failed: " + strings.Join(why, "; ")
}

// roleReferences are the schedules that name per-task roles, for the plan's
// re-checks. When they cannot be read the plan keeps every per-task role, as
// `spawn teardown` does.
func (r *reaper) roleReferences(ctx context.Context) instancerole.References {
	refs, err := instancerole.CollectReferences(ctx, r.roleRefs...)
	if err != nil {
		log.Printf("account-idle: the schedules that may name spawn-instance-* roles could not be read, so the report keeps every one: %v", err)
		return instancerole.References{}
	}
	return refs
}

func releaseLease(ctx context.Context, lease *lifecycle.Lease, account, scope string) {
	if err := lease.Release(ctx); err != nil {
		log.Printf("account-idle: account=%s region=%s: release the lease: %v", account, scope, err)
	}
}

// staleLease is the lease on it, as this run read it, when that lease is
// stale (lifecycle LeaseStale: no heartbeat for StaleAfter), else nil. See
// A stale lease.
func staleLease(c *lifecycle.Client, it lifecycle.Item) *lifecycle.LeaseInfo {
	if it.Lease == nil || !c.LeaseStale(it) {
		return nil
	}
	l := *it.Lease
	return &l
}

// staleLeaseEnded reports whether after, the item as this run's write left
// it, no longer carries stale (false for no stale lease).
func staleLeaseEnded(stale *lifecycle.LeaseInfo, after lifecycle.Item) bool {
	return stale != nil && (after.Lease == nil || after.Lease.Token != stale.Token)
}

// tookOverStaleLease logs and counts a stale lease that this run's write
// (by: "observation", "activation" or "claim") ended, for spawn's scope or
// calque's item (spawn#1762, A stale lease).
func tookOverStaleLease(acct account, tool, scope string, stale *lifecycle.LeaseInfo, by string, now time.Time, sum *Summary) {
	where := "region=" + scope
	if tool == string(calquefootprint.Tool) {
		where = "tool=calque"
		sum.CalqueIdleStaleTakeovers++
	} else {
		sum.AccountIdleStaleTakeovers++
	}
	step := ""
	if stale.Step != "" {
		step = fmt.Sprintf(", at step %q", stale.Step)
	}
	why := "its holder ended without releasing or finishing it"
	if stale.Owner == leaseOwner {
		why = "a reaper run ended without releasing or finishing it, most likely an invocation that timed out mid-teardown"
	}
	log.Printf("account-idle: account=%s %s: stale lease taken over by this run's %s: held by %s%s, last heartbeat %s (%s before this run): %s",
		acct.accountID, where, by, stale.Owner, step, stale.Heartbeat.UTC().Format(time.RFC3339), now.Sub(stale.Heartbeat).Round(time.Minute), why)
}

// reportScope runs the plan for scope in report mode, under the real lease,
// and logs every row and the summary line. It reports whether the plan was
// run unheld.
//
// A held plan (h) is not run in reap mode: one line says why, and nothing is
// planned. In report mode it is run and logged in full, after a line giving
// the reason, with every line labelled held=true; it is not counted as
// reported or would-delete (the caller has counted it held).
func (r *reaper) reportScope(ctx context.Context, acct account, scope string, fp *idleFootprint, lease *lifecycle.Lease, h planHold, sum *Summary) bool {
	if fp == nil || fp.report == nil || fp.deleter == nil {
		log.Printf("account-idle: account=%s region=%s: idle past the grace, but no footprint could be planned", acct.accountID, scope)
		return false
	}
	rep := fp.report
	if rep.Account != acct.accountID {
		// The plan is for one account, and the deleter refuses any other.
		log.Printf("account-idle: account=%s region=%s: the footprint is for account %q; not reported", acct.accountID, scope, rep.Account)
		return false
	}
	// A held plan is counted by the caller, once, before this is called.
	isHeld := !h.none()
	if isHeld && r.accountIdle == accountIdleReap {
		log.Printf("account-idle: account=%s region=%s: held: %s; released, nothing planned or deleted", acct.accountID, scope, h)
		return false
	}
	// label is inserted after region= in every line of a held plan.
	label := ""
	if isHeld {
		label = " held=true"
		log.Printf("account-idle REPORT account=%s region=%s held=true reason=%q", acct.accountID, scope, h.String())
	}
	for _, w := range rep.Warnings {
		log.Printf("account-idle REPORT account=%s region=%s%s warning=%q", acct.accountID, scope, label, w)
	}
	plan, err := footprint.NewPlan(fs.Tool, fs.Patterns, scopeResources(rep, scope))
	if err != nil {
		log.Printf("account-idle: account=%s region=%s: plan: %v", acct.accountID, scope, err)
		return false
	}
	// Report mode, always: reap is spawn#1657. What is in use is refused,
	// with why (as planned, or at the re-check: teardown.InUse), not failed.
	res, err := footprint.Execute(ctx, plan, footprint.ModeReport, fp.deleter, lease)
	if res == nil {
		log.Printf("account-idle: account=%s region=%s: execute: %v", acct.accountID, scope, err)
		return false
	}
	for _, a := range res.Actions {
		why := a.Reason
		if a.Err != nil {
			why = a.Err.Error()
		}
		log.Printf("account-idle REPORT account=%s region=%s%s outcome=%s type=%s name=%s arn=%s reason=%q",
			acct.accountID, scope, label, a.Outcome, a.Type, a.Name, a.ARN, why)
	}
	// kept= is every row that is not would-delete: kept (left for good),
	// refused (in use, or in a bucket's grace: left for now), skipped (what
	// a refused or failed row depends on) and failed alike, and so is
	// Summary.AccountIdleKept. Report mode deletes nothing, so the sum is
	// enough today. TODO(#1657): split failed (and refused) from kept before
	// reap is enabled, so that a failure is counted and alarmed on, not
	// read as left for good.
	would := res.Count(footprint.OutcomeWouldDelete)
	kept := len(res.Actions) - would
	log.Printf("account-idle REPORT account=%s region=%s%s would_delete=%d kept=%d", acct.accountID, scope, label, would, kept)
	if errors.Is(err, lifecycle.ErrLeaseLost) {
		log.Printf("account-idle: account=%s region=%s: the lease was lost mid-report (a creator marked the scope active)", acct.accountID, scope)
	}
	if isHeld {
		return false
	}
	sum.AccountIdleReported++
	sum.AccountIdleWouldDelete += would
	sum.AccountIdleKept += kept
	return true
}

// reportCalque logs calque's footprint verdicts for the account on spawn's
// global turn, when calque has no lease item of its own (calqueScope did not
// judge it) and is not reaped (REAPER_CALQUE_IDLE=report, a dry run, or a
// held global plan in report mode): the reaper is calque's backstop through
// calquefootprint. It returns what calque leaves for a later teardown ("" for
// nothing): its deletable rows, or a footprint it could not read.
func (r *reaper) reportCalque(ctx context.Context, acct account, now time.Time) string {
	if acct.calqueFor == nil {
		return ""
	}
	fp, err := acct.calqueFor(ctx, now)
	if err != nil || fp == nil || fp.Report == nil {
		log.Printf("account-idle: account=%s tool=calque: footprint not read: %v", acct.accountID, err)
		return "calque: its footprint was not read"
	}
	return calqueReportLeft(logCalqueReport(acct, fp))
}

// logCalqueReport logs every row of calque's footprint and the summary line,
// and returns how many rows are deletable.
func logCalqueReport(acct account, fp *calquefootprint.Footprint) int {
	would := 0
	for _, res := range fp.Report.Resources {
		if res.Deletable {
			would++
		}
		log.Printf("account-idle REPORT tool=calque account=%s region=%s deletable=%t class=%s type=%s name=%s arn=%s reason=%q",
			acct.accountID, res.Region, res.Deletable, res.Class, res.Type, res.Name, res.ARN, res.Reason)
	}
	log.Printf("account-idle REPORT tool=calque account=%s would_delete=%d kept=%d", acct.accountID, would, len(fp.Report.Resources)-would)
	return would
}

// calqueReportLeft is what a calque report leaves for a later teardown, with
// would of its rows deletable: "" for none.
func calqueReportLeft(would int) string {
	if would > 0 {
		return fmt.Sprintf("calque: %d of its resources are deletable, and REAPER_CALQUE_IDLE is report", would)
	}
	return ""
}

// accountIdleModeFromEnv reads REAPER_ACCOUNT_IDLE as the reaper runs it: a
// reap only when REAPER_ACCOUNT_IDLE_REAP_CONFIRMED confirms it
// (spawnReapSwitch), with the warning for one that does not. configure then
// says what the sweep deletes (reaper.logReapModes), once REAPER_DRY_RUN is
// known.
func accountIdleModeFromEnv() (mode, unconfirmed string) {
	return spawnReapSwitch.confirmed(parseAccountIdle(os.Getenv("REAPER_ACCOUNT_IDLE")),
		os.Getenv("REAPER_ACCOUNT_IDLE_REAP_CONFIRMED"))
}

// calqueClients are calque's footprint clients over cfg: IAM, SQS and EC2. No
// S3 client: the reaper names no bucket, and calque's deleter for the
// reaper (calquefootprint.NewAccountDeleter) has no S3 objects to delete.
func calqueClients(cfg aws.Config) calquefootprint.Clients {
	return calquefootprint.Clients{
		IAM: iam.NewFromConfig(cfg),
		SQS: func(region string) (calquefootprint.SQSAPI, error) {
			return sqs.NewFromConfig(regionalCopy(cfg, region)), nil
		},
		EC2: func(region string) (calquefootprint.EC2API, error) {
			return ec2.NewFromConfig(regionalCopy(cfg, region)), nil
		},
	}
}

// calqueReaperFor is calque's deleter for the reaper (calque#229): its
// re-checks look for instances in every region enabled in the account.
func calqueReaperFor(clients calquefootprint.Clients, regionsAPI calquefootprint.RegionsAPI) func(ctx context.Context, now time.Time) (footprint.Deleter, error) {
	return func(ctx context.Context, now time.Time) (footprint.Deleter, error) {
		regions, err := calquefootprint.EnabledRegions(ctx, regionsAPI)
		if err != nil {
			return nil, err
		}
		return calquefootprint.NewAccountDeleter(clients, calquefootprint.DeleterOptions{
			Regions: regions, Now: func() time.Time { return now }, ConcurrentRegions: readConcurrency,
		}), nil
	}
}

// calqueFootprintFor inventories calque's resources over cfg, in every region
// enabled in the account, the regions read at once (calqueOptions,
// spawn#1839). No buckets are passed (calque records none), so its S3 objects
// are left to `calque teardown --bucket`.
func calqueFootprintFor(clients calquefootprint.Clients, regionsAPI calquefootprint.RegionsAPI, account string) func(ctx context.Context, now time.Time) (*calquefootprint.Footprint, error) {
	return func(ctx context.Context, now time.Time) (*calquefootprint.Footprint, error) {
		regions, err := calquefootprint.EnabledRegions(ctx, regionsAPI)
		if err != nil {
			return nil, err
		}
		return calquefootprint.Inventory(ctx, clients, calqueOptions(account, regions), now)
	}
}
