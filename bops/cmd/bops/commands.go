package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"reflect"
	"slices"
	"sort"
	"strings"
	"text/tabwriter"
	"time"
	"unicode"

	"github.com/extremenelson/beads-ops/bops/internal/bdx"
	"github.com/extremenelson/beads-ops/bops/internal/config"
	"github.com/extremenelson/beads-ops/bops/internal/forge"
	"github.com/extremenelson/beads-ops/bops/internal/intent"
	"github.com/extremenelson/beads-ops/bops/internal/ledger"
	"github.com/extremenelson/beads-ops/bops/internal/lock"
	"github.com/extremenelson/beads-ops/bops/internal/manifest"
	"github.com/extremenelson/beads-ops/bops/internal/runstate"
)

// envelope is the common result wrapper (SPEC §4).
type envelope struct {
	Contract int    `json:"contract"`
	Command  string `json:"command"`
	OK       bool   `json:"ok"`
	Error    string `json:"error,omitempty"`
	Code     string `json:"code,omitempty"`
}

// verdict is a result that can be a successful run with a negative answer.
type verdict interface{ Negative() bool }

// emit writes the result in JSON or key=value form and picks the exit code:
// nil → 0; a negative verdict → 3 with ok:false; any error → 1.
func emit(m *manifest.Manifest, cmd string, asJSON bool, result any, err error, stdout, stderr *os.File) int {
	env, negative := wrap(m, cmd, result, err, stderr)
	if asJSON {
		merged := document(env, result)
		enc := json.NewEncoder(stdout)
		enc.SetIndent("", "  ")
		_ = enc.Encode(merged)
	} else {
		fmt.Fprintf(stdout, "ok=%t\n", env.OK)
		extra := slices.Clone(pushWarnings)
		if interrupted() {
			extra = append(extra, interruptWarning)
		}
		if result != nil && !reflect.ValueOf(result).IsNil() {
			printKV(stdout, result, extra...)
		} else {
			for _, w := range extra {
				fmt.Fprintln(stderr, "warning:", oneLine(w))
			}
		}
	}
	switch {
	case err != nil:
		return exitCantRun
	case negative:
		return exitNegative
	}
	return exitVerdict
}

// wrap builds the envelope for a result and reports a failed run on stderr.
func wrap(m *manifest.Manifest, cmd string, result any, err error, stderr io.Writer) (envelope, bool) {
	negative := false
	if v, ok := result.(verdict); ok && err == nil {
		negative = v.Negative()
	}
	env := envelope{Contract: m.Contract, Command: cmd, OK: err == nil && !negative}
	if err != nil {
		env.Error = lock.Scrub(err.Error())
		env.Code = lock.CodeOf(err)
		fmt.Fprintf(stderr, "bops %s: %s (did NOT run to completion)\n", cmd, oneLine(env.Error))
	}
	return env, negative
}

// document merges the envelope and the result into one JSON object.
func document(env envelope, result any) map[string]any {
	merged := map[string]any{}
	eb, _ := json.Marshal(env)
	_ = json.Unmarshal(eb, &merged)
	if result != nil && !reflect.ValueOf(result).IsNil() {
		rb, _ := json.Marshal(result)
		_ = json.Unmarshal(rb, &merged)
	}
	extra := append(slices.Clone(gateWarnings), pushWarnings...)
	if interrupted() {
		extra = append(extra, interruptWarning)
	}
	if len(extra) > 0 {
		ws, _ := merged["warnings"].([]any)
		for _, w := range extra {
			ws = append(ws, w)
		}
		merged["warnings"] = ws
	}
	return merged
}

// signalled is done once a signal has asked this command to stop. runIn sets
// it for each command; unlike a command's ctx it has no deadline.
var signalled = context.Background()

// interrupted reports whether a signal has asked this command to stop.
var interrupted = func() bool { return signalled.Err() != nil }

// stdinUntilSignal is os.Stdin, except that a read ends with the signal's
// error once a signal asks the command to stop, so a command reading a pipe
// that never closes still stops.
func stdinUntilSignal() io.Reader { return untilDone{signalled, os.Stdin} }

type untilDone struct {
	ctx context.Context
	r   io.Reader
}

func (u untilDone) Read(p []byte) (int, error) {
	if err := u.ctx.Err(); err != nil {
		return 0, err
	}
	type result struct {
		n   int
		err error
	}
	buf := make([]byte, len(p))
	got := make(chan result, 1)
	go func() { n, err := u.r.Read(buf); got <- result{n, err} }()
	select {
	case <-u.ctx.Done():
		return 0, u.ctx.Err()
	case x := <-got:
		return copy(p, buf[:x.n]), x.err
	}
}

// interruptWarning ends the document of a command a signal cut short. The
// command's own warnings put what it did not reach down to its time running
// out, which a signal looks like from inside.
const interruptWarning = "stopped early by a signal (SIGINT, SIGTERM or SIGHUP): what it did not reach, including anything a warning puts down to the command's time running out, was cut short by the signal; run the command again"

// pushWarnings are added to this command's document by its ledger pushes
// (at most one auto-commit warning per command) and by a release finished
// without a result of its own that reopened a bead: the Env newEnv makes
// passes them here (Env.PushWarn). run resets it for each command.
var pushWarnings []string

// emitHook writes a SessionStart document as Claude Code hook output: the
// harness parses JSON on stdout as hook control and injects only
// hookSpecificOutput.additionalContext, so bare JSON reaches the model as
// nothing. The context is the document without prime, as indented JSON, then
// the prime text verbatim, which is markdown and reads badly as an escaped
// string. It always exits 0, because Claude Code ignores stdout on any other
// exit code; a failed sync shows as ok:false inside the context instead.
// The context is text an agent reads and may paste into a shell, so its id
// lists show ids as the terminal output does (showHookIDs); --json is the
// document unchanged.
func emitHook(m *manifest.Manifest, cmd, event string, result any, err error, stdout, stderr io.Writer) int {
	env, _ := wrap(m, cmd, result, err, stderr)
	doc := document(env, result)
	showHookIDs(doc, result)
	prime, _ := doc["prime"].(string)
	delete(doc, "prime")
	b, _ := json.MarshalIndent(doc, "", "  ")
	text := "bops " + cmd + ":\n" + string(b)
	if prime != "" {
		text += "\n\n" + prime
	}
	out := map[string]any{"hookSpecificOutput": map[string]any{"hookEventName": event, "additionalContext": text}}
	_ = json.NewEncoder(stdout).Encode(out)
	return exitVerdict
}

// showHookIDs rewrites doc's id lists in place as printKV prints them: each
// entry of result's intent.IDList and intent.OnlyList fields through
// idListKeys, and the id of each object in a top-level list through
// lock.ShowID, so an id that fails lock.ValidateID reaches an agent's context
// only in ShowID's form, which holds no shell metacharacter. A raw id that
// already looks like that form is escaped again, as printKV does outside
// invalid_ids, so it cannot pass for another id's shown form. Free text
// (warnings, prime) is not rewritten.
func showHookIDs(doc map[string]any, result any) {
	idLists := idListKeys(result)
	for k, v := range doc {
		x, ok := v.([]any)
		if !ok {
			continue
		}
		for i, e := range x {
			switch e := e.(type) {
			case string:
				if show := idLists[k]; show != nil {
					x[i] = show(e)
				}
			case map[string]any:
				if id, ok := e["id"].(string); ok {
					e["id"] = lock.ShowID(id)
				}
			}
		}
	}
}

