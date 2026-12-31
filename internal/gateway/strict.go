package gateway

import (
	"bytes"
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/Danutu89/safepit/internal/proto"
)

// The bodies of the public API are strict: a field that nobody knows would look
// like it worked. The contracts with nodes and guests are not, since those may
// be of another version (decodeLenient).

// maxBody bounds a JSON body.
const maxBody = 1 << 20

// decodeBody reads the body of a public request into v, a pointer to a struct.
// No body, or null, leaves v as it is.
func decodeBody(r *http.Request, v any) error {
	body, err := checkedBody(r, v)
	if err != nil || body == nil {
		return err
	}
	if err := json.Unmarshal(body, v); err != nil { // checkedBody lets nothing through that ends here
		return badBody("bad json: the body does not fit this request")
	}
	return nil
}

// checkBody checks a body that goes on to a guest-agent, which then gets it as
// it came. Without the check each version of the guest-agent would have its own
// answer to a mistake, or none.
func checkBody(r *http.Request, like any) error {
	body, err := readBody(r)
	if err != nil {
		return err
	}
	r.Body, r.ContentLength, r.TransferEncoding = io.NopCloser(bytes.NewReader(body)), int64(len(body)), nil
	return checkJSON(body, reflect.TypeOf(like))
}

func checkedBody(r *http.Request, v any) ([]byte, error) {
	body, err := readBody(r)
	if err != nil {
		return nil, err
	}
	if len(bytes.TrimSpace(body)) == 0 {
		return nil, nil
	}
	return body, checkJSON(body, reflect.TypeOf(v))
}

func readBody(r *http.Request) ([]byte, error) {
	body, err := io.ReadAll(http.MaxBytesReader(nil, r.Body, maxBody))
	if err != nil {
		if tooLarge := bodyTooLarge(err); tooLarge != nil {
			return nil, tooLarge
		}
		return nil, badBody("the request body was cut short")
	}
	return body, nil
}

func badBody(format string, args ...any) error {
	return &apiError{code: http.StatusBadRequest, msg: fmt.Sprintf(format, args...)}
}

// checkJSON checks a whole body against the type that it is read into.
func checkJSON(body []byte, t reflect.Type) error {
	if len(bytes.TrimSpace(body)) == 0 {
		return nil
	}
	var whole json.RawMessage
	if err := json.Unmarshal(body, &whole); err != nil {
		return badBody("bad json: %v", err)
	}
	if k := kindOf(whole); k != "an object" && k != "null" {
		return badBody("the body must be a JSON object, not %s", k)
	}
	return checkValue(whole, t, "")
}

// kindOf says what a valid JSON value is.
func kindOf(raw json.RawMessage) string {
	switch raw = bytes.TrimSpace(raw); raw[0] {
	case '{':
		return "an object"
	case '[':
		return "a list"
	case '"':
		return "a string"
	case 't', 'f':
		return "true or false"
	case 'n':
		return "null"
	}
	return "a number"
}

var timeType = reflect.TypeFor[time.Time]()

// wants says what a Go type is in JSON.
func wants(t reflect.Type) string {
	if t == timeType {
		return "a string"
	}
	switch t.Kind() {
	case reflect.Pointer:
		return wants(t.Elem())
	case reflect.Struct:
		return "an object"
	case reflect.Map:
		return "an object with string values"
	case reflect.Slice:
		if t.Elem().Kind() == reflect.String {
			return "a list of strings"
		}
		return "a list of objects"
	case reflect.String:
		return "a string"
	case reflect.Bool:
		return "true or false"
	}
	return "an integer"
}

