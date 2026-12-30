package iamcoverage

import (
	"bufio"
	"go/constant"
	"go/token"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"testing"

	"github.com/spore-host/libs/footprint"
	"golang.org/x/tools/go/ssa"

	fs "github.com/spore-host/spawn/pkg/footprintspawn"
	"github.com/spore-host/spawn/pkg/lifecyclemark"
	"github.com/spore-host/spawn/pkg/sweep"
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

// launchScopesFunc is the scope set a launch marks (spawn#1743): its region,
// and the global scope only when its profile is spawn's.
const launchScopesFunc = "github.com/spore-host/spawn/pkg/lifecyclemark.LaunchScopes"

// publicSurface is the committed snapshot of the packages other repositories
// import (api_surface_test.go keeps it current).
const publicSurface = "api/public-surface.txt"

// publicPackageHeader is a package's heading in publicSurface, and
// publicFuncLine one of its non-generic functions or concrete methods.
var (
	publicPackageHeader = regexp.MustCompile(`^## (pkg/\S+) \(imported by`)
	publicFuncLine      = regexp.MustCompile(`^func (?:\((\*?[A-Za-z0-9_]+)\) )?([A-Za-z0-9_]+)\(`)
)

// modulePath is this repository's module.
const modulePath = "github.com/spore-host/spawn"

// libraryExempt are library entry points (exported from a package another
// repository imports) that create IAM but cannot mark: they take an IAM
// client, not an aws.Config, and the command that calls them marks the
// global scope first (`spawn setup-account`, `spawn sweep setup`), which
// the command walk holds it to. Each names every IAM resource it creates,
// and none of them is one a teardown may delete: the gate checks that
// footprintspawn.Patterns matches none, so a resource that joins the
// teardown's footprint takes its creator off this list, and that creator
// must then mark. What each creates is declared from the code's own
// constants: the gate checks the names given, not that the function creates
// nothing else. It also fails on an entry that is no longer found unmarked
// (it marks now, or was renamed): delete it.
var libraryExempt = map[string][]iamResource{
	"github.com/spore-host/spawn/pkg/aws.EnsureSpawnInstanceBoundary": {
		{fs.TypeManagedPolicy, footprint.BoundaryPolicyName},
	},
	"github.com/spore-host/spawn/pkg/aws.EnsureSpawnUserLifecyclePolicy": {
		{fs.TypeManagedPolicy, fs.UserLifecyclePolicyName},
	},
	"github.com/spore-host/spawn/pkg/aws.EnsureSweepCrossAccountRole": {
		{fs.TypeRole, sweep.CrossAccountRoleName},
		{fs.TypeManagedPolicy, footprint.BoundaryPolicyName}, // the boundary that caps the role
	},
}

// iamResource is one IAM resource, by footprint type and name.
type iamResource struct{ typ, name string }

// TestEveryLaunchMarksTheGlobalLease: every path from a spawn command, or
// from an exported function of a package another repository imports, to a
// launch (ec2:RunInstances, or a handoff to an orchestrator Lambda that
// launches: handoffActions) or to an IAM create passes, first, through a
// mark of lifecyclemark.ScopeGlobal (spawn#1743).
//
// TestEveryCreatorMarksTheLease accepts any mark, and a launch marked only
// its region: Client.Launch did, so a launch that reused spawn's IAM (a
// nested spore's child, --instance-profile naming a spawn profile) left the
// global scope unfenced. That was why the idle teardown held the global scope
// while any covered region was unmarked, a hold that never lifted in a real
// account. The hold is gone; this is what replaces it.
//
// A global mark is discovered, not listed: a static call of Mark whose
// scopes argument may hold the constant ScopeGlobal (mayHoldGlobal: a
// literal, an append, a phi, or what a function it calls returns). A
// lifecyclemark.LaunchScopes holds it only when its profile may be spawn's
// (mayNameSpawnProfile): LaunchScopes(region, "") cannot, so a launch behind
// it is not covered, whatever profile it then runs (spawn#1754). That
// LaunchScopes includes the global scope for every profile spawn's teardown
// may delete is pkg/lifecyclemark's TestLaunchScopes.
//
// A mark covers only what runs after it (afterMark): the instructions of its
// function that the Mark call dominates. A launch in the same function before
// the mark, in a call made before it, or past a branch that skips it, is
// reached as unmarked (spawn#1754). The walk follows
// TestEveryCreatorMarksTheLease's rules (closures, the persistent pre- and
// post-runs, the DryRun exemption), and starts as well from every exported
// function and method of the packages in api/public-surface.txt: lagotto and
// spore-host-mcp launch through pkg/launcher and pkg/aws with no spawn
// command in between (spawn#1754). TestGlobalMarkGateCatchesItsFixture
// proves each of those three rules against code whose answer is known.
func TestEveryLaunchMarksTheGlobalLease(t *testing.T) {
	libs, libFuncs := publicPackages(t)
	prog, err := Load(LoadConfig{Dir: repoRoot, GOOS: "linux", GOARCH: "amd64", Patterns: []string{"."}, Root: repoRoot, Libraries: libs})
	if err != nil {
		t.Fatal(err)
	}
	global := globalActionSet(t)

	marks, all := globalMarks(prog)
	// The markers the issue names must be found as global markers, or the
	// value analysis has broken (and every launch would fail here, or, with
	// a broader rule, none would).
	found := map[string]bool{}
	for m := range marks {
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
	if len(marks) == 0 || len(marks) == all {
		t.Fatalf("%d of %d markers mark the global scope: the value analysis has broken (some mark only a region)", len(marks), all)
	}
	fence := afterMark(marks)
	exempt := exemptFuncs(t, prog)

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
		checkGlobalMarked(t, prog, c.path, prog.CallsFenced(roots, exempt, fence), global, fence)
	}
	roots := prog.Mains()
	for _, fn := range rootPre {
		f, err := ssaFor(prog, fn)
		if err != nil {
			t.Fatal(err)
		}
		roots = append(roots, f)
	}
	checkGlobalMarked(t, prog, "(every command)", prog.CallsFenced(roots, append(append([]*ssa.Function{}, runFns...), exempt...), fence), global, fence)

	// The library entry points: each exported function of a package another
	// repository imports, walked as its own root. A libraryExempt entry is
	// checked to create nothing a teardown may delete, then cut.
	libExempt := checkLibraryExempt(t, prog, global, fence, exempt)
	launchingLibs := 0
	for _, f := range prog.Libraries() {
		if inv := prog.Calls([]*ssa.Function{f}, nil); anyCreating(inv, global) || len(handoffs(prog, inv)) > 0 {
			launchingLibs++
		}
		if libraryExempt[f.String()] != nil {
			continue
		}
		checkGlobalMarked(t, prog, f.String()+" (exported from a package other repositories import)",
			prog.CallsFenced([]*ssa.Function{f}, append(append([]*ssa.Function{}, exempt...), libExempt...), fence), global, fence)
	}
	// Every function the snapshot lists must be an entry point, or the
	// discovery has broken and the walk above covered less than it says.
	for _, want := range append(libFuncs, "github.com/spore-host/spawn/pkg/launcher.Provision") {
		f, err := prog.Func(want)
		if err != nil || !containsFunc(prog.Libraries(), f) {
			t.Errorf("%s, in %s, is not found as a library entry point: the discovery has broken (%v)", want, publicSurface, err)
		}
	}

	// Discovery: the launch commands spawn#1743 names must be found to
	// launch, or the walk has broken (or a command was renamed).
	for _, want := range []string{"spawn launch", "spawn resume", "spawn sweep resume", "spawn array retry", "spawn pool create",
		"spawn pipeline launch", "spawn schedule create", "spawn schedule resume", "spawn app launch", "spawn burst",
		"spawn task run", "spawn service", "spawn image import", "spawn egress-proxy upgrade"} {
		if !launching[want] {
			t.Errorf("%q is not found to launch: the walk or the action mapping has broken, or the command was renamed", want)
		}
	}
	if launchingLibs == 0 {
		t.Errorf("no library entry point launches or creates IAM: the walk has broken")
	}
	var paths []string
	for p := range launching {
		paths = append(paths, p)
	}
	sort.Strings(paths)
	t.Logf("%d global markers (of %d); %d commands and %d of %d library entry points launch or create IAM: %s",
		len(marks), all, len(paths), launchingLibs, len(prog.Libraries()), strings.Join(paths, ", "))
}

// checkLibraryExempt checks each libraryExempt entry: a library entry point,
// still found unmarked, naming only IAM no teardown may delete. It returns
// the entries' functions.
func checkLibraryExempt(t *testing.T, prog *Program, global map[string]bool, fence Fence, cuts []*ssa.Function) []*ssa.Function {
	t.Helper()
	var out []*ssa.Function
	for name, made := range libraryExempt {
		f, err := prog.Func(name)
		if err != nil || !containsFunc(prog.Libraries(), f) {
			t.Errorf("libraryExempt entry %s is not a library entry point (renamed, or no longer exported): delete it (%v)", name, err)
			continue
		}
		out = append(out, f)
		if len(globalUnmarked(prog, prog.CallsFenced([]*ssa.Function{f}, cuts, fence), global, fence)) == 0 {
			t.Errorf("libraryExempt entry %s is no longer found to create IAM unmarked: delete it", name)
		}
		if len(made) == 0 {
			t.Errorf("libraryExempt entry %s names nothing it creates", name)
		}
		for _, r := range made {
			if r.name == "" {
				t.Errorf("libraryExempt entry %s names a %s with no name", name, r.typ)
			}
			for _, p := range fs.Patterns {
				if p.Type == r.typ && p.Pattern.MatchString(r.name) {
					t.Errorf("libraryExempt entry %s creates %s %s, which spawn's teardown may delete "+
						"(footprintspawn.Patterns): it must mark the global scope, not be exempt", name, r.typ, r.name)
				}
			}
		}
	}
	return out
}

// globalActionSet is globalScopeActions as a set.
func globalActionSet(t *testing.T) map[string]bool {
	t.Helper()
	global := map[string]bool{}
	for _, a := range globalScopeActions {
		global[a] = true
	}
	if !global["ec2:RunInstances"] || !global["iam:CreateRole"] {
		t.Fatalf("globalScopeActions %v lacks the launch or the role create: createActions has changed", globalScopeActions)
	}
	return global
}

// publicPackages are the import paths of the packages api/public-surface.txt
// names, what other repositories compile against, and the SSA names of the
// functions and concrete methods it lists for them (its "func" lines;
// generic ones, which are no entry point until instantiated, are left out).
func publicPackages(t *testing.T) (pkgs, funcs []string) {
	t.Helper()
	f, err := os.Open(filepath.Join(repoRoot, publicSurface))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	pkg := ""
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := sc.Text()
		if m := publicPackageHeader.FindStringSubmatch(line); m != nil {
			pkg = modulePath + "/" + m[1]
			pkgs = append(pkgs, pkg)
			continue
		}
		if m := publicFuncLine.FindStringSubmatch(line); m != nil && pkg != "" {
			switch recv, name := m[1], m[2]; {
			case recv == "":
				funcs = append(funcs, pkg+"."+name)
			case strings.HasPrefix(recv, "*"):
				funcs = append(funcs, "(*"+pkg+"."+recv[1:]+")."+name)
			default:
				funcs = append(funcs, "("+pkg+"."+recv+")."+name)
			}
		}
	}
	if err := sc.Err(); err != nil {
		t.Fatal(err)
	}
	if len(pkgs) == 0 || len(funcs) == 0 {
		t.Fatalf("%s names %d packages and %d functions: its format has changed, or the discovery has broken", publicSurface, len(pkgs), len(funcs))
	}
	return pkgs, funcs
}

