package snapshot

import (
	"bytes"
	"cmp"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"runtime"
	"slices"
	"strings"
	"sync"
	"time"
)

// Template snapshots in a bucket.
//
// A template snapshot is the VM that every new sandbox of a template starts as
// (internal/runtime/warm.go). A node may take it from the bucket instead of
// making it:
//
//	templates/<id>/manifest.json   what is there, signed; written last
//	templates/<id>/<run>/<name>    a small file, whole
//	templates/<id>/<run>/<name>.blocks, packs/, blocks/
//	                               a big one, as a block list (blocks.go)
//	templates/<id>/used            when a node last took it
//
// Whoever can write to the bucket could otherwise put a program of their own in
// every sandbox of every owner, and every node can write to it. So the bucket is
// not trusted at all: the manifest is signed with a key that only the nodes that
// publish have, it has the hash of each small file and of each block list, and a
// list has the hash of each block. Nothing that is not covered by the signature
// is used for anything, and a reader takes no name or path from the bucket but
// that of the run, which is 32 hex digits.
//
// The manifest also says in full what the snapshot was made from, of which <id>
// is the hash. A good manifest under the id of another snapshot is refused.
//
// Every upload has a directory of its own, so two nodes that publish at once
// don't mix their files: the last manifest counts, and both are good. What an
// upload that stopped, or one that came second, left behind goes with
// PruneTemplates.

const (
	templatesPrefix = "templates/"
	templateFormat  = 1
	// templateDomain begins what is signed: the key may sign other things.
	templateDomain = "safepit template snapshot\n"
	// maxTemplateManifest bounds what is read before the signature is checked.
	maxTemplateManifest = 64 << 10
	maxTemplateFiles    = 8
	// TemplateWorkers is how many downloads of a template snapshot run at once.
	// A node boots a VM of its own at the same time, maybe on few CPUs.
	TemplateWorkers = 4
	// templateParallel is the same for the blocks of an upload.
	templateParallel = 2
)

// ErrUntrusted is a template snapshot that no trusted key signed, or whose files
// are not those that were signed.
var ErrUntrusted = errors.New("snapshot: the template snapshot in the store is not one from a trusted key")

// signedTemplate is manifest.json. The signature is of the bytes in Manifest.
type signedTemplate struct {
	Manifest  []byte `json:"manifest"`
	Signature []byte `json:"signature"`
}

type templateManifest struct {
	Format    int                          `json:"format"`
	Made      string                       `json:"made"` // from what: see TemplateID
	Run       string                       `json:"run"`
	CreatedAt time.Time                    `json:"created_at"`
	Files     map[string]templateFileEntry `json:"files"`
}

type templateFileEntry struct {
	Size int64 `json:"size"`
	// Hash is of the file, or of its block list.
	Hash   string `json:"sha256"`
	Blocks bool   `json:"blocks,omitempty"`
}

// ContentHash is a hash of the size and the bytes of f: of its list of blocks, so
// that holes are skipped and several CPUs share the work. An image of gigabytes is
// mostly holes, and a new node waits for this before it can ask for a snapshot.
func ContentHash(ctx context.Context, f *os.File) (string, error) {
	st, err := f.Stat()
	if err != nil {
		return "", err
	}
	var mu sync.Mutex
	idx := &blockIndex{Format: blockIndexFormat, Size: st.Size(), BlockSize: DefaultBlockSize}
	err = scanBlocks(ctx, f, idx.Size, idx.BlockSize, min(runtime.NumCPU(), 4), func(i int64, p []byte) error {
		if allZero(p) {
			return nil
		}
		e := blockEntry{I: i, Hash: blockHash(p)}
		mu.Lock()
		defer mu.Unlock()
		idx.Blocks = append(idx.Blocks, e)
		return nil
	})
	if err != nil {
		return "", err
	}
	slices.SortFunc(idx.Blocks, func(a, b blockEntry) int { return cmp.Compare(a.I, b.I) })
	b, err := idx.encode()
	return blockHash(b), err
}