// checkValue checks one value; path is where it is in the body, "" for all of
// it. As for encoding/json, null is no value and fits everywhere.
func checkValue(raw json.RawMessage, t reflect.Type, path string) error {
	for t.Kind() == reflect.Pointer {
		t = t.Elem()
	}
	got := kindOf(raw)
	if got == "null" {
		return nil
	}
	if want := wants(t); got != strings.TrimSuffix(strings.TrimSuffix(strings.TrimSuffix(want, " of strings"), " of objects"), " with string values") &&
		!(want == "an integer" && got == "a number") {
		return badBody("%q must be %s, not %s%s", path, want, got, typeHints[path+" "+got])
	}
	if t == timeType {
		var at time.Time
		if err := json.Unmarshal(raw, &at); err != nil {
			return badBody("%q must be a time like 2027-01-20T09:00:00Z", path)
		}
		return nil
	}
	switch t.Kind() {
	case reflect.Struct:
		return eachField(raw, func(name string, value json.RawMessage) error {
			f, ok := fieldNamed(t, name)
			if !ok {
				return unknownField(t, path, name, value)
			}
			return checkValue(value, f.typ, joinPath(path, f.name))
		})
	case reflect.Map:
		return eachField(raw, func(name string, value json.RawMessage) error {
			return checkValue(value, t.Elem(), joinPath(path, shorten(name)))
		})
	case reflect.Slice:
		var items []json.RawMessage
		if err := json.Unmarshal(raw, &items); err != nil {
			return badBody("bad json: %v", err)
		}
		for i, item := range items {
			if err := checkValue(item, t.Elem(), path+"["+strconv.Itoa(i)+"]"); err != nil {
				return err
			}
		}
	case reflect.String, reflect.Bool:
	default:
		if _, err := strconv.ParseInt(string(bytes.TrimSpace(raw)), 10, t.Bits()); errors.Is(err, strconv.ErrRange) {
			return badBody("%q is too large", path)
		} else if err != nil {
			return badBody("%q must be an integer", path)
		}
	}
	return nil
}

// typeHints is what to do instead, by the field and what it was given.
var typeHints = map[string]string{
	"cmd a string": `; to run a command line, send it as "shell"`,
}

func joinPath(path, name string) string {
	if path == "" {
		return name
	}
	return path + "." + name
}

// shorten keeps a name that somebody else chose from filling the error.
func shorten(name string) string {
	if r := []rune(name); len(r) > 64 {
		return string(r[:64]) + "…"
	}
	return name
}

// eachField calls f with the fields of a JSON object, in their order.
func eachField(raw json.RawMessage, f func(name string, value json.RawMessage) error) error {
	dec := json.NewDecoder(bytes.NewReader(raw))
	if _, err := dec.Token(); err != nil {
		return badBody("bad json: %v", err)
	}
	for dec.More() {
		name, err := dec.Token()
		var value json.RawMessage
		if err == nil {
			err = dec.Decode(&value)
		}
		if err != nil {
			return badBody("bad json: %v", err)
		}
		if err := f(name.(string), value); err != nil {
			return err
		}
	}
	return nil
}

// ---- the fields of a type ----

// wireField is a field of a struct as JSON has it.
type wireField struct {
	name     string
	typ      reflect.Type
	optional bool // omitempty
	tag      reflect.StructTag
	of       string // Type.name, with the struct that has it: "IdleLimits.idle_pause_sec"
}

// neverSent are the fields that a request can't have though the type has them,
// because the server says so itself.
var neverSent = map[string]bool{"Credential.env": true, "Credential.only_sent": true, "Credential.gone": true, "Credential.allow": true, "Credential.shown": true, "Credential.files": true}

// wireFields are the fields of a struct with those of the structs embedded in
// it, in the order of the source.
func wireFields(t reflect.Type) []wireField {
	var out []wireField
	for i := range t.NumField() {
		f := t.Field(i)
		name, opts, _ := strings.Cut(f.Tag.Get("json"), ",")
		switch {
		case name == "-" || !f.IsExported() && !f.Anonymous:
		case f.Anonymous && name == "":
			out = append(out, wireFields(f.Type)...)
		default:
			name = cmp.Or(name, f.Name)
			out = append(out, wireField{name, f.Type, strings.Contains(opts, "omitempty"), f.Tag, t.Name() + "." + name})
		}
	}
	return out
}

// fieldNamed finds a field as encoding/json does: also in other letter cases.
func fieldNamed(t reflect.Type, name string) (wireField, bool) {
	fields := wireFields(t)
	i := slices.IndexFunc(fields, func(f wireField) bool { return f.name == name })
	if i < 0 {
		i = slices.IndexFunc(fields, func(f wireField) bool { return strings.EqualFold(f.name, name) })
	}
	if i < 0 {
		return wireField{}, false
	}
	return fields[i], true
}

