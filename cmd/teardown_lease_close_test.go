package cmd

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/aws/smithy-go"
	"github.com/spore-host/libs/footprint"
	"github.com/spore-host/libs/lifecycle"
	"github.com/spore-host/libs/lifecycle/lifecycletest"
	libtags "github.com/spore-host/libs/tags"

	fs "github.com/spore-host/spawn/pkg/footprintspawn"
	"github.com/spore-host/spawn/pkg/lifecyclemark"
)

// spawn#1804: `spawn teardown --mode reap` closes each lifecycle table it
// created to hold its lease (recording an absent scope idle creates the
// region's table when it has none), once every lease is given back, and only
// those: a table that was there before the run is never closed.

// tdSGWest is a security group in us-west-2, a region of its own table.
const tdSGWest = "arn:aws:ec2:us-west-2:" + tdAcct + ":security-group/sg-2"

// tdPlanOf is a plan of the resources named, of tdResources and tdSGWest.
func tdPlanOf(t *testing.T, arns ...string) *footprint.Report {
	t.Helper()
	all := append(tdResources(), footprint.Resource{ARN: tdSGWest, Type: fs.TypeSecurityGroup, Region: "us-west-2", Name: "spawn-mpi-y",
		Tags: map[string]string{libtags.ManagedBy: "spawn", "spawn:managed": "true"}})
	var rs []footprint.Resource
	for _, r := range all {
		if slices.Contains(arns, r.ARN) {
			rs = append(rs, r)
		}
	}
	if len(rs) != len(arns) {
		t.Fatalf("tdPlanOf(%v): found %d", arns, len(rs))
	}
	return planFile(t, rs, map[string]fs.Facts{tdPolicy: {Residue: "attached only to 1 role(s) listed here, which teardown removes first"}})
}

var tdIAM = []string{tdPolicy, tdRole, tdProfile}

// tableClosed checks that region's table was deleted once, holding nothing
// but the closing sentinel, and is gone.
func tableClosed(t *testing.T, tables *tdTables, region string) {
	t.Helper()
	f := tables.fake(region)
	if d := f.Deletions(); len(d) != 1 || !slices.Equal(d[0].Keys, []string{lifecycle.SentinelKey}) {
		t.Errorf("%s: table deletions %+v, want one, of the table holding only the closing sentinel", region, d)
	}
	if st := f.Status(lifecycle.TableName); st != "" {
		t.Errorf("%s: the table is %s, want it gone", region, st)
	}
}

// tableKept checks that region's table is still there and holds no closing
// sentinel, and that no table was deleted there.
func tableKept(t *testing.T, tables *tdTables, region string) {
	t.Helper()
	f := tables.fake(region)
	if st := f.Status(lifecycle.TableName); st != "ACTIVE" {
		t.Errorf("%s: the table is %q, want it kept, ACTIVE", region, st)
	}
	if d := f.Deletions(); len(d) != 0 {
		t.Errorf("%s: table deletions %+v, want none", region, d)
	}
	if slices.Contains(f.Keys(lifecycle.TableName), lifecycle.SentinelKey) {
		t.Errorf("%s: the closing sentinel is left in the table: %v", region, f.Keys(lifecycle.TableName))
	}
}

// emptyTable leaves region with an empty lifecycle table, as one a teardown
// of an older spawn, or another tool, left: a scope recorded and removed.
func emptyTable(t *testing.T, tables *tdTables, region string) {
	t.Helper()
	ctx := context.Background()
	c := tables.client(t, "an older teardown")
	it, err := c.SetIdleIfUnchanged(ctx, fs.Tool, region, lifecycle.Expect{})
	if err != nil {
		t.Fatal(err)
	}
	if err := c.RemoveIfUnchanged(ctx, fs.Tool, region, lifecycle.ExpectOf(it, true)); err != nil {
		t.Fatal(err)
	}
	if keys := tables.fake(region).Keys(lifecycle.TableName); len(keys) != 0 || tables.fake(region).Status(lifecycle.TableName) != "ACTIVE" {
		t.Fatalf("%s: %v, want an empty ACTIVE table", region, keys)
	}
}

