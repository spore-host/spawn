package cmd

import (
	"bytes"
	"context"
	"errors"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aws/smithy-go"
	"github.com/spore-host/libs/footprint"
	"github.com/spore-host/libs/lifecycle"
	"github.com/spore-host/libs/lifecycle/lifecycletest"
	libtags "github.com/spore-host/libs/tags"

	fs "github.com/spore-host/spawn/pkg/footprintspawn"
	"github.com/spore-host/spawn/pkg/lifecyclemark"
)

// spawn#1796: `spawn teardown --mode reap` runs under the real shared-account
// teardown lease (libs/lifecycle), on every scope it deletes in.

// tdNow is the tests' clock at its start.
var tdNow = time.Date(2026, 12, 29, 12, 0, 0, 0, time.UTC)

// tdCaller is the identity the tests' teardown runs as.
const tdCaller = "arn:aws:iam::" + tdAcct + ":user/td"

// tdClock is a clock every lifecycle client of one test shares. Sleep
// advances it, so a creator's wait for a lease ends in clock time, not real
// time.
type tdClock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *tdClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *tdClock) Set(t time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = t
}

func (c *tdClock) Sleep(_ context.Context, d time.Duration) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = c.t.Add(d)
	return nil
}

// tdTables is one account's lifecycle tables, a lifecycletest.Fake per region
// (us-east-1's holds the global scope's item too), and the clock its clients
// share.
type tdTables struct {
	mu    sync.Mutex
	fakes map[string]*lifecycletest.Fake
	clock *tdClock
}

func newTDTables(t *testing.T) *tdTables {
	t.Helper()
	return &tdTables{fakes: map[string]*lifecycletest.Fake{}, clock: &tdClock{t: tdNow}}
}

func (tt *tdTables) fake(region string) *lifecycletest.Fake {
	tt.mu.Lock()
	defer tt.mu.Unlock()
	f, ok := tt.fakes[region]
	if !ok {
		f = lifecycletest.New()
		tt.fakes[region] = f
	}
	return f
}

func (tt *tdTables) api(region string) (lifecycle.API, error) { return tt.fake(region), nil }

