package bdx

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// fakeBD writes a stand-in for bd that asks git, as bd's own git children
// would, whether automatic maintenance may detach.
func fakeBD(t *testing.T) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "bd")
	script := "#!/bin/sh\ngit config --get maintenance.autoDetach\ngit config --get gc.autoDetach\n"
	if err := os.WriteFile(p, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return p
}

// A detached `git repack -d` in Dolt's git remote cache can delete a pack
// while the next bd command reads it (bops-3tm). Every bd call must keep
// git's automatic maintenance in the foreground.
func TestExecKeepsGitMaintenanceInTheForeground(t *testing.T) {
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	t.Setenv("GIT_CONFIG_COUNT", "")
	out, err := Exec{Bin: fakeBD(t)}.Run(context.Background())
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	if got := strings.Fields(string(out)); !slices.Equal(got, []string{"false", "false"}) {
		t.Fatalf("maintenance.autoDetach, gc.autoDetach seen by bd's git = %q, want false, false", got)
	}
}

// The caller's own GIT_CONFIG_* entries survive; ours are appended after them.
func TestExecKeepsTheCallersGitConfigEntries(t *testing.T) {
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	t.Setenv("GIT_CONFIG_COUNT", "1")
	t.Setenv("GIT_CONFIG_KEY_0", "user.name")
	t.Setenv("GIT_CONFIG_VALUE_0", "caller")
	p := filepath.Join(t.TempDir(), "bd")
	script := "#!/bin/sh\ngit config --get user.name\ngit config --get maintenance.autoDetach\n"
	if err := os.WriteFile(p, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	out, err := Exec{Bin: p}.Run(context.Background())
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	if got := strings.Fields(string(out)); !slices.Equal(got, []string{"caller", "false"}) {
		t.Fatalf("got %q, want the caller's user.name and maintenance.autoDetach=false", got)
	}
}

func TestGitEnv(t *testing.T) {
	cases := []struct {
		name string
		in   []string
		want []string // entries that must be present
		not  []string // entries that must be absent
	}{
		{
			name: "no existing entries",
			in:   []string{"PATH=/bin"},
			want: []string{"PATH=/bin", "GIT_CONFIG_COUNT=2", "GIT_CONFIG_KEY_0=maintenance.autoDetach", "GIT_CONFIG_VALUE_0=false", "GIT_CONFIG_KEY_1=gc.autoDetach", "GIT_CONFIG_VALUE_1=false"},
		},
		{
			name: "appends after the caller's entries",
			in:   []string{"GIT_CONFIG_COUNT=1", "GIT_CONFIG_KEY_0=user.name", "GIT_CONFIG_VALUE_0=x"},
			want: []string{"GIT_CONFIG_COUNT=3", "GIT_CONFIG_KEY_0=user.name", "GIT_CONFIG_VALUE_0=x", "GIT_CONFIG_KEY_1=maintenance.autoDetach", "GIT_CONFIG_KEY_2=gc.autoDetach"},
			not:  []string{"GIT_CONFIG_COUNT=1"},
		},
		{
			name: "an empty count is no entries",
			in:   []string{"GIT_CONFIG_COUNT="},
			want: []string{"GIT_CONFIG_COUNT=2", "GIT_CONFIG_KEY_0=maintenance.autoDetach"},
			not:  []string{"GIT_CONFIG_COUNT="},
		},
		{
			name: "an unreadable count is left for git to report",
			in:   []string{"GIT_CONFIG_COUNT=lots"},
			want: []string{"GIT_CONFIG_COUNT=lots"},
			not:  []string{"GIT_CONFIG_KEY_0=maintenance.autoDetach"},
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := GitEnv(c.in)
			for _, w := range c.want {
				if !slices.Contains(got, w) {
					t.Errorf("missing %q in %q", w, got)
				}
			}
			for _, n := range c.not {
				if slices.Contains(got, n) {
					t.Errorf("unexpected %q in %q", n, got)
				}
			}
		})
	}
}

