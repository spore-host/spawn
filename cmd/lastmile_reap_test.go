package cmd

import (
	"context"
	"io"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/service/dynamodb/types"
	"github.com/aws/smithy-go"
	fp "github.com/spore-host/libs/footprint"
	"github.com/spore-host/libs/lastmile"
	"github.com/spore-host/libs/lifecycle"
	"github.com/spore-host/libs/tags"

	fs "github.com/spore-host/spawn/pkg/footprintspawn"
	"github.com/spore-host/spawn/pkg/lastmilespawn"
	"github.com/spore-host/spawn/pkg/lifecyclemark"
	"github.com/spore-host/spawn/pkg/reaperdeploy"
)

// Reap mode (spawn#1824). lastMileReapEnabled is off in this release, so
// these tests switch it on through its seam (lastMileReap), as lagotto's
// tests of its reap did before it was switched on.

// lmReapWorld is a world with reap switched on, the residue as the reaper's
// self-removal leaves it, and the control region's table there, holding
// another tool's item (as libs/lastmile needs to fence the residue: with
// none, the residue waits for a creator to make the table).
func lmReapWorld(t *testing.T) *lmWorld {
	t.Helper()
	w := newLMWorld(t)
	lastMileReap = true
	w.residueLeft()
	w.table(lmEast)
	if err := w.participant("calque").MarkActive(context.Background(), tags.ToolCalque, lifecycle.ScopeGlobal); err != nil {
		t.Fatal(err)
	}
	return w
}

// lmItem is spawn's item of scope, or nil.
func lmItem(w *lmWorld, scope string) map[string]types.AttributeValue {
	region := scope
	if scope == lifecycle.ScopeGlobal {
		region = lifecyclemark.ControlRegion
	}
	return w.fake(region).Item(lifecycle.TableName, lifecycle.ItemKey(tags.ToolSpawn, scope))
}

func lmDid(res lastmile.Result, kind lastmile.Kind) []string {
	var out []string
	for _, a := range res.Did {
		if a.Kind == kind {
			out = append(out, a.Target)
		}
	}
	return out
}

func lmResidueARNs() []string {
	return []string{
		reaperdeploy.TeardownScheduleGroupARN(lmEast, lmAccount),
		reaperdeploy.TeardownScheduleGroupARN(lmWest, lmAccount),
		reaperdeploy.TeardownInvokeRoleARN(lmAccount),
	}
}

// TestLastMileReapRemovesTheResidue: with reap on and SPORE_LASTMILE unset,
// the last mile removes exactly the residue, with the calls `spawn reaper
// teardown` makes (each group, then the role's one inline policy and the
// role), under the global lease, which it finishes; it reads no footprint,
// probes before it claims, and prints the one notice line to stderr whatever
// the verbosity. The command's output and exit status are untouched.
func TestLastMileReapRemovesTheResidue(t *testing.T) {
	w := lmReapWorld(t)
	lmProbe(t, "lm-probe", "out\n", nil)
	stdout, stderr, err := lmExec(t, "lm-probe")
	if err != nil || stdout != "out\n" {
		t.Fatalf("the command became %q, %v", stdout, err)
	}
	if w.opts.Mode != lastmile.ModeReap || w.result.Mode != lastmile.ModeReap {
		t.Fatalf("passed %q, ran as %q; want reap (the default once switched on)", w.opts.Mode, w.result.Mode)
	}
	got := w.residueDeletes()
	want := []string{
		"DeleteScheduleGroup " + lmEast,
		"DeleteScheduleGroup " + lmWest,
		"DeleteRolePolicy " + reaperdeploy.TeardownInvokeRoleName,
		"DeleteRole " + reaperdeploy.TeardownInvokeRoleName,
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("deletes = %v, want %v (warnings %v, notes %v)", got, want, w.result.Warnings, w.result.Notes)
	}
	if d := lmDid(w.result, lastmile.KindDelete); !reflect.DeepEqual(d, lmResidueARNs()) {
		t.Errorf("did delete %v, want %v", d, lmResidueARNs())
	}
	if len(w.probes) == 0 {
		t.Error("nothing was probed before the claim")
	}
	for _, p := range w.probes {
		if strings.Contains(p, " "+reaperdeploy.TeardownInvokeRoleName+" ") || strings.HasSuffix(p, " "+reaperdeploy.TeardownScheduleGroup) {
			t.Errorf("a probe named the real resource: %s", p)
		}
	}
	if w.fpCalls != 0 {
		t.Errorf("the residue reap read the footprint %d time(s)", w.fpCalls)
	}
	if it := lmItem(w, lifecycle.ScopeGlobal); it != nil {
		t.Errorf("spawn's global item, made to fence the residue, is left: %v", it)
	}
	if !w.hasTable(lmEast) {
		t.Error("the control region's table, holding calque's item, was closed")
	}
	for _, want := range []string{
		"spawn: removed 3 unused spawn resources",
		reaperdeploy.TeardownScheduleGroup + " (" + lmEast + ")", reaperdeploy.TeardownScheduleGroup + " (" + lmWest + ")",
		reaperdeploy.TeardownInvokeRoleName, lastmile.EnvVar + "=report",
	} {
		if !strings.Contains(stderr, want) {
			t.Errorf("the notice lacks %q:\n%s", want, stderr)
		}
	}
	if strings.Contains(stderr, "debug:") {
		t.Errorf("debug lines without --verbose:\n%s", stderr)
	}
}