// printKV flattens a result one level: scalars as key=value, slices as
// key=comma-list (ids when elements are objects with an id), objects skipped.
// List items pass through cleanText, and a warning's lines are joined with
// one space first, so multi-line command output stays on its key's line.
// An id that is not a valid bead id prints as lock.ShowID shows it, so the
// list, which has the --only shape, never offers it to paste: an object's
// id, each entry of an intent.IDList field, and each entry of an
// intent.OnlyList field (intent.ShowOnlyEntry, keeping <id>@<sha>). Reap's
// would_release and gc's would_delete list each entry's only (reap's pins
// the holder), or, for a gc --ref-sha entry, its sha, and leave out an entry
// with neither: reapDetails and gcDetails name it. extra are warnings the
// command added outside the result (a ledger push's), listed after the
// result's own.
func printKV(w *os.File, v any, extra ...string) {
	onlyList := ""
	switch v.(type) {
	case *intent.ReapOut:
		onlyList = "would_release"
	case *intent.GCOut:
		onlyList = "would_delete"
	}
	idLists := idListKeys(v)
	b, _ := json.Marshal(v)
	var m map[string]any
	_ = json.Unmarshal(b, &m)
	if _, ok := v.(*intent.HistoryOut); ok {
		delete(m, "events") // one id per event says nothing: historyTable prints them
	}
	if len(extra) > 0 {
		if m == nil { // a result that is not a JSON object
			m = map[string]any{}
		}
		ws, _ := m["warnings"].([]any)
		for _, x := range extra {
			ws = append(ws, x)
		}
		m["warnings"] = ws
	}
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		switch x := m[k].(type) {
		case []any: // items are cleaned: ids from ref names and warnings from command output can hold line breaks

			var parts []string
			for _, e := range x {
				if o, ok := e.(map[string]any); ok {
					if id, ok := o["id"].(string); ok {
						if k == onlyList {
							only, _ := o["only"].(string)
							if sha, _ := o["sha"].(string); only == "" && lock.FullSHA(sha) {
								only = sha // a gc --ref-sha entry: its --ref-sha entry
							}
							if only != "" {
								parts = append(parts, only)
							}
							continue
						}
						if (k == "invalid_ids" || o["why"] == intent.GCInvalid) && lock.IsShownID(id) { // already lock.ShowID's form
							parts = append(parts, id)
							continue
						}
						parts = append(parts, lock.ShowID(id))
						continue
					}
				}
				if s, ok := e.(string); ok && idLists[k] != nil {
					parts = append(parts, idLists[k](s))
					continue
				}
				text := fmt.Sprint(e)
				if k == "warnings" { // free text, often git or bd stderr: its lines become one
					text = flattenLines(text)
				}
				parts = append(parts, cleanText(text))
			}
			fmt.Fprintf(w, "%s=%s\n", k, strings.Join(parts, ","))
		case map[string]any:
			// nested objects only in JSON mode
		case string: // free text too (reason, detail): it cannot forge a line or hide text
			fmt.Fprintf(w, "%s=%s\n", k, cleanText(flattenLines(x)))
		default:
			fmt.Fprintf(w, "%s=%v\n", k, x)
		}
	}
}

// idListKeys maps the JSON key of each of v's intent.IDList and
// intent.OnlyList fields to how the text output shows one entry; v is a
// struct or a pointer to one, and an untagged embedded struct's fields count,
// as encoding/json promotes them to the top level.
func idListKeys(v any) map[string]func(string) string {
	keys := map[string]func(string) string{}
	addIDListKeys(reflect.TypeOf(v), keys)
	return keys
}

func addIDListKeys(t reflect.Type, keys map[string]func(string) string) {
	for t != nil && t.Kind() == reflect.Pointer {
		t = t.Elem()
	}
	if t == nil || t.Kind() != reflect.Struct {
		return
	}
	for i := range t.NumField() {
		f := t.Field(i)
		name, _, _ := strings.Cut(f.Tag.Get("json"), ",")
		if name == "-" {
			continue
		}
		if f.Anonymous && name == "" {
			addIDListKeys(f.Type, keys)
			continue
		}
		if !f.IsExported() {
			continue
		}
		if name == "" {
			name = f.Name
		}
		switch f.Type {
		case reflect.TypeFor[intent.IDList]():
			keys[name] = lock.ShowID
		case reflect.TypeFor[intent.OnlyList]():
			keys[name] = intent.ShowOnlyEntry
		}
	}
}

// flagSetMade sees each command's FlagSet as it is made. The flags are defined
// before any parse, so a test that runs a command with -h can read every flag
// it takes and compare them with the manifest.
var flagSetMade = func(*flag.FlagSet) {}

func newFlagSet(name string, stderr io.Writer) *flag.FlagSet {
	fs := flag.NewFlagSet(name, flag.ContinueOnError)
	fs.SetOutput(stderr)
	flagSetMade(fs)
	return fs
}

// parseAnyOrder lets flags appear before or after the bead id. The flag
// package alone stops at the first non-flag argument.
func parseAnyOrder(fs *flag.FlagSet, args []string) error {
	positional := []string{}
	for {
		if err := fs.Parse(args); err != nil {
			return err
		}
		if fs.NArg() == 0 {
			break
		}
		positional = append(positional, fs.Arg(0))
		args = fs.Args()[1:]
	}
	return fs.Parse(append([]string{"--"}, positional...))
}

// commandName is the command run is serving, for what an Env records.
var commandName string

func newEnv(mode runstate.Mode) (*intent.Env, *runstate.Store, error) {
	root, err := os.Getwd()
	if err != nil {
		return nil, nil, err
	}
	if belowMinBops && mode == runstate.Read {
		mode = runstate.ReadOnly
	}
	store, err := runstate.Open(root, mode)
	if err != nil {
		return nil, nil, fmt.Errorf("run state: %w", err)
	}
	store.Warn = func(w string) { // Holds' warning that git worktree list failed
		if !slices.Contains(pushWarnings, w) {
			addPushWarning(w)
		}
	}
	for _, k := range store.MisreadKeys() { // an older bops's key under a "#run=" root: reported, never changed (bops-08bl)
		if w := k.Warning(); !slices.Contains(pushWarnings, w) { // a command that opens run state twice reports once
			addPushWarning(w)
		}
	}
	cfg, err := configAt(store.Worktree()) // flags override it per command
	if err != nil {
		store.Close()
		return nil, nil, err
	}
	run := store.Run()
	if cfg.Pool != "" {
		run.Pool = cfg.Pool
	}
	if cfg.Caps != nil {
		run.Caps = cfg.Caps
	}
	l := &lock.Lock{Git: lock.Exec{Dir: root}, Journal: store, Run: run.ID, Actor: run.Actor, Machine: run.Machine, Remote: cfg.LockRemote}
	return &intent.Env{BD: bdx.Exec{}, Run: run, BDActor: runstate.BDActor, Store: store, Lock: l, LockOff: cfg.LockOff(), StaleAfter: cfg.StaleAfter(), HoldFor: cfg.HoldFor(), BlockingLabels: cfg.BlockingLabels, BeadWait: beadWait, Command: commandName, PushWarn: addPushWarning}, store, nil
}

// addPushWarning keeps a warning a ledger push of this command found for
// its document.
func addPushWarning(w string) { pushWarnings = append(pushWarnings, w) }

// beadWait is how long a command waits for a bead another bops process on
// this machine is working on. It is well inside every command's budget.
const beadWait = 10 * time.Second