// ---- an unknown field ----

func unknownField(t reflect.Type, path, name string, value json.RawMessage) error {
	fields := slices.DeleteFunc(wireFields(t), func(f wireField) bool { return neverSent[f.of] })
	msg := fmt.Sprintf("unknown field %q", joinPath(path, shorten(name)))
	if best := closest(fields, name, value); best != "" {
		msg += fmt.Sprintf("; did you mean %q?", joinPath(path, best))
	} else {
		msg += "."
	}
	msg += " Valid fields"
	if path != "" {
		msg += fmt.Sprintf(" of %q", path)
	}
	names := make([]string, len(fields))
	for i, f := range fields {
		names[i] = f.name
	}
	slices.Sort(names)
	return badBody("%s: %s", msg, strings.Join(names, ", "))
}

// otherNames are what other APIs, and those who write from memory, call the
// fields of this one. The first that the request has, and that takes such a
// value, is the one.
var otherNames = map[string][]string{
	"args":        {"cmd"},
	"argv":        {"cmd"},
	"command":     {"cmd", "shell"},
	"script":      {"shell"},
	"bash":        {"shell"},
	"code":        {"shell"},
	"input":       {"stdin"},
	"detach":      {"background"},
	"detached":    {"background"},
	"async":       {"background"},
	"dir":         {"cwd"},
	"directory":   {"cwd"},
	"path":        {"cwd"},
	"workdir":     {"cwd"},
	"workingdir":  {"cwd"},
	"variables":   {"env"},
	"timeout":     {"timeout_sec", "timeout_ms", "ttl_sec"},
	"ttl":         {"ttl_sec", "timeout_sec"},
	"expires":     {"ttl_sec", "timeout_sec"},
	"lifetime":    {"ttl_sec", "timeout_sec"},
	"cores":       {"vcpus"},
	"cpu":         {"vcpus"},
	"cpus":        {"vcpus"},
	"mem":         {"memory_mib"},
	"ram":         {"memory_mib"},
	"storage":     {"disk_mib"},
	"image":       {"template"},
	"labels":      {"metadata"},
	"tags":        {"metadata"},
	"network":     {"egress"},
	"firewall":    {"egress"},
	"domains":     {"allow_domains"},
	"hosts":       {"allow_domains"},
	"host":        {"domain"},
	"copies":      {"count"},
	"token":       {"setup_token", "value"},
	"coordinates": {"x"},
}

// closest is the field that name most likely stands for, "" if none does.
func closest(fields []wireField, name string, value json.RawMessage) string {
	plain := func(s string) string {
		return strings.NewReplacer("_", "", "-", "", ".", "").Replace(strings.ToLower(s))
	}
	said := plain(shorten(name))
	for _, other := range otherNames[said] {
		i := slices.IndexFunc(fields, func(f wireField) bool { return f.name == other })
		if i >= 0 && checkValue(value, fields[i].typ, "") == nil {
			return other
		}
	}
	best, bestAt := "", 0
	for _, f := range fields {
		is := plain(f.name)
		at := distance(said, is)
		switch {
		case said == is:
			return f.name
		case len(said) >= 3 && len(is) >= 3 && (strings.HasPrefix(is, said) || strings.HasPrefix(said, is) || strings.HasSuffix(said, is)):
			at = 1
		case at > max(1, len(is)/3):
			continue
		}
		if best == "" || at < bestAt {
			best, bestAt = f.name, at
		}
	}
	return best
}

// distance is how many letters to add, drop or change to get from a to b.
func distance(a, b string) int {
	x, y := []rune(a), []rune(b)
	row := make([]int, len(y)+1)
	for j := range row {
		row[j] = j
	}
	for i := range x {
		diagonal := row[0]
		row[0] = i + 1
		for j := range y {
			change := diagonal
			if x[i] != y[j] {
				change++
			}
			diagonal = row[j+1]
			row[j+1] = min(change, row[j]+1, row[j+1]+1)
		}
	}
	return row[len(y)]
}

// guestBodies are the requests that a guest-agent reads, by its path.
var guestBodies = map[string]any{
	"/v1/exec":           proto.ExecRequest{},
	"/v1/desktop/action": proto.DesktopAction{},
}
