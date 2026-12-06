package intent

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"strings"
	"testing"
)

// refLists are the lists, besides warnings, whose text names a ref: reap's
// and gc's evidence.
var refLists = []string{"ev"}

// Every warning or evidence item built in this package that names a landed
// ref or merge request shows it through ShowRef, so ledger text anyone with
// write access sets never reaches a terminal as a URL a pasted line would run
// a command from. This parses every non-test source file and fails on a ref
// (an identifier named ref or u, or a field named Ref, MR or URL) inside
// warning text (as TestWarningIDsAreShown finds it) or an evidence item that
// no ShowRef call encloses. It knows a ref by those names only: hold a
// landed ref or merge request URL in a local named ref (or u) so it checks
// it. cmd/bops's status and claim --force lines, and sweep's close reason,
// are checked by their own tests.
func TestWarningRefsAreShown(t *testing.T) {
	files, err := os.ReadDir(".")
	if err != nil {
		t.Fatal(err)
	}
	fset := token.NewFileSet()
	for _, e := range files {
		if !strings.HasSuffix(e.Name(), ".go") || strings.HasSuffix(e.Name(), "_test.go") {
			continue
		}
		f, err := parser.ParseFile(fset, e.Name(), nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		closures := warnClosures(f)
		for _, d := range f.Decls {
			if fd, ok := d.(*ast.FuncDecl); ok && fd.Body != nil {
				for _, p := range funcRaw(fd, closures, rawRefs, refLists) {
					t.Errorf("%s: warning or evidence text names a ref not shown through ShowRef", fset.Position(p))
				}
			}
		}
	}
}

// refCallee is a function handed a claim ref (a lock.Ref named ref) whose
// answer names no landed ref: a warning helper is checked itself.
var refCallee = map[string]bool{"resumeRefusal": true, "holder": true}

// notLandedRefs are Ref fields that are not a landed ref: a ledger
// conflict's remote ref, which bops names itself.
var notLandedRefs = map[string]bool{"c.Ref": true}

// rawRefs is where x names a ref that no ShowRef call encloses, and the
// locals x names as text.
func rawRefs(x ast.Expr) (found []token.Pos, refs []string) {
	ast.Inspect(x, func(n ast.Node) bool {
		switch n := n.(type) {
		case *ast.CallExpr:
			name := ""
			switch fn := n.Fun.(type) {
			case *ast.Ident:
				name = fn.Name
			case *ast.SelectorExpr:
				name = fn.Sel.Name
			}
			return name != "ShowRef" && !warnHelper(name) && !refCallee[name]
		case *ast.BinaryExpr:
			return n.Op == token.ADD // a comparison prints nothing
		case *ast.IndexExpr:
			f, r := rawRefs(n.X)
			found, refs = append(found, f...), append(refs, r...)
			return false
		case *ast.Ident:
			if n.Name == "ref" || n.Name == "u" {
				found = append(found, n.Pos())
			} else {
				refs = append(refs, n.Name)
			}
		case *ast.SelectorExpr:
			if (n.Sel.Name == "Ref" || n.Sel.Name == "MR" || n.Sel.Name == "URL") && !notLandedRefs[exprText(n)] {
				found = append(found, n.Pos())
			}
			return false
		}
		return true
	})
	return found, refs
}

// The guard finds what it is meant to: each snippet names a raw ref in a
// warning or evidence item, and the same snippet with ShowRef passes.
func TestWarningRefGuardFindsRawRefs(t *testing.T) {
	for name, body := range map[string]string{
		"warning":  `out.Warnings = append(out.Warnings, "landed via "+l.Ref)`,
		"evidence": `ev = append(ev, "mr "+u)`,
		"errorf":   `return fmt.Errorf("%s: not merged", ref)`,
		"local":    `again := "via " + last.Ref; w := "x " + again`,
		"forge":    `ev = append(ev, "mr "+m.URL+" (open)")`,
	} {
		for _, shown := range []bool{false, true} {
			src := body
			if shown {
				for _, x := range []string{"l.Ref", "last.Ref", "m.URL", "ref", "u"} {
					if strings.Contains(src, x) {
						src = strings.Replace(src, x, "ShowRef("+x+")", 1)
						break
					}
				}
			}
			f, err := parser.ParseFile(token.NewFileSet(), "x.go", "package x\nfunc f() {\n"+src+"\n}\n", 0)
			if err != nil {
				t.Fatalf("%s: %v", name, err)
			}
			got := len(funcRaw(f.Decls[0].(*ast.FuncDecl), warnClosures(f), rawRefs, refLists))
			if shown && got != 0 || !shown && got == 0 {
				t.Errorf("%s (shown %v): %d raw refs found", name, shown, got)
			}
		}
	}
}
