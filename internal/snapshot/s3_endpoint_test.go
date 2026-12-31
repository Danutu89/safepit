package snapshot

import (
	"bytes"
	"context"
	"crypto/md5"
	"encoding/base64"
	"errors"
	"io"
	"net/http"
	"os"
	"path"
	"strconv"
	"strings"
	"testing"
	"time"
)

// These tests run against a real S3 endpoint (MinIO in CI) and are skipped
// without one: SBX_TEST_S3_ENDPOINT, SBX_TEST_S3_BUCKET (created if missing),
// AWS_ACCESS_KEY_ID and AWS_SECRET_ACCESS_KEY. Each works under a prefix of
// its own and removes it.

// packSize is S3Config.PackSize.
func endpointStore(t *testing.T, packSize int64) (newStore func() *S3) {
	t.Helper()
	ep := os.Getenv("SBX_TEST_S3_ENDPOINT")
	if ep == "" {
		t.Skip("set SBX_TEST_S3_ENDPOINT to run against a real endpoint")
	}
	cfg := S3Config{
		Endpoint: ep, Bucket: os.Getenv("SBX_TEST_S3_BUCKET"), Region: "us-east-1", PathStyle: true,
		AccessKey: os.Getenv("AWS_ACCESS_KEY_ID"), SecretKey: os.Getenv("AWS_SECRET_ACCESS_KEY"),
		Prefix:    "test-" + strings.ToLower(t.Name()) + "-" + strconv.FormatInt(time.Now().UnixNano(), 36),
		BlockSize: testBlock,
		Parallel:  4,
		PartSize:  5 << 20, // the smallest part S3 takes
		PackSize:  packSize,
	}
	first := NewS3(cfg)
	ensureBucket(t, first)
	t.Cleanup(func() {
		for _, p := range []string{"sandboxes/", "bases/", "old/", "templates/"} {
			deletePrefix(t, first, p)
		}
	})
	return func() *S3 {
		c := cfg
		c.CacheDir = t.TempDir()
		return NewS3(c)
	}
}

