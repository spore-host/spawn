package main

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// The live-version check (#1754). The fixture's checklist is v0.150.0..v0.151.0
// and both functions start stamped 0.150.0.

func (f *fixture) historyCalls() int {
	n := 0
	for _, c := range f.gitCalls {
		if c[0] == "merge-base" || c[0] == "diff" {
			n++
		}
	}
	return n
}

// A function last deployed from --from is a code-only update, as the checklist
// says, and needs no history lookup.
func TestLiveVersionAtFromDeploys(t *testing.T) {
	for _, stamp := range []string{"0.150.0", "v0.150.0"} {
		f := newFixture(t)
		f.aws.fns["fn-a"].tags[versionTag] = stamp
		rec, err := f.run(false, nil)
		if err != nil {
			t.Fatalf("%s: %v", stamp, err)
		}
		for _, fn := range []string{"fn-a", "fn-b"} {
			if r := outcome(t, rec, fn); r.Outcome != outcomeDeployed {
				t.Errorf("%s: %s: %+v", stamp, fn, r)
			}
		}
		if n := f.historyCalls(); n != 0 {
			t.Errorf("%s: %d history lookups for a function at --from: %v", stamp, n, f.gitCalls)
		}
	}
}

// spawn:version moves only when a function is deployed, so a component a
// release did not change still carries an older release. That is not a skipped
// deploy when its deploy mechanism is the same now as then.
func TestLiveVersionOlderWithUnchangedMechanismDeploys(t *testing.T) {
	f := newFixture(t)
	f.aws.fns["fn-b"].tags[versionTag] = "0.148.0"
	// Code changed since then, which a code update ships; the mechanism did not.
	f.differs["v0.148.0"] = []string{"lambda/b/main.go"}
	rec, err := f.run(false, nil)
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	r := outcome(t, rec, "fn-b")
	if r.Outcome != outcomeDeployed || f.aws.fns["fn-b"].tags[versionTag] != "0.151.0" {
		t.Errorf("fn-b: %+v, tag %q", r, f.aws.fns["fn-b"].tags[versionTag])
	}
	if notes := strings.Join(r.Notes, " "); !strings.Contains(notes, "spawn:version is 0.148.0, not 0.150.0 (--from)") || !strings.Contains(notes, "no manual deploy was skipped") {
		t.Errorf("fn-b notes: %q", notes)
	}
	// The comparison is the component's mechanism files, against this tag.
	var diff []string
	for _, c := range f.gitCalls {
		if c[0] == "diff" {
			diff = c
		}
	}
	if want := "diff --name-only v0.148.0 v0.151.0 -- lambda/b/Makefile lambda/b/template.yaml"; strings.Join(diff, " ") != want {
		t.Errorf("git %q, want %q", strings.Join(diff, " "), want)
	}
}

// Gate: the release before --from changed the component's template, its manual
// deploy never ran, and --from..--tag is code-only. The code must not ship onto
// the older configuration, and the record must say what was skipped and how to
// deploy it.
func TestSkippedManualDeployIsRefused(t *testing.T) {
	f := newFixture(t)
	f.aws.fns["fn-b"].tags[versionTag] = "0.149.0"
	f.differs["v0.149.0"] = []string{"lambda/b/main.go", "lambda/b/template.yaml"}
	rec, err := f.run(false, nil)
	if err == nil {
		t.Fatal("deployed onto a function whose manual deploy was skipped")
	}
	if m := f.aws.mutating(); len(m) != 0 {
		t.Errorf("made mutating calls: %+v", m)
	}
	r := outcome(t, rec, "fn-b")
	if r.Outcome != outcomeRefused {
		t.Errorf("fn-b outcome %q", r.Outcome)
	}
	for _, want := range []string{
		"spawn:version is 0.149.0, not 0.150.0 (--from)",
		"lambda/b's deploy mechanism changed between v0.149.0 and v0.150.0 (lambda/b/template.yaml)",
		"manual deploy of lambda/b in that range appears to have been skipped",
	} {
		if !strings.Contains(r.Error, want) {
			t.Errorf("error has no %q: %s", want, r.Error)
		}
	}
	if strings.Contains(r.Error, "main.go") {
		t.Errorf("error names a code file as a mechanism change: %s", r.Error)
	}
	if notes := strings.Join(r.Notes, " "); !strings.Contains(notes, "deploy lambda/b by hand with `make -C lambda/b deploy` from a clean checkout of v0.151.0") {
		t.Errorf("fn-b notes: %q", notes)
	}
	// Refused in the pre-flight, so fn-a, which passed it, was not deployed
	// either.
	if r := outcome(t, rec, "fn-a"); r.Outcome != outcomePrepared || f.aws.count("update-function-code", "fn-a") != 0 {
		t.Errorf("fn-a: %+v", r)
	}
	var b strings.Builder
	rec.writeMarkdown(&b)
	for _, want := range []string{"**Stopped:**", "| `fn-b` | refused |", "`make -C lambda/b deploy`"} {
		if !strings.Contains(b.String(), want) {
			t.Errorf("record has no %q:\n%s", want, b.String())
		}
	}
}

