// Package tmpguard fails a test binary that writes spawn's own on-instance
// paths in the temp directory or in /tmp (#1771).
//
// The scripts spawn generates write fixed paths on an instance
// (/tmp/SPAWN_COMPLETE, /tmp/spawn-provenance,
// $TMPDIR/spawn-docker-install.<pid>.log), and spored writes SPAWN_WARNING to
// the OS temp directory. A test that runs them with the production paths
// writes the developer's machine, and nothing removes it: one machine had 506
// spored builds from a single test, 41 GB. Each test package that runs such
// code points those paths at a directory of its own; this is the check that
// it still does.
//
// Other processes write to /tmp and $TMPDIR at the same time, including the
// tests of other spawn checkouts, which write the same names. So the check
// attributes what it can and looks at nothing else:
//
//   - Start gives this binary a temp directory of its own: TMPDIR (and TMP and
//     TEMP on Windows) for this process and everything it runs, so
//     os.TempDir(), t.TempDir() and a script's ${TMPDIR:-/tmp} all resolve
//     there. Only this binary writes it, so an entry in it that matches one of
//     the patterns is this binary's.
//   - /tmp, which hardcoded paths name, cannot be made private. An entry there
//     is reported only when it matches a pattern and was not there before
//     Start. One already there is not looked at: another checkout's tests may
//     be rewriting it, and that cannot be told from this binary's writes. A
//     clean /tmp, as on CI, has none.
//
// In TestMain:
//
//	guard, err := tmpguard.Start("SPAWN_COMPLETE", "spawn-provenance")
//	if err != nil {
//		panic(err)
//	}
//	code := m.Run()
//	// ... remove the package's own temp directories ...
//	if guard.Stop(os.Stderr) && code == 0 {
//		code = 1
//	}
//	os.Exit(code)
package tmpguard

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"sort"
)

// Guard is one test binary's private temp directory and what /tmp held when
// it was made.
type Guard struct {
	private  string
	patterns []string
	shared   []string            // /tmp, as the patterns' directory
	before   map[string]struct{} // matches in shared when Start ran
	restore  func()
}

// Start makes this binary's temp directory, points TMPDIR at it, and records
// which entries in /tmp match patterns (filepath.Match syntax; a pattern may
// name an entry one level down, as "spawn-provenance/*"). Call it first in
// TestMain, before anything reads os.TempDir().
func Start(patterns ...string) (*Guard, error) {
	return start(os.TempDir(), []string{"/tmp"}, patterns)
}

func start(parent string, shared, patterns []string) (*Guard, error) {
	private, err := os.MkdirTemp(parent, "tmpguard-")
	if err != nil {
		return nil, fmt.Errorf("tmpguard: create this binary's temp directory: %w", err)
	}
	g := &Guard{private: private, patterns: patterns, shared: shared}
	g.before = map[string]struct{}{}
	for _, m := range matches(shared, patterns) {
		g.before[m] = struct{}{}
	}
	vars := []string{"TMPDIR"}
	if runtime.GOOS == "windows" {
		vars = append(vars, "TMP", "TEMP") // os.TempDir() reads these there
	}
	g.restore = setenv(vars, private)
	return g, nil
}

// setenv sets each of vars to value and returns a function putting them back.
func setenv(vars []string, value string) func() {
	type was struct {
		v  string
		ok bool
	}
	prev := map[string]was{}
	for _, k := range vars {
		v, ok := os.LookupEnv(k)
		prev[k] = was{v, ok}
		_ = os.Setenv(k, value)
	}
	return func() {
		for k, p := range prev {
			if p.ok {
				_ = os.Setenv(k, p.v)
			} else {
				_ = os.Unsetenv(k)
			}
		}
	}
}

// matches lists every entry in dirs that matches one of patterns. A directory
// that does not exist (/tmp on Windows) matches nothing.
func matches(dirs, patterns []string) []string {
	var out []string
	for _, d := range dirs {
		for _, p := range patterns {
			m, err := filepath.Glob(filepath.Join(d, p))
			if err != nil {
				continue // a malformed pattern matches nothing; this package's tests pin the syntax
			}
			out = append(out, m...)
		}
	}
	return out
}

// Found lists, sorted, each entry matching the patterns that is in this
// binary's temp directory, or is in /tmp and was not when Start ran.
// Entries in the private directory are named as $TMPDIR/<name>: Stop removes
// the directory itself.
func (g *Guard) Found() []string {
	seen := map[string]bool{}
	var out []string
	add := func(s string) {
		if !seen[s] {
			seen[s] = true
			out = append(out, s)
		}
	}
	for _, m := range matches([]string{g.private}, g.patterns) {
		if rel, err := filepath.Rel(g.private, m); err == nil {
			add(filepath.Join("$TMPDIR", rel))
		}
	}
	for _, m := range matches(g.shared, g.patterns) {
		if _, had := g.before[m]; !had {
			add(m)
		}
	}
	sort.Strings(out)
	return out
}

// Stop writes Found to w, saying what it means, then restores TMPDIR and
// removes this binary's temp directory, whatever is left in it. It reports
// whether it found anything; TestMain fails the binary when it did.
func (g *Guard) Stop(w io.Writer) bool {
	found := g.Found()
	if len(found) > 0 {
		_, _ = fmt.Fprintf(w, "tmpguard: a test in this binary wrote spawn's own on-instance paths in the temp directory or /tmp (#1771). "+
			"Point them at a directory the test removes (t.TempDir(), or one TestMain deletes):\n")
		for _, f := range found {
			_, _ = fmt.Fprintf(w, "  - %s\n", f)
		}
	}
	g.restore()
	_ = os.RemoveAll(g.private)
	return len(found) > 0
}