// client is a lifecycle client of owner over the tables, at the shared clock,
// as spawn's creators and the reaper reach them (the global scope in
// lifecyclemark.ControlRegion).
func (tt *tdTables) client(t *testing.T, owner string, opts ...func(*lifecycle.Options)) *lifecycle.Client {
	t.Helper()
	o := lifecycle.Options{DynamoDB: tt.api, ControlRegion: lifecyclemark.ControlRegion, Owner: owner, Now: tt.clock.Now, Sleep: tt.clock.Sleep}
	for _, f := range opts {
		f(&o)
	}
	c, err := lifecycle.New(o)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

// leaser is the teardown's own: the options reap mode builds its client with
// (teardownLeaseOptions), over the tables and at their clock.
func (tt *tdTables) leaser(t *testing.T) *teardownLeaser {
	l, _ := tt.leaserNotes(t)
	return l
}

func (tt *tdTables) leaserNotes(t *testing.T) (*teardownLeaser, *bytes.Buffer) {
	t.Helper()
	o := teardownLeaseOptions(tt.api, tdCaller)
	o.Now, o.Sleep = tt.clock.Now, tt.clock.Sleep
	c, err := lifecycle.New(o)
	if err != nil {
		t.Fatal(err)
	}
	notes := &bytes.Buffer{}
	return &teardownLeaser{c: c, notes: notes, now: tt.clock.Now}, notes
}

// item reads spawn's item in scope.
func (tt *tdTables) item(t *testing.T, scope string) (lifecycle.Item, bool) {
	t.Helper()
	it, ok, err := tt.client(t, "reader").Get(context.Background(), fs.Tool, scope)
	if err != nil {
		t.Fatal(err)
	}
	return it, ok
}

// writes is how many writes the tables have had.
func (tt *tdTables) writes() int {
	tt.mu.Lock()
	defer tt.mu.Unlock()
	n := 0
	for _, f := range tt.fakes {
		for _, op := range []string{"PutItem", "UpdateItem", "DeleteItem", "TransactWriteItems", "CreateTable", "DeleteTable"} {
			n += f.Calls(op)
		}
	}
	return n
}

// at runs f with the clock at t, then sets it back to tdNow.
func (tt *tdTables) at(t time.Time, f func()) {
	tt.clock.Set(t)
	defer tt.clock.Set(tdNow)
	f()
}

// creator is a spawn creator's client: lifecycle MarkActive is what
// lifecyclemark.Mark calls before every create.
func (tt *tdTables) creator(t *testing.T, wait time.Duration) *lifecycle.Client {
	return tt.client(t, lifecyclemark.Owner, func(o *lifecycle.Options) { o.WaitTimeout = wait })
}

// reaper is the reaper's sweep's client.
func (tt *tdTables) reaper(t *testing.T) *lifecycle.Client { return tt.client(t, "spawn-ttl-reaper") }

// idle leaves scope as the reaper's sweep leaves an idle one: a creator marked
// it three hours ago, and the sweep recorded it IDLE two hours ago.
func (tt *tdTables) idle(t *testing.T, scope string) lifecycle.Item {
	t.Helper()
	ctx := context.Background()
	tt.at(tdNow.Add(-3*time.Hour), func() {
		if err := tt.creator(t, 0).MarkActive(ctx, fs.Tool, scope); err != nil {
			t.Fatal(err)
		}
	})
	tt.at(tdNow.Add(-2*time.Hour), func() {
		if _, _, err := tt.reaper(t).Observe(ctx, fs.Tool, scope, false); err != nil {
			t.Fatal(err)
		}
	})
	it, ok := tt.item(t, scope)
	if !ok || it.State != lifecycle.StateIdle || it.Epoch == 0 {
		t.Fatalf("%s: %+v, want an IDLE item a creator marked", scope, it)
	}
	return it
}

// claimed leaves scope IDLE and claimed by owner, its heartbeat age ago.
func (tt *tdTables) claimed(t *testing.T, scope, owner string, age time.Duration) *lifecycle.Lease {
	t.Helper()
	it := tt.idle(t, scope)
	var l *lifecycle.Lease
	tt.at(tdNow.Add(-age), func() {
		var err error
		if l, err = tt.client(t, owner).ClaimIfUnchanged(context.Background(), fs.Tool, scope, 0, lifecycle.ExpectOf(it, true)); err != nil {
			t.Fatal(err)
		}
	})
	return l
}

// tdScopedPlan is a plan in two scopes: a managed policy, the role it is
// attached to and that role's instance profile (global), and a security
// group (us-east-1). Execute runs them profile, role, policy, group.
func tdScopedPlan(t *testing.T) *footprint.Report {
	t.Helper()
	return planFile(t, tdResources(), map[string]fs.Facts{tdPolicy: {Residue: "attached only to 1 role(s) listed here, which teardown removes first"}})
}

// leaseDeleter answers every Describe with the planned resource and records
// each delete, with whether a live lease of the teardown's held the
// resource's scope as the delete began, heartbeat for that very step.
// onDelete, when set, runs during the delete it is given (after that check),
// and fail fails the deletes it names.
type leaseDeleter struct {
	t        *testing.T
	tables   *tdTables
	deleted  []string
	unfenced []string
	onDelete func(n int, r footprint.Resource)
	fail     map[string]error
}

func (d *leaseDeleter) Describe(_ context.Context, r footprint.Resource) (footprint.Resource, error) {
	return footprint.Resource{Tags: r.Tags}, nil
}

func (d *leaseDeleter) Delete(_ context.Context, r footprint.Resource) error {
	it, ok := d.tables.item(d.t, leaseScopeOf(r))
	fenced := ok && it.Lease != nil && it.Lease.Owner == teardownLeaseOwner(tdCaller) && it.State == lifecycle.StateTeardown &&
		it.Lease.Step == "delete "+r.Type+" "+r.ARN && it.Lease.Heartbeat.Equal(d.tables.clock.Now())
	if d.onDelete != nil {
		d.onDelete(len(d.deleted), r)
	}
	if err := d.fail[r.ARN]; err != nil {
		return err
	}
	if !fenced {
		d.unfenced = append(d.unfenced, r.ARN)
	}
	d.deleted = append(d.deleted, r.ARN)
	return nil
}

func refusalOf(t *testing.T, err error) *leaseRefusedError {
	t.Helper()
	var r *leaseRefusedError
	if !errors.As(err, &r) {
		t.Fatalf("%v: want a *leaseRefusedError", err)
	}
	if !strings.Contains(err.Error(), "nothing was deleted") {
		t.Errorf("the refusal does not say nothing was deleted: %v", err)
	}
	return r
}

// An IDLE scope, as the reaper leaves one, is claimed at grace 0 in every
// scope the plan deletes in, each delete is made under its scope's live lease,
// heartbeat right before it, and every lease is released at the end: ACTIVE,
// its grace restarted, no lease left.
func TestTeardownReapClaimsIdleScopesDeletesUnderThemAndReleases(t *testing.T) {
	ctx := context.Background()
	tables := newTDTables(t)
	before := map[string]lifecycle.Item{}
	for _, s := range []string{"us-east-1", lifecycle.ScopeGlobal} {
		before[s] = tables.idle(t, s)
	}
	d := &leaseDeleter{t: t, tables: tables}
	leaser, notes := tables.leaserNotes(t)
	res, err := executeTeardown(ctx, tdScopedPlan(t), tdAcct, footprint.ModeReap, d, leaser)
	if err != nil {
		t.Fatalf("reap: %v (%+v)", err, res)
	}
	if want := []string{tdProfile, tdRole, tdPolicy, tdSG}; !slices.Equal(d.deleted, want) {
		t.Errorf("deleted %v, want %v", d.deleted, want)
	}
	if len(d.unfenced) != 0 {
		t.Errorf("deleted without the scope's live lease, heartbeat right before: %v", d.unfenced)
	}
	for s, was := range before {
		it, ok := tables.item(t, s)
		if !ok || it.Lease != nil || it.State != lifecycle.StateActive || it.Epoch != was.Epoch || !it.IdleSince.IsZero() {
			t.Errorf("%s after the reap: %+v, want released (ACTIVE, no lease, no idleSince, epoch %d)", s, it, was.Epoch)
		}
	}
	if exit := teardownExitError(res, nil); exit != nil {
		t.Errorf("exit error %v, want none", exit)
	}
	if notes.Len() != 0 {
		t.Errorf("notes for a plain claim: %s", notes)
	}
}

// A scope no creator has marked (no item, no table) is recorded IDLE, claimed,
// deleted under, and finished: the run leaves no item behind, as it found none.
func TestTeardownReapFinishesAScopeNoCreatorMarked(t *testing.T) {
	tables := newTDTables(t)
	d := &leaseDeleter{t: t, tables: tables}
	res, err := executeTeardown(context.Background(), tdScopedPlan(t), tdAcct, footprint.ModeReap, d, tables.leaser(t))
	if err != nil {
		t.Fatalf("reap: %v (%+v)", err, res)
	}
	if len(d.deleted) != 4 || len(d.unfenced) != 0 {
		t.Errorf("deleted %v, of which without the lease %v", d.deleted, d.unfenced)
	}
	for _, s := range []string{"us-east-1", lifecycle.ScopeGlobal} {
		if it, ok := tables.item(t, s); ok {
			t.Errorf("%s: %+v left behind, want no item", s, it)
		}
	}
}

// A live lease another owner holds refuses the run, naming the holder and its
// heartbeat, before anything is claimed or deleted: the other scope is left
// as it was, and so is the holder's lease.
func TestTeardownReapRefusesALiveLeaseAndDeletesNothing(t *testing.T) {
	tables := newTDTables(t)
	region := tables.idle(t, "us-east-1")
	held := tables.claimed(t, lifecycle.ScopeGlobal, "spawn-ttl-reaper", 3*time.Minute)
	writes := tables.writes()
	d := &leaseDeleter{t: t, tables: tables}
	res, err := executeTeardown(context.Background(), tdScopedPlan(t), tdAcct, footprint.ModeReap, d, tables.leaser(t))
	if res != nil || err == nil {
		t.Fatalf("reap under another's live lease: %+v, %v", res, err)
	}
	r := refusalOf(t, err)
	if len(r.Scopes) != 1 || r.Scopes[0].Scope != lifecycle.ScopeGlobal || r.Scopes[0].Kind != leaseHeld {
		t.Fatalf("refusals %+v, want the global scope held", r.Scopes)
	}
	for _, want := range []string{"held by spawn-ttl-reaper (a teardown)", "last heartbeat 2026-12-29T11:57:00Z (3m0s ago)", "global (account-wide: IAM"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("the refusal does not say %q:\n%v", want, err)
		}
	}
	if len(d.deleted) != 0 || tables.writes() != writes {
		t.Errorf("deleted %v and wrote %d time(s), want nothing", d.deleted, tables.writes()-writes)
	}
	if it, _ := tables.item(t, "us-east-1"); it.State != region.State || it.Lease != nil || !it.IdleSince.Equal(region.IdleSince) {
		t.Errorf("us-east-1 after the refusal: %+v, want it as it was", it)
	}
	if it, _ := tables.item(t, lifecycle.ScopeGlobal); it.Lease == nil || it.Lease.Token != held.Token() {
		t.Errorf("the holder's lease after the refusal: %+v", it.Lease)
	}
}

