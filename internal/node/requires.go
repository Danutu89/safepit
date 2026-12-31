package node

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	"github.com/Danutu89/safepit/internal/version"
)

// A record may be read by another version of Safepit than the one that wrote
// it, an older one too: after an upgrade that was taken back. Fields that the
// reader doesn't know are ignored, unless the record names them in "requires":
// then it can't be used there, because without them the sandbox could do more
// than it may.
//
// Records name only what they have, so one that needs nothing new has no
// "requires" and can also be read by the versions from before it (up to
// v0.1.0-rc11), which refuse a running record with any field they don't know.

// requiredFields are the fields of the running and the hibernation records that
// limit what a sandbox may do, and that some version which knows "requires"
// doesn't know: WHOEVER ADDS SUCH A FIELD ADDS IT HERE, and that is all. Its
// name is its path in the JSON of the record, with a "*" for the keys of a map:
// "egress.deny_ports", "auth.*.read_only". It needs omitempty, so that only the
// records that use it name it, and it stays here for as long as records do.
//
// TestRecordFields fails for a field that is neither here nor in its list of
// those that a reader may ignore.
var requiredFields = []string{
	// The gateway has to clear it before the guest runs, or another node could wake
	// what the sandbox was before.
	"sleep",
}

// marshalRecord is the JSON of the record r, which names in requires, a field
// of r, those of requiredFields that it has.
func marshalRecord(r any, requires *[]string) ([]byte, error) {
	*requires = nil
	b, err := json.Marshal(r)
	if err != nil || len(requiredFields) == 0 {
		return b, err
	}
	var v any
	if err := json.Unmarshal(b, &v); err != nil {
		return nil, err
	}
	for _, f := range requiredFields {
		if hasField(v, strings.Split(f, ".")) {
			*requires = append(*requires, f)
		}
	}
	if *requires == nil {
		return b, nil
	}
	return json.Marshal(r)
}

// hasField reports whether v, decoded JSON, has something at path. It looks
// into every element of a list.
func hasField(v any, path []string) bool {
	switch v := v.(type) {
	case nil:
		return false
	case []any:
		if len(path) == 0 {
			return true
		}
		return slices.ContainsFunc(v, func(e any) bool { return hasField(e, path) })
	case map[string]any:
		if len(path) == 0 {
			return true
		}
		if path[0] != "*" {
			return hasField(v[path[0]], path[1:])
		}
		for _, e := range v {
			if hasField(e, path[1:]) {
				return true
			}
		}
		return false
	}
	return len(path) == 0
}

// unknownFields says what is missing here to use a record with these requires,
// "" for nothing.
func unknownFields(requires []string) string {
	unknown := slices.DeleteFunc(slices.Clone(requires), func(f string) bool { return slices.Contains(requiredFields, f) })
	if len(unknown) == 0 {
		return ""
	}
	return fmt.Sprintf("needs %s, which this version (%s) doesn't know", strings.Join(unknown, ", "), version.Version)
}
