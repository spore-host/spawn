package iamcoverage

import (
	"go/constant"
	"go/token"
	"sort"
	"strings"
	"testing"

	"golang.org/x/tools/go/ssa"

	fs "github.com/spore-host/spawn/pkg/footprintspawn"
	"github.com/spore-host/spawn/pkg/lifecyclemark"
)

// globalScopeActions are the calls that must be fenced by the global scope of
// the lifecycle lease (spawn#1743): creating spawn's IAM (a role, an instance
// profile, a managed policy: createActions of the teardown's IAM types), and
// running an instance, which hands one of them to EC2 whether this launch
// created it or reuses it. A global teardown may delete that IAM, and since
// spawn#1743 the idle teardown no longer waits for every covered region to be
// marked before it judges the global scope: the global mark of every launch
// is what stops it deleting a role a new instance is about to use.
var globalScopeActions = func() []string {
	var out []string
	for _, typ := range []string{fs.TypeInstance, fs.TypeRole, fs.TypeInstanceProfile, fs.TypeManagedPolicy} {
		out = append(out, createActions[typ]...)
	}
	return out
}()

// TestEveryLaunchMarksTheGlobalLease: every path from a spawn command to a
// launch (ec2:RunInstances, or a handoff to an orchestrator Lambda that
// launches: handoffActions) or to an IAM create passes, first, through a
// function whose lifecyclemark.Mark can mark lifecyclemark.ScopeGlobal
// (spawn#1743).
//
// TestEveryCreatorMarksTheLease accepts any mark, and a launch marked only
// its region: Client.Launch did, so a launch that reused spawn's IAM (a
// nested spore's child, --instance-profile naming a spawn profile) left the
// global scope unfenced. That was why the idle teardown held the global scope
// while any covered region was unmarked, a hold that never lifted in a real
// account. The hold is gone; this is what replaces it.
//
// A global marker is discovered, not listed: a function with a static call
// of Mark whose scopes argument may hold the constant ScopeGlobal
// (mayHoldGlobal: a literal, an append, a phi, or what a function it calls
// returns). That a conditional marker includes the global scope when it must
// (Client.Launch's lifecyclemark.LaunchScopes, for every profile spawn's
// teardown may delete) is pkg/lifecyclemark's TestLaunchScopes; this holds
// every launch to such a marker. The walk follows
// TestEveryCreatorMarksTheLease's rules (closures, the persistent pre- and
// post-runs, the DryRun exemption).
func TestEveryLaunchMarksTheGlobalLease(t *testing.T) {
	prog, err := Load(LoadConfig{Dir: repoRoot, GOOS: "linux", GOARCH: "amd64", Patterns: []string{"."}, Root: repoRoot})
	if err != nil {
		t.Fatal(err)
	}
	global := map[string]bool{}
	for _, a := range globalScopeActions {
		global[a] = true
	}
	if !global["ec2:RunInstances"] || !global["iam:CreateRole"] {
		t.Fatalf("globalScopeActions %v lacks the launch or the role create: createActions has changed", globalScopeActions)
	}

	var markers []*ssa.Function
	all := 0
	for f := range prog.cg.Nodes {
		if f == nil || !callsStatically(f, markFunc) {
			continue
		}
		all++
		if marksGlobal(f) {
			markers = append(markers, f)
		}
	}
	// The markers the issue names must be found as global markers, or the
	// value analysis has broken (and every launch would fail here, or, with
	// a broader rule, none would).
	found := map[string]bool{}
	for _, m := range markers {
		found[m.String()] = true
	}
	for _, want := range []string{
		"(*github.com/spore-host/spawn/pkg/aws.Client).Launch",
		"(*github.com/spore-host/spawn/pkg/aws.Client).LaunchWithZoneFallback",
		"(*github.com/spore-host/spawn/pkg/aws.Client).SetupSporedIAMRole",
		"(*github.com/spore-host/spawn/pkg/aws.Client).createOrGetInstanceProfile",
	} {
		if !found[want] {
			t.Errorf("%s is not found to mark the global scope: the discovery has broken, or it no longer marks it", want)
		}
	}
	if len(markers) == 0 || len(markers) == all {
		t.Fatalf("%d of %d markers mark the global scope: the value analysis has broken (some mark only a region)", len(markers), all)
	}
	for name := range creatingExempt {
		f, err := prog.Func(name)
		if err != nil {
			t.Fatalf("creatingExempt: %v", err)
		}
		markers = append(markers, f)
	}

	rootPre, runnable := cliCommands()
	var runFns []*ssa.Function
	launching := map[string]bool{}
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
		if anyCreating(prog.Calls(roots, nil), global) || len(handoffs(prog, prog.Calls(roots, nil))) > 0 {
			launching[c.path] = true
		}
		checkGlobalMarked(t, prog, c.path, prog.Calls(roots, markers), global)
	}
	roots := prog.Mains()
	for _, fn := range rootPre {
		f, err := ssaFor(prog, fn)
		if err != nil {
			t.Fatal(err)
		}
		roots = append(roots, f)
	}
	checkGlobalMarked(t, prog, "(every command)", prog.Calls(roots, append(append([]*ssa.Function{}, runFns...), markers...)), global)

	// Discovery: the launch commands spawn#1743 names must be found to
	// launch, or the walk has broken (or a command was renamed).
	for _, want := range []string{"spawn launch", "spawn resume", "spawn sweep resume", "spawn array retry", "spawn pool create",
		"spawn pipeline launch", "spawn schedule create", "spawn schedule resume", "spawn app launch", "spawn burst",
		"spawn task run", "spawn service", "spawn image import", "spawn egress-proxy upgrade"} {
		if !launching[want] {
			t.Errorf("%q is not found to launch: the walk or the action mapping has broken, or the command was renamed", want)
		}
	}
	var paths []string
	for p := range launching {
		paths = append(paths, p)
	}
	sort.Strings(paths)
	t.Logf("%d global markers (of %d); %d commands launch or create IAM: %s", len(markers)-len(creatingExempt), all, len(paths), strings.Join(paths, ", "))
}

