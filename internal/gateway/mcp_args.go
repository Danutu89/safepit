package gateway

import (
	"bytes"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"
)

// toolArgs are the arguments of the tools of one sandbox, but for the desktop.
// Each takes only those in its schema.
type toolArgs struct {
	Command    string `json:"command"`
	Cwd        string `json:"cwd"`
	User       string `json:"user"`
	TimeoutMs  int    `json:"timeout_ms"`
	WaitMs     *int   `json:"wait_ms"`
	Background bool   `json:"background"`
	Path       string `json:"path"`
	Content    string `json:"content"`
	OldString  string `json:"old_string"`
	NewString  string `json:"new_string"`
	ReplaceAll bool   `json:"replace_all"`
	Offset     *int64 `json:"offset"` // a line for read_file, a byte for job
	Limit      *int   `json:"limit"`
	Port       int    `json:"port"`
	Action     string `json:"action"`
	Job        int    `json:"job"`
}

// checkArgs checks the arguments of a call against the schema of its tool, and
// says what is wrong with them so that the model can write them right the next
// time, or "". An argument that is ignored would do something else than what was
// asked for.
func checkArgs(t mcpTool, raw json.RawMessage) string {
	raw = bytes.TrimSpace(raw)
	args := map[string]json.RawMessage{}
	if len(raw) > 0 { // none at all: some clients leave them out
		if err := json.Unmarshal(raw, &args); err != nil {
			return "the arguments of " + t.Name + " must be a JSON object"
		}
	}
	props, _ := t.InputSchema["properties"].(map[string]any)
	required, _ := t.InputSchema["required"].([]string)
	names := slices.Clone(required)
	for _, name := range slices.Sorted(maps.Keys(props)) {
		if !slices.Contains(names, name) {
			names = append(names, name)
		}
	}
	for _, name := range slices.Sorted(maps.Keys(args)) {
		if props[name] != nil {
			continue
		}
		msg := "unknown argument " + shortName(name)
		if near := nearestName(name, names); near != "" {
			msg += "; did you mean " + near + "?"
		} else {
			msg += "."
		}
		if len(names) == 0 {
			return msg + " " + t.Name + " takes none"
		}
		msg += " " + t.Name + " takes " + strings.Join(names, ", ")
		if t.Name == "create_sandbox" {
			msg += "; everything else is set by the owner of the API key"
		}
		return msg
	}
	for _, name := range required {
		if v, ok := args[name]; !ok || string(v) == "null" {
			return name + " is required"
		}
	}
	for _, name := range names {
		v, ok := args[name]
		if !ok || string(v) == "null" { // as if it were left out
			continue
		}
		want, _ := props[name].(map[string]any)["type"].(string)
		if !isType(v, want) {
			return fmt.Sprintf("%s must be %s", name, typeNames[want])
		}
	}
	return ""
}

var typeNames = map[string]string{
	"string": "a string", "integer": "an integer", "boolean": "true or false", "object": "an object", "array": "an array",
}

// isType reports whether v is a JSON value of the type that a schema names.
func isType(v json.RawMessage, want string) bool {
	switch want {
	case "string":
		return v[0] == '"'
	case "integer":
		return json.Unmarshal(v, new(int)) == nil
	case "boolean":
		return v[0] == 't' || v[0] == 'f'
	case "object":
		return v[0] == '{'
	case "array":
		return v[0] == '['
	}
	return true
}

// shortName is a name that somebody else chose, for a message.
func shortName(s string) string {
	s = oneLine(s)
	if len(s) > 64 {
		s = s[:cutBefore(s, 64)] + "..."
	}
	return s
}

// otherNames are what the tools of other servers call the same thing.
var otherNames = map[string][]string{
	"command":    {"cmd", "shell", "script", "code"},
	"path":       {"file", "filename", "file_path", "filepath", "dir", "directory"},
	"cwd":        {"dir", "directory", "workdir", "working_directory"},
	"content":    {"text", "contents", "data", "file_text"},
	"old_string": {"old_str", "old_text", "old", "search"},
	"new_string": {"new_str", "new_text", "new", "replace"},
	"job":        {"pid", "id", "process", "job_id"},
	"sandbox_id": {"id", "sandbox"},
	"limit":      {"lines", "count", "max_lines"},
	"offset":     {"start", "line", "start_line"},
	"background": {"run_in_background", "detach"},
	"timeout_ms": {"timeout"},
}

// nearestName finds the name that was probably meant, or "".
func nearestName(name string, names []string) string {
	name = strings.ToLower(name)
	if len(name) > 64 {
		return ""
	}
	for _, n := range names {
		if slices.Contains(otherNames[n], name) {
			return n
		}
	}
	plain := func(s string) string { return strings.NewReplacer("_", "", "-", "").Replace(s) }
	best, least := "", 0
	for _, n := range names {
		a, b := plain(name), plain(n)
		d := editDistance(a, b)
		if len(a) >= 3 && (strings.HasPrefix(b, a) || strings.HasPrefix(a, b)) {
			d = min(d, 1)
		}
		if d <= max(1, len(b)/3) && (best == "" || d < least) {
			best, least = n, d
		}
	}
	return best
}

// editDistance is how many letters have to change to get b from a.
func editDistance(a, b string) int {
	row := make([]int, len(b)+1)
	for j := range row {
		row[j] = j
	}
	for i := range len(a) {
		diagonal := row[0]
		row[0] = i + 1
		for j := range len(b) {
			d := diagonal
			if a[i] != b[j] {
				d++
			}
			diagonal = row[j+1]
			row[j+1] = min(d, row[j+1]+1, row[j]+1)
		}
	}
	return row[len(b)]
}
