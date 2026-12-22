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

// No spawn code sets IAMRoleConfig.AdministratorRole (#1780). The opt-in has
// CreateOrGetInstanceProfile leave a role without spawn's permissions boundary,
// so it is for an administrator-run setup in another repository (lagotto setup
// --instance-role) alone. spawn's own paths, every one of which can reach a
// role a user named (--iam-role, a sweep's iam_role:, a checkpoint), must
// never set it: a user's role is capped.
//
// The gate discovers every IAMRoleConfig composite literal in the repo's
// non-test Go code and fails on one that names AdministratorRole, and on any
// assignment to a .AdministratorRole field. It fails when it finds no literal
// at all: the discovery has broken, not proven the repo clean.
func TestNoSpawnCodeSetsAdministratorRole(t *testing.T) {
	fset := token.NewFileSet()
	literals := 0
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
		ast.Inspect(f, func(n ast.Node) bool {
			switch x := n.(type) {
			case *ast.CompositeLit:
				if !isIAMRoleConfigType(x.Type) {
					return true
				}
				literals++
				for _, e := range x.Elts {
					if kv, ok := e.(*ast.KeyValueExpr); ok {
						if id, ok := kv.Key.(*ast.Ident); ok && id.Name == "AdministratorRole" {
							t.Errorf("%s: an IAMRoleConfig literal sets AdministratorRole: only an administrator-run "+
								"setup in another repository may, never a spawn path a user's role reaches (#1780)",
								fset.Position(kv.Pos()))
						}
					}
				}
			case *ast.AssignStmt:
				for _, l := range x.Lhs {
					if sel, ok := l.(*ast.SelectorExpr); ok && sel.Sel.Name == "AdministratorRole" {
						t.Errorf("%s: assigns .AdministratorRole: only an administrator-run setup in another "+
							"repository may set it (#1780)", fset.Position(sel.Pos()))
					}
				}
			}
			return true
		})
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if literals == 0 {
		t.Fatal("found no IAMRoleConfig literal: the discovery is broken, not the repo")
	}
}

// isIAMRoleConfigType reports whether a composite literal's type is
// IAMRoleConfig, qualified (aws.IAMRoleConfig, spawnaws.IAMRoleConfig) or not
// (inside pkg/aws).
func isIAMRoleConfigType(e ast.Expr) bool {
	switch x := e.(type) {
	case *ast.Ident:
		return x.Name == "IAMRoleConfig"
	case *ast.SelectorExpr:
		return x.Sel.Name == "IAMRoleConfig"
	}
	return false
}