// OpenTemplates opens the bucket of spec, as Open does, for template snapshots
// only: without a cache, and with few requests at once. It contacts nothing.
func OpenTemplates(spec string) (*S3, error) {
	if !strings.HasPrefix(spec, "s3://") {
		return nil, errors.New("snapshot: template snapshots are shared through an S3 store")
	}
	st, err := Open(spec, "")
	if err != nil {
		return nil, err
	}
	cfg := st.(*S3).Config
	cfg.Workers, cfg.Parallel = TemplateWorkers, templateParallel
	return NewS3(cfg), nil
}

// TemplateID names the snapshot made from what made describes.
func TemplateID(made string) string { return blockHash([]byte(made)) }

func templateSpace(id string) string { return templatesPrefix + id + "/" }

func templateManifestKey(id string) string { return templateSpace(id) + "manifest.json" }

func templateUsedKey(id string) string { return templateSpace(id) + "used" }

func templateRun(run string) bool {
	b, err := hex.DecodeString(run)
	return err == nil && len(b) == 16 && hex.EncodeToString(b) == run
}

// SharedTemplate is a template snapshot in the store that a trusted key signed.
type SharedTemplate struct {
	s     *S3
	id    string
	space string
	files map[string]sharedFile
}

type sharedFile struct {
	size, data int64
	small      []byte      // the whole file
	list       *blockIndex // or its blocks
}

// FindTemplate returns the snapshot made from exactly what made says, or
// ErrNotFound. It reads the small files and the lists of the others, no more.
func (s *S3) FindTemplate(ctx context.Context, trusted []ed25519.PublicKey, made string) (*SharedTemplate, error) {
	id := TemplateID(made)
	b, _, err := s.getSmall(ctx, templateManifestKey(id), maxTemplateManifest)
	if err != nil {
		return nil, err
	}
	m, err := readTemplateManifest(b, trusted, made)
	if err != nil {
		return nil, err
	}
	t := &SharedTemplate{s: s, id: id, space: templateSpace(id) + m.Run + "/", files: map[string]sharedFile{}}
	for name, e := range m.Files {
		key, limit := t.space+name, e.Size
		if e.Blocks {
			key, limit = key+BlocksSuffix, maxBlockIndex
		}
		b, _, err := s.getSmall(ctx, key, limit)
		if err != nil {
			return nil, err
		}
		if blockHash(b) != e.Hash {
			return nil, fmt.Errorf("%w: %s does not match its hash", ErrUntrusted, key)
		}
		f := sharedFile{size: e.Size, data: int64(len(b)), small: b}
		if e.Blocks {
			idx, err := parseBlockIndex(b)
			if err != nil {
				return nil, fmt.Errorf("%w: %s: %w", ErrUntrusted, key, err)
			}
			f = sharedFile{size: idx.Size, list: idx}
			for _, e := range idx.Blocks {
				f.data += idx.length(e.I)
			}
		}
		if f.size != e.Size || f.list == nil && f.data != f.size {
			return nil, fmt.Errorf("%w: %s has another size than was signed", ErrUntrusted, key)
		}
		t.files[name] = f
	}
	return t, nil
}

// readTemplateManifest looks at nothing in b before a trusted key vouches for it.
func readTemplateManifest(b []byte, trusted []ed25519.PublicKey, made string) (*templateManifest, error) {
	var signed signedTemplate
	if err := json.Unmarshal(b, &signed); err != nil {
		return nil, fmt.Errorf("%w: unreadable manifest: %w", ErrUntrusted, err)
	}
	ok := false
	for _, k := range trusted {
		ok = ok || len(k) == ed25519.PublicKeySize && ed25519.Verify(k, templateMessage(signed.Manifest), signed.Signature)
	}
	if !ok {
		return nil, fmt.Errorf("%w: no trusted key signed its manifest", ErrUntrusted)
	}
	var m templateManifest
	if err := json.Unmarshal(signed.Manifest, &m); err != nil {
		return nil, fmt.Errorf("%w: unreadable manifest: %w", ErrUntrusted, err)
	}
	switch {
	case m.Format != templateFormat:
		return nil, fmt.Errorf("%w: format %d, this node reads %d", ErrUntrusted, m.Format, templateFormat)
	case m.Made != made:
		return nil, fmt.Errorf("%w: its manifest is that of another snapshot", ErrUntrusted)
	case !templateRun(m.Run):
		return nil, fmt.Errorf("%w: bad name of an upload", ErrUntrusted)
	case len(m.Files) == 0 || len(m.Files) > maxTemplateFiles:
		return nil, fmt.Errorf("%w: %d files", ErrUntrusted, len(m.Files))
	}
	for name, e := range m.Files {
		if !templateFileName(name) || !isHash(e.Hash) || e.Size < 0 || e.Size > maxBlockFileSize || !e.Blocks && e.Size >= minBlockFile {
			return nil, fmt.Errorf("%w: bad file %q", ErrUntrusted, name)
		}
	}
	return &m, nil
}