func ensureBucket(t *testing.T, s *S3) {
	t.Helper()
	resp, err := s.send(context.Background(), http.MethodPut, s.bucketURL(nil), nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusConflict {
		t.Fatal(s3HTTPError("create bucket", resp))
	}
}

// TestEndpointOldFormat: a snapshot as the earlier code wrote it (whole
// blobs, one of them multipart, a manifest without a format) is read and
// restored by this code.
func TestEndpointOldFormat(t *testing.T) {
	newStore := endpointStore(t, 0)
	ctx := context.Background()
	s := newStore()
	dir := t.TempDir()
	mem := sparseFile(t, dir, "mem", 12<<20, map[int64]int64{0: 1, 100: 2, 191: 3}) // 3 parts of 5 MiB
	state := sparseFile(t, dir, "state", 4096, map[int64]int64{0: 4})
	disk := sparseFile(t, dir, "disk", 2<<20, map[int64]int64{3: 5})
	for name, p := range map[string]string{"mem": mem, "vmstate": state, "rootfs": disk} {
		fh, err := os.Open(p)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := s.Put(ctx, "old/"+name, fh); err != nil {
			t.Fatalf("put %s: %v", name, err)
		}
		fh.Close()
	}
	if _, err := s.Put(ctx, "old/manifest.json", strings.NewReader(`{"sandbox_id":"sb","runtime":"firecracker","template":"base",
		"created_at":"2026-12-01T00:00:00Z","parts":{"mem":"old/mem","vmstate":"old/vmstate","rootfs":"old/rootfs"}}`)); err != nil {
		t.Fatal(err)
	}

	r := newStore()
	m, err := GetManifest(ctx, r, "old/")
	if err != nil {
		t.Fatal(err)
	}
	if m.Format != 0 || len(m.Blocks) != 0 {
		t.Fatalf("read as %+v", m)
	}
	for name, want := range map[string]string{"mem": mem, "vmstate": state, "rootfs": disk} {
		p, err := r.LocalPath(m.Part(name))
		if err != nil {
			t.Fatalf("LocalPath %s: %v", name, err)
		}
		sameBytes(t, p, want)
		b, err := readAllGet(t, r, m.Part(name))
		if err != nil {
			t.Fatal(err)
		}
		if w, _ := os.ReadFile(want); !bytes.Equal(b, w) {
			t.Fatalf("Get %s differs", name)
		}
	}
}

// TestEndpointPacks: snapshots in packs, as they are by default, come back the
// same whole and through ranges, a second one sends little, and a pack that is
// cut or gone is an error.
func TestEndpointPacks(t *testing.T) {
	newStore := endpointStore(t, minPackSize)
	ctx := context.Background()
	s := newStore()
	mem := packMem(t, 1, 16<<20, 4)
	prefix := "sandboxes/sb/hibernate/"
	snap := func() (*Manifest, BlockStats) {
		m := newManifest()
		st := putFile(t, s, m, prefix, "mem", mem, BlockOptions{})
		if err := PutManifest(ctx, s, prefix, m); err != nil {
			t.Fatal(err)
		}
		return m, st
	}
	_, first := snap()
	writeBlock(t, mem, 3, 99)
	m, second := snap()
	if first.SentBlocks < 200 || second.SentBlocks != 1 {
		t.Fatalf("sent %d blocks, then %d; want all and one", first.SentBlocks, second.SentBlocks)
	}
	if n := len(listKeys(t, s, "sandboxes/sb/blocks/")); n != 0 {
		t.Errorf("%d blocks outside the packs", n)
	}

	key := m.Part("mem")
	p, err := newStore().LocalPath(key)
	if err != nil {
		t.Fatal(err)
	}
	sameBytes(t, p, mem)
	want, err := os.ReadFile(mem)
	if err != nil {
		t.Fatal(err)
	}
	if got, err := readAllGet(t, newStore(), key); err != nil || !bytes.Equal(got, want) {
		t.Fatalf("Get differs: %v", err)
	}

	victim := listKeys(t, s, "sandboxes/sb/packs/")[0]
	rc, err := s.Get(ctx, victim)
	if err != nil {
		t.Fatal(err)
	}
	b, err := io.ReadAll(rc)
	rc.Close()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Put(ctx, victim, bytes.NewReader(b[:len(b)/2])); err != nil {
		t.Fatal(err)
	}
	if _, err := newStore().LocalPath(key); err == nil {
		t.Error("a cut pack was read")
	}
	if err := s.Delete(ctx, victim); err != nil {
		t.Fatal(err)
	}
	if _, err := newStore().LocalPath(key); err == nil {
		t.Error("a missing pack was not noticed")
	}
}

// TestEndpointSealed: a sealed snapshot goes through a real bucket and back, with a
// blob in parts, and the next one sends only what changed.
func TestEndpointSealed(t *testing.T) {
	newStore := endpointStore(t, minPackSize)
	ctx := context.Background()
	mem := packMem(t, 1, 16<<20, 4)
	state := blockData(7, 12<<20)
	snap := func() BlockStats {
		v := sealed(t, newStore(), 1, sbSpace).New()
		m := newManifest()
		st := putFile(t, v, m, sbPrefix, "mem", mem, BlockOptions{})
		m.Parts = map[string]string{"vmstate": sbPrefix + "vmstate"}
		if _, err := v.Put(ctx, sbPrefix+"vmstate", bytes.NewReader(state)); err != nil {
			t.Fatal(err)
		}
		if err := PutManifest(ctx, v, sbPrefix, m); err != nil {
			t.Fatal(err)
		}
		return st
	}
	snap()
	writeBlock(t, mem, 3, 99)
	if st := snap(); st.SentBlocks != 1 {
		t.Errorf("the second one sent %d blocks", st.SentBlocks)
	}
	want, err := os.ReadFile(mem)
	if err != nil {
		t.Fatal(err)
	}
	s := newStore()
	got, gotState, err := openSealed(t, s, sealed(t, s, 1, sbSpace), sbPrefix)
	if err != nil || !bytes.Equal(got, want) || !bytes.Equal(gotState, state) {
		t.Fatalf("read again: %v", err)
	}
	if _, _, err := openSealed(t, s, sealed(t, s, 2, sbSpace), sbPrefix); !errors.Is(err, ErrNotSealed) {
		t.Fatalf("with another key: %v", err)
	}
	if _, err := GetManifest(ctx, s, sbPrefix); !errors.Is(err, ErrNeedsKey) {
		t.Fatalf("without a key: %v", err)
	}
}

// TestEndpointBlocks: block lists round trip with the image, the second
// snapshot sends the change, the sweep keeps every block a list names, and a
// missing or cut block is an error.
func TestEndpointBlocks(t *testing.T) {
	newStore := endpointStore(t, -1) // a block is an object
	ctx := context.Background()
	s := newStore()
	dir := t.TempDir()
	base := sparseFile(t, dir, "template.ext4", 2<<20, map[int64]int64{0: 10, 1: 11, 2: 12})
	disk := dir + "/rootfs.ext4"
	cloneFile(t, base, disk)
	if err := os.Truncate(disk, 4<<20); err != nil {
		t.Fatal(err)
	}
	writeBlock(t, disk, 1, 20)
	writeBlock(t, disk, 40, 21)
	mem := sparseFile(t, dir, "mem", 2<<20, map[int64]int64{0: 30, 5: 31, 31: 32})
	prefix := "sandboxes/sb/hibernate/"

	snap := func() *Manifest {
		m := newManifest()
		putFile(t, s, m, prefix, "mem", mem, BlockOptions{})
		putFile(t, s, m, prefix, "rootfs", disk, BlockOptions{Base: base})
		if err := PutManifest(ctx, s, prefix, m); err != nil {
			t.Fatal(err)
		}
		return m
	}
	snap()
	writeBlock(t, disk, 40, 22)
	m := snap()
	if n := len(listKeys(t, s, "sandboxes/sb/blocks/")); n != 5 { // mem 3, rootfs 1 + 1
		t.Fatalf("%d blocks after the second snapshot, want 5", n)
	}

	// Every block a list names is there, and only those.
	named := map[string]bool{}
	for _, k := range []string{prefix + "mem.blocks", prefix + "rootfs.blocks"} {
		idx, _, err := s.readIndex(ctx, k, nil)
		if err != nil {
			t.Fatal(err)
		}
		for _, e := range idx.Blocks {
			if !e.Base {
				named[blockKey("sandboxes/sb/", e.Hash, e.Z)] = true
			}
		}
	}
	for _, k := range listKeys(t, s, "sandboxes/sb/blocks/") {
		if !named[k] {
			t.Errorf("%s is named by no list", k)
		}
		delete(named, k)
	}
	if len(named) > 0 {
		t.Fatalf("named but gone: %v", named)
	}

	r := newStore()
	got, err := GetManifest(ctx, r, prefix)
	if err != nil {
		t.Fatal(err)
	}
	for part, want := range map[string]string{"mem": mem, "rootfs": disk} {
		p, err := r.LocalPath(got.Part(part))
		if err != nil {
			t.Fatal(err)
		}
		sameBytes(t, p, want)
	}

	// A cut block, then a missing one.
	victim := listKeys(t, s, "sandboxes/sb/blocks/")[0]
	rc, err := s.Get(ctx, victim)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(rc)
	rc.Close()
	if _, err := s.Put(ctx, victim, bytes.NewReader(b[:len(b)-1])); err != nil {
		t.Fatal(err)
	}
	readsAll := func() bool { // the victim is in one of the two
		for _, part := range []string{"mem", "rootfs"} {
			if _, err := readAllGet(t, newStore(), m.Part(part)); err != nil {
				return false
			}
			if _, err := newStore().LocalPath(m.Part(part)); err != nil {
				return false
			}
		}
		return true
	}
	if readsAll() {
		t.Fatal("a cut block was read")
	}
	if err := s.Delete(ctx, victim); err != nil {
		t.Fatal(err)
	}
	if readsAll() {
		t.Fatal("a missing block was not noticed")
	}
}

// TestEndpointPruneBases: what a prune needs of the endpoint, its dates and
// that a read sees the writes before it.
func TestEndpointPruneBases(t *testing.T) {
	newStore := endpointStore(t, 0)
	ctx := context.Background()
	s := newStore()
	dir := t.TempDir()
	image := sparseFile(t, dir, "template.ext4", 1<<20, map[int64]int64{0: 1, 3: 2})
	const prefix = "sandboxes/a/hibernate/"
	m := newManifest()
	if st := putFile(t, s, m, prefix, "rootfs", image, BlockOptions{Base: image}); st.BaseBlocks != 2 {
		t.Fatalf("stats %+v", st)
	}
	state := func(opt PruneOptions) string {
		t.Helper()
		r, err := newStore().pruneBases(ctx, opt)
		if err != nil || len(r) != 1 {
			t.Fatalf("%+v, %v", r, err)
		}
		return r[0].State
	}
	if got := state(PruneOptions{Delete: true}); got != BaseInUse {
		t.Fatalf("a named image is %q", got)
	}
	deletePrefix(t, s, "sandboxes/")
	if got := state(PruneOptions{OlderThan: minBaseAge, Delete: true}); got != BaseRecent {
		t.Fatalf("an image used just now is %q", got)
	}
	if got := state(PruneOptions{Delete: true}); got != BaseDeleted {
		t.Fatalf("an unused image is %q", got)
	}
	if left := listKeys(t, s, "bases/"); len(left) != 0 {
		t.Fatalf("left %v", left)
	}
}

// TestEndpointTemplates: a template snapshot is published, taken by a node that
// has nothing of it, and pruned by the dates of the endpoint.
func TestEndpointTemplates(t *testing.T) {
	newStore := endpointStore(t, 0)
	x := newTemplateFixture(t)
	s := newStore()
	if err := x.take(t, s); !errors.Is(err, ErrNotFound) {
		t.Fatalf("an empty bucket: %v", err)
	}
	for i, want := range []bool{true, false} {
		if ok, err := x.publish(t, newStore(), 1, madeOf); ok != want || err != nil {
			t.Fatalf("publish %d: %t, %v", i, ok, err)
		}
	}
	if err := x.take(t, newStore()); err != nil {
		t.Fatal(err)
	}
	_, trusted := testKey(1)
	tpl, err := s.FindTemplate(t.Context(), trusted, madeOf)
	if err != nil {
		t.Fatal(err)
	}
	if err := tpl.MarkUsed(t.Context()); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		opt  PruneOptions
		want string
	}{
		{PruneOptions{OlderThan: minBaseAge, Delete: true}, BaseRecent},
		{PruneOptions{}, BaseUnused},
		{PruneOptions{Delete: true}, BaseDeleted},
	} {
		// By the clock of the endpoint, which counts in seconds.
		time.Sleep(1100 * time.Millisecond)
		r, err := newStore().pruneTemplates(t.Context(), c.opt)
		if err != nil || len(r) != 1 || r[0].State != c.want {
			t.Fatalf("%+v: %+v, %v, want %s", c.opt, r, err, c.want)
		}
	}
	if left := listKeys(t, s, "templates/"); len(left) != 0 {
		t.Fatalf("left %v", left)
	}
}