func cmdNext(ctx context.Context, m *manifest.Manifest, args []string, asJSON bool, stdout, stderr *os.File) int {
	fs := newFlagSet("next", stderr)
	n := fs.Int("n", 3, "candidates to return")
	inc := fs.Bool("include-unworkable", false, "also return excluded candidates with why_not")
	avoid := fs.Bool("avoid-conflicts", false, "exclude candidates whose touches: paths overlap a live claim's or an earlier candidate's")
	pendingFlag := fs.String("pending", "", "with --avoid-conflicts: comma-separated bead ids dispatched but not yet claimed, screened as live claims")
	pool := fs.String("pool", "", "serve only pool:<pool>")
	caps := fs.String("caps", "", "comma-separated capabilities this run offers")
	fs.Bool("json", false, "")
	err := fs.Parse(args)
	// An empty --pending (nothing dispatched yet, a binding's empty list)
	// means none.
	pending, _ := idsFlag(fs, "pending", *pendingFlag)
	var bad error // --pending's own misuse; the flag set reports a parse error itself
	if len(pending) > 0 && !*avoid {
		bad = errors.New("--pending needs --avoid-conflicts")
	}
	for _, id := range pending {
		if bad == nil {
			bad = lock.ValidateID(id)
		}
	}
	if err != nil || bad != nil || fs.NArg() != 0 {
		if err == nil && bad != nil {
			fmt.Fprintln(stderr, "bops next:", errLine(bad))
		}
		fmt.Fprintln(stderr, "usage: bops next [--n 3] [--pool <name>] [--caps a,b] [--include-unworkable] [--avoid-conflicts [--pending <id>,<id>]]")
		return exitUsage
	}
	env, store, err := newEnv(runstate.Read)
	if err != nil {
		return emit(m, "next", asJSON, nil, err, stdout, stderr)
	}
	defer store.Close()
	if *pool != "" {
		env.Run.Pool = *pool
	}
	if *caps != "" {
		env.Run.Caps = strings.Split(*caps, ",")
	}
	out, err := intent.Next(ctx, env, intent.NextOpts{N: *n, IncludeUnworkable: *inc, AvoidConflicts: *avoid, Pending: pending})
	return emit(m, "next", asJSON, out, err, stdout, stderr)
}

func cmdClaim(ctx context.Context, m *manifest.Manifest, args []string, asJSON bool, stdout, stderr *os.File) int {
	fs := newFlagSet("claim", stderr)
	force := fs.Bool("force", false, "take over an expired claim or an orphan")
	resume := fs.Bool("resume", false, "take back a landing bead for PR rework")
	next := fs.Bool("next", false, "claim a free bead from next, its equal-ranked beads rotated per run")
	avoid := fs.Bool("avoid-conflicts", false, "screen --next's candidates and the next_candidate hint against live claims' touches: paths; once a claim succeeds, warn on each live claim it overlaps (never refuses)")
	fs.Bool("json", false, "")
	err := parseAnyOrder(fs, args)
	if err == nil && *next && (fs.NArg() != 0 || *force || *resume) {
		err = errors.New("--next takes no id, --force or --resume")
	}
	if err != nil || (!*next && fs.NArg() != 1) || (*force && *resume) || (*resume && *avoid) {
		fmt.Fprintln(stderr, "usage: bops claim <id> [--force | --resume] [--avoid-conflicts, not with --resume] | bops claim --next [--avoid-conflicts]")
		return exitUsage
	}
	env, store, err := newEnv(runstate.Read)
	if err != nil {
		return emit(m, "claim", asJSON, nil, err, stdout, stderr)
	}
	defer store.Close()
	env.AvoidConflicts = *avoid
	var out *intent.ClaimOut
	switch {
	case *next:
		out, err = intent.ClaimNext(ctx, env)
	case *resume:
		out, err = intent.ClaimResume(ctx, env, fs.Arg(0))
	default:
		out, err = intent.Claim(ctx, env, fs.Arg(0), *force)
	}
	code := emit(m, "claim", asJSON, out, err, stdout, stderr)
	if !asJSON && out != nil {
		previousDetails(stdout, out.Previous)
	}
	return code
}

// previousDetails prints the previous attempt of a forced claim, which
// printKV skips as a nested object. Its text comes from the ledger.
func previousDetails(w io.Writer, p *intent.Previous) {
	if p == nil {
		return
	}
	line := func(s string) string { return cleanText(orDashText(strings.Join(strings.Fields(s), " "))) }
	// The holder, its runs, the branch and the merge request print in a form no shell acts on.
	fmt.Fprintf(w, "previous_holder=%s (run %s, idle %dm)\n", orDashText(intent.ShowActor(p.Actor)), orDashText(intent.ShowRun(p.Run)), p.AgeMinutes)
	fmt.Fprintf(w, "previous_last_note=%s\n", line(p.LastNote))
	if p.NoteRun != "" && p.NoteRun != p.Run {
		fmt.Fprintf(w, "previous_note_run=%s\n", intent.ShowRun(p.NoteRun))
	}
	fmt.Fprintf(w, "previous_branch=%s\n", orDashText(intent.ShowBranch(p.Branch)))
	fmt.Fprintf(w, "previous_mr=%s\n", orDashText(intent.ShowRef(p.MR)))
}

// noteText reads the note body. It is never taken from an argument.
func noteText(file string, stdin io.Reader, stdinIsTerminal bool) (string, error) {
	if file != "" {
		b, err := os.ReadFile(file)
		return string(b), err
	}
	if stdinIsTerminal {
		return "", errors.New("no note text: pipe it to stdin or use --file")
	}
	b, err := io.ReadAll(stdin)
	return string(b), err
}

// opIDUsage describes --op-id on note, release and land.
const opIDUsage = "name this write, so running it again is a no-op that reports the earlier result (default: derived from the run and content)"

func cmdNote(ctx context.Context, m *manifest.Manifest, args []string, asJSON bool, stdout, stderr *os.File) int {
	fs := newFlagSet("note", stderr)
	file := fs.String("file", "", "read the note from this file instead of stdin")
	opID := fs.String("op-id", "", opIDUsage)
	fs.Bool("json", false, "")
	if err := parseAnyOrder(fs, args); err != nil || fs.NArg() != 1 {
		fmt.Fprintln(stderr, "usage: bops note <id> [--file <path>] [--op-id <id>]   (text from stdin or --file)")
		return exitUsage
	}
	text, err := noteText(*file, stdinUntilSignal(), isTerminal(os.Stdin))
	if err != nil {
		fmt.Fprintln(stderr, "bops note:", errLine(err))
		if interrupted() {
			return exitCantRun
		}
		return exitUsage
	}
	env, store, err := newEnv(runstate.Read)
	if err != nil {
		return emit(m, "note", asJSON, nil, err, stdout, stderr)
	}
	defer store.Close()
	out, err := intent.NoteOp(ctx, env, fs.Arg(0), text, *opID)
	return emit(m, "note", asJSON, out, err, stdout, stderr)
}

func cmdRenew(ctx context.Context, m *manifest.Manifest, args []string, asJSON bool, stdout, stderr *os.File) int {
	fs := newFlagSet("renew", stderr)
	fs.Bool("json", false, "")
	if err := parseAnyOrder(fs, args); err != nil || fs.NArg() == 0 {
		fmt.Fprintln(stderr, "usage: bops renew <id> [<id>...]")
		return exitUsage
	}
	env, store, err := newEnv(runstate.Read)
	if err != nil {
		return emit(m, "renew", asJSON, nil, err, stdout, stderr)
	}
	defer store.Close()
	out, err := intent.Renew(ctx, env, fs.Args())
	code := emit(m, "renew", asJSON, out, err, stdout, stderr)
	if !asJSON && out != nil {
		renewDetails(stdout, out)
	}
	return code
}

// renewDetails prints each bead's outcome, which printKV's id list leaves out.
func renewDetails(w io.Writer, out *intent.RenewOut) {
	for _, b := range out.Beads {
		line := lock.ShowID(b.ID) + " " + b.Outcome
		if b.Reason != "" {
			line += ": " + textLine(b.Reason)
		}
		fmt.Fprintln(w, line)
	}
}

