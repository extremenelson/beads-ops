package intent_test

import (
	"errors"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/extremenelson/beads-ops/bops/internal/intent"
)

// credURL is a ledger remote that carries a token, as git+https remotes can.
const credURL = "git+https://ci-bot:s3cr3t-token@example.com/ledger.git"

// failWithCreds makes every bd call whose words start with one of prefixes
// fail with an error that quotes the credentialed remote URL.
func failWithCreds(bd *fakeBD, prefixes ...string) {
	bd.fail = func(args []string) error {
		call := strings.Join(args, " ")
		for _, p := range prefixes {
			if strings.HasPrefix(call, p) {
				return errors.New("bd " + call + ": exit status 1: could not reach " + credURL)
			}
		}
		return nil
	}
}

// noCreds fails t if any warning still carries the token, and requires that
// one warning starting with want shows the scrubbed URL in its place.
func noCreds(t *testing.T, warnings []string, want string) {
	t.Helper()
	for _, w := range warnings {
		if strings.Contains(w, "s3cr3t-token") || strings.Contains(w, "ci-bot") {
			t.Errorf("warning leaks the credential: %q", w)
		}
	}
	if !slices.ContainsFunc(warnings, func(w string) bool {
		return strings.Contains(w, want) && strings.Contains(w, "https://***@example.com/ledger.git")
	}) {
		t.Errorf("warnings = %q, want one with %q and the scrubbed URL", warnings, want)
	}
}

// A claim whose ledger push fails against a credentialed remote warns without
// the credential. With the lock off, a failed push is the claim's own
// warning, not ledger_pending for sync to finish.
func TestClaimLedgerWarningsScrubCredentials(t *testing.T) {
	bd := newBD()
	bd.add("x-1")
	bd.remotes = `[{"name":"origin","url":"` + credURL + `"}]`
	r := lockOffRig(t, "A", bd)
	failWithCreds(bd, "dolt pull", "dolt push")
	out, err := intent.Claim(bg, r.env, "x-1", false)
	if err != nil || out.Outcome != intent.OutcomeClaimed {
		t.Fatalf("claim: %+v, %v", out, err)
	}
	noCreds(t, out.Warnings, "ledger not pulled: ")
	noCreds(t, out.Warnings, "ledger not pushed: ")
}

// sync's per-hold warnings quote the failing bd call without the credential.
func TestSyncHoldWarningsScrubCredentials(t *testing.T) {
	remote, bd := bareRemote(t), newBD()
	bd.add("x-1")
	a := client(t, remote, "A", bd)
	mustClaim(t, a, "x-1")
	failWithCreds(bd, "show")
	s, err := intent.Sync(bg, a.env, true)
	if err != nil {
		t.Fatalf("sync: %+v, %v", s, err)
	}
	noCreds(t, s.Warnings, "x-1: ledger display pending: ")
}

// Every error text bops prints, returns to an MCP client or logs goes through
// lock.Scrub, since a bd or git error can carry a credentialed remote URL. This
// parses every non-test source file under bops/ and fails on an err.Error()
// call, or an error-named value formatted with fmt.Sprint*, that no Scrub call
// encloses. Exempt: Error methods themselves, a strings test that only reads
// the text (Contains, HasPrefix, HasSuffix, EqualFold), isLockError (it
// lowercases the text to test it), and the MCP server's JSON-RPC errors, which
// quote the client's own request. Errors printed to stderr are not checked:
// they are usage and file errors, and serve-mcp scrubs a tool's stderr.
func TestErrorTextIsScrubbed(t *testing.T) {
	exemptFiles := map[string]bool{filepath.Join("internal", "mcp", "server.go"): true}
	classifiers := map[string]bool{"Contains": true, "HasPrefix": true, "HasSuffix": true, "EqualFold": true}
	exemptFuncs := map[string]bool{"isLockError": true}
	root := filepath.Join("..", "..")
	fset := token.NewFileSet()
	err := filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return err
		}
		rel, _ := filepath.Rel(root, path)
		if exemptFiles[rel] {
			return nil
		}
		f, err := parser.ParseFile(fset, path, nil, 0)
		if err != nil {
			return err
		}
		var stack []ast.Node
		ast.Inspect(f, func(n ast.Node) bool {
			if n == nil {
				stack = stack[:len(stack)-1]
				return true
			}
			if fd, ok := n.(*ast.FuncDecl); ok && (fd.Recv != nil && fd.Name.Name == "Error" || exemptFuncs[fd.Name.Name]) {
				return false // no children visited, so no f(nil) to pop
			}
			defer func() { stack = append(stack, n) }()
			call, ok := n.(*ast.CallExpr)
			if !ok {
				return true
			}
			var what string
			switch fn := call.Fun.(type) {
			case *ast.SelectorExpr:
				if fn.Sel.Name == "Error" && len(call.Args) == 0 {
					what = "err.Error()"
				} else if pkg, ok := fn.X.(*ast.Ident); ok && pkg.Name == "fmt" && strings.HasPrefix(fn.Sel.Name, "Sprint") {
					for _, a := range call.Args {
						if id, ok := a.(*ast.Ident); ok && (id.Name == "err" || strings.HasSuffix(id.Name, "Err")) {
							what = "fmt." + fn.Sel.Name + " of " + id.Name
						}
					}
				}
			}
			if what == "" || scrubbed(stack, classifiers) {
				return true
			}
			t.Errorf("%s: %s is not passed through lock.Scrub", fset.Position(call.Pos()), what)
			return true
		})
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

// scrubbed reports whether a call inside stack (outermost first) is to Scrub,
// or the innermost enclosing call is a classifier that only tests the text.
func scrubbed(stack []ast.Node, classifiers map[string]bool) bool {
	first := true
	for i := len(stack) - 1; i >= 0; i-- {
		call, ok := stack[i].(*ast.CallExpr)
		if !ok {
			continue
		}
		var name string
		switch fn := call.Fun.(type) {
		case *ast.Ident:
			name = fn.Name
		case *ast.SelectorExpr:
			name = fn.Sel.Name
			if pkg, ok := fn.X.(*ast.Ident); ok && pkg.Name == "strings" && first && classifiers[name] {
				return true
			}
		}
		if name == "Scrub" {
			return true
		}
		first = false
	}
	return false
}
