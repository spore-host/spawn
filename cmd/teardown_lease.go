package cmd

import (
	"context"
	"errors"
	"fmt"
	"io"
	"sort"
	"strings"
	"time"
	"unicode"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/spore-host/libs/footprint"
	"github.com/spore-host/libs/lifecycle"
	"github.com/spore-host/libs/permission"

	fs "github.com/spore-host/spawn/pkg/footprintspawn"
	"github.com/spore-host/spawn/pkg/leasejudge"
	"github.com/spore-host/spawn/pkg/lifecyclemark"
)

// The shared-account teardown lease `spawn teardown --mode reap` runs under
// (spawn#1796): libs/lifecycle's, the lease spawn's creators mark
// (pkg/lifecyclemark) and the reaper's account-idle sweep claims
// (lambda/ttl-reaper, accountidle.go).
//
// # Which scopes
//
// Every scope the plan may delete in: for each row the guard lets through as
// planned (footprint.Deletable; Execute keeps or refuses the rest unread), the
// global scope for an account-wide resource (IAM; its item is in the table in
// lifecyclemark.ControlRegion), else the resource's region. That is the split
// spawn's creators mark (a regional create marks its region; an IAM create,
// and every launch on spawn's IAM, the global scope) and the reaper's sweep
// claims, so while the teardown holds them no spawn creator of anything it may
// delete can start: lifecycle MarkActive waits on a live lease, and a create
// whose mark is still waiting when lifecycle's wait runs out is refused
// (lifecyclemark.ErrTeardownRunning).
//
// Every scope is judged before any lease is taken, and none is taken while
// any refuses. Every lease is taken before anything is deleted and held until
// the run ends. footprint.Execute heartbeats one of them before each delete
// (Lease.Step), and leasedDeleter the rest, so every lease is renewed right
// before each delete and the run stops at the first one that fails.
//
// # The grace, and what in use means
//
// This is the human-run path, so the person running it has decided: it does
// not wait out the reaper's 24 h grace, as lagotto's `teardown --plan` does
// not. It still takes a scope only as the protocol allows. Only a component
// that sees every activity signal may record a scope idle (lifecycle Observe
// with active=false, or SetIdleIfUnchanged), and this one does not. Its plan
// was made earlier, perhaps of one region, and it reads neither the infra
// account's sweeps, pipelines and schedules nor calque's activity, which the
// reaper's verdict counts. So it never turns an item a creator or a backstop
// recorded ACTIVE into IDLE: an ACTIVE scope nothing uses now is locked, not
// claimed. It judges each scope's item as read:
//
//   - a live lease (lifecycle LeaseStale false), a claim or a lock: refused,
//     held, naming its holder, its last heartbeat and its step;
//   - in use by the timed rules (pkg/leasejudge.WhyInUse: a hold, a creator's
//     mark or MarkActive within the hour, an older spawn's ACTIVE that records
//     no time): refused, in use;
//   - ACTIVE otherwise (its marks and MarkActive older than the mark bound,
//     no hold): locked, exactly as read (lifecycle LockIfUnchanged with
//     ExpectOf the item). A lock takes the lease without changing the state,
//     so nothing is recorded idle: the item stays ACTIVE, and the reaper's
//     grace is untouched. While it is held, MarkActive waits and Claim
//     refuses, as under a claim; an active Observe (the reaper seeing spawn
//     active there) ends it, so the next heartbeat fails and the run stops.
//     A scope a creator marked stays ACTIVE until a reaper that sees it
//     records it idle, and an account's reaper may sweep only some regions,
//     so this is what lets a human teardown run in the others;
//   - IDLE, or TEARDOWN under a stale lease: claimed at grace 0, exactly as
//     read (lifecycle ClaimIfUnchanged with ExpectOf the item).
//
// Either way a stale lease (one whose holder stopped heartbeating, StaleAfter,
// 20 min, and can no longer act under it) is taken over, as the reaper's claim
// takes one over: LockIfUnchanged and ClaimIfUnchanged both refuse only a
// live one. The takeover is reported.
//   - absent (no creator has marked the scope, or a teardown finished it):
//     recorded IDLE as judged absent (SetIdleIfUnchanged with an absent
//     Expect, which creates the region's table if it has none) and claimed at
//     once, as lagotto's `teardown --plan` and libs/lastmile's residue claim
//     do. That records nothing a backstop acts on: the reaper judges only a
//     scope a creator has marked (Epoch > 0), and the item is removed again
//     when the run ends. So is a table the record created, when no item is
//     left in it (see Closing a table it created).
//
// A read or a write that fails (IAM, the network) refuses: unreadable. So
// does a lock or a claim refused because the item changed since it was read
// (a creator marked it, or another teardown or a backstop took its lease), as
// in use. A refusal names the
// scope and the reason, and nothing has been deleted.
//
// # Giving it back
//
// Every lease taken is given back on every exit: after the run, whatever it
// did (failed steps, a stop, an interrupt), and before anything is deleted
// when another scope refused. A locked scope is unlocked (Lease.Unlock): its
// lease removed, its state and last activity as they were, still ACTIVE. A
// claimed scope a creator has marked (Epoch > 0) is released (Lease.Release:
// ACTIVE again, its grace restarted), as the reaper releases a scope its reap
// left anything in. The reaper's sweep records it idle again once nothing is
// active there. One no creator has marked (Epoch 0, including one this run
// recorded) is finished (Lease.Finish deletes its item), which restores the
// absence it was judged in. Released, it would be an ACTIVE item no creator
// marked, which the reaper never judges, so never records idle again. A
// lease lost during the run (taken over once stale, or removed by the
// reaper's active Observe) belongs to whoever took it, and is left to them.
//
// # Closing a table it created
//
// Recording an absent scope idle creates its region's lifecycle table when
// the region has none (the global scope's table is in
// lifecyclemark.ControlRegion). So, right before that record, reap asks
// whether the table is there (lifecyclemark.TableAbsent, a DescribeTable).
// A table there in any state, or a DescribeTable that fails, counts as one
// this run did not create, and is never closed: a table that existed before
// the run stays, empty or not (spawn#1804). A table found absent is this
// run's. Once every lease is given back, on every exit that took one (a
// refusal on a later scope, a failed step, a stop, an interrupt), each of
// this run's tables is closed with lifecycle CloseTableIfEmpty, on a context
// that outlives the run's, bounded as a give-back is. A region's scope and
// the global scope share ControlRegion's table, which is closed once, after
// both are given back.
//
// CloseTableIfEmpty first writes the closing sentinel, so no creator adds an
// item while it looks, and deletes the table only when no tool's item is in
// it. So the table is kept when another tool's item is in it, when a spawn
// creator marked a scope there during the run or as the lease was given back
// (one that waited on this run's lease), and when a lease could not be given
// back. A creator that raced the idle record into a table it created itself
// keeps that table the same way.
//
// A close that fails, or that IAM refuses, is one note on stderr. The table
// is left, and the run's result and exit status are as they were.
// CloseTableIfEmpty removes its sentinel again when it fails after writing
// it. An account whose spore-host/spawn-user-lifecycle policy predates the
// close (dynamodb:Scan and dynamodb:DeleteTable,
// lifecyclemark.TableCloseActions) is refused until an administrator runs
// `spawn setup-account` again, which brings the policy up to date.

