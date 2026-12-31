package snapshot

import (
	"bufio"
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/hkdf"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path"
	"strings"
)

// Sealed snapshots (docs/design/SEALED-SNAPSHOTS.md).
//
// Everything of a snapshot in a bucket is encrypted and authenticated with
// AES-256-GCM, under keys that HKDF-SHA256 makes from one key of the sandbox or of
// the named snapshot. Each snapshot has a random run, which its manifest names and
// all of its parts authenticate, so that no part and no older snapshot can take
// the place of another:
//
//	manifest.json    {"format":4,"runtime":…,"sealed":…}; the manifest is in sealed
//	*.blocks         a line of JSON with the run, the image and the packs, then
//	                 the list, sealed with that line and the key in the bucket
//	packs/<sha256>   frames as in packs.go, each sealed as the block with its hash
//	other blobs      a header, then pieces of 1 MiB, each with its number
//
// Whether a snapshot is sealed is never read from the bucket: who has a key uses a
// Sealed, which refuses what is not sealed with it.

// KeySize is the size of the key of a sealed snapshot.
const KeySize = 32

// FormatSealed is the manifest format of a sealed snapshot.
const FormatSealed = 4

const (
	sealedListFormat = 3 // of a list, see blockIndexFormat

	sealNonce = 12
	sealTag   = 16
	// sealExtra is what sealing adds to a frame or to a list.
	sealExtra = sealNonce + sealTag

	blobMagic = "spseal1\n"
	blobSalt  = 32
	runSize   = 16
	blobPiece = 1 << 20
	// blobHeader is before the pieces: what it is, the run and the salt.
	blobHeader = len(blobMagic) + runSize + blobSalt
)

// ErrNotSealed marks a snapshot that is not sealed with the key it was asked for
// with: it was changed, or is another one, or never was sealed.
var ErrNotSealed = fmt.Errorf("%w or not sealed with this key", errCorrupt)

// ErrNeedsKey is the answer about a sealed snapshot to who has no key.
var ErrNeedsKey = errors.New("snapshot: it is encrypted, and there is no key for it here")

// sealer has the keys of one sandbox or snapshot. It prints nothing of them.
type sealer struct {
	key                    []byte
	blocks, lists, records cipher.AEAD
}

func (sealer) String() string   { return "sealer" }
func (sealer) GoString() string { return "sealer" }

func newSealer(key []byte) (*sealer, error) {
	if len(key) != KeySize {
		return nil, errors.New("snapshot: a key has 32 bytes")
	}
	k := &sealer{key: bytes.Clone(key)}
	for _, d := range []struct {
		label string
		to    *cipher.AEAD
	}{{"blocks", &k.blocks}, {"lists", &k.lists}, {"manifests", &k.records}} {
		var err error
		if *d.to, err = k.derive(nil, d.label); err != nil {
			return nil, err
		}
	}
	return k, nil
}

func (k *sealer) derive(salt []byte, label string) (cipher.AEAD, error) {
	b, err := DeriveKey(k.key, salt, label)
	if err != nil {
		return nil, err
	}
	block, err := aes.NewCipher(b)
	if err != nil {
		return nil, err
	}
	return cipher.NewGCM(block)
}

// DeriveKey makes a key for one use, which label names, from the key of a
// sandbox or a snapshot.
func DeriveKey(key, salt []byte, label string) ([]byte, error) {
	return hkdf.Key(sha256.New, key, salt, "safepit sealed snapshot v1 "+label, KeySize)
}

// seal appends nonce, ciphertext and tag of plain to dst.
func seal(dst []byte, c cipher.AEAD, plain, with []byte) []byte {
	var nonce [sealNonce]byte
	rand.Read(nonce[:])
	dst = append(dst, nonce[:]...)
	return c.Seal(dst, nonce[:], plain, with)
}

