//go:build linux || darwin

package main

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"math/rand/v2"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Danutu89/safepit/internal/proto"
)

// TestSequence runs random operations against a real `sp server` through the
// CLI and both SDKs. They must see the same thing, and what the model says.
//
// A failure prints the seed; SAFEPIT_SEQ_SEED=<seed> runs that sequence again.
// SAFEPIT_SEQ_MINUTES=<n> goes on with the next seeds for n minutes. A client
// whose tools are not on the machine is left out.
func TestSequence(t *testing.T) {
	seed := uint64(1)
	if v := os.Getenv("SAFEPIT_SEQ_SEED"); v != "" {
		n, err := strconv.ParseUint(v, 10, 64)
		if err != nil {
			t.Fatal(err)
		}
		seed = n
	}
	minutes, _ := strconv.ParseFloat(os.Getenv("SAFEPIT_SEQ_MINUTES"), 64)
	stop := time.Now().Add(time.Duration(minutes * float64(time.Minute)))

	gateway, key := startServerProcess(t, "--listen=127.0.0.1:0")
	home := t.TempDir()
	env := slices.DeleteFunc(os.Environ(), func(kv string) bool { return strings.HasPrefix(kv, "SAFEPIT_") })
	if os.Getenv("GORACE") == "" {
		// Under -race every process waits a second before it ends.
		env = append(env, "GORACE=atexit_sleep_ms=0")
	}
	env = append(env, "SAFEPIT_URL="+gateway, "SAFEPIT_API_KEY="+key, "HOME="+home, "XDG_CONFIG_HOME="+home)
	drivers := startDrivers(t, env)

	ops, count := map[string]int{}, 0
	for ; count == 0 || time.Now().Before(stop); count++ {
		s := &sequence{
			t: t, seed: seed + uint64(count), env: env, drivers: drivers, ops: ops,
			rnd:   rand.New(rand.NewPCG(seed+uint64(count), 0)),
			boxes: map[string]*seqBox{},
		}
		s.run(60)
	}
	t.Logf("%d sequences from seed %d, operations: %v", count, seed, ops)
}

// seqDriver is a process that runs operations with one of the SDKs.
type seqDriver struct {
	name string
	in   io.Writer
	out  *bufio.Reader
}

type seqOp struct {
	Op        string            `json:"op"`
	ID        string            `json:"id,omitempty"`
	Path      string            `json:"path,omitempty"`
	Data      []byte            `json:"data,omitempty"`
	Mode      *int              `json:"mode,omitempty"`
	Cmd       []string          `json:"cmd,omitempty"`
	Shell     string            `json:"shell,omitempty"`
	Cwd       string            `json:"cwd,omitempty"`
	Env       map[string]string `json:"env,omitempty"`
	Stdin     string            `json:"stdin,omitempty"`
	TimeoutMs int               `json:"timeout_ms,omitempty"`
	Metadata  map[string]string `json:"metadata,omitempty"`
}

type seqAnswer struct {
	Value  any    `json:"value"`
	Status int    `json:"status"` // of an API error
	Error  string `json:"error"`
	Fail   string `json:"fail"` // any other error
}

func startDrivers(t *testing.T, env []string) []*seqDriver {
	t.Helper()
	sdk, err := filepath.Abs("../../sdk")
	if err != nil {
		t.Fatal(err)
	}
	python := filepath.Join(sdk, "python/.venv/bin/python")
	script := filepath.Join(sdk, "python/tests/sequence_driver.py")
	var drivers []*seqDriver
	for _, d := range []struct {
		name string
		argv []string
	}{
		{"typescript", []string{"bun", filepath.Join(sdk, "typescript/test/sequence_driver.ts")}},
		{"python", []string{python, script}},
		{"python async", []string{python, script, "async"}},
	} {
		if _, err := exec.LookPath(d.argv[0]); err != nil {
			t.Logf("without the %s SDK: %v", d.name, err)
			continue
		}
		c := exec.Command(d.argv[0], d.argv[1:]...)
		c.Env = append(slices.Clone(env), "PYTHONPATH="+filepath.Join(sdk, "python/src"), "PYTHONDONTWRITEBYTECODE=1")
		c.Stderr = os.Stderr
		in, err := c.StdinPipe()
		if err != nil {
			t.Fatal(err)
		}
		out, err := c.StdoutPipe()
		if err != nil {
			t.Fatal(err)
		}
		if err := c.Start(); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			in.Close()
			kill := time.AfterFunc(10*time.Second, func() { c.Process.Kill() })
			defer kill.Stop()
			if err := c.Wait(); err != nil {
				t.Errorf("%s driver: %v", d.name, err)
			}
		})
		drivers = append(drivers, &seqDriver{name: d.name, in: in, out: bufio.NewReader(out)})
	}
	return drivers
}

