package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strings"

	"github.com/pelletier/go-toml/v2"
)

// The configuration files of coding agents, as far as MCP servers go. They
// belong to the user: an edit changes the bytes of one server and no others.

// mcpServer is a server as an agent has to know it. The key is in the
// environment variable keyVar of the agent, and for one with keyFile in that file.
type mcpServer struct{ name, url, keyVar, keyFile string }

type mcpAgent struct {
	// home is the file in the home directory. dirVar is the variable that moves
	// the folder of the agent, and moved the file in that folder.
	home, dirVar, moved string
	// user, if set, says where the file is instead of them.
	user    func() (string, error)
	project string // the file in a project
	edit    func(old []byte, srv mcpServer) ([]byte, error)
	note    string // about a project
	skills  string // the folder of its skills, in a project; see skillHomes
	// program starts it, when that is not its name here. start has the arguments
	// for a session that begins with a prompt; nil: it has no such command.
	program string
	start   func(prompt string) []string
	// readsFile: it takes the key from the file, and needs no variable.
	readsFile bool
}

var mcpAgents = map[string]mcpAgent{
	"claude": {
		home: ".claude.json", dirVar: "CLAUDE_CONFIG_DIR", moved: ".claude.json", project: ".mcp.json",
		edit: func(old []byte, srv mcpServer) ([]byte, error) {
			return editMCPJSON(old, srv.name, [][2]string{{"type", "http"}, {"url", srv.url}}, "Bearer ${"+srv.keyVar+"}")
		},
		note:   "claude asks once whether to trust the servers of a project",
		skills: ".claude/skills",
		start:  func(prompt string) []string { return []string{prompt} },
	},
	"cursor": {
		home: ".cursor/mcp.json", project: ".cursor/mcp.json",
		edit: func(old []byte, srv mcpServer) ([]byte, error) {
			return editMCPJSON(old, srv.name, [][2]string{{"url", srv.url}}, "Bearer ${env:"+srv.keyVar+"}")
		},
		skills: ".agents/skills",
	},
	"codex": {
		home: ".codex/config.toml", dirVar: "CODEX_HOME", moved: "config.toml", project: ".codex/config.toml",
		edit:   editCodexTOML,
		note:   "codex reads the configuration of a project only when you trust that project",
		skills: ".agents/skills",
		start:  func(prompt string) []string { return []string{prompt} },
	},
	"vscode": {
		user: func() (string, error) {
			dir, err := os.UserConfigDir()
			return filepath.Join(dir, "Code", "User", "mcp.json"), err
		},
		project: ".vscode/mcp.json",
		edit: withComments(func(old []byte, srv mcpServer, orig []byte) ([]byte, error) {
			return editServerJSON(old, orig, []string{"servers", srv.name}, []jsonField{{"type", "http"}, {"url", srv.url}}, "Bearer ${env:"+srv.keyVar+"}")
		}),
		note:    "VS Code asks once whether to trust the server",
		skills:  ".agents/skills",
		program: "code",
	},
	"opencode": {
		user: func() (string, error) {
			dir := os.Getenv("XDG_CONFIG_HOME") // also on macOS
			if dir == "" {
				home, err := os.UserHomeDir()
				if err != nil {
					return "", err
				}
				dir = filepath.Join(home, ".config")
			}
			return openCodeFile(filepath.Join(dir, "opencode")), nil
		},
		project: "opencode.json",
		edit:    withComments(editOpenCode),
		skills:  ".agents/skills",
		start:   func(prompt string) []string { return []string{"--prompt", prompt} },
		// Since version 2 a service in the background opens the servers, and that one
		// has the variables of whoever started it first.
		readsFile: true,
	},
	"gemini": {
		home: ".gemini/settings.json", project: ".gemini/settings.json",
		edit: withComments(func(old []byte, srv mcpServer, orig []byte) ([]byte, error) {
			return editServerJSON(old, orig, []string{"mcpServers", srv.name}, []jsonField{{"type", "http"}, {"url", srv.url}}, "Bearer ${"+srv.keyVar+"}")
		}),
		note:   "gemini reads the configuration of a project only when you trust that folder",
		skills: ".agents/skills",
		start:  func(prompt string) []string { return []string{"--prompt-interactive", prompt} },
	},
}

