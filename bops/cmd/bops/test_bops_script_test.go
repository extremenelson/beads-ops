package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// runTestBops copies scripts/test-bops.sh beside a scratch bops module whose
// internal/intent holds the given test file, runs it with 3 processes, and
// returns its output and whether it passed.
func runTestBops(t *testing.T, intentTests string, args ...string) (string, bool) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("test-bops.sh is a bash script")
	}
	script, err := os.ReadFile("../../../scripts/test-bops.sh")
	if err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	for name, text := range map[string]string{
		"scripts/test-bops.sh":                string(script),
		"bops/go.mod":                         "module example.test/bops\n\ngo 1.21\n",
		"bops/internal/intent/intent_test.go": intentTests,
		"bops/other/other_test.go":            "package other\n\nimport \"testing\"\n\nfunc TestOther(t *testing.T) {}\n",
	} {
		p := filepath.Join(root, name)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(text), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	cmd := exec.Command("bash", append([]string{filepath.Join(root, "scripts/test-bops.sh")}, args...)...)
	cmd.Env = append(os.Environ(), "BOPS_TEST_SHARDS=3")
	out, err := cmd.CombinedOutput()
	return string(out), err == nil
}

const fiveIntentTests = `package intent

import "testing"

func TestA(t *testing.T) {}
func TestB(t *testing.T) { t.Run("sub", func(t *testing.T) {}) }
func TestC(t *testing.T) { t.Skip("skipped") }
func TestD(t *testing.T) {}
func TestE(t *testing.T) {}
`

func TestTestBopsRunsEveryTestOnce(t *testing.T) {
	out, ok := runTestBops(t, fiveIntentTests, "-v")
	if !ok || !strings.Contains(out, "5 of 5 tests reported, 3 processes") {
		t.Fatalf("ok=%v\n%s", ok, out)
	}
	for _, name := range []string{"PASS: TestA", "PASS: TestB", "SKIP: TestC", "PASS: TestD", "PASS: TestE", "PASS: TestOther"} {
		if n := strings.Count("\n"+out, "\n--- "+name+" "); n != 1 {
			t.Errorf("%d result lines for %s, want 1\n%s", n, name, out)
		}
	}
}

func TestTestBopsFailsAndShowsOnlyTheFailingTest(t *testing.T) {
	out, ok := runTestBops(t, strings.Replace(fiveIntentTests, "func TestD(t *testing.T) {}",
		`func TestD(t *testing.T) { t.Error("broken here") }`, 1))
	if ok || !strings.Contains(out, "broken here") || !strings.Contains(out, "--- FAIL: TestD") {
		t.Fatalf("ok=%v\n%s", ok, out)
	}
	if strings.Contains(out, "=== RUN   TestA") {
		t.Errorf("a passing test's output is shown\n%s", out)
	}
}

// A process that exits 0 before running its tests must not read as a pass.
func TestTestBopsFailsWhenATestReportsNoResult(t *testing.T) {
	out, ok := runTestBops(t, strings.Replace(fiveIntentTests, "import \"testing\"",
		"import (\n\t\"os\"\n\t\"testing\"\n)", 1)+"\nfunc TestQuits(t *testing.T) { os.Exit(0) }\n"+
		"\nfunc TestMain(m *testing.M) {\n\tif os.Args[1] != \"-test.list\" {\n\t\tos.Exit(0)\n\t}\n\tos.Exit(m.Run())\n}\n")
	if ok || !strings.Contains(out, "< TestQuits") || !strings.Contains(out, "0 of 6 tests reported") {
		t.Fatalf("ok=%v\n%s", ok, out)
	}
}

func TestTestBopsFailsWhenAnotherPackageFails(t *testing.T) {
	out, ok := runTestBops(t, fiveIntentTests, "./internal/intent", "./missing")
	if ok {
		t.Fatalf("a missing package passed\n%s", out)
	}
}