func cmdLand(ctx context.Context, m *manifest.Manifest, args []string, asJSON bool, stdout, stderr *os.File) int {
	fs := newFlagSet("land", stderr)
	ref := fs.String("ref", "", "URL of the merge request; with --forge none, a commit sha or note:<text>")
	sha := fs.String("sha", "", "commit the work landed as (a commit ref's own by default)")
	verify := fs.Bool("verify", false, "check the ref's commit on the forge first (a commit ref: on the lock remote)")
	fs.String("forge", "auto", "auto|github|gitlab|none (used with --verify; none also takes a ref with no merge request)")
	opID := fs.String("op-id", "", opIDUsage)
	fs.Bool("json", false, "")
	noForge := false
	err := parseAnyOrder(fs, args)
	fs.Visit(func(f *flag.Flag) {
		noForge = noForge || (f.Name == "forge" && f.Value.String() == "none")
	})
	// --sha may be left out only for a ref that is no merge request URL.
	if err != nil || fs.NArg() != 1 || *ref == "" || (*sha == "" && (!noForge || strings.HasPrefix(strings.ToLower(*ref), "http"))) {
		fmt.Fprintln(stderr, "usage: bops land <id> --ref <url> --sha <sha> [--verify] [--forge auto|github|gitlab|none] [--op-id <id>]")
		fmt.Fprintln(stderr, "       bops land <id> --forge none --ref <commit-sha>|note:<text> [--sha <sha>] [--verify] [--op-id <id>]")
		return exitUsage
	}
	env, store, err := newEnv(runstate.Read)
	if err != nil {
		return emit(m, "land", asJSON, nil, err, stdout, stderr)
	}
	defer store.Close()
	opts := intent.LandOpts{Ref: *ref, SHA: *sha, OpID: *opID, NoForge: noForge}
	if *verify {
		cfg, err := loadConfig()
		if err != nil {
			return emit(m, "land", asJSON, nil, err, stdout, stderr)
		}
		if opts.Verify, err = selectForge(ctx, fs, cfg, forge.Exec); err != nil {
			fmt.Fprintln(stderr, "bops land:", errLine(err))
			return exitUsage
		}
	}
	out, err := intent.Land(ctx, env, fs.Arg(0), opts)
	if err == nil {
		intent.WarnBranch(ctx, env, fs.Arg(0), out) // a branch reap cannot see: warn, never refuse
	}
	return emit(m, "land", asJSON, out, err, stdout, stderr)
}

func cmdSweep(ctx context.Context, m *manifest.Manifest, args []string, asJSON bool, stdout, stderr *os.File) int {
	fs := newFlagSet("sweep", stderr)
	dryRun := fs.Bool("dry-run", true, "report what would close without closing it")
	only := fs.String("only", "", "comma-separated bead ids, or id@sha to pin the landing: act on these only")
	fs.String("forge", "auto", "auto|github|gitlab|none")
	fs.Bool("json", false, "")
	if err := fs.Parse(args); err != nil || fs.NArg() != 0 {
		fmt.Fprintln(stderr, "usage: bops sweep [--dry-run=false] [--only <id>[@<sha>],<id>] [--forge auto|github|gitlab|none]")
		return exitUsage
	}
	ids, ok := onlyIDs(fs, *only)
	if !ok {
		// An empty list (a preview that listed nothing, a failed expansion)
		// must not widen into every merged landing.
		fmt.Fprintln(stderr, "bops sweep: --only names no bead ids")
		return exitUsage
	}
	cfg, err := loadConfig()
	if err != nil {
		return emit(m, "sweep", asJSON, nil, err, stdout, stderr)
	}
	f, err := selectForge(ctx, fs, cfg, forge.Exec)
	if err != nil {
		fmt.Fprintln(stderr, "bops sweep:", errLine(err))
		return exitUsage
	}
	env, store, err := newEnv(runstate.Read)
	if err != nil {
		return emit(m, "sweep", asJSON, nil, err, stdout, stderr)
	}
	defer store.Close()
	out, err := intent.SweepOnly(ctx, env, f, *dryRun, ids)
	return emit(m, "sweep", asJSON, out, err, stdout, stderr)
}

// releaseText reads release's optional text. Unlike a note's, it is read from
// stdin only when asked with --file -: release usually runs with no text, and
// a caller's stdin may be a pipe that never closes (babashka's p/sh leaves it
// open), which an unasked read would wait on forever. Never an argument.
func releaseText(file string, stdin io.Reader) (string, error) {
	var b []byte
	var err error
	switch file {
	case "":
		return "", nil
	case "-":
		b, err = io.ReadAll(stdin)
	default:
		b, err = os.ReadFile(file)
	}
	return string(b), err
}

func cmdRelease(ctx context.Context, m *manifest.Manifest, args []string, asJSON bool, stdout, stderr *os.File) int {
	fs := newFlagSet("release", stderr)
	reason := fs.String("reason", "", strings.Join(intent.ReleaseReasons, "|"))
	file := fs.String("file", "", "optional text for the release comment from this file; - reads stdin")
	opID := fs.String("op-id", "", opIDUsage)
	dropHold := fs.Bool("drop-hold", false, "drop this machine's hold without reading the bead (reason abandoned only; leaves the claim ref and the ledger display)")
	fs.Bool("json", false, "")
	if err := parseAnyOrder(fs, args); err != nil || fs.NArg() != 1 || *reason == "" {
		fmt.Fprintln(stderr, "usage: bops release <id> --reason "+strings.Join(intent.ReleaseReasons, "|")+" [--file <path> | --file -] [--op-id <id>] [--drop-hold]")
		return exitUsage
	}
	if *dropHold && (*file != "" || *opID != "") {
		return emit(m, "release", asJSON, nil, fmt.Errorf("%w: --drop-hold takes no --file or --op-id", intent.ErrPrecondition), stdout, stderr)
	}
	text, err := releaseText(*file, stdinUntilSignal())
	if err != nil {
		fmt.Fprintln(stderr, "bops release:", errLine(err))
		if interrupted() {
			return exitCantRun
		}
		return exitUsage
	}
	if *file != "" && strings.TrimSpace(text) == "" {
		return emit(m, "release", asJSON, nil, fmt.Errorf("%w: release text is empty", intent.ErrPrecondition), stdout, stderr)
	}
	env, store, err := newEnv(runstate.Read)
	if err != nil {
		return emit(m, "release", asJSON, nil, err, stdout, stderr)
	}
	defer store.Close()
	if *dropHold {
		if *opID != "" {
			return emit(m, "release", asJSON, nil, fmt.Errorf("%w: --drop-hold takes no --op-id", intent.ErrPrecondition), stdout, stderr)
		}
		out, err := intent.ReleaseDropHold(ctx, env, fs.Arg(0), *reason, text)
		return emit(m, "release", asJSON, out, err, stdout, stderr)
	}
	out, err := intent.ReleaseOp(ctx, env, fs.Arg(0), *reason, text, *opID)
	return emit(m, "release", asJSON, out, err, stdout, stderr)
}

func cmdSync(ctx context.Context, m *manifest.Manifest, args []string, asJSON bool, stdout, stderr *os.File) int {
	fs := newFlagSet("sync", stderr)
	noPush := fs.Bool("no-push", false, "pull and heartbeat only")
	fs.Bool("json", false, "")
	if err := fs.Parse(args); err != nil || fs.NArg() != 0 {
		fmt.Fprintln(stderr, "usage: bops sync [--no-push]")
		return exitUsage
	}
	env, store, err := newEnv(runstate.Read)
	if err != nil {
		return emit(m, "sync", asJSON, nil, err, stdout, stderr)
	}
	defer store.Close()
	out, err := intent.Sync(ctx, env, *noPush)
	return emit(m, "sync", asJSON, out, err, stdout, stderr)
}