// exemptFuncs are creatingExempt's functions, which are cuts: they create
// nothing.
func exemptFuncs(t *testing.T, prog *Program) []*ssa.Function {
	t.Helper()
	var out []*ssa.Function
	for name := range creatingExempt {
		f, err := prog.Func(name)
		if err != nil {
			t.Fatalf("creatingExempt: %v", err)
		}
		out = append(out, f)
	}
	return out
}

func containsFunc(fns []*ssa.Function, f *ssa.Function) bool {
	for _, g := range fns {
		if g == f {
			return true
		}
	}
	return false
}

// unmarkedSite is one launch, IAM create or handoff a fenced walk reaches.
type unmarkedSite struct {
	action, fn, pos, path string
}

// globalUnmarked is every launch, IAM create (an action in global) or handoff
// that inv still reaches, by closureCovered's rule for a site in a closure.
func globalUnmarked(prog *Program, inv Inventory, global map[string]bool, fence Fence) []unmarkedSite {
	var out []unmarkedSite
	for a, sites := range inv.Actions {
		if !global[a] {
			continue
		}
		for _, s := range sites {
			if f := prog.byStr[s.Func]; f != nil && closureCovered(inv, f, fence) {
				continue
			}
			out = append(out, unmarkedSite{action: a, fn: s.Func, pos: s.Pos, path: strings.Join(inv.PathTo(s.Func), " -> ")})
		}
	}
	for _, h := range handoffs(prog, inv) {
		if f := prog.byStr[h.fn]; f != nil && closureCovered(inv, f, fence) {
			continue
		}
		out = append(out, unmarkedSite{action: h.action + " (a handoff to an orchestrator that launches)", fn: h.fn, pos: h.pos, path: h.path})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].action+out[i].pos < out[j].action+out[j].pos })
	return out
}