// TestLastMileReapDeletesNothingInReportMode: report mode deletes nothing and
// writes nothing, with reap switched on and SPORE_LASTMILE=report, and with
// it off whatever SPORE_LASTMILE says; and it probes nothing and prints no
// notice.
func TestLastMileReapDeletesNothingInReportMode(t *testing.T) {
	for _, tc := range []struct {
		name string
		on   bool
		env  string
	}{
		{"switched on, SPORE_LASTMILE=report", true, "report"},
		{"switched on, SPORE_LASTMILE=bogus", true, "bogus"},
		{"switched off, SPORE_LASTMILE=reap", false, "reap"},
		{"switched off, SPORE_LASTMILE unset", false, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := lmReapWorld(t)
			lastMileReap = tc.on
			t.Setenv(lastmile.EnvVar, tc.env)
			before := w.writes()
			lmProbe(t, "lm-probe", "", nil)
			_, stderr, err := lmExec(t, "lm-probe")
			if err != nil {
				t.Fatal(err)
			}
			if w.result.Mode != lastmile.ModeReport {
				t.Errorf("ran as %q, want report", w.result.Mode)
			}
			if d := w.residueDeletes(); len(d) != 0 || len(w.probes) != 0 || w.writes() != before || len(w.result.Did) != 0 {
				t.Errorf("deleted %v, probed %v, %d write(s), did %v; want none", d, w.probes, w.writes()-before, w.result.Did)
			}
			var would []string
			for _, a := range w.result.WouldDo {
				if a.Kind == lastmile.KindDelete {
					would = append(would, a.Target)
				}
			}
			if !reflect.DeepEqual(would, lmResidueARNs()) {
				t.Errorf("would delete %v, want the residue %v", would, lmResidueARNs())
			}
			if stderr != "" {
				t.Errorf("report mode wrote to stderr:\n%s", stderr)
			}
		})
	}
}

