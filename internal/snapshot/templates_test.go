package snapshot

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

const madeOf = `{"kernel":"1","image":"2"}`

func testKey(seed byte) (ed25519.PrivateKey, []ed25519.PublicKey) {
	k := ed25519.NewKeyFromSeed(bytes.Repeat([]byte{seed}, ed25519.SeedSize))
	return k, []ed25519.PublicKey{k.Public().(ed25519.PublicKey)}
}

// templateFixture is a bucket and the files of a template snapshot: a small one,
// a memory with holes, and a disk that is mostly the template's image.
type templateFixture struct {
	f     *fakeS3
	image string
	paths map[string]string
}

func newTemplateFixture(t *testing.T) *templateFixture {
	t.Helper()
	dir := t.TempDir()
	x := &templateFixture{f: newFakeS3(t), image: sparseFile(t, dir, "image", 2<<20, map[int64]int64{0: 1, 3: 2, 9: 3})}
	x.paths = map[string]string{
		"state": filepath.Join(dir, "state"),
		"mem":   sparseFile(t, dir, "mem", 4<<20, map[int64]int64{0: 20, 7: 21, 8: 22, 40: 23}),
		"disk":  filepath.Join(dir, "disk"),
	}
	if err := os.WriteFile(x.paths["state"], []byte("the state of the devices"), 0o600); err != nil {
		t.Fatal(err)
	}
	cloneFile(t, x.image, x.paths["disk"])
	writeBlock(t, x.paths["disk"], 5, 30)
	return x
}

func (x *templateFixture) store(t *testing.T) *S3 {
	t.Helper()
	cfg := testS3Config(x.f, "")
	cfg.BlockSize, cfg.Workers, cfg.Parallel = testBlock, TemplateWorkers, templateParallel
	cfg.PartSize = 5 << 20 // the lists and the manifest are one request, as they are outside tests
	s := NewS3(cfg)
	s.retryWait = time.Millisecond
	return s
}

func (x *templateFixture) publish(t *testing.T, s *S3, seed byte, made string) (bool, error) {
	t.Helper()
	var files []TemplateFile
	for name, p := range x.paths {
		fh, err := os.Open(p)
		if err != nil {
			t.Fatal(err)
		}
		defer fh.Close()
		file := TemplateFile{Name: name, File: fh}
		if name == "disk" {
			file.Base = x.image
		}
		files = append(files, file)
	}
	key, trusted := testKey(seed)
	published, _, err := s.PublishTemplate(t.Context(), key, trusted, made, files)
	return published, err
}

func (x *templateFixture) mustPublish(t *testing.T) {
	t.Helper()
	if ok, err := x.publish(t, x.store(t), 1, madeOf); !ok || err != nil {
		t.Fatalf("published %t, %v", ok, err)
	}
}

// take reads the snapshot as a node without the image would, and fails the test
// if a file that arrived without an error is not the one that was published.
func (x *templateFixture) take(t *testing.T, s *S3) error {
	t.Helper()
	_, trusted := testKey(1)
	tpl, err := s.FindTemplate(t.Context(), trusted, madeOf)
	if err != nil {
		return err
	}
	if len(tpl.Names()) != len(x.paths) {
		t.Fatalf("files %v", tpl.Names())
	}
	dir := t.TempDir()
	for name, want := range x.paths {
		got := filepath.Join(dir, name)
		fh, err := os.Create(got)
		if err != nil {
			t.Fatal(err)
		}
		err = errors.Join(tpl.Fetch(t.Context(), name, fh), fh.Close())
		if err != nil {
			return err
		}
		sameBytes(t, got, want)
	}
	return nil
}