// teardownLeaseOwnerBase is how this command names itself in the leases it
// takes, before the caller's identity.
const teardownLeaseOwnerBase = "spawn teardown --plan"

// teardownLeaseWait bounds how long one lifecycle call waits for a lease table
// (lifecycle Options.WaitTimeout, 10 min by default). Only recording an absent
// scope idle waits so, when it creates the region's table, which accepts
// writes within seconds.
const teardownLeaseWait = 2 * time.Minute

// teardownLeaseEndTimeout bounds giving a lease back, on a context that
// outlives the run's: a lease left claimed holds every creator of its scope
// for the stale bound.
const teardownLeaseEndTimeout = 30 * time.Second

// newTeardownLeaser is reap mode's leaser over cfg (the caller's
// credentials): a lifecycle client over each region's table, with the global
// scope in lifecyclemark.ControlRegion, where spawn's creators mark it and
// the reaper claims it, and the same tables to ask whether a region has one.
// caller is the caller's ARN, or "". Its notes go to notes.
func newTeardownLeaser(cfg aws.Config, caller string, notes io.Writer) (*teardownLeaser, error) {
	tables := lifecyclemark.Tables(cfg)
	c, err := lifecycle.New(teardownLeaseOptions(tables, caller))
	if err != nil {
		return nil, err
	}
	return &teardownLeaser{c: c, tables: tables, notes: notes}, nil
}

