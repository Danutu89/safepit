package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"strings"

	"github.com/pelletier/go-toml/v2"
)

// The configuration files of coding agents, as far as MCP servers go. They
// belong to the user: an edit changes the bytes of one server and no others.

// mcpServer is a server as an agent has to know it. The key is in the
// environment variable keyVar of the agent.
type mcpServer struct{ name, url, keyVar string }

type mcpAgent struct {
	// home is the file in the home directory. dirVar is the variable that moves
	// the folder of the agent, and moved the file in that folder.
	home, dirVar, moved string
	project             string // the file in a project
	edit                func(old []byte, srv mcpServer) ([]byte, error)
	note                string // about a project
	skills              string // the folder of its skills, in a project; see skillHomes
}

var mcpAgents = map[string]mcpAgent{
	"claude": {
		home: ".claude.json", dirVar: "CLAUDE_CONFIG_DIR", moved: ".claude.json", project: ".mcp.json",
		edit: func(old []byte, srv mcpServer) ([]byte, error) {
			return editMCPJSON(old, srv.name, [][2]string{{"type", "http"}, {"url", srv.url}}, "Bearer ${"+srv.keyVar+"}")
		},
		note:   "claude asks once whether to trust the servers of a project",
		skills: ".claude/skills",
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
	},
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
		return filepath.Join(dir, a.project), nil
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
	doc := old
	if len(bytes.TrimSpace(doc)) == 0 {
		doc = []byte("{}\n")
	}
	var top map[string]json.RawMessage
	if err := json.Unmarshal(doc, &top); err != nil || top == nil {
		if err == nil {
			err = errors.New("want an object")
		}
		return nil, fmt.Errorf("this is not the JSON of a configuration (%w)", err)
	}
	start := bytes.IndexByte(doc, '{')
	end := bytes.LastIndexByte(doc, '}') + 1
	object := doc[start:end]
	set := func(value string, path ...string) (err error) {
		object, err = setJSON(object, append([]string{"mcpServers", name}, path...), value, 0)
		return err
	}
	for _, f := range fields {
		if err := set(f[1], f[0]); err != nil {
			return nil, err
		}
	}
	if err := set(auth, "headers", "Authorization"); err != nil {
		return nil, err
	}
	return bytes.Join([][]byte{doc[:start], object, doc[end:]}, nil), nil
}

// setJSON sets the string at path in the valid JSON object, and makes the
// objects on the way that are missing. All other bytes stay as they are.
func setJSON(object []byte, path []string, value string, depth int) ([]byte, error) {
	dec := json.NewDecoder(bytes.NewReader(object))
	if t, err := dec.Token(); err != nil || t != json.Delim('{') {
		return nil, errors.New("want an object")
	}
	var first, last int // where the first member starts and the last one ends
	start, end := -1, -1
	for dec.More() {
		key, err := dec.Token()
		if err != nil {
			return nil, err
		}
		if first == 0 {
			first = bytes.IndexByte(object, '"')
		}
		var v json.RawMessage
		if err := dec.Decode(&v); err != nil {
			return nil, err
		}
		last = int(dec.InputOffset())
		if key == path[0] { // of two with the same name, the last one counts
			start, end = last-len(v), last
		}
	}
	if start >= 0 {
		var updated []byte
		if len(path) == 1 {
			var old any
			if err := json.Unmarshal(object[start:end], &old); err != nil {
				return nil, err
			}
			if old == value {
				return object, nil
			}
			updated = marshalText(value, "", false)
		} else {
			var err error
			if updated, err = setJSON(object[start:end], path[1:], value, depth+1); err != nil {
				return nil, fmt.Errorf("%q: %w", path[0], err)
			}
		}
		return bytes.Join([][]byte{object[:start], updated, object[end:]}, nil), nil
	}

	var v any = value
	for i := len(path) - 1; i > 0; i-- {
		v = map[string]any{path[i]: v}
	}
	space, before, after := "\n"+strings.Repeat("  ", depth+1), object[:1], []byte("\n"+strings.Repeat("  ", depth)+"}")
	if last > 0 {
		space = string(object[1:first])
		before, after = append(bytes.Clone(object[:last]), ','), object[last:]
	}
	_, prefix, lines := strings.Cut(space, "\n")
	if i := strings.LastIndexByte(prefix, '\n'); i >= 0 {
		prefix = prefix[i+1:]
	}
	member := append([]byte(space), marshalText(path[0], "", false)...)
	member = append(member, ':')
	if lines {
		member = append(member, ' ')
	}
	member = append(member, marshalText(v, prefix, lines)...)
	return bytes.Join([][]byte{before, member, after}, nil), nil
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