func templateMessage(manifest []byte) []byte { return append([]byte(templateDomain), manifest...) }

// templateFileName allows plain names only: no path, and none that ends as a
// block list does.
func templateFileName(name string) bool {
	return name != "" && len(name) <= 64 && name[0] != '.' && !strings.ContainsAny(name, "/\\\x00") && !isBlocksKey(name)
}

// Names are the files of the snapshot, in no order.
func (t *SharedTemplate) Names() []string {
	names := make([]string, 0, len(t.files))
	for name := range t.files {
		names = append(names, name)
	}
	return names
}

// Size is how long a file is, and data how many bytes of it, at most, are not in
// holes. Both are signed. A file that is not there has -1.
func (t *SharedTemplate) Size(name string) (size, data int64) {
	f, ok := t.files[name]
	if !ok {
		return -1, -1
	}
	return f.size, f.data
}

// Fetch writes a file to dst, new and empty. Blocks that a hinted image has
// (HintBase) are read from there. Every byte written matches a signed hash.
func (t *SharedTemplate) Fetch(ctx context.Context, name string, dst *os.File) error {
	f, ok := t.files[name]
	if !ok {
		return ErrNotFound
	}
	if f.list == nil {
		_, err := dst.WriteAt(f.small, 0)
		return err
	}
	r, err := t.s.newBlockReader(t.space+name+BlocksSuffix, f.list, nil)
	if err != nil {
		return err
	}
	defer r.close()
	return r.copyTo(ctx, dst)
}

// MarkUsed keeps PruneTemplates away from the snapshot for a while.
func (t *SharedTemplate) MarkUsed(ctx context.Context) error {
	return t.s.putSmall(ctx, templateUsedKey(t.id))
}

// TemplateFile is a file to publish.
type TemplateFile struct {
	Name string
	File *os.File
	// Base is a local image that the file started as (BlockOptions.Base).
	Base string
}

// PublishTemplate stores a snapshot made from what made says, signed with key,
// unless there is one from this key or a trusted one, which it then leaves
// alone. sent is what it cost. A failure leaves no manifest that names what is
// missing.
func (s *S3) PublishTemplate(ctx context.Context, key ed25519.PrivateKey, trusted []ed25519.PublicKey, made string, files []TemplateFile) (published bool, sent int64, err error) {
	if len(key) != ed25519.PrivateKeySize {
		return false, 0, errors.New("snapshot: no key to sign the template snapshot with")
	}
	trusted = append([]ed25519.PublicKey{key.Public().(ed25519.PublicKey)}, trusted...)
	there := func() (bool, error) {
		_, err := s.FindTemplate(ctx, trusted, made)
		if errors.Is(err, ErrNotFound) || errors.Is(err, ErrUntrusted) {
			return false, nil
		}
		return err == nil, err
	}
	if ok, err := there(); ok || err != nil {
		return false, 0, err
	}
	var run [16]byte
	if _, err := rand.Read(run[:]); err != nil {
		return false, 0, err
	}
	id := TemplateID(made)
	m := templateManifest{Format: templateFormat, Made: made, Run: hex.EncodeToString(run[:]), CreatedAt: time.Now().UTC().Truncate(time.Second),
		Files: map[string]templateFileEntry{}}
	space := templateSpace(id) + m.Run + "/"
	named := false // the manifest may be there
	defer func() {
		if !published && !named {
			s.dropTemplateRun(ctx, space)
		}
	}()
	for _, f := range files {
		e, n, err := s.putTemplateFile(ctx, space, f)
		sent += n
		if err != nil {
			return false, sent, fmt.Errorf("snapshot/s3: template snapshot: %s: %w", f.Name, err)
		}
		m.Files[f.Name] = e
	}
	b, err := json.Marshal(m)
	if err != nil {
		return false, sent, err
	}
	if b, err = json.Marshal(signedTemplate{Manifest: b, Signature: ed25519.Sign(key, templateMessage(b))}); err != nil {
		return false, sent, err
	}
	if _, err := readTemplateManifest(b, trusted[:1], made); err != nil || len(b) > maxTemplateManifest {
		return false, sent, fmt.Errorf("snapshot/s3: template snapshot: nobody could read its manifest of %d bytes: %w", len(b), err)
	}
	// Another node may have been faster.
	if ok, err := there(); ok || err != nil {
		return false, sent, err
	}
	named = true
	if _, err := s.Put(ctx, templateManifestKey(id), bytes.NewReader(b)); err != nil {
		return false, sent, err
	}
	return true, sent + int64(len(b)), nil
}

