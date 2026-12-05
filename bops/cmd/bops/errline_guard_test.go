package main

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"strings"
	"testing"
)

// Text printed to stderr goes through oneLine, so a server's line breaks in
// an error or warning cannot add a line of their own. Every argument to a
// fmt.Fprint* on stderr (or os.Stderr), after the writer, must be a literal,
// a oneLine or errLine call, or one of stderrSafe (names, counts and %q values that hold
// no server, ledger or config text); string concatenations are checked part
// by part. Anything else, an error under any name included, fails here.
var stderrSafe = map[string]bool{
	"cmd": true, "name": true, "target": true, "m.Contract": true, "len(files)": true,
	`strings.Join(gen.Targets(), ", ")`: true, `strings.Join(intent.ReleaseReasons, "|")`: true,
}

func TestStderrTextGoesThroughOneLine(t *testing.T) {
	files, err := os.ReadDir(".")
	if err != nil {
		t.Fatal(err)
	}
	fset := token.NewFileSet()
	for _, e := range files {
		if !strings.HasSuffix(e.Name(), ".go") || strings.HasSuffix(e.Name(), "_test.go") {
			continue
		}
		src, err := os.ReadFile(e.Name())
		if err != nil {
			t.Fatal(err)
		}
		f, err := parser.ParseFile(fset, e.Name(), src, 0)
		if err != nil {
			t.Fatal(err)
		}
		text := func(n ast.Node) string {
			return string(src[fset.Position(n.Pos()).Offset:fset.Position(n.End()).Offset])
		}
		var safe func(a ast.Expr) bool
		safe = func(a ast.Expr) bool {
			switch x := a.(type) {
			case *ast.BasicLit:
				return true
			case *ast.BinaryExpr:
				return x.Op == token.ADD && safe(x.X) && safe(x.Y)
			case *ast.ParenExpr:
				return safe(x.X)
			case *ast.CallExpr:
				if id, ok := x.Fun.(*ast.Ident); ok && (id.Name == "oneLine" || id.Name == "errLine") {
					return true
				}
			}
			return stderrSafe[text(a)]
		}
		ast.Inspect(f, func(n ast.Node) bool {
			call, ok := n.(*ast.CallExpr)
			if !ok || len(call.Args) < 2 {
				return true
			}
			fn, ok := call.Fun.(*ast.SelectorExpr)
			if !ok || !strings.HasPrefix(fn.Sel.Name, "Fprint") {
				return true
			}
			if pkg, ok := fn.X.(*ast.Ident); !ok || pkg.Name != "fmt" {
				return true
			}
			if w := text(call.Args[0]); w != "stderr" && w != "os.Stderr" {
				return true
			}
			for _, a := range call.Args[1:] {
				if !safe(a) {
					t.Errorf("%s: stderr gets %s, not through oneLine", fset.Position(a.Pos()), text(a))
				}
			}
			return true
		})
	}
}
