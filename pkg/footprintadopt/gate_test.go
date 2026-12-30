package footprintadopt

import (
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"

	"github.com/spore-host/spawn/internal/treewalk"
)

const importPath = "github.com/spore-host/spawn/pkg/footprintadopt"

// repoRoot is the module root, two levels up from this package.
func repoRoot(t *testing.T) string {
	t.Helper()
	root, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(root, "go.mod")); err != nil {
		t.Fatalf("no go.mod at %s: %v", root, err)
	}
	return root
}

// Adoption is human-only (spawn#1811): no reaper, Lambda or other automated
// program may reach it, so none is granted its tag writes (the IAM inventory
// follows the call graph, internal/iamcoverage). Every Go file in the tree,
// every nested module (lambda/*) included, is read for an import of this
// package: only the spawn CLI's cmd package may have one. Discovered, not
// listed: it fails when it finds no importer at all, since `spawn footprint
// --adopt` imports it.
func TestOnlyTheCLIImportsAdopt(t *testing.T) {
	root := repoRoot(t)
	var importers []string
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if treewalk.Vanished(root, path, err) {
			return nil
		}
		if err != nil {
			return err
		}
		if d.IsDir() {
			switch d.Name() {
			case ".git", "node_modules", "vendor", "bin", "testdata":
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(path, ".go") {
			return nil
		}
		f, err := parser.ParseFile(token.NewFileSet(), path, nil, parser.ImportsOnly)
		if err != nil {
			if os.IsNotExist(err) {
				return nil
			}
			return err
		}
		for _, im := range f.Imports {
			if p, _ := strconv.Unquote(im.Path.Value); p == importPath {
				rel, _ := filepath.Rel(root, path)
				importers = append(importers, filepath.ToSlash(rel))
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(importers) == 0 {
		t.Fatal("found no importer of pkg/footprintadopt: the walk is broken, or `spawn footprint --adopt` no longer uses it")
	}
	cli := false
	for _, p := range importers {
		switch {
		case strings.HasPrefix(p, "cmd/") && strings.Count(p, "/") == 1:
			cli = cli || !strings.HasSuffix(p, "_test.go")
		case strings.HasPrefix(p, "pkg/footprintadopt/"):
		default:
			t.Errorf("%s imports pkg/footprintadopt: adoption is human-only, and only the spawn CLI (cmd/) may reach it", p)
		}
	}
	if !cli {
		t.Errorf("no non-test file in cmd/ imports pkg/footprintadopt (importers: %v)", importers)
	}
}

// Every type the footprint declares (pkg/footprintspawn's Type constants,
// read from its source) is either tagged by New or refused with a reason
// (Refused), never both: a new footprint type is a decision for adopt, not a
// silent generic skip.
func TestEveryFootprintTypeIsTaggedOrRefused(t *testing.T) {
	src, err := os.ReadFile(filepath.Join(repoRoot(t), "pkg", "footprintspawn", "footprintspawn.go"))
	if err != nil {
		t.Fatal(err)
	}
	decl := regexp.MustCompile(`(?m)^\s*Type[A-Za-z]+\s*=\s*"(AWS::[A-Za-z0-9]+::[A-Za-z0-9]+)"`)
	var types []string
	for _, m := range decl.FindAllSubmatch(src, -1) {
		types = append(types, string(m[1]))
	}
	if len(types) < 10 {
		t.Fatalf("found %d footprint types in footprintspawn.go: the pattern no longer matches its declarations", len(types))
	}
	taggers := New(aws.Config{}, "123456789012")
	for _, typ := range types {
		_, tagged := taggers[typ]
		_, refused := Refused[typ]
		switch {
		case tagged && refused:
			t.Errorf("%s is both tagged and refused", typ)
		case !tagged && !refused:
			t.Errorf("%s is neither tagged by New nor refused in Refused: decide which, with its reason", typ)
		}
	}
	for typ := range taggers {
		if !slices.Contains(types, typ) {
			t.Errorf("New tags %s, which the footprint does not declare", typ)
		}
	}
}