// teardownLeaseOptions are the lease client's options over tables, a
// DynamoDB client per region.
func teardownLeaseOptions(tables func(region string) (lifecycle.API, error), caller string) lifecycle.Options {
	return lifecycle.Options{
		DynamoDB:      tables,
		ControlRegion: lifecyclemark.ControlRegion,
		Owner:         teardownLeaseOwner(caller),
		WaitTimeout:   teardownLeaseWait,
	}
}

// teardownLeaseOwner names the caller in the leases this command takes, so a
// refusal another user meets says whose teardown holds the scope. The owner is
// also the owner tag of a table the lease creates, so a character a tag value
// may not hold becomes "_".
func teardownLeaseOwner(caller string) string {
	if caller == "" {
		return teardownLeaseOwnerBase
	}
	var b strings.Builder
	for _, r := range caller {
		switch {
		case unicode.IsLetter(r), unicode.IsDigit(r), unicode.IsSpace(r), strings.ContainsRune("_.:/=+-@", r):
			b.WriteRune(r)
		default:
			b.WriteRune('_')
		}
	}
	owner := teardownLeaseOwnerBase + " by " + b.String()
	if len(owner) > 256 {
		owner = owner[:256]
	}
	return owner
}

// leaseScopeOf is the lease scope of a resource: the global scope for an
// account-wide one (IAM, footprintspawn.RegionGlobal, or no region), else its
// region.
func leaseScopeOf(r footprint.Resource) string {
	if r.Region == fs.RegionGlobal || r.Region == "" {
		return lifecycle.ScopeGlobal
	}
	return r.Region
}

// teardownScopes are the lease scopes of what plan may delete: the scope of
// each step footprint.Deletable lets through as planned. The regions sorted,
// then the global scope, the order the reaper's sweep judges them in.
func teardownScopes(plan *footprint.Plan) []string {
	seen := map[string]bool{}
	var regions []string
	global := false
	for _, st := range plan.Steps {
		if ok, _ := footprint.Deletable(st.Resource, plan.Tool, plan.Patterns); !ok {
			continue
		}
		switch s := leaseScopeOf(st.Resource); {
		case s == lifecycle.ScopeGlobal:
			global = true
		case !seen[s]:
			seen[s] = true
			regions = append(regions, s)
		}
	}
	sort.Strings(regions)
	if global {
		regions = append(regions, lifecycle.ScopeGlobal)
	}
	return regions
}

// leaseRefusalKind is why a scope's lease was not taken.
type leaseRefusalKind string

// The refusals. Each leaves everything as it was: nothing is deleted.
const (
	// leaseHeld: a live lease is on the scope (another teardown's claim or
	// lock, or a backstop's lock), or its table is being deleted.
	leaseHeld leaseRefusalKind = "held"
	// leaseInUse: the scope is in use by the protocol's timed rules (a hold,
	// a creator's mark or MarkActive within the hour, an older spawn's
	// untimed ACTIVE), or a creator, another teardown or a backstop changed
	// it while its lease was being taken.
	leaseInUse leaseRefusalKind = "in use"
	// leaseUnreadable: its lease could not be read or written (IAM, the
	// network), or holds what this spawn cannot judge.
	leaseUnreadable leaseRefusalKind = "unreadable"
)

