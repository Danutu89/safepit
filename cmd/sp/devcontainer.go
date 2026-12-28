package main

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/Danutu89/safepit/internal/client"
	"github.com/Danutu89/safepit/internal/proto"
)

// devcontainer is what Safepit takes from a devcontainer.json. A sandbox starts
// from a template and not from an image, so the image only helps to choose one.
type devcontainer struct {
	path      string // of the file
	project   string // the folder it is for
	template  string
	size      proto.Size // 0 = says nothing
	env       map[string]string
	folder    string // absolute, in the sandbox
	user      string // "" = says nothing
	commands  []devCommand
	ports     []devPort
	imageNote string   // why template was chosen
	notes     []string // what was left out, for the user
}

type devCommand struct {
	name string // the property it is from
	req  proto.ExecRequest
}

type devPort struct {
	port  int
	label string
}

const (
	maxDevcontainer  = 1 << 20
	defaultDevFolder = "/workspace"
)

// optionalValue is a flag that works alone and as --name=VALUE; joinValue makes
// "--name VALUE" work too.
type optionalValue struct {
	given bool
	value string
}

func (o *optionalValue) String() string   { return o.value }
func (o *optionalValue) IsBoolFlag() bool { return true }
func (o *optionalValue) Set(s string) error {
	o.given = true
	if s != "true" { // what the flag package says for one without a value
		o.value = s
	}
	return nil
}

// joinValue writes "--name VALUE" as "--name=VALUE".
func joinValue(args []string, name string) []string {
	var out []string
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "--" {
			return append(out, args[i:]...)
		}
		if (a == "--"+name || a == "-"+name) && i+1 < len(args) && !strings.HasPrefix(args[i+1], "-") {
			i++
			a += "=" + args[i]
		}
		out = append(out, a)
	}
	return out
}

// findDevcontainer returns the file for what --devcontainer names, and the
// folder of its project.
func findDevcontainer(given string) (file, project string, err error) {
	given = cmp.Or(given, ".")
	st, err := os.Stat(given)
	if err != nil {
		return "", "", err
	}
	if !st.IsDir() {
		abs, err := filepath.Abs(given)
		if err != nil {
			return "", "", err
		}
		// Also .devcontainer/devcontainer.json and .devcontainer/<name>/devcontainer.json.
		project = filepath.Dir(abs)
		for _, dir := range []string{project, filepath.Dir(project)} {
			if filepath.Base(dir) == ".devcontainer" {
				project = filepath.Dir(dir)
				break
			}
		}
		return abs, project, nil
	}
	for _, name := range []string{".devcontainer/devcontainer.json", ".devcontainer.json", "devcontainer.json"} {
		p := filepath.Join(given, name)
		if st, err := os.Stat(p); err == nil && !st.IsDir() {
			return findDevcontainer(p)
		} else if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return "", "", err
		}
	}
	return "", "", fmt.Errorf("%s has no .devcontainer/devcontainer.json and no .devcontainer.json", given)
}

// rawDevcontainer has the properties that are used. The others are looked up by
// name, to say that they were left out.
type rawDevcontainer struct {
	Image            string                     `json:"image"`
	Features         map[string]json.RawMessage `json:"features"`
	ContainerEnv     map[string]string          `json:"containerEnv"`
	RemoteEnv        map[string]*string         `json:"remoteEnv"` // null unsets
	WorkspaceFolder  string                     `json:"workspaceFolder"`
	ContainerUser    string                     `json:"containerUser"`
	RemoteUser       string                     `json:"remoteUser"`
	OnCreate         json.RawMessage            `json:"onCreateCommand"`
	UpdateContent    json.RawMessage            `json:"updateContentCommand"`
	PostCreate       json.RawMessage            `json:"postCreateCommand"`
	ForwardPorts     []json.RawMessage          `json:"forwardPorts"`
	PortsAttributes  map[string]json.RawMessage `json:"portsAttributes"`
	HostRequirements struct {
		CPUs    int    `json:"cpus"`
		Memory  string `json:"memory"`
		Storage string `json:"storage"`
	} `json:"hostRequirements"`
	Customizations struct {
		Safepit struct {
			Template string `json:"template"`
		} `json:"safepit"`
	} `json:"customizations"`
}

