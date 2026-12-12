package runstate

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

// Values whose bytes a decode and re-encode would change (a trailing zero,
// an exponent, a \u escape, an unsorted object), so only a write that keeps
// them as read reproduces them. HTML characters are escaped as bops writes
// them: a write escapes a bare one (the same value).
const (
	futureTop   = `"future_top":{"z":1,"a":[2.50,1e3,"caf\u00e9"]}`
	futureRun   = `"future_run":"\u003ca\u0026b\u003e \u00e9"`
	futureEntry = `"future_entry":{"n":10.0,"later":true},"another":[]`
)

// stateWithUnknowns writes state.json for root's run, holding x-1 at aaa, with
// a field this bops does not know at each level, laid out as bops writes the
// file, and returns its bytes.
func stateWithUnknowns(t *testing.T, root string) (*Store, []byte) {
	t.Helper()
	s := open(t, root, Read)
	if err := s.Confirm("x-1", "aaa"); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(s.dir, "state.json")
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var c bytes.Buffer
	if err := json.Compact(&c, b); err != nil {
		t.Fatal(err)
	}
	text := c.String()
	// The hold ends its run's held map and the run, which ends runs: the
	// unknown members go last at each level, where a write puts them.
	hold := `"phase":"held"}}`
	if strings.Count(text, hold) != 1 || !strings.HasSuffix(text, "}}}") {
		t.Fatalf("unexpected state layout: %s", text)
	}
	text = strings.Replace(text, hold, `"phase":"held",`+futureEntry+`}},`+futureRun, 1)
	text = text[:len(text)-1] + "," + futureTop + "}"
	var out bytes.Buffer
	if err := json.Indent(&out, []byte(text), "", "  "); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, out.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
	return s, out.Bytes()
}

// A field a newer bops added to the file, a run or a hold survives this
// bops's write byte for byte, and the known field written changes as usual.
func TestUnknownFieldsSurviveAWrite(t *testing.T) {
	root, _ := repo(t)
	s, before := stateWithUnknowns(t, root)
	if err := s.Confirm("x-1", "bbb"); err != nil {
		t.Fatal(err)
	}
	after, err := os.ReadFile(filepath.Join(s.dir, "state.json"))
	if err != nil {
		t.Fatal(err)
	}
	want := strings.Replace(string(before), `"sha": "aaa"`, `"sha": "bbb"`, 1)
	if string(after) != want {
		t.Fatalf("state after the write:\n%s\nwant:\n%s", after, want)
	}
	if e, _ := open(t, root, Read).Entry("x-1"); e.SHA != "bbb" {
		t.Fatalf("entry = %+v; want the known field updated", e)
	}
}

// A hold read with unknown fields still matches itself (Matches compares
// entries with ==), and a Write-mode Save keeps every level's fields too.
func TestUnknownFieldsKeepMatchesAndSave(t *testing.T) {
	root, _ := repo(t)
	_, before := stateWithUnknowns(t, root)
	w := open(t, root, Write)
	e, ok := w.Entry("x-1")
	if !ok || !w.Matches(w.Run().ID, "x-1", e) {
		t.Fatalf("hold %+v does not match itself", e)
	}
	if err := w.Save(); err != nil {
		t.Fatal(err)
	}
	after, err := os.ReadFile(filepath.Join(w.dir, "state.json"))
	if err != nil {
		t.Fatal(err)
	}
	if string(after) != string(before) {
		t.Fatalf("state after Save:\n%s\nwant it unchanged:\n%s", after, before)
	}
}

// A key matching a known field in another case is that field, as
// encoding/json decodes it, so it is not kept and written a second time.
func TestUnknownMembersSkipKnownKeysInAnyCase(t *testing.T) {
	got, err := unknownMembers([]byte(`{"SHA":"a", "Phase":"held" , "x":1}`), entryKeys)
	if err != nil || got != `{"x":1}` {
		t.Fatalf("unknownMembers = %q, %v; want only x", got, err)
	}
	for _, b := range []string{`{}`, `null`, `{"sha":"a"}`} {
		if got, err := unknownMembers([]byte(b), entryKeys); err != nil || got != "" {
			t.Errorf("unknownMembers(%s) = %q, %v; want none", b, got, err)
		}
	}
}