// scopeRefusal is one scope's refusal.
type scopeRefusal struct {
	Scope string
	Kind  leaseRefusalKind
	Why   string
	// Err is the lifecycle error behind an unreadable lease, or nil.
	Err error
}

// leaseRefusedError is reap mode's refusal when any scope's lease could not
// be taken. Nothing was deleted, and every lease taken was given back.
type leaseRefusedError struct {
	Scopes []scopeRefusal
	// GiveBack is why a lease taken before the refusal could not be given
	// back, or nil.
	GiveBack error
}

func (e *leaseRefusedError) Error() string {
	var b strings.Builder
	b.WriteString("--mode reap refused, and nothing was deleted: the teardown lease, which keeps spawn's creators from starting " +
		"while a teardown deletes, could not be taken")
	for _, r := range e.Scopes {
		fmt.Fprintf(&b, "\n  %s: %s: %s", scopeName(r.Scope), r.Kind, r.Why)
	}
	if e.GiveBack != nil {
		fmt.Fprintf(&b, "\n  %v", e.GiveBack)
	}
	b.WriteString("\n--mode report shows what reap would delete")
	return b.String()
}

// Unwrap is every refusal's lifecycle error, and the give-back's.
func (e *leaseRefusedError) Unwrap() []error {
	var out []error
	for _, r := range e.Scopes {
		if r.Err != nil {
			out = append(out, r.Err)
		}
	}
	if e.GiveBack != nil {
		out = append(out, e.GiveBack)
	}
	return out
}

// scopeName is a scope as a refusal names it.
func scopeName(scope string) string {
	if scope == lifecycle.ScopeGlobal {
		return "global (account-wide: IAM; its lease is in " + lifecyclemark.ControlRegion + ")"
	}
	return scope
}

// leaseGiveBackError is the leases this run took and could not give back.
// Each stays live until it goes stale, and every spawn creator of its scope
// waits for it until then.
type leaseGiveBackError struct {
	// Errs are each lease's error, prefixed with its scope.
	Errs []error
}

func (e *leaseGiveBackError) Error() string {
	return fmt.Sprintf("the teardown lease could not be given back on %d scope(s), so each stays live until it goes stale, "+
		"%s after its last heartbeat, and spawn creators there wait for it until then: %v",
		len(e.Errs), lifecycle.DefaultStaleAfter, errors.Join(e.Errs...))
}

// Unwrap is each lease's error.
func (e *leaseGiveBackError) Unwrap() []error { return e.Errs }

// teardownLeaser takes reap mode's leases with its lifecycle client, and
// writes what the caller should know of them (a stale lease taken over, a
// lease it could not give back, a table it created and could not close) to
// notes.
type teardownLeaser struct {
	c *lifecycle.Client
	// tables are c's DynamoDB clients, by region (its Options.DynamoDB),
	// which say whether a region has a lifecycle table before an idle record
	// would create one. With none, no table counts as this run's, and none
	// is closed.
	tables func(region string) (lifecycle.API, error)
	notes  io.Writer
	// now is the clock refusals measure ages by: lifecycle's own judges
	// with the client's.
	now func() time.Time
	// made are the regions whose lifecycle table this run found absent
	// right before recording a scope there idle: closeTables closes each
	// once every lease is given back (see Closing a table it created).
	made map[string]bool
}

func (lz *teardownLeaser) clock() time.Time {
	if lz.now != nil {
		return lz.now()
	}
	return time.Now()
}

func (lz *teardownLeaser) notef(format string, args ...any) {
	if lz.notes != nil {
		fmt.Fprintf(lz.notes, "note: "+format+"\n", args...)
	}
}

// leaseEnd is how a lease this run took is given back.
type leaseEnd int