// A scope that is ACTIVE, or in use by the timed rules, is refused: this
// command never records a scope idle, so it takes only what is IDLE already.
// Nothing is written or deleted.
func TestTeardownReapRefusesAnActiveOrInUseScope(t *testing.T) {
	ctx := context.Background()
	for _, c := range []struct {
		name string
		set  func(t *testing.T, tables *tdTables)
		kind leaseRefusalKind
		want string
	}{
		{"active, by the reaper's verdict", func(t *testing.T, tables *tdTables) {
			tables.idle(t, lifecycle.ScopeGlobal)
			tables.at(tdNow.Add(-90*time.Minute), func() {
				if _, _, err := tables.reaper(t).Observe(ctx, fs.Tool, lifecycle.ScopeGlobal, true); err != nil {
					t.Fatal(err)
				}
			})
		}, leaseActive, "it is ACTIVE (last activity 2026-12-29T10:30:00Z)"},
		{"active, given back by a teardown", func(t *testing.T, tables *tdTables) {
			l := tables.claimed(t, lifecycle.ScopeGlobal, "someone else", 2*time.Hour)
			tables.at(tdNow.Add(-2*time.Hour), func() {
				if err := l.Release(ctx); err != nil {
					t.Fatal(err)
				}
			})
		}, leaseActive, "nothing that sees all of spawn's activity has recorded it idle since"},
		{"in use, a creator's MarkActive within the hour", func(t *testing.T, tables *tdTables) {
			tables.idle(t, lifecycle.ScopeGlobal)
			tables.at(tdNow.Add(-10*time.Minute), func() {
				if err := tables.creator(t, 0).MarkActive(ctx, fs.Tool, lifecycle.ScopeGlobal); err != nil {
					t.Fatal(err)
				}
			})
		}, leaseInUse, "a creator marked it active at 2026-12-29T11:50:00Z"},
		{"in use, a hold", func(t *testing.T, tables *tdTables) {
			tables.idle(t, lifecycle.ScopeGlobal)
			if err := tables.client(t, "calque").AddHold(ctx, fs.Tool, lifecycle.ScopeGlobal, libtags.ToolCalque); err != nil {
				t.Fatal(err)
			}
		}, leaseInUse, "held by [calque]"},
	} {
		t.Run(c.name, func(t *testing.T) {
			tables := newTDTables(t)
			tables.idle(t, "us-east-1")
			c.set(t, tables)
			writes := tables.writes()
			d := &leaseDeleter{t: t, tables: tables}
			res, err := executeTeardown(ctx, tdScopedPlan(t), tdAcct, footprint.ModeReap, d, tables.leaser(t))
			if res != nil {
				t.Fatalf("ran: %+v", res)
			}
			r := refusalOf(t, err)
			if len(r.Scopes) != 1 || r.Scopes[0].Kind != c.kind || !strings.Contains(r.Scopes[0].Why, c.want) {
				t.Errorf("refusals %+v, want the global scope %s: %q", r.Scopes, c.kind, c.want)
			}
			if len(d.deleted) != 0 || tables.writes() != writes {
				t.Errorf("deleted %v and wrote %d time(s), want nothing", d.deleted, tables.writes()-writes)
			}
		})
	}
}