// Every journal write keeps a hold's unknown members unchanged, whatever it
// does to the known fields (a new claim over a given hold included); only a
// hold that goes (Drop, Abandon of an unconfirmed write) takes them with it.
func TestUnknownFieldsSurviveEveryHoldTransition(t *testing.T) {
	const extra = `{"future_entry":{"n":10.0,"later":true},"another":[]}`
	for _, tc := range []struct {
		name  string
		setup func(s *Store) error // after x-1 is held at aaa
		step  func(t *testing.T, s *Store) error
		gone  bool
	}{
		{"intend", nil, func(_ *testing.T, s *Store) error { return s.Intend("x-1", "bbb") }, false},
		{"abandon a held write", func(s *Store) error { return s.Intend("x-1", "bbb") }, func(_ *testing.T, s *Store) error { return s.Abandon("x-1") }, false},
		{"confirm a new claim over a given hold", func(s *Store) error { return s.SetReleasePending("x-1", true) }, func(_ *testing.T, s *Store) error { return s.Confirm("x-1", "bbb") }, false},
		{"intend delete", nil, func(_ *testing.T, s *Store) error { return s.IntendDelete("x-1", "aaa") }, false},
		{"release owed", nil, func(_ *testing.T, s *Store) error { return s.SetReleaseOwed("x-1", "run-a", "op-a") }, false},
		{"release intent", nil, func(_ *testing.T, s *Store) error { return s.SetReleaseIntent("x-1", "run-a", "op-a") }, false},
		{"ledger pending", nil, func(_ *testing.T, s *Store) error { return s.SetLedgerPending("x-1", true) }, false},
		{"claim nonce", nil, func(_ *testing.T, s *Store) error { _, err := s.ClaimNonce("x-1", s.Run().ID); return err }, false},
		{"resume held", nil, func(_ *testing.T, s *Store) error { return s.SetResumeHeld("x-1", s.Run().ID) }, false},
		{"takeover by another run", nil, func(t *testing.T, s *Store) error {
			t.Setenv("BOPS_RUN", "other")
			o := open(t, s.worktree, Read)
			if o.Run().ID == s.Run().ID {
				return errors.New("the other run is this run")
			}
			return o.Confirm("x-1", "bbb")
		}, false},
		{"drop", nil, func(_ *testing.T, s *Store) error { return s.Drop("x-1") }, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root, _ := repo(t)
			s, _ := stateWithUnknowns(t, root)
			if tc.setup != nil {
				if err := tc.setup(s); err != nil {
					t.Fatal(err)
				}
			}
			if err := tc.step(t, s); err != nil {
				t.Fatal(err)
			}
			e, ok := open(t, root, Read).Entry("x-1")
			if tc.gone {
				if ok {
					t.Fatalf("entry = %+v; want it gone", e)
				}
				return
			}
			if !ok || e.unknown != extra {
				t.Fatalf("entry = %+v (held %v); want unknown members %s kept", e, ok, extra)
			}
		})
	}
	// An unconfirmed write abandoned takes its entry, and so its members.
	root, _ := repo(t)
	s := open(t, root, Read)
	if err := s.Intend("x-2", "ccc"); err != nil {
		t.Fatal(err)
	}
	if err := s.Abandon("x-2"); err != nil {
		t.Fatal(err)
	}
	if _, ok := open(t, root, Read).Entry("x-2"); ok {
		t.Fatal("an abandoned unconfirmed write left its entry")
	}
}

// The kept text is compact and escaped as encoding/json writes it, so the
// same values read from differently laid out files compare equal (Matches
// compares entries with ==), and a key given twice is kept once, with the
// value encoding/json decodes (the last).
func TestUnknownMembersAreCanonical(t *testing.T) {
	var a, b Entry
	if err := json.Unmarshal([]byte(`{"phase":"held","x":{ "y" : [1, 2] },"h":"<&>"}`), &a); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal([]byte("{\n  \"phase\": \"held\",\n  \"x\": {\"y\": [1,2]},\n  \"h\": \"\\u003c\\u0026\\u003e\"\n}"), &b); err != nil {
		t.Fatal(err)
	}
	if a != b {
		t.Fatalf("entries differ: %q vs %q", a.unknown, b.unknown)
	}
	got, err := unknownMembers([]byte(`{"x":1,"y":2,"X":3}`), entryKeys)
	if err != nil || got != `{"X":3,"y":2}` {
		t.Fatalf("unknownMembers = %q, %v; want x once, as last given", got, err)
	}
	// A key encoding/json folds to a known field (here with a long s) is that
	// field, not an unknown member written beside it.
	got, err = unknownMembers([]byte(`{"releaſe_run":"old","x":1}`), entryKeys)
	if err != nil || got != `{"x":1}` {
		t.Fatalf("unknownMembers = %q, %v; want only x kept", got, err)
	}
	var e Entry
	if err := json.Unmarshal([]byte(`{"phase":"held","releaſe_run":"old"}`), &e); err != nil || e.ReleaseRun != "old" || e.unknown != "" {
		t.Fatalf("entry = %+v, %v; want the folded key read as release_run and not kept", e, err)
	}
}