// leftOut are properties that change what the container is, and that a sandbox
// does not take over.
var leftOut = []string{
	"build", "dockerFile", "dockerComposeFile", "mounts", "workspaceMount", "runArgs", "appPort", "capAdd", "securityOpt", "privileged",
	"initializeCommand", "postStartCommand", "postAttachCommand",
}

func readDevcontainer(given string) (*devcontainer, error) {
	file, project, err := findDevcontainer(given)
	if err != nil {
		return nil, fmt.Errorf("--devcontainer: %w", err)
	}
	f, err := os.Open(file)
	if err != nil {
		return nil, fmt.Errorf("--devcontainer: %w", err)
	}
	defer f.Close()
	b, err := io.ReadAll(io.LimitReader(f, maxDevcontainer+1))
	if err != nil {
		return nil, fmt.Errorf("--devcontainer: %w", err)
	}
	if len(b) > maxDevcontainer {
		return nil, fmt.Errorf("--devcontainer: %s is larger than 1 MiB", file)
	}
	d, err := parseDevcontainer(b, project)
	if err != nil {
		return nil, sanitizeError(fmt.Errorf("--devcontainer: %s: %w", file, err))
	}
	d.path = file
	return d, nil
}

func parseDevcontainer(b []byte, project string) (*devcontainer, error) {
	b = plainJSON(b)
	var raw rawDevcontainer
	if err := json.Unmarshal(b, &raw); err != nil {
		return nil, err
	}
	var all map[string]json.RawMessage
	if err := json.Unmarshal(b, &all); err != nil {
		return nil, err
	}
	d := &devcontainer{project: project, env: map[string]string{}, user: cmp.Or(raw.RemoteUser, raw.ContainerUser)}
	for _, name := range leftOut {
		if _, ok := all[name]; ok {
			d.note("%s is not used", name)
		}
	}

	d.folder = defaultDevFolder
	if raw.WorkspaceFolder != "" {
		// The variables of the folder itself have no value yet.
		folder, missing := d.expand(raw.WorkspaceFolder, nil)
		if missing != "" || !path.IsAbs(folder) {
			return nil, fmt.Errorf("workspaceFolder %q: want an absolute path", raw.WorkspaceFolder)
		}
		d.folder = path.Clean(folder)
	}
	d.chooseTemplate(raw)
	if err := d.takeSize(raw); err != nil {
		return nil, err
	}

	set := func(from, k, v string) error {
		if !varName.MatchString(k) || strings.ContainsRune(v, 0) {
			return fmt.Errorf("%s: %q is not a variable", from, k)
		}
		if v, missing := d.expand(v, d.env); missing != "" {
			d.note("%s %s is not set: it needs %s. Pass it with -e, or a key with --secret", from, k, missing)
		} else {
			d.env[k] = v
		}
		return nil
	}
	for _, k := range slices.Sorted(maps.Keys(raw.ContainerEnv)) {
		if err := set("containerEnv", k, raw.ContainerEnv[k]); err != nil {
			return nil, err
		}
	}
	for _, k := range slices.Sorted(maps.Keys(raw.RemoteEnv)) {
		if v := raw.RemoteEnv[k]; v == nil {
			delete(d.env, k)
		} else if err := set("remoteEnv", k, *v); err != nil {
			return nil, err
		}
	}

	for _, c := range []struct {
		name string
		raw  json.RawMessage
	}{{"onCreateCommand", raw.OnCreate}, {"updateContentCommand", raw.UpdateContent}, {"postCreateCommand", raw.PostCreate}} {
		if err := d.addCommand(c.name, c.raw, true); err != nil {
			return nil, err
		}
	}
	for _, p := range raw.ForwardPorts {
		if err := d.addPort(p, raw.PortsAttributes); err != nil {
			return nil, err
		}
	}
	return d, nil
}

func (d *devcontainer) note(format string, args ...any) {
	d.notes = append(d.notes, fmt.Sprintf(format, args...))
}

