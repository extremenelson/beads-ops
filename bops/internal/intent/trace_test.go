package intent_test

import (
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/extremenelson/beads-ops/bops/internal/intent"
	"github.com/extremenelson/beads-ops/bops/internal/lock"
)

// A claim under GIT_TRACE_CURL, against a local lock remote that rate-limits
// and sets a session cookie, keeps the cookie and git's trace lines out of
// the error a command prints and out of events.jsonl, and its Retry-After
// still sets retry_after.
func TestClaimKeepsGitsCurlTraceOutOfErrorAndEvents(t *testing.T) {
	const cookie = "_gitlab_session=c0ffee5ecret"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain")
		w.Header().Set("Set-Cookie", cookie+"; path=/; HttpOnly")
		w.Header().Set("Retry-After", "42")
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = io.WriteString(w, "Retry later\n")
	}))
	defer srv.Close()
	remote, bd := bareRemote(t), newBD()
	bd.add("x-1")
	url := srv.URL + "/o/r.git"
	bd.remotes = `[{"name":"origin","url":"git+` + url + `"}]`
	a := client(t, remote, "A", bd)
	git(t, a.dir, "remote", "set-url", "origin", url)
	t.Setenv("GIT_TRACE_CURL", "1")

	out, err := intent.Claim(bg, a.env, "x-1", false)
	// The traced Retry-After still reaches the claim's advice.
	if lock.CodeOf(err) != lock.CodeUnreachable || out == nil || out.Outcome != intent.OutcomeUnreachable || out.RetryAfter != 42 {
		t.Fatalf("%+v, %v", out, err)
	}
	files, _ := filepath.Glob(filepath.Join(os.Getenv("XDG_STATE_HOME"), "bops", "*", "events.jsonl"))
	var logged strings.Builder
	for _, f := range files {
		b, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		logged.Write(b)
	}
	if !strings.Contains(logged.String(), "returned error: 429") {
		t.Fatalf("no event logged the failure: %q", logged.String())
	}
	for name, text := range map[string]string{"error": lock.Scrub(err.Error()), "events.jsonl": logged.String()} {
		for _, bad := range []string{"c0ffee5ecret", "Recv header", "Send header", "== Info", "http.c:"} {
			if strings.Contains(text, bad) {
				t.Errorf("%q reached the %s: %q", bad, name, text)
			}
		}
	}
}

// A Dolt remote's reach error that opens with git's trace lines shows git's
// own first line, not an empty reason or the trace.
func TestStatusFetchErrorSkipsGitsTrace(t *testing.T) {
	remote, bd := bareRemote(t), newBD()
	bd.add("x-1")
	a := client(t, remote, "A", bd)
	bd.federation = []byte(`{"peers":[{"URL":"%URL%","Reachable":false,"ReachError":"18:58:47.444466 http.c:994              == Info: Trying 127.0.0.1...\n18:58:47.445349 http.c:953              <= Recv header: Set-Cookie: s=c0ffee5ecret\nfatal: unable to access 'https://h/r.git/': Could not resolve host: h\nhint: x","Status":{"LocalAhead":0,"LocalBehind":0,"Peer":"origin"}}],"pendingChanges":0}`)
	st, err := intent.Status(bg, a.env, intent.StatusOpts{})
	if err != nil {
		t.Fatal(err)
	}
	if st.LedgerPublish == nil || len(st.LedgerPublish.Remotes) != 1 {
		t.Fatalf("publish = %+v", st.LedgerPublish)
	}
	if got := st.LedgerPublish.Remotes[0].FetchError; got != "fatal: unable to access 'https://h/r.git/': Could not resolve host: h" {
		t.Errorf("fetch error %q", got)
	}
}