// mcpAgentNames are the agents as a message lists them.
func mcpAgentNames() string {
	names := slices.Sorted(maps.Keys(mcpAgents))
	return strings.Join(names[:len(names)-1], ", ") + " or " + names[len(names)-1]
}

// openCodeFile is the file in dir that OpenCode reads: with comments or without.
func openCodeFile(dir string) string {
	if p := filepath.Join(dir, "opencode.jsonc"); exists(p) {
		return p
	}
	return filepath.Join(dir, "opencode.json")
}

func exists(path string) bool {
	_, err := os.Lstat(path)
	return err == nil
}

// editOpenCode knows both of its formats. Version 2 has the servers one level
// deeper, and still reads those of version 1, which reads only its own.
func editOpenCode(old []byte, srv mcpServer, orig []byte) ([]byte, error) {
	path := []string{"mcp", srv.name}
	var doc struct {
		MCP struct {
			Servers map[string]json.RawMessage `json:"servers"`
		} `json:"mcp"`
	}
	if json.Unmarshal(old, &doc) == nil && doc.MCP.Servers != nil {
		if _, one := doc.MCP.Servers["type"]; !one { // not a server with that name
			path = []string{"mcp", "servers", srv.name}
		}
	}
	// It would take a key that is refused for a server to log in at.
	fields := []jsonField{{"type", "remote"}, {"url", srv.url}, {"oauth", false}}
	return editServerJSON(old, orig, path, fields, "Bearer {file:"+srv.keyFile+"}")
}

// path is where the agent looks for its servers: of the project in dir, or of
// the user.
func (a mcpAgent) path(dir string) (string, error) {
	if dir != "" {
		if st, err := os.Stat(dir); err != nil {
			return "", fmt.Errorf("--dir: %w", err)
		} else if !st.IsDir() {
			return "", fmt.Errorf("--dir: %s is not a directory", dir)
		}
		if a.project == "opencode.json" {
			return openCodeFile(dir), nil
		}
		return filepath.Join(dir, a.project), nil
	}
	if a.user != nil {
		return a.user()
	}
	if a.dirVar != "" {
		if d := os.Getenv(a.dirVar); d != "" {
			return filepath.Join(d, a.moved), nil
		}
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, a.home), nil
}

// skillFile is where the agent reads the skill of sp: in the project in dir, or of
// the user.
func (a mcpAgent) skillFile(dir string) (string, error) {
	if dir != "" {
		return skillHome{skills: filepath.Join(dir, a.skills)}.file(), nil
	}
	homes, err := skillHomes()
	if err != nil {
		return "", err
	}
	if a.dirVar == "CLAUDE_CONFIG_DIR" {
		return homes[0].file(), nil
	}
	return homes[1].file(), nil
}

// editConfig puts what edit makes of the file at path in its place, in one
// step. A link stays a link, and the file keeps its mode. With check it only
// says whether that would work.
func editConfig(path string, check bool, edit func(old []byte) ([]byte, error)) (changed bool, err error) {
	// Agents write these files too while they run: what they put there between
	// the reading and the writing must not be lost.
	for range 5 {
		target, old, mode, err := readConfig(path)
		if err != nil {
			return false, err
		}
		updated, err := edit(old)
		if err != nil {
			return false, fmt.Errorf("%s: %w; it was not changed", path, err)
		}
		if bytes.Equal(old, updated) {
			return false, nil
		}
		if check {
			return true, nil
		}
		if err := os.MkdirAll(filepath.Dir(target), 0o700); err != nil {
			return false, err
		}
		if _, now, _, err := readConfig(path); err != nil {
			return false, err
		} else if !bytes.Equal(now, old) {
			continue
		}
		return true, writeAtomic(target, updated, mode)
	}
	return false, fmt.Errorf("%s keeps changing: close the agent that writes it and run this again", path)
}