// Gate: no spawn:version means which configuration is live is unknown, so the
// check fails closed. Every operated mechanism stamps it, and a code-only
// deploy only reaches a function that exists at --from, so there is no
// first-deploy case to let through.
func TestMissingVersionTagIsRefused(t *testing.T) {
	for name, set := range map[string]func(map[string]string){
		"absent": func(m map[string]string) { delete(m, versionTag) },
		"empty":  func(m map[string]string) { m[versionTag] = "" },
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			set(f.aws.fns["fn-a"].tags)
			rec, err := f.run(false, nil)
			if err == nil || !strings.Contains(err.Error(), "no spawn:version tag") {
				t.Fatalf("err = %v", err)
			}
			if m := f.aws.mutating(); len(m) != 0 {
				t.Errorf("made mutating calls: %+v", m)
			}
			r := outcome(t, rec, "fn-a")
			if r.Outcome != outcomeRefused || !strings.Contains(strings.Join(r.Notes, " "), "with `lambda/a/deploy.sh` from a clean checkout of v0.151.0") {
				t.Errorf("fn-a: %+v", r)
			}
			if outcome(t, rec, "fn-b").Outcome != outcomeNotAttempted {
				t.Errorf("fn-b: %+v", outcome(t, rec, "fn-b"))
			}
		})
	}
}

// A stamp that is not a release names a deploy from an untagged or dirty tree
// (`git describe --always --dirty`), or SAM's `unknown` default: nothing says
// which configuration it applied.
func TestNonReleaseVersionIsRefused(t *testing.T) {
	for _, stamp := range []string{"0.150.0-3-gabc1234", "0.150.0-dirty", "0.150.0-3-gabc1234-dirty", "abc1234", "unknown", "0.151.0-rc1"} {
		f := newFixture(t)
		f.aws.fns["fn-a"].tags[versionTag] = stamp
		rec, err := f.run(false, nil)
		if err == nil || !strings.Contains(err.Error(), "not a release") {
			t.Errorf("%s: err = %v", stamp, err)
			continue
		}
		if m := f.aws.mutating(); len(m) != 0 || outcome(t, rec, "fn-a").Outcome != outcomeRefused {
			t.Errorf("%s: calls %+v, fn-a %+v", stamp, m, outcome(t, rec, "fn-a"))
		}
	}
}

// A live release that is not an earlier one in this tag's history (a later
// release, or a re-run of an old release's deploy) would be replaced with
// older code.
func TestLiveVersionNotInHistoryIsRefused(t *testing.T) {
	f := newFixture(t)
	f.aws.fns["fn-a"].tags[versionTag] = "0.152.0"
	rec, err := f.run(false, nil)
	if err == nil || !strings.Contains(err.Error(), "not an earlier release in v0.151.0's history") {
		t.Fatalf("err = %v", err)
	}
	if m := f.aws.mutating(); len(m) != 0 || outcome(t, rec, "fn-a").Outcome != outcomeRefused {
		t.Errorf("calls %+v, fn-a %+v", m, outcome(t, rec, "fn-a"))
	}
}

// A function already stamped with this release was deployed from it (a re-run
// of this job, or a manual deploy of this tag), so its configuration is this
// release's.
func TestLiveVersionAtThisReleaseDeploys(t *testing.T) {
	f := newFixture(t)
	f.aws.fns["fn-a"].tags[versionTag] = "0.151.0"
	rec, err := f.run(false, nil)
	if err != nil {
		t.Fatal(err)
	}
	r := outcome(t, rec, "fn-a")
	if r.Outcome != outcomeDeployed || !strings.Contains(strings.Join(r.Notes, " "), "already 0.151.0") {
		t.Errorf("fn-a: %+v", r)
	}
	if n := f.historyCalls(); n != 0 {
		t.Errorf("%d history lookups: %v", n, f.gitCalls)
	}
}