// TestEndpointContentMD5: the endpoint takes the Content-MD5 of block
// uploads, and refuses a body that does not match it.
func TestEndpointContentMD5(t *testing.T) {
	s := endpointStore(t, 0)()
	ctx := context.Background()
	p := blockData(7, testBlock)
	z, n, err := s.putBlock(ctx, "sandboxes/md5/", blockHash(p), p)
	if err != nil || z || n != len(p) {
		t.Fatalf("putBlock: z=%v n=%d err=%v", z, n, err)
	}
	u, err := s.objectURL(blockKey("sandboxes/md5/", strings.Repeat("0", 64), false), nil)
	if err != nil {
		t.Fatal(err)
	}
	wrong := md5.Sum([]byte("something else"))
	resp, err := s.send(ctx, http.MethodPut, u, p, map[string]string{"Content-MD5": base64.StdEncoding.EncodeToString(wrong[:])})
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("a wrong Content-MD5 got %d", resp.StatusCode)
	}
}

func listKeys(t *testing.T, s *S3, prefix string) []string {
	t.Helper()
	infos, err := s.List(context.Background(), prefix)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, in := range infos {
		if path.Dir(in.Key)+"/" == prefix {
			out = append(out, in.Key)
		}
	}
	return out
}

// A real server takes the DeleteObjects as it is signed and written here, and
// names each key as it got it.
func TestEndpointDeleteObjects(t *testing.T) {
	s := endpointStore(t, 0)()
	keys := []string{`sandboxes/a/<b>&"c'`, "sandboxes/a/ü ß", "sandboxes/a/x+y%20z", "sandboxes/a/never there"}
	for i := range 20 {
		keys = append(keys, "sandboxes/a/packs/"+strconv.Itoa(i))
	}
	for _, k := range append([]string{"sandboxes/b/manifest.json"}, keys...) {
		if k == "sandboxes/a/never there" {
			continue
		}
		if err := putBytes(s, k, []byte("x")); err != nil {
			t.Fatal(err)
		}
	}
	gone, err := s.deleteObjects(t.Context(), keys)
	if err != nil || len(gone) != len(keys) {
		t.Errorf("%d of %d keys are said to be gone: %v", len(gone), len(keys), err)
	}
	left, err := s.List(t.Context(), "sandboxes/")
	if err != nil || len(left) != 1 || left[0].Key != "sandboxes/b/manifest.json" {
		t.Errorf("left: %+v, %v", left, err)
	}
}