// checkGlobalMarked fails on the first site of each action globalUnmarked
// finds.
func checkGlobalMarked(t *testing.T, prog *Program, what string, inv Inventory, global map[string]bool, fence Fence) {
	t.Helper()
	seen := map[string]bool{}
	for _, s := range globalUnmarked(prog, inv, global, fence) {
		if seen[s.action] {
			continue
		}
		seen[s.action] = true
		t.Errorf("%s launches or creates IAM without marking the global scope of the lifecycle lease first (mark "+
			"lifecyclemark.ScopeGlobal, or lifecyclemark.LaunchScopes with the profile the launch runs, before it, in "+
			"the same function or one that calls it): %s at %s via %s", what, s.action, s.pos, s.path)
	}
}

// closureCovered reports whether a site in f counts as covered for inv
// although inv reaches f: f is a closure, and some function enclosing it
// names it only after one of its marks (fence), or the outermost enclosing
// function is not reached at all. The call graph cannot tell apart the
// closures handed to a shared helper (retryIAMWrite takes a dozen), so a
// helper reached from an unmarked path appears to call every closure any
// caller ever passed it. A closure runs only once its enclosing function has
// made it, so it is covered exactly when that making is.
func closureCovered(inv Inventory, f *ssa.Function, fence Fence) bool {
	if f.Parent() == nil {
		return false
	}
	for g := f; g.Parent() != nil; g = g.Parent() {
		if fence != nil && namedOnlyCovered(g.Parent(), g, fence) {
			return true
		}
	}
	top := f
	for top.Parent() != nil {
		top = top.Parent()
	}
	return inv.PathTo(top.String()) == nil
}