// readConfig reads the file at path, which may not exist yet, and says where it
// really is.
func readConfig(path string) (target string, b []byte, mode fs.FileMode, err error) {
	target, err = filepath.EvalSymlinks(path)
	if errors.Is(err, fs.ErrNotExist) {
		if _, lerr := os.Lstat(path); lerr == nil {
			return "", nil, 0, fmt.Errorf("%s is a link to a file that doesn't exist", path)
		}
		return path, nil, 0o600, nil
	}
	if err != nil {
		return "", nil, 0, err
	}
	st, err := os.Stat(target)
	if err != nil {
		return "", nil, 0, err
	}
	if !st.Mode().IsRegular() {
		return "", nil, 0, fmt.Errorf("%s is not a regular file", path)
	}
	b, err = os.ReadFile(target)
	return target, b, st.Mode().Perm(), err
}

// editMCPJSON sets the server name under mcpServers, with fields and the
// Authorization header auth. Other fields that it has stay.
func editMCPJSON(old []byte, name string, fields [][2]string, auth string) ([]byte, error) {
	old = orObject(old)
	all := make([]jsonField, len(fields))
	for i, f := range fields {
		all[i] = jsonField{f[0], f[1]}
	}
	return editServerJSON(old, old, []string{"mcpServers", name}, all, auth)
}

func orObject(doc []byte) []byte {
	if len(bytes.TrimSpace(doc)) == 0 {
		return []byte("{}\n")
	}
	return doc
}

// withComments is edit for a file that may have comments and commas before a
// bracket: it reads the file without them, and changes the one with them.
func withComments(edit func(old []byte, srv mcpServer, orig []byte) ([]byte, error)) func([]byte, mcpServer) ([]byte, error) {
	return func(old []byte, srv mcpServer) ([]byte, error) {
		plain := blankComments(old, true)
		if len(bytes.TrimSpace(plain)) == 0 { // comments alone stay, before what is added
			if len(bytes.TrimSpace(old)) > 0 && !bytes.HasSuffix(old, []byte("\n")) {
				old = append(bytes.Clone(old), '\n')
			}
			if len(bytes.TrimSpace(old)) == 0 {
				old = nil
			}
			old = append(bytes.Clone(old), "{}\n"...)
			plain = blankComments(old, true)
		}
		return edit(plain, srv, old)
	}
}

// blankComments is JSON with comments as JSON of the same length: each comment is
// spaces, and with commas also each comma with nothing after it.
func blankComments(doc []byte, commas bool) []byte {
	out := bytes.Clone(doc)
	blank := func(from, to int) {
		for i := from; i < to; i++ {
			if out[i] != '\n' && out[i] != '\r' {
				out[i] = ' '
			}
		}
	}
	comma := -1 // the last one, while nothing came after it
	for i := 0; i < len(doc); i++ {
		switch c := doc[i]; {
		case c == '"':
			for i++; i < len(doc) && doc[i] != '"'; i++ {
				if doc[i] == '\\' {
					i++
				}
			}
			comma = -1
		case c == '/' && i+1 < len(doc) && doc[i+1] == '/':
			end := len(doc)
			if n := bytes.IndexAny(doc[i:], "\r\n"); n >= 0 {
				end = i + n
			}
			blank(i, end)
			i = end - 1
		case c == '/' && i+1 < len(doc) && doc[i+1] == '*':
			n := bytes.Index(doc[i+2:], []byte("*/"))
			if n < 0 {
				return out // not valid, and read as that
			}
			blank(i, i+2+n+2)
			i += 2 + n + 1
		case c == ',':
			comma = i
		case c == '}' || c == ']':
			if commas && comma >= 0 {
				out[comma] = ' '
			}
			comma = -1
		case c != ' ' && c != '\t' && c != '\r' && c != '\n':
			comma = -1
		}
	}
	return out
}

// A jsonField is a field and its value, a string or a bool.
type jsonField struct {
	name  string
	value any
}