func cmdSessionStart(ctx context.Context, m *manifest.Manifest, args []string, asJSON bool, stdout, stderr *os.File) int {
	fs := newFlagSet("session-start", stderr)
	fs.Bool("json", false, "")
	hook := fs.Bool("hook-json", false, "print the document as Claude Code SessionStart hook output")
	if err := fs.Parse(args); err != nil || fs.NArg() != 0 {
		fmt.Fprintln(stderr, "usage: bops session-start [--hook-json]")
		return exitUsage
	}
	show := func(out *intent.SessionStartOut, err error) int {
		if *hook {
			return emitHook(m, "session-start", "SessionStart", out, err, stdout, stderr)
		}
		return emit(m, "session-start", asJSON, out, err, stdout, stderr)
	}
	env, store, err := newEnv(runstate.Read)
	if err != nil {
		return show(nil, err)
	}
	defer store.Close()
	return show(intent.SessionStart(ctx, env))
}

// worktreeRoot is the top of dir's git worktree, where .bops.json lives, or
// dir itself outside git (doctor then reports the missing remote).
func worktreeRoot(dir string) string {
	out, err := exec.Command("git", "-C", dir, "rev-parse", "--show-toplevel").Output()
	if top := strings.TrimSpace(string(out)); err == nil && top != "" {
		return top
	}
	return dir
}

// loadConfig loads the configuration for the worktree holding the current
// directory.
func loadConfig() (config.Config, error) {
	root, err := os.Getwd()
	if err != nil {
		return config.Config{}, err
	}
	return configAt(worktreeRoot(root))
}

// configAt loads the configuration for the worktree rooted at dir. Every
// command loads config through here, so an invalid file or BOPS_* variable
// always carries the stable code bad_config (SPEC §4).
func configAt(dir string) (config.Config, error) {
	cfg, err := config.Load(dir, os.Getenv)
	if err != nil {
		return config.Config{}, &lock.Error{Code: lock.CodeBadConfig, Err: err}
	}
	return cfg, nil
}

// selectForge applies SPEC §7's precedence: --forge when given on the
// command line, else the forge config key, else inferred from lock.remote.
func selectForge(ctx context.Context, fs *flag.FlagSet, cfg config.Config, run forge.Runner) (forge.Forge, error) {
	name := cfg.Forge
	fs.Visit(func(f *flag.Flag) {
		if f.Name == "forge" {
			name = f.Value.String()
		}
	})
	return forge.Select(ctx, name, cfg.LockRemote, run)
}

// doctorBD answers doctor's bd calls: the Dolt remote list, the Dolt
// auto-commit policy, and one list of every bead when blocking_labels are
// configured. Tests replace it.
var doctorBD bdx.Runner = bdx.Exec{}

// cmdDoctor checks the lock remote (lock.remote, default origin), read and
// push access, lock support, and that a Dolt remote is on the same
// repository. It needs no run state. It reads the ledger for its Dolt remote
// list and, when blocking_labels are configured, for one list of every bead,
// to warn of a label no bead carries (bops-jmp), and for bd's Dolt auto-commit
// policy, to warn when it is not on, and for its Dolt commit count, to warn
// past the squash threshold (bops-gqgy). With lock.mode none every lock check
// is skipped; the auto-commit, commit count and label warnings still run. A
// failed check exits 1 with the first failure's code, and the document still
// lists every check.
func cmdDoctor(ctx context.Context, m *manifest.Manifest, args []string, asJSON bool, stdout, stderr *os.File) int {
	fs := newFlagSet("doctor", stderr)
	fs.Bool("json", false, "")
	if err := fs.Parse(args); err != nil || fs.NArg() != 0 {
		fmt.Fprintln(stderr, "usage: bops doctor")
		return exitUsage
	}
	root, err := os.Getwd()
	if err != nil {
		return emit(m, "doctor", asJSON, nil, err, stdout, stderr)
	}
	cfg, err := configAt(worktreeRoot(root))
	if err != nil {
		return emit(m, "doctor", asJSON, nil, err, stdout, stderr)
	}
	var out *lock.Diagnosis
	lockURL := "" // set when the Dolt remote beside the lock answered doctor's checks
	if cfg.LockOff() {
		out = lock.DoctorOff() // nothing to check, and no remote is touched
	} else {
		l := &lock.Lock{Git: lock.Exec{Dir: root}, Run: "doctor", Actor: "bops-doctor", Remote: cfg.LockRemote}
		out = l.Doctor(ctx)
		if out.Add(intent.DoltRemoteCheck(ctx, doctorBD, l)) && len(out.Failed) == 0 { // the ledger must sit beside the lock
			lockURL, _ = l.RemoteURL(ctx)
		}
	}
	if c, w := minBopsCheck(cfg.MinBops, runningVersion()); c != nil {
		out.Add(*c)
	} else if w != "" {
		out.Warnings = append(out.Warnings, w)
	}
	if w := staleBinary(ctx, worktreeRoot(root), runningBuild()); w != "" {
		out.Warnings = append(out.Warnings, w) // a warning: the lock checks still decide the exit
	}
	if c, ok, w := intent.LedgerConflictCheck(root); ok {
		out.Add(c) // recorded by the command whose pull met it; doctor only reads it
	} else if w != "" {
		out.Warnings = append(out.Warnings, w)
	}
	if w := intent.PullFailureWarning(root); w != "" {
		out.Warnings = append(out.Warnings, w) // a claim's failed pull; the claim holds, so not a failed check
	}
	if keys, err := runstate.MisreadKeysAt(root); err != nil {
		out.Warnings = append(out.Warnings, "run state keys under a worktree root containing \"#run=\" not checked: "+lock.Scrub(err.Error()))
	} else {
		for _, k := range keys {
			out.Warnings = append(out.Warnings, k.Warning()) // read-only: doctor reports the fix and changes nothing (bops-08bl)
		}
	}
	switch {
	case cfg.LockOff(): // a claim still pushes, and doctor touches no remote
	case lockURL == "": // the remote checks failed: its fetch would only wait out the budget
		out.Warnings = append(out.Warnings, "ledger publication not read: the checks above did not confirm a reachable lock remote with its Dolt remote beside it")
	default:
		if p, err := intent.ReadLedgerPublish(ctx, doctorBD, lockURL); err != nil {
			out.Warnings = append(out.Warnings, "ledger publication not read: "+lock.Scrub(err.Error()))
		} else {
			out.Warnings = append(out.Warnings, p.Warnings()...) // unpublished is normal between pushes: a warning
		}
	}
	if w := intent.AutoCommitWarning(ctx, doctorBD); w != "" {
		out.Warnings = append(out.Warnings, w) // every ledger push commits the whole working set, so batch or off publishes others' work
	}
	if w := intent.LedgerCommitsWarning(ctx, doctorBD); w != "" {
		out.Warnings = append(out.Warnings, w) // history past the squash threshold; doctor never squashes
	}
	if u, err := intent.UnmatchedBlockingLabels(ctx, doctorBD, cfg.BlockingLabels); err != nil {
		out.Warnings = append(out.Warnings, "blocking_labels not checked: bd could not list the beads: "+lock.Scrub(err.Error()))
	} else if len(u) > 0 {
		out.Warnings = append(out.Warnings, fmt.Sprintf("blocking_labels %s: no bead carries it, closed ones and gates included, so it keeps nothing out of the pool; check the spelling against `bd label list-all`", strings.Join(u, ", ")))
	}
	for _, c := range out.Checks {
		if c.Status == lock.CheckFail {
			err = &lock.Error{Code: c.Code, Err: fmt.Errorf("%s failed: %s; next: %s", strings.Join(out.Failed, ", "), c.Detail, c.Next)}
			break
		}
	}
	return emit(m, "doctor", asJSON, out, err, stdout, stderr)
}