// unseal opens what seal made, in place.
func unseal(c cipher.AEAD, b, with []byte) ([]byte, error) {
	if len(b) < sealExtra {
		return nil, ErrNotSealed
	}
	plain, err := c.Open(b[sealNonce:sealNonce], b[:sealNonce], b[sealNonce:], with)
	if err != nil {
		return nil, ErrNotSealed
	}
	return plain, nil
}

// Sealed is a bucket as who has the key of one space sees it. It reads and writes
// the objects under that space, sealed, and nothing else. The runtimes use it like
// any other store.
type Sealed struct {
	s     *S3
	k     *sealer
	space string
	run   string // of the snapshot, "" when there is none yet
}

func (v Sealed) String() string   { return "sealed " + v.space }
func (v Sealed) GoString() string { return v.String() }

// Seal returns the view of space, a prefix like "sandboxes/<id>/", with its key.
func (s *S3) Seal(key []byte, space string) (*Sealed, error) {
	if clean, err := cleanObjectKey(space); err != nil || clean+"/" != space || strings.HasPrefix(space, "bases/") || strings.HasPrefix(space, "templates/") {
		return nil, fmt.Errorf("snapshot: %q is not the space of a sandbox or a snapshot", space)
	}
	k, err := newSealer(key)
	if err != nil {
		return nil, err
	}
	return &Sealed{s: s, k: k, space: space}, nil
}

// New is v for writing a snapshot, whose parts belong together.
func (v *Sealed) New() *Sealed {
	run := make([]byte, runSize)
	rand.Read(run)
	return v.at(hex.EncodeToString(run))
}

// Of is v for reading the snapshot of m, and no other one.
func (v *Sealed) Of(m *Manifest) (*Sealed, error) {
	if !validRun(m.Run) {
		return nil, ErrNotSealed
	}
	return v.at(m.Run), nil
}

func (v *Sealed) at(run string) *Sealed {
	c := *v
	c.run = run
	return &c
}

func validRun(run string) bool {
	b, err := hex.DecodeString(run)
	return err == nil && len(b) == runSize && hex.EncodeToString(b) == run
}

// seals is what the functions of S3 need to know of a Sealed; nil is a store
// without keys.
type seals struct {
	*sealer
	run string
}

// under checks that key is one of v's.
func (v *Sealed) under(key string) error {
	if clean, err := cleanObjectKey(key); err != nil || clean != key || !strings.HasPrefix(key, v.space) {
		return fmt.Errorf("snapshot: %q is outside of %s", key, v.space)
	}
	return nil
}

// sealsFor is what key is sealed with. The hot blocks are advice for whatever snapshot
// comes next, and have no run.
func (v *Sealed) sealsFor(key string) (*seals, error) {
	if err := v.under(key); err != nil {
		return nil, err
	}
	if path.Base(key) == hotName {
		return &seals{v.k, strings.Repeat("0", 2*runSize)}, nil
	}
	if v.run == "" {
		return nil, errors.New("snapshot: a part of a sealed snapshot, and nobody says of which one")
	}
	return &seals{v.k, v.run}, nil
}

// ---- lists ----

// listNames is what everybody can read of a sealed list. It is one line, and
// parseBlockIndex of older versions refuses it.
type listNames struct {
	Format int      `json:"format"`
	Run    string   `json:"run"`
	Base   string   `json:"base,omitempty"`
	Packs  []string `json:"packs,omitempty"`
}

func listWith(key string, names []byte) []byte {
	return append([]byte("list\n"+key+"\n"), names...)
}

// encodeList is the object that x becomes under key.
func (sl *seals) encodeList(key string, x *blockIndex) ([]byte, error) {
	names, err := json.Marshal(listNames{Format: sealedListFormat, Run: sl.run, Base: x.Base, Packs: x.Packs})
	if err != nil {
		return nil, err
	}
	names = append(names, '\n')
	inner := *x
	inner.Format = sealedListFormat
	plain, err := inner.encode()
	if err != nil {
		return nil, err
	}
	out := make([]byte, 0, len(names)+len(plain)+sealExtra)
	return seal(append(out, names...), sl.lists, plain, listWith(key, names)), nil
}

