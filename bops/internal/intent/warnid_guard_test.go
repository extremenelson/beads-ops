package intent

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/extremenelson/beads-ops/bops/internal/lock"
)

// warnHelper is a function that builds warning text from an id it is handed.
// What it assigns and returns is checked as warning text, so a call passing
// it a raw id is not.
func warnHelper(name string) bool {
	return strings.Contains(name, "arning") || strings.HasSuffix(name, "Advice") || strings.HasPrefix(name, "Describe") || name == "conflict" || name == "clearsPending"
}

// shownBy are the calls whose result shows a bead id safely. Another Show
// function (ShowRun, ShowBranch) escapes in its own grammar, not ShowID's, so
// an id handed to it is still raw.
var shownBy = map[string]bool{"ShowID": true, "ShowOnlyEntry": true, "listIDs": true, "showIDs": true, "invalidHoldAdvice": true, "invalidHoldSkipped": true}

// warnList reports whether a list appended to holds warning text: a
// result's warnings, claimOverlaps' ws, or a candidate's why_not.
func warnList(x ast.Expr) bool {
	s := exprText(x)
	return strings.Contains(s, "arnings") || s == "ws" || strings.HasSuffix(s, "WhyNot")
}

// rawIDCallee is a function handed a raw id whose result is not checked here:
// claimOverlaps, whose own warnings are ws and checked, and heldHere, whose
// answer does not name the id.
var rawIDCallee = map[string]bool{"heldHere": true, "claimOverlaps": true}

// notBeadIDs are id fields that name no bead: a lint finding's rule (W05).
var notBeadIDs = map[string]bool{"f.ID": true}

// Every warning built in this package that names a bead id shows it through
// lock.ShowID, so an id failing lock.ValidateID (ledger or ref text anyone
// with write access sets, or tampered run state) never reaches a terminal or
// an agent's context as a bare token a person may paste. This parses every
// non-test source file and fails on an id (an identifier named id or other,
// or a field named id, ID or Bead) inside warning text that no shownBy call
// encloses.
//
// Warning text is: what is appended to a warnList; the text passed to warnTo
// or to a closure that appends to a warnList; a value other than a composite
// literal assigned to a variable named w, warning or why, or to a Next field;
// what a warning helper (warnHelper) assigns or returns; the text of every
// error made with fmt.Errorf, which a warning often quotes (sync's "<id>:
// <error>", land's push failure); and, followed through the function, the
// string a local variable named in any of those was given (a step list or
// advice built first, then joined in). Ids under other names (lists joined
// into a warning) are shown by listIDs.
func TestWarningIDsAreShown(t *testing.T) {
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
			fd, ok := d.(*ast.FuncDecl)
			if !ok || fd.Body == nil {
				continue
			}
			for _, p := range funcRawIDs(fd, closures) {
				t.Errorf("%s: warning text names an id not shown through lock.ShowID", fset.Position(p))
			}
		}
	}
}

// funcRawIDs is where fd's warning text names a raw id.
func funcRawIDs(fd *ast.FuncDecl, closures map[string]bool) []token.Pos {
	return funcRaw(fd, closures, rawIDs, nil)
}

// funcRaw is where fd's warning text, or what is appended to one of lists,
// holds what raw finds: raw reports the raw values in an expression, and the
// locals it names as text, which are followed to the strings they were given.
func funcRaw(fd *ast.FuncDecl, closures map[string]bool, raw func(ast.Expr) ([]token.Pos, []string), lists []string) []token.Pos {
	var sinks []ast.Expr
	helper := warnHelper(fd.Name.Name)
	ast.Inspect(fd.Body, func(n ast.Node) bool {
		switch n := n.(type) {
		case *ast.ReturnStmt:
			if helper {
				sinks = append(sinks, n.Results...)
			}
		case *ast.CallExpr:
			switch fn := n.Fun.(type) {
			case *ast.Ident:
				if fn.Name == "append" && len(n.Args) > 1 && (warnList(n.Args[0]) || slices.Contains(lists, exprText(n.Args[0]))) {
					sinks = append(sinks, n.Args[1:]...)
				}
				if closures[fn.Name] {
					sinks = append(sinks, n.Args...)
				}
			case *ast.SelectorExpr:
				if fn.Sel.Name == "warnTo" && len(n.Args) == 2 {
					sinks = append(sinks, n.Args[1])
				}
				if fn.Sel.Name == "Errorf" && exprText(fn.X) == "fmt" {
					sinks = append(sinks, n.Args...)
				}
			}
		case *ast.AssignStmt:
			for i, l := range n.Lhs {
				if len(n.Rhs) != len(n.Lhs) {
					break
				}
				if _, lit := n.Rhs[i].(*ast.CompositeLit); lit {
					continue
				}
				name := exprText(l)
				if helper || name == "w" || name == "warning" || name == "why" || strings.HasSuffix(name, ".Next") {
					sinks = append(sinks, n.Rhs[i])
				}
			}
		}
		return true
	})
	// Follow each local named in warning text back to the strings it was
	// given: a single-value assignment of text (a literal, a + chain, or a
	// call to fmt.Sprintf or a plain function such as a step-list helper;
	// not append, which builds a list).
	var out []token.Pos
	done := map[string]bool{}
	for len(sinks) > 0 {
		var names []string
		for _, x := range sinks {
			ids, refs := raw(x)
			out = append(out, ids...)
			names = append(names, refs...)
		}
		sinks = nil
		for _, name := range names {
			if done[name] {
				continue
			}
			done[name] = true
			ast.Inspect(fd.Body, func(n ast.Node) bool {
				as, ok := n.(*ast.AssignStmt)
				if !ok || len(as.Lhs) != 1 || len(as.Rhs) != 1 || exprText(as.Lhs[0]) != name {
					return true
				}
				switch r := as.Rhs[0].(type) {
				case *ast.BasicLit, *ast.BinaryExpr:
					sinks = append(sinks, r)
				case *ast.CallExpr:
					if fn, plain := r.Fun.(*ast.Ident); plain && fn.Name != "append" || exprText(r.Fun) == "fmt.Sprintf" {
						sinks = append(sinks, r)
					}
				}
				return true
			})
		}
	}
	return out
}