func cmdStale(ctx context.Context, m *manifest.Manifest, args []string, asJSON bool, stdout, stderr *os.File) int {
	fs := newFlagSet("stale", stderr)
	older := fs.Duration("older-than", 0, "idle longer than this is stale (default stale_minutes)")
	all := fs.Bool("all-machines", true, "include claims made on other machines")
	fs.Bool("json", false, "")
	if err := fs.Parse(args); err != nil || fs.NArg() != 0 || *older < 0 {
		fmt.Fprintln(stderr, "usage: bops stale [--older-than 2h] [--all-machines=false]")
		return exitUsage
	}
	env, store, err := newEnv(runstate.Read)
	if err != nil {
		return emit(m, "stale", asJSON, nil, err, stdout, stderr)
	}
	defer store.Close()
	out, err := intent.Stale(ctx, env, intent.StaleOpts{OlderThan: *older, AllMachines: *all})
	return emit(m, "stale", asJSON, out, err, stdout, stderr)
}

func cmdStatus(ctx context.Context, m *manifest.Manifest, args []string, asJSON bool, stdout, stderr *os.File) int {
	fs := newFlagSet("status", stderr)
	older := fs.Duration("older-than", 0, "idle longer than this is stale (default stale_minutes)")
	mineOnly := fs.Bool("mine", false, "only claims made on this machine")
	staleOnly := fs.Bool("stale", false, "only stale, orphan, parked and unknown claims")
	fs.Bool("json", false, "")
	if err := fs.Parse(args); err != nil || fs.NArg() != 0 || *older < 0 {
		fmt.Fprintln(stderr, "usage: bops status [--mine] [--stale] [--older-than 2h]")
		return exitUsage
	}
	env, store, err := newEnv(runstate.Read)
	if err != nil {
		return emit(m, "status", asJSON, nil, err, stdout, stderr)
	}
	defer store.Close()
	out, err := intent.Status(ctx, env, intent.StatusOpts{OlderThan: *older, Mine: *mineOnly, Stale: *staleOnly})
	code := emit(m, "status", asJSON, out, err, stdout, stderr)
	if !asJSON && out != nil {
		statusTable(stdout, out)
	}
	return code
}

// statusTable prints the board as a table, after printKV's id list.
func statusTable(w io.Writer, out *intent.StatusOut) {
	if len(out.Claims) == 0 {
		return
	}
	tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "ID\tSTATE\tHOLDER\tMACHINE\tRUN\tAGE\tIDLE\tNOTE\tBRANCH\tMR\tTOUCHES")
	for _, c := range out.Claims {
		machine := intent.ShowMachine(c.Machine)
		if c.SameMachine {
			machine += "*"
		}
		machine = orDashText(machine)
		// the holder, machine, run, branch and MR in a form no shell acts on
		cells := []string{lock.ShowID(c.ID), c.State, orDashText(intent.ShowActor(c.Actor)), machine, orDashText(intent.ShowRun(c.Run)),
			minutesText(c.AgeMinutes), minutesText(c.IdleMinutes), minutesText(c.LastNoteMinutes), orDashText(intent.ShowBranch(c.Branch)), orDashText(intent.ShowRef(c.MR)), orDashText(strings.Join(c.Touches, "; "))}
		for k := range cells {
			cells[k] = cleanText(cells[k]) // a tab, a control rune, becomes ? and cannot shift the columns
		}
		fmt.Fprintln(tw, strings.Join(cells, "\t"))
	}
	_ = tw.Flush()
	fmt.Fprintln(w, "(* this machine; ages are since the claim, the last sign of life and the last note)")
}

// minutesText is a minute count as 45m, 3h05m or 2d04h, or - when unknown.
func minutesText(p *int) string {
	switch {
	case p == nil:
		return "-"
	case *p < 60:
		return fmt.Sprintf("%dm", *p)
	case *p < 24*60:
		return fmt.Sprintf("%dh%02dm", *p/60, *p%60)
	}
	return fmt.Sprintf("%dd%02dh", *p/(24*60), *p%(24*60)/60)
}

func cmdReap(ctx context.Context, m *manifest.Manifest, args []string, asJSON bool, stdout, stderr *os.File) int {
	fs := newFlagSet("reap", stderr)
	older := fs.Duration("older-than", 0, "idle longer than this is stale (default stale_minutes)")
	dryRun := fs.Bool("dry-run", true, "report what would be released without releasing it")
	only := fs.String("only", "", "comma-separated bead ids, or id@run to pin the holder: act on these only")
	fs.String("forge", "auto", "auto|github|gitlab|none")
	fs.Bool("json", false, "")
	if err := fs.Parse(args); err != nil || fs.NArg() != 0 || *older < 0 {
		fmt.Fprintln(stderr, "usage: bops reap [--older-than 2h] [--dry-run=false] [--only <id>[@<run>],<id>] [--forge auto|github|gitlab|none]")
		return exitUsage
	}
	ids, ok := onlyIDs(fs, *only)
	if !ok {
		// An empty list (a preview that listed nothing, a failed expansion)
		// must not widen into every stale claim.
		fmt.Fprintln(stderr, "bops reap: --only names no bead ids")
		return exitUsage
	}
	cfg, err := loadConfig()
	if err != nil {
		return emit(m, "reap", asJSON, nil, err, stdout, stderr)
	}
	f, err := selectForge(ctx, fs, cfg, forge.Exec)
	if err != nil {
		fmt.Fprintln(stderr, "bops reap:", errLine(err))
		return exitUsage
	}
	env, store, err := newEnv(runstate.Read)
	if err != nil {
		return emit(m, "reap", asJSON, nil, err, stdout, stderr)
	}
	defer store.Close()
	out, err := intent.Reap(ctx, env, intent.ReapOpts{OlderThan: *older, DryRun: *dryRun, Only: ids, Forge: f})
	code := emit(m, "reap", asJSON, out, err, stdout, stderr)
	if !asJSON && out != nil {
		reapDetails(stdout, out)
	}
	return code
}

func cmdGC(ctx context.Context, m *manifest.Manifest, args []string, asJSON bool, stdout, stderr *os.File) int {
	fs := newFlagSet("gc", stderr)
	dryRun := fs.Bool("dry-run", true, "report what would be deleted without deleting it")
	only := fs.String("only", "", "comma-separated bead ids: act on these only")
	refSHA := fs.String("ref-sha", "", "comma-separated shas: delete only the claim refs at these whose name is not a valid bead id")
	fs.String("forge", "auto", "auto|github|gitlab|none")
	fs.Bool("json", false, "")
	if err := fs.Parse(args); err != nil || fs.NArg() != 0 {
		fmt.Fprintln(stderr, "usage: bops gc [--dry-run=false] [--only <id>,<id> | --ref-sha <sha>,<sha>] [--forge auto|github|gitlab|none]")
		return exitUsage
	}
	ids, ok := onlyIDs(fs, *only)
	if !ok {
		// An empty list (a preview that listed nothing, a failed expansion)
		// must not widen into every ref.
		fmt.Fprintln(stderr, "bops gc: --only names no bead ids")
		return exitUsage
	}
	shas, ok := idsFlag(fs, "ref-sha", *refSHA)
	if !ok {
		fmt.Fprintln(stderr, "bops gc: --ref-sha names no shas")
		return exitUsage
	}
	if len(ids) > 0 && len(shas) > 0 {
		fmt.Fprintln(stderr, "bops gc: --only and --ref-sha cannot be combined")
		return exitUsage
	}
	for _, sha := range shas {
		if !lock.FullSHA(sha) {
			fmt.Fprintln(stderr, "bops gc: --ref-sha "+oneLine(lock.ShowID(sha))+" is not a full object name in lowercase hex")
			return exitUsage
		}
	}
	cfg, err := loadConfig()
	if err != nil {
		return emit(m, "gc", asJSON, nil, err, stdout, stderr)
	}
	f, err := selectForge(ctx, fs, cfg, forge.Exec)
	if err != nil {
		fmt.Fprintln(stderr, "bops gc:", errLine(err))
		return exitUsage
	}
	env, store, err := newEnv(runstate.Read)
	if err != nil {
		return emit(m, "gc", asJSON, nil, err, stdout, stderr)
	}
	defer store.Close()
	out, err := intent.GC(ctx, env, intent.GCOpts{DryRun: *dryRun, Only: ids, RefSHAs: shas, Forge: f})
	code := emit(m, "gc", asJSON, out, err, stdout, stderr)
	if !asJSON && out != nil {
		gcDetails(stdout, out)
	}
	return code
}