// A dry run reports the refusal it would make, and changes nothing; an older
// stamp it would accept is reported too.
func TestDryRunReportsTheLiveVersionCheck(t *testing.T) {
	t.Run("refused", func(t *testing.T) {
		f := newFixture(t)
		f.aws.fns["fn-b"].tags[versionTag] = "0.149.0"
		f.differs["v0.149.0"] = []string{"lambda/b/Makefile"}
		rec, err := f.run(true, nil)
		if err == nil || !strings.Contains(err.Error(), "appears to have been skipped") {
			t.Fatalf("err = %v", err)
		}
		if m := f.aws.mutating(); len(m) != 0 {
			t.Fatalf("dry run made mutating calls: %+v", m)
		}
		r := outcome(t, rec, "fn-b")
		if r.Outcome != outcomeRefused || !strings.Contains(strings.Join(r.Notes, " "), "`make -C lambda/b deploy`") {
			t.Errorf("fn-b: %+v", r)
		}
		var b strings.Builder
		rec.writeMarkdown(&b)
		if !strings.Contains(b.String(), "DRY RUN") || !strings.Contains(b.String(), "| `fn-b` | refused |") {
			t.Errorf("record:\n%s", b.String())
		}
	})
	t.Run("accepted", func(t *testing.T) {
		f := newFixture(t)
		f.aws.fns["fn-b"].tags[versionTag] = "0.149.0"
		rec, err := f.run(true, nil)
		if err != nil {
			t.Fatal(err)
		}
		if m := f.aws.mutating(); len(m) != 0 {
			t.Fatalf("dry run made mutating calls: %+v", m)
		}
		r := outcome(t, rec, "fn-b")
		notes := strings.Join(r.Notes, " ")
		if r.Outcome != outcomeDryRun || !strings.Contains(notes, "no manual deploy was skipped") || !strings.Contains(notes, "would stamp spawn:version=0.151.0 (now 0.149.0)") {
			t.Errorf("fn-b: %+v", r)
		}
	})
}

// The remedy names the mechanism whose files changed, so a component with two
// deploy scripts (dashboard-api) is told which one to run.
func TestManualCommandsNameTheChangedMechanism(t *testing.T) {
	l := checklistLambda{ID: "lambda/d", Mechanisms: []checklistMechanism{
		{Path: "lambda/d/deploy.sh", Command: "lambda/d/deploy.sh [aws-profile]", Files: []string{"lambda/d/deploy.sh"}},
		{Path: "lambda/d/scripts/deploy.sh", Files: []string{"lambda/d/scripts/deploy.sh"}},
	}}
	if got := manualCommands(l, []string{"lambda/d/scripts/deploy.sh"}); got != "`lambda/d/scripts/deploy.sh`" {
		t.Errorf("changed one: %s", got)
	}
	if got := manualCommands(l, nil); got != "`lambda/d/deploy.sh [aws-profile]` or `lambda/d/scripts/deploy.sh`" {
		t.Errorf("unknown: %s", got)
	}
}

// The same check through real git, against a throwaway history, so the
// invocations themselves (merge-base --is-ancestor, diff --name-only over
// paths) are tested and not only the fake that answers them.
//
//	v0.148.0  lambda/b as first deployed
//	v0.149.0  template.yaml changed: a manual deploy
//	v0.150.0  main.go changed: code-only
//	v0.151.0  main.go changed: code-only (this release)
//	v0.152.0  a later release
func TestLiveVersionCheckWithRealGit(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("no git")
	}
	dir := t.TempDir()
	run := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL="+os.DevNull, "GIT_CONFIG_NOSYSTEM=1",
			"GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@example.invalid", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@example.invalid")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	write := func(rel, body string) {
		t.Helper()
		full := filepath.Join(dir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	release := func(tag string, files map[string]string) {
		t.Helper()
		for rel, body := range files {
			write(rel, body)
		}
		run("add", "-A")
		run("commit", "-q", "-m", tag)
		run("tag", tag)
	}
	run("init", "-q")
	release("v0.148.0", map[string]string{"lambda/b/Makefile": "m1\n", "lambda/b/template.yaml": "t1\n", "lambda/b/main.go": "c1\n"})
	release("v0.149.0", map[string]string{"lambda/b/template.yaml": "t2\n"})
	release("v0.150.0", map[string]string{"lambda/b/main.go": "c2\n"})
	release("v0.151.0", map[string]string{"lambda/b/main.go": "c3\n"})
	release("v0.152.0", map[string]string{"lambda/b/main.go": "c4\n"})

	f := newFixture(t)
	d := f.deployer(false)
	d.git = realGit(dir)
	c := f.checklist()
	lb := f.lambdas()[1]
	for _, tc := range []struct {
		live    string
		refused string // a substring of the refusal, or "" for accepted
	}{
		{"0.150.0", ""},
		{"0.151.0", ""},
		{"0.149.0", ""}, // older, but the mechanism is unchanged since
		{"0.148.0", "deploy mechanism changed between v0.148.0 and v0.150.0 (lambda/b/template.yaml)"},
		{"0.152.0", "not an earlier release in v0.151.0's history"},
		{"0.147.0", "not an earlier release in v0.151.0's history"}, // no such tag
	} {
		p := &prepared{t: target{Lambda: lb, Function: "fn-b"}, prevTag: tc.live, hadPrevTag: true}
		note, err := d.checkLive(context.Background(), c, p)
		switch {
		case tc.refused == "" && err != nil:
			t.Errorf("%s: refused: %v", tc.live, err)
		case tc.refused != "" && (err == nil || !strings.Contains(err.Error(), tc.refused)):
			t.Errorf("%s: err %v, want %q (note %q)", tc.live, err, tc.refused, note)
		}
	}
}