// rawIDs is where x names an id that no shownBy call, nor a warning helper
// (which shows it itself) or rawIDCallee, encloses, and the locals x names
// as text. A map index is a lookup and a comparison a test, not text.
func rawIDs(x ast.Expr) (ids []token.Pos, refs []string) {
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
			return !shownBy[name] && !warnHelper(name) && !rawIDCallee[name]
		case *ast.BinaryExpr:
			return n.Op == token.ADD // a comparison tests an id, it prints none
		case *ast.IndexExpr:
			i, r := rawIDs(n.X)
			ids, refs = append(ids, i...), append(refs, r...)
			return false
		case *ast.Ident:
			if n.Name == "id" || n.Name == "other" {
				ids = append(ids, n.Pos())
			} else {
				refs = append(refs, n.Name)
			}
		case *ast.SelectorExpr:
			if (n.Sel.Name == "id" || n.Sel.Name == "ID" || n.Sel.Name == "Bead") && !notBeadIDs[exprText(n)] {
				ids = append(ids, n.Pos())
			}
			return false // its X is not an id
		}
		return true
	})
	return ids, refs
}

// warnClosures is the names f gives func literals that append to a warnList
// or call warnTo, so their arguments are warning text.
func warnClosures(f *ast.File) map[string]bool {
	out := map[string]bool{}
	ast.Inspect(f, func(n ast.Node) bool {
		as, ok := n.(*ast.AssignStmt)
		if !ok || len(as.Lhs) != len(as.Rhs) {
			return true
		}
		for i, r := range as.Rhs {
			lit, ok := r.(*ast.FuncLit)
			name, isIdent := as.Lhs[i].(*ast.Ident)
			if !ok || !isIdent {
				continue
			}
			ast.Inspect(lit.Body, func(m ast.Node) bool {
				call, ok := m.(*ast.CallExpr)
				if !ok {
					return true
				}
				switch fn := call.Fun.(type) {
				case *ast.Ident:
					if fn.Name == "append" && len(call.Args) > 1 && warnList(call.Args[0]) {
						out[name.Name] = true
					}
				case *ast.SelectorExpr:
					if fn.Sel.Name == "warnTo" {
						out[name.Name] = true
					}
				}
				return true
			})
		}
		return true
	})
	return out
}

func exprText(x ast.Expr) string {
	switch x := x.(type) {
	case *ast.Ident:
		return x.Name
	case *ast.SelectorExpr:
		return exprText(x.X) + "." + x.Sel.Name
	case *ast.StarExpr:
		return "*" + exprText(x.X)
	}
	return ""
}

// A whole-repo touches: warning names a live claim from the ledger or a ref,
// whose id may fail lock.ValidateID, only in lock.ShowID's form.
func TestWholeRepoWarningShowsAnInvalidID(t *testing.T) {
	bad := "x-9;$(id)\\"
	ws := wholeRepoWarnings(map[string][]string{bad: {"."}, "x-1": {"."}}, []string{bad, "x-1"}, "claimed")
	if len(ws) != 2 || strings.Contains(ws[0], bad) || !strings.Contains(ws[0], lock.ShowID(bad)) || !strings.Contains(ws[1], "claimed x-1 covers") {
		t.Errorf("warnings = %q", ws)
	}
}

// The guard finds what it is meant to: each snippet names a raw id in warning
// text through one of its sinks, and the same snippet with the id shown
// passes.
func TestWarningIDGuardFindsRawIDs(t *testing.T) {
	for name, body := range map[string]string{
		"append":  `out.Warnings = append(out.Warnings, id+": not read")`,
		"errorf":  `return fmt.Errorf("%s: not read", id)`,
		"local":   `steps := "run bops release " + id; *warnings = append(*warnings, "held; "+steps)`,
		"next":    `out.Next = "keep " + h.id`,
		"closure": `warn := func(w string) { out.Warnings = append(out.Warnings, w) }; warn(c.ID + " left")`,
		"whyNot":  `c.WhyNot = append(c.WhyNot, fmt.Sprintf("claimed by %s", other))`,
	} {
		for _, shown := range []bool{false, true} {
			src := body
			if shown {
				for _, x := range []string{"h.id", "c.ID", "other", "id"} {
					if strings.Contains(src, x) {
						src = strings.Replace(src, x, "lock.ShowID("+x+")", 1)
						break
					}
				}
			}
			f, err := parser.ParseFile(token.NewFileSet(), "x.go", "package x\nfunc f() {\n"+src+"\n}\n", 0)
			if err != nil {
				t.Fatalf("%s: %v", name, err)
			}
			got := len(funcRawIDs(f.Decls[0].(*ast.FuncDecl), warnClosures(f)))
			if shown && got != 0 || !shown && got == 0 {
				t.Errorf("%s (shown %v): %d raw ids found", name, shown, got)
			}
		}
	}
	src := "package x\nfunc noteAdvice(id string) string { return \"run bops note \" + id }\n"
	f, err := parser.ParseFile(token.NewFileSet(), "x.go", src, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(funcRawIDs(f.Decls[0].(*ast.FuncDecl), nil)) == 0 {
		t.Error("an *Advice helper returning a raw id is not found")
	}
}