const (
	// endRelease: Lease.Release, ACTIVE again with its grace restarted, for
	// a scope a creator has marked.
	endRelease leaseEnd = iota
	// endFinish: Lease.Finish, the item deleted, for a scope no creator has
	// marked.
	endFinish
	// endUnlock: Lease.Unlock, the lease removed and the state left ACTIVE,
	// for a scope this run locked.
	endUnlock
)

// heldLease is one scope's lease, and how it is given back.
type heldLease struct {
	scope string
	lease *lifecycle.Lease
	end   leaseEnd
}

// teardownLeases are the leases one reap holds, in teardownScopes' order.
type teardownLeases struct {
	held []*heldLease
}

// leaseJudgment is one scope's item, as read.
type leaseJudgment struct {
	scope  string
	item   lifecycle.Item
	exists bool
}

// take takes the lease of every scope, or none: each is judged (judge), and
// locked or claimed only once all of them may be (claim). A refusal gives
// back every lease taken before it, and is a *leaseRefusedError.
func (lz *teardownLeaser) take(ctx context.Context, scopes []string) (*teardownLeases, error) {
	if lz == nil || lz.c == nil {
		return nil, errors.New("--mode reap refused, and nothing was deleted: there is no lifecycle client to take the teardown lease with")
	}
	judged := make([]leaseJudgment, 0, len(scopes))
	var refused []scopeRefusal
	for _, scope := range scopes {
		j, r := lz.judge(ctx, scope)
		if r != nil {
			refused = append(refused, *r)
			continue
		}
		judged = append(judged, j)
	}
	if len(refused) > 0 {
		return nil, &leaseRefusedError{Scopes: refused}
	}
	ls := &teardownLeases{}
	for _, j := range judged {
		h, r := lz.claim(ctx, j)
		if r != nil {
			return nil, &leaseRefusedError{Scopes: []scopeRefusal{*r}, GiveBack: lz.giveBack(ctx, ls)}
		}
		ls.held = append(ls.held, h)
	}
	return ls, nil
}

// judge reads scope's item and judges it, writing nothing: nil when its lease
// may be claimed, else why not (see The grace, and what in use means).
func (lz *teardownLeaser) judge(ctx context.Context, scope string) (leaseJudgment, *scopeRefusal) {
	it, ok, err := lz.c.Get(ctx, fs.Tool, scope)
	j := leaseJudgment{scope: scope, item: it, exists: ok}
	refuse := func(kind leaseRefusalKind, why string) (leaseJudgment, *scopeRefusal) {
		return j, &scopeRefusal{Scope: scope, Kind: kind, Why: why}
	}
	switch {
	case err != nil:
		return j, &scopeRefusal{Scope: scope, Kind: leaseUnreadable, Err: err,
			Why: fmt.Sprintf("its lease could not be read (IAM, or the network): %v", err)}
	case !ok:
		return j, nil
	case it.Lease != nil && !lz.c.LeaseStale(it):
		return refuse(leaseHeld, heldWhy(it.Lease, lz.clock()))
	}
	if why := leasejudge.WhyInUse(lz.c, it); why != "" {
		return refuse(leaseInUse, why+"; try again once nothing marks it")
	}
	switch {
	case it.State == lifecycle.StateActive, // locked, its state left as it is
		it.State == lifecycle.StateIdle,
		it.State == lifecycle.StateTeardown && it.Lease != nil: // stale: taken over
		return j, nil
	}
	return refuse(leaseUnreadable, fmt.Sprintf("its lease item is %s with no lease, which no spawn writes, so it cannot be judged", orUnset(string(it.State))))
}

func orUnset(s string) string {
	if s == "" {
		return "of no state"
	}
	return s
}