// A lease that cannot be read (IAM refuses it, or the network fails) refuses
// the run, saying so, with nothing written or deleted.
func TestTeardownReapRefusesAnUnreadableLease(t *testing.T) {
	tables := newTDTables(t)
	tables.idle(t, "us-east-1")
	tables.idle(t, lifecycle.ScopeGlobal)
	denied := &smithy.GenericAPIError{Code: "AccessDeniedException", Message: "not authorized to perform: dynamodb:GetItem (fake)"}
	tables.fake("us-east-1").Err = func(op string, _ any) error {
		if op == "GetItem" {
			return denied
		}
		return nil
	}
	writes := tables.writes()
	d := &leaseDeleter{t: t, tables: tables}
	res, err := executeTeardown(context.Background(), tdScopedPlan(t), tdAcct, footprint.ModeReap, d, tables.leaser(t))
	if res != nil {
		t.Fatalf("ran: %+v", res)
	}
	r := refusalOf(t, err)
	if len(r.Scopes) != 2 || !errors.Is(err, denied) {
		t.Fatalf("refusals %+v (%v), want both scopes, with the read's error", r.Scopes, err)
	}
	for _, s := range r.Scopes {
		if s.Kind != leaseUnreadable || !strings.Contains(s.Why, "could not be read (IAM, or the network)") {
			t.Errorf("%s: %s %q, want unreadable", s.Scope, s.Kind, s.Why)
		}
	}
	tables.fake("us-east-1").Err = nil
	if len(d.deleted) != 0 || tables.writes() != writes {
		t.Errorf("deleted %v and wrote %d time(s), want nothing", d.deleted, tables.writes()-writes)
	}
}