// toolImages are words in the names of images whose languages coding-agent has.
var toolImages = regexp.MustCompile(`(^|[/:_-])(node|javascript|typescript|python|go|golang|universal|bun|postgres|redis)([/:._-]|[0-9]|$)`)

// plainImages are systems without tools, as base is.
var plainImages = regexp.MustCompile(`(^|/)(debian|ubuntu|base|base-debian|base-ubuntu|alpine|base-alpine)(:|@|$)`)

// chooseTemplate picks the template that is nearest to the image.
func (d *devcontainer) chooseTemplate(raw rawDevcontainer) {
	if t := raw.Customizations.Safepit.Template; t != "" {
		d.template = t
		return
	}
	docker := false
	for name := range raw.Features {
		docker = docker || strings.Contains(name, "/docker-in-docker") || strings.Contains(name, "/docker-outside-of-docker")
	}
	image := strings.ToLower(raw.Image)
	switch {
	case docker:
		d.template = "docker"
	case toolImages.MatchString(image):
		d.template = agentTemplate
	case plainImages.MatchString(image) && len(raw.Features) == 0:
		d.template = "base"
	default: // a Dockerfile, features or an image nobody knows: the one with the most tools
		d.template = agentTemplate
	}
	from := "it names no image"
	if raw.Image != "" {
		from = fmt.Sprintf("the image %s is not used", raw.Image)
	}
	d.imageNote = from
	if len(raw.Features) > 0 {
		d.note("features are not installed: %s", strings.Join(slices.Sorted(maps.Keys(raw.Features)), ", "))
	}
}

func (d *devcontainer) takeSize(raw rawDevcontainer) error {
	h := raw.HostRequirements
	if h.CPUs < 0 || h.CPUs > proto.MaxVCPUs {
		return fmt.Errorf("hostRequirements.cpus: want 1 to %d", proto.MaxVCPUs)
	}
	d.size.VCPUs = h.CPUs
	for _, f := range []struct {
		name, given string
		to          *int
	}{{"memory", h.Memory, &d.size.MemoryMiB}, {"storage", h.Storage, &d.size.DiskMiB}} {
		if f.given == "" {
			continue
		}
		var err error
		if *f.to, err = parseMiB(f.given); err != nil {
			return fmt.Errorf("hostRequirements.%s %q: %w", f.name, f.given, err)
		}
	}
	return nil
}

var devVariable = regexp.MustCompile(`\$\{([A-Za-z]+)(?::([^}:]*))?(?::([^}]*))?\}`)

// expand puts in the variables of the specification. Those of this computer's
// environment are never read, whoever wrote the file: a sandbox must not get a
// token because a repository asks for it. missing names the first one without a
// value.
func (d *devcontainer) expand(s string, env map[string]string) (out, missing string) {
	out = devVariable.ReplaceAllStringFunc(s, func(m string) string {
		p := devVariable.FindStringSubmatch(m)
		switch p[1] {
		case "localWorkspaceFolderBasename":
			return filepath.Base(d.project)
		case "containerWorkspaceFolder":
			if d.folder != "" {
				return d.folder
			}
		case "containerWorkspaceFolderBasename":
			if d.folder != "" {
				return path.Base(d.folder)
			}
		case "localWorkspaceFolder":
			return d.project
		case "containerEnv":
			if v, ok := env[p[2]]; ok {
				return v
			}
			if p[3] != "" {
				return p[3]
			}
		case "localEnv", "env":
			if p[3] != "" {
				return p[3]
			}
		default:
			return m
		}
		missing = cmp.Or(missing, m)
		return ""
	})
	return out, missing
}