// heldWhy is a live lease's refusal: whose, and how fresh. A lease records
// when it last heartbeat, not when it was claimed.
func heldWhy(l *lifecycle.LeaseInfo, now time.Time) string {
	what := "a teardown's claim"
	if l.Kind == "lock" {
		what = "a lock: a teardown's, or a backstop's"
	}
	why := fmt.Sprintf("its lease is held by %s (%s), last heartbeat %s", l.Owner, what, leaseStamp(l.Heartbeat))
	if !l.Heartbeat.IsZero() {
		why += fmt.Sprintf(" (%s ago)", now.Sub(l.Heartbeat).Round(time.Second))
	}
	if l.Step != "" {
		why += fmt.Sprintf(", at step %q", l.Step)
	}
	return why + fmt.Sprintf("; try again once it is given back, or once it goes stale %s after its last heartbeat", lifecycle.DefaultStaleAfter)
}

func leaseStamp(t time.Time) string {
	if t.IsZero() {
		return "unknown"
	}
	return t.UTC().Format(time.RFC3339)
}

// claim takes j's lease exactly as judged: an ACTIVE item is locked, any
// other claimed at grace 0, an absent one first recorded IDLE as judged
// absent. A lock or claim refused because the item changed since it was
// judged is in use; any other failure is unreadable. One whose answer was
// lost may have applied all the same: a lease this client took is then
// looked for and given back, and an item this run recorded is removed again
// unless someone changed it since.
func (lz *teardownLeaser) claim(ctx context.Context, j leaseJudgment) (*heldLease, *scopeRefusal) {
	c := lz.c
	refuse := func(kind leaseRefusalKind, why string, err error) (*heldLease, *scopeRefusal) {
		return nil, &scopeRefusal{Scope: j.scope, Kind: kind, Why: why, Err: err}
	}
	e := lifecycle.ExpectOf(j.item, j.exists)
	end := endRelease
	switch {
	case j.exists && j.item.State == lifecycle.StateActive:
		end = endUnlock
	case !j.exists || j.item.Epoch == 0:
		end = endFinish
	}
	recorded := false
	if !j.exists {
		// The record creates the region's table if it has none: one it
		// creates is this run's to close.
		lz.countTableIfAbsent(ctx, j.scope)
		_, err := c.SetIdleIfUnchanged(ctx, fs.Tool, j.scope, e)
		switch {
		case errors.Is(err, lifecycle.ErrChanged), errors.Is(err, lifecycle.ErrInUse):
			return refuse(leaseInUse, "a spawn creator marked it, or another teardown recorded it, since it was read", nil)
		case errors.Is(err, lifecycle.ErrTableClosing):
			return refuse(leaseHeld, "its lifecycle table is being deleted (a teardown is closing it); try again once it is gone", nil)
		case err != nil && !errors.Is(err, lifecycle.ErrApplied):
			return refuse(leaseUnreadable, fmt.Sprintf("its lease could not be recorded (IAM, or the network): %v", err), err)
		}
		// What the write made of the absent item, not a read after it: a
		// creator that marked since refuses the claim.
		e = lifecycle.Expect{Exists: true, State: lifecycle.StateIdle}
		recorded = true
	}
	var l *lifecycle.Lease
	var err error
	if end == endUnlock {
		l, err = c.LockIfUnchanged(ctx, fs.Tool, j.scope, e)
	} else {
		l, err = c.ClaimIfUnchanged(ctx, fs.Tool, j.scope, 0, e)
	}
	if err == nil {
		if j.item.Lease != nil {
			lz.notef("took over a stale lease on %s: held by %s, at step %q, last heartbeat %s (%s ago): its holder ended "+
				"without giving it back", j.scope, j.item.Lease.Owner, j.item.Lease.Step, leaseStamp(j.item.Lease.Heartbeat),
				lz.clock().Sub(j.item.Lease.Heartbeat).Round(time.Minute))
		}
		return &heldLease{scope: j.scope, lease: l, end: end}, nil
	}
	var nc *lifecycle.NotClaimableError
	refusal := errors.As(err, &nc)
	gctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), teardownLeaseEndTimeout)
	defer cancel()
	if !refusal {
		// It may have applied: a lease of this very client's is given back.
		if own, aerr := c.AdoptLease(gctx, fs.Tool, j.scope); aerr == nil {
			if gerr := lz.giveBack(ctx, &teardownLeases{held: []*heldLease{{scope: j.scope, lease: own, end: end}}}); gerr != nil {
				err = errors.Join(err, gerr)
			}
			recorded = false // given back, and finished if it was recorded
		}
	}
	if recorded {
		// The fence this run recorded must not outlive it.
		if rerr := c.RemoveIfUnchanged(gctx, fs.Tool, j.scope, e); rerr != nil && !errors.Is(rerr, lifecycle.ErrChanged) {
			lz.notef("the lease item recorded on %s could not be removed again: %v (it is IDLE, and no creator has marked it, so nothing acts on it)", j.scope, rerr)
		}
	}
	if refusal {
		return refuse(leaseInUse, fmt.Sprintf("it changed while its lease was being taken (%s): a spawn creator marked it, "+
			"or another teardown or a backstop took its lease", nc.Reason), nil)
	}
	return refuse(leaseUnreadable, fmt.Sprintf("its lease could not be taken (IAM, or the network): %v", err), err)
}