// A lease whose holder stopped heartbeating (stale, 20 min) is taken over, as
// the reaper's claim takes one over, and the takeover is reported. The old
// holder's next heartbeat fails: it can no longer act under it.
func TestTeardownReapTakesOverAStaleLease(t *testing.T) {
	ctx := context.Background()
	tables := newTDTables(t)
	tables.idle(t, "us-east-1")
	stale := tables.claimed(t, lifecycle.ScopeGlobal, "spawn-ttl-reaper", 30*time.Minute)
	tables.at(tdNow.Add(-29*time.Minute), func() {
		if err := stale.Step(ctx, "delete AWS::IAM::Role arn:aws:iam::"+tdAcct+":role/x"); err != nil {
			t.Fatal(err)
		}
	})
	d := &leaseDeleter{t: t, tables: tables}
	leaser, notes := tables.leaserNotes(t)
	res, err := executeTeardown(ctx, tdScopedPlan(t), tdAcct, footprint.ModeReap, d, leaser)
	if err != nil {
		t.Fatalf("reap over a stale lease: %v (%+v)", err, res)
	}
	if len(d.deleted) != 4 || len(d.unfenced) != 0 {
		t.Errorf("deleted %v, of which without the lease %v", d.deleted, d.unfenced)
	}
	for _, want := range []string{"took over a stale teardown lease on global: held by spawn-ttl-reaper",
		`at step "delete AWS::IAM::Role arn:aws:iam::` + tdAcct + `:role/x"`, "last heartbeat 2026-12-29T11:31:00Z (29m0s ago)"} {
		if !strings.Contains(notes.String(), want) {
			t.Errorf("the takeover note does not say %q:\n%s", want, notes)
		}
	}
	if err := stale.Step(ctx, "delete"); !errors.Is(err, lifecycle.ErrLeaseLost) {
		t.Errorf("the stale holder's heartbeat after the takeover: %v, want ErrLeaseLost", err)
	}
	if it, _ := tables.item(t, lifecycle.ScopeGlobal); it.Lease != nil || it.State != lifecycle.StateActive {
		t.Errorf("global after the reap: %+v, want released", it)
	}
}