// addCommand takes a string for the shell, a list of arguments, or an object of
// such commands, which run one after another in the order of their names.
func (d *devcontainer) addCommand(name string, raw json.RawMessage, top bool) error {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 || string(raw) == "null" {
		return nil
	}
	bad := fmt.Errorf("%s: want a string, a list of strings or an object of those", name)
	expand := func(s string) (string, error) {
		out, missing := d.expand(s, d.env)
		if missing != "" {
			return "", fmt.Errorf("%s: %s has no value here", name, missing)
		}
		return out, nil
	}
	var req proto.ExecRequest
	var err error
	switch raw[0] {
	case '"':
		var s string
		if json.Unmarshal(raw, &s) != nil {
			return bad
		}
		if strings.TrimSpace(s) == "" {
			return nil
		}
		if req.Shell, err = expand(s); err != nil {
			return err
		}
	case '[':
		if json.Unmarshal(raw, &req.Cmd) != nil {
			return bad
		}
		if len(req.Cmd) == 0 {
			return nil
		}
		for i := range req.Cmd {
			if req.Cmd[i], err = expand(req.Cmd[i]); err != nil {
				return err
			}
		}
	case '{':
		var m map[string]json.RawMessage
		if !top || json.Unmarshal(raw, &m) != nil {
			return bad
		}
		for _, k := range slices.Sorted(maps.Keys(m)) {
			if err := d.addCommand(name+"."+k, m[k], false); err != nil {
				return err
			}
		}
		return nil
	default:
		return bad
	}
	d.commands = append(d.commands, devCommand{name, req})
	return nil
}

func (d *devcontainer) addPort(raw json.RawMessage, attributes map[string]json.RawMessage) error {
	s := strings.Trim(string(raw), `"`)
	host, port, ok := strings.Cut(s, ":")
	if !ok {
		host, port = "localhost", s
	}
	n, err := strconv.Atoi(port)
	if err != nil || n < 1 || n > 65535 {
		return fmt.Errorf("forwardPorts: %s is not a port", raw)
	}
	if host != "localhost" && host != "127.0.0.1" {
		d.note("forwardPorts %s is another container, which a sandbox doesn't have", s)
		return nil
	}
	var a struct {
		Label string `json:"label"`
	}
	_ = json.Unmarshal(attributes[port], &a) // the label is only shown
	d.ports = append(d.ports, devPort{n, a.Label})
	return nil
}

// vars are the variables of the file, then those of over, which win.
func (d *devcontainer) vars(over map[string]string) map[string]string {
	env := maps.Clone(d.env)
	maps.Copy(env, over)
	return env
}

// resize puts the size that the file asks for in req, where no flag gave one.
func (d *devcontainer) resize(req *proto.CreateSandboxRequest) {
	req.VCPUs = cmp.Or(req.VCPUs, d.size.VCPUs)
	req.MemoryMiB = cmp.Or(req.MemoryMiB, d.size.MemoryMiB)
	req.DiskMiB = cmp.Or(req.DiskMiB, d.size.DiskMiB)
}

func (d *devcontainer) sayNotes(upload bool) {
	if d.template != "" && d.imageNote != "" {
		fmt.Fprintf(cliErr, "sp: devcontainer: %s: the sandbox starts from the template %s (--template chooses another)\n",
			sanitizeCell(d.imageNote), sanitizeCell(d.template))
	}
	for _, n := range d.notes {
		fmt.Fprintln(cliErr, "sp: devcontainer:", sanitizeCell(n))
	}
	if len(d.commands) > 0 && !upload {
		fmt.Fprintf(cliErr, "sp: devcontainer: its commands run without the files of the project: --upload copies %s to %s first\n",
			sanitizeCell(d.project), sanitizeCell(d.folder))
	}
}