// onlyIDs splits --only into bead ids. It reports false when the flag was
// given but names none.
func onlyIDs(fs *flag.FlagSet, only string) ([]string, bool) {
	return idsFlag(fs, "only", only)
}

// idsFlag splits the comma-separated flag name, whose value is v, into
// bead ids. It reports false when the flag was given but names none.
func idsFlag(fs *flag.FlagSet, name, v string) ([]string, bool) {
	var ids []string
	for _, id := range strings.Split(v, ",") {
		if id = strings.TrimSpace(id); id != "" {
			ids = append(ids, id)
		}
	}
	set := false
	fs.Visit(func(f *flag.Flag) { set = set || f.Name == name })
	return ids, !set || len(ids) > 0
}

// gcDetails prints what printKV's id lists leave out: why each ref is or is
// not deleted.
func gcDetails(w io.Writer, out *intent.GCOut) {
	for _, list := range []struct {
		name  string
		gs    []intent.GCRef
		paste bool // its ids are offered for --only
	}{{"would delete", out.WouldDelete, true}, {"deleted", out.Deleted, false}, {"kept", out.Kept, false}, {"failed", out.Failed, false}, {"skipped", out.Skipped, false}} {
		for _, g := range list.gs {
			what := strings.TrimSpace(g.Why + " " + g.State)
			if g.Label != "" {
				// taken off the bead too; with no state, there is no ref
				what = strings.TrimSpace(what + " + " + g.Label)
			}
			if g.Run != "" {
				// ref commit text: shown escaped when a shell would act on it
				what += ", run " + intent.ShowRun(g.Run) + " by " + orDashText(intent.ShowActor(g.Actor))
			}
			what = cleanText(what)
			switch {
			case g.Why == intent.GCInvalid && list.paste:
				// its name is shown escaped; its sha is what names it
				what += "; sha " + g.SHA + ", which --ref-sha names"
			case g.Why == intent.GCInvalid:
				what += "; sha " + g.SHA
			case list.paste && intent.OnlyEntry(g.ID, "") == "":
				// in a form no shell or --only takes as an id
				what = strings.TrimPrefix(what+"; not a valid bead id, so --only cannot name it", "; ")
			}
			shownID := lock.ShowID(g.ID)
			if g.Why == intent.GCInvalid && lock.IsShownID(g.ID) {
				shownID = g.ID // a --ref-sha entry's id is already lock.ShowID's form
			}
			line := fmt.Sprintf("%s %s", list.name, shownID)
			if what != "" {
				line += " (" + what + ")"
			}
			if g.Detail != "" {
				line += ": " + textLine(g.Detail)
			}
			fmt.Fprintln(w, line)
		}
	}
	for _, x := range out.InvalidIDs {
		// listed already, or failed, where the sha read may be stale
		listed := slices.ContainsFunc(slices.Concat(out.WouldDelete, out.Failed), func(g intent.GCRef) bool { return g.Why == intent.GCInvalid && g.ID == x.ID })
		if lock.FullSHA(x.SHA) && lock.IsShownID(x.ID) && !listed {
			fmt.Fprintf(w, "invalid ref %s (sha %s): not a valid bead id, so gc never judges it; preview its delete with bops gc --ref-sha %s\n", x.ID, x.SHA, x.SHA)
		}
	}
}

// oneLine is error or warning text as a terminal line shows it: scrubbed,
// then textLine, so a server's remote: lines in an error cannot add a line
// that reads as a key=value or another bops line.
func oneLine(s string) string { return textLine(lock.Scrub(s)) }

// errLine is an error's text as oneLine shows it.
func errLine(err error) string { return textLine(lock.Scrub(err.Error())) }

// textLine is ledger, ref or command text as one terminal line: its lines
// joined with one space, a tab made a space, other control characters ?.
func textLine(s string) string {
	return cleanText(strings.ReplaceAll(flattenLines(s), "\t", " "))
}

// flattenLines joins s's lines, each trimmed of the white space around it,
// with one space, leaving the white space within a line (such as a quoted
// argument in a command to paste) as it is.
func flattenLines(s string) string {
	var lines []string
	for _, l := range strings.FieldsFunc(s, func(r rune) bool {
		return r == '\n' || r == '\r' || r == '\v' || r == '\f' || r == '\u0085' || r == '\u2028' || r == '\u2029'
	}) {
		if l = strings.TrimSpace(l); l != "" {
			lines = append(lines, l)
		}
	}
	return strings.Join(lines, " ")
}

// cleanText replaces control characters: ledger and ref text can hold
// terminal control sequences.
func cleanText(s string) string {
	return strings.Map(func(r rune) rune {
		if unicode.IsControl(r) || lock.HidesText(r) {
			return '?'
		}
		return r
	}, s)
}

func orDashText(s string) string {
	if s == "" {
		return "-"
	}
	return s
}

func savedTo(p string) string {
	if p == "" {
		return ""
	}
	return "(note text saved to " + p + ")"
}

// reapDetails prints what printKV's id lists leave out: why each claim was
// kept, and what to do about each one reap could not finish.
func reapDetails(w io.Writer, out *intent.ReapOut) {
	clean := textLine // ledger and ref text can hold terminal control sequences and line breaks
	where := func(same bool) string {
		if same {
			return "this machine"
		}
		return "another machine"
	}
	for _, k := range out.Kept {
		fmt.Fprintf(w, "kept %s (%s, idle %dm): %s\n", lock.ShowID(k.ID), where(k.Same), k.Age, clean(strings.Join(k.Evidence, "; ")))
	}
	for _, d := range out.WouldRelease {
		// id@run, so --only can pin the holder shown here; the bare id, said
		// so, when the run is not shell-safe to pin. intent reports a
		// claim's run as the one its only pins, so the two agree; the pin is
		// checked again here all the same. Whether a run of the claim
		// cannot be pinned is unpinnable_run, judged from every label in
		// intent, so the note does not follow bd's label order.
		run := d.Run
		if r, ok := strings.CutPrefix(d.Only, d.ID+"@"); ok {
			run = r
		}
		name, note := intent.OnlyEntry(d.ID, run), ""
		unpinnable := d.UnpinnableRun || name == d.ID && run != "" && run != "-" // the pin checked again here
		switch {
		case name == "":
			// in a form no shell or --only takes as an id
			name, note = lock.ShowID(d.ID), "; not a valid bead id, so --only cannot name it"
		case unpinnable && name == d.ID:
			note = "; run not pinnable, check its holder first"
		case unpinnable:
			// pinned by another of its labels; this one was written outside bops
			note = "; another run label not pinnable, check its holder first"
		}
		fmt.Fprintf(w, "would release %s (%s, %s, idle %dm%s)\n", name, where(d.Same), orDashText(intent.ShowActor(d.Actor)), d.Age, note)
	}
	for _, d := range out.Released { // only what needs a follow-up: pending writes, saved text
		if d.Detail != "" || d.SavedTo != "" {
			fmt.Fprintf(w, "released %s: %s\n", lock.ShowID(d.ID), clean(strings.TrimSpace(d.Detail+" "+savedTo(d.SavedTo))))
		}
	}
	for _, list := range []struct {
		name string
		ds   []intent.ReapDone
	}{{"failed", out.Failed}, {"skipped", out.Skipped}} {
		for _, d := range list.ds {
			reason, outcome := "", d.Outcome // skipped: whether to run reap again (not_reached, or listing_failed once the listing is fixed) or not
			if d.Reason != "" && list.name == "skipped" {
				reason = " (" + d.Reason + ")"
				if outcome == d.Reason { // the code is not printed twice
					outcome = ""
				}
			}
			fmt.Fprintf(w, "%s %s%s: %s\n", list.name, lock.ShowID(d.ID), reason, clean(strings.TrimSpace(outcome+" "+d.Detail+" "+savedTo(d.SavedTo))))
		}
	}
}