// namedOnlyCovered reports whether p names the closure g (makes it, calls it
// or passes it), and only at instructions fence covers.
func namedOnlyCovered(p, g *ssa.Function, fence Fence) bool {
	named := false
	for _, b := range p.Blocks {
		for _, ins := range b.Instrs {
			for _, op := range ins.Operands(nil) {
				if op == nil || *op != ssa.Value(g) {
					continue
				}
				if !fence(p, ins) {
					return false
				}
				named = true
			}
		}
	}
	return named
}

// globalMarks discovers the global marks: for each function with a static
// call of lifecyclemark.Mark, the calls whose scopes may hold the global
// scope. all is how many functions call Mark at all.
func globalMarks(prog *Program) (marks map[*ssa.Function][]ssa.Instruction, all int) {
	marks = map[*ssa.Function][]ssa.Instruction{}
	for f := range prog.cg.Nodes {
		if f == nil || !callsStatically(f, markFunc) {
			continue
		}
		all++
		if ms := marksGlobal(f); len(ms) > 0 {
			marks[f] = ms
		}
	}
	return marks, all
}

// afterMark is the Fence of marks: an instruction of a function that one of
// its global marks dominates, so it runs only once that mark has returned
// (and every Mark's error is checked: TestEveryMarkFailsItsCreate). An
// instruction before the mark, or on a path that skips it, is not covered.
func afterMark(marks map[*ssa.Function][]ssa.Instruction) Fence {
	return func(f *ssa.Function, ins ssa.Instruction) bool {
		for _, m := range marks[f] {
			if dominates(m, ins) {
				return true
			}
		}
		return false
	}
}