// setUp makes the folder, copies the project with upload, and runs the commands.
func (d *devcontainer) setUp(ctx context.Context, base string, c *client.Client, id string, upload bool) error {
	user, err := d.findUser(ctx, base, c, id)
	if err != nil {
		return err
	}
	// From "/" and relative: with the local runtime that is the sandbox's own.
	folder := cmp.Or(strings.TrimPrefix(d.folder, "/"), ".")
	do := func(what, script string, args ...string) error {
		res, err := c.Exec(ctx, id, proto.ExecRequest{Cmd: append([]string{"sh", "-c", script, "sh"}, args...), Cwd: "/"})
		if err != nil {
			return cliError(base, err)
		}
		if res.ExitCode != 0 {
			return sanitizeError(fmt.Errorf("%s: %s", what, cmp.Or(strings.TrimSpace(res.Stderr), res.Error, "it failed")))
		}
		return nil
	}
	if err := do("make "+d.folder, `mkdir -p "./$1"`, folder); err != nil {
		return err
	}
	if upload {
		fmt.Fprintf(cliErr, "sp: copying %s to %s...\n", sanitizeCell(d.project), sanitizeCell(d.folder))
		// With the separator at the end: what is in it, not the folder.
		if err := uploadDir(ctx, base, c, id, strings.TrimSuffix(d.project, string(filepath.Separator))+string(filepath.Separator), d.folder); err != nil {
			return fmt.Errorf("copy the project: %w", err)
		}
	}
	if user != "" && folder != "." {
		script := `chown "$1" "./$2"`
		if upload {
			script = `chown -R "$1" "./$2"`
		}
		if err := do("give "+d.folder+" to "+user, script, user, folder); err != nil {
			return err
		}
	}
	for _, cmd := range d.commands {
		req := cmd.req
		req.Cwd, req.User = d.folder, user
		if err := setupCommand(ctx, base, c, id, cmd.name, req); err != nil {
			return err
		}
	}
	return d.sayPorts(ctx, base, c, id)
}

// findUser returns who the commands run as: the user of the file if the template
// has them, else dev, whom the templates for people have, else root ("").
func (d *devcontainer) findUser(ctx context.Context, base string, c *client.Client, id string) (string, error) {
	if d.user == "root" {
		return "", nil
	}
	for _, u := range slices.Compact([]string{cmp.Or(d.user, "dev"), "dev"}) {
		res, err := c.Exec(ctx, id, proto.ExecRequest{Cmd: []string{"id", "-u", "--", u}, Cwd: "/"})
		if err != nil {
			return "", cliError(base, err)
		}
		if res.ExitCode == 0 {
			return u, nil
		}
	}
	return "", nil
}

func (d *devcontainer) sayPorts(ctx context.Context, base string, c *client.Client, id string) error {
	for _, p := range d.ports {
		u, err := c.PreviewURL(ctx, id, p.port)
		var ae *client.APIError
		if errors.As(err, &ae) && ae.StatusCode < 500 { // a port that has no preview
			fmt.Fprintf(cliErr, "Port %d: %s\n", p.port, sanitizeCell(ae.Message))
			continue
		}
		if err != nil {
			return cliError(base, err)
		}
		if _, err := url.Parse(u); err != nil {
			return sanitizeError(err)
		}
		label := ""
		if p.label != "" {
			label = " (" + sanitizeCell(p.label) + ")"
		}
		fmt.Fprintf(cliErr, "Port %d%s: %s\n", p.port, label, sanitizeCell(u))
	}
	return nil
}

// plainJSON blanks the comments of JSON with comments and the commas before a
// closing bracket. All else stays where it was, so errors give the right place.
func plainJSON(b []byte) []byte {
	out := bytes.Clone(bytes.TrimPrefix(b, []byte("\ufeff")))
	comma := -1 // the last thing that isn't blank, when it is a comma
	for i := 0; i < len(out); i++ {
		switch c := out[i]; {
		case c == '"':
			for i++; i < len(out) && out[i] != '"'; i++ {
				if out[i] == '\\' {
					i++
				}
			}
			comma = -1
		case c == '/' && i+1 < len(out) && out[i+1] == '/':
			for ; i < len(out) && out[i] != '\n'; i++ {
				out[i] = ' '
			}
		case c == '/' && i+1 < len(out) && out[i+1] == '*':
			end := bytes.Index(out[i+2:], []byte("*/"))
			if end < 0 {
				return out // the decoder says that it is no JSON
			}
			for end += i + 4; i < end; i++ {
				if out[i] != '\n' {
					out[i] = ' '
				}
			}
			i--
		case c == ',':
			comma = i
		case c == '}' || c == ']':
			if comma >= 0 {
				out[comma] = ' '
			}
			comma = -1
		case c != ' ' && c != '\t' && c != '\n' && c != '\r':
			comma = -1
		}
	}
	return out
}