// giveBack gives back every lease in ls (see Giving it back), each on a
// context that outlives ctx's cancellation. A lease already lost is its new
// holder's and is left. The leases that could not be given back are a
// *leaseGiveBackError.
func (lz *teardownLeaser) giveBack(ctx context.Context, ls *teardownLeases) error {
	if ls == nil {
		return nil
	}
	var errs []error
	for _, h := range ls.held {
		if err := giveBackLease(ctx, h); err != nil {
			errs = append(errs, err)
		}
	}
	if len(errs) == 0 {
		return nil
	}
	return &leaseGiveBackError{Errs: errs}
}

func giveBackLease(ctx context.Context, h *heldLease) error {
	gctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), teardownLeaseEndTimeout)
	defer cancel()
	var err error
	switch h.end {
	case endFinish:
		err = h.lease.Finish(gctx)
		if err != nil && !errors.Is(err, lifecycle.ErrLeaseLost) {
			// Not finished: back to IDLE, as it was judged, for the next run
			// to claim.
			if serr := h.lease.Suspend(gctx); serr != nil {
				err = errors.Join(err, serr)
			} else {
				err = nil
			}
		}
	case endUnlock:
		err = h.lease.Unlock(gctx)
	default:
		err = h.lease.Release(gctx)
	}
	if err == nil || errors.Is(err, lifecycle.ErrLeaseLost) {
		return nil
	}
	return fmt.Errorf("%s: %w", h.scope, err)
}

// countTableIfAbsent counts scope's table as this run's when its region has
// no lifecycle table now, right before the idle record that creates one. A
// table there in any state, or a DescribeTable that fails, is not this run's
// (see Closing a table it created).
func (lz *teardownLeaser) countTableIfAbsent(ctx context.Context, scope string) {
	if lz.tables == nil {
		return
	}
	region, err := lz.c.RegionFor(scope)
	if err != nil || lz.made[region] {
		return
	}
	api, err := lz.tables(region)
	if err != nil {
		return
	}
	if absent, err := lifecyclemark.TableAbsent(ctx, api); err == nil && absent {
		if lz.made == nil {
			lz.made = map[string]bool{}
		}
		lz.made[region] = true
	}
}