// parseListNames reads the line of a sealed list, and returns it with what
// follows. ok is false for a list of another kind.
func parseListNames(b []byte) (names listNames, line, rest []byte, ok bool, err error) {
	at := bytes.IndexByte(b, '\n')
	if at < 0 {
		return names, nil, nil, false, nil
	}
	line, rest = b[:at+1], b[at+1:]
	dec := json.NewDecoder(bytes.NewReader(line))
	dec.DisallowUnknownFields()
	if dec.Decode(&names) != nil || names.Format != sealedListFormat {
		return listNames{}, nil, nil, false, nil
	}
	if !validRun(names.Run) || names.Base != "" && !isHash(names.Base) {
		return names, nil, nil, true, errors.New("block list: a sealed one with a bad header")
	}
	for _, id := range names.Packs {
		if !isHash(id) {
			return names, nil, nil, true, errors.New("block list: bad pack id")
		}
	}
	return names, line, rest, true, nil
}

// openList reads the list under key. anyRun is for one that is only looked through
// for blocks to use again.
func (sl *seals) openList(key string, b []byte, anyRun bool) (*blockIndex, error) {
	names, line, rest, ok, err := parseListNames(b)
	if err != nil || !ok || !anyRun && names.Run != sl.run {
		return nil, ErrNotSealed
	}
	plain, err := unseal(sl.lists, rest, listWith(key, line))
	if err != nil {
		return nil, err
	}
	return parseIndex(plain, true)
}

// ---- frames ----

func blockWith(hash string) []byte { return []byte("block\n" + hash) }

// sealFrame appends the frame of the block with this hash to dst.
func (sl *seals) sealFrame(dst []byte, hash string, frame []byte) []byte {
	return seal(dst, sl.blocks, frame, blockWith(hash))
}

// ---- other blobs ----

// blobCipher has its own key for each blob, so its nonces can count.
func (sl *seals) blobCipher(key string, header []byte) (cipher.AEAD, error) {
	return sl.derive(header[len(header)-blobSalt:], "blob\n"+key+"\n"+sl.run)
}

func pieceNonce(n uint64, last bool) []byte {
	b := make([]byte, sealNonce)
	binary.BigEndian.PutUint64(b[3:], n)
	if last {
		b[sealNonce-1] = 1
	}
	return b
}

// sealBlob returns r as the object under key.
func (sl *seals) sealBlob(key string, r io.Reader) (io.Reader, error) {
	run, err := hex.DecodeString(sl.run)
	if err != nil {
		return nil, err
	}
	header := append([]byte(blobMagic), run...)
	salt := make([]byte, blobSalt)
	rand.Read(salt)
	header = append(header, salt...)
	c, err := sl.blobCipher(key, header)
	if err != nil {
		return nil, err
	}
	return &pieces{r: bufio.NewReaderSize(r, 64<<10), out: header,
		size: blobPiece, step: func(dst, piece []byte, n uint64, last bool) ([]byte, error) {
			return c.Seal(dst, pieceNonce(n, last), piece, nil), nil
		}}, nil
}

// openBlob is the reverse. It gives nothing of a piece that it did not check, and
// a blob that was cut ends with an error.
func (sl *seals) openBlob(key string, r io.ReadCloser) (io.ReadCloser, error) {
	header := make([]byte, blobHeader)
	if _, err := io.ReadFull(r, header); err != nil {
		if err == io.EOF || err == io.ErrUnexpectedEOF {
			err = ErrNotSealed
		}
		return nil, err
	}
	if string(header[:len(blobMagic)]) != blobMagic || hex.EncodeToString(header[len(blobMagic):len(blobMagic)+runSize]) != sl.run {
		return nil, ErrNotSealed
	}
	c, err := sl.blobCipher(key, header)
	if err != nil {
		return nil, err
	}
	return &openedBlob{Closer: r, pieces: pieces{r: bufio.NewReaderSize(cutReader{r}, 64<<10),
		size: blobPiece + sealTag, step: func(dst, piece []byte, n uint64, last bool) ([]byte, error) {
			plain, err := c.Open(dst, pieceNonce(n, last), piece, nil)
			if err != nil {
				return nil, ErrNotSealed
			}
			return plain, nil
		}}}, nil
}