// TestLastMileReapGuards: each guard refuses, and then nothing is deleted
// and no lease is left: spore.host's infra account; spore-host:role=service
// or another tool's spore-host:managed-by on the residue; the reaper's
// function or role still there; a group still holding a job; a spawn item
// left in any scope; the global lease held by another; a probe IAM refuses;
// no control-region table; and too little of the budget left to claim.
func TestLastMileReapGuards(t *testing.T) {
	denied := &smithy.GenericAPIError{Code: "AccessDenied", Message: "User is not authorized to perform: iam:DeleteRole"}
	for _, tc := range []struct {
		name  string
		setup func(t *testing.T, w *lmWorld)
		// why is a line the run must log or record ("" for none checked).
		why string
	}{
		{"spore.host's infra account", func(t *testing.T, w *lmWorld) {
			lastMileAccount = func() string { return fs.InfraAccountID }
		}, ""},
		{"spore-host:role=service on the residue", func(t *testing.T, w *lmWorld) {
			w.roles[reaperdeploy.TeardownInvokeRoleName][tags.Role] = tags.RoleService
			for _, g := range w.groups {
				g.tags[tags.Role] = tags.RoleService
			}
		}, `ownership is "foreign"`},
		{"another tool's spore-host:managed-by on the residue", func(t *testing.T, w *lmWorld) {
			w.roles[reaperdeploy.TeardownInvokeRoleName][tags.ManagedBy] = string(tags.ToolLagotto)
			for _, g := range w.groups {
				g.tags[tags.ManagedBy] = string(tags.ToolLagotto)
			}
		}, `ownership is "foreign"`},
		{"the reaper's function still deployed", func(t *testing.T, w *lmWorld) {
			w.functions[lmWest] = true
		}, "is deployed"},
		{"the reaper's role still there", func(t *testing.T, w *lmWorld) {
			w.roles[reaperdeploy.RoleName] = lmManaged()
		}, reaperdeploy.RoleName},
		{"a group still holding a self-removal job", func(t *testing.T, w *lmWorld) {
			w.groups[lmEast].jobs = []string{reaperdeploy.JobLogGroup}
		}, reaperdeploy.JobLogGroup},
		{"a spawn item left in a region", func(t *testing.T, w *lmWorld) {
			if err := w.participant("spawn-cli").MarkActive(context.Background(), tags.ToolSpawn, lmWest); err != nil {
				t.Fatal(err)
			}
		}, "residue kept"},
		{"the global lease held by another", func(t *testing.T, w *lmWorld) {
			c := w.participant("spawn teardown --plan by someone")
			ctx := context.Background()
			it, err := c.SetIdleIfUnchanged(ctx, tags.ToolSpawn, lifecycle.ScopeGlobal, lifecycle.Expect{})
			if err != nil {
				t.Fatal(err)
			}
			if _, err := c.ClaimIfUnchanged(ctx, tags.ToolSpawn, lifecycle.ScopeGlobal, 0, lifecycle.ExpectOf(it, true)); err != nil {
				t.Fatal(err)
			}
		}, "teardown in progress"},
		{"a probe IAM refuses", func(t *testing.T, w *lmWorld) {
			w.probeErr = denied
		}, "may not delete"},
		{"no control-region table", func(t *testing.T, w *lmWorld) {
			delete(w.fakes, lmEast) // the table, and calque's item in it
		}, "cannot tell whether it may write the lease"},
		{"too little of the budget left to claim", func(t *testing.T, w *lmWorld) {
			lastMileBudget = time.Second
			w.fnDelay = 150 * time.Millisecond
		}, "of the budget left"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := lmReapWorld(t)
			tc.setup(t, w)
			globalBefore := lmItem(w, lifecycle.ScopeGlobal)
			lmProbe(t, "lm-probe", "out\n", nil)
			stdout, stderr, err := lmExec(t, "lm-probe", "-v")
			if err != nil || stdout != "out\n" {
				t.Fatalf("the command became %q, %v", stdout, err)
			}
			if d := w.residueDeletes(); len(d) != 0 {
				t.Errorf("deleted %v; want nothing", d)
			}
			if len(lmDid(w.result, lastmile.KindDelete)) != 0 {
				t.Errorf("did %v", w.result.Did)
			}
			if after := lmItem(w, lifecycle.ScopeGlobal); !reflect.DeepEqual(after, globalBefore) {
				t.Errorf("spawn's global item changed: %v, was %v", after, globalBefore)
			}
			if tc.why != "" && !strings.Contains(stderr, tc.why) {
				t.Errorf("the log does not say %q:\n%s", tc.why, stderr)
			}
			if strings.Contains(stderr, "spawn: removed") {
				t.Errorf("a notice with nothing removed:\n%s", stderr)
			}
			if tc.name == "no control-region table" && w.hasTable(lmEast) {
				t.Error("the last mile made a lifecycle table")
			}
		})
	}
}

