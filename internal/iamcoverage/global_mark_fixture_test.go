package iamcoverage

import (
	"strings"
	"testing"

	"golang.org/x/tools/go/ssa"
)

// globalMarkFixture is testdata/globalmark: launches whose answer is known.
const (
	globalMarkFixture = "github.com/spore-host/spawn/internal/iamcoverage/testdata/globalmark"
	globalMarkEmbed   = globalMarkFixture + "/embed"
)

// TestGlobalMarkGateCatchesItsFixture proves TestEveryLaunchMarksTheGlobalLease's
// rules against testdata/globalmark, one function per case (spawn#1754). The
// gate reported none of the three kinds of unmarked launch below before them:
//
//   - A mark whose profile is not resolved yet: LaunchScopes(region, "") is
//     the region alone, so the spored-instance-profile launch after it runs
//     with no global mark. Any call of LaunchScopes counted as global.
//   - A mark after the launch, directly or in a helper called before it, or
//     on one branch only. A function that called Mark was a cut, whatever
//     order it did things in.
//   - An exported function of a library package that no command calls. The
//     walk started only from main and the commands.
//
// Beside each are launches the gate must not report: a mark of the profile
// the launch runs, through a wrapper too; a helper called after the mark;
// and a closure made after the mark that runs through a helper an unmarked
// path also reaches (closureCovered).
func TestGlobalMarkGateCatchesItsFixture(t *testing.T) {
	prog, err := Load(LoadConfig{Dir: repoRoot, GOOS: "linux", GOARCH: "amd64",
		Patterns: []string{"./internal/iamcoverage/testdata/globalmark"}, Root: repoRoot, Libraries: []string{globalMarkEmbed}})
	if err != nil {
		t.Fatal(err)
	}
	global := globalActionSet(t)
	marks, all := globalMarks(prog)
	fence := afterMark(marks)
	fn := func(name string) *ssa.Function {
		t.Helper()
		f, err := prog.Func(name)
		if err != nil {
			t.Fatal(err)
		}
		return f
	}

	// A mark whose profile cannot be spawn's is no global mark; one whose
	// profile is, directly or through the wrapper, is.
	for name, want := range map[string]bool{
		"markedLaunch": true, "markedGlobal": true, "markedThroughWrapper": true,
		"unresolvedProfile": false, "unresolvedThroughWrapper": false,
	} {
		f := fn(globalMarkFixture + "." + name)
		if !callsStatically(f, markFunc) {
			t.Fatalf("%s does not call Mark: the fixture has changed", name)
		}
		if got := len(marks[f]) > 0; got != want {
			t.Errorf("%s: found to mark the global scope = %t, want %t", name, got, want)
		}
	}
	if all == len(marks) {
		t.Errorf("all %d markers are global: the LaunchScopes rule is not applied", all)
	}

	// What the walk from main reaches unmarked.
	got := map[string]string{}
	for _, s := range globalUnmarked(prog, prog.CallsFenced(prog.Mains(), nil, fence), global, fence) {
		got[strings.TrimPrefix(s.fn, globalMarkFixture+".")] = s.path
	}
	want := []string{"markAfterLaunch", "markOnOneBranch", "unmarkedHelper", "unresolvedProfile", "unresolvedThroughWrapper"}
	if keys := sortedKeys(got); strings.Join(keys, ",") != strings.Join(want, ",") {
		t.Errorf("the walk from main finds launches unmarked in %v, want %v", keys, want)
	}
	if p := got["unmarkedHelper"]; !strings.Contains(p, globalMarkFixture+".markAfterHelper -> ") {
		t.Errorf("unmarkedHelper is reached by %q, want through markAfterHelper", p)
	}

	// A whole-function cut, the rule before spawn#1754, sees none of the
	// order cases: each is in, or called first by, a function that marks.
	var cuts []*ssa.Function
	for f := range marks {
		cuts = append(cuts, f)
	}
	for _, s := range globalUnmarked(prog, prog.Calls(prog.Mains(), cuts), global, nil) {
		switch strings.TrimPrefix(s.fn, globalMarkFixture+".") {
		case "markAfterLaunch", "markOnOneBranch", "unmarkedHelper":
			t.Errorf("a whole-function cut finds %s unmarked: the fixture no longer shows the order gap", s.fn)
		}
	}

	// The library entry points: the walk from main does not reach them, and
	// each walked as a root is judged as a command is.
	libs := map[string]bool{}
	for _, f := range prog.Libraries() {
		libs[f.String()] = true
	}
	launch, run, marked := globalMarkEmbed+".Launch", "(*"+globalMarkEmbed+".Launcher).Run", globalMarkEmbed+".MarkedLaunch"
	for _, name := range []string{launch, run, marked} {
		if !libs[name] {
			t.Fatalf("%s is not found as a library entry point (found %v)", name, sortedKeys(libs))
		}
		if prog.Calls(prog.Mains(), nil).PathTo(name) != nil {
			t.Fatalf("main reaches %s: the fixture no longer shows the library gap", name)
		}
	}
	for name, want := range map[string]bool{launch: true, run: true, marked: false} {
		unmarked := globalUnmarked(prog, prog.CallsFenced([]*ssa.Function{fn(name)}, nil, fence), global, fence)
		if got := len(unmarked) > 0; got != want {
			t.Errorf("library entry point %s: found to launch unmarked = %t (%v), want %t", name, got, unmarked, want)
		}
	}
}