// checkGlobalMarked fails on every launch, handoff or IAM create inv still
// reaches, by checkMarked's closure rule.
func checkGlobalMarked(t *testing.T, prog *Program, what string, inv Inventory, global map[string]bool) {
	t.Helper()
	var bad []string
	for a, sites := range inv.Actions {
		if !global[a] {
			continue
		}
		for _, s := range sites {
			if f := prog.byStr[s.Func]; f != nil {
				top := f
				for top.Parent() != nil {
					top = top.Parent()
				}
				if top != f && inv.PathTo(top.String()) == nil {
					continue
				}
			}
			bad = append(bad, a+" at "+s.Pos+" via "+strings.Join(inv.PathTo(s.Func), " -> "))
			break
		}
	}
	for _, h := range handoffs(prog, inv) {
		bad = append(bad, h.action+" (a handoff to an orchestrator that launches) at "+h.pos+" via "+h.path)
	}
	sort.Strings(bad)
	for _, b := range bad {
		t.Errorf("%s launches or creates IAM without marking the global scope of the lifecycle lease first (mark "+
			"lifecyclemark.ScopeGlobal, or lifecyclemark.LaunchScopes for a launch, before it): %s", what, b)
	}
}

// marksGlobal reports whether f has a static call of lifecyclemark.Mark whose
// scopes may include lifecyclemark.ScopeGlobal.
func marksGlobal(f *ssa.Function) bool {
	for _, b := range f.Blocks {
		for _, ins := range b.Instrs {
			c, ok := ins.(ssa.CallInstruction)
			if !ok {
				continue
			}
			callee := c.Common().StaticCallee()
			if callee == nil || callee.String() != markFunc {
				continue
			}
			args := c.Common().Args
			if len(args) == 3 && mayHoldGlobal(args[2], 0, map[ssa.Value]bool{}) {
				return true
			}
		}
	}
	return false
}

// mayHoldGlobal reports whether the []string (or string) v may hold the
// constant lifecyclemark.ScopeGlobal: a constant, the elements stored into
// the array a variadic call or a slice literal builds, either operand of an
// append, any edge of a phi, or a result of a function it calls statically.
// It follows nothing else (a parameter, a field, a map): a scope set that
// arrives that way is not known to hold the global scope, and the gate then
// asks for a mark it can see.
func mayHoldGlobal(v ssa.Value, depth int, seen map[ssa.Value]bool) bool {
	if v == nil || depth > 12 || seen[v] {
		return false
	}
	seen[v] = true
	switch x := v.(type) {
	case *ssa.Const:
		return x.Value != nil && x.Value.Kind() == constant.String && constant.StringVal(x.Value) == lifecyclemark.ScopeGlobal
	case *ssa.Slice:
		return mayHoldGlobal(x.X, depth+1, seen)
	case *ssa.Alloc:
		for _, r := range *x.Referrers() {
			ia, ok := r.(*ssa.IndexAddr)
			if !ok {
				continue
			}
			for _, rr := range *ia.Referrers() {
				if st, ok := rr.(*ssa.Store); ok && st.Addr == ia && mayHoldGlobal(st.Val, depth+1, seen) {
					return true
				}
			}
		}
	case *ssa.Phi:
		for _, e := range x.Edges {
			if mayHoldGlobal(e, depth+1, seen) {
				return true
			}
		}
	case *ssa.ChangeType:
		return mayHoldGlobal(x.X, depth+1, seen)
	case *ssa.Convert:
		return mayHoldGlobal(x.X, depth+1, seen)
	case *ssa.UnOp:
		if x.Op == token.MUL {
			return mayHoldGlobal(x.X, depth+1, seen)
		}
	case *ssa.Extract:
		// One result of a call returning several (a config and the scopes).
		call, ok := x.Tuple.(*ssa.Call)
		if !ok {
			return false
		}
		return calleeReturns(call, x.Index, depth, seen)
	case *ssa.Call:
		if b, ok := x.Call.Value.(*ssa.Builtin); ok {
			if b.Name() != "append" {
				return false
			}
			for _, a := range x.Call.Args {
				if mayHoldGlobal(a, depth+1, seen) {
					return true
				}
			}
			return false
		}
		return calleeReturns(x, 0, depth, seen)
	}
	return false
}

// calleeReturns reports whether result i of call's static callee may hold
// the global scope, on any of its returns.
func calleeReturns(call *ssa.Call, i, depth int, seen map[ssa.Value]bool) bool {
	callee := call.Call.StaticCallee()
	if callee == nil {
		return false
	}
	for _, b := range callee.Blocks {
		for _, ins := range b.Instrs {
			if ret, ok := ins.(*ssa.Return); ok && len(ret.Results) > i && mayHoldGlobal(ret.Results[i], depth+1, seen) {
				return true
			}
		}
	}
	return false
}