// dominates reports whether a runs before b on every path to b in their
// function: an earlier instruction of the same block, or one in a block that
// dominates b's.
func dominates(a, b ssa.Instruction) bool {
	if a == b || a.Block() == nil || b.Block() == nil {
		return false
	}
	if a.Block() != b.Block() {
		return a.Block().Dominates(b.Block())
	}
	for _, ins := range a.Block().Instrs {
		switch ins {
		case a:
			return true
		case b:
			return false
		}
	}
	return false
}

// marksGlobal is every static call of lifecyclemark.Mark in f whose scopes
// may include lifecyclemark.ScopeGlobal.
func marksGlobal(f *ssa.Function) []ssa.Instruction {
	var out []ssa.Instruction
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
			if len(args) == 3 && mayHoldGlobal(args[2], nil, 0, map[valueIn]bool{}) {
				out = append(out, ins)
			}
		}
	}
	return out
}

// frame is the call a value analysis entered a function through, so that a
// parameter of the function is the argument the call passed (in the caller's
// frame, parent).
type frame struct {
	call   *ssa.Call
	parent *frame
}

// valueIn is a value in a frame: what the analyses below have seen.
type valueIn struct {
	v ssa.Value
	f *frame
}

// argOf is the argument env's call passes for the parameter p, and the frame
// that argument is in, or nil when env did not enter p's function.
func argOf(p *ssa.Parameter, env *frame) (ssa.Value, *frame) {
	if env == nil {
		return nil, nil
	}
	callee := env.call.Call.StaticCallee()
	if callee == nil || p.Parent() != callee {
		return nil, nil
	}
	for i, q := range callee.Params {
		if q == p && i < len(env.call.Call.Args) {
			return env.call.Call.Args[i], env.parent
		}
	}
	return nil, nil
}

// mayHoldGlobal reports whether the []string (or string) v may hold the
// constant lifecyclemark.ScopeGlobal: a constant, the elements stored into
// the array a variadic call or a slice literal builds, either operand of an
// append, any edge of a phi, a result of a function it calls statically, or
// a parameter of such a function, as the call passed it. A
// lifecyclemark.LaunchScopes holds it when its profile may be spawn's
// (mayNameSpawnProfile). It follows nothing else (a parameter it did not
// enter through, a field, a map): a scope set that arrives that way is not
// known to hold the global scope, and the gate then asks for a mark it can
// see.
func mayHoldGlobal(v ssa.Value, env *frame, depth int, seen map[valueIn]bool) bool {
	if v == nil || depth > 12 || seen[valueIn{v, env}] {
		return false
	}
	seen[valueIn{v, env}] = true
	switch x := v.(type) {
	case *ssa.Const:
		return x.Value != nil && x.Value.Kind() == constant.String && constant.StringVal(x.Value) == lifecyclemark.ScopeGlobal
	case *ssa.Parameter:
		arg, outer := argOf(x, env)
		return arg != nil && mayHoldGlobal(arg, outer, depth+1, seen)
	case *ssa.Slice:
		return mayHoldGlobal(x.X, env, depth+1, seen)
	case *ssa.Alloc:
		for _, r := range *x.Referrers() {
			ia, ok := r.(*ssa.IndexAddr)
			if !ok {
				continue
			}
			for _, rr := range *ia.Referrers() {
				if st, ok := rr.(*ssa.Store); ok && st.Addr == ia && mayHoldGlobal(st.Val, env, depth+1, seen) {
					return true
				}
			}
		}
	case *ssa.Phi:
		for _, e := range x.Edges {
			if mayHoldGlobal(e, env, depth+1, seen) {
				return true
			}
		}
	case *ssa.ChangeType:
		return mayHoldGlobal(x.X, env, depth+1, seen)
	case *ssa.Convert:
		return mayHoldGlobal(x.X, env, depth+1, seen)
	case *ssa.UnOp:
		if x.Op == token.MUL {
			return mayHoldGlobal(x.X, env, depth+1, seen)
		}
	case *ssa.Extract:
		// One result of a call returning several (a config and the scopes).
		call, ok := x.Tuple.(*ssa.Call)
		if !ok {
			return false
		}
		return calleeReturns(call, x.Index, env, depth, seen, mayHoldGlobal)
	case *ssa.Call:
		if b, ok := x.Call.Value.(*ssa.Builtin); ok {
			if b.Name() != "append" {
				return false
			}
			for _, a := range x.Call.Args {
				if mayHoldGlobal(a, env, depth+1, seen) {
					return true
				}
			}
			return false
		}
		if callee := x.Call.StaticCallee(); callee != nil && callee.String() == launchScopesFunc {
			return len(x.Call.Args) == 2 && mayNameSpawnProfile(x.Call.Args[1], env, depth+1, map[valueIn]bool{})
		}
		return calleeReturns(x, 0, env, depth, seen, mayHoldGlobal)
	}
	return false
}