// editServerJSON sets fields and the Authorization header auth of the server at
// path. It reads doc, which is the file without its comments, and makes each
// change at the same place of orig, the file as it is.
func editServerJSON(doc, orig []byte, path []string, fields []jsonField, auth string) ([]byte, error) {
	var top map[string]json.RawMessage
	if err := json.Unmarshal(doc, &top); err != nil || top == nil {
		if err == nil {
			err = errors.New("want an object")
		}
		return nil, fmt.Errorf("this is not the JSON of a configuration (%w)", err)
	}
	strict := bytes.Equal(doc, orig)
	set := func(value any, more ...string) error {
		start, end := bytes.IndexByte(doc, '{'), bytes.LastIndexByte(doc, '}')+1
		c, err := setJSON(doc[start:end], orig[start:end], slices.Concat(path, more), value, 0)
		if err != nil {
			return err
		}
		if orig = c.in(orig, start); !strict {
			doc = blankComments(orig, true)
		} else {
			doc = orig
		}
		return nil
	}
	for _, f := range fields {
		if err := set(f.value, f.name); err != nil {
			return nil, err
		}
	}
	if err := set(auth, "headers", "Authorization"); err != nil {
		return nil, err
	}
	return orig, nil
}

// A jsonChange puts text in the place of the bytes from from to to.
type jsonChange struct {
	from, to int
	text     []byte
}

// in makes the change in doc, where the object that it is of starts at start.
func (c jsonChange) in(doc []byte, start int) []byte {
	return bytes.Join([][]byte{doc[:start+c.from], c.text, doc[start+c.to:]}, nil)
}

// setJSON is the change that sets the value at path in the valid JSON object, and
// makes the objects on the way that are missing. All other bytes stay as they
// are. orig is the object with its comments.
func setJSON(object, orig []byte, path []string, value any, depth int) (jsonChange, error) {
	dec := json.NewDecoder(bytes.NewReader(object))
	if t, err := dec.Token(); err != nil || t != json.Delim('{') {
		return jsonChange{}, errors.New("want an object")
	}
	var first, last int // where the first member starts and the last one ends
	start, end := -1, -1
	for dec.More() {
		key, err := dec.Token()
		if err != nil {
			return jsonChange{}, err
		}
		if first == 0 {
			first = bytes.IndexByte(object, '"')
		}
		var v json.RawMessage
		if err := dec.Decode(&v); err != nil {
			return jsonChange{}, err
		}
		last = int(dec.InputOffset())
		if key == path[0] { // of two with the same name, the last one counts
			start, end = last-len(v), last
		}
	}
	if start >= 0 {
		if len(path) == 1 {
			var old any
			if err := json.Unmarshal(object[start:end], &old); err != nil {
				return jsonChange{}, err
			}
			if old == value {
				return jsonChange{}, nil
			}
			return jsonChange{start, end, marshalText(value, "", false)}, nil
		}
		c, err := setJSON(object[start:end], orig[start:end], path[1:], value, depth+1)
		if err != nil {
			return jsonChange{}, fmt.Errorf("%q: %w", path[0], err)
		}
		c.from, c.to = c.from+start, c.to+start
		return c, nil
	}

	v := value
	for i := len(path) - 1; i > 0; i-- {
		v = map[string]any{path[i]: v}
	}
	closing := "\n" + strings.Repeat("  ", depth)
	space, c := closing+"  ", jsonChange{from: 1, to: bytes.LastIndexByte(object, '}')}
	switch {
	case last > 0:
		space = string(object[1:first])
		if n := strings.LastIndexByte(space, '\n'); n >= 0 && !bytes.Equal(object[1:first], orig[1:first]) {
			space = space[n:] // without the lines of a comment
		}
		// After a comment beside the last member, which is about that one.
		rest := bytes.TrimRight(orig[last:c.to], " \t\r\n")
		if len(rest) > 0 && !strings.Contains(space, "\n") {
			space = "\n" + strings.Repeat("  ", depth+1)
		}
		c = jsonChange{from: last, to: last + len(rest), text: bytes.Clone(rest)}
		if !bytes.ContainsRune(blankComments(rest, false), ',') {
			c.text = append([]byte{','}, rest...)
		}
		closing = ""
	case len(bytes.TrimSpace(orig[c.from:c.to])) > 0: // comments in an object without members
		c.to = c.from
		closing = ""
	}
	_, prefix, lines := strings.Cut(space, "\n")
	if i := strings.LastIndexByte(prefix, '\n'); i >= 0 {
		prefix = prefix[i+1:]
	}
	c.text = append(c.text, space...)
	c.text = append(c.text, marshalText(path[0], "", false)...)
	c.text = append(c.text, ':')
	if lines {
		c.text = append(c.text, ' ')
	}
	c.text = append(c.text, marshalText(v, prefix, lines)...)
	c.text = append(c.text, closing...)
	return c, nil
}

