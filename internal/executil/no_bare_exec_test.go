package executil

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestNoBareExecCommand ensures no production Go file that can compile on Windows
// calls os/exec.Command or os/exec.CommandContext directly (bypassing CREATE_NO_WINDOW),
// and that no *_windows.go file overwrites cmd.SysProcAttr with a non-empty literal
// (which would clobber CREATE_NO_WINDOW set by executil).
func TestNoBareExecCommand(t *testing.T) {
	root := findRepoRoot(t)
	var violations []string

	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			name := d.Name()
			// The go tool's own rule: directories starting with "." or "_" and testdata
			// hold no package of this module (.git, .claude's agent worktrees, …).
			if path != root && (strings.HasPrefix(name, ".") || strings.HasPrefix(name, "_") || name == "testdata") {
				return filepath.SkipDir
			}
			switch name {
			case "node_modules", "vendor", "web":
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(path, ".go") {
			return nil
		}
		base := filepath.Base(path)
		if strings.HasSuffix(base, "_test.go") ||
			strings.HasSuffix(base, "_darwin.go") ||
			strings.HasSuffix(base, "_linux.go") ||
			strings.HasSuffix(base, "_unix.go") {
			return nil
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		norm := filepath.ToSlash(rel)
		if strings.HasPrefix(norm, "internal/executil/") {
			return nil
		}

		fset := token.NewFileSet()
		file, err := parser.ParseFile(fset, path, nil, 0)
		if err != nil {
			t.Errorf("parse %s: %v", norm, err)
			return nil
		}

		execIdent := ""
		for _, imp := range file.Imports {
			if imp.Path.Value == `"os/exec"` {
				if imp.Name != nil {
					execIdent = imp.Name.Name
				} else {
					execIdent = "exec"
				}
			}
		}

		isWinFile := strings.HasSuffix(base, "_windows.go")
		ast.Inspect(file, func(n ast.Node) bool {
			if execIdent != "" {
				if sel, ok := n.(*ast.SelectorExpr); ok {
					if id, ok := sel.X.(*ast.Ident); ok && id.Name == execIdent {
						if sel.Sel.Name == "Command" || sel.Sel.Name == "CommandContext" {
							pos := fset.Position(sel.Pos())
							violations = append(violations, norm+":"+itoa(pos.Line)+": direct "+execIdent+"."+sel.Sel.Name+" (use internal/executil instead)")
						}
					}
				}
			}
			if isWinFile {
				if assign, ok := n.(*ast.AssignStmt); ok && assign.Tok == token.ASSIGN {
					for i, lhs := range assign.Lhs {
						sel, ok := lhs.(*ast.SelectorExpr)
						if !ok || sel.Sel.Name != "SysProcAttr" || i >= len(assign.Rhs) {
							continue
						}
						unary, ok := assign.Rhs[i].(*ast.UnaryExpr)
						if !ok || unary.Op != token.AND {
							continue
						}
						cl, ok := unary.X.(*ast.CompositeLit)
						if !ok || len(cl.Elts) == 0 {
							continue
						}
						pos := fset.Position(assign.Pos())
						violations = append(violations, norm+":"+itoa(pos.Line)+": overwrites SysProcAttr with non-empty literal (mutate existing SysProcAttr and call executil.HideWindow/NoConsole instead)")
					}
				}
			}
			return true
		})
		return nil
	})
	if err != nil {
		t.Fatalf("walk repo: %v", err)
	}
	if len(violations) > 0 {
		t.Fatalf("found bare exec.Command or unsafe SysProcAttr overwrite:\n  %s", strings.Join(violations, "\n  "))
	}
}

func findRepoRoot(t *testing.T) string {
	t.Helper()
	dir, err := os.Getwd()
	if err != nil {
		t.Fatalf("getwd: %v", err)
	}
	for {
		if _, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil {
			return dir
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			t.Fatal("could not find go.mod walking up from working directory")
		}
		dir = parent
	}
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	var buf [20]byte
	i := len(buf)
	for n > 0 {
		i--
		buf[i] = byte('0' + n%10)
		n /= 10
	}
	return string(buf[i:])
}