// mayNameSpawnProfile reports whether the string v, a launch's instance
// profile, may name one of spawn's (lifecyclemark.UsesSpawnIAM): a constant
// that does, any edge of a phi, the argument a call passed for a parameter,
// or a result of a function it calls. A constant that does not (the empty
// profile of a launch whose profile is not resolved yet) is not spawn's.
// Anything else (a field, a parameter it did not enter through) may be, so
// a LaunchScopes of it is trusted to name the launch's profile: that a
// launch marks with its own profile is pkg/aws's
// TestALaunchThatReusesSpawnIAMMarksTheGlobalScope.
func mayNameSpawnProfile(v ssa.Value, env *frame, depth int, seen map[valueIn]bool) bool {
	if v == nil || depth > 12 {
		return true
	}
	if seen[valueIn{v, env}] {
		return false
	}
	seen[valueIn{v, env}] = true
	switch x := v.(type) {
	case *ssa.Const:
		if x.Value == nil {
			return false // the zero value, ""
		}
		return x.Value.Kind() == constant.String && lifecyclemark.UsesSpawnIAM(constant.StringVal(x.Value))
	case *ssa.Parameter:
		if arg, outer := argOf(x, env); arg != nil {
			return mayNameSpawnProfile(arg, outer, depth+1, seen)
		}
	case *ssa.Phi:
		for _, e := range x.Edges {
			if mayNameSpawnProfile(e, env, depth+1, seen) {
				return true
			}
		}
		return false
	case *ssa.ChangeType:
		return mayNameSpawnProfile(x.X, env, depth+1, seen)
	case *ssa.Convert:
		return mayNameSpawnProfile(x.X, env, depth+1, seen)
	case *ssa.Call:
		if callee := x.Call.StaticCallee(); callee != nil && len(callee.Blocks) > 0 {
			return calleeReturns(x, 0, env, depth, seen, mayNameSpawnProfile)
		}
	}
	return true
}

// calleeReturns reports whether result i of call's static callee may be what
// may asks, on any of its returns. The callee's parameters are call's
// arguments.
func calleeReturns(call *ssa.Call, i int, env *frame, depth int, seen map[valueIn]bool,
	may func(ssa.Value, *frame, int, map[valueIn]bool) bool) bool {
	callee := call.Call.StaticCallee()
	if callee == nil {
		return false
	}
	inner := &frame{call: call, parent: env}
	for _, b := range callee.Blocks {
		for _, ins := range b.Instrs {
			if ret, ok := ins.(*ssa.Return); ok && len(ret.Results) > i && may(ret.Results[i], inner, depth+1, seen) {
				return true
			}
		}
	}
	return false
}