// A table the run created is closed once every lease is given back: a
// region's, the global scope's in the control region, and one a region's
// scope and the global scope share (closed once, after both).
func TestTeardownReapClosesTheTablesItCreated(t *testing.T) {
	for _, c := range []struct {
		name    string
		arns    []string
		regions []string
	}{
		{"a region's", []string{tdSG}, []string{"us-east-1"}},
		{"the global scope's, in " + lifecyclemark.ControlRegion, tdIAM, []string{lifecyclemark.ControlRegion}},
		{"one shared by us-east-1 and the global scope", append([]string{tdSG}, tdIAM...), []string{"us-east-1"}},
		{"us-west-2's and the global scope's", append([]string{tdSGWest}, tdIAM...), []string{"us-east-1", "us-west-2"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			tables := newTDTables(t)
			d := &leaseDeleter{t: t, tables: tables}
			leaser, notes := tables.leaserNotes(t)
			res, err := executeTeardown(context.Background(), tdPlanOf(t, c.arns...), tdAcct, footprint.ModeReap, d, leaser)
			if err != nil {
				t.Fatalf("reap: %v (%+v)", err, res)
			}
			if len(d.deleted) != len(c.arns) || len(d.unfenced) != 0 {
				t.Errorf("deleted %v, of which without the lease %v", d.deleted, d.unfenced)
			}
			for _, r := range c.regions {
				tableClosed(t, tables, r)
			}
			if notes.Len() != 0 {
				t.Errorf("notes for a table closed: %s", notes)
			}
		})
	}
}

// A table that was there before the run is never closed, even when it is
// empty and the run leaves it so: it is not this run's. A table the same run
// created in another region is.
func TestTeardownReapNeverClosesATableThatWasThere(t *testing.T) {
	for _, c := range []struct {
		name   string
		arns   []string
		closed []string
	}{
		{"a region's", []string{tdSG}, nil},
		{"the control region's, for the global scope", tdIAM, nil},
		{"us-east-1's, beside us-west-2's it created", append([]string{tdSG, tdSGWest}, tdIAM...), []string{"us-west-2"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			tables := newTDTables(t)
			emptyTable(t, tables, "us-east-1")
			d := &leaseDeleter{t: t, tables: tables}
			leaser, notes := tables.leaserNotes(t)
			res, err := executeTeardown(context.Background(), tdPlanOf(t, c.arns...), tdAcct, footprint.ModeReap, d, leaser)
			if err != nil {
				t.Fatalf("reap: %v (%+v)", err, res)
			}
			if len(d.deleted) != len(c.arns) || len(d.unfenced) != 0 {
				t.Errorf("deleted %v, of which without the lease %v", d.deleted, d.unfenced)
			}
			east := tables.fake("us-east-1")
			if keys := east.Keys(lifecycle.TableName); len(keys) != 0 {
				t.Errorf("us-east-1 after the run: %v, want the table as empty as it was", keys)
			}
			tableKept(t, tables, "us-east-1")
			if n := east.Calls("Scan") + east.Calls("PutItem"); n != 0 {
				t.Errorf("us-east-1: %d Scan or PutItem call(s): a close was tried on a table that was there", n)
			}
			for _, r := range c.closed {
				tableClosed(t, tables, r)
			}
			if notes.Len() != 0 {
				t.Errorf("notes: %s", notes)
			}
		})
	}
}

// A table the run created is kept when an item is in it once the leases are
// given back: another tool's, a spawn creator's mark made during the run in
// a scope the run does not hold, or a spawn creator's that waited on the
// lease and marks as it is given back. Each is left as it was written, and
// so is the table, with no closing sentinel in it.
func TestTeardownReapKeepsATableItCreatedThatHoldsAnItem(t *testing.T) {
	ctx := context.Background()
	for _, c := range []struct {
		name string
		arns []string
		// mark runs during the run, once the table is there.
		mark func(t *testing.T, tables *tdTables, d *leaseDeleter)
		key  string
	}{
		{"another tool's item", []string{tdSG}, func(t *testing.T, tables *tdTables, d *leaseDeleter) {
			d.onDelete = func(n int, _ footprint.Resource) {
				if n == 0 {
					if err := tables.client(t, "lagotto").MarkActive(ctx, libtags.ToolLagotto, "us-east-1"); err != nil {
						t.Fatal(err)
					}
				}
			}
		}, lifecycle.ItemKey(libtags.ToolLagotto, "us-east-1")},
		{"a creator's mark during the run, in a scope it does not hold", tdIAM, func(t *testing.T, tables *tdTables, d *leaseDeleter) {
			d.onDelete = func(n int, _ footprint.Resource) {
				if n == 0 {
					if err := tables.creator(t, 0).MarkActive(ctx, fs.Tool, "us-east-1"); err != nil {
						t.Fatal(err)
					}
				}
			}
		}, lifecycle.ItemKey(fs.Tool, "us-east-1")},
		{"a creator's mark as the lease is given back", []string{tdSG}, func(t *testing.T, tables *tdTables, _ *leaseDeleter) {
			creator := tables.creator(t, 0)
			armed := true
			f := tables.fake("us-east-1")
			f.Hook = func(_ context.Context, op string) {
				// The close's closing sentinel is the run's only PutItem:
				// the creator's mark lands right before it.
				if armed && op == "PutItem" {
					armed = false
					if err := creator.MarkActive(ctx, fs.Tool, "us-east-1"); err != nil {
						t.Error(err)
					}
				}
			}
		}, lifecycle.ItemKey(fs.Tool, "us-east-1")},
	} {
		t.Run(c.name, func(t *testing.T) {
			tables := newTDTables(t)
			d := &leaseDeleter{t: t, tables: tables}
			c.mark(t, tables, d)
			leaser, notes := tables.leaserNotes(t)
			res, err := executeTeardown(ctx, tdPlanOf(t, c.arns...), tdAcct, footprint.ModeReap, d, leaser)
			tables.fake("us-east-1").Hook = nil
			if err != nil {
				t.Fatalf("reap: %v (%+v)", err, res)
			}
			if len(d.deleted) != len(c.arns) || len(d.unfenced) != 0 {
				t.Errorf("deleted %v, of which without the lease %v", d.deleted, d.unfenced)
			}
			f := tables.fake("us-east-1")
			if n := f.Calls("Scan"); n == 0 {
				t.Errorf("no Scan: the close of the table the run created was never tried")
			}
			tableKept(t, tables, "us-east-1")
			if keys := f.Keys(lifecycle.TableName); !slices.Equal(keys, []string{c.key}) {
				t.Errorf("us-east-1 holds %v, want only %s", keys, c.key)
			}
			if notes.Len() != 0 {
				t.Errorf("notes for a table kept because it is in use: %s", notes)
			}
		})
	}
}