// An embedded struct's fields are known by their own names, as encoding/json
// promotes them, and a field tagged "-," is the key "-".
func TestJSONKeysFollowEncodingJSON(t *testing.T) {
	type inner struct {
		A string `json:"a"`
	}
	type outer struct {
		inner
		Dash string `json:"-,"`
		Skip string `json:"-"`
		B    string
	}
	// None of the persisted types embeds a struct, whose name clashes
	// jsonKeys does not resolve as encoding/json does.
	for _, typ := range []reflect.Type{reflect.TypeFor[Run](), reflect.TypeFor[Entry](), reflect.TypeFor[state]()} {
		for i := range typ.NumField() {
			if typ.Field(i).Anonymous {
				t.Errorf("%s embeds %s: check jsonKeys against encoding/json's rules for embedded fields", typ, typ.Field(i).Name)
			}
		}
	}
	got := jsonKeys(reflect.TypeFor[outer]())
	if !got["a"] || !got["-"] || !got["B"] || got["inner"] || got["Skip"] || len(got) != 3 {
		t.Fatalf("jsonKeys = %v; want a, - and B", got)
	}
}

// jsonKeys names exactly the members encoding/json writes for a value with
// every field set, so no field it writes is ever also kept as unknown.
func TestJSONKeysMatchWhatEncodingJSONWrites(t *testing.T) {
	for _, v := range []any{
		runFields{ID: "i", Name: "n", GitDir: "g", Pool: "p", Caps: []string{"c"}, Machine: "m", Actor: "a", StartedAt: time.Unix(1, 0), Held: Held{"x-1": {Phase: PhaseHeld}}, Unwritten: map[string]string{"x-1": "c"}},
		entryFields{SHA: "s", Intended: "i", Phase: "p", LedgerPending: true, DeletePending: true, DeleteRun: "d", DeleteSHA: "s", ReleasePending: true, Refreshing: true, ReleaseRun: "r", ReleaseOp: "o", ReleaseSHA: "h", PartEvent: "e", PartSHA: "h", ReleaseComment: "c", Resumed: "u", Claim: "c", ClaimedAt: "t", ClaimedSHA: "s", PendingClaimAt: "p", PendingClaimSHA: "q"},
		stateFields{Version: 1, Runs: map[string]*Run{"k": {ID: "i"}}},
	} {
		typ := reflect.TypeOf(v)
		for i := range typ.NumField() {
			if f := typ.Field(i); f.IsExported() && reflect.ValueOf(v).Field(i).IsZero() {
				t.Fatalf("%s.%s is not set: set every field so its key is written", typ.Name(), f.Name)
			}
		}
		b, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		var written map[string]json.RawMessage
		if err := json.Unmarshal(b, &written); err != nil {
			t.Fatal(err)
		}
		keys := jsonKeys(typ)
		if len(keys) != len(written) {
			t.Errorf("%s: jsonKeys = %v; encoding/json writes %s", typ.Name(), keys, b)
		}
		for k := range written {
			if !keys[k] {
				t.Errorf("%s: encoding/json writes %q, which jsonKeys does not know", typ.Name(), k)
			}
		}
	}
}

// A run written as null is read as absent rather than as a run that every
// lookup of a hold would dereference.
func TestNullRunReadsAsAbsent(t *testing.T) {
	root, _ := repo(t)
	s := open(t, root, Read)
	if err := s.Confirm("x-1", "aaa"); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(s.dir, "state.json")
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	text := strings.Replace(string(b), `"runs": {`, `"runs": {"/gone": null,`, 1)
	if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
	r := open(t, root, Read)
	if e, ok := r.Entry("x-1"); !ok || e.SHA != "aaa" || len(r.Holds()) != 1 {
		t.Fatalf("entry = %+v, %v, holds %v; want x-1 held, the null run ignored", e, ok, r.Holds())
	}
	if !r.Matches(r.Run().ID, "x-1", Entry{SHA: "aaa", Phase: PhaseHeld}) {
		t.Fatal("Matches did not find the hold")
	}
}
