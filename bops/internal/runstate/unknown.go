package runstate

import (
	"bytes"
	"encoding/json"
	"reflect"
	"strings"
)

// Unknown fields. A bops reads state.json written by a newer one, whose runs
// and holds may carry fields this one has no struct field for (a field added
// without a version bump, as release_run was). Each level (the file, a run, a
// hold) keeps the members it does not know, in their order, and writes them
// back after its own fields, unchanged by any transition, so a write by this
// bops does not drop them. The text is a string, not a json.RawMessage, so an
// Entry stays comparable with ==; it is kept compact and HTML-escaped, as
// encoding/json writes it, so two reads of the same values compare equal
// whatever whitespace the file had. A key matches a known field under
// Unicode case folding, as encoding/json decodes it, so it is never written
// twice.

// jsonKeys is the set of JSON member names of struct type t, those of an
// untagged embedded struct included.
func jsonKeys(t reflect.Type) map[string]bool {
	keys := map[string]bool{}
	for i := range t.NumField() {
		f := t.Field(i)
		tag := f.Tag.Get("json")
		if tag == "-" {
			continue
		}
		name, _, _ := strings.Cut(tag, ",")
		ft := f.Type
		if ft.Kind() == reflect.Pointer {
			ft = ft.Elem()
		}
		if f.Anonymous && name == "" && ft.Kind() == reflect.Struct {
			for k := range jsonKeys(ft) {
				keys[k] = true
			}
			continue
		}
		if !f.IsExported() {
			continue
		}
		if name == "" {
			name = f.Name
		}
		keys[name] = true
	}
	return keys
}

var (
	runKeys   = jsonKeys(reflect.TypeFor[Run]())
	entryKeys = jsonKeys(reflect.TypeFor[Entry]())
	stateKeys = jsonKeys(reflect.TypeFor[state]())
)

// unknownMembers returns the members of the JSON object b whose keys are not
// in known, as a compact JSON object with each key and value as read (HTML
// characters escaped); "" when there are none or b is not an object (null,
// say), which the caller's own decode reports if it is wrong. A key given
// twice (under case folding) keeps its first place and its last spelling and
// value, which is the one encoding/json decodes.
func unknownMembers(b []byte, known map[string]bool) (string, error) {
	dec := json.NewDecoder(bytes.NewReader(b))
	if tok, err := dec.Token(); err != nil || tok != json.Delim('{') {
		return "", nil
	}
	type member struct {
		name       string
		key, value []byte
	}
	var members []member
	for dec.More() {
		start := dec.InputOffset()
		tok, err := dec.Token()
		if err != nil {
			return "", err
		}
		key, _ := tok.(string)
		// The key's own bytes, past the comma and space before it.
		rawKey := bytes.TrimLeft(b[start:dec.InputOffset()], " \t\r\n,")
		var raw json.RawMessage
		if err := dec.Decode(&raw); err != nil {
			return "", err
		}
		if foldIn(key, known) {
			continue
		}
		seen := false
		for i := range members {
			if strings.EqualFold(members[i].name, key) {
				members[i].key, members[i].value, seen = rawKey, raw, true
				break
			}
		}
		if !seen {
			members = append(members, member{key, rawKey, raw})
		}
	}
	if len(members) == 0 {
		return "", nil
	}
	var obj bytes.Buffer
	for i, m := range members {
		if i == 0 {
			obj.WriteByte('{')
		} else {
			obj.WriteByte(',')
		}
		obj.Write(m.key)
		obj.WriteByte(':')
		obj.Write(m.value)
	}
	obj.WriteByte('}')
	var compact, out bytes.Buffer
	if err := json.Compact(&compact, obj.Bytes()); err != nil {
		return "", err
	}
	json.HTMLEscape(&out, compact.Bytes())
	return out.String(), nil
}

// foldIn reports whether key names one of known under Unicode case folding,
// as encoding/json matches a member to a field.
func foldIn(key string, known map[string]bool) bool {
	if known[key] {
		return true
	}
	for k := range known {
		if strings.EqualFold(k, key) {
			return true
		}
	}
	return false
}

// withUnknown appends the members of extra, from unknownMembers, to the
// JSON object b.
func withUnknown(b []byte, extra string) []byte {
	if extra == "" {
		return b
	}
	if bytes.Equal(b, []byte("{}")) {
		return []byte(extra)
	}
	// b without its closing brace (extra ends with its own), capped so append
	// copies it and leaves b as it is.
	end := len(b) - 1
	out := append(b[:end:end], ',')
	return append(out, extra[1:]...)
}

// The field sets of Run, Entry and state without their methods, which encode
// and decode the known members.
type (
	runFields   Run
	entryFields Entry
	stateFields state
)

// MarshalJSON writes the run's fields and then the members it kept unknown.
func (r Run) MarshalJSON() ([]byte, error) {
	b, err := json.Marshal(runFields(r))
	if err != nil {
		return nil, err
	}
	return withUnknown(b, r.unknown), nil
}

// UnmarshalJSON reads the run's fields and keeps the members it does not know.
func (r *Run) UnmarshalJSON(b []byte) error {
	f := runFields(*r)
	if err := json.Unmarshal(b, &f); err != nil {
		return err
	}
	extra, err := unknownMembers(b, runKeys)
	if err != nil {
		return err
	}
	*r = Run(f)
	r.unknown = extra
	return nil
}

// MarshalJSON writes the hold's fields and then the members it kept unknown.
func (e Entry) MarshalJSON() ([]byte, error) {
	b, err := json.Marshal(entryFields(e))
	if err != nil {
		return nil, err
	}
	return withUnknown(b, e.unknown), nil
}

// UnmarshalJSON reads the hold's fields and keeps the members it does not know.
func (e *Entry) UnmarshalJSON(b []byte) error {
	f := entryFields(*e)
	if err := json.Unmarshal(b, &f); err != nil {
		return err
	}
	extra, err := unknownMembers(b, entryKeys)
	if err != nil {
		return err
	}
	*e = Entry(f)
	e.unknown = extra
	return nil
}

// MarshalJSON writes the file's fields and then the members it kept unknown.
func (st state) MarshalJSON() ([]byte, error) {
	b, err := json.Marshal(stateFields(st))
	if err != nil {
		return nil, err
	}
	return withUnknown(b, st.unknown), nil
}

// UnmarshalJSON reads the file's fields and keeps the members it does not know.
func (st *state) UnmarshalJSON(b []byte) error {
	f := stateFields(*st)
	if err := json.Unmarshal(b, &f); err != nil {
		return err
	}
	extra, err := unknownMembers(b, stateKeys)
	if err != nil {
		return err
	}
	*st = state(f)
	st.unknown = extra
	return nil
}