// tdDenied is IAM's refusal of op on the lifecycle table.
func tdDenied(op string) error {
	return &smithy.GenericAPIError{Code: "AccessDeniedException", Message: "User: " + tdCaller + " is not authorized to perform: dynamodb:" + op +
		" on resource: arn:aws:dynamodb:us-east-1:" + tdAcct + ":table/" + lifecycle.TableName}
}

// failing fails op on f with err.
func failing(f *lifecycletest.Fake, op string, err error) {
	f.Err = func(o string, _ any) error {
		if o == op {
			return err
		}
		return nil
	}
}

// A close the account's IAM refuses (a spawn-user-lifecycle policy from
// before the close, without dynamodb:Scan or dynamodb:DeleteTable), or that
// fails, is one note: the table is left, without the closing sentinel, and
// the run's result and exit status are as they would be without it.
func TestTeardownReapOnlyNotesARefusedClose(t *testing.T) {
	for _, c := range []struct {
		name, op string
		err      error
		want     []string
	}{
		{"Scan refused", "Scan", tdDenied("Scan"), []string{"closing it was refused",
			"dynamodb:Scan and dynamodb:DeleteTable", lifecyclemark.UserPolicy, "'spawn setup-account'", "not authorized to perform: dynamodb:Scan"}},
		{"DeleteTable refused", "DeleteTable", tdDenied("DeleteTable"), []string{"closing it was refused",
			"dynamodb:Scan and dynamodb:DeleteTable", lifecyclemark.UserPolicy, "not authorized to perform: dynamodb:DeleteTable"}},
		{"DeleteTable failed", "DeleteTable", &smithy.GenericAPIError{Code: "InternalServerError", Message: "fake"},
			[]string{"closing it failed", "InternalServerError"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			tables := newTDTables(t)
			failing(tables.fake("us-east-1"), c.op, c.err)
			d := &leaseDeleter{t: t, tables: tables}
			leaser, notes := tables.leaserNotes(t)
			res, err := executeTeardown(context.Background(), tdScopedPlan(t), tdAcct, footprint.ModeReap, d, leaser)
			tables.fake("us-east-1").Err = nil
			if err != nil {
				t.Fatalf("reap: %v, want no error from the close", err)
			}
			if exit := teardownExitError(res, err); exit != nil || res.Count(footprint.OutcomeDeleted) != 4 {
				t.Errorf("exit %v, %d deleted: want the run's own outcome", exit, res.Count(footprint.OutcomeDeleted))
			}
			tableKept(t, tables, "us-east-1")
			if keys := tables.fake("us-east-1").Keys(lifecycle.TableName); len(keys) != 0 {
				t.Errorf("us-east-1 holds %v, want the table left empty", keys)
			}
			got := notes.String()
			if n := strings.Count(got, "note: "); n != 1 {
				t.Errorf("%d notes, want one:\n%s", n, got)
			}
			for _, want := range append([]string{"the lifecycle table " + lifecycle.TableName + " in us-east-1, which this teardown created", "is left"}, c.want...) {
				if !strings.Contains(got, want) {
					t.Errorf("the note does not say %q:\n%s", want, got)
				}
			}
		})
	}
}