func (d *seqDriver) do(op seqOp) (seqAnswer, error) {
	var a seqAnswer
	line, err := json.Marshal(op)
	if err != nil {
		return a, err
	}
	if _, err := d.in.Write(append(line, '\n')); err != nil {
		return a, err
	}
	if line, err = d.out.ReadBytes('\n'); err != nil {
		return a, err
	}
	return a, json.Unmarshal(line, &a)
}

type seqFile struct {
	data string
	mode fs.FileMode
}

// seqBox is what a sandbox must hold. Paths are absolute.
type seqBox struct {
	id    string
	env   map[string]string
	files map[string]seqFile
	dirs  map[string]bool
}

func (b *seqBox) write(p string, f seqFile) {
	b.files[p] = f
	for d := path.Dir(p); d != "/"; d = path.Dir(d) {
		b.dirs[d] = true
	}
}

func (b *seqBox) remove(p string) {
	in := func(k string) bool { return k == p || strings.HasPrefix(k, p+"/") }
	maps.DeleteFunc(b.files, func(k string, _ seqFile) bool { return in(k) })
	maps.DeleteFunc(b.dirs, func(k string, _ bool) bool { return in(k) })
}

type sequence struct {
	t       *testing.T
	seed    uint64
	rnd     *rand.Rand
	env     []string
	drivers []*seqDriver
	ops     map[string]int
	boxes   map[string]*seqBox
	order   []string // the ids in boxes, oldest first: ids are random, so sorting them would not repeat
	killed  []string
	log     []string
}

func (s *sequence) fatalf(format string, args ...any) {
	s.t.Helper()
	s.t.Fatalf("SAFEPIT_SEQ_SEED=%d: %s\nlast operations:\n%s", s.seed, fmt.Sprintf(format, args...),
		strings.Join(s.log[max(0, len(s.log)-15):], "\n"))
}

func (s *sequence) note(format string, args ...any) {
	line := fmt.Sprintf(format, args...)
	if len(line) > 600 {
		line = line[:600] + "…"
	}
	s.log = append(s.log, line)
}

// all runs op with every SDK at once and returns their one answer.
func (s *sequence) all(op seqOp) seqAnswer {
	s.t.Helper()
	line, _ := json.Marshal(op)
	s.note("all: %s", line)
	s.ops[op.Op]++
	answers, errs := make([]seqAnswer, len(s.drivers)), make([]error, len(s.drivers))
	var wg sync.WaitGroup
	for i, d := range s.drivers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			answers[i], errs[i] = d.do(op)
		}()
	}
	wg.Wait()
	for i, d := range s.drivers {
		if errs[i] != nil {
			s.fatalf("%s driver: %v", d.name, errs[i])
		}
		if answers[i].Fail != "" {
			s.fatalf("%s: %.2000s", d.name, answers[i].Fail)
		}
		if !reflect.DeepEqual(answers[0], answers[i]) {
			s.fatalf("%s got\n%.3000q\n%s got\n%.3000q", s.drivers[0].name, fmt.Sprint(answers[0]), d.name, fmt.Sprint(answers[i]))
		}
	}
	return answers[0]
}

// one runs op with one of the SDKs.
func (s *sequence) one(op seqOp) seqAnswer {
	s.t.Helper()
	d := s.drivers[s.rnd.IntN(len(s.drivers))]
	line, _ := json.Marshal(op)
	s.note("%s: %s", d.name, line)
	s.ops[op.Op]++
	a, err := d.do(op)
	if err != nil {
		s.fatalf("%s driver: %v", d.name, err)
	}
	if a.Fail != "" || a.Status != 0 {
		s.fatalf("%s: %+v", d.name, a)
	}
	return a
}