// TestLastMileReapFinishesAStaleTeardownWithNothingLeft: a `spawn teardown
// --mode reap` killed part-way leaves its lease to go stale. With nothing of
// the scope left to delete, the last mile takes the stale lease over,
// finishes it, and closes the table it leaves empty; with something left
// (here a security group), it takes nothing: that delete is the user's
// `spawn teardown`'s, and the stale item is left as it was.
func TestLastMileReapFinishesAStaleTeardownWithNothingLeft(t *testing.T) {
	t.Run("nothing left", func(t *testing.T) {
		w := newLMWorld(t)
		lastMileReap = true
		w.staleLease(lmWest)
		lmProbe(t, "lm-probe", "", nil)
		_, stderr, err := lmExec(t, "lm-probe")
		if err != nil {
			t.Fatal(err)
		}
		if d := lmDid(w.result, lastmile.KindResumeTeardown); !reflect.DeepEqual(d, []string{lifecycle.ItemKey(tags.ToolSpawn, lmWest)}) {
			t.Errorf("resumed %v, want the stale us-west-2 teardown (warnings %v, notes %v)", d, w.result.Warnings, w.result.Notes)
		}
		if it := lmItem(w, lmWest); it != nil {
			t.Errorf("the stale item is still there: %v", it)
		}
		if w.hasTable(lmWest) || !slices.Contains(lmDid(w.result, lastmile.KindCloseTable), lifecycle.TableName) {
			t.Errorf("the emptied us-west-2 table was not closed: did %v", w.result.Did)
		}
		if len(w.residueDeletes()) != 0 {
			t.Errorf("deleted %v", w.residueDeletes())
		}
		if !strings.Contains(stderr, "spawn: removed 1 unused spawn resource") || !strings.Contains(stderr, lifecycle.TableName+" ("+lmWest+")") {
			t.Errorf("the notice does not name the closed table:\n%s", stderr)
		}
	})
	t.Run("a resource left to delete", func(t *testing.T) {
		w := newLMWorld(t)
		lastMileReap = true
		w.staleLease(lmWest)
		sg := fp.Resource{ARN: "arn:aws:ec2:us-west-2:" + lmAccount + ":security-group/sg-0123456789abcdef0", Type: fs.TypeSecurityGroup,
			Region: lmWest, Name: "spawn-sg-x", Ownership: fp.OwnershipTagged, Class: fp.ClassLitter, Tags: lmManaged()}
		w.report.Resources = []fp.Resource{sg}
		item := lmItem(w, lmWest)
		before := w.writes()
		lmProbe(t, "lm-probe", "", nil)
		if _, _, err := lmExec(t, "lm-probe"); err != nil {
			t.Fatal(err)
		}
		if len(w.result.Did) != 0 || w.writes() != before {
			t.Errorf("did %v, %d write(s); want none", w.result.Did, w.writes()-before)
		}
		if after := lmItem(w, lmWest); !reflect.DeepEqual(after, item) {
			t.Error("the stale item changed")
		}
		var notTaken bool
		for _, a := range w.result.WouldDo {
			notTaken = notTaken || (a.Kind == lastmile.KindResumeTeardown && strings.Contains(a.Detail, "not taken") &&
				strings.Contains(a.Detail, "deletes only the self-hosted reaper's teardown residue"))
		}
		if !notTaken {
			t.Errorf("the resume is not reported not taken, and why: %+v", w.result.WouldDo)
		}
	})
}