func (s *S3) putTemplateFile(ctx context.Context, space string, f TemplateFile) (templateFileEntry, int64, error) {
	st, err := f.File.Stat()
	if err != nil {
		return templateFileEntry{}, 0, err
	}
	if st.Size() >= minBlockFile {
		// The hash of the list is that of what this process sent. What the
		// bucket has may be something else by now.
		stats, err := s.PutBlocks(ctx, space+f.Name+BlocksSuffix, f.File, BlockOptions{Base: f.Base})
		return templateFileEntry{Size: stats.Size, Hash: stats.List, Blocks: true}, stats.Sent, err
	}
	b := make([]byte, st.Size())
	if _, err := io.ReadFull(io.NewSectionReader(f.File, 0, st.Size()), b); err != nil {
		return templateFileEntry{}, 0, err
	}
	n, err := s.Put(ctx, space+f.Name, bytes.NewReader(b))
	return templateFileEntry{Size: st.Size(), Hash: blockHash(b)}, n, err
}

// dropTemplateRun removes an upload that no manifest names, if it can: what it
// leaves is for PruneTemplates.
func (s *S3) dropTemplateRun(ctx context.Context, space string) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	infos, err := s.List(ctx, space)
	if err != nil {
		return
	}
	keys := make([]string, len(infos))
	for i, in := range infos {
		keys[i] = in.Key
	}
	_ = s.eachKey(ctx, keys, s.Delete)
}

// TemplateReport is one template snapshot in the store.
type TemplateReport struct {
	ID       string
	State    string // BaseRecent, BaseUnused, BaseDeleted or BaseUnknown
	Bytes    int64  // without the template's image, which is under bases/
	LastUsed time.Time
}

// PruneTemplates deletes the template snapshots that nobody published or took
// for opt.OlderThan, and what stopped uploads left. Nodes may run meanwhile: one
// that finds a snapshot gone, or half of it, makes its own.
func (s *S3) PruneTemplates(ctx context.Context, opt PruneOptions) ([]TemplateReport, error) {
	if opt.OlderThan < minBaseAge {
		return nil, fmt.Errorf("snapshot: template snapshots used less than %v ago may be in use: %v is too short", minBaseAge, opt.OlderThan)
	}
	return s.pruneTemplates(ctx, opt)
}