// cli runs `sp args...` as its own process.
func (s *sequence) cli(stdin string, args ...string) (code int, stdout, stderr string) {
	s.t.Helper()
	s.note("cli: %q", args)
	s.ops["cli "+args[0]]++
	raw, err := json.Marshal(args)
	if err != nil {
		s.t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	c := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestUsageHelper$")
	c.Env = append(slices.Clone(s.env), "SAFEPIT_TEST_USAGE_ARGS="+string(raw))
	c.Stdin = strings.NewReader(stdin)
	var out, errOut bytes.Buffer
	c.Stdout, c.Stderr = &out, &errOut
	var ee *exec.ExitError
	if err := c.Run(); err != nil && !errors.As(err, &ee) {
		s.fatalf("sp %q: %v", args, err)
	}
	return c.ProcessState.ExitCode(), out.String(), errOut.String()
}

func (s *sequence) cliOK(args ...string) string {
	s.t.Helper()
	code, out, errOut := s.cli("", args...)
	if code != 0 {
		s.fatalf("sp %q: exit %d: %s", args, code, errOut)
	}
	return out
}

// viaCLI says whether the CLI makes the next change, instead of an SDK.
func (s *sequence) viaCLI() bool { return len(s.drivers) == 0 || s.rnd.IntN(3) == 0 }

func (s *sequence) chance(oneIn int) bool { return s.rnd.IntN(oneIn) == 0 }

func pick[T any](s *sequence, from []T) T { return from[s.rnd.IntN(len(from))] }

// No two of these are one name on a disk that ignores case, and no file name
// is a directory name too.
var (
	seqFiles = []string{
		"a", "b c", "é", "-dash", "x?y#z%20", "new\nline", "tab\t", "esc\x1b[31m", `q'"$`, "%2e%2e", "+p&=",
		"\u202ertl", "~", "sb1:x", "😀", "..h", "...", `back\slash`, "-", "*", strings.Repeat("L", 200), " ", "a.b;c",
	}
	seqDirs  = []string{"d", "dé", "d -x", "d%2f", "d:1", ".d", "d\n2", "d?q"}
	seqRunes = []rune("abc =:/\\\"'$`\n\r\t\x01\x1b\x7f\u0085éß€\u0301\u200d\u2028\u2029\ufeff\ufffd漢😀\U0010ffff&<>%+")
)

func (s *sequence) text(limit int) string {
	r := make([]rune, s.rnd.IntN(limit+1))
	for i := range r {
		r[i] = pick(s, seqRunes)
	}
	return string(r)
}

func (s *sequence) texts(names []string) map[string]string {
	m := map[string]string{}
	for range s.rnd.IntN(4) {
		m[pick(s, names)] = s.text(12)
	}
	return m
}

func (s *sequence) bytes() string {
	size := s.rnd.IntN(64)
	switch s.rnd.IntN(12) {
	case 0:
		size = 0
	case 1:
		size = s.rnd.IntN(300 << 10)
	}
	if s.chance(2) {
		return s.text(min(size, 4096))
	}
	b := make([]byte, size)
	for i := range b {
		b[i] = byte(s.rnd.Uint32())
	}
	return string(b)
}

func (s *sequence) mode() fs.FileMode { return fs.FileMode(s.rnd.IntN(0o1000) | 0o600) }

// newPath returns an absolute path for a file.
func (s *sequence) newPath() string {
	p := "/"
	for range s.rnd.IntN(3) {
		p = path.Join(p, pick(s, seqDirs))
	}
	return path.Join(p, pick(s, seqFiles))
}

// spell writes the absolute path p in one of the ways the API takes.
func (s *sequence) spell(p string) string {
	switch s.rnd.IntN(6) {
	case 0:
		return p[1:] // relative to the working directory, which is the root here
	case 1:
		return "." + p
	case 2:
		return "/no/.." + p
	case 3:
		return "/.." + strings.ReplaceAll(p, "/", "//")
	}
	return p
}

func (s *sequence) box() *seqBox {
	return s.boxes[pick(s, s.order)]
}

func (s *sequence) run(steps int) {
	s.t.Helper()
	s.create()
	for range steps {
		if len(s.boxes) == 0 {
			s.create()
		}
		switch s.rnd.IntN(22) {
		case 0:
			if len(s.boxes) < 4 {
				s.create()
			}
		case 1:
			if len(s.boxes) < 4 && len(s.drivers) > 0 {
				s.fork()
			}
		case 2:
			if s.chance(2) {
				s.kill()
			}
		case 3, 4, 5, 6, 7:
			s.write()
		case 8:
			s.delete()
		case 9, 10:
			s.read(s.box(), s.newPath())
		case 11, 12:
			s.list(s.box(), s.anyDir())
		case 13:
			s.download(s.box())
		case 14:
			s.upload()
		case 15:
			s.odd()
		case 16:
			s.gone()
		default:
			s.exec()
		}
	}
	for _, id := range s.order {
		b := s.boxes[id]
		for _, p := range slices.Sorted(maps.Keys(b.files)) {
			s.read(b, p)
		}
		s.download(b)
	}
	s.same()
	for len(s.boxes) > 0 {
		s.kill()
	}
	s.gone()
}

func (s *sequence) create() {
	s.t.Helper()
	b := &seqBox{env: s.texts([]string{"A_1", "a_1", "EMPTY", "Z"}), files: map[string]seqFile{}, dirs: map[string]bool{}}
	meta := s.texts([]string{"k", "k 2", "é", "__proto__", "constructor", "a.b/c"})
	if s.viaCLI() {
		args := []string{"create"}
		for _, k := range slices.Sorted(maps.Keys(b.env)) {
			args = append(args, "-e", k+"="+b.env[k])
		}
		for _, k := range slices.Sorted(maps.Keys(meta)) {
			args = append(args, "--metadata", k+"="+meta[k])
		}
		b.id = strings.TrimSuffix(s.cliOK(args...), "\n")
	} else {
		b.id = field2(s, s.one(seqOp{Op: "create", Env: b.env, Metadata: meta}), "id")
	}
	s.boxes[b.id] = b
	s.order = append(s.order, b.id)
	s.metadata(b.id, meta)
}

func field2(s *sequence, a seqAnswer, name string) string {
	s.t.Helper()
	v, ok := a.Value.(map[string]any)[name].(string)
	if !ok || v == "" {
		s.fatalf("no %s in %v", name, a.Value)
	}
	return v
}

// metadata checks the metadata every client shows for a sandbox.
func (s *sequence) metadata(id string, want map[string]string) {
	s.t.Helper()
	if len(s.drivers) > 0 {
		got := s.all(seqOp{Op: "get", ID: id})
		m, _ := got.Value.(map[string]any)["metadata"].(map[string]any)
		if len(m) != len(want) {
			s.fatalf("metadata %q, want %q", m, want)
		}
		for k, v := range want {
			if m[k] != v {
				s.fatalf("metadata %q, want %q", m, want)
			}
		}
	}
	for _, sb := range s.cliList() {
		if sb.ID == id && !maps.Equal(sb.Metadata, want) {
			s.fatalf("sp ls shows metadata %q, want %q", sb.Metadata, want)
		}
	}
}

type seqListed struct {
	ID       string            `json:"id"`
	State    string            `json:"state"`
	Metadata map[string]string `json:"metadata"`
}

func (s *sequence) cliList() []seqListed {
	s.t.Helper()
	var list []seqListed
	if err := json.Unmarshal([]byte(s.cliOK("ls", "--json")), &list); err != nil {
		s.fatalf("sp ls --json: %v", err)
	}
	return list
}

// same checks that every client lists the sandboxes of the model.
func (s *sequence) same() {
	s.t.Helper()
	want := slices.Sorted(maps.Keys(s.boxes))
	var got []string
	for _, sb := range s.cliList() {
		got = append(got, sb.ID)
	}
	slices.Sort(got)
	if !slices.Equal(got, want) {
		s.fatalf("sp ls shows %q, want %q", got, want)
	}
	if len(s.drivers) == 0 {
		return
	}
	if ids, _ := s.all(seqOp{Op: "ids"}).Value.([]any); fmt.Sprint(ids) != fmt.Sprint(want) {
		s.fatalf("the SDKs list %q, want %q", ids, want)
	}
}

func (s *sequence) fork() {
	s.t.Helper()
	from := s.box()
	meta := s.texts([]string{"k", "fork"})
	a := s.one(seqOp{Op: "fork", ID: from.id, Metadata: meta})
	b := &seqBox{id: field2(s, a, "id"), env: from.env, files: maps.Clone(from.files), dirs: maps.Clone(from.dirs)}
	s.boxes[b.id] = b
	s.order = append(s.order, b.id)
	if len(meta) > 0 {
		want := maps.Clone(meta)
		want[proto.ForkOf] = from.id
		s.metadata(b.id, want)
	}
	s.download(b)
}

func (s *sequence) kill() {
	s.t.Helper()
	b := s.box()
	if s.viaCLI() {
		s.cliOK("rm", b.id)
	} else {
		s.one(seqOp{Op: "kill", ID: b.id})
	}
	delete(s.boxes, b.id)
	s.order = slices.DeleteFunc(s.order, func(id string) bool { return id == b.id })
	s.killed = append(s.killed, b.id)
	s.same()
}

// gone checks that a killed sandbox is 404 for everyone, whatever they ask.
func (s *sequence) gone() {
	s.t.Helper()
	if len(s.killed) == 0 {
		return
	}
	id := pick(s, s.killed)
	op := pick(s, []string{"get", "exec", "stream", "read", "write", "list", "delete", "fork", "kill"})
	if len(s.drivers) > 0 {
		if a := s.all(seqOp{Op: op, ID: id, Path: "a", Cmd: []string{"true"}}); a.Status != 404 {
			s.fatalf("%s on a killed sandbox: %+v", op, a)
		}
	}
	args := pick(s, [][]string{{"exec", id, "--", "true"}, {"rm", id}, {"cp", id + ":/a", filepath.Join(s.t.TempDir(), "x")}})
	want := 1
	if args[0] == "exec" {
		want = 125 // 1 could be the command's own
	}
	if code, _, errOut := s.cli("", args...); code != want || !strings.Contains(errOut, "404") {
		s.fatalf("sp %q on a killed sandbox: exit %d, %q", args, code, errOut)
	}
}

func (s *sequence) write() {
	s.t.Helper()
	b, p := s.box(), s.newPath()
	f := seqFile{data: s.bytes(), mode: s.mode()}
	if s.viaCLI() {
		local := filepath.Join(s.t.TempDir(), "f")
		s.writeLocal(local, f)
		s.cliOK("cp", local, b.id+":"+s.spell(p))
	} else {
		op := seqOp{Op: "write", ID: b.id, Path: s.spell(p), Data: []byte(f.data)}
		if s.chance(3) {
			// Without a mode a file keeps the one it has.
			f.mode = 0o644
			if old, ok := b.files[p]; ok {
				f.mode = old.mode
			}
		} else {
			mode := int(f.mode)
			op.Mode = &mode
		}
		a := s.one(op)
		if want := map[string]any{"path": p, "size": float64(len(f.data))}; !reflect.DeepEqual(a.Value, want) {
			s.fatalf("write answered %q, want %q", a.Value, want)
		}
	}
	b.write(p, f)
	s.read(b, p)
}

func (s *sequence) writeLocal(p string, f seqFile) {
	s.t.Helper()
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		s.t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(f.data), 0o600); err != nil {
		s.t.Fatal(err)
	}
	if err := os.Chmod(p, f.mode); err != nil {
		s.t.Fatal(err)
	}
}