// A creator's MarkActive and the teardown never both proceed, wherever the
// mark lands: before the claim, the claim is refused and nothing is deleted
// (and the scope claimed before it is given back); during the teardown, the
// mark waits on the live lease and gives up, and the teardown deletes; once
// the lease is given back, the mark goes through.
func TestTeardownReapAndACreatorNeverBothProceed(t *testing.T) {
	ctx := context.Background()

	t.Run("a mark between the read and the claim", func(t *testing.T) {
		tables := newTDTables(t)
		tables.idle(t, "us-east-1")
		tables.idle(t, lifecycle.ScopeGlobal)
		creator := tables.creator(t, time.Minute)
		var marked error
		updates := 0
		armed := true
		f := tables.fake("us-east-1")
		f.Hook = func(_ context.Context, op string) {
			if !armed || op != "UpdateItem" {
				return
			}
			// us-east-1's claim is the first UpdateItem, the global
			// scope's the second: the creator marks the global scope
			// between its read and its claim.
			if updates++; updates == 2 {
				armed = false
				marked = creator.MarkActive(ctx, fs.Tool, lifecycle.ScopeGlobal)
			}
		}
		d := &leaseDeleter{t: t, tables: tables}
		res, err := executeTeardown(ctx, tdScopedPlan(t), tdAcct, footprint.ModeReap, d, tables.leaser(t))
		f.Hook = nil
		if marked != nil {
			t.Fatalf("the creator's mark: %v", marked)
		}
		if res != nil || len(d.deleted) != 0 {
			t.Fatalf("the teardown ran after the creator marked: %+v, deleted %v", res, d.deleted)
		}
		r := refusalOf(t, err)
		if len(r.Scopes) != 1 || r.Scopes[0].Scope != lifecycle.ScopeGlobal || r.Scopes[0].Kind != leaseInUse ||
			!strings.Contains(r.Scopes[0].Why, "changed while it was being claimed") {
			t.Errorf("refusals %+v, want the global scope in use: changed while claiming", r.Scopes)
		}
		if it, _ := tables.item(t, lifecycle.ScopeGlobal); it.State != lifecycle.StateActive || it.Lease != nil {
			t.Errorf("global: %+v, want the creator's ACTIVE", it)
		}
		if it, _ := tables.item(t, "us-east-1"); it.Lease != nil {
			t.Errorf("us-east-1's lease, claimed before the refusal, was not given back: %+v", it.Lease)
		}
	})

	t.Run("a mark before an absent scope is recorded", func(t *testing.T) {
		tables := newTDTables(t)
		creator := tables.creator(t, time.Minute)
		var marked error
		armed := true
		f := tables.fake("us-east-1")
		f.Hook = func(_ context.Context, op string) {
			if armed && op == "TransactWriteItems" {
				armed = false
				marked = creator.MarkActive(ctx, fs.Tool, "us-east-1")
			}
		}
		d := &leaseDeleter{t: t, tables: tables}
		res, err := executeTeardown(ctx, tdScopedPlan(t), tdAcct, footprint.ModeReap, d, tables.leaser(t))
		f.Hook = nil
		if marked != nil {
			t.Fatalf("the creator's mark: %v", marked)
		}
		if res != nil || len(d.deleted) != 0 {
			t.Fatalf("the teardown ran after the creator marked: %+v, deleted %v", res, d.deleted)
		}
		if r := refusalOf(t, err); len(r.Scopes) != 1 || r.Scopes[0].Scope != "us-east-1" || r.Scopes[0].Kind != leaseInUse {
			t.Errorf("refusals %+v, want us-east-1 in use", r.Scopes)
		}
		if it, ok := tables.item(t, "us-east-1"); !ok || it.State != lifecycle.StateActive || it.Epoch != 1 {
			t.Errorf("us-east-1: %+v, want the creator's ACTIVE", it)
		}
	})

	t.Run("a mark during the teardown", func(t *testing.T) {
		tables := newTDTables(t)
		tables.idle(t, "us-east-1")
		tables.idle(t, lifecycle.ScopeGlobal)
		creator := tables.creator(t, time.Minute)
		marks := map[string]error{}
		d := &leaseDeleter{t: t, tables: tables, onDelete: func(n int, r footprint.Resource) {
			if n == 0 {
				for _, s := range []string{"us-east-1", lifecycle.ScopeGlobal} {
					marks[s] = creator.MarkActive(ctx, fs.Tool, s)
				}
			}
		}}
		res, err := executeTeardown(ctx, tdScopedPlan(t), tdAcct, footprint.ModeReap, d, tables.leaser(t))
		if err != nil {
			t.Fatalf("reap: %v", err)
		}
		if len(d.deleted) != 4 || len(d.unfenced) != 0 {
			t.Errorf("deleted %v, of which without the lease %v", d.deleted, d.unfenced)
		}
		for s, err := range marks {
			if !errors.Is(err, lifecycle.ErrWaitTimeout) {
				t.Errorf("a creator's mark of %s during the teardown: %v, want it to wait and give up (ErrWaitTimeout)", s, err)
			}
		}
		if res.Count(footprint.OutcomeDeleted) != 4 {
			t.Errorf("%+v", res.Actions)
		}
		for _, s := range []string{"us-east-1", lifecycle.ScopeGlobal} {
			if err := creator.MarkActive(ctx, fs.Tool, s); err != nil {
				t.Errorf("a creator's mark of %s once the teardown gave the lease back: %v", s, err)
			}
		}
	})
}