func (s *S3) pruneTemplates(ctx context.Context, opt PruneOptions) ([]TemplateReport, error) {
	ctx, cancel := context.WithTimeout(ctx, maxPruneTime)
	defer cancel()
	type run struct {
		keys   []string
		newest time.Time
	}
	type stored struct {
		TemplateReport
		runs map[string]*run
		own  []string // the manifest and the mark, in this order
		odd  bool
	}
	found := map[string]*stored{}
	var order []string
	err := s.walk(ctx, templatesPrefix, func(in Info) {
		id, name, _ := strings.Cut(strings.TrimPrefix(in.Key, templatesPrefix), "/")
		if !isHash(id) {
			return
		}
		t := found[id]
		if t == nil {
			t = &stored{TemplateReport: TemplateReport{ID: id}, runs: map[string]*run{}}
			found[id] = t
			order = append(order, id)
		}
		t.Bytes += in.Size
		if in.ModTime.After(t.LastUsed) {
			t.LastUsed = in.ModTime
		}
		dir, _, isRun := strings.Cut(name, "/")
		switch {
		case in.ModTime.IsZero():
			t.odd = true
		case in.Key == templateManifestKey(id):
			t.own = append([]string{in.Key}, t.own...)
		case in.Key == templateUsedKey(id):
			t.own = append(t.own, in.Key)
		case isRun && templateRun(dir):
			r := t.runs[dir]
			if r == nil {
				r = &run{}
				t.runs[dir] = r
			}
			r.keys = append(r.keys, in.Key)
			if in.ModTime.After(r.newest) {
				r.newest = in.ModTime
			}
		default:
			t.odd = true
		}
	})
	if err != nil && !errors.Is(err, ErrNotFound) {
		return nil, err
	}
	now := time.Now()
	reports := func() []TemplateReport {
		out := make([]TemplateReport, len(order))
		for i, id := range order {
			out[i] = found[id].TemplateReport
		}
		return out
	}
	for _, id := range order {
		t := found[id]
		switch {
		case t.odd:
			t.State = BaseUnknown
		case now.Sub(t.LastUsed) < opt.OlderThan:
			t.State = BaseRecent
		default:
			t.State = BaseUnused
		}
	}
	if !opt.Delete {
		return reports(), nil
	}
	for _, id := range order {
		t := found[id]
		if t.State == BaseUnknown {
			continue
		}
		var gone []string
		if t.State == BaseUnused {
			// A node may have come since the listing.
			fresh, err := s.templateTouched(ctx, t.own, now.Add(-opt.OlderThan))
			if err != nil {
				return reports(), err
			}
			if fresh {
				t.State = BaseRecent
				continue
			}
			// The manifest first: what is left then is what a stopped upload
			// leaves.
			for _, key := range t.own {
				if err := s.Delete(ctx, key); err != nil {
					return reports(), err
				}
			}
			for _, r := range t.runs {
				gone = append(gone, r.keys...)
			}
		} else {
			named, ok, err := s.namedTemplateRun(ctx, id)
			if err != nil {
				return reports(), err
			}
			if !ok { // it goes when it is old, whatever it is
				t.State = BaseUnknown
				continue
			}
			for name, r := range t.runs {
				if name != named && now.Sub(r.newest) >= opt.OlderThan {
					gone = append(gone, r.keys...)
				}
			}
		}
		if err := s.eachKey(ctx, gone, s.Delete); err != nil {
			return reports(), err
		}
		if t.State == BaseUnused {
			t.State = BaseDeleted
		}
	}
	return reports(), nil
}

// templateTouched reports whether one of keys was written after since.
func (s *S3) templateTouched(ctx context.Context, keys []string, since time.Time) (bool, error) {
	for _, key := range keys {
		in, err := s.Stat(ctx, key)
		if errors.Is(err, ErrNotFound) {
			continue
		}
		if err != nil || in.ModTime.After(since) {
			return true, err
		}
	}
	return false, nil
}

// namedTemplateRun is the upload that the manifest names, "" without a manifest,
// and not ok when it can't be read. It only serves to leave files alone, so
// nobody has to vouch for it.
func (s *S3) namedTemplateRun(ctx context.Context, id string) (run string, ok bool, err error) {
	b, _, err := s.getSmall(ctx, templateManifestKey(id), maxTemplateManifest)
	if errors.Is(err, ErrNotFound) {
		return "", true, nil
	}
	if err != nil {
		return "", false, err
	}
	var signed signedTemplate
	var m templateManifest
	if json.Unmarshal(b, &signed) != nil || json.Unmarshal(signed.Manifest, &m) != nil {
		return "", false, nil
	}
	return m.Run, true, nil
}