func (s *sequence) delete() {
	s.t.Helper()
	b, p := s.box(), s.newPath()
	if s.chance(3) {
		p = s.anyDir()
	}
	if p == "/" {
		return
	}
	if s.viaCLI() {
		s.cliOK("exec", b.id, "--", "rm", "-rf", "--", "."+p)
	} else {
		s.one(seqOp{Op: "delete", ID: b.id, Path: s.spell(p)})
	}
	b.remove(p)
	s.list(b, path.Dir(p))
}

func (s *sequence) read(b *seqBox, p string) {
	s.t.Helper()
	f, ok := b.files[p]
	if len(s.drivers) > 0 {
		a := s.all(seqOp{Op: "read", ID: b.id, Path: s.spell(p)})
		var want seqAnswer
		if ok {
			raw, _ := json.Marshal([]byte(f.data))
			json.Unmarshal(raw, &want.Value)
		} else {
			want.Status, want.Error = 404, a.Error
		}
		if !reflect.DeepEqual(a, want) {
			s.fatalf("read %q: %.500q, want %.500q", p, fmt.Sprint(a), fmt.Sprint(want))
		}
	}
	local := filepath.Join(s.t.TempDir(), "f")
	code, _, errOut := s.cli("", "cp", b.id+":"+s.spell(p), local)
	if !ok {
		if _, err := os.Lstat(local); code != 1 || !strings.Contains(errOut, "404") || !os.IsNotExist(err) {
			s.fatalf("sp cp of a missing file %q: exit %d, %q (%v)", p, code, errOut, err)
		}
		return
	}
	if code != 0 {
		s.fatalf("sp cp of %q: exit %d, %s", p, code, errOut)
	}
	s.checkLocal(local, f)
}