// TestLastMileReapWiring: in reap mode the lifecycle client writes (but
// makes no table) and the Deleter is the reap one, a footprint.Prober
// through the hold; with the switch off, a reap asked for gets report's.
func TestLastMileReapWiring(t *testing.T) {
	w := lmReapWorld(t)
	t.Setenv(lastmile.EnvVar, "reap")
	rootCmd.SetErr(io.Discard) // the notice
	defer rootCmd.SetErr(nil)
	runLastMile(lmListCmd(t))
	o := w.opts
	h, ok := o.Deleter.(lastmilespawn.HoldingDeleter)
	if !ok {
		t.Fatalf("Deleter is %T, want the HoldingDeleter", o.Deleter)
	}
	if _, ok := h.Deleter.(lastmilespawn.ReapDeleter); !ok {
		t.Errorf("the inner Deleter is %T, want lastmilespawn.ReapDeleter", h.Deleter)
	}
	if _, ok := o.Deleter.(fp.Prober); !ok {
		t.Error("the Deleter is no footprint.Prober: lastmile would claim nothing")
	}
	if err := o.Lifecycle.MarkActive(context.Background(), tags.ToolSpawn, lmWest); err == nil || !strings.Contains(err.Error(), lastmilespawn.ErrNoTableMade.Error()) {
		t.Errorf("a write needing a new table = %v, want ErrNoTableMade", err)
	}
	if err := o.Lifecycle.MarkActive(context.Background(), tags.ToolSpawn, lmEast); err != nil {
		t.Errorf("a write through the reap client = %v, want it to pass", err)
	}

	// The switch is the only way: lastMile given reap with it off reports.
	lastMileReap = false
	dir := t.TempDir()
	lastMileStatePath = func() (string, error) { return dir + "/lifecycle.json", nil }
	lastMile(context.Background(), lastmile.ModeReap, func(string, ...any) {})
	if w.opts.Mode != lastmile.ModeReport {
		t.Errorf("lastMile(reap) with the switch off passed %q, want report", w.opts.Mode)
	}
	if _, ok := w.opts.Deleter.(lastmilespawn.HoldingDeleter).Deleter.(lastmilespawn.ReportOnlyDeleter); !ok {
		t.Errorf("with the switch off the Deleter is %T", w.opts.Deleter.(lastmilespawn.HoldingDeleter).Deleter)
	}
}

// TestLastMileModeSwitch: the mode for each SPORE_LASTMILE value, with the
// switch off (this release: everything reports, and a reap asked for is
// reported as asked) and on (unset is reap, as lagotto's; a typo reports).
func TestLastMileModeSwitch(t *testing.T) {
	if lastMileReapEnabled {
		t.Fatal("lastMileReapEnabled is on: it stays off until a release of report logs is reviewed (spawn#1824)")
	}
	for _, tc := range []struct {
		on          bool
		env         string
		mode, asked lastmile.Mode
	}{
		{false, "", lastmile.ModeReport, lastmile.ModeReport},
		{false, "report", lastmile.ModeReport, lastmile.ModeReport},
		{false, "reap", lastmile.ModeReport, lastmile.ModeReap},
		{false, "off", lastmile.ModeOff, lastmile.ModeOff},
		{false, "bogus", lastmile.ModeReport, lastmile.ModeReport},
		{true, "", lastmile.ModeReap, lastmile.ModeReap},
		{true, "reap", lastmile.ModeReap, lastmile.ModeReap},
		{true, "report", lastmile.ModeReport, lastmile.ModeReport},
		{true, "off", lastmile.ModeOff, lastmile.ModeOff},
		{true, "bogus", lastmile.ModeReport, lastmile.ModeReport},
	} {
		newLMWorld(t)
		lastMileReap = tc.on
		t.Setenv(lastmile.EnvVar, tc.env)
		if mode, asked := lastMileMode(); mode != tc.mode || asked != tc.asked {
			t.Errorf("switch %v, %s=%q: mode %q asked %q, want %q %q", tc.on, lastmile.EnvVar, tc.env, mode, asked, tc.mode, tc.asked)
		}
	}
}
