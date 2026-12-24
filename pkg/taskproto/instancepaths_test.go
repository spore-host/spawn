package taskproto

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"maps"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
)

// Every path the generators build for the instance is a Linux path, whatever
// OS runs the CLI that generates it (spawn#1779). Before, localPath joined with
// filepath.Join, which on Windows makes filepath.Join("/tmp", name) `\tmp\name`:
// bash on the instance reads that as the relative path `tmpname`, resolved
// from each script's own working directory, so the wrapper and the flush hook
// need not agree on the record the hook's interlock looks for. These tests run
// in the Windows CI job, the one place that bug can show in generated text.

// instanceScripts generates the three scripts a task runs on an instance (the
// wrapper, the pooled job script and the terminal-flush hook) for a host task
// and a container task, each with the GPU off and on.
func instanceScripts(t *testing.T) map[string]string {
	t.Helper()
	container := fullSpec()
	container.Container = "quay.io/biocontainers/bwa:0.7.18"
	specs := []struct {
		name string
		spec *TaskSpec
	}{{"host", fullSpec()}, {"container", container}}
	gens := []struct {
		name string
		gen  func(*TaskSpec, WrapperOptions) (string, error)
	}{
		{"wrapper", GenerateWrapper},
		{"pooled job script", GeneratePooledJobScript},
		{"flush hook", GenerateFlushScript},
	}
	scripts := map[string]string{}
	for _, s := range specs {
		for _, gpu := range []bool{false, true} {
			for _, g := range gens {
				script, err := g.gen(s.spec, legacyOpts("spawn-results-123-us-east-1", s.spec.TaskID, "us-east-1", testRunID, gpu))
				if err != nil {
					t.Fatalf("%s, %s task, gpu=%v: %v", g.name, s.name, gpu, err)
				}
				scripts[fmt.Sprintf("%s, %s task, gpu=%v", g.name, s.name, gpu)] = script
			}
		}
	}
	return scripts
}

// scriptPathWord matches each word of a script that names a tmp directory or
// one of the files the generators keep outside the task's working directory,
// with either separator, so a Windows-built `\tmp\spawn.exitcode` is found as
// surely as /tmp/spawn.exitcode. A word ends at whitespace, a quote or a shell
// operator.
var scriptPathWord = regexp.MustCompile(`[^\s'"<>|;&()=]*(?:[/\\]tmp\b|spawn-completion|spawn\.exitcode|spawn-task-|SPAWN_COMPLETE|spawn-provenance|spawn-docker-install)[^\s'"<>|;&()=]*`)

// pathWord is one path in a generated script, and what is wrong with it, if
// anything.
type pathWord struct{ word, problem string }