func (s *sequence) checkLocal(p string, want seqFile) {
	s.t.Helper()
	st, err := os.Lstat(p)
	if err != nil {
		s.fatalf("%v", err)
	}
	data, err := os.ReadFile(p)
	if err != nil {
		s.fatalf("%v", err)
	}
	if string(data) != want.data || st.Mode() != want.mode {
		s.fatalf("%q came as %d bytes %v, want %d bytes %v", p, len(data), st.Mode(), len(want.data), want.mode)
	}
}

func (s *sequence) anyDir() string {
	p := "/"
	for range s.rnd.IntN(3) {
		p = path.Join(p, pick(s, seqDirs))
	}
	return p
}

func (s *sequence) list(b *seqBox, dir string) {
	s.t.Helper()
	if len(s.drivers) == 0 {
		return
	}
	a := s.all(seqOp{Op: "list", ID: b.id, Path: s.spell(dir) + "/"})
	if dir != "/" && !b.dirs[dir] {
		if a.Status != 404 {
			s.fatalf("list of the missing %q: %+v", dir, a)
		}
		return
	}
	want := map[string]string{}
	for p, f := range b.files {
		if path.Dir(p) == dir {
			want[path.Base(p)] = fmt.Sprintln(p, len(f.data), f.mode, false)
		}
	}
	for p := range b.dirs {
		if path.Dir(p) == dir {
			want[path.Base(p)] = fmt.Sprintln(p, true)
		}
	}
	got := map[string]string{}
	entries, _ := a.Value.([]any)
	for _, v := range entries {
		e := v.(map[string]any)
		name := e["name"].(string)
		if e["is_dir"] == true {
			got[name] = fmt.Sprintln(e["path"], true)
		} else {
			got[name] = fmt.Sprintln(e["path"], int(e["size"].(float64)), e["mode"], false)
		}
	}
	if a.Status != 0 || len(entries) != len(want) || !maps.Equal(got, want) {
		s.fatalf("list of %q: %d %q\ngot  %q\nwant %q", dir, a.Status, a.Error, got, want)
	}
}