// cutReader makes of a download that broke off something else than the end of the
// blob, which is what a changed one looks like.
type cutReader struct{ r io.Reader }

func (c cutReader) Read(b []byte) (int, error) {
	n, err := c.r.Read(b)
	if err == io.ErrUnexpectedEOF {
		err = fmt.Errorf("snapshot/s3: the download broke off: %w", err)
	}
	return n, err
}

type openedBlob struct {
	pieces
	io.Closer
}

// pieces reads r a piece at a time and gives what step makes of each.
type pieces struct {
	r    *bufio.Reader
	size int
	step func(dst, piece []byte, n uint64, last bool) ([]byte, error)

	in, buf []byte
	out     []byte // not read yet
	n       uint64
	done    bool
	err     error
}

func (p *pieces) Read(b []byte) (int, error) {
	for len(p.out) == 0 {
		if p.err != nil {
			return 0, p.err
		}
		if p.done {
			return 0, io.EOF
		}
		if p.err = p.next(); p.err != nil {
			p.out = nil
		}
	}
	n := copy(b, p.out)
	p.out = p.out[n:]
	return n, nil
}

func (p *pieces) next() error {
	if p.in == nil {
		p.in, p.buf = make([]byte, p.size), make([]byte, 0, p.size+sealTag)
	}
	n, err := io.ReadFull(p.r, p.in)
	if err != nil && err != io.EOF && err != io.ErrUnexpectedEOF {
		return err
	}
	last := err != nil
	if !last {
		if _, err := p.r.Peek(1); err == io.EOF {
			last = true
		} else if err != nil {
			return err
		}
	}
	p.out, err = p.step(p.buf[:0], p.in[:n], p.n, last)
	p.n++
	p.done = last
	return err
}

// ---- the store ----

// Put seals r and stores it. It returns what that took in the store.
func (v *Sealed) Put(ctx context.Context, key string, r io.Reader) (int64, error) {
	sl, err := v.sealsFor(key)
	if err != nil {
		return 0, err
	}
	if isBlocksKey(key) {
		return 0, fmt.Errorf("snapshot: %q is a list", key)
	}
	if r, err = sl.sealBlob(key, r); err != nil {
		return 0, err
	}
	return v.s.Put(ctx, key, r)
}

func (v *Sealed) Get(ctx context.Context, key string) (io.ReadCloser, error) {
	sl, err := v.sealsFor(key)
	if err != nil {
		return nil, err
	}
	if isBlocksKey(key) {
		return v.s.getBlocks(ctx, key, sl)
	}
	rc, _, err := v.s.getOpened(ctx, key, sl)
	return rc, err
}

// getOpened is get for a blob that may be sealed.
func (s *S3) getOpened(ctx context.Context, key string, sl *seals) (io.ReadCloser, string, error) {
	rc, version, err := s.get(ctx, key)
	if err != nil || sl == nil {
		return rc, version, err
	}
	opened, err := sl.openBlob(key, rc)
	if err != nil {
		rc.Close()
		return nil, "", fmt.Errorf("snapshot/s3: %s: %w", key, err)
	}
	return opened, version, nil
}

// Stat says how big the object is, not what is in it.
func (v *Sealed) Stat(ctx context.Context, key string) (Info, error) {
	if err := v.under(key); err != nil {
		return Info{}, err
	}
	return v.s.Stat(ctx, key)
}

func (v *Sealed) Delete(ctx context.Context, key string) error {
	if err := v.under(key); err != nil {
		return err
	}
	return v.s.Delete(ctx, key)
}

func (v *Sealed) List(ctx context.Context, prefix string) ([]Info, error) {
	if !strings.HasPrefix(prefix, v.space) {
		return nil, fmt.Errorf("snapshot: %q is outside of %s", prefix, v.space)
	}
	return v.s.List(ctx, prefix)
}