// closeTables closes each lifecycle table this run created (made), regions
// sorted, with lifecycle CloseTableIfEmpty, which deletes one only when no
// tool's item is in it. It runs once every lease is given back, each close on
// a context that outlives ctx's cancellation, bounded as a give-back is. A
// close refused or failed is one note, and the table is left: nothing here
// changes the run's result or its exit status.
func (lz *teardownLeaser) closeTables(ctx context.Context) {
	if lz == nil || len(lz.made) == 0 {
		return
	}
	regions := make([]string, 0, len(lz.made))
	for r := range lz.made {
		regions = append(regions, r)
	}
	sort.Strings(regions)
	lz.made = nil
	for _, region := range regions {
		cctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), teardownLeaseEndTimeout)
		_, err := lz.c.CloseTableIfEmpty(cctx, region)
		cancel()
		switch {
		case err == nil:
			// Closed, or kept because an item is in it, or another
			// closer's: none of it is litter of this run's.
		case permission.Denied(permission.Classify(err)):
			lz.notef("the lifecycle table %s in %s, which this teardown created to hold its lease, is left: closing it was refused "+
				"(it takes %s on the table, which %s grants once an administrator runs 'spawn setup-account' with this spawn): %v",
				lifecycle.TableName, region, strings.Join(lifecyclemark.TableCloseActions, " and "), lifecyclemark.UserPolicy, err)
		default:
			lz.notef("the lifecycle table %s in %s, which this teardown created to hold its lease, is left: closing it failed: %v",
				lifecycle.TableName, region, err)
		}
	}
}

// primary is the lease footprint.Execute heartbeats itself: the global
// scope's when it is held, else the first.
func (ls *teardownLeases) primary() *heldLease {
	for _, h := range ls.held {
		if h.scope == lifecycle.ScopeGlobal {
			return h
		}
	}
	return ls.held[0]
}

// execute runs plan in reap mode under every lease: footprint.Execute
// heartbeats the primary one before each delete, and leasedDeleter every
// other right after, before the delete itself. When one of those fails, that
// step is not deleted and the run stops there, recorded as Execute records a
// heartbeat of its own lease that failed: the step stopped, with the
// heartbeat's error, and the rest not run.
func (ls *teardownLeases) execute(ctx context.Context, plan *footprint.Plan, deleter footprint.Deleter) (*footprint.Result, error) {
	primary := ls.primary()
	var others []*heldLease
	for _, h := range ls.held {
		if h != primary {
			others = append(others, h)
		}
	}
	ectx, cancel := context.WithCancel(ctx)
	defer cancel()
	d := &leasedDeleter{Deleter: deleter, others: others, stop: cancel}
	res, err := footprint.Execute(ectx, plan, footprint.ModeReap, d, primary.lease)
	if d.haltErr == nil || res == nil {
		return res, err
	}
	var errs []error
	for i := range res.Actions {
		a := &res.Actions[i]
		switch {
		case a.ARN == d.haltARN:
			a.Outcome, a.Reason = footprint.OutcomeStopped, "teardown lease heartbeat failed"
			a.Err = fmt.Errorf("footprint: before deleting %s: %w", a.ARN, d.haltErr)
		case a.Outcome == footprint.OutcomeNotRun && ctx.Err() == nil:
			a.Err = nil // stopped by the halt, not by the caller
		}
		if a.Err != nil {
			errs = append(errs, a.Err)
		}
	}
	return res, errors.Join(errs...)
}

// errHalted is leasedDeleter's answer to a delete it did not make because a
// lease's heartbeat failed.
var errHalted = errors.New("not deleted: a teardown lease's heartbeat failed")

// leasedDeleter is the deleter a reap runs with: before each delete it
// heartbeats every lease but the one footprint.Execute has just heartbeat
// (Lease.Step, with Execute's step name). If one fails it deletes nothing,
// records which step and why, and cancels the run's context (stop), so
// Execute runs nothing after it.
type leasedDeleter struct {
	footprint.Deleter
	others  []*heldLease
	stop    func()
	haltARN string
	haltErr error
}

func (d *leasedDeleter) Delete(ctx context.Context, r footprint.Resource) error {
	if d.haltErr != nil {
		return errHalted
	}
	step := "delete " + r.Type + " " + r.ARN
	for _, h := range d.others {
		if err := h.lease.Step(ctx, step); err != nil {
			d.haltARN, d.haltErr = r.ARN, fmt.Errorf("the teardown lease on %s: %w", h.scope, err)
			d.stop()
			return errHalted
		}
	}
	return d.Deleter.Delete(ctx, r)
}