// cancellable makes f answer a call made on a cancelled context with the
// context's error, as the SDK does, which lifecycletest.Fake does not.
func cancellable(f *lifecycletest.Fake, also func(op string) error) {
	var cancelled error
	f.Hook = func(ctx context.Context, _ string) { cancelled = ctx.Err() }
	f.Err = func(op string, _ any) error {
		if cancelled != nil {
			return cancelled
		}
		if also != nil {
			return also(op)
		}
		return nil
	}
}

// A run cancelled partway (an interrupt) still gives its leases back and
// closes the table it created, on contexts that outlive its own. When the
// close is refused, it is one note, and the table is left.
func TestTeardownReapClosesItsTableWhenCancelled(t *testing.T) {
	for _, refused := range []bool{false, true} {
		name := "closed"
		if refused {
			name = "refused"
		}
		t.Run(name, func(t *testing.T) {
			tables := newTDTables(t)
			var also func(op string) error
			if refused {
				also = func(op string) error {
					if op == "Scan" {
						return tdDenied("Scan")
					}
					return nil
				}
			}
			cancellable(tables.fake("us-east-1"), also)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			d := &leaseDeleter{t: t, tables: tables, onDelete: func(n int, _ footprint.Resource) {
				if n == 0 {
					cancel()
				}
			}}
			leaser, notes := tables.leaserNotes(t)
			res, err := executeTeardown(ctx, tdScopedPlan(t), tdAcct, footprint.ModeReap, d, leaser)
			tables.fake("us-east-1").Hook, tables.fake("us-east-1").Err = nil, nil
			if res == nil || !slices.Equal(d.deleted, []string{tdProfile}) {
				t.Fatalf("reap: %+v, %v, deleted %v: want only the profile deleted before the interrupt", res, err, d.deleted)
			}
			var notGivenBack *leaseGiveBackError
			if errors.As(err, &notGivenBack) {
				t.Fatalf("the leases were not given back after the interrupt: %v", err)
			}
			for _, s := range []string{"us-east-1", lifecycle.ScopeGlobal} {
				if it, ok := tables.item(t, s); ok {
					t.Errorf("%s: %+v left behind, want it finished", s, it)
				}
			}
			if !refused {
				tableClosed(t, tables, "us-east-1")
				if notes.Len() != 0 {
					t.Errorf("notes: %s", notes)
				}
				return
			}
			tableKept(t, tables, "us-east-1")
			if got := notes.String(); strings.Count(got, "note: ") != 1 || !strings.Contains(got, "closing it was refused") {
				t.Errorf("notes %q, want one, of the refused close", got)
			}
		})
	}
}

// A refusal on a later scope, once an earlier scope's lease was taken in a
// table the run created, gives that lease back and closes the table: nothing
// was deleted, and nothing the run wrote is left.
func TestTeardownReapClosesItsTableAfterARefusal(t *testing.T) {
	ctx := context.Background()
	tables := newTDTables(t)
	tables.active(t, lifecycle.ScopeGlobal)
	creator := tables.creator(t, 0)
	var marked error
	armed := true
	east := tables.fake("us-east-1")
	east.Hook = func(_ context.Context, op string) {
		// The global scope's lock is us-east-1's first UpdateItem: the
		// creator marks it between the read and the lock.
		if armed && op == "UpdateItem" {
			armed = false
			marked = creator.MarkActive(ctx, fs.Tool, lifecycle.ScopeGlobal)
		}
	}
	d := &leaseDeleter{t: t, tables: tables}
	leaser, notes := tables.leaserNotes(t)
	res, err := executeTeardown(ctx, tdPlanOf(t, append([]string{tdSGWest}, tdIAM...)...), tdAcct, footprint.ModeReap, d, leaser)
	east.Hook = nil
	if marked != nil {
		t.Fatalf("the creator's mark: %v", marked)
	}
	if res != nil || len(d.deleted) != 0 {
		t.Fatalf("ran after the creator marked: %+v, deleted %v", res, d.deleted)
	}
	if r := refusalOf(t, err); len(r.Scopes) != 1 || r.Scopes[0].Scope != lifecycle.ScopeGlobal || r.Scopes[0].Kind != leaseInUse {
		t.Errorf("refusals %+v, want the global scope in use", r.Scopes)
	}
	if it, ok := tables.item(t, "us-west-2"); ok {
		t.Errorf("us-west-2: %+v left behind, want it finished", it)
	}
	tableClosed(t, tables, "us-west-2")
	if n := east.Calls("DeleteTable") + east.Calls("Scan"); n != 0 {
		t.Errorf("us-east-1, which was there before the run: %d close call(s)", n)
	}
	if notes.Len() != 0 {
		t.Errorf("notes: %s", notes)
	}
}