// marshalText is v as JSON, whose lines after the first start with prefix.
func marshalText(v any, prefix string, lines bool) []byte {
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	if lines {
		indent := "  "
		if strings.HasPrefix(prefix, "\t") {
			indent = "\t"
		}
		enc.SetIndent(prefix, indent)
	}
	_ = enc.Encode(v) // strings and maps of them
	return bytes.TrimSpace(b.Bytes())
}

var tomlHeader = regexp.MustCompile(`^\s*\[`)

// editCodexTOML sets url and bearer_token_env_var of the table
// [mcp_servers.<name>], line by line, so that comments and the order of things
// stay. What came out is read again: only those two may differ.
func editCodexTOML(old []byte, srv mcpServer) ([]byte, error) {
	var want map[string]any
	if err := toml.Unmarshal(old, &want); err != nil {
		return nil, fmt.Errorf("this is not valid TOML (%w)", err)
	}
	if want == nil {
		want = map[string]any{}
	}
	table := want
	for _, key := range []string{"mcp_servers", srv.name} {
		next, ok := table[key].(map[string]any)
		if !ok {
			if table[key] != nil {
				return nil, fmt.Errorf("%s is not a table", key)
			}
			next = map[string]any{}
			table[key] = next
		}
		table = next
	}
	if table["url"] == srv.url && table["bearer_token_env_var"] == srv.keyVar {
		return old, nil
	}
	table["url"], table["bearer_token_env_var"] = srv.url, srv.keyVar

	fields := [][2]string{{"url", srv.url}, {"bearer_token_env_var", srv.keyVar}}
	section := fmt.Sprintf("[mcp_servers.%s]\n", srv.name)
	for _, f := range fields {
		section += fmt.Sprintf("%s = %q\n", f[0], f[1])
	}
	updated := editTOMLTable(string(old), srv.name, section, fields)

	var got map[string]any
	if err := toml.Unmarshal([]byte(updated), &got); err != nil || !reflect.DeepEqual(got, want) {
		return nil, fmt.Errorf("its MCP servers are written in a way that sp can't change safely; add this yourself:\n%s", section)
	}
	return []byte(updated), nil
}

func editTOMLTable(old, name, section string, fields [][2]string) string {
	quoted := regexp.QuoteMeta(name)
	header := regexp.MustCompile(`^\s*\[\s*["']?mcp_servers["']?\s*\.\s*["']?` + quoted + `["']?\s*\]\s*(#.*)?$`)
	lines := strings.SplitAfter(old, "\n")
	from := -1
	for i, l := range lines {
		if header.MatchString(strings.TrimRight(l, "\r\n")) {
			from = i
			break
		}
	}
	if from < 0 {
		if old != "" && !strings.HasSuffix(old, "\n") {
			old += "\n"
		}
		if strings.TrimSpace(old) != "" {
			old += "\n"
		}
		return old + section
	}
	to := from + 1
	for to < len(lines) && !tomlHeader.MatchString(lines[to]) {
		to++
	}
	if !strings.HasSuffix(lines[from], "\n") {
		lines[from] += "\n"
	}
	var added string
	for _, f := range fields {
		line := fmt.Sprintf("%s = %q\n", f[0], f[1])
		key := regexp.MustCompile(`^\s*["']?` + f[0] + `["']?\s*=`)
		found := false
		for i := from + 1; i < to; i++ {
			if key.MatchString(lines[i]) {
				lines[i], found = line, true
				break
			}
		}
		if !found {
			added += line
		}
	}
	lines[from] += added
	return strings.Join(lines, "")
}