func cmdLint(ctx context.Context, m *manifest.Manifest, args []string, asJSON bool, stdout, stderr *os.File) int {
	fs := newFlagSet("lint", stderr)
	strict := fs.Bool("strict", false, "promote warnings to failures")
	fs.Bool("json", false, "")
	if err := parseAnyOrder(fs, args); err != nil || fs.NArg() != 1 {
		fmt.Fprintln(stderr, "usage: bops lint <id> [--strict]")
		return exitUsage
	}
	env, store, err := newEnv(runstate.Read)
	if err != nil {
		return emit(m, "lint", asJSON, nil, err, stdout, stderr)
	}
	defer store.Close()
	raw, err := env.BD.Run(ctx, "show", fs.Arg(0), "--json", "--include-comments")
	if err != nil {
		return emit(m, "lint", asJSON, nil, err, stdout, stderr)
	}
	issue, err := ledger.DecodeIssue(raw)
	if err != nil {
		return emit(m, "lint", asJSON, nil, err, stdout, stderr)
	}
	issue.CommentsRead = len(issue.Comments) >= issue.CommentCount // fewer: bd left some out, so W17 is not judged
	caps := map[string]bool{}
	for _, c := range env.Run.Caps {
		caps[c] = true
	}
	gates, err := intent.OpenGatesOf(ctx, env, issue.ID)
	if err != nil {
		return emit(m, "lint", asJSON, nil, err, stdout, stderr)
	}
	res := intent.Lint(issue, intent.LintEnv{Pool: env.Run.Pool, Caps: caps, Now: time.Now().UTC(), StaleAfter: 0, HoldFor: env.HoldFor, BlockingLabels: env.BlockingLabels, Strict: *strict,
		OpenGates: map[string][]string{issue.ID: gates}})
	return emit(m, "lint", asJSON, &res, nil, stdout, stderr)
}

func cmdGates(ctx context.Context, m *manifest.Manifest, args []string, asJSON bool, stdout, stderr *os.File) int {
	fs := newFlagSet("gates", stderr)
	fs.Bool("json", false, "")
	if err := parseAnyOrder(fs, args); err != nil || fs.NArg() != 1 {
		fmt.Fprintln(stderr, "usage: bops gates <id>")
		return exitUsage
	}
	env, store, err := newEnv(runstate.Read)
	if err != nil {
		return emit(m, "gates", asJSON, nil, err, stdout, stderr)
	}
	defer store.Close()
	out, err := intent.Gates(ctx, env, fs.Arg(0))
	return emit(m, "gates", asJSON, out, err, stdout, stderr)
}

func cmdHistory(ctx context.Context, m *manifest.Manifest, args []string, asJSON bool, stdout, stderr *os.File) int {
	fs := newFlagSet("history", stderr)
	since := fs.Duration("since", 0, "events no older than this (default 24h without an id, any age with one)")
	limit := fs.Int("limit", 0, "at most this many events, the newest; 0 for all (default 50 without an id, all with one)")
	fs.Bool("json", false, "")
	if err := parseAnyOrder(fs, args); err != nil || fs.NArg() > 1 || *since < 0 || *limit < 0 {
		fmt.Fprintln(stderr, "usage: bops history [<id>] [--since 24h] [--limit 50]")
		return exitUsage
	}
	o := intent.HistoryOpts{ID: fs.Arg(0), Since: *since, Limit: *limit}
	if fs.NArg() == 1 {
		if err := lock.ValidateID(o.ID); err != nil { // "" included: it must not widen to the whole ledger
			fmt.Fprintln(stderr, "bops history:", errLine(err))
			return exitUsage
		}
	} else {
		given := map[string]bool{}
		fs.Visit(func(f *flag.Flag) { given[f.Name] = true })
		if !given["since"] {
			o.Since = intent.HistorySince
		}
		if !given["limit"] {
			o.Limit = intent.HistoryLimit
		}
	}
	env, store, err := newEnv(runstate.ReadOnly) // history belongs to no run, so it records none
	if err != nil {
		return emit(m, "history", asJSON, nil, err, stdout, stderr)
	}
	defer store.Close()
	out, err := intent.History(ctx, env, o)
	code := emit(m, "history", asJSON, out, err, stdout, stderr)
	if !asJSON && out != nil {
		historyTable(stdout, out)
	}
	return code
}

// historyTable prints the events as a table, after printKV's other fields.
func historyTable(w io.Writer, out *intent.HistoryOut) {
	if len(out.Events) == 0 {
		return
	}
	tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "AT\tID\tEVENT\tRUN\tACTOR\tMACHINE\tDETAIL")
	for _, e := range out.Events {
		var detail []string
		for _, d := range []struct{ name, text string }{
			{"reason", e.Reason}, {"takeover", intent.ShowRun(e.Takeover)}, {"resumed", intent.ShowRun(e.Resumed)}, {"ref", intent.ShowRef(e.Ref)},
		} {
			if d.text != "" {
				detail = append(detail, d.name+"="+d.text)
			}
		}
		cells := []string{e.At.Format(time.RFC3339), lock.ShowID(e.ID), e.Event, intent.ShowRun(e.Run),
			orDashText(intent.ShowActor(e.Actor)), orDashText(intent.ShowMachine(e.Machine)), orDashText(strings.Join(detail, " "))}
		for k := range cells {
			cells[k] = cleanText(cells[k])
		}
		fmt.Fprintln(tw, strings.Join(cells, "\t"))
	}
	_ = tw.Flush()
}

func cmdDeps(ctx context.Context, m *manifest.Manifest, args []string, asJSON bool, stdout, stderr *os.File) int {
	fs := newFlagSet("deps", stderr)
	transitive := fs.Bool("transitive", false, "the whole closure, not only direct edges")
	path := fs.Bool("path", false, "add the longest chain of open beads ending at the bead")
	engine := fs.String("engine", "bd", "bd, or cte (needs bd in server mode); graph is reserved")
	fs.Bool("json", false, "")
	if err := parseAnyOrder(fs, args); err != nil || fs.NArg() != 1 || !slices.Contains([]string{"bd", "cte", "graph"}, *engine) {
		fmt.Fprintln(stderr, "usage: bops deps <id> [--transitive] [--path] [--engine bd|cte|graph]")
		return exitUsage
	}
	env, store, err := newEnv(runstate.Read)
	if err != nil {
		return emit(m, "deps", asJSON, nil, err, stdout, stderr)
	}
	defer store.Close()
	out, err := intent.Deps(ctx, env, fs.Arg(0), intent.DepsOpts{Transitive: *transitive, Path: *path, Engine: *engine})
	return emit(m, "deps", asJSON, out, err, stdout, stderr)
}