// Exec hands callers bd's raw-mode payload when bd prints the JSON envelope
// (BD_JSON_ENVELOPE=1, bd 2.0's default), and finds the error inside it.
func TestExecUnwrapsTheJSONEnvelope(t *testing.T) {
	p := filepath.Join(t.TempDir(), "bd")
	script := `#!/bin/sh
if [ "$1" = fail ]; then
  printf '{"data":{"error":"no issues found","hint":"try bd history"},"schema_version":1}\n'
  exit 1
fi
printf '{"data":[{"text":"a note"}],"schema_version":1}\n'
`
	if err := os.WriteFile(p, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	out, err := Exec{Bin: p}.Run(context.Background(), "comments", "fx-1", "--json")
	if err != nil || string(out) != `[{"text":"a note"}]` {
		t.Fatalf("out %q, err %v", out, err)
	}
	_, err = Exec{Bin: p}.Run(context.Background(), "fail")
	if err == nil || !strings.Contains(err.Error(), "no issues found (try bd history)") {
		t.Fatalf("err = %v", err)
	}
}

// bd's stderr can carry a git server's remote: lines: its control sequences
// and URL credentials stay out of the error bops wraps around it.
func TestExecScrubsBDsStderr(t *testing.T) {
	p := filepath.Join(t.TempDir(), "bd")
	script := "#!/bin/sh\nprintf 'remote: \\033[31mERROR\\033[m \\033]0;t\\007x https://u:tok@h/r\\n' >&2\nexit 1\n"
	if err := os.WriteFile(p, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	_, err := Exec{Bin: p}.Run(context.Background(), "sync")
	if err == nil || !strings.HasSuffix(err.Error(), ": remote: ERROR x https://***@h/r") {
		t.Fatalf("err = %q", err)
	}
}

// bd can print a notice on stderr before the reason it failed, and a caller
// that shows one line shows the first: the reason comes first (bops-ism9).
func TestExecReportsTheReasonNotTheNoticeBeforeIt(t *testing.T) {
	const notice = "Smart gate (BD_SMART_GATE): auto-applying 8 pending migrations. Run `bd dolt push` after.\n"
	const perms = "Warning: /r/.beads has permissions 0755 (recommended: 0700). Run: chmod 700 /r/.beads\n"
	for name, tc := range map[string]struct{ stderr, want string }{
		"json":          {notice + "{\n  \"error\": \"database schema is at v66\",\n  \"hint\": \"ask the operator\"\n}\n", "database schema is at v66 (ask the operator)"},
		"json envelope": {notice + `{"data":{"error":"schema v66"},"schema_version":1}`, "schema v66"},
		"other notice":  {"warning: something\n{\"error\": \"no such bead\"}", "no such bead"},
		"text":          {notice + "This database is at schema v66.\nTo upgrade: bd migrate schema\n", "This database is at schema v66.\nTo upgrade: bd migrate schema"},
		"notice alone":  {notice, strings.TrimSpace(notice)},
		"permissions":   {perms + perms + "schema version mismatch: database is at v75\n", "schema version mismatch: database is at v75"},
		"both notices":  {perms + notice + "This database is at schema v66.\n", "This database is at schema v66."},
		"other warning": {perms + "Warning: refusing to migrate\n  adopt the remote's\n", "Warning: refusing to migrate\n  adopt the remote's"},
		"brace in text": {"Error: bad\n{not json\n", "Error: bad\n{not json"},
	} {
		dir := t.TempDir()
		if err := os.WriteFile(filepath.Join(dir, "err"), []byte(tc.stderr), 0o644); err != nil {
			t.Fatal(err)
		}
		p := filepath.Join(dir, "bd")
		if err := os.WriteFile(p, []byte("#!/bin/sh\ncat '"+dir+"/err' >&2\nexit 1\n"), 0o755); err != nil {
			t.Fatal(err)
		}
		_, err := Exec{Bin: p}.Run(context.Background(), "list")
		if err == nil || err.Error() != "bd list: exit status 1: "+tc.want {
			t.Errorf("%s: err = %q, want %q", name, err, tc.want)
		}
	}
}