// download copies the whole sandbox with `sp cp -r` and checks every file.
func (s *sequence) download(b *seqBox) {
	s.t.Helper()
	local := filepath.Join(s.t.TempDir(), "tree")
	code, _, errOut := s.cli("", "cp", "-r", b.id+":/", local)
	for p := range b.files {
		if strings.Contains(p, `\`) { // refused, see docs/CLI.md
			if code != 1 || !strings.Contains(errOut, "unsafe") {
				s.fatalf("sp cp -r with a backslash in a name: exit %d, %q", code, errOut)
			}
			return
		}
	}
	if code != 0 {
		s.fatalf("sp cp -r: exit %d, %s", code, errOut)
	}
	n := 0
	err := filepath.WalkDir(local, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if !d.IsDir() {
			n++
		} else if in := strings.TrimPrefix(p, local); in != "" && !b.dirs[in] {
			return fmt.Errorf("directory %q is not in the sandbox", in)
		}
		return nil
	})
	if err != nil || n != len(b.files) {
		s.fatalf("sp cp -r made %d files, want %d (%v)", n, len(b.files), err)
	}
	for p, f := range b.files {
		s.checkLocal(filepath.Join(local, p), f)
	}
	for p := range b.dirs {
		if st, err := os.Lstat(filepath.Join(local, p)); err != nil || !st.IsDir() {
			s.fatalf("sp cp -r left out the directory %q: %v", p, err)
		}
	}
}

func (s *sequence) upload() {
	s.t.Helper()
	b := s.box()
	local := filepath.Join(s.t.TempDir(), "d5")
	tree := map[string]seqFile{}
	for range 1 + s.rnd.IntN(4) {
		p, f := s.newPath(), seqFile{data: s.bytes(), mode: s.mode()}
		tree[p] = f
		s.writeLocal(filepath.Join(local, p), f)
	}
	dst := s.anyDir()
	s.cliOK("cp", "-r", local, b.id+":"+cmp.Or(s.spell(dst), "/")) // "id:" alone is refused
	if dst == "/" || b.dirs[dst] {
		dst = path.Join(dst, "d5") // like cp: into a directory that exists
	}
	for _, p := range slices.Sorted(maps.Keys(tree)) {
		b.write(path.Join(dst, p), tree[p])
	}
	s.list(b, dst)
	for _, p := range slices.Sorted(maps.Keys(tree)) {
		s.read(b, path.Join(dst, p))
	}
}

// odd asks for what can't be done; the clients must fail in the same way.
func (s *sequence) odd() {
	s.t.Helper()
	b := s.box()
	if len(s.drivers) == 0 {
		return
	}
	dir := s.anyDir()
	op := seqOp{Op: pick(s, []string{"read", "write"}), ID: b.id, Path: dir, Data: []byte("x")}
	switch files := slices.Sorted(maps.Keys(b.files)); s.rnd.IntN(4) {
	case 0:
		op.Path = pick(s, []string{"", ".", "/", "..", "/../..", "a\x00b"})
	case 1:
		if len(files) == 0 {
			return
		}
		op.Path = pick(s, files) + "/x" // below a file
		op.Op = pick(s, []string{"read", "write", "list", "delete"})
	case 2:
		op.Path, op.Op = pick(s, []string{"/", "", "a\x00b"}), "delete"
	default:
		if dir != "/" && !b.dirs[dir] {
			return
		}
	}
	if a := s.all(op); a.Status < 400 && op.Op != "delete" {
		s.fatalf("%s of %q worked: %+v", op.Op, op.Path, a)
	}
}

func (s *sequence) exec() {
	s.t.Helper()
	b := s.box()
	op := seqOp{ID: b.id}
	want := map[string]any{"exit": 0.0, "stdout": "", "stderr": "", "error": ""}
	known := true
	switch s.rnd.IntN(12) {
	case 0, 1: // arguments
		op.Cmd = []string{"sh", "-c", `printf '%s\n' "$#"; for a; do printf '%s\0' "$a"; done`, "sh"}
		n := s.rnd.IntN(5)
		out := fmt.Sprintln(n)
		for range n {
			a := s.text(10)
			op.Cmd = append(op.Cmd, a)
			out += a + "\x00"
		}
		want["stdout"] = out
	case 2, 3: // environment: the exec's over the sandbox's
		op.Env = s.texts([]string{"A_1", "a_1", "a.b", "é", "Z"})
		names := []string{"A_1", "a_1", "a.b", "é", "Z", "EMPTY"}
		name := pick(s, names)
		op.Cmd = []string{"printenv", name}
		v, ok := op.Env[name]
		if !ok {
			v, ok = b.env[name]
		}
		if ok {
			want["stdout"] = v + "\n"
		} else {
			want["exit"] = 1.0
		}
	case 4: // stdin
		op.Cmd, op.Stdin = []string{"cat"}, s.text(pick(s, []int{0, 20, 100_000}))
		want["stdout"] = op.Stdin
	case 5: // exit codes and both outputs
		code := s.rnd.IntN(256)
		op.Shell = fmt.Sprintf("printf out; printf err >&2; exit %d", code)
		want["stdout"], want["stderr"], want["exit"] = "out", "err", float64(code)
	case 6: // killed by a signal
		op.Shell = "printf partial; kill -9 $$"
		want["stdout"], want["exit"], want["error"] = "partial", -1.0, "signal: killed"
	case 7: // not started
		op.Cmd = []string{pick(s, []string{"no-such-command", "/no/such", "é \x1b[31m", ""})}
		known = false
	case 8: // too long
		op.Cmd, op.TimeoutMs = []string{"sleep", "30"}, 1+s.rnd.IntN(100)
		want["exit"], want["error"] = -1.0, "timed out"
	case 9: // working directory
		op.Cwd, op.Cmd = s.spell(s.anyDir()), []string{"pwd"}
		known = false
	case 10: // output that is not text
		raw := s.bytes()
		raw = raw[:min(len(raw), 200)]
		var octal strings.Builder
		for _, c := range []byte(raw) {
			fmt.Fprintf(&octal, `\%03o`, c)
		}
		op.Cmd = []string{"printf", octal.String()}
		if raw == "" {
			op.Cmd = []string{"true"}
		}
		want["stdout"] = jsonText(raw)
	case 11: // a file written through the API
		files := slices.Sorted(maps.Keys(b.files))
		if len(files) == 0 {
			return
		}
		p := pick(s, files)
		op.Cmd = []string{"cat", "--", "." + p}
		want["stdout"] = jsonText(b.files[p].data)
	}
	if len(s.drivers) > 0 {
		op.Op = "exec"
		a := s.all(op)
		op.Op = "stream"
		if streamed := s.all(op); !reflect.DeepEqual(a, streamed) {
			s.fatalf("exec: %.2000q\nstreamed: %.2000q", fmt.Sprint(a), fmt.Sprint(streamed))
		}
		if known && !reflect.DeepEqual(a, seqAnswer{Value: want}) {
			s.fatalf("exec: %.2000q\nwant %.2000q", fmt.Sprint(a), fmt.Sprint(want))
		}
		if a.Status != 0 {
			want = map[string]any{"exit": -1.0, "stdout": "", "stderr": "", "error": a.Error}
		} else {
			want = a.Value.(map[string]any)
		}
	} else if !known {
		return
	}
	s.cliExec(op, want)
}

// jsonText is what is left of b in a JSON string.
func jsonText(b string) string { return string([]rune(b)) }

func (s *sequence) cliExec(op seqOp, want map[string]any) {
	s.t.Helper()
	args := []string{"exec"}
	for _, k := range slices.Sorted(maps.Keys(op.Env)) {
		args = append(args, "-e", k+"="+op.Env[k])
	}
	if op.Cwd != "" {
		args = append(args, "--cwd", op.Cwd)
	}
	if op.TimeoutMs > 0 {
		args = append(args, fmt.Sprintf("--timeout=%dms", op.TimeoutMs))
	}
	if op.Stdin != "" {
		args = append(args, "-i")
	}
	if op.Shell != "" {
		args = append(args, "--shell", op.Shell, op.ID)
	} else {
		args = append(append(args, op.ID, "--"), op.Cmd...)
	}
	code, stdout, stderr := s.cli(op.Stdin, args...)
	exit, msg := int(want["exit"].(float64)), want["error"].(string)
	if exit < 0 {
		// The CLI has no exit code to pass on, so it says why.
		if code != execExit(exit, false, false, msg) || stdout != want["stdout"] || !strings.Contains(stderr, sanitizeCell(msg)) && !strings.Contains(stderr, msg) {
			s.fatalf("sp exec: exit %d, stdout %.500q, stderr %.500q; the SDKs got %.1000q", code, stdout, stderr, fmt.Sprint(want))
		}
		return
	}
	if code != exit || stdout != want["stdout"] || stderr != want["stderr"] {
		s.fatalf("sp exec: exit %d, stdout %.500q, stderr %.500q; want %.1000q", code, stdout, stderr, fmt.Sprint(want))
	}
}
