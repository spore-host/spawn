package iamcoverage

import (
	"go/constant"
	"go/types"
	"sort"
	"strings"
	"testing"

	"golang.org/x/tools/go/ssa"
)

// handoffActions are how a spawn command has an orchestrator Lambda launch
// for it later (spawn#1675): invoking one (the sweep orchestrator, through
// pkg/sweep.InvokeSweepOrchestrator, and the pipeline orchestrator), or
// writing an EventBridge schedule that fires scheduler-handler, which starts a
// sweep and invokes the sweep orchestrator. The Lambdas never mark the
// lifecycle lease: the CLI marks for them, before it hands the work over.
var handoffActions = []string{"lambda:InvokeFunction", "scheduler:CreateSchedule", "scheduler:UpdateSchedule"}

// scheduleWrites are the handoffActions that write a schedule. One that sets
// the schedule DISABLED stops it firing, and hands nothing over
// (disablesSchedule).
var scheduleWrites = map[string]bool{"scheduler:CreateSchedule": true, "scheduler:UpdateSchedule": true}

// unmarkedHandoffs is every handoff TestEveryOrchestratorHandoffMarksTheLease
// finds unmarked that is not fixed yet, as "command | action | function", and
// the issue that fixes it. The gate fails on an unmarked handoff that is not
// here, and on an entry here that is marked now, so the ledger only shrinks.
// Do not add an entry to make the gate pass: mark first, in the account and
// regions the orchestrator will launch in.
var unmarkedHandoffs = map[string]string{
	// The pipeline orchestrator launches each stage in its own account. That
	// is spore.host's infra account, where nothing is marked or torn down,
	// unless the infra profile is the caller's own (a self-hosted or
	// single-account deployment), where it races an idle teardown.
	"spawn pipeline launch | lambda:InvokeFunction | github.com/spore-host/spawn/cmd.runLaunchPipeline": "#1721",
	// A paused schedule is not pending to the reaper, so its regions can go
	// idle; resuming it makes it fire again.
	"spawn schedule resume | scheduler:UpdateSchedule | (*github.com/spore-host/spawn/pkg/scheduler.Client).ResumeSchedule": "#1722",
}

// TestEveryOrchestratorHandoffMarksTheLease: every path from a spawn command
// to a handoff (handoffActions: an orchestrator invoked, or a schedule written
// that will fire) passes, first, through a function that calls
// lifecyclemark.Mark (spawn#1675).
//
// TestEveryCreatorMarksTheLease cannot see these: the creates are the
// Lambdas', and it walks only from the CLI's commands to the CLI's own
// creating calls. A command that hands work to an orchestrator creates
// nothing itself, so nothing held it to the mark, and a detached
// `spawn sweep resume` re-invoked the orchestrator for a sweep the reaper
// counted as finished with no region marked. While a sweep, a pipeline or a
// schedule is in flight the reaper counts its record as activity; the mark
// covers the moment before that, when a teardown may already hold the lease
// and have re-checked.
//
// The handoffs are discovered from the actions each command reaches, and the
// markers from the program, as in TestEveryCreatorMarksTheLease, whose rules
// (closures, the persistent pre- and post-runs) this follows. A marker is
// trusted to mark before it hands over and to mark the regions the
// orchestrator launches in; that is each caller's own test
// (cmd/resume_detached_lease_test.go for the resume).
func TestEveryOrchestratorHandoffMarksTheLease(t *testing.T) {
	prog, err := Load(LoadConfig{Dir: repoRoot, GOOS: "linux", GOARCH: "amd64", Patterns: []string{"."}, Root: repoRoot})
	if err != nil {
		t.Fatal(err)
	}
	var markers []*ssa.Function
	for f := range prog.cg.Nodes {
		if f != nil && callsStatically(f, markFunc) {
			markers = append(markers, f)
		}
	}
	if len(markers) == 0 {
		t.Fatalf("found no function calling %s: the discovery has broken, or nothing marks", markFunc)
	}

	rootPre, runnable := cliCommands()
	found := map[string]bool{}
	handing := map[string]bool{}
	var runFns []*ssa.Function
	for _, c := range runnable {
		var roots []*ssa.Function
		for _, fn := range append([]any{c.fn}, c.pre...) {
			f, err := ssaFor(prog, fn)
			if err != nil {
				t.Fatalf("%s: %v", c.path, err)
			}
			roots = append(roots, f)
		}
		runFns = append(runFns, roots...)
		for _, h := range handoffs(prog, prog.Calls(roots, nil)) {
			handing[c.path] = true
			found[h.action+" | "+h.fn] = true
		}
		for _, h := range handoffs(prog, prog.Calls(roots, markers)) {
			key := c.path + " | " + h.action + " | " + h.fn
			if _, ok := unmarkedHandoffs[key]; ok {
				found["unmarked: "+key] = true
				continue
			}
			t.Errorf("%s hands work to an orchestrator without marking the lifecycle lease first (call lifecyclemark.Mark, "+
				"in the account and regions it will launch in, before the handoff): %s at %s via %s", c.path, h.action, h.pos, h.path)
		}
	}
	roots := prog.Mains()
	for _, fn := range rootPre {
		f, err := ssaFor(prog, fn)
		if err != nil {
			t.Fatal(err)
		}
		roots = append(roots, f)
	}
	for _, h := range handoffs(prog, prog.Calls(roots, append(append([]*ssa.Function{}, runFns...), markers...))) {
		t.Errorf("(every command) hands work to an orchestrator without marking the lifecycle lease first: %s at %s via %s", h.action, h.pos, h.path)
	}

	for key, issue := range unmarkedHandoffs {
		if !found["unmarked: "+key] {
			t.Errorf("unmarkedHandoffs entry %q (%s) is no longer an unmarked handoff (it marks now, or the command or "+
				"function was renamed): delete it", key, issue)
		}
	}
	// Discovery: the handoffs the issue names must be found, unmarked or not,
	// or the walk or the action mapping has broken.
	for _, want := range []string{
		"lambda:InvokeFunction | github.com/spore-host/spawn/pkg/sweep.InvokeSweepOrchestrator",
		"scheduler:CreateSchedule | (*github.com/spore-host/spawn/pkg/scheduler.Client).CreateSchedule",
		"scheduler:UpdateSchedule | (*github.com/spore-host/spawn/pkg/scheduler.Client).ResumeSchedule",
	} {
		if !found[want] {
			t.Errorf("no command reaches the handoff %s: the discovery has broken", want)
		}
	}
	var paths []string
	for p := range handing {
		paths = append(paths, p)
	}
	sort.Strings(paths)
	t.Logf("%d marker functions; commands handing work to an orchestrator: %s", len(markers), strings.Join(paths, ", "))
}