// A failed step does not keep the lease: every scope's is released at the end,
// and the exit is non-zero.
func TestTeardownReapGivesTheLeaseBackAfterAFailedStep(t *testing.T) {
	tables := newTDTables(t)
	tables.idle(t, "us-east-1")
	tables.idle(t, lifecycle.ScopeGlobal)
	failed := errors.New("DependencyViolation (fake)")
	d := &leaseDeleter{t: t, tables: tables, fail: map[string]error{tdSG: failed}}
	res, err := executeTeardown(context.Background(), tdScopedPlan(t), tdAcct, footprint.ModeReap, d, tables.leaser(t))
	if res == nil {
		t.Fatalf("reap: %v", err)
	}
	if got := res.Count(footprint.OutcomeFailed); got != 1 || len(d.deleted) != 3 {
		t.Errorf("failed %d, deleted %v: want the group failed, the rest deleted", got, d.deleted)
	}
	if !errors.Is(teardownExitError(res, err), failed) {
		t.Errorf("exit error %v, want the step's", teardownExitError(res, err))
	}
	for _, s := range []string{"us-east-1", lifecycle.ScopeGlobal} {
		if it, _ := tables.item(t, s); it.Lease != nil || it.State != lifecycle.StateActive {
			t.Errorf("%s after a failed step: %+v, want released", s, it)
		}
	}
}

// A lease lost mid-run (here, the reaper's active Observe removes it, as it
// does when it sees spawn active) stops the run at the next delete, whichever
// scope's it was: the one footprint.Execute heartbeats, or one the deleter
// does. Nothing more is deleted, the exit is non-zero (ErrLeaseLost), the
// other scope's lease is released, and the lost one is left as its taker left
// it.
func TestTeardownReapStopsAndGivesBackAfterALostLease(t *testing.T) {
	ctx := context.Background()
	for _, c := range []struct {
		lost, other string
	}{
		{lifecycle.ScopeGlobal, "us-east-1"}, // Execute's own heartbeat
		{"us-east-1", lifecycle.ScopeGlobal}, // leasedDeleter's
	} {
		t.Run(c.lost, func(t *testing.T) {
			tables := newTDTables(t)
			tables.idle(t, "us-east-1")
			tables.idle(t, lifecycle.ScopeGlobal)
			d := &leaseDeleter{t: t, tables: tables, onDelete: func(n int, _ footprint.Resource) {
				if n == 0 {
					if _, _, err := tables.reaper(t).Observe(ctx, fs.Tool, c.lost, true); err != nil {
						t.Fatal(err)
					}
				}
			}}
			res, err := executeTeardown(ctx, tdScopedPlan(t), tdAcct, footprint.ModeReap, d, tables.leaser(t))
			if res == nil {
				t.Fatalf("reap: %v", err)
			}
			if !slices.Equal(d.deleted, []string{tdProfile}) {
				t.Errorf("deleted %v, want only the profile, before the lease was lost", d.deleted)
			}
			want := []footprint.Outcome{footprint.OutcomeDeleted, footprint.OutcomeStopped, footprint.OutcomeNotRun, footprint.OutcomeNotRun}
			for i, a := range res.Actions {
				if a.Outcome != want[i] {
					t.Errorf("%s: %s (%s), want %s", a.Name, a.Outcome, a.Reason, want[i])
				}
			}
			if stopped := res.Actions[1]; !errors.Is(stopped.Err, lifecycle.ErrLeaseLost) || stopped.Reason != "teardown lease heartbeat failed" {
				t.Errorf("the stopped step: %q, %v; want the heartbeat's lost lease", stopped.Reason, stopped.Err)
			}
			for _, a := range res.Actions[2:] {
				if a.Err != nil {
					t.Errorf("%s not run, with error %v: the stop is the stopped step's", a.Name, a.Err)
				}
			}
			if exit := teardownExitError(res, err); !errors.Is(exit, lifecycle.ErrLeaseLost) {
				t.Errorf("exit error %v, want ErrLeaseLost", exit)
			}
			if it, _ := tables.item(t, c.other); it.Lease != nil || it.State != lifecycle.StateActive {
				t.Errorf("%s after the stop: %+v, want released", c.other, it)
			}
			if it, _ := tables.item(t, c.lost); it.Lease != nil || it.State != lifecycle.StateActive {
				t.Errorf("%s after the stop: %+v, want as the reaper's Observe left it", c.lost, it)
			}
		})
	}
}

