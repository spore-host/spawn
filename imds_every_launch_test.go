package main

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"path/filepath"
	"strings"
	"testing"

	"github.com/spore-host/spawn/internal/treewalk"
)

// Every RunInstances spawn makes requires IMDSv2 (#1588). Before, only a
// compliance-mode launch set MetadataOptions; the sweep and pipeline Lambdas
// and the default launch path left IMDS to the AMI, so a custom, Ubuntu or
// older Windows image accepted IMDSv1.
//
// This gate discovers every ec2.RunInstancesInput composite literal in the
// repo's non-test Go code and holds the function building it to one of: the
// literal sets MetadataOptions, the function assigns .MetadataOptions, or it
// calls applyLaunchSettings (pkg/aws), which sets it unconditionally
// (TestApplyLaunchSettingsAlwaysRequiresIMDSv2 holds that half). A DryRun
// literal launches nothing and is exempt.
func TestEveryRunInstancesRequiresIMDSv2(t *testing.T) {
	for _, m := range runInstancesMissing(t, "MetadataOptions") {
		t.Errorf("%s: %s builds an ec2.RunInstancesInput without MetadataOptions: every launch must "+
			"require IMDSv2 (spawnaws.IMDSMetadataOptions, #1588)", m.pos, m.fn)
	}
}

// Every RunInstances spawn makes decides what a shutdown from inside the
// instance does (#1695). EC2's default is stop, so a spore that cannot reach
// the EC2 API to end itself and shuts down instead was left stopped, its
// volumes billing. The same discovery as the IMDS gate above: the function
// building each literal sets InstanceInitiatedShutdownBehavior, in the literal
// or by assignment, or calls applyLaunchSettings, which sets it from the
// instance's lifecycle (TestLaunchShutdownBehaviorFollowsTheLifecycle holds
// that half).
func TestEveryRunInstancesDecidesItsShutdownBehavior(t *testing.T) {
	for _, m := range runInstancesMissing(t, "InstanceInitiatedShutdownBehavior") {
		t.Errorf("%s: %s builds an ec2.RunInstancesInput without InstanceInitiatedShutdownBehavior: set "+
			"terminate for a lifecycle that ends in terminate, or compose it through applyLaunchSettings (#1695)", m.pos, m.fn)
	}
}

// missingField is an ec2.RunInstancesInput literal whose function does not set
// the field a gate asks for.
type missingField struct {
	pos token.Position
	fn  string
}

// runInstancesMissing discovers every ec2.RunInstancesInput composite literal
// in the repo's non-test Go code and returns those whose function sets field
// neither in the literal nor by assignment, and does not call
// applyLaunchSettings (pkg/aws), which sets every field these gates ask for. A
// DryRun literal launches nothing and is exempt. It fails the test when it
// finds no literal at all.
func runInstancesMissing(t *testing.T, field string) []missingField {
	t.Helper()
	fset := token.NewFileSet()
	found := 0
	var missing []missingField
	err := filepath.WalkDir(".", func(path string, d fs.DirEntry, err error) error {
		if treewalk.Vanished(".", path, err) {
			return nil
		}
		if err != nil {
			return err
		}
		if d.IsDir() {
			switch d.Name() {
			case ".git", "testdata", "node_modules", "bin", "dist":
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return nil
		}
		f, err := parser.ParseFile(fset, path, nil, 0)
		if err != nil {
			return err
		}
		for _, decl := range f.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if !ok || fn.Body == nil {
				continue
			}
			var lits []*ast.CompositeLit
			setsInBody := false
			ast.Inspect(fn.Body, func(n ast.Node) bool {
				switch x := n.(type) {
				case *ast.CompositeLit:
					if sel, ok := x.Type.(*ast.SelectorExpr); ok && sel.Sel.Name == "RunInstancesInput" {
						lits = append(lits, x)
					}
				case *ast.AssignStmt:
					for _, l := range x.Lhs {
						if sel, ok := l.(*ast.SelectorExpr); ok && sel.Sel.Name == field {
							setsInBody = true
						}
					}
				case *ast.CallExpr:
					if id, ok := x.Fun.(*ast.Ident); ok && id.Name == "applyLaunchSettings" {
						setsInBody = true
					}
				}
				return true
			})
			for _, lit := range lits {
				found++
				if setsInBody || litHasKey(lit, field) || litHasKey(lit, "DryRun") {
					continue
				}
				missing = append(missing, missingField{pos: fset.Position(lit.Pos()), fn: fn.Name.Name})
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if found == 0 {
		t.Fatal("found no ec2.RunInstancesInput literal: the discovery is broken, not the repo")
	}
	return missing
}

func litHasKey(lit *ast.CompositeLit, key string) bool {
	for _, e := range lit.Elts {
		if kv, ok := e.(*ast.KeyValueExpr); ok {
			if id, ok := kv.Key.(*ast.Ident); ok && id.Name == key {
				return true
			}
		}
	}
	return false
}