// handoff is one handoff site a walk reaches.
type handoff struct {
	action, fn, pos, path string
}

// handoffs is every handoff site inv reaches: each of handoffActions, except
// a schedule write whose function sets it DISABLED. A site in a closure counts
// only when the closure's enclosing named function is reached, as in
// checkMarked.
func handoffs(prog *Program, inv Inventory) []handoff {
	var out []handoff
	for _, a := range handoffActions {
		for _, s := range inv.Actions[a] {
			f := prog.byStr[s.Func]
			if f != nil {
				top := f
				for top.Parent() != nil {
					top = top.Parent()
				}
				if top != f && inv.PathTo(top.String()) == nil {
					continue
				}
				if scheduleWrites[a] && disablesSchedule(f) {
					continue
				}
			}
			out = append(out, handoff{action: a, fn: s.Func, pos: s.Pos, path: strings.Join(inv.PathTo(s.Func), " -> ")})
		}
	}
	return out
}

// disablesSchedule reports whether f sets the State of an EventBridge
// Scheduler request it builds, and only ever to DISABLED. A request with no
// State is ENABLED (the API's default), and a State that is not a constant
// may be, so either is a handoff.
func disablesSchedule(f *ssa.Function) bool {
	set := false
	for _, b := range f.Blocks {
		for _, ins := range b.Instrs {
			st, ok := ins.(*ssa.Store)
			if !ok {
				continue
			}
			fa, ok := st.Addr.(*ssa.FieldAddr)
			if !ok || !isSchedulerInput(fa.X.Type()) {
				continue
			}
			ptr, _ := fa.X.Type().Underlying().(*types.Pointer)
			if s, _ := ptr.Elem().Underlying().(*types.Struct); s == nil || s.Field(fa.Field).Name() != "State" {
				continue
			}
			c, ok := st.Val.(*ssa.Const)
			if !ok || c.Value == nil || c.Value.Kind() != constant.String || constant.StringVal(c.Value) != "DISABLED" {
				return false
			}
			set = true
		}
	}
	return set
}

// isSchedulerInput reports whether t is a pointer to the EventBridge
// Scheduler SDK's CreateScheduleInput or UpdateScheduleInput.
func isSchedulerInput(t types.Type) bool {
	ptr, ok := t.Underlying().(*types.Pointer)
	if !ok {
		return false
	}
	n, ok := ptr.Elem().(*types.Named)
	if !ok || n.Obj().Pkg() == nil || n.Obj().Pkg().Path() != "github.com/aws/aws-sdk-go-v2/service/scheduler" {
		return false
	}
	return n.Obj().Name() == "CreateScheduleInput" || n.Obj().Name() == "UpdateScheduleInput"
}