// A plan with nothing the guard lets through takes no lease: no scope is
// read or written, and the result is reap's.
func TestTeardownReapWithNothingDeletableTakesNoLease(t *testing.T) {
	rs := tdResources()[3:]                                 // the security group
	rs[0].Tags = map[string]string{"spawn:managed": "true"} // a legacy name match only: kept
	plan := planFile(t, rs, nil)
	tables := newTDTables(t)
	d := &leaseDeleter{t: t, tables: tables}
	res, err := executeTeardown(context.Background(), plan, tdAcct, footprint.ModeReap, d, tables.leaser(t))
	if err != nil || res == nil || res.Mode != footprint.ModeReap || res.Count(footprint.OutcomeKept) != 1 {
		t.Fatalf("%+v, %v", res, err)
	}
	for region, f := range tables.fakes {
		if n := f.Calls("GetItem"); n != 0 {
			t.Errorf("%s's table read %d time(s), want none", region, n)
		}
	}
	if tables.writes() != 0 || len(d.deleted) != 0 {
		t.Errorf("wrote %d, deleted %v", tables.writes(), d.deleted)
	}
}

// The scopes are those of what may be deleted, regions sorted, then the
// global scope; a resource with no region is account-wide.
func TestTeardownScopesAreWhatMayBeDeleted(t *testing.T) {
	tags := map[string]string{libtags.ManagedBy: "spawn", "spawn:managed": "true"}
	rs := append(tdResources(), footprint.Resource{ARN: "arn:aws:ec2:us-west-2:" + tdAcct + ":security-group/sg-2", Type: fs.TypeSecurityGroup,
		Region: "us-west-2", Name: "spawn-mpi-y", Tags: tags},
		footprint.Resource{ARN: "arn:aws:ec2:eu-west-1:" + tdAcct + ":security-group/sg-3", Type: fs.TypeSecurityGroup,
			Region: "eu-west-1", Name: "not-spawns", Tags: tags})
	plan, err := footprint.NewPlan(fs.Tool, fs.Patterns, planFile(t, rs, nil).Resources)
	if err != nil {
		t.Fatal(err)
	}
	if got, want := teardownScopes(plan), []string{"us-east-1", "us-west-2", lifecycle.ScopeGlobal}; !slices.Equal(got, want) {
		t.Errorf("scopes %v, want %v (eu-west-1's group matches no pattern, so nothing is deleted there)", got, want)
	}
	if s := leaseScopeOf(footprint.Resource{}); s != lifecycle.ScopeGlobal {
		t.Errorf("no region: %q, want the global scope", s)
	}
}

// The lease client is the creators' and the reaper's: the global scope in
// lifecyclemark.ControlRegion, and an owner naming the caller, kept to what a
// tag value may hold (it tags a table the lease creates).
func TestTeardownLeaseClientOptions(t *testing.T) {
	o := teardownLeaseOptions(func(string) (lifecycle.API, error) { return nil, nil }, tdCaller)
	if o.ControlRegion != lifecyclemark.ControlRegion || o.WaitTimeout != teardownLeaseWait {
		t.Errorf("options %+v", o)
	}
	if o.Owner != "spawn teardown --plan by "+tdCaller {
		t.Errorf("owner %q", o.Owner)
	}
	if got := teardownLeaseOwner("arn:aws:sts::1:assumed-role/R/a,b(c)"); got != "spawn teardown --plan by arn:aws:sts::1:assumed-role/R/a_b_c_" {
		t.Errorf("owner %q: a tag value may not hold , ( )", got)
	}
	if got := teardownLeaseOwner(""); got != teardownLeaseOwnerBase {
		t.Errorf("owner with no caller %q", got)
	}
}

// The old override is gone, and the help no longer says the lease does not
// exist.
func TestTeardownHasNoLeaseOverride(t *testing.T) {
	if f := teardownCmd.Flags().Lookup("i-understand-no-lease"); f != nil {
		t.Errorf("--i-understand-no-lease is still a flag: %+v", f)
	}
	if err := teardownCmd.ParseFlags([]string{"--i-understand-no-lease"}); err == nil || !strings.Contains(err.Error(), "unknown flag") {
		t.Errorf("--i-understand-no-lease parsed: %v", err)
	}
	for _, stale := range []string{"does not exist yet", "spawn#1654", "refuses to run"} {
		if strings.Contains(teardownCmd.Long, stale) {
			t.Errorf("the help still says %q", stale)
		}
	}
}