// scriptPaths finds the path words in script. Each must be absolute and hold no
// backslash. The Docker install log's directory is the one that is a shell
// expression, ${TMPDIR:-/tmp}, rather than a literal path.
func scriptPaths(script string) []pathWord {
	var words []pathWord
	for _, w := range scriptPathWord.FindAllString(script, -1) {
		pw := pathWord{word: w}
		switch {
		case strings.Contains(w, `\`):
			pw.problem = "holds a backslash"
		case !path.IsAbs(w) && !strings.HasPrefix(w, defaultDockerInstallLogDir+"/"):
			pw.problem = "is not an absolute path"
		}
		words = append(words, pw)
	}
	return words
}

// With the production values, every path the generators build is the
// absolute Linux path the instance expects, and every path in every generated
// script is absolute with forward slashes.
func TestInstanceScriptPathsAreAbsoluteWithForwardSlashes(t *testing.T) {
	productionRecordDir(t)
	productionHostPaths(t)
	scripts := instanceScripts(t)
	var all strings.Builder
	for _, s := range scripts {
		all.WriteString(s)
	}

	for _, b := range []struct{ what, got, want string }{
		{"CompletionRecordPath", CompletionRecordPath(), "/tmp/spawn-completion.json"},
		{"StartedAtPath", StartedAtPath(), "/tmp/spawn-task-started-at"},
		{"instanceFactsPath", instanceFactsPath(), "/tmp/spawn-task-instance"},
		{"the exit-code file", localPath(exitCodeFileName), "/tmp/spawn.exitcode"},
		{"the flush hook's staging file", localPath(terminalFileName), "/tmp/spawn-completion-terminal.json"},
		{"the SPAWN_COMPLETE signal", spawnCompletePath, "/tmp/SPAWN_COMPLETE"},
		{"the provenance root", provenanceRoot, "/tmp/spawn-provenance"},
	} {
		if !path.IsAbs(b.got) || strings.Contains(b.got, `\`) {
			t.Errorf("%s = %q, not an absolute path with forward slashes", b.what, b.got)
		} else if b.got != b.want {
			t.Errorf("%s = %q, want %q", b.what, b.got, b.want)
		}
		if !strings.Contains(all.String(), b.got) {
			t.Errorf("no generated script names %s, %s", b.what, b.got)
		}
	}

	for _, name := range slices.Sorted(maps.Keys(scripts)) {
		words := scriptPaths(scripts[name])
		if len(words) == 0 {
			t.Errorf("%s: found no paths to check", name)
		}
		for _, w := range words {
			if w.problem != "" {
				t.Errorf("%s: %q %s", name, w.word, w.problem)
			}
		}
	}
}

// On Linux and macOS filepath.Join and path.Join agree, so the test above
// cannot fail there. Fed the scripts as the Windows CLI generated them before
// spawn#1779, with each local record path as filepath.Join built it there,
// `\tmp\name`, the check must flag every one.
func TestInstanceScriptPathCheckFlagsWindowsJoinedPaths(t *testing.T) {
	productionRecordDir(t)
	productionHostPaths(t)
	names := []string{completionFileName, terminalFileName, exitCodeFileName, startedAtName, instanceName}
	var pairs []string
	for _, n := range names {
		pairs = append(pairs, "/tmp/"+n, `\tmp\`+n)
	}
	windowsJoined := strings.NewReplacer(pairs...)

	scripts := instanceScripts(t)
	flagged := map[string]bool{}
	for _, name := range slices.Sorted(maps.Keys(scripts)) {
		for _, w := range scriptPaths(windowsJoined.Replace(scripts[name])) {
			if w.problem != "" {
				flagged[w.word] = true
			}
		}
	}
	for _, n := range names {
		if !flagged[`\tmp\`+n] {
			t.Errorf(`the check passed \tmp\%s, which bash on the instance reads as the relative tmp%s`, n, n)
		}
	}
}

// Under TestMain the record directory and the host paths are in this binary's
// temp directory, a C:\ path on the Windows job. The scripts still get them
// with forward slashes, and each is still a path on this machine, because the
// exec tests run the scripts here and read back what they wrote.
func TestTestDirectoriesReachTheScriptsWithForwardSlashes(t *testing.T) {
	for _, p := range []struct{ what, got string }{
		{"CompletionRecordPath", CompletionRecordPath()},
		{"StartedAtPath", StartedAtPath()},
		{"instanceFactsPath", instanceFactsPath()},
		{"the exit-code file", localPath(exitCodeFileName)},
		{"the flush hook's staging file", localPath(terminalFileName)},
		{"the SPAWN_COMPLETE signal", spawnCompletePath},
		{"the provenance root", provenanceRoot},
	} {
		if strings.Contains(p.got, `\`) {
			t.Errorf("%s = %q holds a backslash", p.what, p.got)
		}
		if !filepath.IsAbs(filepath.FromSlash(p.got)) {
			t.Errorf("%s = %q is not an absolute path on this machine", p.what, p.got)
		}
	}
	if strings.Contains(dockerInstallLogDir, `\`) {
		t.Errorf("the Docker install log directory %q holds a backslash", dockerInstallLogDir)
	}
}

// The guard for the jobs that are not Windows, where no generated script can
// show the difference between filepath and path: no non-test file of this
// package may use a path/filepath function other than ToSlash, nor os.TempDir
// or os.PathSeparator. Everything the package builds is a path on the
// instance, so it joins with path. A directory from this machine comes in only
// through scriptDir, whose filepath.ToSlash removes this machine's separator
// and never adds one.
func TestGeneratorsBuildNoPathWithThisMachinesSeparator(t *testing.T) {
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	fset := token.NewFileSet()
	var checked int
	for _, f := range files {
		if strings.HasSuffix(f, "_test.go") {
			continue
		}
		file, err := parser.ParseFile(fset, f, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		checked++
		imports := map[string]string{} // the name a file uses for a package -> its import path
		for _, imp := range file.Imports {
			p, err := strconv.Unquote(imp.Path.Value)
			if err != nil {
				t.Fatal(err)
			}
			name := path.Base(p)
			if imp.Name != nil {
				name = imp.Name.Name
			}
			imports[name] = p
		}
		ast.Inspect(file, func(n ast.Node) bool {
			sel, ok := n.(*ast.SelectorExpr)
			if !ok {
				return true
			}
			x, ok := sel.X.(*ast.Ident)
			if !ok {
				return true
			}
			use := imports[x.Name] + "." + sel.Sel.Name
			switch {
			case imports[x.Name] == "path/filepath" && sel.Sel.Name != "ToSlash",
				use == "os.TempDir", use == "os.PathSeparator":
				t.Errorf("%s: %s uses this machine's path separator, but the scripts run on a Linux instance; build the path with path, not path/filepath (spawn#1779)",
					fset.Position(sel.Pos()), use)
			}
			return true
		})
	}
	if checked == 0 {
		t.Fatal("found no source files to check")
	}
}