func TestTemplateRoundTrip(t *testing.T) {
	x := newTemplateFixture(t)
	if err := x.take(t, x.store(t)); !errors.Is(err, ErrNotFound) {
		t.Fatalf("an empty bucket: %v", err)
	}
	x.mustPublish(t)
	if err := x.take(t, x.store(t)); err != nil {
		t.Fatal(err)
	}
	// Published again, nothing is sent.
	before := len(x.f.keys(""))
	if ok, err := x.publish(t, x.store(t), 1, madeOf); ok || err != nil {
		t.Errorf("published twice: %t, %v", ok, err)
	}
	if n := len(x.f.keys("")); n != before {
		t.Errorf("%d objects after a second publish, %d before", n, before)
	}
	_, trusted := testKey(1)
	if _, err := x.store(t).FindTemplate(t.Context(), trusted, madeOf+" "); !errors.Is(err, ErrNotFound) {
		t.Errorf("made from something else: %v", err)
	}
	tpl, err := x.store(t).FindTemplate(t.Context(), trusted, madeOf)
	if err != nil {
		t.Fatal(err)
	}
	if size, data := tpl.Size("mem"); size != 4<<20 || data != 4*testBlock {
		t.Errorf("mem: size %d, data %d", size, data)
	}
	if size, _ := tpl.Size("other"); size != -1 {
		t.Errorf("a file that is not there has %d bytes", size)
	}

	// A node with the same image reads only what differs from it.
	s := x.store(t)
	s.HintBase(x.image)
	x.f.before(func(method, key string) {
		if method == "GET" && strings.Contains(key, "bases/") {
			t.Errorf("read %s, which the local image has", key)
		}
	})
	if err := x.take(t, s); err != nil {
		t.Fatal(err)
	}
}

// Whatever the bucket has in place of an object, a reader gets an error or the
// files that were signed.
func TestTemplateTampered(t *testing.T) {
	x := newTemplateFixture(t)
	x.mustPublish(t)
	x.f.mu.Lock()
	good := map[string]fakeObject{}
	for k, o := range x.f.objects {
		good[k] = o
	}
	x.f.mu.Unlock()
	refused := 0
	for key, o := range good {
		if strings.HasSuffix(key, "/used") || strings.HasPrefix(key, "snap/bases/") && strings.HasSuffix(key, "/index.blocks") {
			continue // not read by who takes it
		}
		flipped := bytes.Clone(o.data)
		flipped[len(flipped)/2] ^= 1
		for how, data := range map[string][]byte{
			"flipped": flipped, "cut": o.data[:len(o.data)-1], "longer": append(bytes.Clone(o.data), 'x'), "empty": {}, "gone": nil,
		} {
			x.f.mu.Lock()
			if data == nil {
				delete(x.f.objects, key)
			} else {
				x.f.objects[key] = fakeObject{data: data, mod: o.mod}
			}
			x.f.mu.Unlock()
			if err := x.take(t, x.store(t)); err == nil {
				// Bytes after a pack are in no frame, and nobody reads them.
				if how != "longer" || !strings.Contains(key, "/packs/") {
					t.Errorf("%s of %s was not noticed", how, key)
				}
			} else {
				refused++
			}
			x.f.mu.Lock()
			x.f.objects[key] = o
			x.f.mu.Unlock()
		}
	}
	if refused < 20 {
		t.Errorf("only %d cases were refused: %d objects", refused, len(good))
	}
	if err := x.take(t, x.store(t)); err != nil {
		t.Fatalf("the original: %v", err)
	}
}

// putSigned stores a manifest as a node with the key would, whatever it says.
func (x *templateFixture) putSigned(t *testing.T, seed byte, id string, m any) {
	t.Helper()
	key, _ := testKey(seed)
	b, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	b, err = json.Marshal(signedTemplate{Manifest: b, Signature: ed25519.Sign(key, templateMessage(b))})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := x.store(t).Put(t.Context(), templateManifestKey(id), bytes.NewReader(b)); err != nil {
		t.Fatal(err)
	}
}

