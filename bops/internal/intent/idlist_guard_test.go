package intent

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"strings"
	"testing"
)

// A result's top-level list of bead ids must be an IDList (or an OnlyList of
// --only entries), so the text output shows each id through lock.ShowID; a
// []string list is cleaned only. Every exported []string field of a *Out type
// is free text named here, or fails.
func TestOutIDListsAreIDList(t *testing.T) {
	text := map[string]bool{"warnings": true}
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
		ast.Inspect(f, func(n ast.Node) bool {
			ts, ok := n.(*ast.TypeSpec)
			if !ok || !strings.HasSuffix(ts.Name.Name, "Out") {
				return true
			}
			st, ok := ts.Type.(*ast.StructType)
			if !ok {
				return true
			}
			for _, fd := range st.Fields.List {
				arr, ok := fd.Type.(*ast.ArrayType)
				if !ok || arr.Len != nil {
					continue
				}
				if id, ok := arr.Elt.(*ast.Ident); !ok || id.Name != "string" {
					continue
				}
				name := ""
				if fd.Tag != nil {
					_, rest, _ := strings.Cut(strings.Trim(fd.Tag.Value, "`"), `json:"`)
					name, _, _ = strings.Cut(rest, `"`)
					name, _, _ = strings.Cut(name, ",")
				}
				for _, fn := range fd.Names {
					key := name
					if key == "" { // encoding/json uses the field's name
						key = fn.Name
					}
					if fn.IsExported() && key != "-" && !text[key] {
						t.Errorf("%s: %s.%s is []string: make it IDList or OnlyList, or name it here as free text", fset.Position(fd.Pos()), ts.Name.Name, key)
					}
				}
			}
			return true
		})
	}
}