func (v *Sealed) DeleteAll(ctx context.Context, keys []string) map[string]error {
	failed := map[string]error{}
	var mine []string
	for _, key := range keys {
		if err := v.under(key); err != nil {
			failed[key] = err
		} else {
			mine = append(mine, key)
		}
	}
	maps.Copy(failed, v.s.DeleteAll(ctx, mine))
	return failed
}

func (v *Sealed) Shared() bool { return v.s.Shared() }

func (v *Sealed) HintBase(path string) { v.s.HintBase(path) }

func (v *Sealed) Sweep(ctx context.Context, prefix string) error { return v.s.Sweep(ctx, prefix) }

func (v *Sealed) LazyMemory() bool { return v.s.LazyMemory() }

func (v *Sealed) LocalPath(key string) (string, error) {
	sl, err := v.sealsFor(key)
	if err != nil {
		return "", err
	}
	return v.s.localPath(key, sl)
}

func (v *Sealed) PutBlocks(ctx context.Context, key string, f *os.File, opt BlockOptions) (BlockStats, error) {
	sl, err := v.sealsFor(key)
	if err != nil {
		return BlockStats{}, err
	}
	return v.s.putBlocksOf(ctx, key, f, opt, sl)
}

func (v *Sealed) OpenPaged(ctx context.Context, key string) (*Paged, error) {
	if !isBlocksKey(key) {
		return nil, ErrNotPaged
	}
	sl, err := v.sealsFor(key)
	if err != nil {
		return nil, err
	}
	return v.s.openPaged(ctx, key, sl)
}

func (v *Sealed) openBlocks(ctx context.Context, key string) (File, error) {
	sl, err := v.sealsFor(key)
	if err != nil {
		return nil, err
	}
	return v.s.openBlocks(ctx, key, sl)
}

// ---- manifests ----

// sealedManifest is the manifest.json of a sealed snapshot. Parts is there for
// older versions, which then say that the format is too new for them.
type sealedManifest struct {
	Runtime string            `json:"runtime"`
	Format  int               `json:"format"`
	Parts   map[string]string `json:"parts"`
	Sealed  []byte            `json:"sealed,omitempty"`
}

func manifestWith(key string) []byte { return []byte("manifest\n" + key) }

func (v *Sealed) encodeManifest(key string, m *Manifest) ([]byte, error) {
	if err := v.under(key); err != nil {
		return nil, err
	}
	if v.run == "" {
		return nil, errors.New("snapshot: a sealed snapshot without a run")
	}
	m.Format, m.Run = FormatSealed, v.run
	plain, err := json.Marshal(m)
	if err != nil {
		return nil, err
	}
	return json.MarshalIndent(sealedManifest{Runtime: m.Runtime, Format: FormatSealed, Parts: map[string]string{"sealed": key},
		Sealed: seal(nil, v.k.records, plain, manifestWith(key))}, "", "  ")
}

func (v *Sealed) decodeManifest(key string, b []byte) (*Manifest, error) {
	var out sealedManifest
	if json.Unmarshal(b, &out) != nil || out.Format != FormatSealed {
		return nil, ErrNotSealed
	}
	plain, err := unseal(v.k.records, out.Sealed, manifestWith(key))
	if err != nil {
		return nil, err
	}
	var m Manifest
	if json.Unmarshal(plain, &m) != nil || m.Format != FormatSealed || !validRun(m.Run) || v.run != "" && m.Run != v.run {
		return nil, ErrNotSealed
	}
	return &m, nil
}

var (
	_ SnapshotStore  = (*Sealed)(nil)
	_ LocalPather    = (*Sealed)(nil)
	_ SharedReporter = (*Sealed)(nil)
	_ BlockPutter    = (*Sealed)(nil)
	_ Sweeper        = (*Sealed)(nil)
	_ BaseHinter     = (*Sealed)(nil)
	_ PagedOpener    = (*Sealed)(nil)
	_ BulkDeleter    = (*Sealed)(nil)
)