func TestTemplateManifestsThatAreRefused(t *testing.T) {
	x := newTemplateFixture(t)
	x.mustPublish(t)
	id := TemplateID(madeOf)
	b, _, err := x.store(t).getSmall(t.Context(), templateManifestKey(id), 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	_, trusted := testKey(1)
	m, err := readTemplateManifest(b, trusted, madeOf)
	if err != nil {
		t.Fatal(err)
	}
	refused := func(name, made string) {
		t.Helper()
		// It must not even look at another object.
		x.f.before(func(method, key string) {
			if key != "snap/"+templateManifestKey(TemplateID(made)) {
				t.Errorf("%s: %s %s", name, method, key)
			}
		})
		defer x.f.before(nil)
		if _, err := x.store(t).FindTemplate(t.Context(), trusted, made); !errors.Is(err, ErrUntrusted) {
			t.Errorf("%s: %v", name, err)
		}
	}

	x.putSigned(t, 2, id, m)
	refused("signed by another key", madeOf)

	other := madeOf + "other"
	x.putSigned(t, 1, TemplateID(other), m)
	refused("the good manifest of another snapshot", other)

	for name, edit := range map[string]func(m *templateManifest){
		"a newer format":    func(m *templateManifest) { m.Format++ },
		"a run with a path": func(m *templateManifest) { m.Run = "../../sandboxes/sb-1/hibernate" },
		"no run":            func(m *templateManifest) { m.Run = "" },
		"an upper case run": func(m *templateManifest) { m.Run = strings.Repeat("AB", 16) },
		"no files":          func(m *templateManifest) { m.Files = nil },
		"a big whole file": func(m *templateManifest) {
			m.Files["state"] = templateFileEntry{Size: 1 << 40, Hash: m.Files["state"].Hash}
		},
		"a negative size": func(m *templateManifest) { m.Files["state"] = templateFileEntry{Size: -1, Hash: m.Files["state"].Hash} },
		"no hash":         func(m *templateManifest) { m.Files["state"] = templateFileEntry{Size: 24} },
		"a file with a path": func(m *templateManifest) {
			m.Files["../../state"] = m.Files["state"]
		},
		"a hidden file": func(m *templateManifest) { m.Files[".."] = m.Files["state"] },
	} {
		bad := *m
		bad.Files = map[string]templateFileEntry{}
		for k, v := range m.Files {
			bad.Files[k] = v
		}
		edit(&bad)
		x.putSigned(t, 1, id, bad)
		refused(name, madeOf)
	}
	for name, s := range map[string]string{"no JSON": "x", "nothing": "", "empty": "{}"} {
		if _, err := x.store(t).Put(t.Context(), templateManifestKey(id), strings.NewReader(s)); err != nil {
			t.Fatal(err)
		}
		refused(name, madeOf)
	}

	// Who has the key replaces what is no good.
	if ok, err := x.publish(t, x.store(t), 1, madeOf); !ok || err != nil {
		t.Fatalf("published over a bad manifest: %t, %v", ok, err)
	}
	if err := x.take(t, x.store(t)); err != nil {
		t.Fatal(err)
	}
	if err := func() error {
		_, err := x.store(t).FindTemplate(t.Context(), nil, madeOf)
		return err
	}(); !errors.Is(err, ErrUntrusted) {
		t.Errorf("without a trusted key: %v", err)
	}
}

// Somebody who can write to the bucket changes a list after it was uploaded and
// before the manifest is signed: the signature is for what the node sent.
func TestTemplateSignsWhatItSent(t *testing.T) {
	x := newTemplateFixture(t)
	id := TemplateID(madeOf)
	x.f.before(func(method, key string) {
		if method != "PUT" || key != "snap/"+templateManifestKey(id) {
			return
		}
		x.f.mu.Lock()
		defer x.f.mu.Unlock()
		for k, o := range x.f.objects {
			if strings.HasPrefix(k, "snap/"+templateSpace(id)) && isBlocksKey(k) {
				idx, err := parseBlockIndex(o.data)
				if err != nil {
					t.Error(err)
					return
				}
				idx.Blocks = idx.Blocks[1:]
				b, _ := idx.encode()
				x.f.objects[k] = fakeObject{data: b, mod: o.mod}
			}
		}
	})
	if ok, err := x.publish(t, x.store(t), 1, madeOf); !ok || err != nil {
		t.Fatalf("published %t, %v", ok, err)
	}
	x.f.before(nil)
	if err := x.take(t, x.store(t)); !errors.Is(err, ErrUntrusted) {
		t.Errorf("a changed list: %v", err)
	}
}

// publishDying publishes as a node that dies at request number step, and says how
// many reached the bucket.
func (x *templateFixture) publishDying(t *testing.T, step int) (requests int, err error) {
	t.Helper()
	ctx, die := context.WithCancel(t.Context())
	defer die()
	var mu sync.Mutex
	x.f.before(func(string, string) {
		mu.Lock()
		defer mu.Unlock()
		if requests++; requests > step {
			die()
		}
	})
	defer x.f.before(nil)
	s := x.store(t)
	// A dead node cleans nothing up either.
	s.client.Transport = dying{ctx, s.client.Transport}
	_, err = x.publish(t, s, 1, madeOf)
	return requests, err
}

// dying is the network of a node that ends with ctx.
type dying struct {
	ctx context.Context
	rt  http.RoundTripper
}

func (d dying) RoundTrip(r *http.Request) (*http.Response, error) {
	resp, err := d.rt.RoundTrip(r)
	if d.ctx.Err() != nil {
		if err == nil {
			resp.Body.Close()
		}
		return nil, errors.New("the node is gone")
	}
	return resp, err
}

// An upload that ends anywhere leaves nothing that a reader takes for a snapshot,
// the next upload is good, and what is left goes in time.
func TestTemplateUploadCutAtEveryStep(t *testing.T) {
	for step := 0; ; step++ {
		x := newTemplateFixture(t)
		requests, err := x.publishDying(t, step)
		done := requests <= step
		if done != (err == nil) {
			t.Fatalf("step %d of %d: %v", step, requests, err)
		}
		if err := x.take(t, x.store(t)); err != nil && !errors.Is(err, ErrNotFound) {
			t.Fatalf("after step %d: %v", step, err)
		}
		if _, err := x.publish(t, x.store(t), 1, madeOf); err != nil {
			t.Fatalf("after step %d: publish again: %v", step, err)
		}
		if err := x.take(t, x.store(t)); err != nil {
			t.Fatalf("after step %d and another upload: %v", step, err)
		}
		if done {
			if step < 10 {
				t.Fatalf("an upload took only %d requests", step)
			}
			return
		}
		// Old leftovers of the first go, the snapshot stays.
		x.f.age("templates/", 72*time.Hour)
		_, trusted := testKey(1)
		tpl, err := x.store(t).FindTemplate(t.Context(), trusted, madeOf)
		if err != nil {
			t.Fatal(err)
		}
		if err := tpl.MarkUsed(t.Context()); err != nil {
			t.Fatal(err)
		}
		if _, err := x.store(t).PruneTemplates(t.Context(), PruneOptions{OlderThan: 48 * time.Hour, Delete: true}); err != nil {
			t.Fatal(err)
		}
		for _, k := range x.f.keys(templateSpace(TemplateID(madeOf))) {
			if !strings.HasPrefix(k, tpl.space) && !strings.HasSuffix(k, "/manifest.json") && !strings.HasSuffix(k, "/used") {
				t.Fatalf("step %d: %s is left", step, k)
			}
		}
		if err := x.take(t, x.store(t)); err != nil {
			t.Fatalf("step %d: after the prune: %v", step, err)
		}
	}
}

// Another node publishes the same snapshot, of another VM, at every point of an
// upload: whichever counts in the end is whole.
func TestTemplatePublishedByTwoNodes(t *testing.T) {
	both := 0
	for step := 0; ; step++ {
		x := newTemplateFixture(t)
		second := newTemplateFixture(t)
		second.f = x.f
		writeBlock(t, second.paths["mem"], 7, 99)
		writeBlock(t, second.paths["disk"], 6, 98)
		ran := x.f.atStep(step, func() {
			if _, err := second.publish(t, second.store(t), 1, madeOf); err != nil {
				t.Errorf("step %d: the second node: %v", step, err)
			}
		})
		if _, err := x.publish(t, x.store(t), 1, madeOf); err != nil {
			t.Fatalf("step %d: %v", step, err)
		}
		if !ran.Load() {
			if both > 1 {
				t.Errorf("the slower of two uploads was kept %d times", both)
			}
			return
		}
		runs := map[string]bool{}
		for _, k := range x.f.keys(templateSpace(TemplateID(madeOf))) {
			if name, _, ok := strings.Cut(strings.TrimPrefix(k, templateSpace(TemplateID(madeOf))), "/"); ok {
				runs[name] = true
			}
		}
		if len(runs) > 1 {
			both++ // it came between the last look and the manifest
		}
		_, trusted := testKey(1)
		tpl, err := x.store(t).FindTemplate(t.Context(), trusted, madeOf)
		if err != nil {
			t.Fatalf("step %d: %v", step, err)
		}
		// All files are of the first node, or all of the second.
		from := map[string]bool{}
		for name := range x.paths {
			if name == "state" {
				continue
			}
			got := filepath.Join(t.TempDir(), name)
			fh, err := os.Create(got)
			if err != nil {
				t.Fatal(err)
			}
			if err := errors.Join(tpl.Fetch(t.Context(), name, fh), fh.Close()); err != nil {
				t.Fatalf("step %d: %v", step, err)
			}
			b, err := os.ReadFile(got)
			if err != nil {
				t.Fatal(err)
			}
			for who, paths := range map[string]map[string]string{"first": x.paths, "second": second.paths} {
				if want, err := os.ReadFile(paths[name]); err != nil {
					t.Fatal(err)
				} else if bytes.Equal(b, want) {
					from[who] = true
				}
			}
		}
		if len(from) != 1 {
			t.Fatalf("step %d: the files are those of %v", step, from)
		}
	}
}

func pruneTemplates(t *testing.T, x *templateFixture, del bool) string {
	t.Helper()
	r, err := x.store(t).PruneTemplates(t.Context(), PruneOptions{OlderThan: 48 * time.Hour, Delete: del})
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, r := range r {
		out = append(out, r.State)
	}
	return strings.Join(out, ",")
}

func TestPruneTemplates(t *testing.T) {
	x := newTemplateFixture(t)
	s := x.store(t)
	putFile(t, s, newManifest(), "sandboxes/a/hibernate/", "mem", x.paths["mem"], BlockOptions{})
	if got := pruneTemplates(t, x, true); got != "" {
		t.Errorf("a bucket without any: %q", got)
	}
	x.mustPublish(t)
	if got := pruneTemplates(t, x, true); got != BaseRecent {
		t.Errorf("a new one is %q", got)
	}
	x.f.age("", 72*time.Hour)
	if got := pruneTemplates(t, x, false); got != BaseUnused {
		t.Errorf("an old one is %q", got)
	}
	// The image it names is in use, also when nobody marked it lately.
	r, err := s.PruneBases(t.Context(), PruneOptions{OlderThan: 48 * time.Hour, Delete: true})
	if err != nil || len(r) != 1 || r[0].State != BaseInUse {
		t.Errorf("its image: %+v, %v", r, err)
	}
	_, trusted := testKey(1)
	tpl, err := s.FindTemplate(t.Context(), trusted, madeOf)
	if err != nil {
		t.Fatal(err)
	}
	if err := tpl.MarkUsed(t.Context()); err != nil {
		t.Fatal(err)
	}
	if got := pruneTemplates(t, x, true); got != BaseRecent {
		t.Errorf("one that a node took is %q", got)
	}
	if err := x.take(t, x.store(t)); err != nil {
		t.Fatal(err)
	}
	x.f.age("templates/", 72*time.Hour)
	odd := templateSpace(TemplateID(madeOf)) + "notes.txt"
	if _, err := s.Put(t.Context(), odd, strings.NewReader("?")); err != nil {
		t.Fatal(err)
	}
	x.f.age(odd, 72*time.Hour)
	if got := pruneTemplates(t, x, true); got != BaseUnknown {
		t.Errorf("one with a file of somebody else is %q", got)
	}
	if err := s.Delete(t.Context(), odd); err != nil {
		t.Fatal(err)
	}
	if got := pruneTemplates(t, x, true); got != BaseDeleted {
		t.Errorf("an unused one is %q", got)
	}
	if left := x.f.keys("templates/"); len(left) != 0 {
		t.Errorf("left: %v", left)
	}
	if r, err := s.PruneBases(t.Context(), PruneOptions{OlderThan: 48 * time.Hour, Delete: true}); err != nil || len(r) != 1 || r[0].State != BaseDeleted {
		t.Errorf("its image: %+v, %v", r, err)
	}
	if _, err := s.Stat(t.Context(), "sandboxes/a/hibernate/mem.blocks"); err != nil {
		t.Errorf("the snapshot of a sandbox: %v", err)
	}
	if _, err := s.PruneTemplates(t.Context(), PruneOptions{OlderThan: time.Hour}); err == nil {
		t.Error("an hour is accepted")
	}
}

// A node takes the snapshot after the prune saw how old it is.
func TestPruneTemplatesLooksAgain(t *testing.T) {
	x := newTemplateFixture(t)
	x.mustPublish(t)
	x.f.age("templates/", 72*time.Hour)
	_, trusted := testKey(1)
	tpl, err := x.store(t).FindTemplate(t.Context(), trusted, madeOf)
	if err != nil {
		t.Fatal(err)
	}
	if err := tpl.MarkUsed(t.Context()); err != nil {
		t.Fatal(err)
	}
	x.f.age("templates/", 72*time.Hour)
	x.f.atStep(1, func() { // 0 is the listing
		if err := tpl.MarkUsed(t.Context()); err != nil {
			t.Error(err)
		}
	})
	if got := pruneTemplates(t, x, true); got != BaseRecent {
		t.Errorf("a snapshot that a node just took is %q", got)
	}
	if err := x.take(t, x.store(t)); err != nil {
		t.Error(err)
	}
}

// A node publishes, or takes, at every point of a prune: a reader gets a whole
// snapshot or none, and the next upload is good.
func TestPruneTemplatesAgainstANodeAtEveryStep(t *testing.T) {
	for _, who := range []string{"publishes", "takes"} {
		t.Run(who, func(t *testing.T) {
			for step := 0; ; step++ {
				x := newTemplateFixture(t)
				x.mustPublish(t)
				x.f.age("templates/", 72*time.Hour)
				ran := x.f.atStep(step, func() {
					if who == "publishes" {
						if _, err := x.publish(t, x.store(t), 1, madeOf); err != nil {
							t.Errorf("step %d: %v", step, err)
						}
						return
					}
					_ = x.take(t, x.store(t)) // fails the test if the files are wrong
				})
				if _, err := x.store(t).PruneTemplates(t.Context(), PruneOptions{OlderThan: 48 * time.Hour, Delete: true}); err != nil {
					t.Fatalf("step %d: %v", step, err)
				}
				_ = x.take(t, x.store(t))
				if _, err := x.publish(t, x.store(t), 1, madeOf); err != nil {
					t.Fatalf("step %d: %v", step, err)
				}
				if err := x.take(t, x.store(t)); err != nil {
					t.Fatalf("step %d: after another upload: %v", step, err)
				}
				if !ran.Load() {
					return
				}
			}
		})
	}
}

func TestContentHash(t *testing.T) {
	dir := t.TempDir()
	hash := func(size int64, blocks map[int64]int64) string {
		t.Helper()
		f, err := os.Open(sparseFile(t, dir, "f", size, blocks))
		if err != nil {
			t.Fatal(err)
		}
		defer f.Close()
		h, err := ContentHash(t.Context(), f)
		if err != nil {
			t.Fatal(err)
		}
		return h
	}
	data := map[int64]int64{0: 1, 17: 2, 40: 3}
	want := hash(8<<20, data)
	if got := hash(8<<20, map[int64]int64{0: 1, 5: 0, 17: 2, 40: 3}); got != want {
		t.Error("zeros that are written are not a hole")
	}
	for name, got := range map[string]string{
		"a longer file":   hash(9<<20, data),
		"another block":   hash(8<<20, map[int64]int64{0: 1, 17: 2, 40: 4}),
		"a moved block":   hash(8<<20, map[int64]int64{0: 1, 18: 2, 40: 3}),
		"a missing block": hash(8<<20, map[int64]int64{0: 1, 17: 2}),
	} {
		if got == want {
			t.Errorf("%s has the same hash", name)
		}
	}
}

func TestOpenTemplates(t *testing.T) {
	for _, spec := range []string{"", "disk:/tmp/x"} {
		if _, err := OpenTemplates(spec); err == nil {
			t.Errorf("%q is accepted", spec)
		}
	}
	s, err := OpenTemplates("s3://b/p?endpoint=https://s3.example&workers=64&block_size=65536")
	if err != nil {
		t.Fatal(err)
	}
	if c := s.Config; c.CacheDir != "" || c.Workers != TemplateWorkers || s.pool.size != TemplateWorkers || c.BlockSize != 65536 || c.Prefix != "p" {
		t.Errorf("config %s", fmt.Sprintf("%+v", c))
	}
}
